// session.go — session reading, parsing, discovery, and types for codex adapter.
//
// Codex CLI stores sessions as JSONL in $CODEX_HOME/sessions (default
// ~/.codex/sessions), as <session-id>.jsonl.
// Message and tool entries are wrapped in response_item JSON objects.
// Tool calls use "arguments" for function_call or "input" for custom_tool_call,
// with "name" and "call_id" for correlation. Real sessions
// routinely fire several function_calls before any of their
// function_call_outputs return (parallel/back-to-back tool use), so pairs
// are rarely adjacent in the stream. mergeToolEntries() pairs them by
// call_id regardless of distance.
//
// Format reference: https://github.com/openai/codex
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sageox/ox/internal/session/codexpaths"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

// --- types ---

type codexEntry struct {
	Timestamp string        `json:"timestamp"`
	Type      string        `json:"type"`
	Payload   *codexPayload `json:"payload"`
}

type codexPayload struct {
	ID         string              `json:"id"`
	CWD        string              `json:"cwd"`
	CLIVersion string              `json:"cli_version"`
	Model      string              `json:"model"`
	ItemType   string              `json:"type"`
	Role       string              `json:"role"`
	Content    []codexContentBlock `json:"content"`
	Name       string              `json:"name"`
	Arguments  string              `json:"arguments"`
	Input      string              `json:"input"`
	CallID     string              `json:"call_id"`
	Output     json.RawMessage     `json:"output"`
	// event_msg fields
	Message string `json:"message,omitempty"`
}

type codexContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type candidate struct {
	path    string
	modTime time.Time
	cwd     string // leading session_meta cwd, populated by filterCodexByCWD
}

// --- session reading ---

func handleRead(p adapterprotocol.ReadParams) (*adapterprotocol.ReadResult, error) {
	entries, err := readCodexFile(p.SessionFile)
	if err != nil {
		return nil, err
	}
	merged := mergeToolEntries(entries, nil)

	// extract metadata
	meta := extractCodexMetadata(p.SessionFile)

	return &adapterprotocol.ReadResult{Entries: merged, Metadata: meta}, nil
}

func handleReadMetadata(p adapterprotocol.ReadParams) (*adapterprotocol.ReadMetadataResult, error) {
	meta := extractCodexMetadata(p.SessionFile)
	if meta == nil {
		return &adapterprotocol.ReadMetadataResult{}, nil
	}
	return &adapterprotocol.ReadMetadataResult{
		AgentVersion: meta.AgentVersion,
		Model:        meta.Model,
	}, nil
}

func readCodexFile(path string) ([]adapterprotocol.RawEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open session file: %w", err)
	}
	defer f.Close()

	var entries []adapterprotocol.RawEntry
	scanner := bufio.NewScanner(f)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 10*1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		parsed, err := parseCodexLine(line)
		if err != nil {
			continue
		}
		entries = append(entries, parsed...)
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading session file: %w", err)
	}

	return entries, nil
}

// readCodexFromOffset resumes a Codex transcript at a byte offset using the
// shared JSONL tail reader (pkg/adapterruntime.TailJSONL). The hand-rolled
// version this replaced advanced the offset to the file's current size on
// every call, which acknowledges bytes that were never parsed: Codex writes
// its transcript incrementally, so the final line read mid-write is
// frequently partial, and advancing past it silently drops the rest of that
// turn once Codex finishes writing it. TailJSONL stops at the last complete
// newline instead.
func readCodexFromOffset(path string, offset int64) ([]adapterprotocol.RawEntry, int64, error) {
	return adapterruntime.TailJSONL(path, offset, parseCodexLine)
}

func parseCodexLine(line []byte) ([]adapterprotocol.RawEntry, error) {
	var raw codexEntry
	if err := json.Unmarshal(line, &raw); err != nil {
		return nil, err
	}

	switch raw.Type {
	case "response_item":
		return parseResponseItem(raw.Payload, raw.Timestamp)
	case "event_msg":
		return parseEventMsg(raw.Payload, raw.Timestamp)
	}

	return nil, nil
}

func parseTS(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func parseResponseItem(p *codexPayload, ts string) ([]adapterprotocol.RawEntry, error) {
	if p == nil {
		return nil, nil
	}

	switch p.ItemType {
	case "message":
		return parseCodexMessage(p, ts)
	case "function_call", "custom_tool_call":
		if p.Name == "" {
			return nil, nil
		}
		input := p.Arguments
		if p.ItemType == "custom_tool_call" {
			input = p.Input
		}
		return []adapterprotocol.RawEntry{
			adapterruntime.ToolUseWithID(parseTS(ts), p.Name, input, p.CallID),
		}, nil
	case "function_call_output", "custom_tool_call_output":
		var output string
		if len(p.Output) > 0 {
			if err := json.Unmarshal(p.Output, &output); err != nil {
				// Codex also writes tool output as content blocks. Preserve text
				// and leave image payloads out of the session's text representation.
				var blocks []codexContentBlock
				if err := json.Unmarshal(p.Output, &blocks); err != nil {
					return nil, fmt.Errorf("parse tool output: %w", err)
				}
				var parts []string
				for _, block := range blocks {
					if block.Text != "" {
						parts = append(parts, block.Text)
					}
				}
				output = strings.Join(parts, "\n")
			}
		}
		isErr := isCodexToolError(output)
		return []adapterprotocol.RawEntry{
			adapterruntime.ToolResultWithID(parseTS(ts), output, isErr, p.CallID),
		}, nil
	}

	return nil, nil
}

func parseEventMsg(p *codexPayload, _ string) ([]adapterprotocol.RawEntry, error) {
	if p == nil {
		return nil, nil
	}

	// user_message events are skipped — response_item/user already captures the
	// same text with richer context (system instructions, content blocks).
	// event_msg types we could extract in the future: task_started (turn
	// boundaries), token_count (usage telemetry).

	return nil, nil
}

func parseCodexMessage(p *codexPayload, ts string) ([]adapterprotocol.RawEntry, error) {
	t := parseTS(ts)
	switch p.Role {
	case "user":
		text, isSystem := classifyCodexUserContent(p.Content)
		if text == "" {
			return nil, nil
		}
		if isSystem {
			return []adapterprotocol.RawEntry{adapterruntime.SystemEntry(t, text)}, nil
		}
		return []adapterprotocol.RawEntry{adapterruntime.UserEntry(t, text)}, nil

	case "assistant":
		var parts []string
		for _, block := range p.Content {
			if block.Type == "output_text" && block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		if len(parts) == 0 {
			return nil, nil
		}
		return []adapterprotocol.RawEntry{adapterruntime.AssistantEntry(t, strings.Join(parts, "\n"))}, nil
	}

	return nil, nil
}

func classifyCodexUserContent(blocks []codexContentBlock) (string, bool) {
	var parts []string
	for _, block := range blocks {
		if block.Type == "input_text" && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	text := strings.Join(parts, "\n")
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "# AGENTS.md instructions") ||
		strings.HasPrefix(trimmed, "<permissions instructions>") ||
		strings.HasPrefix(trimmed, "<environment_context>") {
		return text, true
	}
	return text, false
}

// isCodexToolError reports whether a tool result represents a
// failed command. Real exec_command/write_stdin output embeds "Process
// exited with code N" as one line within a multi-line block ("Command:
// ...\nChunk ID: ...\nWall time: ...\nProcess exited with code N\n..."), not
// as a prefix of the whole string. A strict HasPrefix check against the
// entire output therefore never matched a real transcript and silently
// reported every failed command as successful — a real is_error entry
// (case fx_fail1-shaped) surfaced with IsError false.
func isCodexToolError(output string) bool {
	if output == "" {
		return false
	}
	for _, line := range strings.Split(output, "\n") {
		if code, ok := strings.CutPrefix(line, "Process exited with code "); ok {
			return code != "0"
		}
	}
	return false
}

// mergeToolEntries pairs function and custom tool calls with their results by
// call_id regardless of how far apart they land in the parsed stream. Codex
// routinely fires several tool calls before any of their results return, so
// requiring strict adjacency (the previous implementation) missed most pairs
// in real sessions — a call kept tool_name/tool_input with no output, and
// its result surfaced later as an orphan entry with output but no name.
//
// pending carries call entries that have not yet seen a matching result, so
// a call read in one incremental window and its result read in a later
// window (see pendingCallStore in serve.go, which reuses this function for
// the daemon's live tail-watch path) still merge instead of the result
// surfacing as a nameless orphan. Pass nil for one-shot reads (handleRead,
// ImportSession) where the whole file is already in entries and there is no
// later window to carry state into.
func mergeToolEntries(entries []adapterprotocol.RawEntry, pending map[string]adapterprotocol.RawEntry) []adapterprotocol.RawEntry {
	if len(entries) == 0 {
		return entries
	}

	// Index every call and result present in this batch by call_id so pairs
	// merge regardless of distance. Entries without a call_id are excluded
	// from the index — merging on an empty key would pair unrelated entries
	// instead of leaving them alone.
	callIdx := make(map[string]int, len(entries))
	resultIdx := make(map[string]int, len(entries))
	for i, e := range entries {
		if e.Role != adapterprotocol.RoleTool || e.CallID == "" {
			continue
		}
		if e.ToolName != "" {
			if _, exists := callIdx[e.CallID]; !exists {
				callIdx[e.CallID] = i
			}
		} else if _, exists := resultIdx[e.CallID]; !exists {
			resultIdx[e.CallID] = i
		}
	}

	result := make([]adapterprotocol.RawEntry, 0, len(entries))
	for _, e := range entries {
		if e.Role != adapterprotocol.RoleTool || e.CallID == "" {
			result = append(result, e)
			continue
		}

		if e.ToolName != "" {
			// tool call: absorb its result if one landed in this same batch.
			if ri, ok := resultIdx[e.CallID]; ok {
				r := entries[ri]
				e.ToolOutput = r.ToolOutput
				e.IsError = r.IsError
				if pending != nil {
					delete(pending, e.CallID)
				}
			} else if pending != nil {
				// no result yet in this batch — remember the call so a
				// later batch can label its result when it arrives.
				pending[e.CallID] = e
			}
			result = append(result, e)
			continue
		}

		// tool result: ToolName == "" here (output entries never set it).
		if _, ok := callIdx[e.CallID]; ok {
			// its call is in this same batch and already carries the
			// output from the block above — drop the now-redundant
			// standalone result.
			continue
		}
		if pending != nil {
			if call, ok := pending[e.CallID]; ok {
				// call arrived in an earlier batch — label the result from
				// it instead of letting it surface nameless.
				e.ToolName = call.ToolName
				e.ToolInput = call.ToolInput
				delete(pending, e.CallID)
			}
		}
		result = append(result, e)
	}
	return result
}

// --- session discovery ---

// errNoTranscript marks a lookup that completed and found no transcript: none
// exists yet. find-session answers it with an empty result, which ox tells
// apart from a lookup that failed. Across the process boundary an error is
// only text, so it could not tell them.
var errNoTranscript = errors.New("not found")

// codexSessionsDir is where this Codex writes its sessions: under $CODEX_HOME
// when set, else ~/.codex (codexpaths). Absence is verified only after
// searching it, never a default root Codex is not writing to.
func codexSessionsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "" // CODEX_HOME alone still resolves it
	}
	dir, err := codexpaths.SessionsDir(home)
	if err != nil {
		return "", fmt.Errorf("resolve codex sessions directory: %w", err)
	}
	return dir, nil
}

func findCodexSession(repoRoot, agentID, since, agentSessionID string) (string, error) {
	sessionsDir, err := codexSessionsDir()
	if err != nil {
		return "", err
	}

	// A resumed conversation keeps its original date directory, however old.
	if agentSessionID != "" {
		if err := adapterruntime.ValidateSessionID(agentSessionID); err != nil {
			return "", err
		}
		// The requested file may not exist yet. Wait for that session instead
		// of attaching this recording to another conversation in the workspace.
		path, err := findCodexBySessionID(sessionsDir, agentSessionID)
		if err != nil {
			return "", err
		}
		if err := adapterruntime.ValidateSessionSource(adapterName, path, agentSessionID, repoRoot); err != nil {
			return "", err
		}
		return path, nil
	}

	sinceTime := time.Time{}
	if since != "" {
		if t, err := time.Parse(time.RFC3339, since); err == nil {
			sinceTime = t
		}
	}

	candidates, searchErr := collectCodexCandidates(sessionsDir, sinceTime)

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].modTime.After(candidates[j].modTime)
	})

	// Filter by repository ownership, including safe subdirectories.
	cwdMatches, readErr := filterCodexByCWD(candidates, repoRoot)
	if len(cwdMatches) == 0 {
		// a part of the tree or a file that could not be read may hold this
		// repository's session, so the search is not complete enough to say none
		if err := errors.Join(searchErr, readErr); err != nil {
			return "", fmt.Errorf("no readable codex sessions for %s: %w", repoRoot, err)
		}
		if len(candidates) == 0 {
			return "", fmt.Errorf("no codex sessions found: %w", errNoTranscript)
		}
		return "", fmt.Errorf("no codex sessions found for %s: %w", repoRoot, errNoTranscript)
	}

	if agentID != "" {
		for _, c := range cwdMatches {
			if codexSessionContainsAgentID(c.path, agentID) {
				return c.path, nil
			}
		}
	}

	// Preserve the exact-CWD timestamp fallback: a newer conversation in a
	// subdirectory must not displace a session recorded at the lookup root
	// (including when the root was reached via a symlink alias).
	resolvedRoot, rootErr := filepath.EvalSymlinks(repoRoot)
	for _, c := range cwdMatches {
		if c.cwd == repoRoot {
			return c.path, nil
		}
		if rootErr == nil {
			if resolvedCWD, err := filepath.EvalSymlinks(c.cwd); err == nil && resolvedCWD == resolvedRoot {
				return c.path, nil
			}
		}
	}
	if len(cwdMatches) > 1 {
		return "", fmt.Errorf("ambiguous codex sessions in subdirectories of %s: native session ID or agent ID match required", repoRoot)
	}
	return cwdMatches[0].path, nil
}

// findCodexBySessionID scans session directories for a JSONL file whose
// session_meta entry has a matching id field.
func findCodexBySessionID(sessionsDir, sessionID string) (string, error) {
	candidates, searchErr := collectCodexCandidates(sessionsDir, time.Time{})
	var unreadable []error
	for _, c := range candidates {
		meta, err := codexSessionMeta(c.path)
		if err != nil {
			unreadable = append(unreadable, err)
			continue
		}
		if meta != nil && meta.ID == sessionID {
			return c.path, nil
		}
	}
	// a file or part of the tree that could not be read may be this session
	if err := errors.Join(append(unreadable, searchErr)...); err != nil {
		return "", fmt.Errorf("codex session %s: search incomplete: %w", sessionID, err)
	}
	return "", fmt.Errorf("codex session %s %w", sessionID, errNoTranscript)
}

// codexSessionMeta returns a file's leading session_meta payload, or nil when
// the file has none yet: Codex writes it first, so a file without one is not
// yet any session's. A file that vanished since it was listed is nobody's; one
// that cannot be read is an error, since it may be the session asked for.
func codexSessionMeta(path string) (*codexPayload, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)

	for scanner.Scan() {
		var entry codexEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		if entry.Type == "session_meta" && entry.Payload != nil {
			return entry.Payload, nil
		}
		// session_meta is always the first entry; stop after first line
		break
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return nil, nil
}

// collectCodexCandidates lists the session files under sessionsDir. It keeps
// going past a directory or file it cannot examine and returns those failures
// with what it did list: a caller that finds its session elsewhere does not
// need the rest, but one that finds nothing cannot call the session absent.
func collectCodexCandidates(sessionsDir string, since time.Time) ([]candidate, error) {
	// no sessions directory yet holds no session; anything else in its place
	// cannot be searched
	if info, err := os.Stat(sessionsDir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("search %s: %w", sessionsDir, err)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("search %s: not a directory", sessionsDir)
	}

	var candidates []candidate
	var incomplete []error
	// Folder dates record creation, not activity. Filter on file modification
	// time so resumed conversations remain discoverable after any idle period.
	// DirFS follows a relocated root while WalkDir skips symlinks inside it.
	// The callback records each failure and never stops the walk, so WalkDir
	// itself has nothing to return.
	_ = fs.WalkDir(os.DirFS(sessionsDir), ".", func(path string, entry fs.DirEntry, err error) error {
		full := filepath.Join(sessionsDir, path)
		if err != nil {
			// a part removed mid-walk holds nothing to find
			if !errors.Is(err, fs.ErrNotExist) {
				incomplete = append(incomplete, fmt.Errorf("search %s: %w", full, err))
			}
			return nil
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				incomplete = append(incomplete, fmt.Errorf("inspect %s: %w", full, err))
			}
			return nil
		}
		if !since.IsZero() && !info.ModTime().After(since) {
			return nil
		}
		candidates = append(candidates, candidate{path: full, modTime: info.ModTime()})
		return nil
	})
	return candidates, errors.Join(incomplete...)
}

// filterCodexByCWD keeps candidates bound to cwd's repository and records their
// working directories without changing their modification-time order. A candidate
// that cannot be read is left out and reported, since it may have been recorded there.
func filterCodexByCWD(candidates []candidate, cwd string) ([]candidate, error) {
	var matches []candidate
	var unreadable []error
	for _, c := range candidates {
		meta, err := codexSessionMeta(c.path)
		if err != nil {
			unreadable = append(unreadable, err)
			continue
		}
		if meta != nil && adapterruntime.ValidateSessionSource(adapterName, c.path, meta.ID, cwd) == nil {
			c.cwd = meta.CWD
			matches = append(matches, c)
		}
	}
	return matches, errors.Join(unreadable...)
}

func codexSessionContainsAgentID(path, agentID string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 10*1024*1024)

	for scanner.Scan() {
		if strings.Contains(scanner.Text(), agentID) {
			return true
		}
	}
	return false
}

func extractCodexMetadata(path string) *adapterprotocol.SessionMetadata {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	meta := &adapterprotocol.SessionMetadata{}
	scanner := bufio.NewScanner(f)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 10*1024*1024)

	for scanner.Scan() {
		var entry codexEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		if entry.Payload == nil {
			continue
		}
		switch entry.Type {
		case "session_meta":
			if meta.AgentVersion == "" {
				meta.AgentVersion = entry.Payload.CLIVersion
			}
		case "turn_context":
			if meta.Model == "" {
				meta.Model = entry.Payload.Model
			}
		}
		if meta.AgentVersion != "" && meta.Model != "" {
			break
		}
	}

	if meta.AgentVersion == "" && meta.Model == "" {
		return nil
	}
	return meta
}

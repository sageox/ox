// session.go handles Antigravity transcript reading, parsing, and workspace-scoped discovery.
//
// Format (observed across Antigravity CLI 1.5.22 / Conductor ACP transcripts at
// ~/.gemini/antigravity-cli/brain/<uuid>/.system_generated/logs/transcript.jsonl):
//
// Each line is an append-only JSON step record with a unique monotonic step_index:
//
//   - {"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"...","content":"..."}
//   - {"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"...","model":"gemini-4-neon-xhigh","thinking":"...","content":"...","tool_calls":[{"name":"...","args":{...}}]}
//   - {"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE"|"ERROR"|"RUNNING","created_at":"...","content":"...","error":"..."}
//   - {"step_index":13,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"...","content":"..."}
//   - {"step_index":60,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE","created_at":"...","content":"..."}
//   - {"step_index":123,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"...","error":"..."}
//
// Tool calls in PLANNER_RESPONSE carry no explicit call id; each tool call is
// followed in exact FIFO order by one GENERIC step carrying its result. We
// assign deterministic call IDs ("step-<plannerStep>-tool-<idx>") and pair each
// GENERIC step to its originating tool call. On incremental read-from-offset, if
// offset lands mid-batch between PLANNER_RESPONSE and its GENERIC results, we
// lazily seed pending tool calls from the prefix before offset so pairing stays
// identical to a full read.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/sageox/ox/internal/session/antigravitypaths"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

const (
	// defaultReadPageLimit bounds one read-from-offset response well below
	// ExternalAdapter's 64 MiB oneShotOutputLimit so large backlogs page
	// cleanly across requests instead of wedging the cursor.
	defaultReadPageLimit int64 = 48 * 1024 * 1024
	responseFramingBytes int64 = 64
	backwardChunkSize    int64 = 64 * 1024
	maxPrefixLineBytes         = 10 * 1024 * 1024
	oversizedHeadBytes         = 4 * 1024
	omittedRecordText          = "[ox: this transcript record was too large to capture]"
)

// errNoTranscript marks a completed lookup that found no transcript yet.
// One-shot find-session returns an empty result for it so ox distinguishes
// verified absence from an error or workspace refusal.
var errNoTranscript = errors.New("not found")

type agyRecord struct {
	StepIndex int           `json:"step_index"`
	Source    string        `json:"source"`
	Type      string        `json:"type"`
	Status    string        `json:"status"`
	CreatedAt string        `json:"created_at"`
	Model     string        `json:"model,omitempty"`
	Content   string        `json:"content,omitempty"`
	Thinking  string        `json:"thinking,omitempty"`
	Error     string        `json:"error,omitempty"`
	ToolCalls []agyToolCall `json:"tool_calls,omitempty"`
}

type agyToolCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type pendingTool struct {
	callID string
	name   string
}

type agyParser struct {
	pending      []pendingTool
	lastModel    string
	hasOffset    bool
	lastEnd      int64
	needResync   bool
	linesRead    int
	recognized   int
	seededPrefix bool
	seedPath     string
	seedOffset   int64
	seedErr      error
}

func newAgyParser(seedPath string, seedOffset int64) *agyParser {
	return &agyParser{
		seedPath:   seedPath,
		seedOffset: seedOffset,
	}
}

func (p *agyParser) ensureSeeded(atOffset int64) {
	if p.seededPrefix || atOffset <= 0 || p.seedPath == "" {
		return
	}
	p.seededPrefix = true
	pending, err := seedPendingToolsBeforeOffset(p.seedPath, atOffset)
	if err != nil {
		p.seedErr = err
		return
	}
	p.pending = pending
}

func (p *agyParser) resyncPending(atOffset int64) {
	p.needResync = false
	p.seededPrefix = true
	if atOffset <= 0 || p.seedPath == "" {
		p.pending = p.pending[:0]
		return
	}
	pending, err := seedPendingToolsBeforeOffset(p.seedPath, atOffset)
	if err != nil {
		p.seedErr = err
		p.pending = p.pending[:0]
		return
	}
	p.pending = pending
}

func (p *agyParser) parseLineAt(line []byte, start, end int64) ([]adapterprotocol.RawEntry, error) {
	// Detect byte gaps caused by TailJSONL skipping oversized (>10 MiB)
	// records (or rewinding a stale offset to byte 0). Remember the gap
	// across intervening non-GENERIC records until either PLANNER_RESPONSE
	// resets pending tools or GENERIC resyncs from start.
	if !p.hasOffset {
		if start == 0 {
			p.seededPrefix = true
		} else if start != p.seedOffset {
			p.needResync = true
		}
	} else if start > p.lastEnd {
		p.needResync = true
	}
	p.hasOffset = true
	p.lastEnd = end

	entries, err := p.parseLineWithStart(line, start)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		s := start
		entries[i].Start = &s
		entries[i].End = end
	}
	return entries, nil
}

func (p *agyParser) parseLineWithStart(line []byte, start int64) ([]adapterprotocol.RawEntry, error) {
	p.linesRead++
	var rec agyRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return nil, err
	}
	if rec.Type == "" {
		return nil, fmt.Errorf("missing record type")
	}

	ts := parseAgyTime(rec.CreatedAt)

	switch rec.Type {
	case "USER_INPUT":
		p.recognized++
		text := cleanAntigravityUserContent(rec.Content)
		if text == "" {
			return nil, nil
		}
		return []adapterprotocol.RawEntry{adapterruntime.UserEntry(ts, text)}, nil

	case "PLANNER_RESPONSE":
		p.recognized++
		if rec.Model != "" {
			p.lastModel = rec.Model
		}
		// Any previous unfulfilled pending tool calls belong to an earlier turn;
		// replace with this response's batch.
		p.seededPrefix = true
		p.needResync = false
		p.pending = p.pending[:0]

		// Thinking is model-internal reasoning and intentionally excluded from
		// the shared Ledger.
		var entries []adapterprotocol.RawEntry
		if text := strings.TrimSpace(rec.Content); text != "" {
			entries = append(entries, adapterruntime.AssistantEntry(ts, text))
		}
		for i, tc := range rec.ToolCalls {
			if tc.Name == "" {
				continue
			}
			callID := fmt.Sprintf("step-%d-tool-%d", rec.StepIndex, i)
			inputJSON := marshalToolArgs(tc.Args)
			entries = append(entries, adapterruntime.ToolUseWithID(ts, tc.Name, inputJSON, callID))
			p.pending = append(p.pending, pendingTool{callID: callID, name: tc.Name})
		}
		return entries, nil

	case "GENERIC":
		p.recognized++
		// If TailJSONL skipped an oversized (>10 MiB) record between our last
		// parsed record and this GENERIC step, resync pending tool calls from
		// byte start so FIFO pairing (and CommandRedactor CallID lookup) stays
		// exact rather than shifting onto an earlier tool's CallID.
		if p.needResync {
			p.resyncPending(start)
		} else if !p.seededPrefix && len(p.pending) == 0 {
			p.ensureSeeded(start)
		}
		var callID, toolName string
		if len(p.pending) > 0 {
			callID = p.pending[0].callID
			toolName = p.pending[0].name
			p.pending = p.pending[1:]
		} else {
			callID = fmt.Sprintf("step-%d", rec.StepIndex)
		}

		isError := rec.Status == "ERROR" || rec.Error != ""
		output := formatGenericOutput(rec.Content, rec.Error)
		entry := adapterruntime.ToolResultWithID(ts, output, isError, callID)
		entry.ToolName = toolName
		return []adapterprotocol.RawEntry{entry}, nil

	case "SYSTEM_MESSAGE", "CHECKPOINT":
		p.recognized++
		text := strings.TrimSpace(rec.Content)
		if text == "" {
			return nil, nil
		}
		return []adapterprotocol.RawEntry{adapterruntime.SystemEntry(ts, text)}, nil

	case "ERROR_MESSAGE":
		p.recognized++
		text := strings.TrimSpace(rec.Error)
		if text == "" {
			text = strings.TrimSpace(rec.Content)
		}
		if text == "" {
			return nil, nil
		}
		return []adapterprotocol.RawEntry{adapterruntime.SystemEntry(ts, text)}, nil

	default:
		return nil, nil
	}
}

func formatGenericOutput(content, errMsg string) string {
	content = strings.TrimSpace(content)
	errMsg = strings.TrimSpace(errMsg)
	switch {
	case content == "":
		return errMsg
	case errMsg == "" || strings.Contains(content, errMsg):
		return content
	default:
		return content + "\n" + errMsg
	}
}

// cleanAntigravityUserContent extracts the human's actual request when
// Antigravity wraps prompts in Conductor's <USER_REQUEST> and
// <system_instruction> envelope. Plain CLI prompts pass through unchanged.
func cleanAntigravityUserContent(content string) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ""
	}
	const reqOpen = "<USER_REQUEST>"
	const reqClose = "</USER_REQUEST>"
	if strings.HasPrefix(trimmed, reqOpen) {
		rest := trimmed[len(reqOpen):]
		if end := strings.LastIndex(rest, reqClose); end >= 0 {
			inner := stripTagBlocks(rest[:end], "<system_instruction>", "</system_instruction>")
			if cleaned := strings.TrimSpace(inner); cleaned != "" {
				return cleaned
			}
		}
	}
	return trimmed
}

func stripTagBlocks(s, openTag, closeTag string) string {
	for {
		start := strings.Index(s, openTag)
		if start < 0 {
			return s
		}
		after := s[start+len(openTag):]
		end := strings.Index(after, closeTag)
		if end < 0 {
			return s[:start]
		}
		s = s[:start] + after[end+len(closeTag):]
	}
}

// marshalToolArgs normalizes Antigravity's tool argument map, where string
// values are often double-encoded JSON scalars (e.g. "\"ox agent prime\"").
func marshalToolArgs(args map[string]any) string {
	if len(args) == 0 {
		return ""
	}
	normalized := make(map[string]any, len(args))
	for k, v := range args {
		if s, ok := v.(string); ok {
			var decoded any
			if err := json.Unmarshal([]byte(s), &decoded); err == nil {
				normalized[k] = decoded
				continue
			}
		}
		normalized[k] = v
	}
	b, err := json.Marshal(normalized)
	if err != nil {
		return ""
	}
	return string(b)
}

func parseAgyTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	return time.Time{}
}

// seedPendingToolsBeforeOffset scans backward from offset in 64 KiB chunks to
// locate the most recent PLANNER_RESPONSE before offset and count any GENERIC
// results emitted between it and offset. Walking backward makes mid-batch
// resume O(current turn) instead of O(file size), continues past >10 MiB
// records without failing like bufio.Scanner, and returns I/O errors instead
// of silent partial correlation state.
func seedPendingToolsBeforeOffset(path string, offset int64) ([]pendingTool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open transcript for tool pairing: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat transcript for tool pairing: %w", err)
	}
	pos := min(offset, info.Size())
	if pos <= 0 {
		return nil, nil
	}

	var (
		tail          []byte
		tailEnd       []byte
		tailOversized bool
		genericCount  int
	)

	inspectLine := func(line, endSnippet []byte, oversized bool) (pending []pendingTool, done bool) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 && len(endSnippet) == 0 {
			return nil, false
		}
		if oversized {
			recType := detectOversizedRecordType(line)
			if recType == "" {
				recType = detectOversizedRecordType(endSnippet)
			}
			switch recType {
			case "PLANNER_RESPONSE":
				// TailJSONL skips oversized records, so an oversized planner
				// produced no pending tool calls.
				return nil, true
			case "GENERIC":
				genericCount++
			case "USER_INPUT", "SYSTEM_MESSAGE", "CHECKPOINT", "ERROR_MESSAGE":
				// Known non-tool records do not affect pending tool pairing.
			default:
				// Unknown oversized record type: fail closed rather than
				// risking a shifted CallID pair on subsequent GENERIC results.
				return nil, true
			}
			return nil, false
		}
		var probe struct {
			StepIndex int           `json:"step_index"`
			Type      string        `json:"type"`
			ToolCalls []agyToolCall `json:"tool_calls,omitempty"`
		}
		if json.Unmarshal(line, &probe) != nil {
			return nil, false
		}
		switch probe.Type {
		case "PLANNER_RESPONSE":
			var batch []pendingTool
			for i, tc := range probe.ToolCalls {
				if tc.Name == "" {
					continue
				}
				batch = append(batch, pendingTool{
					callID: fmt.Sprintf("step-%d-tool-%d", probe.StepIndex, i),
					name:   tc.Name,
				})
			}
			if genericCount >= len(batch) {
				return nil, true
			}
			return batch[genericCount:], true
		case "GENERIC":
			genericCount++
		}
		return nil, false
	}

	for pos > 0 {
		readStart := max(int64(0), pos-backwardChunkSize)
		chunk := make([]byte, pos-readStart)
		if _, err := f.ReadAt(chunk, readStart); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("read transcript prefix: %w", err)
		}

		lastNL := bytes.LastIndexByte(chunk, '\n')
		if lastNL < 0 {
			// Entire chunk lies inside one line.
			if tailOversized || len(chunk)+len(tail) > maxPrefixLineBytes {
				if !tailOversized {
					tailEnd = suffixBytes(tail, oversizedHeadBytes)
					tailOversized = true
				}
				tail = capBytes(chunk, oversizedHeadBytes)
			} else {
				tail = append(chunk, tail...)
			}
			pos = readStart
			continue
		}

		// Rightmost fragment completes the carried tail line.
		right := chunk[lastNL+1:]
		if len(right) > 0 || len(tail) > 0 {
			oversized := tailOversized || len(right)+len(tail) > maxPrefixLineBytes
			var complete []byte
			var endSnippet []byte
			if oversized {
				if tailOversized {
					endSnippet = tailEnd
				} else {
					endSnippet = suffixBytes(tail, oversizedHeadBytes)
				}
				complete = concatCapped(right, tail, oversizedHeadBytes)
			} else {
				complete = make([]byte, len(right)+len(tail))
				copy(complete, right)
				copy(complete[len(right):], tail)
			}
			if pending, done := inspectLine(complete, endSnippet, oversized); done {
				return pending, nil
			}
		}
		tail = nil
		tailEnd = nil
		tailOversized = false

		// Walk remaining complete lines inside chunk from right to left.
		end := lastNL
		for {
			prevNL := bytes.LastIndexByte(chunk[:end], '\n')
			if prevNL < 0 {
				break
			}
			if pending, done := inspectLine(chunk[prevNL+1:end], nil, false); done {
				return pending, nil
			}
			end = prevNL
		}

		// Slice before the first newline carries over to the next chunk left.
		tail = append([]byte(nil), chunk[:end]...)
		pos = readStart
	}

	if len(tail) > 0 {
		if pending, done := inspectLine(tail, tailEnd, tailOversized); done {
			return pending, nil
		}
	}
	return nil, nil
}

func capBytes(b []byte, limit int) []byte {
	if len(b) > limit {
		b = b[:limit]
	}
	return append([]byte(nil), b...)
}

func suffixBytes(b []byte, limit int) []byte {
	if len(b) > limit {
		b = b[len(b)-limit:]
	}
	return append([]byte(nil), b...)
}

func concatCapped(left, right []byte, limit int) []byte {
	if len(left) >= limit {
		return capBytes(left, limit)
	}
	rem := limit - len(left)
	if len(right) > rem {
		right = right[:rem]
	}
	out := make([]byte, len(left)+len(right))
	copy(out, left)
	copy(out[len(left):], right)
	return out
}

func detectOversizedRecordType(snippet []byte) string {
	for _, recType := range []string{"PLANNER_RESPONSE", "GENERIC", "USER_INPUT", "SYSTEM_MESSAGE", "CHECKPOINT", "ERROR_MESSAGE"} {
		if bytes.Contains(snippet, []byte(`"type":"`+recType+`"`)) || bytes.Contains(snippet, []byte(`"type": "`+recType+`"`)) {
			return recType
		}
	}
	return ""
}

func newAgyScanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	return s
}

func handleRead(p adapterprotocol.ReadParams) (*adapterprotocol.ReadResult, error) {
	entries, meta, err := readAntigravityFile(p.SessionFile)
	if err != nil {
		return nil, err
	}
	return &adapterprotocol.ReadResult{Entries: entries, Metadata: meta}, nil
}

func handleReadMetadata(p adapterprotocol.ReadParams) (*adapterprotocol.ReadMetadataResult, error) {
	meta, err := extractAntigravityMetadata(p.SessionFile)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return &adapterprotocol.ReadMetadataResult{}, nil
	}
	return &adapterprotocol.ReadMetadataResult{
		AgentVersion: meta.AgentVersion,
		Model:        meta.Model,
	}, nil
}

func readAntigravityFile(path string) ([]adapterprotocol.RawEntry, *adapterprotocol.SessionMetadata, error) {
	parser := newAgyParser(path, 0)
	entries, _, err := adapterruntime.TailJSONLAt(path, 0, parser.parseLineAt)
	if err != nil {
		return nil, nil, err
	}
	if parser.seedErr != nil {
		return nil, nil, parser.seedErr
	}
	if parser.linesRead > 0 && len(entries) == 0 && parser.recognized == 0 {
		return nil, nil, fmt.Errorf("antigravity transcript had %d records but produced no entries — parser may not match file format", parser.linesRead)
	}
	return entries, buildSessionMetadata(parser.lastModel), nil
}

func readAntigravityFromOffset(path string, offset int64) ([]adapterprotocol.RawEntry, int64, error) {
	return readAntigravityPage(path, offset, defaultReadPageLimit)
}

// readAntigravityPage reads complete records from offset while keeping the
// serialized response under limit bytes, stamping every emitted RawEntry with
// its byte Start/End positions so pause-window checks operate on exact offsets.
func readAntigravityPage(path string, offset, limit int64) ([]adapterprotocol.RawEntry, int64, error) {
	seedOffset := offset
	if seedOffset > 0 && !endsAtNewline(path, seedOffset) {
		// TailJSONLUntilAt rewinds non-boundary offsets to byte 0.
		seedOffset = 0
	}
	parser := newAgyParser(path, seedOffset)
	room := limit - responseFramingBytes
	var used int64

	parse := func(line []byte, start, end int64) ([]adapterprotocol.RawEntry, error) {
		entries, err := parser.parseLineAt(line, start, end)
		if err != nil {
			return nil, err
		}
		if room > 0 {
			if n := responseBytes(entries); n > room {
				entries = omitOversizedRecord(entries)
				log.Printf("read-from-offset: a %d-byte record exceeds the %d-byte response budget; its text is replaced by a gap marker", n, room)
			}
		}
		return entries, nil
	}
	fits := func(entries []adapterprotocol.RawEntry) bool {
		if room <= 0 {
			return true
		}
		n := responseBytes(entries)
		if used+n > room {
			return false
		}
		used += n
		return true
	}

	entries, newOffset, err := adapterruntime.TailJSONLUntilAt(path, offset, parse, fits)
	if err != nil {
		return nil, offset, err
	}
	if parser.seedErr != nil {
		return nil, offset, parser.seedErr
	}
	return entries, newOffset, nil
}

func endsAtNewline(path string, offset int64) bool {
	if offset <= 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var b [1]byte
	if _, err := f.ReadAt(b[:], offset-1); err != nil {
		return false
	}
	return b[0] == '\n'
}

func responseBytes(entries []adapterprotocol.RawEntry) int64 {
	var w countingWriter
	enc := json.NewEncoder(&w)
	enc.SetEscapeHTML(false)
	for i := range entries {
		_ = enc.Encode(&entries[i])
	}
	return w.n
}

type countingWriter struct{ n int64 }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	return len(p), nil
}

func omitOversizedRecord(entries []adapterprotocol.RawEntry) []adapterprotocol.RawEntry {
	out := make([]adapterprotocol.RawEntry, len(entries))
	for i, e := range entries {
		if e.Content != "" {
			e.Content = omittedRecordText
		}
		if e.ToolInput != "" {
			e.ToolInput = omittedRecordText
		}
		if e.ToolOutput != "" {
			e.ToolOutput = omittedRecordText
		}
		out[i] = e
	}
	return out
}

func extractAntigravityMetadata(path string) (*adapterprotocol.SessionMetadata, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open session file: %w", err)
	}
	defer func() { _ = f.Close() }()

	scanner := newAgyScanner(f)
	var model string
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var probe struct {
			Model string `json:"model,omitempty"`
		}
		if err := json.Unmarshal(line, &probe); err == nil && probe.Model != "" {
			model = probe.Model
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error scanning session metadata: %w", err)
	}
	return buildSessionMetadata(model), nil
}

func buildSessionMetadata(model string) *adapterprotocol.SessionMetadata {
	ver := strings.TrimSpace(os.Getenv("ANTIGRAVITY_LS_VERSION"))
	if model == "" && ver == "" {
		return &adapterprotocol.SessionMetadata{}
	}
	return &adapterprotocol.SessionMetadata{
		AgentVersion: ver,
		Model:        model,
	}
}

type sessionCandidate struct {
	path    string
	modTime time.Time
}

// findAntigravitySession locates the Antigravity transcript for this repo.
//
// Strict repository ownership (VERIA-83):
//   - Every candidate returned from scanning must be backed by a
//     conversation_summaries.db row whose workspace_uris strictly belong to
//     repoRoot and whose parent_conversation_id is empty (top-level session).
//   - When agentSessionID is supplied (e.g. from ANTIGRAVITY_CONVERSATION_ID or
//     a hook payload), we still check conversation_summaries.db: if a row exists
//     and points at a different repository, we refuse it instead of crossing
//     repositories. Only if the DB has not flushed the new row yet is an
//     explicit agentSessionID accepted directly.
func findAntigravitySession(repoRoot, agentID, since, agentSessionID string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil && os.Getenv("ANTIGRAVITY_APP_DATA_DIR") == "" {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}
	appDirs := antigravitypaths.AppDataDirs(home)
	if len(appDirs) == 0 {
		return "", errNoTranscript
	}

	if agentSessionID != "" {
		return findByConversationID(appDirs, repoRoot, agentSessionID)
	}

	if repoRoot == "" {
		return "", fmt.Errorf("repo_root is required when session ID is not provided")
	}

	var sinceTime time.Time
	if since != "" {
		if t, err := time.Parse(time.RFC3339Nano, since); err == nil {
			sinceTime = t
		}
	}

	var candidates []sessionCandidate
	var probeErrs []error
	seen := make(map[string]bool)

	for _, appDir := range appDirs {
		summaries, listErr := antigravitypaths.ListSummaries(appDir)
		if listErr != nil {
			probeErrs = append(probeErrs, listErr)
			continue
		}
		for _, s := range summaries {
			if s.IsSubagent() {
				continue
			}
			if !antigravitypaths.WorkspacesMatchRepo(s.WorkspacePaths, repoRoot) {
				continue
			}
			tPath, pathErr := antigravitypaths.TranscriptPath(appDir, s.ConversationID)
			if pathErr != nil || seen[tPath] {
				continue
			}
			if symErr := antigravitypaths.ValidateTranscriptNoSymlink(appDir, tPath); symErr != nil {
				continue
			}
			info, statErr := os.Stat(tPath)
			if errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			if statErr != nil {
				probeErrs = append(probeErrs, statErr)
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			modTime := info.ModTime()
			if !sinceTime.IsZero() && !modTime.After(sinceTime) {
				continue
			}
			seen[tPath] = true
			candidates = append(candidates, sessionCandidate{path: tPath, modTime: modTime})
		}
	}

	if len(candidates) == 0 {
		if len(probeErrs) > 0 {
			return "", errors.Join(probeErrs...)
		}
		return "", errNoTranscript
	}

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].modTime.After(candidates[j].modTime)
	})

	if agentID != "" {
		for _, c := range candidates {
			if fileContains(c.path, agentID) {
				return c.path, nil
			}
		}
		// Never fall back to an arbitrary sibling conversation when live
		// capture requested a specific agentID without a native session ID.
		return "", errNoTranscript
	}

	return candidates[0].path, nil
}

func findByConversationID(appDirs []string, repoRoot, conversationID string) (string, error) {
	if err := antigravitypaths.ValidateConversationID(conversationID); err != nil {
		return "", err
	}

	var foreignErr error
	for _, appDir := range appDirs {
		tPath, err := antigravitypaths.TranscriptPath(appDir, conversationID)
		if err != nil {
			continue
		}
		if err := antigravitypaths.ValidateTranscriptNoSymlink(appDir, tPath); err != nil {
			return "", err
		}
		info, statErr := os.Stat(tPath)
		if errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return "", fmt.Errorf("stat transcript %s: %w", tPath, statErr)
		}
		if !info.Mode().IsRegular() {
			continue
		}

		// Verify workspace ownership strictly from conversation_summaries.db
		// before accepting a transcript for capture (VERIA-83). If the summary
		// row has not been flushed yet or lacks workspace paths, defer with
		// errNoTranscript rather than trusting unverified ownership.
		if repoRoot != "" {
			summary, found, dbErr := antigravitypaths.LookupSummary(appDir, conversationID)
			if dbErr != nil {
				return "", fmt.Errorf("verify workspace ownership: %w", dbErr)
			}
			if !found {
				continue
			}
			if summary.HasInvalidWorkspace {
				foreignErr = fmt.Errorf("antigravity session %s has unverified workspace metadata", conversationID)
				continue
			}
			if len(summary.WorkspacePaths) == 0 {
				continue
			}
			if !antigravitypaths.WorkspacesMatchRepo(summary.WorkspacePaths, repoRoot) {
				foreignErr = fmt.Errorf("antigravity session %s belongs to workspace %v, outside %s", conversationID, summary.WorkspacePaths, repoRoot)
				continue
			}
		}
		return tPath, nil
	}

	if foreignErr != nil {
		return "", foreignErr
	}
	return "", errNoTranscript
}

func fileContains(path, needle string) bool {
	if needle == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()

	want := []byte(needle)
	scanner := newAgyScanner(f)
	for scanner.Scan() {
		if bytes.Contains(scanner.Bytes(), want) {
			return true
		}
	}
	return false
}

// session.go handles Factory Droid session reading, parsing, and discovery.
//
// Droid stores sessions as JSONL in ~/.factory/sessions/<project-slug>/<uuid>.jsonl
// (confirmed against a real droid 0.126.0 install; NOT ~/.factory/projects/,
// which does not exist on a real machine). Each JSONL line has a top-level
// "type" field:
//   - "session_start": first line, contains session metadata (id, title, cwd)
//   - "message": all subsequent lines, wraps a nested "message" object with
//     role (user/assistant) and content (array of blocks: text, thinking,
//     tool_use, tool_result, image)
//
// Companion metadata lives in <uuid>.settings.json alongside the JSONL file.
//
// The project slug is a "-"-joined form of the cwd (e.g. cwd
// "/Users/dev/project" -> slug "-Users-dev-project"), confirmed by inspecting
// real session_start.cwd values against their containing directory names. The
// algorithm is not documented by Factory, so this adapter does not reconstruct
// it: it scans project directories and matches on the session_start entry's
// "cwd" field, which is robust even if the slug scheme changes.
//
// Format reference: https://docs.factory.ai
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

type sessionCandidate struct {
	path    string
	modTime time.Time
}

func handleRead(p adapterprotocol.ReadParams) (*adapterprotocol.ReadResult, error) {
	entries, meta, err := readSessionFile(p.SessionFile)
	if err != nil {
		return nil, err
	}
	return &adapterprotocol.ReadResult{
		Entries:  entries,
		Metadata: meta,
	}, nil
}

func handleReadMetadata(p adapterprotocol.ReadParams) (*adapterprotocol.ReadMetadataResult, error) {
	meta := &adapterprotocol.ReadMetadataResult{}

	// check companion .settings.json for model info
	settingsPath := strings.TrimSuffix(p.SessionFile, ".jsonl") + ".settings.json"
	if data, err := os.ReadFile(settingsPath); err == nil {
		var companion companionSettings
		if json.Unmarshal(data, &companion) == nil {
			meta.Model = companion.Model
		}
	}

	// scan JSONL for version from session_start
	f, err := os.Open(p.SessionFile)
	if err != nil {
		return meta, nil
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 10*1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var entry droidEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		if entry.Type == "session_start" && entry.Version > 0 {
			meta.AgentVersion = fmt.Sprintf("%d", entry.Version)
			break
		}
	}

	return meta, nil
}

func readSessionFile(path string) ([]adapterprotocol.RawEntry, *adapterprotocol.SessionMetadata, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open session file: %w", err)
	}
	defer func() { _ = f.Close() }()

	var entries []adapterprotocol.RawEntry
	meta := &adapterprotocol.SessionMetadata{}
	scanner := bufio.NewScanner(f)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 10*1024*1024)

	// check companion settings for model
	settingsPath := strings.TrimSuffix(path, ".jsonl") + ".settings.json"
	if data, err := os.ReadFile(settingsPath); err == nil {
		var companion companionSettings
		if json.Unmarshal(data, &companion) == nil {
			meta.Model = companion.Model
		}
	}

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		parsed, err := parseLine(line)
		if err != nil {
			continue
		}
		entries = append(entries, parsed...)

		// extract version from session_start
		if meta.AgentVersion == "" {
			var raw droidEntry
			if json.Unmarshal(line, &raw) == nil && raw.Type == "session_start" && raw.Version > 0 {
				meta.AgentVersion = fmt.Sprintf("%d", raw.Version)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, nil, fmt.Errorf("error reading session file: %w", err)
	}

	return entries, meta, nil
}

// readFromOffset resumes a droid transcript at a byte offset using the shared
// JSONL tail reader (pkg/adapterruntime.TailJSONL). The hand-rolled version
// this replaced advanced the offset to the file's current size on every call,
// which acknowledges bytes that were never parsed: droid writes its transcript
// incrementally, so the final line read mid-write is frequently partial, and
// advancing past it silently drops the rest of that turn once droid finishes
// writing it. TailJSONL stops at the last complete newline instead.
func readFromOffset(path string, offset int64) ([]adapterprotocol.RawEntry, int64, error) {
	return adapterruntime.TailJSONL(path, offset, parseLine)
}

// droidSessionsDir returns the base sessions directory for Droid. It is a
// function (not an inlined join) so tests can exercise the real lookup path
// against a fixture tree via t.Setenv("HOME", ...) instead of only testing
// helpers like projectDirMatchesRepo in isolation — the gap that let this
// adapter ship pointed at a directory ("projects") Droid never wrote.
func droidSessionsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}
	return filepath.Join(home, ".factory", "sessions"), nil
}

// errNoTranscript marks a lookup that completed and found no transcript:
// none exists yet. find-session answers it with an empty result, which ox
// tells apart from a lookup that failed or a transcript that was refused.
// Across the process boundary an error is only text, so it could not tell them.
var errNoTranscript = errors.New("not found")

// lookupMiss builds the error for a search that found nothing usable. With no
// probe failures every location was examined, so the miss is a verified
// absence. Otherwise a location could not be read and the transcript may sit
// there, so the failures are returned and the miss is never called absence.
func lookupMiss(probeErrs []error, msg string) error {
	if err := errors.Join(probeErrs...); err != nil {
		return fmt.Errorf("%s (search incomplete): %w", msg, err)
	}
	return fmt.Errorf("%s: %w", msg, errNoTranscript)
}

// findSessionFile locates a Droid session file for the given repo.
// Since the project slug algorithm is undocumented, we scan all project
// directories and match on the session_start cwd field.
func findSessionFile(repoRoot, agentID, since, agentSessionID string) (string, int64, error) {
	projectsDir, err := droidSessionsDir()
	if err != nil {
		return "", 0, err
	}

	// failures other than not-exist; they matter only if nothing usable is found
	var probeErrs []error

	// direct lookup via session UUID across all project dirs
	if agentSessionID != "" {
		if err := adapterruntime.ValidateSessionID(agentSessionID); err != nil {
			return "", 0, err
		}
		path, err := findSessionByUUID(projectsDir, agentSessionID)
		if err != nil {
			probeErrs = append(probeErrs, err)
		} else if path != "" {
			sinceTime := parseSince(since)
			offset := findStartOffset(path, sinceTime)
			return path, offset, nil
		}
	}

	sinceTime := parseSince(since)

	// find project dirs that match this repo root
	projectDir, err := findProjectDirForRepo(projectsDir, repoRoot)
	if err != nil {
		probeErrs = append(probeErrs, err)
	}
	if projectDir == "" {
		return "", 0, lookupMiss(probeErrs, fmt.Sprintf("no sessions for project %s", repoRoot))
	}

	candidates, err := collectCandidates(projectDir, sinceTime)
	if len(candidates) == 0 {
		return "", 0, lookupMiss(append(probeErrs, err), fmt.Sprintf("no sessions modified after %v", since))
	}

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].modTime.After(candidates[j].modTime)
	})

	if agentID == "" {
		return candidates[0].path, 0, nil
	}

	for _, c := range candidates {
		if sessionContainsAgentID(c.path, agentID) {
			offset := findStartOffset(c.path, sinceTime)
			return c.path, offset, nil
		}
	}

	return candidates[0].path, 0, nil
}

// findSessionByUUID searches all project dirs for a session file matching the
// UUID. It returns "" with a nil error only when every project dir was checked.
func findSessionByUUID(projectsDir, uuid string) (string, error) {
	target := uuid + ".jsonl"
	projectDirs, err := os.ReadDir(projectsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", fmt.Errorf("read droid sessions dir: %w", err)
	}
	var probeErrs []error
	for _, d := range projectDirs {
		if !d.IsDir() {
			continue
		}
		candidate := filepath.Join(projectsDir, d.Name(), target)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			probeErrs = append(probeErrs, err)
		}
	}
	return "", errors.Join(probeErrs...)
}

// findProjectDirForRepo scans project directories to find one whose sessions
// were created from the given repo root. Checks the session_start cwd field.
// It returns "" with a nil error only when every project dir that could be the
// repo's was checked.
//
// Strictness rule: a dir whose owner could not be read still blocks absence
// when its name could encode the repo (it may be the repo's own bucket), and is
// skipped when the name cannot (see slugCouldEncode). A readable header naming
// another cwd already settles a dir as another repo's. The by-uuid probe is
// stricter: a file named for the requested session blocks wherever it sits.
func findProjectDirForRepo(projectsDir, repoRoot string) (string, error) {
	dirs, err := os.ReadDir(projectsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", fmt.Errorf("read droid sessions dir: %w", err)
	}

	var probeErrs []error
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dirPath := filepath.Join(projectsDir, d.Name())
		matches, err := projectDirMatchesRepo(dirPath, repoRoot)
		if matches {
			return dirPath, nil
		}
		if err != nil {
			if !slugCouldEncode(d.Name(), repoRoot) {
				// no ids to log: slugs and paths are private
				slog.Debug("droid_lookup_skipped_unrelated_bucket", "reason", "name_cannot_encode_repo")
				continue
			}
			probeErrs = append(probeErrs, err)
		}
	}
	return "", errors.Join(probeErrs...)
}

// slugCouldEncode reports whether a project dir name could be Droid's slug for
// repoRoot. Droid joins the cwd's components with "-" but does not document the
// exact algorithm, so the comparison keeps only letters and digits: any
// substitution of separator characters still compares equal, and only a name
// that spells different path components is ruled out. Either side being a
// prefix of the other is kept as a possible match, since a long slug may be
// truncated. When in doubt the answer is true, because ruling a dir out lets
// a lookup claim absence without reading it.
func slugCouldEncode(name, repoRoot string) bool {
	slug := slugSkeleton(name)
	if slug == "" {
		return true
	}
	candidates := []string{repoRoot}
	if resolved, err := filepath.EvalSymlinks(repoRoot); err == nil {
		candidates = append(candidates, resolved)
	}
	for _, candidate := range candidates {
		repo := slugSkeleton(candidate)
		if repo == "" || strings.HasPrefix(repo, slug) || strings.HasPrefix(slug, repo) {
			return true
		}
	}
	return false
}

// slugSkeleton lowercases s and drops everything but letters and digits.
func slugSkeleton(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// projectDirMatchesRepo checks if any session in the dir has a session_start
// cwd matching the repo root. The first readable cwd decides the dir, as one
// slug dir holds one project. An unreadable session only surfaces as an error
// when nothing in the dir could decide it, since it might be the repo's.
func projectDirMatchesRepo(dirPath, repoRoot string) (bool, error) {
	entries, err := os.ReadDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("read droid project dir: %w", err)
	}

	var probeErrs []error
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(dirPath, e.Name())
		cwd, err := readSessionCWD(path)
		if err != nil {
			probeErrs = append(probeErrs, err)
			continue
		}
		if cwd != "" {
			// normalize trailing slashes and resolve symlinks for comparison
			cleanCwd := filepath.Clean(cwd)
			cleanRepo := filepath.Clean(repoRoot)
			if resolved, err := filepath.EvalSymlinks(cleanCwd); err == nil {
				cleanCwd = resolved
			}
			if resolved, err := filepath.EvalSymlinks(cleanRepo); err == nil {
				cleanRepo = resolved
			}
			return cleanCwd == cleanRepo, nil
		}
	}
	return false, errors.Join(probeErrs...)
}

// readSessionCWD reads the cwd from the first session_start line. A file that
// vanished since its dir was listed reads as no cwd, not as a failure.
func readSessionCWD(path string) (string, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", fmt.Errorf("read droid session header: %w", err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	buf := make([]byte, 0, 16*1024)
	scanner.Buffer(buf, 1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var entry struct {
			Type string `json:"type"`
			CWD  string `json:"cwd"`
		}
		if json.Unmarshal(line, &entry) == nil && entry.Type == "session_start" {
			return entry.CWD, nil
		}
		// session_start should be the first line; stop after first valid entry
		break
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("read droid session header %s: %w", path, err)
	}
	return "", nil
}

// collectCandidates lists the dir's sessions modified after sinceTime. The
// error reports entries it could not inspect; the caller weighs it only when
// no candidate was found.
func collectCandidates(projectDir string, sinceTime time.Time) ([]sessionCandidate, error) {
	dirEntries, err := os.ReadDir(projectDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("read droid project dir: %w", err)
	}

	var candidates []sessionCandidate
	var probeErrs []error
	for _, entry := range dirEntries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			// one removed since the listing holds nothing to find
			if !errors.Is(err, fs.ErrNotExist) {
				probeErrs = append(probeErrs, err)
			}
			continue
		}
		if !sinceTime.IsZero() && !info.ModTime().After(sinceTime) {
			continue
		}
		candidates = append(candidates, sessionCandidate{
			path:    filepath.Join(projectDir, entry.Name()),
			modTime: info.ModTime(),
		})
	}
	return candidates, errors.Join(probeErrs...)
}

func sessionContainsAgentID(path, agentID string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)

	for scanner.Scan() {
		if strings.Contains(scanner.Text(), agentID) {
			return true
		}
	}
	return false
}

// findStartOffset locates the byte offset where entries after sinceTime begin.
func findStartOffset(path string, sinceTime time.Time) int64 {
	if sinceTime.IsZero() {
		return 0
	}
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)

	var offset int64
	for scanner.Scan() {
		line := scanner.Bytes()
		var entry struct {
			Timestamp string `json:"timestamp"`
		}
		if json.Unmarshal(line, &entry) == nil && entry.Timestamp != "" {
			if t, err := time.Parse(time.RFC3339Nano, entry.Timestamp); err == nil {
				if t.After(sinceTime) {
					return offset
				}
			}
		}
		offset += int64(len(line)) + 1 // +1 for newline
	}
	return offset
}

func parseSince(since string) time.Time {
	if since == "" {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339, since)
	return t
}

// --- line parsing ---

func parseTS(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// parseLine converts a single JSONL line into adapter entries.
// Droid uses two top-level types: "session_start" (metadata, skipped) and
// "message" (conversation turns with nested message.role and message.content).
func parseLine(line []byte) ([]adapterprotocol.RawEntry, error) {
	var raw droidEntry
	if err := json.Unmarshal(line, &raw); err != nil {
		return nil, err
	}

	if raw.Type != "message" || raw.Message == nil {
		return nil, nil
	}

	switch raw.Message.Role {
	case "user":
		return parseUserMessage(&raw)
	case "assistant":
		return parseAssistantMessage(&raw)
	default:
		return nil, nil
	}
}

func parseUserMessage(raw *droidEntry) ([]adapterprotocol.RawEntry, error) {
	ts := parseTS(raw.Timestamp)
	text := extractTextFromContent(raw.Message.Content)
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, nil
	}
	return []adapterprotocol.RawEntry{adapterruntime.UserEntry(ts, trimmed)}, nil
}

func parseAssistantMessage(raw *droidEntry) ([]adapterprotocol.RawEntry, error) {
	ts := parseTS(raw.Timestamp)

	var blocks []droidBlock
	blockData, err := json.Marshal(raw.Message.Content)
	if err != nil {
		return nil, nil
	}
	if err := json.Unmarshal(blockData, &blocks); err != nil {
		return nil, nil
	}

	var entries []adapterprotocol.RawEntry
	for _, block := range blocks {
		switch block.Type {
		case "text":
			if block.Text != "" {
				entries = append(entries, adapterruntime.AssistantEntry(ts, block.Text))
			}
		case "tool_use":
			inputJSON, _ := json.Marshal(block.Input)
			entries = append(entries, adapterruntime.ToolUseEntry(ts, block.Name, string(inputJSON)))
		case "tool_result":
			// tool_result blocks in Droid contain the result content inline
			if block.Content != "" {
				entries = append(entries, adapterruntime.ToolResultEntry(ts, block.Content, block.IsError))
			}
		case "thinking":
			// Reasoning is deliberately never recorded, for any agent — it is
			// where a model quotes its own system prompt back, and a Ledger is
			// shared with teammates. This case exists so the drop is a decision
			// rather than a block type nobody happened to handle: droidBlock
			// parses Thinking, so the next reader of this switch would
			// reasonably assume it was an oversight.
		}
	}

	return entries, nil
}

// extractTextFromContent pulls text from a content array (used for user messages).
func extractTextFromContent(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if block["type"] == "text" {
				if text, ok := block["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// --- types ---

// droidEntry represents a top-level JSONL line from a Droid session.
// Type is "session_start" for the first line, "message" for conversation turns.
type droidEntry struct {
	Type      string        `json:"type"`
	ID        string        `json:"id"`
	Timestamp string        `json:"timestamp"`
	ParentID  string        `json:"parentId,omitempty"`
	Message   *droidMessage `json:"message,omitempty"`
	// session_start fields
	Title   string `json:"title,omitempty"`
	CWD     string `json:"cwd,omitempty"`
	Version int    `json:"version,omitempty"`
}

// droidMessage is the nested message object inside a "message" entry.
type droidMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// droidBlock represents a content block inside message.content[].
type droidBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

// companionSettings is the <uuid>.settings.json file alongside each session.
type companionSettings struct {
	Model string `json:"model"`
}

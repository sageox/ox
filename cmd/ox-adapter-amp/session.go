// session.go handles Amp session reading, parsing, discovery, and types.
//
// Current Amp does not persist conversation transcripts to disk. The
// `ox-bridge` Bun plugin (installed by install-hooks into a project's
// .amp/plugins/) writes a JSONL sidecar per thread to
// ~/.cache/amp/ox-sessions/<thread-id>.jsonl as Amp emits plugin
// lifecycle events. This file is what the adapter discovers and tails.
//
// Each line is a JSON object with "type" field: "user", "assistant",
// "tool_use", "tool_result", "system", or "session_meta". Tool entries
// use "tool_name", "tool_input", and "call_id" for correlation. Session
// metadata (model, agent_version) is in a "session_meta" entry.
//
// For users on the legacy pre-2026 Amp (which wrote
// ~/.amp/sessions/*.jsonl directly), the discovery path falls back to
// the old location so existing installs keep working.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

// --- types ---

type ampEntry struct {
	Type         string `json:"type"`
	EntryType    string `json:"entry_type,omitempty"`
	Timestamp    string `json:"timestamp"`
	Content      string `json:"content"`
	ToolName     string `json:"tool_name,omitempty"`
	ToolInput    string `json:"tool_input,omitempty"`
	CallID       string `json:"call_id,omitempty"`
	IsError      bool   `json:"is_error,omitempty"`
	Model        string `json:"model,omitempty"`
	AgentVersion string `json:"agent_version,omitempty"`
	CaptureFrom  *int64 `json:"capture_from,omitempty"`
}

// --- session reading ---

func handleRead(p adapterprotocol.ReadParams) (*adapterprotocol.ReadResult, error) {
	entries, err := readAmpFile(p.SessionFile)
	if err != nil {
		return nil, err
	}
	meta := extractAmpMetadata(p.SessionFile)
	return &adapterprotocol.ReadResult{Entries: entries, Metadata: meta}, nil
}

func handleReadMetadata(p adapterprotocol.ReadParams) (*adapterprotocol.ReadMetadataResult, error) {
	meta := extractAmpMetadata(p.SessionFile)
	if meta == nil {
		return &adapterprotocol.ReadMetadataResult{}, nil
	}
	return &adapterprotocol.ReadMetadataResult{
		AgentVersion: meta.AgentVersion,
		Model:        meta.Model,
	}, nil
}

func readAmpFile(path string) ([]adapterprotocol.RawEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open session file: %w", err)
	}
	defer f.Close()

	var entries []adapterprotocol.RawEntry
	scanner := bufio.NewScanner(f)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 10*1024*1024)
	var end int64 // just past the line the scanner last returned
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		advance, token, err := bufio.ScanLines(data, atEOF)
		end += int64(advance)
		return advance, token, err
	})

	for start := end; scanner.Scan(); start = end {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		parsed, err := parseAmpJSONLLineAt(line, start, end)
		if err != nil {
			return nil, err
		}
		entries = append(entries, parsed...)
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading session file: %w", err)
	}

	return entries, nil
}

// The bridge sets this only for its SessionEnd child, scoped to one thread.
const envAmpEndOffset = "OX_AMP_END_OFFSET"

// readAmpFromOffset resumes a tail read of the ox-bridge JSONL sidecar at
// offset. Delegates to the shared adapterruntime.TailJSONL rather than a
// private seek-and-scan loop: the private version this replaced advanced
// the offset to the file's current size even when the final line was a
// partial write-in-progress, silently losing the rest of that turn once
// the agent finished writing it. TailJSONL stops at the last complete
// newline instead.
func readAmpFromOffset(path string, offset int64) ([]adapterprotocol.RawEntry, int64, error) {
	var parseErr error
	parse := func(line []byte, start, end int64) ([]adapterprotocol.RawEntry, error) {
		entries, err := parseAmpJSONLLineAt(line, start, end)
		if err != nil {
			// The shared tail reader skips parser errors. An incompatible
			// consumer must instead retain its cursor for the upgraded writer.
			parseErr = err
		}
		return entries, err
	}
	if tid, value, ok := strings.Cut(os.Getenv(envAmpEndOffset), ":"); ok && filepath.Base(path) == tid+".jsonl" {
		limit, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, offset, fmt.Errorf("invalid Amp session end offset")
		}
		entries, last, err := adapterruntime.TailJSONLThroughAt(path, offset, limit, parse)
		if parseErr != nil {
			return nil, offset, parseErr
		}
		if err != nil {
			return nil, offset, err
		}
		if last != limit {
			return nil, offset, errors.New("incomplete record at Amp session end")
		}
		return entries, last, nil
	}
	entries, next, err := adapterruntime.TailJSONLAt(path, offset, parse)
	if parseErr != nil {
		return nil, offset, parseErr
	}
	// Check after reading: a read already in flight when the bridge starts
	// its stop can see the following prompt too. Leave the cursor untouched
	// for the hook's bounded drain. Outlive its four-minute timeout, but
	// don't strand a thread if the plugin process dies without cleanup.
	if err == nil && next > offset {
		if info, statErr := os.Stat(path + ".ending"); statErr == nil && time.Since(info.ModTime()) < 5*time.Minute {
			return nil, offset, nil
		}
	}
	return entries, next, err
}

// parseAmpJSONLLine adapts parseAmpLine (single entry-or-nil, no error) to
// adapterruntime.LineParser's (zero-or-more entries, error) shape.
func parseAmpJSONLLine(line []byte) ([]adapterprotocol.RawEntry, error) {
	entry := parseAmpLine(line)
	if entry == nil {
		return nil, nil
	}
	if entry.CaptureFrom != nil {
		date := os.Getenv("OX_PROTOCOL_DATE")
		if _, err := time.Parse(time.DateOnly, date); err != nil || date < adapterprotocol.DeferredCaptureProtocolDate {
			return nil, fmt.Errorf("deferred Amp capture requires an ox writer with protocol revision %s or newer; upgrade ox and its adapters together", adapterprotocol.DeferredCaptureProtocolDate)
		}
	}
	return []adapterprotocol.RawEntry{*entry}, nil
}

// parseAmpJSONLLineAt also says where the record lies, which is how ox drops
// the turns a thread took in another project.
func parseAmpJSONLLineAt(line []byte, start, end int64) ([]adapterprotocol.RawEntry, error) {
	entries, err := parseAmpJSONLLine(line)
	for i := range entries {
		entries[i].Start, entries[i].End = &start, end
	}
	return entries, err
}

func parseTS(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func parseAmpLine(line []byte) *adapterprotocol.RawEntry {
	var raw ampEntry
	if err := json.Unmarshal(line, &raw); err != nil {
		return nil
	}
	if raw.Type == "reconciled" {
		if raw.CaptureFrom == nil {
			return nil
		}
		raw.Type = raw.EntryType
	}

	ts := parseTS(raw.Timestamp)
	var entry adapterprotocol.RawEntry

	switch raw.Type {
	case "user":
		if raw.Content == "" {
			return nil
		}
		entry = adapterruntime.UserEntry(ts, raw.Content)

	case "assistant":
		if raw.Content == "" {
			return nil
		}
		entry = adapterruntime.AssistantEntry(ts, raw.Content)

	case "tool_use":
		entry = adapterruntime.ToolUseWithID(ts, raw.ToolName, raw.ToolInput, raw.CallID)

	case "tool_result":
		entry = adapterruntime.ToolResultWithID(ts, raw.Content, raw.IsError, raw.CallID)

	case "system":
		if raw.Content == "" {
			return nil
		}
		entry = adapterruntime.SystemEntry(ts, raw.Content)
	default:
		return nil
	}

	entry.CaptureFrom = raw.CaptureFrom
	return &entry
}

// --- session discovery ---

// ampSessionsDirs returns the candidate sessions directories in priority
// order. The first existing directory wins. New installs use
// ~/.cache/amp/ox-sessions/ (written by the ox-bridge plugin); legacy
// installs (pre-2026 Amp) used ~/.amp/sessions/ directly.
func ampSessionsDirs(home string) []string {
	return []string{
		filepath.Join(home, ".cache", "amp", "ox-sessions"),
		filepath.Join(home, ".amp", "sessions"),
	}
}

// ampThreadID reduces a native session id to the thread id the ox-bridge
// sidecar is named by. Amp exports a thread to the agent as AMP_THREAD_URL
// (https://ampcode.com/threads/T-…), and ox records that URL as the native
// session id, so it is what comes back for lookup (sageox/ox#1314). A bare
// thread id passes through; anything else is returned as given, for
// ValidateSessionID to judge.
func ampThreadID(id string) string {
	return adapterruntime.AmpThreadID(id)
}

// errNoTranscript marks a lookup that completed and found no transcript: none
// exists yet. find-session answers it with an empty result, which ox tells
// apart from a lookup that failed or a transcript that was refused. Across
// the process boundary an error is only text, so it could not tell them.
var errNoTranscript = errors.New("not found")

func findAmpSession(repoRoot, agentID, since, agentSessionID string) (string, error) {
	if err := adapterruntime.ValidateSessionSource(adapterName, "", agentSessionID, repoRoot); err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}

	dirs := ampSessionsDirs(home)

	threadID := ampThreadID(agentSessionID)
	// Search both locations, but never substitute a different thread. A
	// location that could not be inspected may hold this thread's sidecar, so
	// its error stands against absence unless the other location has it.
	var probeErrs []error
	for _, d := range dirs {
		direct := filepath.Join(d, threadID+".jsonl")
		_, err := os.Stat(direct)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			probeErrs = append(probeErrs, err)
			continue
		}
		if err := adapterruntime.ValidateSessionSource(adapterName, direct, agentSessionID, repoRoot); err != nil {
			return "", err
		}
		return direct, nil
	}
	if len(probeErrs) > 0 {
		return "", fmt.Errorf("inspect sidecar for thread %s: %w", threadID, errors.Join(probeErrs...))
	}
	return "", fmt.Errorf("no sidecar for thread %s in %s: %w", threadID, strings.Join(dirs, ", "), errNoTranscript)
}

func extractAmpMetadata(path string) *adapterprotocol.SessionMetadata {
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
		var raw ampEntry
		if err := json.Unmarshal(scanner.Bytes(), &raw); err != nil {
			continue
		}
		if raw.Type == "session_meta" {
			if raw.Model != "" {
				meta.Model = raw.Model
			}
			if raw.AgentVersion != "" {
				meta.AgentVersion = raw.AgentVersion
			}
			break
		}
	}

	if meta.AgentVersion == "" && meta.Model == "" {
		return nil
	}
	return meta
}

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
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/antigravitypaths"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

const (
	// defaultReadPageLimit bounds one read-from-offset response well below
	// ExternalAdapter's 64 MiB oneShotOutputLimit so large backlogs page
	// cleanly across requests instead of wedging the cursor.
	defaultReadPageLimit          int64 = 48 * 1024 * 1024
	responseFramingBytes          int64 = 64
	backwardChunkSize             int64 = 64 * 1024
	maxPrefixLineBytes                  = 10 * 1024 * 1024
	oversizedScanOverlap                = 64
	omittedRecordText                   = "[ox: this transcript record was too large to capture]"
	unverifiedToolOutputRedaction       = "[REDACTED:credential-output:unverified-planner]"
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
	callID     string
	name       string
	redactSlug string // canonical CommandRedactor slug when the call fetches credentials
}

type agyParser struct {
	pending           []pendingTool
	unverifiedPlanner bool
	lastModel         string
	hasOffset         bool
	lastEnd           int64
	needResync        bool
	linesRead         int
	recognized        int
	seededPrefix      bool
	seedPath          string
	seedOffset        int64
	seedErr           error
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
	pending, unverified, err := seedPendingToolsBeforeOffset(p.seedPath, atOffset)
	if err != nil {
		p.seedErr = err
		return
	}
	p.pending = pending
	p.unverifiedPlanner = unverified
}

func (p *agyParser) resyncPending(atOffset int64) {
	p.needResync = false
	p.seededPrefix = true
	if atOffset <= 0 || p.seedPath == "" {
		p.pending = p.pending[:0]
		p.unverifiedPlanner = false
		return
	}
	pending, unverified, err := seedPendingToolsBeforeOffset(p.seedPath, atOffset)
	if err != nil {
		p.seedErr = err
		p.pending = p.pending[:0]
		p.unverifiedPlanner = false
		return
	}
	p.pending = pending
	p.unverifiedPlanner = unverified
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
		p.unverifiedPlanner = false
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
			p.pending = append(p.pending, pendingTool{
				callID:     callID,
				name:       tc.Name,
				redactSlug: session.MatchCommandRedaction(inputJSON),
			})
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
		var callID, toolName, redactSlug string
		if len(p.pending) > 0 {
			callID = p.pending[0].callID
			toolName = p.pending[0].name
			redactSlug = p.pending[0].redactSlug
			p.pending = p.pending[1:]
		} else {
			callID = fmt.Sprintf("step-%d", rec.StepIndex)
		}

		isError := rec.Status == "ERROR" || rec.Error != ""
		output := formatGenericOutput(rec.Content, rec.Error)
		if output != "" {
			if redactSlug != "" {
				output = redactSlug
			} else if p.unverifiedPlanner {
				// Preceding PLANNER_RESPONSE exceeded TailJSONL's 10 MiB limit so
				// its command inputs are unavailable; suppress output fail-closed
				// so opaque credential outputs cannot bypass CommandRedactor.
				output = unverifiedToolOutputRedaction
			}
		}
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
// records without O(N^2) copying, matches TailJSONL's exact line-size limit
// (including the terminating newline), and returns unverifiedPlanner=true when
// an oversized PLANNER_RESPONSE was skipped so subsequent GENERIC results
// suppress output fail-closed rather than bypassing CommandRedactor.
func seedPendingToolsBeforeOffset(path string, offset int64) ([]pendingTool, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, fmt.Errorf("open transcript for tool pairing: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat transcript for tool pairing: %w", err)
	}
	pos := min(offset, info.Size())
	if pos <= 0 {
		return nil, false, nil
	}

	var (
		tailChunks     [][]byte
		tailLen        int
		tailHasNewline bool
		tailOversized  bool
		oversizedType  string
		oversizedCarry []byte
		genericCount   int
	)

	scanOversizedChunk := func(b []byte) {
		if oversizedType != "" || len(b) == 0 {
			return
		}
		window := b
		if len(oversizedCarry) > 0 {
			window = make([]byte, len(b)+len(oversizedCarry))
			copy(window, b)
			copy(window[len(b):], oversizedCarry)
		}
		if t := detectOversizedRecordType(window); t != "" {
			oversizedType = t
			oversizedCarry = nil
			return
		}
		keep := min(oversizedScanOverlap, len(window))
		oversizedCarry = append(oversizedCarry[:0], window[:keep]...)
	}

	promoteTailOversized := func() {
		if tailOversized {
			return
		}
		tailOversized = true
		for _, c := range tailChunks {
			scanOversizedChunk(c)
		}
		tailChunks = nil
		tailLen = 0
	}

	resetTail := func() {
		tailChunks = nil
		tailLen = 0
		tailHasNewline = false
		tailOversized = false
		oversizedType = ""
		oversizedCarry = nil
	}

	assembleLine := func(left []byte) []byte {
		complete := make([]byte, len(left)+tailLen)
		n := copy(complete, left)
		for i := len(tailChunks) - 1; i >= 0; i-- {
			n += copy(complete[n:], tailChunks[i])
		}
		return complete
	}

	inspectNormal := func(line []byte) ([]pendingTool, bool, bool, error) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			return nil, false, false, nil
		}
		var probe struct {
			StepIndex int           `json:"step_index"`
			Type      string        `json:"type"`
			ToolCalls []agyToolCall `json:"tool_calls,omitempty"`
		}
		if json.Unmarshal(line, &probe) != nil {
			return nil, false, false, nil
		}
		switch probe.Type {
		case "PLANNER_RESPONSE":
			var batch []pendingTool
			for i, tc := range probe.ToolCalls {
				if tc.Name == "" {
					continue
				}
				batch = append(batch, pendingTool{
					callID:     fmt.Sprintf("step-%d-tool-%d", probe.StepIndex, i),
					name:       tc.Name,
					redactSlug: session.MatchCommandRedaction(marshalToolArgs(tc.Args)),
				})
			}
			if genericCount >= len(batch) {
				return nil, false, true, nil
			}
			return batch[genericCount:], false, true, nil
		case "GENERIC":
			genericCount++
		}
		return nil, false, false, nil
	}

	inspectOversized := func(recType string) ([]pendingTool, bool, bool, error) {
		switch recType {
		case "PLANNER_RESPONSE":
			// TailJSONL skips oversized records, so this planner's command
			// inputs are unavailable; mark unverifiedPlanner so subsequent
			// GENERIC outputs are suppressed fail-closed.
			return nil, true, true, nil
		case "GENERIC":
			genericCount++
			return nil, false, false, nil
		case "USER_INPUT", "SYSTEM_MESSAGE", "CHECKPOINT", "ERROR_MESSAGE":
			// Known non-tool records do not affect pending tool pairing.
			return nil, false, false, nil
		default:
			// Unrecognized oversized record type: we cannot verify whether it
			// was a planner or tool result, so clear pending calls and mark
			// unverifiedPlanner=true to suppress subsequent tool outputs
			// fail-closed until the next verified PLANNER_RESPONSE without
			// aborting surrounding readable turns.
			return nil, true, true, nil
		}
	}

	for pos > 0 {
		readStart := max(int64(0), pos-backwardChunkSize)
		chunk := make([]byte, pos-readStart)
		if _, err := f.ReadAt(chunk, readStart); err != nil && !errors.Is(err, io.EOF) {
			return nil, false, fmt.Errorf("read transcript prefix: %w", err)
		}

		lastNL := bytes.LastIndexByte(chunk, '\n')
		if lastNL < 0 {
			// Entire chunk lies inside one line.
			nlBytes := 0
			if tailHasNewline {
				nlBytes = 1
			}
			if tailOversized || len(chunk)+tailLen+nlBytes > maxPrefixLineBytes {
				promoteTailOversized()
				scanOversizedChunk(chunk)
			} else {
				tailChunks = append(tailChunks, chunk)
				tailLen += len(chunk)
			}
			pos = readStart
			continue
		}

		// Rightmost fragment completes the carried tail line.
		right := chunk[lastNL+1:]
		if len(right) > 0 || tailLen > 0 || tailOversized {
			nlBytes := 0
			if tailHasNewline {
				nlBytes = 1
			}
			if tailOversized || len(right)+tailLen+nlBytes > maxPrefixLineBytes {
				promoteTailOversized()
				scanOversizedChunk(right)
				pending, unverified, done, inspectErr := inspectOversized(oversizedType)
				if done {
					return pending, unverified, inspectErr
				}
			} else {
				pending, unverified, done, inspectErr := inspectNormal(assembleLine(right))
				if done {
					return pending, unverified, inspectErr
				}
			}
		}
		resetTail()

		// Walk remaining complete lines inside chunk from right to left.
		end := lastNL
		for {
			prevNL := bytes.LastIndexByte(chunk[:end], '\n')
			if prevNL < 0 {
				break
			}
			pending, unverified, done, inspectErr := inspectNormal(chunk[prevNL+1 : end])
			if done {
				return pending, unverified, inspectErr
			}
			end = prevNL
		}

		// Slice before the first newline carries over to the next chunk left,
		// and its terminating newline sits at chunk[end].
		tailHasNewline = true
		if end > 0 {
			prefix := append([]byte(nil), chunk[:end]...)
			tailChunks = [][]byte{prefix}
			tailLen = len(prefix)
		}
		pos = readStart
	}

	if tailOversized {
		pending, unverified, _, inspectErr := inspectOversized(oversizedType)
		return pending, unverified, inspectErr
	}
	if tailLen > 0 {
		nlBytes := 0
		if tailHasNewline {
			nlBytes = 1
		}
		if tailLen+nlBytes > maxPrefixLineBytes {
			promoteTailOversized()
			pending, unverified, _, inspectErr := inspectOversized(oversizedType)
			return pending, unverified, inspectErr
		}
		pending, unverified, done, inspectErr := inspectNormal(assembleLine(nil))
		if done {
			return pending, unverified, inspectErr
		}
	}
	return nil, false, nil
}

func detectOversizedRecordType(b []byte) string {
	const key = `"type"`
	for off := 0; off < len(b); {
		idx := bytes.Index(b[off:], []byte(key))
		if idx < 0 {
			return ""
		}
		pos := off + idx
		off = pos + len(key)
		if pos > 0 && b[pos-1] == '\\' {
			continue
		}
		i := off
		for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
			i++
		}
		if i >= len(b) || b[i] != ':' {
			continue
		}
		i++
		for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
			i++
		}
		if i >= len(b) || b[i] != '"' {
			continue
		}
		i++
		for _, recType := range []string{"PLANNER_RESPONSE", "GENERIC", "USER_INPUT", "SYSTEM_MESSAGE", "CHECKPOINT", "ERROR_MESSAGE"} {
			if len(b)-i > len(recType) && string(b[i:i+len(recType)]) == recType && b[i+len(recType)] == '"' {
				return recType
			}
		}
	}
	return ""
}

func readMetadataLine(r *bufio.Reader) ([]byte, bool, error) {
	var buf []byte
	oversize := false
	for {
		frag, err := r.ReadSlice('\n')
		if !oversize {
			if len(buf)+len(frag) > maxPrefixLineBytes {
				oversize = true
				buf = nil
			} else if len(buf) == 0 && err == nil {
				// Fast path: full line fit in one buffer slice.
				return bytes.TrimSpace(frag), false, nil
			} else {
				buf = append(buf, frag...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if oversize {
			return nil, true, err
		}
		return bytes.TrimSpace(buf), false, err
	}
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
				slog.Warn("read-from-offset record exceeds response budget; replaced with gap marker", "record_bytes", n, "budget_bytes", room)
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
	if parser.linesRead > 0 && len(entries) == 0 && parser.recognized == 0 {
		return nil, offset, fmt.Errorf("antigravity transcript had %d records but produced no entries — parser may not match file format", parser.linesRead)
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

	reader := bufio.NewReaderSize(f, 64*1024)
	var model string
	for {
		line, oversize, readErr := readMetadataLine(reader)
		if len(line) > 0 && !oversize {
			var probe struct {
				Model string `json:"model,omitempty"`
			}
			if err := json.Unmarshal(line, &probe); err == nil && probe.Model != "" {
				model = probe.Model
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, fmt.Errorf("error scanning session metadata: %w", readErr)
		}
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
			found, readErr := fileContains(c.path, agentID)
			if readErr != nil {
				probeErrs = append(probeErrs, fmt.Errorf("search %s: %w", c.path, readErr))
				continue
			}
			if found {
				return c.path, nil
			}
		}
		if len(probeErrs) > 0 {
			return "", errors.Join(probeErrs...)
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

// fileContains performs a bounded streaming byte search so oversized (>10 MiB)
// records never halt discovery and read errors propagate to the caller.
func fileContains(path, needle string) (bool, error) {
	if needle == "" {
		return false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	want := []byte(needle)
	const chunkSize = 64 * 1024
	buf := make([]byte, max(chunkSize, len(want)*2))
	overlap := len(want) - 1
	carry := 0

	for {
		n, readErr := f.Read(buf[carry:])
		if n > 0 {
			window := buf[:carry+n]
			if bytes.Contains(window, want) {
				return true, nil
			}
			if overlap > 0 {
				keep := min(overlap, len(window))
				copy(buf[:keep], window[len(window)-keep:])
				carry = keep
			}
		}
		if errors.Is(readErr, io.EOF) {
			return false, nil
		}
		if readErr != nil {
			return false, readErr
		}
	}
}

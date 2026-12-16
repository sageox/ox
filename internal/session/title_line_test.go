package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/sessionstream"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/require"
)

// streamTitleLine is the live stream's title line (sessionstream.LineTypeTitle).
// Decoded strictly: a line with any other field, a "content" above all, is not
// the contract.
type streamTitleLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Title     string `json:"title"`
	Source    string `json:"source"`
}

func decodeTitleLine(t *testing.T, line []byte) streamTitleLine {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	var got streamTitleLine
	require.NoError(t, dec.Decode(&got), "title line %s", line)
	return got
}

func lineTypes(t *testing.T, data []byte) []string {
	t.Helper()
	var types []string
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var head struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &head), "line %s", line)
		types = append(types, head.Type)
	}
	return types
}

func titleLinesOf(t *testing.T, data []byte) []streamTitleLine {
	t.Helper()
	var titles []streamTitleLine
	if len(bytes.TrimSpace(data)) == 0 {
		return nil // a batch that wrote nothing
	}
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var head struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &head))
		if head.Type == sessionstream.LineTypeTitle {
			titles = append(titles, decodeTitleLine(t, line))
		}
	}
	return titles
}

func titleEntry(at time.Time, title string) Entry {
	return Entry{Type: EntryTypeTitle, Timestamp: at, Content: title}
}

// The title line is the stream contract exactly, whether a capture batch or a
// plain WriteEntry writes it.
func TestTitleEntryIsWrittenAsTheStreamTitleLine(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 123_000_000, time.UTC)
	want := streamTitleLine{Type: "title", Timestamp: "2026-11-30T20:41:07.123Z", Title: "Live session card titles", Source: "agent"}

	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1})
	w, err := NewRawWriter(raw, "")
	require.NoError(t, err)
	batch, err := w.AppendRecordingBatch(statePath, []Entry{titleEntry(at, want.Title)}, 10, TranscriptCheck{})
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.Equal(t, want, decodeTitleLine(t, batch.Bytes))

	single := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err = NewRawWriter(single, "")
	require.NoError(t, err)
	entry := titleEntry(at, want.Title)
	require.NoError(t, w.WriteEntry(&entry))
	require.NoError(t, w.Close())
	data, err := os.ReadFile(single)
	require.NoError(t, err)
	require.Equal(t, want, decodeTitleLine(t, data))

	// the server parses the timestamp it is given
	_, err = time.Parse(time.RFC3339Nano, want.Timestamp)
	require.NoError(t, err)
}

// Every adapter read resends the title it ends on; the stream carries one line
// per change, across batches, and the entry count is the lines written.
func TestTitleLinesAreWrittenOncePerChangeAcrossBatches(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1})
	commit := func(offset int64, entries ...Entry) AppendedBatch {
		t.Helper()
		w, err := NewRawWriter(raw, "")
		require.NoError(t, err)
		batch, err := w.AppendRecordingBatch(statePath, entries, offset, TranscriptCheck{})
		require.NoError(t, err)
		require.NoError(t, w.Close())
		return batch
	}
	first := commit(10,
		titleEntry(at, "Fix login redirect"),
		Entry{Type: EntryTypeUser, Timestamp: at, Content: "Fix the login redirect"},
		titleEntry(at, "Fix login redirect"),
	)
	// the next read resends the title the last one ended on, then changes it
	second := commit(20,
		titleEntry(at.Add(time.Second), "Fix login redirect"),
		Entry{Type: EntryTypeAssistant, Timestamp: at.Add(time.Second), Content: "Looking."},
		titleEntry(at.Add(2*time.Second), "Fix login redirect loop"),
	)
	// and changing back is a change too
	third := commit(30, titleEntry(at.Add(3*time.Second), "Fix login redirect"))

	stream := append(append(append([]byte{}, first.Bytes...), second.Bytes...), third.Bytes...)
	require.Equal(t, []string{"title", "user", "assistant", "title", "title"}, lineTypes(t, stream))
	titles := titleLinesOf(t, stream)
	require.Equal(t, []string{"Fix login redirect", "Fix login redirect loop", "Fix login redirect"},
		[]string{titles[0].Title, titles[1].Title, titles[2].Title})

	data, err := os.ReadFile(statePath)
	require.NoError(t, err)
	var state RecordingState
	require.NoError(t, json.Unmarshal(data, &state))
	require.Equal(t, 5, state.EntryCount, "entry count must match the lines in raw.jsonl")
	require.NotContains(t, string(data), "Fix login", "the state file keeps a digest, never the title")
}

// A credential in a title is masked like in any other line, and the repeat
// check compares the masked title: the hook path redacts entries before the
// batch and the daemon path does not, so the same title arrives both ways.
func TestTitleLineIsRedactedAndDedupedOnTheRedactedTitle(t *testing.T) {
	t.Parallel()
	const token = "ghp_1234567890abcdefghijklmnopqrstuvwxyz"
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1})

	daemonPath := []Entry{titleEntry(at, "Rotate "+token+" for deploys")}
	w, err := NewRawWriter(raw, "")
	require.NoError(t, err)
	first, err := w.AppendRecordingBatch(statePath, daemonPath, 10, TranscriptCheck{})
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NotContains(t, daemonPath[0].Content, token, "the caller's entry holds the redacted title")

	hookPath := []Entry{titleEntry(at, "Rotate "+token+" for deploys")}
	NewRedactor().RedactEntries(hookPath)
	require.NotContains(t, hookPath[0].Content, token)
	w, err = NewRawWriter(raw, "")
	require.NoError(t, err)
	second, err := w.AppendRecordingBatch(statePath, hookPath, 20, TranscriptCheck{})
	require.NoError(t, err)
	require.NoError(t, w.Close())

	titles := titleLinesOf(t, first.Bytes)
	require.Len(t, titles, 1)
	require.NotContains(t, titles[0].Title, token)
	require.Contains(t, titles[0].Title, "REDACTED")
	require.Empty(t, second.Bytes, "the same title, redacted first, is not a change")

	data, err := os.ReadFile(raw)
	require.NoError(t, err)
	require.NotContains(t, string(data), token)
}

// A title reaches the writer as the agent wrote it, trimmed only, so the
// writer can redact all of it before anything shortens it.
func TestConvertRawEntriesTrimsTitlesAndDropsBlankOrOverlongOnes(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	got := ConvertRawEntries([]adapters.RawEntry{
		{Timestamp: at, Role: adapterprotocol.RoleTitle, Content: "  Fix\n login   redirect "},
		{Timestamp: at, Role: adapterprotocol.RoleTitle, Content: " \n\t "},
		{Timestamp: at, Role: adapterprotocol.RoleTitle, Content: strings.Repeat("x", adapterprotocol.MaxRawTitleBytes+1)},
		{Timestamp: at, Role: adapterprotocol.RoleUser, Content: "hi"},
	})
	require.Equal(t, []Entry{
		{Timestamp: at, Type: EntryTypeTitle, Content: "Fix\n login   redirect"},
		{Timestamp: at, Type: EntryTypeUser, Content: "hi"},
	}, got)

	history := ConvertProtocolEntriesToHistory([]adapterprotocol.RawEntry{
		{Role: adapterprotocol.RoleTitle, Content: "Fix login redirect"},
		{Role: adapterprotocol.RoleUser, Content: "hi"},
	}, "Oxabc1", "claude-code")
	require.Len(t, history.Entries, 1, "a title is not a history turn")
	require.Equal(t, "user", history.Entries[0].Type)
}

// session.md shows the conversation, not the agent's title lines.
func TestMarkdownSkipsTitleLines(t *testing.T) {
	t.Parallel()
	stored := &StoredSession{Entries: []map[string]any{
		TitleLine(titleEntry(time.Now(), "Fix login redirect")),
		{"type": "user", "content": "Fix the login redirect"},
	}}
	md, err := NewMarkdownGenerator().Generate(stored)
	require.NoError(t, err)
	out := string(md)
	require.Contains(t, out, "Fix the login redirect")
	require.NotContains(t, out, "**title**")
	require.False(t, strings.Contains(out, "_No content_"), "a title line rendered as an empty message")
}

// writeTitleBatch commits entries as one capture batch and returns its bytes.
func writeTitleBatch(t *testing.T, raw, statePath, projectRoot string, offset int64, entries ...Entry) AppendedBatch {
	t.Helper()
	w, err := NewRawWriter(raw, projectRoot)
	require.NoError(t, err)
	batch, err := w.AppendRecordingBatch(statePath, entries, offset, checkAtRead(t, statePath))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return batch
}

// checkAtRead is what a capture finds the recording's positions to be as it
// reads the transcript: here, nothing changes between that read and the commit.
func checkAtRead(t *testing.T, statePath string) TranscriptCheck {
	t.Helper()
	data, err := os.ReadFile(statePath)
	require.NoError(t, err)
	state, err := ParseRecordingState(statePath, data)
	require.NoError(t, err)
	return CheckTranscript(state)
}

func setSuspended(t *testing.T, statePath string, paused bool) {
	t.Helper()
	require.NoError(t, MutateRecordingStateFile(statePath, func(s *RecordingState) error {
		if paused {
			now := time.Now()
			s.SuspendedAt = &now
		} else {
			s.SuspendedAt = nil
		}
		return nil
	}))
}

// Every rule sees the whole title before anything shortens it, and the title
// written is never longer than the cap: a cut before redaction can leave a
// credential prefix no detector matches, a collapse can hide text from a
// literal rule or form it, and a redaction marker can grow a title past the cap.
func TestTitleIsRedactedWholeBeforeItIsCollapsedOrClipped(t *testing.T) {
	t.Parallel()
	const token = "ghp_1234567890abcdefghijklmnopqrstuvwxyz"
	tests := []struct {
		name   string
		policy string // a repo REDACT.md rule, when the case needs one
		title  string
		secret string // text that must not be written
	}{
		{
			name:   "a token straddling the cap",
			title:  strings.Repeat("a", 180) + " " + token + " tail",
			secret: "ghp_",
		},
		{
			name:   "a password whose @host lies past the cap",
			title:  strings.Repeat("a", 165) + " https://alice:copper-meadow-harbor@build.internal.example/repo",
			secret: "copper-meadow-harbor",
		},
		{
			name:   "a literal rule with repeated spaces",
			policy: `literal "Project  Falcon" -> [REDACTED_CODENAME]`,
			title:  "Ship Project  Falcon to beta",
			secret: "Falcon",
		},
		{
			name:   "a literal rule the collapse forms",
			policy: `literal "Project Falcon" -> [REDACTED_CODENAME]`,
			title:  "Ship Project   Falcon to beta",
			secret: "Falcon",
		},
		{
			name:   "a match that grows under redaction at the cap",
			title:  strings.Repeat("a", 176) + ` "type":"service_account"`,
			secret: `"service_account"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			projectRoot := ""
			if tt.policy != "" {
				projectRoot = writeStoragePolicy(t, tt.policy)
			}
			at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
			check := func(t *testing.T, written string) {
				t.Helper()
				require.NotEmpty(t, written)
				require.LessOrEqual(t, utf8.RuneCountInString(written), adapterprotocol.MaxTitleRunes, "title %q", written)
				require.NotContains(t, written, tt.secret)
				require.Equal(t, adapterprotocol.CleanTitle(written), written, "the written title is in its clean shape")
			}

			// the capture batch: what the live stream spools
			raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1})
			entries := ConvertRawEntries([]adapters.RawEntry{{Timestamp: at, Role: adapterprotocol.RoleTitle, Content: tt.title}})
			require.Len(t, entries, 1)
			batch := writeTitleBatch(t, raw, statePath, projectRoot, 10, entries...)
			titles := titleLinesOf(t, batch.Bytes)
			require.Len(t, titles, 1)
			check(t, titles[0].Title)
			require.Equal(t, titles[0].Title, entries[0].Content, "the caller's entry holds the title as written")

			// the stop path's map write
			mapPath := filepath.Join(t.TempDir(), "raw.jsonl")
			w, err := NewRawWriter(mapPath, projectRoot)
			require.NoError(t, err)
			require.NoError(t, w.WriteRaw(TitleLine(Entry{Type: EntryTypeTitle, Timestamp: at, Content: tt.title})))
			require.NoError(t, w.Close())
			data, err := os.ReadFile(mapPath)
			require.NoError(t, err)
			check(t, decodeTitleLine(t, data).Title)
		})
	}
}

// A title read while paused describes off-the-record work: it is never
// written, and Claude Code rewriting it unchanged after the resume does not
// publish it either. Only a title that changes after the resume is published.
func TestTitleReadWhilePausedStaysSuppressedAfterResume(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		afterResume  []string
		wantStreamed []string
	}{
		{name: "the paused title repeated, then a change", afterResume: []string{"Title B", "Title C"}, wantStreamed: []string{"Title A", "Title C"}},
		{name: "a change right after the resume", afterResume: []string{"Title C"}, wantStreamed: []string{"Title A", "Title C"}},
		{name: "back to the title from before the pause", afterResume: []string{"Title A"}, wantStreamed: []string{"Title A", "Title A"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
			raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1})

			batches := []AppendedBatch{writeTitleBatch(t, raw, statePath, "", 10, titleEntry(at, "Title A"))}
			setSuspended(t, statePath, true)
			paused := writeTitleBatch(t, raw, statePath, "", 20,
				Entry{Type: EntryTypeAssistant, Timestamp: at, Content: "private work"},
				titleEntry(at, "Title B"))
			setSuspended(t, statePath, false)
			for i, title := range tt.afterResume {
				batches = append(batches, writeTitleBatch(t, raw, statePath, "", int64(30+10*i), titleEntry(at.Add(time.Second), title)))
			}

			require.True(t, paused.Suspended)
			require.Empty(t, titleLinesOf(t, paused.Bytes), "a paused title is not written")
			require.Equal(t, 1, paused.Entries)
			var streamed []string
			for _, b := range batches {
				for _, line := range titleLinesOf(t, b.Bytes) {
					streamed = append(streamed, line.Title)
				}
			}
			require.Equal(t, tt.wantStreamed, streamed)
		})
	}
}

// AppendedBatch.Entries is the number of lines written, which is what every
// caller keeping its own entry count must add.
func TestAppendedBatchCountsTheLinesWritten(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1})
	first := writeTitleBatch(t, raw, statePath, "", 10, titleEntry(at, "Title A"), Entry{Type: EntryTypeUser, Content: "hi"})
	second := writeTitleBatch(t, raw, statePath, "", 20, titleEntry(at, "Title A"), Entry{Type: EntryTypeAssistant, Content: "hello"})
	require.Equal(t, 2, first.Entries)
	require.Equal(t, 1, second.Entries, "the repeated title wrote no line")
	require.Len(t, bytes.Split(bytes.TrimSpace(second.Bytes), []byte("\n")), second.Entries)
}

// A recording that starts mid-transcript counts the title Claude Code had
// already given the session as sent, so its first ai-title, nearly always a
// repeat of that one, is not published as new.
func TestRecordingStartSeedsTheTitleAlreadyInEffect(t *testing.T) {
	projectRoot := t.TempDir()
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, ".sageox", "config.json"),
		[]byte(`{"config_version":"2","repo_id":"repo_title_seed"}`), 0o644))

	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	prefix := `{"type":"ai-title","aiTitle":"Private  refactor   before recording","sessionId":"s1"}` + "\n" +
		`{"type":"user","timestamp":"2026-11-30T20:00:00Z","message":{"role":"user","content":"earlier"}}` + "\n"
	require.NoError(t, os.WriteFile(transcript, []byte(prefix), 0o600))

	state, err := StartRecording(projectRoot, StartRecordingOptions{
		AgentID: "OxSeed", AdapterName: "claude-code", SessionFile: transcript,
		StartOffset: int64(len(prefix)), StartOffsetKnown: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ClearRecordingStateForAgent(projectRoot, "OxSeed") })
	require.NotEmpty(t, state.LastTitleSHA256)

	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	raw := filepath.Join(state.SessionPath, "raw.jsonl")
	statePath := filepath.Join(state.SessionPath, ".recording.json")
	repeat := writeTitleBatch(t, raw, statePath, projectRoot, int64(len(prefix))+10, titleEntry(at, "Private  refactor   before recording"))
	require.Empty(t, repeat.Bytes, "the title in effect before the start is not published as new")
	changed := writeTitleBatch(t, raw, statePath, projectRoot, int64(len(prefix))+20, titleEntry(at, "Fix login redirect"))
	require.Len(t, titleLinesOf(t, changed.Bytes), 1)
}

// Read from the recording's start boundary on, a title is in by position,
// whatever time it borrowed; without a boundary, it is held to time like a turn.
func TestCapturedAfterStartKeepsTitlesByPositionFromTheBoundary(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 11, 30, 10, 0, 0, 100_000_000, time.UTC)
	tests := []struct {
		name         string
		role         string
		at           time.Time
		fromBoundary bool
		want         bool
	}{
		{name: "title past the boundary with an older time", role: adapterprotocol.RoleTitle, at: start.Add(-2 * time.Second), fromBoundary: true, want: true},
		{name: "title in the start second, no boundary", role: adapterprotocol.RoleTitle, at: start.Truncate(time.Second), want: false},
		{name: "title with an older time, no boundary", role: adapterprotocol.RoleTitle, at: start.Add(-time.Minute), want: false},
		{name: "title after the start, no boundary", role: adapterprotocol.RoleTitle, at: start.Add(time.Second), want: true},
		{name: "turn past the boundary with an older time", role: adapterprotocol.RoleUser, at: start.Add(-2 * time.Second), fromBoundary: true, want: false},
		{name: "turn after the start", role: adapterprotocol.RoleUser, at: start.Add(time.Second), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, CapturedAfterStart(adapters.RawEntry{Role: tt.role, Timestamp: tt.at}, start, tt.fromBoundary))
		})
	}
}

// A "title" line ox never wrote, with no title field, is not refused: a
// rewrite of an imported session must not fail on it. It still passes the guard.
func TestForeignTitleLineWithoutATitleIsWrittenRedacted(t *testing.T) {
	t.Parallel()
	const token = "ghp_1234567890abcdefghijklmnopqrstuvwxyz"
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, "")
	require.NoError(t, err)
	require.NoError(t, w.WriteRaw(map[string]any{"type": "title", "content": "Rotate " + token}))
	require.NoError(t, w.Close())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), `"type":"title"`)
	require.NotContains(t, string(data), token)
}

// The rest of a title line passes the guard once. Command policy consumes the
// call it pairs a result with, so a later pass over the original line would
// find a nested credential command's output unpaired and write it unmasked.
func TestTitleLinePassesNestedCommandOutputThroughPolicyOnce(t *testing.T) {
	t.Parallel()
	const output = "plain-credential-output-value"
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, "")
	require.NoError(t, err)
	call := Entry{Type: EntryTypeTool, ToolName: "Bash", ToolInput: `{"command":"gh auth token"}`, CallID: "call_title_1"}
	require.NoError(t, w.WriteEntry(&call))
	// a title that needs a second pass: cleaning changes it
	require.NoError(t, w.WriteRaw(map[string]any{
		"type":  "title",
		"title": "Rotate   the   deploy   token",
		"result": map[string]any{
			"type": "tool", "call_id": "call_title_1", "tool_output": output,
		},
	}))
	require.NoError(t, w.Close())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(data), output)
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	require.Len(t, lines, 2)
	var line struct {
		Title  string `json:"title"`
		Result struct {
			ToolOutput string `json:"tool_output"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(lines[1], &line))
	require.Equal(t, "Rotate the deploy token", line.Title)
	require.Equal(t, "[REDACTED:credential-output:gh-auth-token]", line.Result.ToolOutput)
}

// A title the guard cannot settle is omitted, never replaced by a stand-in
// that could break the limit, on every path that writes one.
func TestTitleThatDoesNotSettleIsOmitted(t *testing.T) {
	t.Parallel()
	// every pass doubles each "a": redaction never leaves the title as it is
	projectRoot := writeStoragePolicy(t, `regex "a" -> aa`)
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	const title = "banana bread"

	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1})
	batch := writeTitleBatch(t, raw, statePath, projectRoot, 10, titleEntry(at, title), Entry{Type: EntryTypeUser, Timestamp: at, Content: "hello"})
	require.Empty(t, titleLinesOf(t, batch.Bytes))
	require.Equal(t, 1, batch.Entries, "only the turn was written")
	data, err := os.ReadFile(statePath)
	require.NoError(t, err)
	var state RecordingState
	require.NoError(t, json.Unmarshal(data, &state))
	require.Empty(t, state.LastTitleSHA256, "an omitted title is not counted as seen")

	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, projectRoot)
	require.NoError(t, err)
	e := titleEntry(at, title)
	require.NoError(t, w.WriteEntry(&e))
	require.Zero(t, w.Lines(), "WriteEntry wrote an unsettled title")
	require.Empty(t, e.Content)
	require.NoError(t, w.Close())
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Empty(t, data)
}

// A writer rebuilding a recording from the transcript gets each change of the
// agent's raw title, whitespace variants included; it writes one line per
// change in the title as written.
func TestRebuiltRecordingWritesOneTitleLinePerChange(t *testing.T) {
	t.Parallel()
	store, err := NewStore(t.TempDir())
	require.NoError(t, err)
	writer, err := store.CreateRaw("2026-11-30T20-41-tester-Ox7f3a")
	require.NoError(t, err)
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	require.NoError(t, writer.WriteTitle(titleEntry(at, "Fix   login")))
	require.NoError(t, writer.WriteRaw(map[string]any{"type": "user", "content": "Fix the login"}))
	require.NoError(t, writer.WriteTitle(titleEntry(at, "Fix login")))
	require.NoError(t, writer.WriteTitle(titleEntry(at, "Fix login loop")))
	require.Equal(t, 3, writer.Count(), "a repeat takes no sequence number")
	require.NoError(t, writer.Close())
	data, err := os.ReadFile(writer.FilePath())
	require.NoError(t, err)
	var titles []string
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var rec struct {
			Type  string `json:"type"`
			Title string `json:"title"`
		}
		require.NoError(t, json.Unmarshal(line, &rec))
		if rec.Type == "title" {
			titles = append(titles, rec.Title)
		}
	}
	require.Equal(t, []string{"Fix login", "Fix login loop"}, titles)
}

// titleReplayAdapter returns, for each read offset, what an adapter read
// there, so a test drives CaptureHookEntries with titles timed as the
// Claude Code adapter times them.
type titleReplayAdapter struct {
	name     string
	rediscov string // FindSessionFile's answer
	findErr  error  // FindSessionFile's error, when it fails
	reads    map[int64]titleReplay
	lookups  []adapters.SessionLookup // each lookup FindSessionFile was asked
}

type titleReplay struct {
	entries []adapters.RawEntry
	next    int64
	during  func() // runs while the read is in progress, as the agent writing on
}

func (a *titleReplayAdapter) Name() string { return a.name }
func (a *titleReplayAdapter) Detect() bool { return false }
func (a *titleReplayAdapter) FindSessionFile(lookup adapters.SessionLookup) (string, error) {
	a.lookups = append(a.lookups, lookup)
	if a.findErr != nil {
		return "", a.findErr
	}
	if a.rediscov == "" {
		return "", adapters.ErrSessionNotFound
	}
	return a.rediscov, nil
}
func (a *titleReplayAdapter) Read(string) ([]adapters.RawEntry, error) { return nil, nil }
func (a *titleReplayAdapter) ReadMetadata(string) (*adapters.SessionMetadata, error) {
	return nil, nil
}
func (a *titleReplayAdapter) Watch(context.Context, string) (<-chan adapters.RawEntry, error) {
	return nil, adapters.ErrWatchNotSupported
}
func (a *titleReplayAdapter) ReadFromOffset(_ string, offset int64) ([]adapters.RawEntry, int64, error) {
	r, ok := a.reads[offset]
	if !ok {
		return nil, offset, fmt.Errorf("unexpected read at %d", offset)
	}
	if r.during != nil {
		r.during()
	}
	return r.entries, r.next, nil
}

// startTitleReplayRecording starts a hook recording on a transcript of size
// bytes through adapter, with the given start boundary, seeded as having seen
// the title seen (when set), and returns it with its raw.jsonl header written.
func startTitleReplayRecording(t *testing.T, adapter *titleReplayAdapter, size int, startOffset int64, seen string) (string, *RecordingState) {
	t.Helper()
	projectRoot := t.TempDir()
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, ".sageox", "config.json"),
		[]byte(`{"config_version":"2","repo_id":"repo_title_replay"}`), 0o644))
	adapters.Register(adapter)
	t.Cleanup(func() { adapters.Unregister(adapter.name) })
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("x"), size), 0o600))
	state, err := StartRecording(projectRoot, StartRecordingOptions{
		AgentID: "OxReplay", AdapterName: adapter.name, SessionFile: transcript,
		StartOffset: startOffset, StartOffsetKnown: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ClearRecordingStateForAgent(projectRoot, "OxReplay") })
	if seen != "" {
		digest, err := guardedTitleDigest(projectRoot, seen)
		require.NoError(t, err)
		require.NoError(t, UpdateRecordingStateForAgent(projectRoot, "OxReplay", func(s *RecordingState) { s.LastTitleSHA256 = digest }))
	}
	require.NoError(t, os.WriteFile(filepath.Join(state.SessionPath, "raw.jsonl"), []byte(`{"type":"header","metadata":{"agent_id":"OxReplay"}}`+"\n"), 0o600))
	return projectRoot, state
}

func hookCaptureTitles(t *testing.T, projectRoot string, state *RecordingState) []string {
	t.Helper()
	_, err := CaptureHookEntries(t.Context(), projectRoot, "OxReplay", state.SessionPath, state.SessionID, HookCaptureOptions{})
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(state.SessionPath, "raw.jsonl"))
	require.NoError(t, err)
	var titles []string
	for _, line := range titleLinesOf(t, data) {
		titles = append(titles, line.Title)
	}
	return titles
}

// Read from the start boundary on, a title is in the recording by position,
// even when it borrowed the time of a record stamped before the start; the
// title in effect before the start (the seed) is not published as new.
func TestHookKeepsATitleFromTheBoundaryWhateverItsTime(t *testing.T) {
	adapter := &titleReplayAdapter{name: "title-replay-boundary"}
	projectRoot, state := startTitleReplayRecording(t, adapter, 400, 100, "Title B")
	before, after := state.StartedAt.Add(-2*time.Second), state.StartedAt.Add(2*time.Second)
	adapter.reads = map[int64]titleReplay{100: {next: 300, entries: []adapters.RawEntry{
		{Timestamp: before, Role: adapterprotocol.RoleTitle, Content: "Title B"},
		{Timestamp: before, Role: adapterprotocol.RoleUser, Content: "stamped before the start, written after it"},
		{Timestamp: before, Role: adapterprotocol.RoleTitle, Content: "Title D"},
		{Timestamp: after, Role: adapterprotocol.RoleAssistant, Content: "on it"},
	}}}
	require.Equal(t, []string{"Title D"}, hookCaptureTitles(t, projectRoot, state))
}

// A transcript found again after the recording's one vanished has no start
// boundary: the hook reads it whole, and titles from before the start, the
// newest or any older one, must not publish by position.
func TestHookReadingARediscoveredTranscriptPublishesNoTitleFromBeforeTheStart(t *testing.T) {
	adapter := &titleReplayAdapter{name: "title-replay-rediscovered"}
	projectRoot, state := startTitleReplayRecording(t, adapter, 400, 100, "Title B")
	require.NoError(t, UpdateRecordingStateForAgent(projectRoot, "OxReplay", func(s *RecordingState) { s.SourceOffset = 300 }))
	state.SourceOffset = 300
	replacement := filepath.Join(t.TempDir(), "replacement.jsonl")
	require.NoError(t, os.WriteFile(replacement, bytes.Repeat([]byte("x"), 400), 0o600))
	require.NoError(t, os.Truncate(state.SessionFile, 10)) // shrank: the hook looks for its replacement
	adapter.rediscov = replacement
	old, before, after := state.StartedAt.Add(-time.Hour), state.StartedAt.Add(-time.Minute), state.StartedAt.Add(2*time.Second)
	adapter.reads = map[int64]titleReplay{0: {next: 300, entries: []adapters.RawEntry{
		{Timestamp: old, Role: adapterprotocol.RoleTitle, Content: "Title A"},
		{Timestamp: old, Role: adapterprotocol.RoleUser, Content: "long before"},
		{Timestamp: before, Role: adapterprotocol.RoleTitle, Content: "Title B"},
		{Timestamp: before, Role: adapterprotocol.RoleUser, Content: "just before"},
		{Timestamp: after, Role: adapterprotocol.RoleUser, Content: "after the start"},
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Title C"},
	}}}
	require.Equal(t, []string{"Title C"}, hookCaptureTitles(t, projectRoot, state))
	current, err := LoadRecordingStateForAgent(projectRoot, "OxReplay")
	require.NoError(t, err)
	require.False(t, RecordingStartedBoundary(current), "the replacement transcript has no start boundary")
	require.Equal(t, 1, current.TranscriptEpoch, "positions recorded against the old transcript place nothing in it")
}

// placedTitle is a title read from the agent's transcript, written there in a
// record ending at end.
func placedTitle(at time.Time, title string, end int64) Entry {
	e := titleEntry(at, title)
	e.SourceStart, e.SourceEnd = end-10, end
	return e
}

func streamedTitles(t *testing.T, batches ...AppendedBatch) []string {
	t.Helper()
	var titles []string
	for _, b := range batches {
		for _, line := range titleLinesOf(t, b.Bytes) {
			titles = append(titles, line.Title)
		}
	}
	return titles
}

// A read that rewinds to the start of the transcript (an adapter does when the
// cursor is not on a record boundary) hands back titles written before the
// recording began. Placed before its start, they are seen, never published:
// the newest and every older one.
func TestTitlePlacedBeforeTheStartIsSeenNotPublished(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1, StartOffset: 100, StartOffsetKnown: true, SourceOffset: 100})
	batch := writeTitleBatch(t, raw, statePath, "", 300,
		placedTitle(at, "Title A", 40),
		placedTitle(at, "Title B", 90),
		Entry{Type: EntryTypeUser, Timestamp: at, Content: "after the start"},
		placedTitle(at, "Title B", 150),
		placedTitle(at, "Title C", 200))
	require.Equal(t, []string{"Title C"}, streamedTitles(t, batch))
	require.Equal(t, 2, batch.Entries)
}

// A resume does not read the transcript: a title the agent wrote while paused
// is read only after it. Placed before the resume, it is seen, never published.
func TestTitlePlacedBeforeTheLastResumeIsSeenNotPublished(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1, StartOffset: 100, StartOffsetKnown: true, SourceOffset: 100, Lifecycle: pausedBetween(200, 300)})
	batch := writeTitleBatch(t, raw, statePath, "", 400,
		placedTitle(at, "Written while paused", 250),
		Entry{Type: EntryTypeUser, Timestamp: at, Content: "after the resume"},
		placedTitle(at, "Written while paused", 320),
		placedTitle(at, "Changed after the resume", 350))
	require.Equal(t, []string{"Changed after the resume"}, streamedTitles(t, batch))
}

// A title line already in raw.jsonl, rewritten (the pause mask, recovery), is
// kept one for one: a policy that can no longer guard it turns it into a
// declared gap in its place, never into no line, so counts over the file hold.
func TestRewrittenTitleLineTheGuardCannotSettleKeepsItsPlaceAsAGap(t *testing.T) {
	t.Parallel()
	projectRoot := writeStoragePolicy(t, `regex "a" -> aa`)
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, projectRoot)
	require.NoError(t, err)
	require.NoError(t, w.WriteRaw(map[string]any{"type": "title", "timestamp": "2026-11-30T20:41:07Z", "title": "banana bread", "source": "agent"}))
	require.NoError(t, w.WriteRaw(map[string]any{"type": "title", "timestamp": "2026-11-30T20:41:08Z", "title": "Ship it", "source": "agent"}))
	require.Equal(t, 2, w.Lines())
	require.NoError(t, w.Close())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	require.Len(t, lines, 2)
	dec := json.NewDecoder(bytes.NewReader(lines[0]))
	dec.DisallowUnknownFields()
	var gap struct {
		Type   string `json:"type"`
		Reason string `json:"reason"`
	}
	require.NoError(t, dec.Decode(&gap))
	require.Equal(t, "gap", gap.Type)
	require.Equal(t, titleWithheldReason, gap.Reason)
	require.Equal(t, "Ship it", decodeTitleLine(t, lines[1]).Title, "a rewrite keeps a title it can guard, repeat or not")
}

// A canonical title with nothing in it is not written on any path that
// decides titles; a foreign line with no title field keeps the ordinary guard.
func TestBlankCanonicalTitleIsNotWritten(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, "")
	require.NoError(t, err)
	blank := titleEntry(at, "   ")
	require.NoError(t, w.WriteEntry(&blank))
	require.Zero(t, w.Lines())
	require.NoError(t, w.Close())

	store, err := NewStore(t.TempDir())
	require.NoError(t, err)
	writer, err := store.CreateRaw("2026-11-30T20-41-tester-Ox7f3a")
	require.NoError(t, err)
	require.NoError(t, writer.WriteTitle(titleEntry(at, " \n\t ")))
	require.Zero(t, writer.Count())
	require.NoError(t, writer.Close())
}

// type and source say what a title line is: a project rule that matches their
// text must not change them.
func TestTitleLineKeepsItsTypeAndSourceThroughRedaction(t *testing.T) {
	t.Parallel()
	projectRoot := writeStoragePolicy(t, "literal \"agent\" -> [REDACTED_A]\nliteral \"title\" -> [REDACTED_T]")
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1})
	batch := writeTitleBatch(t, raw, statePath, projectRoot, 10, titleEntry(at, "Ship the release"))
	titles := titleLinesOf(t, batch.Bytes)
	require.Len(t, titles, 1)
	require.Equal(t, "title", titles[0].Type)
	require.Equal(t, "agent", titles[0].Source)
	require.Equal(t, "Ship the release", titles[0].Title)
}

// The hook reads what the agent wrote since its last read. A turn written
// while the recording was paused, read only after the resume, is not captured.
func TestHookDoesNotCaptureATurnWrittenWhilePaused(t *testing.T) {
	adapter := &titleReplayAdapter{name: "turn-replay-paused"}
	projectRoot, state := startTitleReplayRecording(t, adapter, 400, 100, "")
	require.NoError(t, UpdateRecordingStateForAgent(projectRoot, "OxReplay", func(s *RecordingState) { s.Lifecycle = pausedBetween(200, 300) }))
	after := state.StartedAt.Add(time.Hour)
	adapter.reads = map[int64]titleReplay{100: {next: 400, entries: []adapters.RawEntry{
		{Timestamp: after, Role: adapterprotocol.RoleUser, Content: "public before the pause", Start: int64Ptr(140), End: 150},
		{Timestamp: after, Role: adapterprotocol.RoleAssistant, Content: "PRIVATE while paused", Start: int64Ptr(240), End: 250},
		{Timestamp: after, Role: adapterprotocol.RoleUser, Content: "public after the resume", Start: int64Ptr(340), End: 350},
	}}}
	_, err := CaptureHookEntries(t.Context(), projectRoot, "OxReplay", state.SessionPath, state.SessionID, HookCaptureOptions{})
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(state.SessionPath, "raw.jsonl"))
	require.NoError(t, err)
	require.NotContains(t, string(data), "PRIVATE")
	require.Contains(t, string(data), "public before the pause")
	require.Contains(t, string(data), "public after the resume")
	current, err := LoadRecordingStateForAgent(projectRoot, "OxReplay")
	require.NoError(t, err)
	require.Equal(t, 2, current.EntryCount, "the count is the lines written")
}

// The hook's Settled bound checks a read's size and path, not its content: a
// transcript rewritten in place while the hook reads it passes that bound. Its
// positions are checked before the read and again at commit, so the read
// commits nothing and the cursor stays; read again once settled, a turn its
// moved positions cannot place is placed by its time.
func TestHookCommitsNothingReadWhileTheTranscriptWasRewritten(t *testing.T) {
	adapter := &titleReplayAdapter{name: "turn-replay-rewritten"}
	projectRoot, state := startTitleReplayRecording(t, adapter, 400, 100, "")
	pausedAt := state.StartedAt.Add(10 * time.Minute)
	mark := func(at int64) *TranscriptFingerprint {
		fp, err := fingerprintTranscript(state.SessionFile, at, 0)
		require.NoError(t, err)
		return fp
	}
	require.NoError(t, UpdateRecordingStateForAgent(projectRoot, "OxReplay", func(s *RecordingState) {
		s.Lifecycle = []LifecycleEvent{
			{Action: LifecycleActionPause, At: pausedAt, Offset: 200, Fingerprint: mark(200)},
			{Action: LifecycleActionResume, At: pausedAt.Add(time.Minute), Offset: 300, Fingerprint: mark(300)},
		}
	}))
	paused := []adapters.RawEntry{{Timestamp: pausedAt.Add(time.Hour), Role: adapterprotocol.RoleAssistant, Content: "PAUSED by position", Start: int64Ptr(240), End: 250}}
	rewrite := func() {
		require.NoError(t, os.WriteFile(state.SessionFile, append(bytes.Repeat([]byte("z"), 10), bytes.Repeat([]byte("x"), 400)...), 0o600))
	}
	adapter.reads = map[int64]titleReplay{100: {next: 400, entries: paused, during: rewrite}}
	_, err := CaptureHookEntries(t.Context(), projectRoot, "OxReplay", state.SessionPath, state.SessionID, HookCaptureOptions{})
	require.NoError(t, err)
	raw := filepath.Join(state.SessionPath, "raw.jsonl")
	data, err := os.ReadFile(raw)
	require.NoError(t, err)
	require.NotContains(t, string(data), "PAUSED", "nothing read during the rewrite is committed")
	current, err := LoadRecordingStateForAgent(projectRoot, "OxReplay")
	require.NoError(t, err)
	require.Equal(t, int64(100), current.SourceOffset, "the cursor stays")

	adapter.reads = map[int64]titleReplay{100: {next: 400, entries: paused}}
	_, err = CaptureHookEntries(t.Context(), projectRoot, "OxReplay", state.SessionPath, state.SessionID, HookCaptureOptions{})
	require.NoError(t, err)
	data, err = os.ReadFile(raw)
	require.NoError(t, err)
	require.Contains(t, string(data), "PAUSED", "read settled, it is placed by its time: after the resume")
}

// A transcript that does not exist yet has nothing to drain. A lookup that
// failed says nothing about whether one exists: that capture owes its tail.
func TestHookCaptureTellsNoTranscriptYetFromALookupThatFailed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		findErr error
		status  string
		drained bool
	}{
		{"none exists yet", nil, "session-file-not-found", true},
		{"the adapter found none", fmt.Errorf("lookup: %w", adapters.ErrSessionNotFound), "session-file-not-found", true},
		{"the lookup failed", errors.New("projects directory unreadable"), HookStatusDiscoveryFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &titleReplayAdapter{name: "discovery-" + strings.ReplaceAll(tc.name, " ", "-"), findErr: tc.findErr}
			projectRoot, state := startTitleReplayRecording(t, adapter, 0, 0, "")
			require.NoError(t, UpdateRecordingStateForAgent(projectRoot, "OxReplay", func(s *RecordingState) { s.SessionFile = "" }))
			capture, err := CaptureHookEntries(t.Context(), projectRoot, "OxReplay", state.SessionPath, state.SessionID, HookCaptureOptions{})
			require.NoError(t, err)
			require.Equal(t, tc.status, capture.Status)
			require.Equal(t, tc.drained, capture.Drained())
		})
	}
}

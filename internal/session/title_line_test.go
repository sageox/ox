package session

import (
	"bytes"
	"encoding/json"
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
	batch, err := w.AppendRecordingBatch(statePath, []Entry{titleEntry(at, want.Title)}, 10)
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
		batch, err := w.AppendRecordingBatch(statePath, entries, offset)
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
	first, err := w.AppendRecordingBatch(statePath, daemonPath, 10)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NotContains(t, daemonPath[0].Content, token, "the caller's entry holds the redacted title")

	hookPath := []Entry{titleEntry(at, "Rotate "+token+" for deploys")}
	NewRedactor().RedactEntries(hookPath)
	require.NotContains(t, hookPath[0].Content, token)
	w, err = NewRawWriter(raw, "")
	require.NoError(t, err)
	second, err := w.AppendRecordingBatch(statePath, hookPath, 20)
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
	batch, err := w.AppendRecordingBatch(statePath, entries, offset)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return batch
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

// A title captured while paused is masked out before upload and never
// streamed, so it does not count as sent: the same title after the resume is
// published.
func TestTitleChangedWhilePausedIsPublishedAfterResume(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1})

	visible := writeTitleBatch(t, raw, statePath, "", 10, titleEntry(at, "Title A"))
	setSuspended(t, statePath, true)
	paused := writeTitleBatch(t, raw, statePath, "", 20,
		Entry{Type: EntryTypeAssistant, Timestamp: at, Content: "private work"},
		titleEntry(at, "Title B"))
	setSuspended(t, statePath, false)
	resumed := writeTitleBatch(t, raw, statePath, "", 30, titleEntry(at.Add(time.Second), "Title B"))

	require.True(t, paused.Suspended)
	require.Empty(t, titleLinesOf(t, paused.Bytes), "a paused title is not written")
	require.Equal(t, 1, paused.Entries)
	var streamed []string
	for _, b := range []AppendedBatch{visible, resumed} {
		for _, line := range titleLinesOf(t, b.Bytes) {
			streamed = append(streamed, line.Title)
		}
	}
	require.Equal(t, []string{"Title A", "Title B"}, streamed)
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

// Entry times are whole seconds; a title borrows the time of a record next to
// it, so one in the start's own second is kept. Turns keep the strict filter.
func TestCapturedAfterStartKeepsATitleInTheStartSecond(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 11, 30, 10, 0, 0, 100_000_000, time.UTC)
	tests := []struct {
		name string
		role string
		at   time.Time
		want bool
	}{
		{name: "title in the start second", role: adapterprotocol.RoleTitle, at: start.Truncate(time.Second), want: true},
		{name: "title after the start", role: adapterprotocol.RoleTitle, at: start.Add(time.Second), want: true},
		{name: "title the second before", role: adapterprotocol.RoleTitle, at: start.Truncate(time.Second).Add(-time.Second), want: false},
		{name: "turn in the start second", role: adapterprotocol.RoleUser, at: start.Truncate(time.Second), want: false},
		{name: "turn after the start", role: adapterprotocol.RoleUser, at: start.Add(time.Second), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, CapturedAfterStart(adapters.RawEntry{Role: tt.role, Timestamp: tt.at}, start))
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

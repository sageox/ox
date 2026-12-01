package session

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestConvertRawEntriesCleansTitlesAndDropsEmptyOnes(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	got := ConvertRawEntries([]adapters.RawEntry{
		{Timestamp: at, Role: adapterprotocol.RoleTitle, Content: "  Fix\n login   redirect "},
		{Timestamp: at, Role: adapterprotocol.RoleTitle, Content: " \n\t "},
		{Timestamp: at, Role: adapterprotocol.RoleUser, Content: "hi"},
	})
	require.Equal(t, []Entry{
		{Timestamp: at, Type: EntryTypeTitle, Content: "Fix login redirect"},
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

package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A transcript compacted below the capture cursor is read whole and
// reconciled against the capture: a turn no newer than the newest captured one
// is passed over, a turn with no time of its own leaves a gap
// (unplaceable_after_compaction), and only a newer turn is written. The cursor
// rebases onto the compacted transcript, below the old one, and positions
// recorded against the old version place nothing (a new epoch).
func TestAReconciledTailKeepsOnlyWhatIsNewerThanTheCapture(t *testing.T) {
	t.Parallel()
	capturedThrough := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1, SourceOffset: 200_000, StartOffset: 100, StartOffsetKnown: true, TranscriptEpoch: 2})
	require.NoError(t, os.WriteFile(raw, []byte(`{"_meta":{}}`+"\n"+`{"type":"user","content":"captured","ts":"`+capturedThrough.Format(time.RFC3339Nano)+`"}`+"\n"), 0o600))
	newest, err := NewestCapturedTime(raw)
	require.NoError(t, err)
	require.True(t, newest.Equal(capturedThrough))

	w, err := NewRawWriter(raw, "")
	require.NoError(t, err)
	w.ReconcileCompactedTail(newest)
	batch, err := w.AppendRecordingBatch(statePath, []Entry{
		{Type: EntryTypeUser, Content: "captured", Timestamp: capturedThrough},
		{Type: EntryTypeUser, Content: "older than the capture", Timestamp: capturedThrough.Add(-time.Hour)},
		{Type: EntryTypeAssistant, Content: "PRIVATE, untimed"},
		{Type: EntryTypeUser, Content: "the new turn", Timestamp: capturedThrough.Add(time.Second)},
	}, 40_000, checkAtRead(t, statePath))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	written := string(batch.Bytes)
	require.Equal(t, 1, strings.Count(written, "the new turn"))
	require.NotContains(t, written, "captured")
	require.NotContains(t, written, "older than the capture")
	require.NotContains(t, written, "PRIVATE")
	require.Contains(t, written, `"reason":"unplaceable_after_compaction"`)
	state, err := ReadRecordingStateFile(filepath.Dir(statePath))
	require.NoError(t, err)
	require.EqualValues(t, 40_000, state.SourceOffset, "rebased onto the compacted transcript")
	require.Equal(t, 3, state.TranscriptEpoch)
	require.Zero(t, state.StartOffset)
	require.False(t, state.StartOffsetKnown)
}

// Without reconciliation a cursor still never moves back.
func TestACursorThatWouldMoveBackIsRefused(t *testing.T) {
	t.Parallel()
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1, SourceOffset: 200_000})
	require.NoError(t, os.WriteFile(raw, []byte(`{"_meta":{}}`+"\n"), 0o600))
	w, err := NewRawWriter(raw, "")
	require.NoError(t, err)
	defer w.Close()
	_, err = w.AppendRecordingBatch(statePath, []Entry{{Type: EntryTypeUser, Content: "x", Timestamp: time.Now()}}, 40_000, checkAtRead(t, statePath))
	require.ErrorContains(t, err, "capture cursor did not advance")
}

// The newest captured time is the newest turn's own time; a raw file that
// cannot be read whole is an error, never a time that lets captured turns in.
func TestNewestCapturedTime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	newest, err := NewestCapturedTime(write("none.jsonl", `{"_meta":{}}`+"\n"))
	require.NoError(t, err)
	require.True(t, newest.IsZero())
	newest, err = NewestCapturedTime(write("two.jsonl", `{"type":"user","ts":"2026-12-01T11:00:00Z"}`+"\n"+`{"type":"assistant","ts":"2026-12-01T10:00:00Z"}`+"\n"+`{"type":"footer","ts":"2026-12-02T00:00:00Z"}`+"\n"))
	require.NoError(t, err)
	require.True(t, newest.Equal(time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)))
	_, err = NewestCapturedTime(write("bad.jsonl", "{not json\n"))
	require.Error(t, err)
	_, err = NewestCapturedTime(filepath.Join(dir, "missing.jsonl"))
	require.Error(t, err)
}

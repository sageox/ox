package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// batchFixture is a codex recording whose cursor (200) is pinned on a
// transcript of three records, and a raw.jsonl holding its header.
type batchFixture struct {
	transcript, raw, statePath, dir string
	original                        []byte
}

func newBatchFixture(t *testing.T, edit func(*RecordingState)) batchFixture {
	t.Helper()
	transcript, cursor := cursorMarkTranscript(t)
	dir := t.TempDir()
	state := RecordingState{
		AgentID: "OxBatch", AdapterName: "codex", SessionFile: transcript, SessionPath: dir,
		SourceOffset: cursor, CommandRedactionVersion: 1,
	}
	var err error
	state.CursorMark, err = NewCursorMark(&state, cursor)
	require.NoError(t, err)
	if edit != nil {
		edit(&state)
	}
	data, err := json.Marshal(state)
	require.NoError(t, err)
	f := batchFixture{transcript: transcript, dir: dir, raw: filepath.Join(dir, "raw.jsonl"), statePath: filepath.Join(dir, ".recording.json")}
	require.NoError(t, os.WriteFile(f.statePath, data, 0o600))
	require.NoError(t, os.WriteFile(f.raw, []byte(`{"type":"header"}`+"\n"), 0o600))
	f.original, err = os.ReadFile(transcript)
	require.NoError(t, err)
	return f
}

func (f batchFixture) state(t *testing.T) *RecordingState {
	t.Helper()
	state, err := ReadRecordingStateFile(f.dir)
	require.NoError(t, err)
	return state
}

func (f batchFixture) rawText(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(f.raw)
	require.NoError(t, err)
	return string(data)
}

// A cursor pin that fails (the transcript gone as the batch commits) defers
// the batch before a byte is written: raw.jsonl, its journal and the cursor
// are as they were. The retry, on the same writer as a watcher's loop keeps,
// commits the entries once.
func TestAFailedPinWritesNothingAndTheRetryCommitsOnce(t *testing.T) {
	// an unpinned cursor, so the pin of the new one is what fails
	f := newBatchFixture(t, func(s *RecordingState) { s.CursorMark = nil })
	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	defer w.Close()
	before := f.rawText(t)
	entries := func() []Entry { return []Entry{{Type: EntryTypeUser, Content: "the one turn"}} }

	require.NoError(t, os.Remove(f.transcript))
	_, err = w.AppendRecordingBatch(f.statePath, entries(), 300, TranscriptCheck{})
	require.ErrorIs(t, err, ErrCaptureDeferred)
	require.Equal(t, before, f.rawText(t), "nothing reached raw.jsonl")
	require.NoFileExists(t, f.raw+rawAppendJournalSuffix)
	require.Equal(t, int64(200), f.state(t).SourceOffset)

	require.NoError(t, os.WriteFile(f.transcript, append(f.original, []byte(strings.Repeat("d", 99)+"\n")...), 0o600))
	_, err = w.AppendRecordingBatch(f.statePath, entries(), 300, TranscriptCheck{})
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(f.rawText(t), "the one turn"), "committed once")
	require.Equal(t, int64(300), f.state(t).SourceOffset)
	require.Equal(t, int64(300), f.state(t).CursorMark.Offset)
}

// The same, with the cursor still pinned: a transcript that cannot be read
// defers at the check of that pin, before anything is written.
func TestAnUnreadableTranscriptWritesNothingForAPinnedCursor(t *testing.T) {
	f := newBatchFixture(t, nil)
	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	defer w.Close()
	before := f.rawText(t)
	require.NoError(t, os.Remove(f.transcript))

	_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "x"}}, 300, TranscriptCheck{})

	require.ErrorIs(t, err, ErrCaptureDeferred)
	require.Equal(t, before, f.rawText(t))
	require.NoFileExists(t, f.raw+rawAppendJournalSuffix)
}

// A batch that failed after it wrote (whatever the reason) leaves its bytes
// and its journal. The next batch settles them against the cursor first, as a
// restart does: rolled back, never kept beside its own copy of the entries,
// and a footer stamped meanwhile is kept.
func TestTheNextBatchRollsBackOneThatFailedAfterWriting(t *testing.T) {
	f := newBatchFixture(t, nil)
	crashed, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	require.NoError(t, crashed.BeginAppend(200, 300))
	require.NoError(t, crashed.WriteEntry(&Entry{Type: EntryTypeUser, Content: "the one turn"}))
	_, err = crashed.file.WriteString(`{"type":"footer"}` + "\n")
	require.NoError(t, err)
	require.NoError(t, crashed.Close())
	require.FileExists(t, f.raw+rawAppendJournalSuffix)

	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "the one turn"}}, 300, TranscriptCheck{})
	require.NoError(t, err)
	require.NoError(t, w.Close())

	require.Equal(t, 1, strings.Count(f.rawText(t), "the one turn"))
	require.Equal(t, 1, strings.Count(f.rawText(t), `"type":"footer"`), "a stamped footer survives the rollback")
	require.NoFileExists(t, f.raw+rawAppendJournalSuffix)
}

// A replacement between the read and the commit changes the bytes the read
// came from. The pin is taken, then the transcript is checked against the
// read, so the replacement is found: the batch defers and saves no entry,
// cursor or pin of the new file beside the old file's entries.
func TestAReplacementBetweenTheReadAndThePinDefers(t *testing.T) {
	f := newBatchFixture(t, nil)
	atRead := checkAtRead(t, f.statePath)
	// other bytes in the record past the cursor, same length: the cursor's own
	// bytes still hold, so only the check against the read can tell
	require.NoError(t, os.WriteFile(f.transcript, append(append([]byte{}, f.original[:200]...), []byte(strings.Repeat("z", 99)+"\n")...), 0o600))
	before := f.rawText(t)
	stateBefore := f.state(t)

	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	defer w.Close()
	_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "old file"}}, 300, atRead)

	require.ErrorIs(t, err, ErrCaptureDeferred)
	require.Equal(t, before, f.rawText(t))
	after := f.state(t)
	require.Equal(t, stateBefore.SourceOffset, after.SourceOffset)
	require.Equal(t, stateBefore.CursorMark, after.CursorMark, "no fingerprint of the replacement saved")
}

// The same for a batch committed while the recording is paused, which skips
// the position checks: the transcript itself must still read as it did.
func TestAReplacementBeforeAPausedBatchCommitsDefers(t *testing.T) {
	now := time.Now()
	f := newBatchFixture(t, func(s *RecordingState) { s.SuspendedAt = &now })
	atRead := checkAtRead(t, f.statePath)
	require.True(t, atRead.taken)
	require.NoError(t, os.WriteFile(f.transcript, append(append([]byte{}, f.original[:200]...), []byte(strings.Repeat("y", 99)+"\n")...), 0o600))

	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	defer w.Close()
	_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "paused"}}, 300, atRead)
	require.ErrorIs(t, err, ErrCaptureDeferred)
}

// A batch read from a cursor whose pinned bytes moved is never committed, and
// never re-pins it (which would hide the replacement from the next check). A
// reader that reconciles commits through the reconciling writer, which moves
// the epoch and pins the transcript it read.
func TestAMovedCursorIsNeverCommittedUnlessReconciled(t *testing.T) {
	f := newBatchFixture(t, nil)
	require.NoError(t, os.WriteFile(f.transcript, []byte(strings.Repeat("q", 250)+"\n"+string(f.original)), 0o600))
	moved := f.state(t).CursorMark
	size := int64(len(strings.Repeat("q", 250)+"\n") + len(f.original))

	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	defer w.Close()
	_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "replayed"}}, size, TranscriptCheck{})
	require.ErrorIs(t, err, ErrCaptureDeferred)
	require.NotContains(t, f.rawText(t), "replayed")
	require.Equal(t, moved, f.state(t).CursorMark, "the moved mark is not overwritten")

	w.ReconcileCompactedTail(time.Now())
	_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "reconciled", Timestamp: time.Now().Add(time.Hour)}}, size, TranscriptCheck{})
	require.NoError(t, err)
	w.EndReconcile()
	after := f.state(t)
	require.Contains(t, f.rawText(t), "reconciled")
	require.Equal(t, size, after.SourceOffset)
	require.Equal(t, 1, after.TranscriptEpoch)
	check, err := after.CheckCursor()
	require.NoError(t, err)
	require.Equal(t, CursorHeld, check, "pinned on the transcript it was read from, in its new epoch")
}

// A reconciled read places every turn it takes against the recording's pause,
// also while the recording is paused (nothing counts the lines it appends for
// a mask): a turn written before the pause but read after is kept, one stamped
// inside it is not.
func TestAReconciledReadPlacesTurnsWhilePaused(t *testing.T) {
	pausedAt := time.Date(2026, 12, 1, 10, 10, 0, 0, time.UTC)
	f := newBatchFixture(t, func(s *RecordingState) {
		s.SuspendedAt = &pausedAt
		s.Lifecycle = []LifecycleEvent{{Action: LifecycleActionPause, At: pausedAt}}
	})
	require.NoError(t, os.WriteFile(f.transcript, []byte(strings.Repeat("q", 400)), 0o600))

	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	defer w.Close()
	w.ReconcileCompactedTail(pausedAt.Add(-time.Hour))
	_, err = w.AppendRecordingBatch(f.statePath, []Entry{
		{Type: EntryTypeUser, Content: "before the pause", Timestamp: pausedAt.Add(-time.Minute)},
		{Type: EntryTypeUser, Content: "inside the pause", Timestamp: pausedAt.Add(time.Minute)},
	}, 400, TranscriptCheck{})
	require.NoError(t, err)
	require.Contains(t, f.rawText(t), "before the pause")
	require.NotContains(t, f.rawText(t), "inside the pause")
}

// A batch that cannot start commits nothing and moves nothing: a journal left
// by an earlier batch that cannot be read, a checkpoint of a format this
// writer does not know.
func TestABatchThatCannotStartWritesNothing(t *testing.T) {
	t.Run("an unreadable journal", func(t *testing.T) {
		f := newBatchFixture(t, nil)
		require.NoError(t, os.WriteFile(f.raw+rawAppendJournalSuffix, []byte("{not json"), 0o600))
		w, err := NewRawWriter(f.raw, "")
		require.NoError(t, err)
		defer w.Close()
		_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "x"}}, 300, TranscriptCheck{})
		require.Error(t, err)
		require.NotContains(t, f.rawText(t), `"x"`)
	})
	t.Run("a command redaction checkpoint of another format", func(t *testing.T) {
		f := newBatchFixture(t, func(s *RecordingState) { s.CommandRedactionVersion = 7 })
		w, err := NewRawWriter(f.raw, "")
		require.NoError(t, err)
		defer w.Close()
		_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "x"}}, 300, TranscriptCheck{})
		require.ErrorContains(t, err, "unsupported command redaction checkpoint")
		require.Equal(t, int64(200), f.state(t).SourceOffset)
	})
}

// A moved cursor that cannot be reconciled (the captured file unreadable)
// defers the reader rather than reading from the cursor.
func TestReconcileMovedCursorNeedsTheCapturedFile(t *testing.T) {
	f := newBatchFixture(t, nil)
	require.NoError(t, os.WriteFile(f.transcript, []byte(strings.Repeat("q", 250)+"\n"+string(f.original)), 0o600))

	_, err := ReconcileMovedCursor(f.state(t), filepath.Join(f.dir, "missing.jsonl"))
	require.ErrorContains(t, err, "reconcile a replaced transcript")

	after, err := ReconcileMovedCursor(f.state(t), f.raw)
	require.NoError(t, err)
	require.NotNil(t, after)
}

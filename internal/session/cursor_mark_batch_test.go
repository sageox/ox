package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/adapters"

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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// A moved cursor is never reconciled into a paused recording: the turns it
// recovers would land inside the pause's line range, which publication masks
// by position, and be lost once the resume closes it. The batch defers with
// nothing written and the cursor unmoved; the reader reconciles after the
// resume.
func TestAMovedCursorIsNotReconciledWhilePaused(t *testing.T) {
	t.Parallel()
	pausedAt := time.Date(2026, 12, 1, 10, 10, 0, 0, time.UTC)
	f := newBatchFixture(t, func(s *RecordingState) {
		s.SuspendedAt = &pausedAt
		s.Lifecycle = []LifecycleEvent{{Action: LifecycleActionPause, At: pausedAt}}
	})
	require.NoError(t, os.WriteFile(f.transcript, []byte(strings.Repeat("q", 250)+"\n"+string(f.original)), 0o600))
	before := f.rawText(t)

	_, err := ReconcileMovedCursor(f.state(t), f.raw)
	require.ErrorIs(t, err, ErrCaptureDeferred, "the reader does not even read")

	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	defer w.Close()
	w.ReconcileCompactedTail(pausedAt.Add(-time.Hour))
	_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "before the pause", Timestamp: pausedAt.Add(-time.Minute)}}, 700, TranscriptCheck{})
	require.ErrorIs(t, err, ErrCaptureDeferred)
	require.Equal(t, before, f.rawText(t))
	require.Equal(t, int64(200), f.state(t).SourceOffset)
}

// A recording that captured nothing (a header-only raw.jsonl: every entry was
// dropped as paused or before the start) has no captured turn to reconcile
// after, and the rebase clears its start boundary. The cutoff is never earlier
// than the recording's own start: nothing from before it is written, an
// untimed turn leaves a gap, and one after the start is kept.
func TestAReconcileNeverTakesTurnsFromBeforeTheRecording(t *testing.T) {
	t.Parallel()
	startedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := newBatchFixture(t, func(s *RecordingState) { s.StartedAt = startedAt })
	require.NoError(t, os.WriteFile(f.transcript, []byte(strings.Repeat("q", 250)+"\n"+string(f.original)), 0o600))
	size := int64(len(strings.Repeat("q", 250)+"\n") + len(f.original))

	cutoff, err := ReconcileMovedCursor(f.state(t), f.raw)
	require.NoError(t, err)
	require.NotNil(t, cutoff)
	require.True(t, cutoff.Equal(startedAt), "header-only: the start, not the zero time")

	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	defer w.Close()
	w.ReconcileCompactedTail(time.Time{}) // a caller that set no cutoff at all
	_, err = w.AppendRecordingBatch(f.statePath, []Entry{
		{Type: EntryTypeUser, Content: "PRE-START", Timestamp: startedAt.Add(-time.Hour)},
		{Type: EntryTypeAssistant, Content: "UNTIMED"},
		{Type: EntryTypeUser, Content: "post-start", Timestamp: startedAt.Add(time.Minute)},
	}, size, TranscriptCheck{})
	require.NoError(t, err)
	written := f.rawText(t)
	require.NotContains(t, written, "PRE-START")
	require.NotContains(t, written, "UNTIMED")
	require.Contains(t, written, `"reason":"unplaceable_after_compaction"`)
	require.Contains(t, written, "post-start")
}

// What a rebase journal says, against where the marker stands. A rebase moves
// the transcript epoch and can leave the offset lower or equal, so the epoch
// and offset together tell a committed batch from one that never was.
func TestARebaseJournalIsRecoveredByEpochAndOffset(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ oldOffset, newOffset int64 }{"backward": {200, 100}, "equal offset": {200, 200}} {
		for _, committed := range []bool{false, true} {
			label := name + ", interrupted before the marker commit"
			if committed {
				label = name + ", interrupted after the marker commit"
			}
			t.Run(label, func(t *testing.T) {
				t.Parallel()
				f := newBatchFixture(t, nil)
				w, err := NewRawWriter(f.raw, "")
				require.NoError(t, err)
				header := f.rawText(t)
				require.NoError(t, w.BeginAppendAt(tc.oldOffset, tc.newOffset, 0, 1))
				require.NoError(t, w.WriteEntry(&Entry{Type: EntryTypeUser, Content: "the rebased batch"}))
				require.NoError(t, w.SealAppend())
				require.NoError(t, w.Close())
				offset, epoch := tc.oldOffset, 0
				if committed {
					offset, epoch = tc.newOffset, 1
				}

				require.NoError(t, RecoverRawAppendAt(f.raw, offset, epoch))

				require.NoFileExists(t, f.raw+rawAppendJournalSuffix)
				if committed {
					require.Contains(t, f.rawText(t), "the rebased batch", "confirmed, kept")
				} else {
					require.Equal(t, header, f.rawText(t), "rolled back to the journal's size")
				}
			})
		}
	}
	t.Run("a marker at neither end conflicts", func(t *testing.T) {
		f := newBatchFixture(t, nil)
		w, err := NewRawWriter(f.raw, "")
		require.NoError(t, err)
		defer w.Close()
		require.NoError(t, w.BeginAppendAt(200, 200, 0, 1))
		require.Error(t, RecoverRawAppendAt(f.raw, 200, 5))
	})
	t.Run("a caller that does not know the epoch cannot tell an equal-offset rebase", func(t *testing.T) {
		f := newBatchFixture(t, nil)
		w, err := NewRawWriter(f.raw, "")
		require.NoError(t, err)
		defer w.Close()
		require.NoError(t, w.BeginAppendAt(200, 200, 0, 1))
		require.Error(t, RecoverRawAppend(f.raw, 200))
	})
	t.Run("a journal from before epochs is a forward move, as it was", func(t *testing.T) {
		f := newBatchFixture(t, nil)
		w, err := NewRawWriter(f.raw, "")
		require.NoError(t, err)
		require.NoError(t, w.BeginAppend(200, 300))
		require.NoError(t, w.Close())
		require.NoError(t, RecoverRawAppendAt(f.raw, 200, 0))
		require.NoFileExists(t, f.raw+rawAppendJournalSuffix)

		w, err = NewRawWriter(f.raw, "")
		require.NoError(t, err)
		require.NoError(t, w.BeginAppend(300, 300)) // not forward: still refused
		require.NoError(t, w.Close())
		require.ErrorContains(t, RecoverRawAppend(f.raw, 300), "invalid capture checkpoint")
	})
	t.Run("a batch's own journal carries the epochs it moves between", func(t *testing.T) {
		f := newBatchFixture(t, nil)
		require.NoError(t, os.WriteFile(f.transcript, []byte(strings.Repeat("q", 250)+"\n"+string(f.original)), 0o600))
		w, err := NewRawWriter(f.raw, "")
		require.NoError(t, err)
		defer w.Close()
		w.ReconcileCompactedTail(time.Now())
		// a batch that fails after it began leaves its journal behind
		fillPendingCommandCalls(t, f.statePath)
		calls := []Entry{unansweredCredentialCall(time.Now().Add(time.Hour))}
		_, err = w.AppendRecordingBatch(f.statePath, calls, 100, TranscriptCheck{})
		require.ErrorContains(t, err, "too many unmatched credential-output calls")
		journal, err := os.ReadFile(f.raw + rawAppendJournalSuffix)
		require.NoError(t, err)
		require.Contains(t, string(journal), `"old_epoch":0`)
		require.Contains(t, string(journal), `"new_epoch":1`)
		require.Contains(t, string(journal), `"new_offset":100`, "lower than the cursor it rebases")
		require.NoError(t, RecoverRawAppendAt(f.raw, 200, 0), "the marker never moved: rolled back")
	})
}

// A batch that cannot start commits nothing and moves nothing: a journal left
// by an earlier batch that cannot be read, a checkpoint of a format this
// writer does not know.
func TestABatchThatCannotStartWritesNothing(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	f := newBatchFixture(t, nil)
	require.NoError(t, os.WriteFile(f.transcript, []byte(strings.Repeat("q", 250)+"\n"+string(f.original)), 0o600))

	_, err := ReconcileMovedCursor(f.state(t), filepath.Join(f.dir, "missing.jsonl"))
	require.ErrorContains(t, err, "reconcile a replaced transcript")

	after, err := ReconcileMovedCursor(f.state(t), f.raw)
	require.NoError(t, err)
	require.NotNil(t, after)
}

// tieFixture is a recording with captured turns, at one time, in raw.jsonl as
// the writer wrote them, and a transcript replaced under its cursor.
func tieFixture(t *testing.T, startedAt time.Time, captured ...Entry) (batchFixture, int64) {
	t.Helper()
	f := newBatchFixture(t, func(s *RecordingState) { s.StartedAt = startedAt })
	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	for i := range captured {
		require.NoError(t, w.WriteEntry(&captured[i]))
	}
	require.NoError(t, w.Close())
	body := strings.Repeat("q", 250) + "\n" + string(f.original)
	require.NoError(t, os.WriteFile(f.transcript, []byte(body), 0o600))
	return f, int64(len(body))
}

func reconcileBatch(t *testing.T, f batchFixture, size int64, cutoff time.Time, entries ...Entry) {
	t.Helper()
	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	defer w.Close()
	w.ReconcileCompactedTail(cutoff)
	_, err = w.AppendRecordingBatch(f.statePath, entries, size, TranscriptCheck{})
	require.NoError(t, err)
}

// Some agents (aider) stamp every turn of a session with one time. A turn
// uncaptured at the replacement that ties with the newest captured one is new,
// and the captured one is not imported again: the tie group is matched against
// what was captured by content, as a multiset.
func TestAReconcileMatchesTurnsAtTheCutoffTimeByContent(t *testing.T) {
	t.Parallel()
	sessionTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	turn := func(text string) Entry { return Entry{Type: EntryTypeUser, Content: text, Timestamp: sessionTime} }
	count := func(t *testing.T, f batchFixture, text string) int {
		t.Helper()
		return strings.Count(f.rawText(t), `"content":"`+text+`"`)
	}

	t.Run("the first captured, the second not", func(t *testing.T) {
		f, size := tieFixture(t, sessionTime.Add(-time.Hour), turn("first"))
		reconcileBatch(t, f, size, sessionTime, turn("first"), turn("second"))
		require.Equal(t, 1, count(t, f, "first"))
		require.Equal(t, 1, count(t, f, "second"))
	})
	t.Run("repeated text, one of two captured", func(t *testing.T) {
		f, size := tieFixture(t, sessionTime.Add(-time.Hour), turn("same"))
		reconcileBatch(t, f, size, sessionTime, turn("same"), turn("same"))
		require.Equal(t, 2, count(t, f, "same"), "two in total, as the transcript holds")
	})
	t.Run("repeated text, both captured", func(t *testing.T) {
		f, size := tieFixture(t, sessionTime.Add(-time.Hour), turn("same"), turn("same"))
		reconcileBatch(t, f, size, sessionTime, turn("same"), turn("same"), turn("new"))
		require.Equal(t, 2, count(t, f, "same"))
		require.Equal(t, 1, count(t, f, "new"))
	})
	t.Run("a secret in a captured turn matches by what was written", func(t *testing.T) {
		secret := "deploy key AKIAIOSFODNN7EXAMPLE for the bucket"
		f, size := tieFixture(t, sessionTime.Add(-time.Hour), turn(secret))
		require.NotContains(t, f.rawText(t), "AKIAIOSFODNN7EXAMPLE", "captured redacted")
		reconcileBatch(t, f, size, sessionTime, turn(secret), turn("after"))
		require.Equal(t, 1, strings.Count(f.rawText(t), "deploy key"), "not imported a second time")
		require.Equal(t, 1, count(t, f, "after"))
	})
	t.Run("nothing captured: the whole tie group at the start is new", func(t *testing.T) {
		f, size := tieFixture(t, sessionTime)
		reconcileBatch(t, f, size, time.Time{}, turn("a"), turn("a"), turn("b"))
		require.Equal(t, 2, count(t, f, "a"))
		require.Equal(t, 1, count(t, f, "b"))
	})
	t.Run("older turns are still skipped and newer ones kept", func(t *testing.T) {
		f, size := tieFixture(t, sessionTime.Add(-time.Hour), turn("first"))
		older := Entry{Type: EntryTypeUser, Content: "older", Timestamp: sessionTime.Add(-time.Minute)}
		newer := Entry{Type: EntryTypeUser, Content: "newer", Timestamp: sessionTime.Add(time.Minute)}
		reconcileBatch(t, f, size, sessionTime, older, turn("first"), newer)
		require.Equal(t, 0, count(t, f, "older"))
		require.Equal(t, 1, count(t, f, "first"))
		require.Equal(t, 1, count(t, f, "newer"))
	})
	t.Run("a time in whole seconds ties with a finer one", func(t *testing.T) {
		f, size := tieFixture(t, sessionTime.Add(-time.Hour), Entry{Type: EntryTypeUser, Content: "first", Timestamp: sessionTime.Add(300 * time.Millisecond)})
		reconcileBatch(t, f, size, sessionTime.Add(300*time.Millisecond), turn("first"), turn("second"))
		require.Equal(t, 1, count(t, f, "first"))
		require.Equal(t, 1, count(t, f, "second"))
	})
}

// A reconcile that fails after it began (a journal left behind, the marker
// never moved) is rolled back by the next batch and committed once, whether the
// rebase lowers the offset or leaves it where it was.
func TestAFailedRebaseBatchIsRetriedOnce(t *testing.T) {
	t.Parallel()
	for name, rebasedTo := range map[string]int64{"a lower offset": 100, "the same offset": 200} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBatchFixture(t, nil)
			w, err := NewRawWriter(f.raw, "")
			require.NoError(t, err)
			w.ReconcileCompactedTail(time.Now())
			fillPendingCommandCalls(t, f.statePath)
			calls := []Entry{unansweredCredentialCall(time.Now().Add(time.Hour))}
			_, err = w.AppendRecordingBatch(f.statePath, calls, rebasedTo, TranscriptCheck{})
			require.ErrorContains(t, err, "too many unmatched credential-output calls")
			require.FileExists(t, f.raw+rawAppendJournalSuffix)
			require.NoError(t, w.Close())

			w, err = NewRawWriter(f.raw, "")
			require.NoError(t, err)
			defer w.Close()
			w.ReconcileCompactedTail(time.Now())
			_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "once", Timestamp: time.Now().Add(time.Hour)}}, rebasedTo, TranscriptCheck{})
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(f.rawText(t), `"content":"once"`))
			require.NotContains(t, f.rawText(t), "toolu_", "the failed batch left nothing")
			require.Equal(t, rebasedTo, f.state(t).SourceOffset)
			require.Equal(t, 1, f.state(t).TranscriptEpoch)
			require.NoFileExists(t, f.raw+rawAppendJournalSuffix)
		})
	}
}

// A reconcile needs the captured turns to match a tie group against: a
// raw.jsonl that cannot be read (a line that is not JSON, or no file) fails the
// batch before anything is written, never importing the group blind.
func TestAReconcileNeedsTheCapturedFileReadable(t *testing.T) {
	t.Parallel()
	f, size := tieFixture(t, time.Time{})
	require.NoError(t, os.WriteFile(f.raw, []byte(`{"type":"header"}`+"\n"+"{not json\n"), 0o600))
	before := f.rawText(t)
	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	defer w.Close()
	w.ReconcileCompactedTail(time.Now())
	_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "x", Timestamp: time.Now().Add(time.Hour)}}, size, TranscriptCheck{})
	require.ErrorContains(t, err, "read captured session")
	require.Equal(t, before, f.rawText(t))

	_, err = capturedTieDigests(filepath.Join(t.TempDir(), "missing.jsonl"), time.Now())
	require.ErrorContains(t, err, "open captured session")
}

// A tool call and its result carry the agent's call ID, and that ID is their
// identity when a reconcile matches what it reads against what was captured: a
// result whose output a credential rule suppressed when it was captured (a
// state a comparison cannot rebuild from the result alone) is still the same
// result, so a replacement that keeps both is not imported twice.
func TestAReconcileMatchesToolCallsAndResultsByCallID(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	const secret = "hunter2-the-vault-password"
	call := Entry{Type: EntryTypeTool, ToolName: "Bash", CallID: "toolu_op", ToolInput: `{"command":"op item get vault-login --fields password --reveal"}`, Timestamp: at}
	result := Entry{Type: EntryTypeTool, CallID: "toolu_op", ToolOutput: secret, Timestamp: at}
	count := func(t *testing.T, f batchFixture, needle string) int {
		t.Helper()
		return strings.Count(f.rawText(t), needle)
	}

	t.Run("a call and its suppressed result at the boundary, both kept", func(t *testing.T) {
		f, size := tieFixture(t, at.Add(-time.Hour), call, result)
		require.NotContains(t, f.rawText(t), secret)
		require.Contains(t, f.rawText(t), "[REDACTED:credential-output:op-item-get]")
		before := count(t, f, `"call_id":"toolu_op"`)
		require.Equal(t, 2, before)
		reconcileBatch(t, f, size, at, call, result, Entry{Type: EntryTypeUser, Content: "next", Timestamp: at.Add(time.Minute)})
		require.Equal(t, 2, count(t, f, `"call_id":"toolu_op"`), "one copy of each")
		require.NotContains(t, f.rawText(t), secret)
		require.Equal(t, 1, count(t, f, `"content":"next"`))
	})
	t.Run("only the result kept, at the boundary: not duplicated, nothing leaked", func(t *testing.T) {
		f, size := tieFixture(t, at.Add(-time.Hour), call, result)
		reconcileBatch(t, f, size, at, result)
		require.Equal(t, 2, count(t, f, `"call_id":"toolu_op"`))
		require.NotContains(t, f.rawText(t), secret)
	})
	t.Run("only the result kept, after the boundary: imported, whole output suppressed", func(t *testing.T) {
		f, size := tieFixture(t, at.Add(-time.Hour), call)
		later := result
		later.Timestamp = at.Add(time.Minute)
		reconcileBatch(t, f, size, at, later)
		require.Equal(t, 2, count(t, f, `"call_id":"toolu_op"`))
		require.NotContains(t, f.rawText(t), secret)
		require.Contains(t, f.rawText(t), "[REDACTED:credential-output:op-item-get]")
	})
	t.Run("an ordinary result with no call anywhere is suppressed whole", func(t *testing.T) {
		f, size := tieFixture(t, at.Add(-time.Hour), Entry{Type: EntryTypeUser, Content: "first", Timestamp: at})
		orphan := Entry{Type: EntryTypeTool, CallID: "toolu_gone", ToolOutput: "PLAIN-OUTPUT-" + secret, Timestamp: at.Add(time.Minute)}
		reconcileBatch(t, f, size, at, orphan)
		require.NotContains(t, f.rawText(t), secret)
		require.NotContains(t, f.rawText(t), "PLAIN-OUTPUT")
		require.Contains(t, f.rawText(t), "orphan-tool-result")
		require.Equal(t, 1, count(t, f, `"call_id":"toolu_gone"`), "kept, with its output suppressed")
	})
	t.Run("an ordinary call and result after the boundary are imported unchanged", func(t *testing.T) {
		f, size := tieFixture(t, at.Add(-time.Hour), Entry{Type: EntryTypeUser, Content: "first", Timestamp: at})
		ls := Entry{Type: EntryTypeTool, ToolName: "Bash", CallID: "toolu_ls", ToolInput: `{"command":"ls"}`, Timestamp: at.Add(time.Minute)}
		out := Entry{Type: EntryTypeTool, CallID: "toolu_ls", ToolOutput: "main.go", Timestamp: at.Add(time.Minute)}
		reconcileBatch(t, f, size, at, ls, out)
		require.Equal(t, 1, count(t, f, `"tool_output":"main.go"`))
		require.NotContains(t, f.rawText(t), "orphan")
	})
	t.Run("an ordinary result whose call was captured is imported unchanged", func(t *testing.T) {
		ls := Entry{Type: EntryTypeTool, ToolName: "Bash", CallID: "toolu_ls", ToolInput: `{"command":"ls"}`, Timestamp: at}
		f, size := tieFixture(t, at.Add(-time.Hour), ls)
		out := Entry{Type: EntryTypeTool, CallID: "toolu_ls", ToolOutput: "main.go", Timestamp: at.Add(time.Minute)}
		reconcileBatch(t, f, size, at, out)
		require.Equal(t, 1, count(t, f, `"tool_output":"main.go"`))
	})
}

// A reconcile that wrote a turn at the cutoff and then failed leaves it in
// raw.jsonl until the journal is settled. The retry settles first, so that
// uncommitted copy is never counted as captured: the turn is written once.
func TestAFailedReconcileBatchRetriesATieTurnOnce(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	turn := func(text string) Entry { return Entry{Type: EntryTypeUser, Content: text, Timestamp: at} }
	f, size := tieFixture(t, at.Add(-time.Hour), turn("captured"))
	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	w.ReconcileCompactedTail(at)
	fillPendingCommandCalls(t, f.statePath)
	failing := []Entry{turn("captured"), turn("B"), unansweredCredentialCall(at.Add(time.Minute))}
	_, err = w.AppendRecordingBatch(f.statePath, failing, size, TranscriptCheck{})
	require.ErrorContains(t, err, "too many unmatched credential-output calls")
	require.Contains(t, f.rawText(t), `"content":"B"`, "written, not committed")
	require.NoError(t, w.Close())

	reconcileBatch(t, f, size, at, turn("captured"), turn("B"))

	require.Equal(t, 1, strings.Count(f.rawText(t), `"content":"B"`), "once")
	require.Equal(t, 1, strings.Count(f.rawText(t), `"content":"captured"`))
}

// Precision is compared per incoming turn: a turn captured with a fraction and
// reported by the replacement in whole seconds (or the other way round) is the
// same turn, wherever the cutoff falls in that second.
func TestAReconcileMatchesTurnsAcrossTimePrecision(t *testing.T) {
	t.Parallel()
	second := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	count := func(t *testing.T, f batchFixture, text string) int {
		t.Helper()
		return strings.Count(f.rawText(t), `"content":"`+text+`"`)
	}

	t.Run("captured with a fraction below the cutoff, reported in whole seconds", func(t *testing.T) {
		a := Entry{Type: EntryTypeUser, Content: "a", Timestamp: second.Add(300 * time.Millisecond)}
		b := Entry{Type: EntryTypeUser, Content: "b", Timestamp: second.Add(600 * time.Millisecond)}
		f, size := tieFixture(t, second.Add(-time.Hour), a, b)
		reconcileBatch(t, f, size, b.Timestamp,
			Entry{Type: EntryTypeUser, Content: "a", Timestamp: second}, b,
			Entry{Type: EntryTypeUser, Content: "c", Timestamp: second.Add(time.Minute)})
		require.Equal(t, 1, count(t, f, "a"), "not duplicated")
		require.Equal(t, 1, count(t, f, "b"))
		require.Equal(t, 1, count(t, f, "c"))
	})
	t.Run("captured in whole seconds, reported with a fraction", func(t *testing.T) {
		c := Entry{Type: EntryTypeUser, Content: "c", Timestamp: second}
		f, size := tieFixture(t, second.Add(-time.Hour), c)
		reconcileBatch(t, f, size, second,
			Entry{Type: EntryTypeUser, Content: "c", Timestamp: second.Add(400 * time.Millisecond)},
			Entry{Type: EntryTypeUser, Content: "d", Timestamp: second.Add(450 * time.Millisecond)})
		require.Equal(t, 1, count(t, f, "c"))
		require.Equal(t, 1, count(t, f, "d"))
	})
	t.Run("two fractions of one second are two moments", func(t *testing.T) {
		a := Entry{Type: EntryTypeUser, Content: "same", Timestamp: second.Add(300 * time.Millisecond)}
		f, size := tieFixture(t, second.Add(-time.Hour), a)
		reconcileBatch(t, f, size, a.Timestamp, a, Entry{Type: EntryTypeUser, Content: "same", Timestamp: second.Add(700 * time.Millisecond)})
		require.Equal(t, 2, count(t, f, "same"), "the captured one matched, the later one with the same text is new")
	})
}

// A writer with no calls pending starts its suppression state when a reconcile
// finds an orphan result.
func TestSeedReconcileSuppressionStartsAnEmptyPendingSet(t *testing.T) {
	t.Parallel()
	w, err := NewRawWriter(filepath.Join(t.TempDir(), "raw.jsonl"), "")
	require.NoError(t, err)
	defer w.Close()
	require.Zero(t, w.SeedReconcileSuppression([]Entry{{Type: EntryTypeTool, CallID: "x", ToolOutput: "o"}}), "not reconciling: nothing seeded")

	w.ReconcileCompactedTail(time.Now())
	require.Nil(t, w.cmdRedactor.pending)
	require.Equal(t, 1, w.SeedReconcileSuppression([]Entry{{Type: EntryTypeTool, CallID: "x", ToolOutput: "o"}}))
	require.Equal(t, orphanResultSlug, w.cmdRedactor.pending["x"])
}

// An exact replay consumes its own captured twin before any looser match:
// a new whole-second turn that merely repeats an earlier captured turn's text
// is new, however the cutoff falls, and neither original is written twice.
func TestAnExactReplayConsumesItsOwnMatchFirst(t *testing.T) {
	t.Parallel()
	second := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	yes := Entry{Type: EntryTypeUser, Content: "yes", Timestamp: second.Add(300 * time.Millisecond)}
	next := Entry{Type: EntryTypeUser, Content: "continue", Timestamp: second.Add(600 * time.Millisecond)}
	f, size := tieFixture(t, second.Add(-time.Hour), yes, next)

	reconcileBatch(t, f, size, next.Timestamp,
		yes, next, Entry{Type: EntryTypeUser, Content: "yes", Timestamp: second})

	require.Equal(t, 2, strings.Count(f.rawText(t), `"content":"yes"`), "the captured one, and the new whole-second one, once")
	require.Equal(t, 1, strings.Count(f.rawText(t), `"content":"continue"`))
}

// A tool result whose call lies in the validated read is not an orphan even
// when the call itself is not eligible to be written (it predates the
// recording): a benign call keeps its result's output, a credential command
// suppresses it whole, and a result with no call anywhere is suppressed.
func TestAReconcileClassifiesResultsByTheCallsOfTheWholeRead(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	const secret = "hunter2-the-vault-password"
	raw := func(callID, input string) adapters.RawEntry {
		return adapters.RawEntry{CallID: callID, ToolInput: input, Timestamp: at.Add(-time.Hour)}
	}
	result := func(callID, output string) Entry {
		return Entry{Type: EntryTypeTool, CallID: callID, ToolOutput: output, Timestamp: at.Add(time.Minute)}
	}
	run := func(t *testing.T, context []adapters.RawEntry, entries ...Entry) string {
		f, size := tieFixture(t, at.Add(-2*time.Hour), Entry{Type: EntryTypeUser, Content: "first", Timestamp: at})
		w, err := NewRawWriter(f.raw, "")
		require.NoError(t, err)
		defer w.Close()
		w.ReconcileCompactedTail(at)
		w.SetReconcileContext(context)
		_, err = w.AppendRecordingBatch(f.statePath, entries, size, TranscriptCheck{})
		require.NoError(t, err)
		return f.rawText(t)
	}

	t.Run("a benign call from before the recording: the output is kept", func(t *testing.T) {
		written := run(t, []adapters.RawEntry{raw("toolu_ls", `{"command":"ls"}`)}, result("toolu_ls", "main.go"))
		require.Contains(t, written, `"tool_output":"main.go"`)
		require.NotContains(t, written, "orphan")
		require.NotContains(t, written, `"command"`, "the pre-start call itself is never written")
	})
	t.Run("a credential call from before the recording: suppressed whole", func(t *testing.T) {
		written := run(t, []adapters.RawEntry{raw("toolu_op", `{"command":"op item get vault-login --reveal"}`)}, result("toolu_op", secret))
		require.NotContains(t, written, secret)
		require.Contains(t, written, "[REDACTED:credential-output:op-item-get]")
	})
	t.Run("no call anywhere: an orphan, suppressed", func(t *testing.T) {
		written := run(t, nil, result("toolu_gone", secret))
		require.NotContains(t, written, secret)
		require.Contains(t, written, "orphan-tool-result")
	})
}

// Different media at one time are different turns: they carry no text, only a
// hash, so the identity of a captured image is its reference. The captured one
// matches its own replay, and the uncaptured one beside it is imported.
func TestAReconcileTellsMediaAtTheCutoffApart(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	position := 0
	image := func(hash string) Entry {
		return Entry{Type: EntryTypeMedia, Timestamp: at, SHA256: hash, MIME: "image/png", Size: 10, Position: &position}
	}
	f, size := tieFixture(t, at.Add(-time.Hour), image(strings.Repeat("a", 64)))

	reconcileBatch(t, f, size, at, image(strings.Repeat("b", 64)))
	require.Equal(t, 1, strings.Count(f.rawText(t), strings.Repeat("a", 64)), "the captured image once")
	require.Equal(t, 1, strings.Count(f.rawText(t), strings.Repeat("b", 64)), "the other image imported")

	again, size := tieFixture(t, at.Add(-time.Hour), image(strings.Repeat("a", 64)))
	reconcileBatch(t, again, size, at, image(strings.Repeat("a", 64)))
	require.Equal(t, 1, strings.Count(again.rawText(t), strings.Repeat("a", 64)), "the same image replayed is not imported again")
}

// Exact timestamps are matched across the whole read before any whole-second
// fallback: two identical turns captured at .600 and .300, reported again as a
// whole-second turn first and the exact .600 replay second, pair the .600 with
// the .600 and leave the .300 for the whole-second turn. Nothing is written
// twice.
func TestExactMatchesAreReservedBeforeWholeSecondFallbacks(t *testing.T) {
	t.Parallel()
	second := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	turn := func(at time.Time) Entry { return Entry{Type: EntryTypeUser, Content: "again", Timestamp: at} }
	f, size := tieFixture(t, second.Add(-time.Hour), turn(second.Add(600*time.Millisecond)), turn(second.Add(300*time.Millisecond)))

	reconcileBatch(t, f, size, second.Add(600*time.Millisecond), turn(second), turn(second.Add(600*time.Millisecond)))

	require.Equal(t, 2, strings.Count(f.rawText(t), `"content":"again"`))
}

// The adapter can read past the end the transcript was pinned to (the agent
// kept writing). Bytes beyond that end were never verified, so a batch that
// would pin them defers: a replacement of those bytes before the commit cannot
// then be saved as a fingerprint of the replacement beside the old file's
// turn. The next capture pins again, and its read, settled, commits.
func TestAReadPastThePinnedEndDefersAndTheNextCaptureCommits(t *testing.T) {
	t.Parallel()
	f := newBatchFixture(t, nil)
	atRead := checkAtRead(t, f.statePath)
	longer := append(append([]byte{}, f.original...), []byte(strings.Repeat("n", 99)+"\n")...)
	require.NoError(t, os.WriteFile(f.transcript, longer, 0o600))
	size := int64(len(longer))
	w, err := NewRawWriter(f.raw, "")
	require.NoError(t, err)
	defer w.Close()
	before := f.rawText(t)

	_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "past the pin"}}, size, atRead)
	require.ErrorIs(t, err, ErrCaptureDeferred)
	require.Equal(t, before, f.rawText(t))
	require.Equal(t, int64(200), f.state(t).SourceOffset)
	require.Equal(t, int64(200), f.state(t).CursorMark.Offset, "no fingerprint of unverified bytes")

	_, err = w.AppendRecordingBatch(f.statePath, []Entry{{Type: EntryTypeUser, Content: "past the pin"}}, size, checkAtRead(t, f.statePath))
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(f.rawText(t), "past the pin"))
	require.Equal(t, size, f.state(t).CursorMark.Offset)
}

// fillPendingCommandCalls leaves the recording one unanswered credential call
// short of refusing a batch. Writing all 4096 took seconds a test under the race
// detector; TestUnmatchedCredentialCallsAreBounded covers reaching the bound.
func fillPendingCommandCalls(t *testing.T, statePath string) {
	t.Helper()
	data, err := os.ReadFile(statePath)
	require.NoError(t, err)
	var state RecordingState
	require.NoError(t, json.Unmarshal(data, &state))
	state.CommandRedactionVersion = 1
	state.PendingCommandRedactions = make(map[string]string, maxPendingCommandRedactions)
	for i := range maxPendingCommandRedactions {
		state.PendingCommandRedactions[fmt.Sprintf("earlier-%d", i)] = DefaultCommandRedactions()[0].Slug
	}
	data, err = json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(statePath, data, 0o600))
}

// unansweredCredentialCall is a credential command whose output never arrives.
func unansweredCredentialCall(at time.Time) Entry {
	return Entry{
		Type: EntryTypeTool, Timestamp: at, ToolName: "Bash", CallID: "toolu_0",
		ToolInput: `{"command":"op item get vault-login --fields password --reveal"}`,
	}
}

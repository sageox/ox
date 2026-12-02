package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/require"
)

// cursorMarkTurn is a Claude user record at when.
func cursorMarkTurn(text string, when time.Time) string {
	return `{"type":"user","timestamp":"` + when.Format(time.RFC3339Nano) + `","message":{"role":"user","content":"` + text + `"}}`
}

// capturedFirstTurn records a Claude session whose hook captured one turn
// ("captured turn 1"), then leaves a second in the transcript, written after
// it, that no hook has read ("the owed turn"). It returns the cursor.
func capturedFirstTurn(t *testing.T) (repo, agentID, source string, cursor int64) {
	t.Helper()
	repo, agentID, source = setupHandleAfterToolTest(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	at := state.StartedAt.Add(time.Second)
	appendClaudeEntries(t, source, at, cursorMarkTurn("captured turn 1", at))
	capture, err := session.CaptureHookEntries(t.Context(), repo, agentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
	require.NoError(t, err)
	require.Equal(t, session.HookStatusOK, capture.Status)
	appendClaudeEntries(t, source, at, cursorMarkTurn("the owed turn", at.Add(time.Minute)))
	state, err = session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Positive(t, state.SourceOffset)
	return repo, agentID, source, state.SourceOffset
}

// recordedOffsets is a Claude reader as the native one is (a cursor that does
// not end a record is stale, and read from the start) that remembers where
// each read was asked to begin.
type recordedOffsets struct {
	rewindingClaudeAdapter
	asked []int64
}

func (a *recordedOffsets) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	a.asked = append(a.asked, offset)
	return a.rewindingClaudeAdapter.ReadFromOffset(path, offset)
}

func stopWith(t *testing.T, repo, agentID string, adapter adapters.Adapter) (string, error) {
	t.Helper()
	adapters.Unregister("claude-code")
	adapters.Register(adapter)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	raw := filepath.Join(state.SessionPath, "raw.jsonl")
	_, err = finalizeIncrementalSession(repo, state, raw, adapter, &agentSessionResult{})
	return string(mustRead(t, raw)), err
}

func capturedLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

// A replacement that lengthens the first captured record and keeps the unread
// second turn moves the bytes before the cursor, which now lands inside a
// record. Pinned as the stop found it, that cursor reads as intact and the
// native reader starts over, appending the captured turn again. The stop
// checks it against the fingerprint committed with it instead: moved, so it
// reads the transcript whole and appends only the turn after the newest
// captured one, once.
func TestStopReconcilesWhenAReplacementMovedTheBytesBeforeTheCursor(t *testing.T) {
	repo, agentID, source, cursor := capturedFirstTurn(t)
	replaced := padCaptured(t)(mustRead(t, source))
	require.Greater(t, int64(len(replaced)), int64(len(mustRead(t, source))), "the replacement is longer")
	require.NotEqual(t, byte('\n'), replaced[cursor-1], "the cursor lands inside a record of the replacement")
	require.NoError(t, os.WriteFile(source+".replacement", replaced, 0o644))
	require.NoError(t, os.Rename(source+".replacement", source))
	logs := capturedLog(t)

	adapter := &recordedOffsets{}
	written, err := stopWith(t, repo, agentID, adapter)

	require.NoError(t, err, "the stop finishes")
	require.Equal(t, []int64{0}, adapter.asked, "read whole, never from the cursor")
	require.Equal(t, 1, strings.Count(written, "captured turn 1"), "captured once, never replayed")
	require.Equal(t, 1, strings.Count(written, "the owed turn"), "the unread turn is imported, once")
	require.Contains(t, logs.String(), "final_drain_reconciled")
	require.Contains(t, logs.String(), "reason=cursor_moved")
	require.NotContains(t, logs.String(), "captured turn", "ids and counts only, never content")

	stored, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Equal(t, int64(len(replaced)), stored.SourceOffset)
	require.NotNil(t, stored.CursorMark, "the reconciled cursor is pinned again")
	check, err := stored.CheckCursor()
	require.NoError(t, err)
	require.Equal(t, session.CursorHeld, check, "against the transcript it now ends, in its new epoch")
}

// With the fingerprint matching, the stop reads from the cursor as it always
// has, and pins the cursor it commits.
func TestStopReadsFromTheCursorWhileTheFingerprintMatches(t *testing.T) {
	repo, agentID, source, cursor := capturedFirstTurn(t)
	logs := capturedLog(t)

	adapter := &recordedOffsets{}
	written, err := stopWith(t, repo, agentID, adapter)

	require.NoError(t, err)
	require.Equal(t, []int64{cursor}, adapter.asked)
	require.Equal(t, 1, strings.Count(written, "captured turn 1"))
	require.Equal(t, 1, strings.Count(written, "the owed turn"))
	require.NotContains(t, logs.String(), "final_drain_reconciled")
	stored, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Equal(t, int64(len(mustRead(t, source))), stored.SourceOffset)
	require.Equal(t, stored.SourceOffset, stored.CursorMark.Offset, "the stop's own commit pins the cursor it moved")
}

// A recording from before cursor marks has none: the stop pins the cursor as
// it finds it and reads from it, and a file shorter than the cursor
// reconciles, as it did then.
func TestStopWithoutAMarkBehavesAsBefore(t *testing.T) {
	t.Run("reads from the cursor", func(t *testing.T) {
		repo, agentID, _, cursor := capturedFirstTurn(t)
		require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) { s.CursorMark = nil }))

		adapter := &recordedOffsets{}
		written, err := stopWith(t, repo, agentID, adapter)

		require.NoError(t, err)
		require.Equal(t, []int64{cursor}, adapter.asked)
		require.Equal(t, 1, strings.Count(written, "the owed turn"))
	})
	t.Run("a shorter file reconciles", func(t *testing.T) {
		repo, agentID, source, _ := capturedFirstTurn(t)
		require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) { s.CursorMark = nil }))
		header := strings.SplitAfterN(string(mustRead(t, source)), "\n", 2)[0]
		require.NoError(t, os.WriteFile(source, []byte(header), 0o644))
		logs := capturedLog(t)

		adapter := &recordedOffsets{}
		_, err := stopWith(t, repo, agentID, adapter)

		require.NoError(t, err)
		require.Equal(t, []int64{0}, adapter.asked)
		require.Contains(t, logs.String(), "reason=cursor_beyond_source")
	})
}

// A transcript that cannot be read to check the cursor against defers the
// stop: nothing is read from the cursor and nothing is written, so the
// recording stays for recovery.
func TestStopDefersWhenTheCursorCannotBeChecked(t *testing.T) {
	repo, agentID, source, cursor := capturedFirstTurn(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.NoError(t, os.Remove(source))
	require.NoError(t, os.Mkdir(source, 0o700)) // opens, cannot be read

	_, err = finalDrainStart(state, filepath.Join(state.SessionPath, "raw.jsonl"), cursor, false)

	require.ErrorIs(t, err, session.ErrCaptureDeferred)
}

// Each commit that moves the cursor persists the fingerprint of the bytes
// ending it, next to it: a hook's capture, a hook's read that every filter
// drops, and the stop's own drain. (The watcher's poll and catch-up commit
// through the same batch, tested in the daemon.)
func TestEveryCommitPathPinsTheCursor(t *testing.T) {
	pinnedAtTheCursor := func(t *testing.T, repo, agentID string) {
		t.Helper()
		state, err := session.LoadRecordingStateForAgent(repo, agentID)
		require.NoError(t, err)
		require.Positive(t, state.SourceOffset)
		require.NotNil(t, state.CursorMark)
		require.Equal(t, state.SourceOffset, state.CursorMark.Offset)
		check, err := state.CheckCursor()
		require.NoError(t, err)
		require.Equal(t, session.CursorHeld, check)
	}
	t.Run("a hook's capture", func(t *testing.T) {
		repo, agentID, _, _ := capturedFirstTurn(t)
		pinnedAtTheCursor(t, repo, agentID)
	})
	t.Run("a hook's read every filter drops", func(t *testing.T) {
		repo, agentID, source := setupHandleAfterToolTest(t)
		past := time.Now().Add(-time.Hour)
		appendClaudeEntries(t, source, past, cursorMarkTurn("old", past))
		require.NoError(t, handleAfterTool(&HookContext{Phase: phaseAfterTool, ProjectRoot: repo, Marker: &SessionMarker{AgentID: agentID}}))
		pinnedAtTheCursor(t, repo, agentID)
	})
	t.Run("the stop's drain", func(t *testing.T) {
		repo, agentID, _, before := capturedFirstTurn(t)
		_, err := stopWith(t, repo, agentID, &recordedOffsets{})
		require.NoError(t, err)
		pinnedAtTheCursor(t, repo, agentID)
		state, err := session.LoadRecordingStateForAgent(repo, agentID)
		require.NoError(t, err)
		require.Greater(t, state.SourceOffset, before, "the drain moved it")
	})
}

// finds is a Claude reader that names a replacement transcript when asked.
type finds struct {
	testClaudeCodeAdapter
	path string
}

func (a *finds) FindSessionFile(adapters.SessionLookup) (string, error) { return a.path, nil }

// A transcript a hook finds gone and replaces with another file starts over
// at 0 in a new epoch: the pin on the old file's bytes names nothing in it,
// and is dropped with the cursor it belonged to.
func TestRediscoveringTheTranscriptDropsThePinOnTheOldOne(t *testing.T) {
	repo, agentID, source, _ := capturedFirstTurn(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.NotNil(t, state.CursorMark)
	replacement := filepath.Join(t.TempDir(), "replacement.jsonl")
	header := strings.SplitAfterN(string(mustRead(t, source)), "\n", 2)[0]
	require.NoError(t, os.WriteFile(replacement, []byte(header), 0o644))
	require.NoError(t, os.Remove(source))
	adapters.Unregister("claude-code")
	adapters.Register(&finds{path: replacement})

	_, err = session.CaptureHookEntries(t.Context(), repo, agentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
	require.NoError(t, err)

	stored, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Equal(t, replacement, stored.SessionFile)
	require.Equal(t, int64(0), stored.SourceOffset)
	require.Equal(t, state.TranscriptEpoch+1, stored.TranscriptEpoch)
	require.Nil(t, stored.CursorMark)
}

// vanishes reads as the Claude reader does, then takes the transcript away.
type vanishes struct{ testClaudeCodeAdapter }

func (a *vanishes) Name() string { return "codex" }

func (a *vanishes) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	entries, next, err := a.testClaudeCodeAdapter.ReadFromOffset(path, offset)
	_ = os.Remove(path)
	_ = os.Mkdir(path, 0o700) // opens, cannot be read
	return entries, next, err
}

// A hook's read that every filter drops still moves the cursor, and the
// cursor is pinned in that commit: a transcript that cannot be read to pin
// fails the checkpoint instead of moving the cursor unpinned.
func TestAFilteredReadThatCannotPinKeepsTheCursor(t *testing.T) {
	repo, agentID, source := setupHandleAfterToolTest(t)
	past := time.Now().Add(-time.Hour)
	appendClaudeEntries(t, source, past, cursorMarkTurn("old", past))
	original, _ := adapters.GetAdapter("codex")
	adapters.Unregister("codex")
	adapters.Register(&vanishes{})
	t.Cleanup(func() {
		adapters.Unregister("codex")
		if original != nil {
			adapters.Register(original)
		}
	})
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) { s.AdapterName = "codex" }))
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	capture, err := session.CaptureHookEntries(t.Context(), repo, agentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
	require.ErrorIs(t, err, session.ErrCaptureDeferred)
	require.Equal(t, "checkpoint-failed", capture.Status)

	state, loadErr := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, loadErr)
	require.Nil(t, state.CursorMark)
	require.Less(t, state.SourceOffset, int64(100), "the cursor stays where it was (the header)")
}

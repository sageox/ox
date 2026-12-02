package main

import (
	"bytes"
	"encoding/json"
	"fmt"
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

// replace atomically swaps the transcript for what change makes of it.
func replace(t *testing.T, source string, change func([]byte) []byte) int64 {
	t.Helper()
	data := change(mustRead(t, source))
	require.NoError(t, os.WriteFile(source+".replacement", data, 0o644))
	require.NoError(t, os.Rename(source+".replacement", source))
	return int64(len(data))
}

func endDrain(t *testing.T, repo, agentID string) (drained bool, state *session.RecordingState) {
	t.Helper()
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	drained = drainTranscriptAtEnd(&HookContext{Phase: phaseEnd, ProjectRoot: repo, Marker: &SessionMarker{AgentID: agentID}}, agentID, state)
	return drained, state
}

// SessionEnd (and /clear) drain through the hook capture. After a replacement
// that moved the bytes before the last capture's cursor, the hook checks the
// persisted fingerprint first: it reads the transcript whole and appends only
// the turn after the newest captured one, once, and the drain completes (so
// the recording is cleared) only because the reconcile did. It never re-pins
// the old cursor on the replacement.
func TestSessionEndDrainAfterAReplacementDoesNotReplayTurns(t *testing.T) {
	repo, agentID, source, cursor := capturedFirstTurn(t)
	size := replace(t, source, padCaptured(t))
	adapters.Unregister("claude-code")
	adapters.Register(&recordedOffsets{})
	logs := capturedLog(t)

	drained, state := endDrain(t, repo, agentID)

	require.True(t, drained, "the drain finished, by reconciling")
	written := string(mustRead(t, filepath.Join(state.SessionPath, "raw.jsonl")))
	require.Equal(t, 1, strings.Count(written, "captured turn 1"), "captured once, never replayed")
	require.Equal(t, 1, strings.Count(written, "the owed turn"))
	require.Contains(t, logs.String(), "hook_capture_reconciled")
	require.Contains(t, logs.String(), "reason=cursor_moved")
	stored, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Equal(t, size, stored.SourceOffset)
	require.Greater(t, stored.SourceOffset, cursor)
	require.Equal(t, 1, stored.TranscriptEpoch)
	check, err := stored.CheckCursor()
	require.NoError(t, err)
	require.Equal(t, session.CursorHeld, check)
}

// A replacement with nothing unread behind it still moves the hook's cursor
// onto the replacement, so the next hook reads from it rather than
// reconciling the same transcript again.
func TestAHookReconcilesAReplacementWithNothingNewAndRepins(t *testing.T) {
	repo, agentID, source, _ := capturedFirstTurn(t)
	_, err := stopWith(t, repo, agentID, &recordedOffsets{}) // takes the owed turn first
	require.NoError(t, err)
	size := replace(t, source, padCaptured(t))
	adapters.Unregister("claude-code")
	adapter := &recordedOffsets{}
	adapters.Register(adapter)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)

	capture, err := session.CaptureHookEntries(t.Context(), repo, agentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
	require.NoError(t, err)

	require.Equal(t, session.HookStatusOK, capture.Status)
	require.Equal(t, []int64{0}, adapter.asked)
	written := string(mustRead(t, filepath.Join(state.SessionPath, "raw.jsonl")))
	require.Equal(t, 1, strings.Count(written, "captured turn 1"))
	require.Equal(t, 1, strings.Count(written, "the owed turn"))
	stored, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Equal(t, size, stored.SourceOffset)
	check, err := stored.CheckCursor()
	require.NoError(t, err)
	require.Equal(t, session.CursorHeld, check, "the next hook reads from the cursor again")
}

// A drain that cannot check the cursor defers, whatever it is part of: it
// reports undrained, so the stop leaves the tail owed to recovery and keeps
// the marker, and nothing is written.
func TestSessionEndDrainDefersWhenTheCursorCannotBeChecked(t *testing.T) {
	repo, agentID, source, _ := capturedFirstTurn(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	raw := filepath.Join(state.SessionPath, "raw.jsonl")
	before := mustRead(t, raw)
	require.NoError(t, os.Remove(source))
	require.NoError(t, os.Mkdir(source, 0o700)) // opens, cannot be read
	adapter := &recordedOffsets{}
	adapters.Unregister("claude-code")
	adapters.Register(adapter)
	previous := awaitFinalRecordAtEnd
	awaitFinalRecordAtEnd = func(string, string) {} // nothing to wait for on a directory
	t.Cleanup(func() { awaitFinalRecordAtEnd = previous })

	drained, _ := endDrain(t, repo, agentID)

	require.False(t, drained)
	require.Empty(t, adapter.asked, "nothing was read from a cursor that could not be checked")
	require.Equal(t, before, mustRead(t, raw))
}

// After a replacement the stop reconciles by time, and each turn it takes is
// placed against the recording's pause and its stop: a turn stamped inside the
// pause, and one written after the stop, are never written; one after the
// resume is.
func TestStopAfterAReplacementPlacesTheTurnsItTakes(t *testing.T) {
	repo, agentID, source, _ := capturedFirstTurn(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	at := state.StartedAt.Add(time.Second)
	appendClaudeEntries(t, source, at,
		cursorMarkTurn("IN THE PAUSE", at.Add(2*time.Minute)),
		cursorMarkTurn("after the resume", at.Add(4*time.Minute)),
		cursorMarkTurn("AFTER THE STOP", at.Add(6*time.Minute)))
	stoppedAt := at.Add(5 * time.Minute)
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		s.Lifecycle = []session.LifecycleEvent{
			{Action: session.LifecycleActionPause, At: at.Add(90 * time.Second)},
			{Action: session.LifecycleActionResume, At: at.Add(3 * time.Minute)},
		}
		s.StoppedAt, s.FinalDrainPending = &stoppedAt, true
	}))
	replace(t, source, padCaptured(t))
	adapter := &recordedOffsets{}

	written, err := stopWith(t, repo, agentID, adapter)

	require.NoError(t, err)
	require.Equal(t, []int64{0}, adapter.asked)
	require.Equal(t, 1, strings.Count(written, "captured turn 1"))
	require.Equal(t, 1, strings.Count(written, "the owed turn"), "the unread turn before the pause")
	require.Equal(t, 1, strings.Count(written, "after the resume"))
	require.NotContains(t, written, "IN THE PAUSE")
	require.NotContains(t, written, "AFTER THE STOP")
}

// flakyCodex reads as the Claude reader does, and takes the transcript away
// after its first read, as a replacement in flight does, then puts it back
// for the retry.
type flakyCodex struct {
	testClaudeCodeAdapter
	saved []byte
	reads int
}

func (a *flakyCodex) Name() string { return "codex" }

func (a *flakyCodex) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	a.reads++
	if a.reads > 1 && a.saved != nil {
		_ = os.WriteFile(path, a.saved, 0o644)
	}
	entries, next, err := a.testClaudeCodeAdapter.ReadFromOffset(path, offset)
	if a.reads == 1 {
		a.saved, _ = os.ReadFile(path)
		_ = os.Remove(path)
	}
	return entries, next, err
}

// A final drain whose cursor pin fails (the transcript gone as it commits)
// defers before writing: nothing reaches raw.jsonl, so the stop's retry, on a
// new writer, commits the turn once and not beside a copy the failed attempt
// left.
func TestFinalDrainRetryAfterAFailedPinCommitsOnce(t *testing.T) {
	repo, agentID, _, _ := capturedFirstTurn(t)
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		s.AdapterName = "codex"
		s.CursorMark = nil // an unpinned cursor: this drain's own pin is what fails
	}))
	adapter := &flakyCodex{}
	original, _ := adapters.GetAdapter("codex")
	adapters.Unregister("codex")
	adapters.Register(adapter)
	t.Cleanup(func() {
		adapters.Unregister("codex")
		if original != nil {
			adapters.Register(original)
		}
	})
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	raw := filepath.Join(state.SessionPath, "raw.jsonl")

	_, err = finalizeIncrementalSession(repo, state, raw, adapter, &agentSessionResult{})

	require.NoError(t, err)
	require.GreaterOrEqual(t, adapter.reads, 2, "the first attempt deferred and the stop read again")
	require.Equal(t, 1, strings.Count(string(mustRead(t, raw)), "the owed turn"), "committed once")
	require.NoFileExists(t, raw+".append.json")
}

// padRecordsContaining lengthens every record holding text, keeping them all.
func padRecordsContaining(t *testing.T, text string) func([]byte) []byte {
	return func(data []byte) []byte {
		lines := strings.SplitAfter(string(data), "\n")
		for i, line := range lines {
			if !strings.Contains(line, text) {
				continue
			}
			var record map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &record))
			record["padding"] = strings.Repeat("x", 250)
			padded, err := json.Marshal(record)
			require.NoError(t, err)
			lines[i] = string(padded) + "\n"
		}
		return []byte(strings.Join(lines, ""))
	}
}

// A recording that captured nothing (every entry was before its start, so the
// hook moved the cursor over them and wrote only the header) has no captured
// turn to reconcile after. A replacement then moves the cursor, and what the
// hook and the stop read whole must still leave out everything from before the
// recording began, and keep what came after.
func TestAReconcileNeverTakesTurnsFromBeforeTheRecordingStarted(t *testing.T) {
	for name, take := range map[string]func(t *testing.T, repo, agentID string, state *session.RecordingState){
		"the hook": func(t *testing.T, repo, agentID string, state *session.RecordingState) {
			capture, err := session.CaptureHookEntries(t.Context(), repo, agentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
			require.NoError(t, err)
			require.Equal(t, session.HookStatusOK, capture.Status)
		},
		"the stop": func(t *testing.T, repo, agentID string, _ *session.RecordingState) {
			_, err := stopWith(t, repo, agentID, &recordedOffsets{})
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, agentID, source := setupHandleAfterToolTest(t)
			state, err := session.LoadRecordingStateForAgent(repo, agentID)
			require.NoError(t, err)
			past := state.StartedAt.Add(-time.Hour)
			appendClaudeEntries(t, source, past, cursorMarkTurn("pre-start history", past))
			require.NoError(t, handleAfterTool(&HookContext{Phase: phaseAfterTool, ProjectRoot: repo, Marker: &SessionMarker{AgentID: agentID}}))
			state, err = session.LoadRecordingStateForAgent(repo, agentID)
			require.NoError(t, err)
			require.NotNil(t, state.CursorMark, "pinned over the dropped entries")
			require.Equal(t, 0, state.EntryCount, "header only")
			replace(t, source, padRecordsContaining(t, "pre-start history"))
			after := state.StartedAt.Add(time.Second)
			appendClaudeEntries(t, source, after, cursorMarkTurn("post-start turn", after.Add(time.Minute)))
			adapters.Unregister("claude-code")
			adapters.Register(&recordedOffsets{})

			take(t, repo, agentID, state)

			written := string(mustRead(t, filepath.Join(state.SessionPath, "raw.jsonl")))
			require.NotContains(t, written, "pre-start history")
			require.Equal(t, 1, strings.Count(written, "post-start turn"))
		})
	}
}

// The reported sequence in one test: a turn written before a pause is still
// unread when the recording is paused, and the transcript is replaced during
// the pause. The paused capture reads and writes nothing and leaves the cursor
// where it was. After the resume the reconcile takes the pre-pause turn and
// the post-resume turn, never the turn written inside the pause, and
// publication (which masks the pause by line range) keeps exactly those.
func TestAReplacementDuringAPauseIsReconciledAfterTheResume(t *testing.T) {
	repo, agentID, source, cursor := capturedFirstTurn(t) // "captured turn 1" captured; "the owed turn" (at+1m) unread
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	at := state.StartedAt.Add(time.Second)
	pausedAt, resumedAt := at.Add(2*time.Minute), at.Add(4*time.Minute)
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		s.Lifecycle = []session.LifecycleEvent{{Action: session.LifecycleActionPause, At: pausedAt, Seq: s.EntryCount}}
		s.SuspendedAt = &pausedAt
	}))
	appendClaudeEntries(t, source, at, cursorMarkTurn("PAUSE-TIME TURN", at.Add(3*time.Minute)))
	replace(t, source, padCaptured(t))
	adapter := &recordedOffsets{}
	adapters.Unregister("claude-code")
	adapters.Register(adapter)
	raw := filepath.Join(state.SessionPath, "raw.jsonl")
	before := mustRead(t, raw)

	capture, err := session.CaptureHookEntries(t.Context(), repo, agentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
	require.NoError(t, err)
	require.Equal(t, session.HookStatusDeferred, capture.Status)
	require.Empty(t, adapter.asked, "nothing read while paused")
	require.Equal(t, before, mustRead(t, raw))
	paused, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Equal(t, cursor, paused.SourceOffset, "the cursor did not advance")

	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		s.Lifecycle = append(s.Lifecycle, session.LifecycleEvent{Action: session.LifecycleActionResume, At: resumedAt, Seq: s.EntryCount})
		s.SuspendedAt = nil
	}))
	appendClaudeEntries(t, source, at, cursorMarkTurn("after the resume", at.Add(5*time.Minute)))
	capture, err = session.CaptureHookEntries(t.Context(), repo, agentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
	require.NoError(t, err)
	require.Equal(t, session.HookStatusOK, capture.Status)
	require.Equal(t, []int64{0}, adapter.asked, "reconciled on the first capture after the resume")

	resumed, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.NoError(t, maskCachedRecordingForPublication(raw, repo, resumed))
	published := string(mustRead(t, raw))
	require.Equal(t, 1, strings.Count(published, "captured turn 1"))
	require.Equal(t, 1, strings.Count(published, "the owed turn"), "the pre-pause turn survives the mask")
	require.Equal(t, 1, strings.Count(published, "after the resume"))
	require.NotContains(t, published, "PAUSE-TIME TURN")
}

// A stop that finds a paused recording's cursor moved does not refuse: it
// closes the open pause where it stands (as a resume would, marked as closed by
// the stop) and reconciles by time. The turn stamped inside the pause is never
// written; the unread turn from before the pause is.
func TestStopClosesAPausedRecordingsPauseAndReconciles(t *testing.T) {
	repo, agentID, source, _ := capturedFirstTurn(t) // "the owed turn" unread, at+1m
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	at := state.StartedAt.Add(time.Second)
	pausedAt := at.Add(90 * time.Second)
	appendClaudeEntries(t, source, at, cursorMarkTurn("PAUSE-TIME TURN", at.Add(2*time.Minute)))
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		s.Lifecycle = []session.LifecycleEvent{{Action: session.LifecycleActionPause, At: pausedAt, Seq: s.EntryCount}}
		s.SuspendedAt = &pausedAt
	}))
	replace(t, source, padCaptured(t))
	adapter := &recordedOffsets{}

	written, err := stopWith(t, repo, agentID, adapter)

	require.NoError(t, err)
	require.Equal(t, []int64{0}, adapter.asked)
	require.Equal(t, 1, strings.Count(written, "captured turn 1"))
	require.Equal(t, 1, strings.Count(written, "the owed turn"))
	require.NotContains(t, written, "PAUSE-TIME TURN")
	stored, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Nil(t, stored.SuspendedAt, "the pause is closed")
	last := stored.Lifecycle[len(stored.Lifecycle)-1]
	require.Equal(t, session.LifecycleActionStop, last.Action)
	require.Equal(t, pauseClosedByStop, last.Reason)
	require.Equal(t, 1, last.Seq, "closed at the entry count it stood at")
}

// A drain that does not finish takes the pause's closing back.
func TestAFailedStopReopensThePauseItClosed(t *testing.T) {
	repo, agentID, source, _ := capturedFirstTurn(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	pausedAt := state.StartedAt.Add(time.Hour)
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		s.Lifecycle = []session.LifecycleEvent{{Action: session.LifecycleActionPause, At: pausedAt, Seq: s.EntryCount}}
		s.SuspendedAt = &pausedAt
	}))
	replace(t, source, padCaptured(t))
	before := mustRead(t, filepath.Join(state.SessionPath, "raw.jsonl"))
	adapter := &failsToRead{}

	_, err = stopWith(t, repo, agentID, adapter)

	require.Error(t, err)
	stored, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.NotNil(t, stored.SuspendedAt, "paused again")
	require.True(t, stored.SuspendedAt.Equal(pausedAt))
	require.Len(t, stored.Lifecycle, 1, "the closing event is gone")
	require.Equal(t, before, mustRead(t, filepath.Join(state.SessionPath, "raw.jsonl")))

	revertPauseClose(nil) // nothing to revert, nothing to fail
	revertPauseClose(stored)
}

// failsToRead is a Claude reader whose reads fail.
type failsToRead struct{ rewindingClaudeAdapter }

func (a *failsToRead) ReadFromOffset(string, int64) ([]adapters.RawEntry, int64, error) {
	return nil, 0, fmt.Errorf("the transcript cannot be read")
}

// swapsAfterReading reads as a reader does, then, once, replaces the
// transcript with another file of the same length.
type swapsAfterReading struct {
	testClaudeCodeAdapter
	replacement []byte
	swapped     bool
}

func (a *swapsAfterReading) Name() string { return "codex" }

func (a *swapsAfterReading) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	entries, next, err := a.testClaudeCodeAdapter.ReadFromOffset(path, offset)
	if !a.swapped {
		a.swapped = true
		_ = os.WriteFile(path+".replacement", a.replacement, 0o644)
		_ = os.Rename(path+".replacement", path)
	}
	return entries, next, err
}

// A read in which every entry fails the start filter still moves the cursor,
// and pins it. If the transcript was replaced after that read by another of
// the same length (here holding a post-start turn), the pin would be of the
// replacement and the cursor would then skip its turn as held. The read is
// checked after the pin is taken: it defers, the cursor stays, and the next
// read takes the replacement's turn.
func TestAFilteredReadOfAReplacedTranscriptDefersAndTheNextTakesIt(t *testing.T) {
	repo, agentID, source := setupHandleAfterToolTest(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	turn := func(text, when string) string {
		return `{"type":"user","timestamp":"` + when + `","message":{"role":"user","content":"` + text + `"}}`
	}
	appendClaudeEntries(t, source, time.Now(), turn("old", "2020-01-01T00:00:00Z"))
	replacement := []byte(strings.NewReplacer(`"old"`, `"new"`, "2020-01-01", "2099-01-01").Replace(string(mustRead(t, source))))
	require.Equal(t, len(mustRead(t, source)), len(replacement), "equal length")
	adapter := &swapsAfterReading{replacement: replacement}
	original, _ := adapters.GetAdapter("codex")
	adapters.Unregister("codex")
	adapters.Register(adapter)
	t.Cleanup(func() {
		adapters.Unregister("codex")
		if original != nil {
			adapters.Register(original)
		}
	})
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) { s.AdapterName = "codex" }))
	start := state.SourceOffset

	capture, err := session.CaptureHookEntries(t.Context(), repo, agentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
	require.NoError(t, err)
	require.Equal(t, session.HookStatusDeferred, capture.Status)
	stored, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Equal(t, start, stored.SourceOffset, "the cursor stays")
	require.Nil(t, stored.CursorMark, "no pin of the replacement")

	capture, err = session.CaptureHookEntries(t.Context(), repo, agentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
	require.NoError(t, err)
	require.Equal(t, session.HookStatusOK, capture.Status)
	require.Equal(t, 1, strings.Count(string(mustRead(t, filepath.Join(state.SessionPath, "raw.jsonl"))), "new"), "the replacement's turn is captured")
}

// A stop whose cursor moved but whose captured file cannot be read to
// reconcile against defers, never reading from the cursor.
func TestStopDefersWhenTheCapturedFileCannotBeReadToReconcile(t *testing.T) {
	repo, agentID, source, cursor := capturedFirstTurn(t)
	replace(t, source, padCaptured(t))
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)

	_, err = finalDrainStart(state, filepath.Join(t.TempDir(), "missing-raw.jsonl"), cursor, false)

	require.ErrorContains(t, err, "reconcile a replaced transcript")
}

// The pause a stop closes: nothing to close when not paused, the stop's own
// time when it has one, a recording that cannot be updated is an error, and a
// pause that cannot be reopened is logged, never fatal.
func TestClosingAPauseForAStop(t *testing.T) {
	repo, agentID, _, _ := capturedFirstTurn(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)

	require.NoError(t, closePauseForStop(state), "not paused: nothing to close")
	require.Empty(t, state.Lifecycle)

	pausedAt, stoppedAt := state.StartedAt.Add(time.Minute), state.StartedAt.Add(time.Hour)
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		s.Lifecycle = []session.LifecycleEvent{{Action: session.LifecycleActionPause, At: pausedAt, Seq: s.EntryCount}}
		s.SuspendedAt = &pausedAt
	}))
	state, err = session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	state.StoppedAt = &stoppedAt
	require.NoError(t, closePauseForStop(state))
	last := state.Lifecycle[len(state.Lifecycle)-1]
	require.True(t, last.At.Equal(stoppedAt), "at the stop's own time")
	require.Nil(t, state.SuspendedAt)

	gone := *state
	gone.SessionPath = filepath.Join(t.TempDir(), "gone")
	require.Error(t, closePauseForStop(&gone))
	revertPauseClose(&gone) // logs, does not fail
}

// A stop whose recording cannot be updated cannot close the pause it found, and
// does not go on to reconcile into it.
func TestStopFailsWhenItCannotClosePausedRecordingsPause(t *testing.T) {
	repo, agentID, source, cursor := capturedFirstTurn(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	pausedAt := state.StartedAt.Add(time.Hour)
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		s.Lifecycle = []session.LifecycleEvent{{Action: session.LifecycleActionPause, At: pausedAt, Seq: s.EntryCount}}
		s.SuspendedAt = &pausedAt
	}))
	state, err = session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	replace(t, source, padCaptured(t))
	require.NoError(t, os.Remove(filepath.Join(state.SessionPath, ".recording.json")))

	_, err = finalDrainStart(state, filepath.Join(state.SessionPath, "raw.jsonl"), cursor, false)

	require.ErrorContains(t, err, "close the pause for the stop")
}

// A stop that fails after its terminal trace boundary gives capture back with
// the trace checkpoint it replaced, in the recording and its authorization, so
// the stop that finishes later is traced over the work in between.
func TestRollBackStopRestoresTheTraceCheckpoint(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(config, []byte("trace:\n  enabled: true\n"), 0o600))
	t.Setenv("OX_USER_CONFIG", config)
	repo, agentID, _ := setupHandleAfterToolTest(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.NotNil(t, state.Trace, "trace capture is on for this recording")
	boundaries := len(state.Trace.Boundaries)

	var checkpoint *session.TraceCheckpoint
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		checkpoint = session.CheckpointTrace(s)
		s.RecordTraceBoundary("stop", time.Now())
	}))
	require.NoError(t, session.MarkExplicitStop(repo, agentID))
	stopped, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Len(t, stopped.Trace.Boundaries, boundaries+1)

	rollBackStop(repo, state, checkpoint)

	rolled, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Len(t, rolled.Trace.Boundaries, boundaries, "the stop's boundary is gone")
	require.False(t, session.HasExplicitStop(repo, agentID))
	rolled.RecordTraceBoundary("stop", time.Now())
	require.Len(t, rolled.Trace.Boundaries, boundaries+1, "the authorization matches again: a later stop is recorded")
}

// A paused stop that closes the pause and reconciles, then does not finish
// (publication fails), is undone whole: the recording is back as it was and
// raw.jsonl is cut to its size then, so the turn from before the pause is not
// left under the reopened pause's range, where publication would mask it by
// position. The retry reconciles again and publishes it exactly once.
func TestAFailedPausedStopIsUndoneAndTheRetryPublishesThePrePauseTurnOnce(t *testing.T) {
	repo, agentID, source, _ := capturedFirstTurn(t) // "the owed turn" at+1m is unread
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	at := state.StartedAt.Add(time.Second)
	pausedAt := at.Add(90 * time.Second)
	appendClaudeEntries(t, source, at, cursorMarkTurn("PAUSE-TIME TURN", at.Add(2*time.Minute)))
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		s.Lifecycle = []session.LifecycleEvent{{Action: session.LifecycleActionPause, At: pausedAt, Seq: s.EntryCount}}
		s.SuspendedAt = &pausedAt
	}))
	replace(t, source, padCaptured(t))
	raw := filepath.Join(state.SessionPath, "raw.jsonl")
	before := mustRead(t, raw)
	stateBefore, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)

	written, err := stopWith(t, repo, agentID, &recordedOffsets{})
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(written, "the owed turn"))

	// publication fails after the drain: the stop is taken back
	latest, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	revertPauseClose(latest)
	restored, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.Equal(t, stateBefore.SourceOffset, restored.SourceOffset)
	require.Equal(t, stateBefore.EntryCount, restored.EntryCount)
	require.Equal(t, stateBefore.TranscriptEpoch, restored.TranscriptEpoch)
	require.Equal(t, stateBefore.Lifecycle, restored.Lifecycle)
	require.NotNil(t, restored.SuspendedAt)
	require.Equal(t, before, mustRead(t, raw), "raw.jsonl is cut back")

	// the retry: closes the pause again, reconciles again, publishes once
	written, err = stopWith(t, repo, agentID, &recordedOffsets{})
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(written, "the owed turn"), "once, not beside a copy the failed stop left")
	final, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.NoError(t, maskCachedRecordingForPublication(raw, repo, final))
	published := string(mustRead(t, raw))
	require.Equal(t, 1, strings.Count(published, "the owed turn"), "published, outside the closed pause range")
	require.NotContains(t, published, "PAUSE-TIME TURN")
}

// The mask check by position: exactly the entries inside a paused range are
// withheld, whatever the counts say.
func TestValidateMaskPositions(t *testing.T) {
	pause := func(seq int) session.LifecycleEvent {
		return session.LifecycleEvent{Action: session.LifecycleActionPause, Seq: seq}
	}
	resume := func(seq int) session.LifecycleEvent {
		return session.LifecycleEvent{Action: session.LifecycleActionResume, Seq: seq}
	}
	stop := func(seq int) session.LifecycleEvent {
		return session.LifecycleEvent{Action: session.LifecycleActionStop, Seq: seq}
	}
	for name, tc := range map[string]struct {
		retained  []bool
		lifecycle []session.LifecycleEvent
		ok        bool
	}{
		"nothing paused":                    {[]bool{true, true}, nil, true},
		"a closed range withheld":           {[]bool{true, false, true}, []session.LifecycleEvent{pause(1), resume(2)}, true},
		"an open range withheld to the end": {[]bool{true, false, false}, []session.LifecycleEvent{pause(1)}, true},
		"closed by a stop":                  {[]bool{true, false, true}, []session.LifecycleEvent{pause(1), stop(2)}, true},
		"same counts, wrong positions":      {[]bool{false, true, true}, []session.LifecycleEvent{pause(1), resume(2)}, false},
		"an entry outside the range lost":   {[]bool{true, false, false}, []session.LifecycleEvent{pause(1), resume(2)}, false},
		"a paused entry leaked":             {[]bool{true, true, true}, []session.LifecycleEvent{pause(1), resume(2)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			msg := validateMaskPositions(tc.retained, tc.lifecycle)
			if tc.ok {
				require.Empty(t, msg)
			} else {
				require.Contains(t, msg, "mask invariant")
			}
		})
	}
}

// A stop taken back that cannot put everything back says so and goes on: a
// trace checkpoint that cannot be restored, a recording that is gone, a
// raw.jsonl that is gone. None of it is fatal, and none restores half.
func TestATakenBackStopThatCannotRestoreEverythingLogsAndGoesOn(t *testing.T) {
	repo, agentID, _, _ := capturedFirstTurn(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)

	require.False(t, restoreTraceAfterFailedStop(state, nil), "no trace capture: nothing to restore")

	// a paused stop's undo whose raw.jsonl is gone, and whose recording is gone
	pausedAt := state.StartedAt.Add(time.Hour)
	require.NoError(t, session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *session.RecordingState) {
		s.Lifecycle = []session.LifecycleEvent{{Action: session.LifecycleActionPause, At: pausedAt, Seq: s.EntryCount}}
		s.SuspendedAt = &pausedAt
	}))
	state, err = session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.NoError(t, closePauseForStop(state))
	require.NoError(t, os.Remove(filepath.Join(state.SessionPath, "raw.jsonl")))
	revertPauseClose(state) // the cut cannot be made: logged, the state is restored
	restored, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	require.NotNil(t, restored.SuspendedAt)

	require.NoError(t, closePauseForStop(restored))
	require.NoError(t, os.Remove(filepath.Join(state.SessionPath, ".recording.json")))
	revertPauseClose(restored) // the recording cannot be updated: logged
}

// A trace checkpoint is not restored into a recording that is gone: reported as
// not restored, never fatal.
func TestATraceCheckpointIsNotRestoredIntoAGoneRecording(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(config, []byte("trace:\n  enabled: true\n"), 0o600))
	t.Setenv("OX_USER_CONFIG", config)
	repo, agentID, _ := setupHandleAfterToolTest(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	checkpoint := session.CheckpointTrace(state)
	require.NotNil(t, checkpoint)
	require.NoError(t, os.Remove(filepath.Join(state.SessionPath, ".recording.json")))

	require.False(t, restoreTraceAfterFailedStop(state, checkpoint))
}

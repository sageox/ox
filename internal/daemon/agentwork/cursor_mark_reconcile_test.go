package agentwork

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/require"
)

// wholeRead is what a reader returns for a replaced transcript read from its
// start: each turn at its own time.
func wholeRead(adapter *tailAdapter, next int64, turns map[string]time.Time, order []string) {
	adapter.want, adapter.next, adapter.entries = 0, next, nil
	for _, text := range order {
		adapter.entries = append(adapter.entries, adapters.RawEntry{Timestamp: turns[text], Role: adapterprotocol.RoleUser, Content: text})
	}
}

// lengthenFirstRecord replaces the transcript with one whose first record is
// longer, as an atomic save does, and returns its size.
func lengthenFirstRecord(t *testing.T, transcript string) int64 {
	t.Helper()
	data := mustReadFile(t, transcript)
	longer := strings.Replace(string(data), `"content":"turn 1"`, `"content":"turn 1","padding":"`+strings.Repeat("x", 250)+`"`, 1)
	require.NotEqual(t, string(data), longer)
	require.NoError(t, os.WriteFile(transcript, []byte(longer), 0o600))
	return int64(len(longer))
}

// After a replacement, recovery reconciles the owed tail by time, and every
// turn it takes is placed against the recording's pauses and its stop like any
// other: a turn stamped inside a pause, and one written after the stop, are
// never written; one after the resume still is.
func TestRecoveryAfterAReplacementPlacesTheTurnsItTakes(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, transcript, at := pinnedOwedTail(t, adapter)
	state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)
	require.NotNil(t, state.StoppedAt)
	state.Lifecycle = []session.LifecycleEvent{
		{Action: session.LifecycleActionPause, At: at(6)},
		{Action: session.LifecycleActionResume, At: at(8)},
	}
	writeRecordingState(t, recPath, *state)
	next := lengthenFirstRecord(t, transcript)
	turns := map[string]time.Time{
		"turn 1": at(1), "turn 2": at(2), "turn 3": at(3), "turn 4": at(4), "turn 5": at(5),
		"IN THE PAUSE": at(7), "after the resume": at(9), "AFTER THE STOP": state.StoppedAt.Add(time.Minute),
	}
	wholeRead(adapter, next, turns, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "IN THE PAUSE", "after the resume", "AFTER THE STOP"})

	NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

	require.Equal(t, []int64{0}, adapter.readAt())
	require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "after the resume"}, capturedTurns(t, rawPath))
	require.NotContains(t, string(mustReadFile(t, rawPath)), "IN THE PAUSE")
	require.NoFileExists(t, recPath)
}

// The tail watcher checks the persisted cursor before every read, not only at
// its start: a transcript replaced after the last capture is read whole and
// reconciled by time, so the turns already captured are not appended again,
// and the cursor moves onto the replacement it read.
func TestThePollReconcilesATranscriptReplacedUnderItsCursor(t *testing.T) {
	if testing.Short() {
		t.Skip("short: drives the polling loop across wait intervals")
	}
	adapter := &tailAdapter{}
	_, recPath, rawPath, transcript, at := pinnedOwedTail(t, adapter)
	dir := filepath.Dir(recPath)
	state, err := session.ReadRecordingStateFile(dir)
	require.NoError(t, err)
	state.StoppedAt, state.FinalDrainPending, state.WatchMode = nil, false, "tail"
	writeRecordingState(t, recPath, *state)
	next := lengthenFirstRecord(t, transcript)
	wholeTranscript(adapter, at, next)

	rw, err := session.NewRawWriter(rawPath, "")
	require.NoError(t, err)
	defer rw.Close()
	m := NewSessionWatcherManager(slog.New(slog.DiscardHandler))
	aw := &activeWatcher{sessionName: "s", adapterName: "codex", projectRoot: state.WorkspacePath, sessionFile: transcript, cachePath: dir, nativeID: owedTailNativeID}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.pollSession(ctx, aw, adapter, rw, state.SourceOffset) }()
	require.Eventually(t, func() bool { return strings.Contains(string(mustReadFile(t, rawPath)), "turn 6") }, 6*pollInterval, 50*time.Millisecond)
	cancel()
	<-done

	require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "turn 6"}, capturedTurns(t, rawPath))
	require.Equal(t, int64(0), adapter.readAt()[0], "never read from the stale cursor")
	stored, err := session.ReadRecordingStateFile(dir)
	require.NoError(t, err)
	require.Equal(t, next, stored.SourceOffset)
	require.Equal(t, 1, stored.TranscriptEpoch)
	check, err := stored.CheckCursor()
	require.NoError(t, err)
	require.Equal(t, session.CursorHeld, check)
}

// A cursor that cannot be checked reads nothing from it.
func TestAWatcherReadDefersWhenTheCursorCannotBeChecked(t *testing.T) {
	adapter := &tailAdapter{}
	_, recPath, _, transcript, _ := pinnedOwedTail(t, adapter)
	require.NoError(t, os.Remove(transcript))
	require.NoError(t, os.Mkdir(transcript, 0o700)) // opens, cannot be read
	state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)

	_, err = watcherReadFrom(&activeWatcher{cachePath: filepath.Dir(recPath)}, state.SourceOffset)

	require.ErrorIs(t, err, session.ErrCaptureDeferred)
}

// A watcher's batch that defers after the pin fails leaves raw.jsonl as it was
// (nothing written), and its retry commits the turn once.
func TestAWatcherRetryAfterAFailedPinCommitsOnce(t *testing.T) {
	transcript := filepath.Join(t.TempDir(), "rollout.jsonl")
	body := strings.Repeat("a", 99) + "\n" + strings.Repeat("b", 99) + "\n"
	require.NoError(t, os.WriteFile(transcript, []byte(body), 0o600))
	dir, rawPath, rw := newAppendFixture(t, session.RecordingState{AgentID: "OxWatch", AdapterName: "codex", SessionFile: transcript})
	m := newTestWatcherManager(t)
	aw := &activeWatcher{cachePath: dir, sessionName: "s"}
	entries := func() []session.Entry { return []session.Entry{{Type: session.EntryTypeUser, Content: "the one turn"}} }

	require.NoError(t, os.Remove(transcript))
	require.ErrorIs(t, m.appendBatch(aw, rw, entries(), 200, session.TranscriptCheck{}), session.ErrCaptureDeferred)
	require.NoError(t, os.WriteFile(transcript, []byte(body), 0o600))
	require.NoError(t, m.appendBatch(aw, rw, entries(), 200, session.TranscriptCheck{}))

	require.Equal(t, 1, strings.Count(string(mustReadFile(t, rawPath)), "the one turn"))
}

// The catch-up a restarted watcher makes first reads the persisted cursor like
// the poll does: a transcript replaced while the daemon was down (the first
// record longer, the last not yet captured) is read whole and reconciled by
// time, so the captured turns are not appended again.
func TestARestartedWatcherReconcilesAReplacedTranscript(t *testing.T) {
	if testing.Short() {
		t.Skip("short: fsnotify watcher test")
	}
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, transcript, at := pinnedOwedTail(t, adapter)
	dir := filepath.Dir(recPath)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	root := filepath.Join(home, ".codex", "sessions")
	require.NoError(t, os.MkdirAll(root, 0o755))
	moved := filepath.Join(root, filepath.Base(transcript))
	require.NoError(t, os.Rename(transcript, moved))
	state, err := session.ReadRecordingStateFile(dir)
	require.NoError(t, err)
	state.SessionFile, state.WatchMode, state.StoppedAt, state.FinalDrainPending = moved, "tail", nil, false
	state.ParentPID = os.Getpid() // an agent still alive
	state.CursorMark, err = session.NewCursorMark(state, state.SourceOffset)
	require.NoError(t, err)
	writeRecordingState(t, recPath, *state)
	next := lengthenFirstRecord(t, moved)
	wholeTranscript(adapter, at, next)
	mgr := newTestWatcherManager(t)
	mgr.SetHomeDirForTest(home)
	defer mgr.StopAll()

	require.Equal(t, 1, mgr.DetectAndRestart(ledgerPath))

	require.Eventually(t, func() bool { return len(capturedTurns(t, rawPath)) >= 6 }, 4*time.Second, 50*time.Millisecond)
	require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "turn 6"}, capturedTurns(t, rawPath))
	require.Equal(t, int64(0), adapter.readAt()[0], "never read from the stale cursor")
}

// A watcher whose cursor cannot be checked against the transcript reads
// nothing from it, at catch-up or on any poll, and writes nothing.
//
// The recording is for an adapter with no source-binding check: Codex's
// binding reads the transcript's first line before a watcher starts, so an
// unreadable Codex transcript is refused there and never reaches the cursor
// check this test is about.
func TestAWatcherThatCannotCheckItsCursorReadsNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("short: fsnotify watcher test")
	}
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, transcript, _ := pinnedOwedTailFor(t, "aider", adapter)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	root := filepath.Join(home, ".sageox", "cache", "sessions")
	require.NoError(t, os.MkdirAll(root, 0o755))
	moved := filepath.Join(root, filepath.Base(transcript))
	require.NoError(t, os.Remove(transcript))
	require.NoError(t, os.Mkdir(moved, 0o700)) // opens, cannot be read
	state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)
	state.SessionFile, state.WatchMode, state.StoppedAt, state.FinalDrainPending, state.ParentPID = moved, "tail", nil, false, os.Getpid()
	writeRecordingState(t, recPath, *state)
	before := mustReadFile(t, rawPath)
	logs := &lockedBuffer{}
	mgr := NewSessionWatcherManager(slog.New(slog.NewTextHandler(logs, nil)))
	mgr.SetHomeDirForTest(home)
	defer mgr.StopAll()

	require.Equal(t, 1, mgr.DetectAndRestart(ledgerPath))
	// the catch-up defers at once, and the first poll tick again
	require.Eventually(t, func() bool {
		out := logs.String()
		return strings.Contains(out, "catch-up deferred") && strings.Contains(out, "capture deferred: the capture cursor could not be checked")
	}, 6*pollInterval, 50*time.Millisecond)

	require.Empty(t, adapter.readAt())
	require.Equal(t, before, mustReadFile(t, rawPath))
}

// headerOnly empties the captured turns of an owed-tail recording, as when
// every entry was dropped as before its start or as paused, and returns its
// state.
func headerOnly(t *testing.T, recPath, rawPath string) *session.RecordingState {
	t.Helper()
	require.NoError(t, os.WriteFile(rawPath, []byte(`{"_meta":{"agent_type":"codex"}}`+"\n"), 0o600))
	state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)
	state.EntryCount = 0
	writeRecordingState(t, recPath, *state)
	return state
}

// A recording with nothing captured reconciles after its own start, never
// after the zero time: a replacement under its cursor must not let the
// transcript's history from before the recording into the watcher's batch.
func TestAWatcherReconcileOfAHeaderOnlyRecordingKeepsToTheStart(t *testing.T) {
	adapter := &tailAdapter{}
	_, recPath, rawPath, transcript, at := pinnedOwedTail(t, adapter)
	state := headerOnly(t, recPath, rawPath)
	next := lengthenFirstRecord(t, transcript)

	plan, err := watcherReadFrom(&activeWatcher{cachePath: filepath.Dir(recPath)}, state.SourceOffset)
	require.NoError(t, err)
	require.NotNil(t, plan.reconcileAfter)
	require.False(t, plan.reconcileAfter.Before(state.StartedAt), "never earlier than the recording's start")

	rw, err := session.NewRawWriter(rawPath, "")
	require.NoError(t, err)
	defer rw.Close()
	rw.ReconcileCompactedTail(*plan.reconcileAfter)
	m := NewSessionWatcherManager(slog.New(slog.DiscardHandler))
	entries := []session.Entry{
		{Type: session.EntryTypeUser, Content: "PRE-START HISTORY", Timestamp: state.StartedAt.Add(-time.Hour)},
		{Type: session.EntryTypeUser, Content: "post-start turn", Timestamp: at(3)},
	}
	require.NoError(t, m.appendBatch(&activeWatcher{cachePath: filepath.Dir(recPath)}, rw, entries, next, plan.atRead))
	require.Equal(t, []string{"post-start turn"}, capturedTurns(t, rawPath))
}

// A paused recording's moved cursor is not read at all by the watcher: it
// defers until the resume.
func TestAWatcherDefersAMovedCursorWhilePaused(t *testing.T) {
	adapter := &tailAdapter{}
	_, recPath, _, transcript, _ := pinnedOwedTail(t, adapter)
	state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)
	pausedAt := state.StartedAt.Add(time.Minute)
	state.SuspendedAt = &pausedAt
	state.Lifecycle = []session.LifecycleEvent{{Action: session.LifecycleActionPause, At: pausedAt, Seq: state.EntryCount}}
	writeRecordingState(t, recPath, *state)
	lengthenFirstRecord(t, transcript)

	_, err = watcherReadFrom(&activeWatcher{cachePath: filepath.Dir(recPath)}, state.SourceOffset)

	require.ErrorIs(t, err, session.ErrCaptureDeferred)
}

// Recovery of a recording with nothing captured reads from its start
// boundary, whatever happened to the transcript, and takes nothing from
// before the recording began.
func TestRecoveryOfAHeaderOnlyRecordingTakesNothingFromBeforeItsStart(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, transcript, at := pinnedOwedTail(t, adapter)
	state := headerOnly(t, recPath, rawPath)
	next := lengthenFirstRecord(t, transcript)
	adapter.want, adapter.next = 0, next
	adapter.entries = []adapters.RawEntry{
		{Timestamp: state.StartedAt.Add(-time.Hour), Role: adapterprotocol.RoleUser, Content: "PRE-START HISTORY"},
		{Timestamp: at(3), Role: adapterprotocol.RoleUser, Content: "post-start turn"},
	}

	NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

	require.Equal(t, []string{"post-start turn"}, capturedTurns(t, rawPath))
}

// Recovery matches the turns at the newest captured turn's time against what
// was captured by content: a captured one is not imported again, one that was
// not is.
func TestRecoveryImportsUncapturedTurnsThatTieWithTheNewestCaptured(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, transcript, at := pinnedOwedTail(t, adapter)
	next := lengthenFirstRecord(t, transcript)
	adapter.want, adapter.next = 0, next
	adapter.entries = nil
	for _, e := range []struct {
		text string
		at   time.Time
	}{{"turn 1", at(1)}, {"turn 4", at(4)}, {"turn 5", at(5)}, {"turn 5, uncaptured", at(5)}, {"turn 6", at(6)}} {
		adapter.entries = append(adapter.entries, adapters.RawEntry{Timestamp: e.at, Role: adapterprotocol.RoleUser, Content: e.text})
	}

	NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

	require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "turn 5, uncaptured", "turn 6"}, capturedTurns(t, rawPath))
	require.NoFileExists(t, recPath)
}

// Recovery suppresses a tool result the rewritten transcript kept without its
// call, whole, and imports an ordinary result with its call unchanged.
func TestRecoverySuppressesAnOrphanToolResult(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, transcript, at := pinnedOwedTail(t, adapter)
	next := lengthenFirstRecord(t, transcript)
	adapter.want, adapter.next = 0, next
	adapter.entries = []adapters.RawEntry{
		{Timestamp: at(5), Role: adapterprotocol.RoleUser, Content: "turn 5"},
		{Timestamp: at(6), Role: adapterprotocol.RoleTool, ToolName: "Bash", CallID: "toolu_ok", ToolInput: `{"command":"ls"}`},
		{Timestamp: at(6), Role: adapterprotocol.RoleTool, CallID: "toolu_ok", ToolOutput: "main.go"},
		{Timestamp: at(7), Role: adapterprotocol.RoleTool, CallID: "toolu_gone", ToolOutput: "TOPSECRET-ORPHAN"},
	}

	NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

	written := string(mustReadFile(t, rawPath))
	require.NotContains(t, written, "TOPSECRET-ORPHAN")
	require.Contains(t, written, "orphan-tool-result")
	require.Contains(t, written, `"tool_output":"main.go"`)
	require.NoFileExists(t, recPath)
}

// Recovery pins the transcript before it checks the cursor, so a replacement
// between the check and the read cannot become the baseline of a read from a
// cursor it moved. The first pass here finds the transcript changed under its
// read and keeps the marker with nothing written; the next reads it settled,
// finds the cursor moved, and reconciles: each turn once.
func TestRecoveryDoesNotTrustAReplacementBetweenTheCursorCheckAndTheRead(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, transcript, at := pinnedOwedTail(t, adapter)
	var next int64
	state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)
	cursor := state.SourceOffset
	previous := recoveryAfterCursorCheck
	recoveryAfterCursorCheck = func() {
		// a complete record inserted before the captured turns
		data := mustReadFile(t, transcript)
		lines := strings.SplitAfterN(string(data), "\n", 2)
		inserted := []byte(lines[0] + `{"type":"event_msg"}` + "\n" + lines[1])
		require.NoError(t, os.WriteFile(transcript, inserted, 0o600))
		next = int64(len(inserted))
		wholeTranscript(adapter, at, next)
	}
	t.Cleanup(func() { recoveryAfterCursorCheck = previous })
	handler := NewSessionFinalizeHandlerForTest(nil)

	handler.DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
	require.Equal(t, []int64{cursor}, adapter.readAt(), "the first pass read from the stale cursor, and got the replayed turns back")
	require.FileExists(t, recPath, "the marker stays")
	require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5"}, capturedTurns(t, rawPath), "nothing appended")

	recoveryAfterCursorCheck = previous
	handler.DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
	require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "turn 6"}, capturedTurns(t, rawPath))
	require.NoFileExists(t, recPath)
}

// Recovery classifies a result by the calls of the whole read: a benign call
// from before the recording began (never written itself) keeps its result's
// output, and a credential call suppresses it.
func TestRecoveryKeepsAResultWhoseCallPredatesTheRecording(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, transcript, at := pinnedOwedTail(t, adapter)
	state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)
	before := state.StartedAt.Add(-time.Hour)
	next := lengthenFirstRecord(t, transcript)
	adapter.want, adapter.next = 0, next
	adapter.entries = []adapters.RawEntry{
		{Timestamp: before, Role: adapterprotocol.RoleTool, ToolName: "Bash", CallID: "toolu_ls", ToolInput: `{"command":"ls"}`},
		{Timestamp: before, Role: adapterprotocol.RoleTool, ToolName: "Bash", CallID: "toolu_op", ToolInput: `{"command":"op item get vault-login --reveal"}`},
		{Timestamp: at(6), Role: adapterprotocol.RoleTool, CallID: "toolu_ls", ToolOutput: "main.go"},
		{Timestamp: at(7), Role: adapterprotocol.RoleTool, CallID: "toolu_op", ToolOutput: "TOPSECRET-PASSWORD"},
	}

	NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

	written := string(mustReadFile(t, rawPath))
	require.Contains(t, written, `"tool_output":"main.go"`)
	require.NotContains(t, written, "TOPSECRET-PASSWORD")
	require.Contains(t, written, "[REDACTED:credential-output:op-item-get]")
	require.NotContains(t, written, "orphan")
	require.NotContains(t, written, `"command"`, "the calls from before the recording are not written")
}

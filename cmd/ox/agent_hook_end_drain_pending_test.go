package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/require"
)

// endDrainAdapter is an incremental reader for the SessionEnd hook's drain,
// registered under its own name.
type endDrainAdapter struct {
	finalDrainAdapter
	name string
}

func (a *endDrainAdapter) Name() string { return a.name }

// endDrainRecording starts a recording through adapter, paused at byte 200 of
// its transcript and resumed at byte 300, both fingerprinted, with SessionEnd
// handing nothing to a stop or the daemon (it reaches its own drain) and every
// finalize request recorded in finalized.
func endDrainRecording(t *testing.T, adapter *endDrainAdapter) (projectRoot string, state *session.RecordingState, transcript string, finalized *[]string) {
	t.Helper()
	projectRoot, _ = setupTestProject(t)
	t.Setenv("OX_USER_CONFIG", filepath.Join(t.TempDir(), "absent.yaml"))
	t.Setenv("OX_SESSION_PUBLISHING", "auto")
	adapters.Register(adapter)
	t.Cleanup(func() { adapters.Unregister(adapter.name) })
	priorStop := runSessionStopAtEnd
	runSessionStopAtEnd = func(string, string) error { return errSessionStopNotLaunched }
	t.Cleanup(func() { runSessionStopAtEnd = priorStop })
	finalized = &[]string{}
	priorIPC := sendHookFinalizeIPC
	sendHookFinalizeIPC = func(p daemon.SessionFinalizeIPCPayload) error {
		*finalized = append(*finalized, p.CachePath)
		return nil
	}
	t.Cleanup(func() { sendHookFinalizeIPC = priorIPC })

	transcript = filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 200), 0o600))
	state, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID: "OxEndDrain", AdapterName: adapter.name, SessionFile: transcript, StartOffset: 100, StartOffsetKnown: true, Username: "person-a",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.ClearRecordingStateAt(state.SessionPath, state.SessionID) })
	pausedAt := state.StartedAt.Add(time.Second) // within the recording
	require.NoError(t, session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *session.RecordingState) {
		pause, pauseMark, err := session.MeasureTranscript(s)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 300), 0o600))
		resume, resumeMark, err := session.MeasureTranscript(s)
		require.NoError(t, err)
		s.Lifecycle = append(s.Lifecycle,
			session.LifecycleEvent{Action: session.LifecycleActionPause, At: pausedAt, Offset: pause, Fingerprint: pauseMark},
			session.LifecycleEvent{Action: session.LifecycleActionResume, At: pausedAt.Add(time.Minute), Offset: resume, Fingerprint: resumeMark})
	}))
	require.NoError(t, os.WriteFile(filepath.Join(state.SessionPath, ledgerFileRaw), []byte(`{"type":"header","metadata":{"agent_id":"OxEndDrain"}}`+"\n"), 0o600))
	start := int64(240)
	adapter.entries = []adapters.RawEntry{
		// written while paused, stamped after the resume
		{Timestamp: pausedAt.Add(time.Hour), Role: adapterprotocol.RoleAssistant, Content: "PAUSED by position", Start: &start, End: 250},
	}
	adapter.offset = 400
	return projectRoot, state, transcript, finalized
}

// SessionEnd's own drain is its last read of the transcript. One the
// transcript will not settle for (rewritten while it is read) leaves the tail
// unread: the hook persists StoppedAt with FinalDrainPending, keeps the
// recording, and hands nothing to the daemon, so recovery drains the tail
// before anything clears it. And because the flag was set before the drain
// began, a hook that died mid-drain would have left it set as well.
func TestSessionEndKeepsTheRecordingOwingItsTailWhenItsDrainDefers(t *testing.T) {
	adapter := &endDrainAdapter{name: "end-drain-test"}
	var reads int
	var pendingDuringDrain, stoppedDuringDrain bool
	projectRoot, state, transcript, finalized := endDrainRecording(t, adapter)
	rewrite := rewriteDuring(t, transcript, 1<<10, &reads)
	adapter.during = func() {
		// what a hook that dies here leaves behind
		live, err := session.ReadRecordingStateFile(state.SessionPath)
		require.NoError(t, err)
		pendingDuringDrain, stoppedDuringDrain = live.FinalDrainPending, live.StoppedAt != nil
		rewrite()
	}

	require.NoError(t, handleEnd(&HookContext{Phase: phaseEnd, AgentType: adapter.name, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: state.AgentID}}))
	require.Positive(t, reads, "precondition: SessionEnd drained")
	require.True(t, pendingDuringDrain, "the drain is owed before it begins")
	require.False(t, stoppedDuringDrain, "a capture refuses a recording already stopped")

	kept, err := session.ReadRecordingStateFile(state.SessionPath)
	require.NoError(t, err)
	require.NotNil(t, kept, "the recording stays for recovery")
	require.NotNil(t, kept.StoppedAt)
	require.True(t, kept.FinalDrainPending, "recovery drains the tail")
	require.NotNil(t, kept.StopMark, "and drains it up to where the transcript ended at the stop")
	require.Positive(t, kept.StopMark.Offset)
	require.NotNil(t, kept.StopMark.Fingerprint)
	require.Empty(t, *finalized, "nothing is handed to the daemon to finalize from raw.jsonl alone")
	data, err := os.ReadFile(filepath.Join(state.SessionPath, ledgerFileRaw))
	require.NoError(t, err)
	require.NotContains(t, string(data), "PAUSED")
}

// A SessionEnd drain that reads the transcript settled leaves no tail: the
// hook persists StoppedAt with the flag cleared, and hands the recording on.
func TestSessionEndHandsOnARecordingItDrained(t *testing.T) {
	adapter := &endDrainAdapter{name: "end-drain-ok"}
	projectRoot, state, _, finalized := endDrainRecording(t, adapter)
	var stoppedWith *session.RecordingState
	sendHookFinalizeIPC = func(p daemon.SessionFinalizeIPCPayload) error {
		*finalized = append(*finalized, p.CachePath)
		stoppedWith, _ = session.ReadRecordingStateFile(state.SessionPath)
		return nil
	}

	require.NoError(t, handleEnd(&HookContext{Phase: phaseEnd, AgentType: adapter.name, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: state.AgentID}}))
	require.Equal(t, []string{state.SessionPath}, *finalized)
	require.NotNil(t, stoppedWith)
	require.NotNil(t, stoppedWith.StoppedAt)
	require.False(t, stoppedWith.FinalDrainPending, "its tail was read")
	gone, err := session.ReadRecordingStateFile(state.SessionPath)
	require.NoError(t, err)
	require.Nil(t, gone, "cleared once handed on")
}

// /clear reads the stopped recording's tail itself, as SessionEnd does, and
// stops it where the transcript ended: a drain that finished hands it on
// owing nothing (TestClearKeepsTheRecordingWhoseTailItCouldNotDrain covers
// one that did not).
func TestClearDrainsTheTailBeforeHandingOn(t *testing.T) {
	adapter := &endDrainAdapter{name: "clear-drain-test"}
	projectRoot, state, _, finalized := endDrainRecording(t, adapter)
	var stoppedWith *session.RecordingState
	sendHookFinalizeIPC = func(p daemon.SessionFinalizeIPCPayload) error {
		*finalized = append(*finalized, p.CachePath)
		stoppedWith, _ = session.ReadRecordingStateFile(state.SessionPath)
		return nil
	}

	stopSessionForClear(&HookContext{Phase: phaseEnd, AgentType: adapter.name, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: state.AgentID}}, state.AgentID)
	require.NotEmpty(t, *finalized)
	require.NotNil(t, stoppedWith)
	require.NotNil(t, stoppedWith.StoppedAt)
	require.False(t, stoppedWith.FinalDrainPending, "its tail was read")
	require.NotNil(t, stoppedWith.StopMark, "with where the transcript ended at the stop")
	require.Positive(t, stoppedWith.StopMark.Offset)
}

// A held stop whose end drain did not finish still records its hold before
// leaving the recording for recovery: the manual choice is never left to a
// state write alone.
func TestSessionEndHoldsAHeldRecordingWhoseDrainDefers(t *testing.T) {
	adapter := &endDrainAdapter{name: "end-drain-held"}
	var reads int
	projectRoot, state, transcript, finalized := endDrainRecording(t, adapter)
	t.Setenv("OX_SESSION_PUBLISHING", "manual")
	adapter.during = rewriteDuring(t, transcript, 1<<10, &reads)

	require.NoError(t, handleEnd(&HookContext{Phase: phaseEnd, AgentType: adapter.name, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: state.AgentID}}))
	require.True(t, session.IsHeld(state.SessionPath), "the hold is recorded")
	kept, err := session.ReadRecordingStateFile(state.SessionPath)
	require.NoError(t, err)
	require.NotNil(t, kept, "the recording stays for recovery")
	require.True(t, kept.FinalDrainPending)
	require.Empty(t, *finalized)
}

// Two SessionEnds can run at once on one recording. The one whose drain
// defers stops the recording still owing its tail; the other drains next and
// reads nothing from a recording already stopped. Reading nothing is not
// draining: the debt stays, and the recording is kept for recovery rather
// than finalized without its tail.
func TestConcurrentSessionEndsKeepTheDebtTheDeferredOneLeft(t *testing.T) {
	adapter := &endDrainAdapter{name: "end-drain-concurrent"}
	var reads int
	projectRoot, state, transcript, finalized := endDrainRecording(t, adapter)
	adapter.during = rewriteDuring(t, transcript, 1<<10, &reads)
	ctx := &HookContext{Phase: phaseEnd, AgentType: adapter.name, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: state.AgentID}}
	prior := drainAtEnd
	t.Cleanup(func() { drainAtEnd = prior })
	other := false
	drainAtEnd = func(c *HookContext, agentID string, s *session.RecordingState) bool {
		if !other {
			other = true
			require.NoError(t, handleEnd(ctx), "the other SessionEnd runs first, and its drain defers")
		}
		return prior(c, agentID, s)
	}

	require.NoError(t, handleEnd(ctx))
	require.True(t, other)
	kept, err := session.ReadRecordingStateFile(state.SessionPath)
	require.NoError(t, err)
	require.NotNil(t, kept, "kept for recovery")
	require.True(t, kept.FinalDrainPending, "the debt the deferred drain left stays")
	require.Empty(t, *finalized, "nothing finalized without its tail")
}

// A stop's drain settles only its own debt: one that finished clears the flag
// while its token still holds it, never after another stop took the debt on.
func TestSettleFinalDrainClearsOnlyItsOwnDebt(t *testing.T) {
	for name, tc := range map[string]struct {
		held    string
		drained bool
		owed    bool
	}{
		"its own, drained":           {"mine", true, false},
		"another stop's, drained":    {"theirs", true, true},
		"its own, the drain stopped": {"mine", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := &session.RecordingState{FinalDrainPending: true, FinalDrainToken: tc.held}
			settleFinalDrain(s, "mine", tc.drained)
			require.Equal(t, tc.owed, s.FinalDrainPending)
		})
	}
}

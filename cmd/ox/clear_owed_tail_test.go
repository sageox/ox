package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/require"
)

// startBeside starts the agent's next recording, as prime does after /clear,
// owned by this live process so no sweep takes it for an orphan.
func startBeside(t *testing.T, projectRoot, agentID, adapterName, transcript string) *session.RecordingState {
	t.Helper()
	next, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID: agentID, AdapterName: adapterName, SessionFile: transcript, Username: "person-a",
	})
	require.NoError(t, err, "a recording kept for its owed tail does not keep the agent from recording")
	require.NoError(t, session.UpdateRecordingStateAt(next.SessionPath, next.SessionID, func(s *session.RecordingState) {
		s.ParentPID = os.Getpid()
	}))
	t.Cleanup(func() { _ = session.ClearRecordingStateAt(next.SessionPath, next.SessionID) })
	require.NoError(t, os.WriteFile(filepath.Join(next.SessionPath, ledgerFileRaw), []byte(`{"type":"header","metadata":{"agent_id":"`+agentID+`"}}`+"\n"), 0o600))
	return next
}

// /clear reads the stopped recording's tail itself, as SessionEnd does. When
// that read cannot finish, the recording keeps its marker, still owing the
// tail, and nothing is finalized. The agent's next recording starts beside it
// in a folder of its own, leaving that marker untouched; every lookup by agent
// then means the live recording, and a hook captures into it alone. A second
// /clear does the same, so the owed recordings never displace each other.
// The sweep finds every one, drains each owed tail into its own recording,
// clears those markers alone, and leaves the live recording as it was.
func TestClearKeepsTheRecordingWhoseTailItCouldNotDrain(t *testing.T) {
	adapter := &endDrainAdapter{name: "clear-owed-tail"}
	var reads int
	projectRoot, first, transcript, finalized := endDrainRecording(t, adapter)
	adapter.during = rewriteDuring(t, transcript, 1<<10, &reads)
	agentID := first.AgentID
	ctx := &HookContext{Phase: phaseStart, AgentType: adapter.name, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}}
	ctx.ClearNotice = &ClearNoticeInfo{}

	stopSessionForClear(ctx, agentID)
	require.Empty(t, *finalized, "nothing finalized while its tail is owed")
	require.Nil(t, ctx.ClearNotice, "no notice of a finalized session")
	kept, err := session.ReadRecordingStateFile(first.SessionPath)
	require.NoError(t, err)
	require.NotNil(t, kept, "the marker stays for recovery")
	require.NotNil(t, kept.StoppedAt)
	require.True(t, kept.FinalDrainPending)
	require.NotNil(t, kept.StopMark)
	firstMarker := mustRead(t, filepath.Join(first.SessionPath, ".recording.json"))

	second := startBeside(t, projectRoot, agentID, adapter.name, transcript)
	require.NotEqual(t, first.SessionPath, second.SessionPath, "a folder of its own")
	require.Equal(t, firstMarker, mustRead(t, filepath.Join(first.SessionPath, ".recording.json")), "the owed marker is untouched")
	live, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.Equal(t, second.SessionID, live.SessionID, "a lookup by agent means the live recording")
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, agentID, func(s *session.RecordingState) { s.Title = "the live one" }))
	require.Equal(t, firstMarker, mustRead(t, filepath.Join(first.SessionPath, ".recording.json")), "an update by agent reaches the live one alone")
	adapter.during = nil
	firstRaw := mustRead(t, filepath.Join(first.SessionPath, ledgerFileRaw))
	capture, err := captureHookEntriesFor(&HookContext{ProjectRoot: projectRoot}, agentID, second.SessionPath, second.SessionID)
	require.NoError(t, err)
	require.NotEqual(t, session.HookStatusNotCapturing, capture.Status, "a hook captures into the live recording")
	require.Equal(t, firstRaw, mustRead(t, filepath.Join(first.SessionPath, ledgerFileRaw)), "and never into the owed one")

	adapter.during = rewriteDuring(t, transcript, 1<<10, &reads)
	stopSessionForClear(ctx, agentID)
	again, err := session.ReadRecordingStateFile(second.SessionPath)
	require.NoError(t, err)
	require.True(t, again.OwesTailToRecovery(), "a second /clear keeps its own marker too")
	third := startBeside(t, projectRoot, agentID, adapter.name, transcript)
	live, err = session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.Equal(t, third.SessionID, live.SessionID)
	thirdRaw := mustRead(t, filepath.Join(third.SessionPath, ledgerFileRaw))

	adapter.during = nil
	adapter.offset = 1 << 10 // past every cursor: each owed tail reads as new
	ledgerPath := filepath.Join(t.TempDir(), config.GetRepoID(projectRoot))
	agentwork.NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, agentID, 0)
	for _, owed := range []*session.RecordingState{first, second} {
		gone, err := session.ReadRecordingStateFile(owed.SessionPath)
		require.NoError(t, err)
		require.Nil(t, gone, "the sweep drained the owed tail, then cleared its marker")
	}
	still, err := session.ReadRecordingStateFile(third.SessionPath)
	require.NoError(t, err)
	require.NotNil(t, still, "the live recording is left alone")
	require.Equal(t, thirdRaw, mustRead(t, filepath.Join(third.SessionPath, ledgerFileRaw)), "no owed tail reaches the live recording")
}

// A held /clear that keeps its recording for recovery records its hold now,
// as SessionEnd's does: the manual choice never rests on a state write alone.
func TestClearHoldsTheRecordingItKeptForRecovery(t *testing.T) {
	adapter := &endDrainAdapter{name: "clear-owed-held"}
	var reads int
	projectRoot, state, transcript, finalized := endDrainRecording(t, adapter)
	t.Setenv("OX_SESSION_PUBLISHING", "manual")
	adapter.during = rewriteDuring(t, transcript, 1<<10, &reads)

	stopSessionForClear(&HookContext{Phase: phaseStart, AgentType: adapter.name, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: state.AgentID}}, state.AgentID)
	require.True(t, session.IsHeld(state.SessionPath), "the hold is recorded")
	kept, err := session.ReadRecordingStateFile(state.SessionPath)
	require.NoError(t, err)
	require.True(t, kept.OwesTailToRecovery())
	require.Empty(t, *finalized)
}

// A /clear whose drain finds the recording crossed repositories leaves the
// quarantine as it stands: never stopped, finalized or cleared by the hook.
func TestClearLeavesARecordingItsDrainQuarantined(t *testing.T) {
	adapter := &endDrainAdapter{name: "clear-quarantined"}
	projectRoot, state, _, finalized := endDrainRecording(t, adapter)
	prior := drainAtEnd
	t.Cleanup(func() { drainAtEnd = prior })
	drainAtEnd = func(_ *HookContext, _ string, s *session.RecordingState) bool {
		require.NoError(t, session.SetSourceRejectedAt(s.SessionPath, s.SessionID, true))
		return false
	}
	ctx := &HookContext{Phase: phaseStart, AgentType: adapter.name, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: state.AgentID}}
	ctx.ClearNotice = &ClearNoticeInfo{}

	stopSessionForClear(ctx, state.AgentID)
	require.Nil(t, ctx.ClearNotice)
	quarantined, err := session.ReadRecordingStateFile(state.SessionPath)
	require.NoError(t, err)
	require.True(t, quarantined.SourceRejected)
	require.Nil(t, quarantined.StoppedAt, "left as it stands")
	require.Empty(t, *finalized)
}

// A stop whose transcript cannot be measured records no stop position: the
// owed tail is then placed by time, never against a position it never had.
func TestMarkStopWithAnUnreadableTranscript(t *testing.T) {
	require.Nil(t, markStop(&session.RecordingState{AdapterName: "codex", SessionFile: t.TempDir()}, time.Now()))
}

// Prime asks whether the agent is already recording, and only this machine's
// own recordings answer: a marker a repository writer planted, claiming the
// agent is recording, is not, so prime starts the agent's next recording
// beside the one kept for recovery and reports that one.
func TestPrimeReportsTheLocalRecordingNotAWriterControlledClaim(t *testing.T) {
	projectRoot, _ := setupEndHookProject(t)
	enableRecordingWithoutLedgerClone(t)
	const agentID = "OxPrimeLocal"
	owed, err := session.StartRecording(projectRoot, session.StartRecordingOptions{AgentID: agentID, AdapterName: "claude-code", Username: "person-a"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.ClearRecordingStateAt(owed.SessionPath, owed.SessionID) })
	stoppedAt := time.Now()
	require.NoError(t, session.UpdateRecordingStateAt(owed.SessionPath, owed.SessionID, func(s *session.RecordingState) {
		s.StoppedAt, s.FinalDrainPending = &stoppedAt, true
	}))
	forged := filepath.Join(projectRoot, "sessions", "2099-01-01T00-00-someone-"+agentID)
	require.NoError(t, os.MkdirAll(forged, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(forged, ".recording.json"), []byte(`{"agent_id":"`+agentID+`","session_id":"ses_forged","session_path":"`+forged+`","adapter_name":"claude-code","started_at":"2099-01-01T00:00:00Z"}`), 0o600))

	status := startSessionRecording(projectRoot, agentID, "claude-code", inheritedParent{}, "", "")
	require.NotNil(t, status)
	require.True(t, status.Recording, "%+v", status)
	live, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotEqual(t, forged, live.SessionPath, "never the planted claim")
	require.NotEqual(t, owed.SessionID, live.SessionID, "a new recording, beside the one kept for recovery")
	require.Nil(t, live.StoppedAt)
	t.Cleanup(func() { _ = session.ClearRecordingStateAt(live.SessionPath, live.SessionID) })
}

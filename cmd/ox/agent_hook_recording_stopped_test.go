package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const recordingStoppedText = "Recording stopped: the session recording for this AI coworker ended although nobody stopped it"

// promptOutput runs the real UserPromptSubmit hook and returns what reaches the model.
func promptOutput(t *testing.T, projectRoot, agentID string) string {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, handlePrompt(&HookContext{Phase: phasePrompt, AgentType: "claude-code", ProjectRoot: projectRoot,
		Marker: &SessionMarker{AgentID: agentID}, Out: &out}))
	return out.String()
}

func startRecordingFor(t *testing.T, projectRoot, agentID string) *session.RecordingState {
	t.Helper()
	status := startSessionRecording(projectRoot, agentID, "claude-code", inheritedParent{}, "", "claude-conversation-"+agentID)
	require.NotNil(t, status)
	require.True(t, status.Recording)
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, state)
	return state
}

// silentlyStop removes the recording the way a crash or a cleanup that took
// the owner for dead does: no stop, no abort, no idle end, no SessionEnd.
func silentlyStop(t *testing.T, projectRoot, agentID string) {
	t.Helper()
	require.NoError(t, session.ClearRecordingStateForAgent(projectRoot, agentID))
}

// Failure prevented: a recording ended under a live conversation and nothing
// said so; the coworker worked on unrecorded (sageox/ox#1066). The notice comes
// on the prompt hook, the one Claude Code channel that reaches the model, and
// only once.
func TestPromptAfterASilentStopSaysRecordingStoppedOnce(t *testing.T) {
	projectRoot := primeLedgerFixture(t)
	const agentID = "OxSilentStop"
	startRecordingFor(t, projectRoot, agentID)
	assert.NotContains(t, promptOutput(t, projectRoot, agentID), recordingStoppedText, "a live recording is not announced")

	silentlyStop(t, projectRoot, agentID)
	got := promptOutput(t, projectRoot, agentID)
	assert.Contains(t, got, recordingStoppedText)
	assert.Contains(t, got, "ox agent "+agentID+" session start", "the notice says how to record again")
	assert.NotContains(t, promptOutput(t, projectRoot, agentID), recordingStoppedText, "the notice is given once")
}

// Failure prevented: the notice was armed once per agent, so after the
// coworker restarted recording, a second silent stop went unannounced.
func TestPromptAnnouncesEverySilentStopAfterARestart(t *testing.T) {
	projectRoot := primeLedgerFixture(t)
	const agentID = "OxStopTwice"
	startRecordingFor(t, projectRoot, agentID)
	silentlyStop(t, projectRoot, agentID)
	require.Contains(t, promptOutput(t, projectRoot, agentID), recordingStoppedText)

	startRecordingFor(t, projectRoot, agentID)
	silentlyStop(t, projectRoot, agentID)
	assert.Contains(t, promptOutput(t, projectRoot, agentID), recordingStoppedText, "the restarted recording's stop is announced too")
}

// Failure prevented: the notice was queued when the recording vanished and
// delivered later, after recording had already resumed, telling the coworker
// it was unrecorded when it was not.
func TestPromptAfterRecordingResumedSaysNothing(t *testing.T) {
	projectRoot := primeLedgerFixture(t)
	const agentID = "OxResumed"
	startRecordingFor(t, projectRoot, agentID)
	silentlyStop(t, projectRoot, agentID)
	startRecordingFor(t, projectRoot, agentID) // e.g. the next prime started it again

	assert.NotContains(t, promptOutput(t, projectRoot, agentID), recordingStoppedText)
}

// Failure prevented: every intended end was announced as a silent stop: the
// coworker's own stop, an abort, an idle end (which resumes on its own), and a
// normal exit followed by a resumed conversation.
func TestPromptAfterAnIntendedEndSaysNothing(t *testing.T) {
	projectRoot := primeLedgerFixture(t)
	cases := []struct {
		name string
		end  func(t *testing.T, agentID string, state *session.RecordingState)
	}{
		{"explicit stop", func(t *testing.T, agentID string, _ *session.RecordingState) {
			require.NoError(t, session.MarkExplicitStop(projectRoot, agentID))
			silentlyStop(t, projectRoot, agentID)
			session.ConsumeExplicitStop(projectRoot, agentID) // what the next prime does
		}},
		{"idle end", func(t *testing.T, agentID string, state *session.RecordingState) {
			// the daemon's idle finalize; the prompt below continues it
			require.NoError(t, session.MarkIdleEnded(projectRoot, agentID, session.IdleEnd{SessionID: state.SessionID}))
			silentlyStop(t, projectRoot, agentID)
		}},
		{"agent exit, then resume", func(t *testing.T, agentID string, _ *session.RecordingState) {
			silentlyStop(t, projectRoot, agentID)
			require.NoError(t, handleEnd(&HookContext{Phase: phaseEnd, AgentType: "claude-code", ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}}))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agentID := "OxEnd" + strings.ReplaceAll(strings.ReplaceAll(tc.name, " ", ""), ",", "")
			state := startRecordingFor(t, projectRoot, agentID)
			tc.end(t, agentID, state)
			assert.NotContains(t, promptOutput(t, projectRoot, agentID), recordingStoppedText)
		})
	}
}

// Failure prevented: aborting a recording on purpose was announced on the next
// prompt as a recording that stopped without a stop.
func TestPromptAfterAnAbortSaysNothing(t *testing.T) {
	f := newDraftLedgerFixture(t)
	t.Chdir(f.projectRoot) // abort's active path resolves the project from cwd
	cfg = &config.Config{}
	const agentID = "OxAbortQuiet"
	_, err := session.StartRecording(f.projectRoot, session.StartRecordingOptions{AgentID: agentID, AdapterName: "test"})
	require.NoError(t, err)
	_, armed := session.RecordingLive(f.projectRoot, agentID)
	require.True(t, armed, "the start notes the live recording, or this test proves nothing")

	setForceFlag(t, true)
	var buf bytes.Buffer
	agentCmd.SetOut(&buf)
	t.Cleanup(func() { agentCmd.SetOut(nil) })
	require.NoError(t, runAgentSessionAbort(&agentinstance.Instance{AgentID: agentID}, agentCmd, nil))

	assert.NotContains(t, promptOutput(t, f.projectRoot, agentID), recordingStoppedText)
}

// Failure prevented: a stopped recording kept only so recovery can drain its
// tail counted as "the agent recording again", so the next silent stop of its
// successor went unannounced until recovery finished.
func TestPromptAnnouncesASilentStopBesideARecoveryOnlyPredecessor(t *testing.T) {
	projectRoot := primeLedgerFixture(t)
	const agentID = "OxTailOwed"
	startRecordingFor(t, projectRoot, agentID)
	now := time.Now()
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, agentID, func(s *session.RecordingState) {
		s.StoppedAt, s.FinalDrainPending = &now, true
	}))
	predecessor, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.True(t, predecessor.OwesTailToRecovery(), "the predecessor owes its tail, or this test proves nothing")

	status := startSessionRecording(projectRoot, agentID, "claude-code", inheritedParent{}, "", "claude-conversation-successor")
	require.NotNil(t, status)
	require.True(t, status.Recording, "a recovery-only predecessor does not block the successor")
	successor, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotEqual(t, predecessor.SessionID, successor.SessionID)

	require.NoError(t, session.ClearRecordingStateAt(successor.SessionPath, successor.SessionID))
	assert.Contains(t, promptOutput(t, projectRoot, agentID), recordingStoppedText)
}

// Failure prevented: an idle stop the daemon withdrew (its final read failed)
// had already erased the live note, so the recording it kept could later stop
// with no notice at all.
func TestPromptAnnouncesASilentStopAfterAWithdrawnIdleStop(t *testing.T) {
	projectRoot := primeLedgerFixture(t)
	const agentID = "OxIdleWithdrawn"
	state := startRecordingFor(t, projectRoot, agentID)
	require.NoError(t, session.MarkIdleEnded(projectRoot, agentID, session.IdleEnd{SessionID: state.SessionID}))
	session.ClearIdleEnded(projectRoot, agentID) // the daemon withdraws the idle stop; the recording stays

	silentlyStop(t, projectRoot, agentID)
	assert.Contains(t, promptOutput(t, projectRoot, agentID), recordingStoppedText)
}

// Failure prevented: /clear ended the recording on purpose, yet in manual mode
// (nothing restarts it) the next prompt told the coworker nobody stopped it.
func TestPromptAfterClearSaysNothing(t *testing.T) {
	projectRoot := primeLedgerFixture(t)
	const agentID = "OxClearStop"
	startRecordingFor(t, projectRoot, agentID)

	stopSessionForClear(&HookContext{Phase: phaseStart, AgentType: "claude-code", ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}}, agentID)
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	if state != nil {
		// no transcript to drain here, so /clear left the stopped recording for
		// recovery; recovery finalizes it and removes the state, as here
		require.NotNil(t, state.StoppedAt, "test setup: /clear must have stopped the recording")
		require.NoError(t, session.ClearRecordingStateAt(state.SessionPath, state.SessionID))
	}

	assert.NotContains(t, promptOutput(t, projectRoot, agentID), recordingStoppedText)
}

// Failure prevented: discarding a held recording by name left its live note,
// so the owner's next prompt reported a stop nobody made.
func TestPromptAfterANamedAbortSaysNothing(t *testing.T) {
	projectRoot, state := setupAbortTest(t)
	const agentID = "OxAbrt"
	require.NoError(t, session.MarkRecordingLive(projectRoot, agentID, state.SessionID))
	require.NoError(t, session.MarkSourceRejected(projectRoot, agentID))
	setForceFlag(t, true)

	require.NoError(t, runAgentSessionAbort(&agentinstance.Instance{AgentID: agentID}, agentCmd, []string{session.GetSessionName(state.SessionPath)}))

	assert.NotContains(t, promptOutput(t, projectRoot, agentID), recordingStoppedText)
}

// Failure prevented: a live note left behind for an older recording, while a
// newer recording for the same coworker runs, was announced as a stop, telling
// a recorded coworker it was unrecorded.
func TestPromptWithAStaleNoteBesideANewerRecordingSaysNothing(t *testing.T) {
	projectRoot := primeLedgerFixture(t)
	const agentID = "OxStaleNote"
	older := startRecordingFor(t, projectRoot, agentID)
	silentlyStop(t, projectRoot, agentID)
	newer := startRecordingFor(t, projectRoot, agentID)
	require.NotEqual(t, older.SessionID, newer.SessionID)
	// a cache the hook reads still names the older recording
	require.NoError(t, session.MarkRecordingLive(projectRoot, agentID, older.SessionID))

	assert.NotContains(t, promptOutput(t, projectRoot, agentID), recordingStoppedText)
}

// Failure prevented: a prompt hook without a project or agent read some other
// agent's note and announced its stop to the wrong conversation.
func TestPromptWithoutProjectOrAgentSaysNothing(t *testing.T) {
	var out bytes.Buffer
	emitRecordingStoppedNotice(&out, "", "OxNoProject")
	emitRecordingStoppedNotice(&out, t.TempDir(), "")
	assert.Empty(t, out.String())
}

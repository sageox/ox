package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A stop that could not drain its tail keeps its recording, and the agent's
// next recording starts beside it. Every lookup by agent then means the live
// one, whatever their start times say: here the live recording claims the
// earlier start, which the started-here tie-break alone would not overrule.
func TestAnAgentLookupMeansTheLiveRecordingBesideAnOwedOne(t *testing.T) {
	project := setupRecordingTest(t, t.TempDir())
	opts := StartRecordingOptions{AgentID: "OxOwedLookup", AdapterName: "claude-code", Username: "testuser"}
	owed, err := StartRecording(project, opts)
	require.NoError(t, err)
	stoppedAt := time.Now()
	require.NoError(t, UpdateRecordingStateAt(owed.SessionPath, owed.SessionID, func(s *RecordingState) {
		s.StoppedAt, s.FinalDrainPending = &stoppedAt, true
	}))

	live, err := StartRecording(project, opts)
	require.NoError(t, err, "a recording kept for its owed tail does not keep the agent from recording")
	require.NotEqual(t, owed.SessionPath, live.SessionPath)
	require.NoError(t, UpdateRecordingStateAt(live.SessionPath, live.SessionID, func(s *RecordingState) {
		s.StartedAt = owed.StartedAt.Add(-time.Hour)
	}))

	found, err := LoadRecordingStateForAgent(project, opts.AgentID)
	require.NoError(t, err)
	require.Equal(t, live.SessionID, found.SessionID)
}

// A lookup by workspace means the live recording too, never one a stop kept
// only for recovery to drain its tail.
func TestAWorkspaceLookupMeansTheLiveRecordingBesideAnOwedOne(t *testing.T) {
	project := setupRecordingTest(t, t.TempDir())
	workspace := t.TempDir()
	opts := StartRecordingOptions{AgentID: "OxOwedWorkspace", AdapterName: "claude-code", Username: "testuser", WorkspacePath: workspace}
	first, err := StartRecording(project, opts)
	require.NoError(t, err)
	stoppedAt := time.Now()
	owe := func(s *RecordingState) { s.StoppedAt, s.FinalDrainPending = &stoppedAt, true }
	require.NoError(t, UpdateRecordingStateAt(first.SessionPath, first.SessionID, owe))
	second, err := StartRecording(project, opts)
	require.NoError(t, err)
	// the owed one is the one a folder walk meets first, whichever that is
	states, err := LoadAllRecordingStates(project)
	require.NoError(t, err)
	require.Len(t, states, 2)
	owed, live := second, first
	if states[0].SessionID == first.SessionID {
		owed, live = first, second
	}
	require.NoError(t, UpdateRecordingStateAt(live.SessionPath, live.SessionID, func(s *RecordingState) { s.StoppedAt, s.FinalDrainPending = nil, false }))
	require.NoError(t, UpdateRecordingStateAt(owed.SessionPath, owed.SessionID, owe))

	found, err := LoadRecordingStateForWorkspace(project, workspace)
	require.NoError(t, err)
	require.Equal(t, live.SessionID, found.SessionID)
}

// A capture for a recording that is no longer capturing reads nothing, and
// says so: an explicit stop under way, a recording already stopped, or one
// replaced since the caller locked it. None of them counts as drained.
func TestACaptureOfARecordingNoLongerCapturingIsNotDrained(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, project string, state *RecordingState) (string, string){
		"an explicit stop under way": func(t *testing.T, project string, state *RecordingState) (string, string) {
			require.NoError(t, MarkExplicitStop(project, state.AgentID))
			return state.SessionPath, state.SessionID
		},
		"stopped already": func(t *testing.T, project string, state *RecordingState) (string, string) {
			stoppedAt := time.Now()
			require.NoError(t, UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *RecordingState) { s.StoppedAt = &stoppedAt }))
			return state.SessionPath, state.SessionID
		},
		"replaced since it was locked": func(t *testing.T, _ string, state *RecordingState) (string, string) {
			return state.SessionPath, "ses_another"
		},
	} {
		t.Run(name, func(t *testing.T) {
			project := setupRecordingTest(t, t.TempDir())
			state, err := StartRecording(project, StartRecordingOptions{AgentID: "OxNotCapturing", AdapterName: "claude-code", Username: "testuser"})
			require.NoError(t, err)
			path, id := change(t, project, state)

			capture, err := CaptureHookEntries(t.Context(), project, state.AgentID, path, id, HookCaptureOptions{})
			require.NoError(t, err)
			require.Equal(t, HookStatusNotCapturing, capture.Status)
			require.False(t, capture.Drained())
		})
	}
}

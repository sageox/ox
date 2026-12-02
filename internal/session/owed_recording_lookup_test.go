package session

import (
	"encoding/json"
	"os"
	"path/filepath"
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

// plantWriterMarker puts a marker where a repository writer can (the legacy
// sessions/ folder in the repository), claiming agentID is recording now.
func plantWriterMarker(t *testing.T, project, agentID string) string {
	t.Helper()
	dir := filepath.Join(project, "sessions", "2099-01-01T00-00-someone-"+agentID)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	data, err := json.Marshal(RecordingState{AgentID: agentID, SessionID: "ses_forged", SessionPath: dir, AdapterName: "claude-code", StartedAt: time.Now().Add(time.Hour)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, recordingFile), data, 0o600))
	return dir
}

// A marker a repository or Ledger writer controls is untrusted, whatever it
// claims: one claiming the agent is recording never displaces this machine's
// own recording kept for recovery, never keeps the agent's next recording
// from starting, and is never what a lookup by agent finds while this
// machine has a recording of its own.
func TestAWriterControlledMarkerNeverStandsInForTheAgentsOwn(t *testing.T) {
	project := setupRecordingTest(t, t.TempDir())
	opts := StartRecordingOptions{AgentID: "OxLedgerClaim", AdapterName: "claude-code", Username: "testuser"}
	owed, err := StartRecording(project, opts)
	require.NoError(t, err)
	stoppedAt := time.Now()
	require.NoError(t, UpdateRecordingStateAt(owed.SessionPath, owed.SessionID, func(s *RecordingState) {
		s.StoppedAt, s.FinalDrainPending = &stoppedAt, true
	}))
	forged := plantWriterMarker(t, project, opts.AgentID)

	found, local, err := LoadAgentRecording(project, opts.AgentID)
	require.NoError(t, err)
	require.True(t, local)
	require.Equal(t, owed.SessionID, found.SessionID, "the forged claim does not displace this machine's own")

	live, err := StartRecording(project, opts)
	require.NoError(t, err, "a forged claim never keeps the agent from recording")
	found, err = LoadRecordingStateForAgent(project, opts.AgentID)
	require.NoError(t, err)
	require.Equal(t, live.SessionID, found.SessionID)
	locals, err := LoadLocalRecordingStates(project)
	require.NoError(t, err)
	for _, s := range locals {
		require.NotEqual(t, forged, s.SessionPath, "never counted as this machine's own")
	}
}

// With no recording of this machine's own, a forged claim is found, as any
// marker is, but is not local: it does not keep the agent from recording.
func TestAWriterControlledMarkerAloneDoesNotBlockTheAgent(t *testing.T) {
	project := setupRecordingTest(t, t.TempDir())
	opts := StartRecordingOptions{AgentID: "OxLedgerOnly", AdapterName: "claude-code", Username: "testuser"}
	plantWriterMarker(t, project, opts.AgentID)
	_, local, err := LoadAgentRecording(project, opts.AgentID)
	require.NoError(t, err)
	require.False(t, local)
	started, err := StartRecording(project, opts)
	require.NoError(t, err)
	found, err := LoadRecordingStateForAgent(project, opts.AgentID)
	require.NoError(t, err)
	require.Equal(t, started.SessionID, found.SessionID)
}

// breakRegistry makes the started-recordings registry unreadable: a directory
// where its file belongs.
func breakRegistry(t *testing.T) {
	t.Helper()
	path := startedRecordingsPath()
	require.NoError(t, os.RemoveAll(path))
	require.NoError(t, os.MkdirAll(path, 0o755))
	_, err := loadStartedRecordings()
	require.Error(t, err, "precondition: the registry cannot be read")
}

// With the registry unreadable, nothing shows what ox started here, so the
// lookup fails closed toward the folders a writer controls: a marker there
// claiming the agent is recording does not keep its next recording from
// starting, while a marker in a folder only ox writes still counts as this
// machine's own and still says the agent is recording.
func TestAnUnreadableRegistryFailsClosedTowardWriterControlledMarkers(t *testing.T) {
	t.Run("a writer-controlled claim does not block the agent", func(t *testing.T) {
		project := setupRecordingTest(t, t.TempDir())
		opts := StartRecordingOptions{AgentID: "OxNoRegistry", AdapterName: "claude-code", Username: "testuser"}
		forged := plantWriterMarker(t, project, opts.AgentID)
		breakRegistry(t)

		_, local, err := LoadAgentRecording(project, opts.AgentID)
		require.NoError(t, err)
		require.False(t, local)
		started, err := StartRecording(project, opts)
		require.NoError(t, err, "a writer-controlled claim never keeps the agent from recording")
		found, err := LoadRecordingStateForAgent(project, opts.AgentID)
		require.NoError(t, err)
		require.Equal(t, started.SessionID, found.SessionID)
		locals, err := LoadLocalRecordingStates(project)
		require.NoError(t, err)
		require.Len(t, locals, 1)
		require.NotEqual(t, forged, locals[0].SessionPath)
	})
	t.Run("a marker in an ox-only folder still counts", func(t *testing.T) {
		project := setupRecordingTest(t, t.TempDir())
		opts := StartRecordingOptions{AgentID: "OxOxOnly", AdapterName: "claude-code", Username: "testuser"}
		own, err := StartRecording(project, opts)
		require.NoError(t, err)
		breakRegistry(t)

		found, local, err := LoadAgentRecording(project, opts.AgentID)
		require.NoError(t, err)
		require.True(t, local)
		require.Equal(t, own.SessionID, found.SessionID)
		_, err = StartRecording(project, opts)
		require.ErrorIs(t, err, ErrAlreadyRecording, "still recording")
	})
}

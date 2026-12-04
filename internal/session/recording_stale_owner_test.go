package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: after Claude Code /exit the process is gone but its
// recording stays; the next conversation under the same agent ID is refused
// with "already recording" and prime then reports a recording that nothing
// writes to (sageox/ox#2084). A recording is honored only while its owner can
// still be alive, or when the same conversation comes back.
func TestStartRecording_ChecksTheOwnerIsAliveBeforeRefusing(t *testing.T) {
	const agentID = "OxStale1"
	for _, tt := range []struct {
		name        string
		ownerPID    int           // the first recording's owner
		firstNative string        // native conversation of the first recording
		nextNative  string        // native conversation asking to record now
		quietFor    time.Duration // how long ago the first recording started and last saw a hook
		running     bool          // another source (instance store, daemon) says the agent still runs
		refused     bool
	}{
		{name: "owner exited, a different conversation asks", ownerPID: deadPID, firstNative: "claude-1", nextNative: "codex-1", quietFor: time.Hour, refused: false},
		{name: "owner still running", ownerPID: os.Getpid(), firstNative: "claude-1", nextNative: "codex-1", quietFor: time.Hour, refused: true},
		{name: "owner exited, the same conversation returns", ownerPID: deadPID, firstNative: "claude-1", nextNative: "claude-1", quietFor: time.Hour, refused: true},
		{name: "owner exited, the asker has no native id to compare", ownerPID: deadPID, firstNative: "claude-1", nextNative: "", quietFor: time.Hour, refused: true},
		{name: "owner unknown (no PID recorded)", ownerPID: 0, firstNative: "claude-1", nextNative: "codex-1", quietFor: time.Hour, refused: true},
		// a live agent that idles for longer than the grace period, whose recorded
		// PID was a hook shell: its instance or heartbeat still says it runs
		{name: "owner looks exited, idle for an hour, but another source says it runs", ownerPID: deadPID, firstNative: "claude-1", nextNative: "codex-1", quietFor: time.Hour, running: true, refused: true},
		// the real window: a recording is taken as abandoned only after the
		// ghost grace period, not an arbitrary hour
		{name: "owner exited just inside the grace period", ownerPID: deadPID, firstNative: "claude-1", nextNative: "codex-1", quietFor: GhostGracePeriod - time.Minute, refused: true},
		{name: "owner exited just past the grace period", ownerPID: deadPID, firstNative: "claude-1", nextNative: "codex-1", quietFor: GhostGracePeriod + time.Minute, refused: false},
		// the recorded PID can be a hook shell that is already gone while the
		// agent it ran under keeps working: only a quiet recording is abandoned
		{name: "owner looks exited but a hook ran a minute ago", ownerPID: deadPID, firstNative: "claude-1", nextNative: "codex-1", quietFor: time.Minute, refused: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			project := setupRecordingTest(t, t.TempDir())
			ownRegistry(t)
			first, err := StartRecording(project, StartRecordingOptions{
				AgentID: agentID, AdapterName: "claude-code", Username: "testuser",
				AgentSessionID: tt.firstNative, ParentPID: tt.ownerPID,
			})
			require.NoError(t, err)
			seen := time.Now().Add(-tt.quietFor)
			require.NoError(t, UpdateRecordingStateAt(first.SessionPath, first.SessionID, func(s *RecordingState) {
				s.StartedAt, s.LastHookAt = seen, &seen
			}))

			next, err := StartRecording(project, StartRecordingOptions{
				AgentID: agentID, AdapterName: "codex", Username: "testuser",
				AgentSessionID: tt.nextNative, ParentPID: os.Getpid(),
				OwnerStillRunning: func(string) bool { return tt.running },
			})
			if tt.refused {
				require.ErrorIs(t, err, ErrAlreadyRecording)
				return
			}
			require.NoError(t, err, "a recording whose owner is gone must not block the next conversation")
			assert.NotEqual(t, first.SessionID, next.SessionID)
			assert.NotEqual(t, first.SessionPath, next.SessionPath, "the new recording gets its own folder, even in the same minute")

			// the exited owner's recording is kept for finalization, not overwritten
			kept, err := ReadRecordingStateFile(first.SessionPath)
			require.NoError(t, err)
			assert.Equal(t, first.SessionID, kept.SessionID)
			assert.Equal(t, "claude-1", kept.AgentSessionID)
			assert.True(t, kept.Superseded, "and it is marked, so it can never take the agent's slot back")

			// the agent's active recording is the new one, even when the
			// started-here registry knows the old recording and not the new
			// one (its registry write can fail)
			require.NoError(t, forgetStartedRecording(next.SessionPath, next.SessionID))
			active, err := LoadRecordingStateForAgent(project, agentID)
			require.NoError(t, err)
			require.NotNil(t, active)
			assert.Equal(t, next.SessionID, active.SessionID)
		})
	}
}

// Failure prevented: a hook refreshes an "exited" owner's recording between
// StartRecording's eligibility check and the mark that retires it; the live
// agent's recording is then hidden from its own hooks.
func TestRetireSupersededRecording_RechecksUnderTheLock(t *testing.T) {
	project := setupRecordingTest(t, t.TempDir())
	ownRegistry(t)
	first, err := StartRecording(project, StartRecordingOptions{
		AgentID: "OxRace1", AdapterName: "claude-code", Username: "testuser",
		AgentSessionID: "claude-1", ParentPID: deadPID,
	})
	require.NoError(t, err)
	gone := time.Now().Add(-time.Hour)
	require.NoError(t, UpdateRecordingStateAt(first.SessionPath, first.SessionID, func(s *RecordingState) {
		s.StartedAt, s.LastHookAt = gone, &gone
	}))
	snapshot, err := ReadRecordingStateFile(first.SessionPath)
	require.NoError(t, err)
	require.True(t, snapshot.SupersededBy("codex-1"), "eligible when the caller looked")

	// a hook ran meanwhile
	now := time.Now()
	require.NoError(t, UpdateRecordingStateAt(first.SessionPath, first.SessionID, func(s *RecordingState) {
		s.LastHookAt = &now
	}))

	err = retireSupersededRecording(project, snapshot, "codex-1", nil)
	require.ErrorIs(t, err, ErrAlreadyRecording)
	kept, err := ReadRecordingStateFile(first.SessionPath)
	require.NoError(t, err)
	assert.False(t, kept.Superseded, "a recording that came back to life is not retired")
	active, err := LoadRecordingStateForAgent(project, "OxRace1")
	require.NoError(t, err)
	require.NotNil(t, active)
	assert.Equal(t, first.SessionID, active.SessionID)
}

// Failure prevented: the reason changes between a hook reading it and marking
// it told; the new reason is then flagged as told without ever being shown.
// Two prompt hooks of one AI coworker can both read the held-back notice as not
// yet given. Failure prevented: both mark it, both succeed, and the warning the
// coworker was promised once is printed twice. Only the caller whose write
// gives the notice may print it.
func TestMarkSourceRejectedNoticed_OnlyOneCallerGivesTheNotice(t *testing.T) {
	project := setupRecordingTest(t, t.TempDir())
	ownRegistry(t)
	rec, err := StartRecording(project, StartRecordingOptions{AgentID: "OxNote2", AdapterName: "claude-code", Username: "testuser"})
	require.NoError(t, err)
	require.NoError(t, QuarantineSourceAt(rec.SessionPath, rec.SessionID, "the reason"))

	// both hooks read the notice as not given before either marks it
	require.NoError(t, MarkSourceRejectedNoticed(rec.SessionPath, rec.SessionID, "the reason"), "the first hook gives the notice")
	require.ErrorIs(t, MarkSourceRejectedNoticed(rec.SessionPath, rec.SessionID, "the reason"), ErrAlreadyNoticed,
		"the second hook must not print it again")
}

func TestMarkSourceRejectedNoticed_OnlyMarksTheReasonThatWasShown(t *testing.T) {
	project := setupRecordingTest(t, t.TempDir())
	ownRegistry(t)
	rec, err := StartRecording(project, StartRecordingOptions{AgentID: "OxNote1", AdapterName: "claude-code", Username: "testuser"})
	require.NoError(t, err)
	require.NoError(t, QuarantineSourceAt(rec.SessionPath, rec.SessionID, "first reason"))
	require.NoError(t, QuarantineSourceAt(rec.SessionPath, rec.SessionID, "second reason")) // between read and mark

	require.ErrorIs(t, MarkSourceRejectedNoticed(rec.SessionPath, rec.SessionID, "first reason"), ErrReasonChanged)
	got, err := ReadRecordingStateFile(rec.SessionPath)
	require.NoError(t, err)
	assert.False(t, got.SourceRejectedNoticed, "the new reason is still to be told")

	require.NoError(t, MarkSourceRejectedNoticed(rec.SessionPath, rec.SessionID, "second reason"))
	got, err = ReadRecordingStateFile(rec.SessionPath)
	require.NoError(t, err)
	assert.True(t, got.SourceRejectedNoticed, "negative control: the reason that was shown is marked")
}

// Failure prevented: a retired recording is hidden from the agent's lookup but
// still returned by the workspace and first-match lookups, so a commit made
// after the handover links to the exited owner's session instead of the
// successor's.
func TestSupersededRecordingIsNotAnyLoadersActiveRecording(t *testing.T) {
	project := setupRecordingTest(t, t.TempDir())
	ownRegistry(t)
	retired, err := StartRecording(project, StartRecordingOptions{
		AgentID: "OxRetire1", AdapterName: "claude-code", Username: "testuser", WorkspacePath: project,
	})
	require.NoError(t, err)

	// negative control: before it is retired, every lookup finds it
	byWorkspace, err := LoadRecordingStateForWorkspace(project, project)
	require.NoError(t, err)
	require.NotNil(t, byWorkspace)
	require.Equal(t, retired.SessionID, byWorkspace.SessionID)
	first, err := LoadRecordingState(project)
	require.NoError(t, err)
	require.NotNil(t, first)

	require.NoError(t, UpdateRecordingStateAt(retired.SessionPath, retired.SessionID, func(s *RecordingState) { s.Superseded = true }))

	byWorkspace, err = LoadRecordingStateForWorkspace(project, project)
	require.NoError(t, err)
	assert.Nil(t, byWorkspace, "the workspace lookup must not return a retired recording")
	first, err = LoadRecordingState(project)
	require.NoError(t, err)
	assert.Nil(t, first, "the first-match lookup must not return a retired recording")
	byAgent, err := LoadRecordingStateForAgent(project, "OxRetire1")
	require.NoError(t, err)
	assert.Nil(t, byAgent)

	// and the successor is the one found
	next, err := StartRecording(project, StartRecordingOptions{
		AgentID: "OxNext1", AdapterName: "claude-code", Username: "testuser", WorkspacePath: project,
	})
	require.NoError(t, err)
	byWorkspace, err = LoadRecordingStateForWorkspace(project, project)
	require.NoError(t, err)
	require.NotNil(t, byWorkspace)
	assert.Equal(t, next.SessionID, byWorkspace.SessionID)
}

// ownRegistry gives the test its own started-recordings registry. The package
// shares one data directory, and a test that breaks the registry on purpose
// (breakRegistry) leaves it broken for every test after it.
func ownRegistry(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
}

// Failure prevented: prime's reminder counts only one AI coworker's holds, only
// holds this ox started, or a marker in the repository's legacy sessions/
// folder that nobody can release, so the count the person sees is wrong.
func TestCountHeldBackRecordings_CountsWhatDoctorLists(t *testing.T) {
	project := setupRecordingTest(t, t.TempDir())
	ownRegistry(t)
	n, err := CountHeldBackRecordings(project)
	require.NoError(t, err)
	assert.Zero(t, n, "nothing held")

	var dirs []string
	for _, agentID := range []string{"OxCountA", "OxCountB"} {
		rec, err := StartRecording(project, StartRecordingOptions{AgentID: agentID, AdapterName: "claude-code", Username: "testuser"})
		require.NoError(t, err)
		dirs = append(dirs, rec.SessionPath)
	}
	require.NoError(t, MarkSourceRejected(project, "OxCountA"))
	n, err = CountHeldBackRecordings(project)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "an active recording is not held")

	require.NoError(t, MarkSourceRejected(project, "OxCountB"))
	legacy := filepath.Join(project, "sessions", "2026-01-06T14-32-user-OxLegacy")
	require.NoError(t, os.MkdirAll(legacy, 0o755))
	data, err := json.Marshal(RecordingState{AgentID: "OxLegacy", SessionID: "legacy", SessionPath: legacy, SourceRejected: true, StartedAt: time.Now()})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(legacy, recordingFile), data, 0o600))
	n, err = CountHeldBackRecordings(project)
	require.NoError(t, err)
	assert.Equal(t, 2, n, "every AI coworker's holds count, a legacy in-repo marker does not")

	for _, dir := range dirs {
		require.NoError(t, os.RemoveAll(dir))
	}
	n, err = CountHeldBackRecordings(project)
	require.NoError(t, err)
	assert.Zero(t, n, "none remain once they are released or discarded")

	_, err = CountHeldBackRecordings("")
	require.Error(t, err, "no project root is an error, not zero")
}

// Failure prevented: the held-back notice is marked as given on a recording
// that replaced the one it was built for, so the new recording's hold is never
// announced.
func TestMarkSourceRejectedNoticed_RefusesAnotherRecording(t *testing.T) {
	project := setupRecordingTest(t, t.TempDir())
	ownRegistry(t)
	rec, err := StartRecording(project, StartRecordingOptions{AgentID: "OxNote3", AdapterName: "claude-code", Username: "testuser"})
	require.NoError(t, err)
	require.NoError(t, QuarantineSourceAt(rec.SessionPath, rec.SessionID, "the reason"))
	require.ErrorIs(t, MarkSourceRejectedNoticed(rec.SessionPath, "ses_another", "the reason"), ErrRecordingChanged)
	got, err := ReadRecordingStateFile(rec.SessionPath)
	require.NoError(t, err)
	assert.False(t, got.SourceRejectedNoticed)
}

// Failure prevented: a conversation the recording already covers (one it
// resumed or continued into) is read as a different one, and the recording of
// a live conversation is retired.
func TestSupersededBy_NeverRetiresForAConversationTheRecordingCovers(t *testing.T) {
	gone := time.Now().Add(-time.Hour)
	rec := &RecordingState{AgentID: "OxCover1", ParentPID: deadPID, StartedAt: gone, LastHookAt: &gone,
		AgentSessionID: "claude-1", NativeSessions: []NativeSession{{ID: "claude-2"}}}
	assert.False(t, rec.SupersededBy("claude-2"), "a conversation the recording covers")
	assert.True(t, rec.SupersededBy("codex-1"), "negative control: a conversation it does not cover")
}

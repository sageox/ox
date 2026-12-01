package session

import (
	"os"
	"testing"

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
		ownerPID    int    // the first recording's owner
		firstNative string // native conversation of the first recording
		nextNative  string // native conversation asking to record now
		refused     bool
	}{
		{name: "owner exited, a different conversation asks", ownerPID: deadPID, firstNative: "claude-1", nextNative: "codex-1", refused: false},
		{name: "owner still running", ownerPID: os.Getpid(), firstNative: "claude-1", nextNative: "codex-1", refused: true},
		{name: "owner exited, the same conversation returns", ownerPID: deadPID, firstNative: "claude-1", nextNative: "claude-1", refused: true},
		{name: "owner exited, the asker has no native id to compare", ownerPID: deadPID, firstNative: "claude-1", nextNative: "", refused: true},
		{name: "owner unknown (no PID recorded)", ownerPID: 0, firstNative: "claude-1", nextNative: "codex-1", refused: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			project := setupRecordingTest(t, t.TempDir())
			first, err := StartRecording(project, StartRecordingOptions{
				AgentID: agentID, AdapterName: "claude-code", Username: "testuser",
				AgentSessionID: tt.firstNative, ParentPID: tt.ownerPID,
			})
			require.NoError(t, err)

			next, err := StartRecording(project, StartRecordingOptions{
				AgentID: agentID, AdapterName: "codex", Username: "testuser",
				AgentSessionID: tt.nextNative, ParentPID: os.Getpid(),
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

			// and the agent's active recording is the new one
			active, err := LoadRecordingStateForAgent(project, agentID)
			require.NoError(t, err)
			require.NotNil(t, active)
			assert.Equal(t, next.SessionID, active.SessionID)
		})
	}
}

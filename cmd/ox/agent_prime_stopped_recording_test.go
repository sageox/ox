package main

import (
	"testing"

	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: while a stop is still in progress, re-priming the same
// coworker returned no session status at all, so <session-context> carried no
// recording state and no hint how to resume; the coworker read that as healthy
// (sageox/ox#1066). Once the stop completes, prime stays quiet: the SessionStart
// hook records again right after it, and "not recording" would be false.
func TestPrimeDuringAPendingStopSaysNotRecordingAndHowToResume(t *testing.T) {
	projectRoot := primeLedgerFixture(t)
	const agentID = "OxPrimeStopped"

	first := startSessionRecording(projectRoot, agentID, "claude-code", inheritedParent{}, "", "claude-conversation-1")
	require.NotNil(t, first)
	require.True(t, first.Recording)
	// 'ox agent <id> session stop' marks the stop before processing clears the state
	require.NoError(t, session.MarkExplicitStop(projectRoot, agentID))

	pending := startSessionRecording(projectRoot, agentID, "claude-code", inheritedParent{}, "", "claude-conversation-1")
	require.NotNil(t, pending, "prime must report the recording state, not omit it")
	assert.False(t, pending.Recording)
	assert.Contains(t, pending.UserNotification, "Not recording")
	assert.Contains(t, pending.UserNotification, "ox agent "+agentID+" session start")

	require.NoError(t, session.ClearRecordingStateForAgent(projectRoot, agentID))
	assert.Nil(t, startSessionRecording(projectRoot, agentID, "claude-code", inheritedParent{}, "", "claude-conversation-1"),
		"a completed stop is consumed silently; the SessionStart hook records again")
	active, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	assert.Nil(t, active, "a stop the coworker asked for is not undone by prime")
}

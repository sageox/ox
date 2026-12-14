package main

import (
	"testing"

	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: after a recording was stopped, re-priming the same
// coworker returned no session status at all, so <session-context> carried no
// recording state and no hint how to resume; the coworker read that as healthy
// and its 'session stop' later failed with "not currently recording"
// (sageox/ox#1066).
func TestPrimeAfterAStopSaysNotRecordingAndHowToResume(t *testing.T) {
	projectRoot := primeLedgerFixture(t)
	const agentID = "OxPrimeStopped"

	first := startSessionRecording(projectRoot, agentID, "claude-code", inheritedParent{}, "", "claude-conversation-1")
	require.NotNil(t, first)
	require.True(t, first.Recording)
	// what 'ox agent <id> session stop' leaves behind once processing is done
	require.NoError(t, session.MarkExplicitStop(projectRoot, agentID))
	require.NoError(t, session.ClearRecordingStateForAgent(projectRoot, agentID))

	reprimed := startSessionRecording(projectRoot, agentID, "claude-code", inheritedParent{}, "", "claude-conversation-1")
	require.NotNil(t, reprimed, "prime must report the recording state, not omit it")
	assert.False(t, reprimed.Recording)
	assert.Contains(t, reprimed.UserNotification, "Not recording")
	assert.Contains(t, reprimed.UserNotification, "ox agent "+agentID+" session start")
	active, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	assert.Nil(t, active, "a stop the coworker asked for is not undone by prime")
}

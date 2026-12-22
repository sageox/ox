package main

import (
	"sync"
	"testing"

	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: two SessionStart hooks for one conversation (user-level
// and repo-level entries) each started a recording, so the conversation was
// split across two and a later continued_from_session_id named the loser.
func TestStartSessionRecording_ConcurrentHooksMakeOneRecording(t *testing.T) {
	projectRoot := primeLedgerFixture(t)
	const agentID = "OxConcurrentStart"
	const callers = 6

	var wg sync.WaitGroup
	gate := make(chan struct{})
	statuses := make([]*sessionStatus, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			statuses[i] = startSessionRecording(projectRoot, agentID, "claude-code", inheritedParent{}, "", "claude-conversation-concurrent")
		}()
	}
	close(gate)
	wg.Wait()

	started := 0
	for _, s := range statuses {
		require.NotNil(t, s)
		assert.True(t, s.Recording, "every hook must see the conversation as recording")
		if s.AutoStarted {
			started++
		}
	}
	assert.Equal(t, 1, started, "exactly one hook starts the recording; the rest attach")

	all, err := session.LoadAllRecordingStates(projectRoot)
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, "claude-conversation-concurrent", all[0].AgentSessionID)
}

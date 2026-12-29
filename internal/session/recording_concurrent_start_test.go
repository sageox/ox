package session

import (
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: two SessionStart hooks for one conversation (a user-level
// and a repo-level hook entry) both started a recording. The loser overwrote
// or orphaned the winner's folder, and the next recording's
// continued_from_session_id named a recording that no longer existed.
func TestStartRecording_ConcurrentStartsMakeOneRecording(t *testing.T) {
	projectRoot, _ := createTestSessionProject(t)
	const callers = 8

	var wg sync.WaitGroup
	start := make(chan struct{})
	states := make([]*RecordingState, callers)
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			states[i], errs[i] = StartRecording(projectRoot, StartRecordingOptions{
				AgentID:        "OxAgentA",
				AgentSessionID: "native-session-1",
				AdapterName:    "claude-code",
				Username:       "devon",
			})
		}()
	}
	close(start)
	wg.Wait()

	winners := 0
	for i := range callers {
		if errs[i] == nil {
			winners++
			require.NotNil(t, states[i])
			continue
		}
		assert.True(t, errors.Is(errs[i], ErrAlreadyRecording), "loser must attach, got %v", errs[i])
	}
	require.Equal(t, 1, winners, "exactly one concurrent start may create the recording")

	all, err := LoadAllRecordingStates(projectRoot)
	require.NoError(t, err)
	require.Len(t, all, 1, "exactly one recording state on disk")

	for i := range callers {
		if errs[i] == nil {
			assert.Equal(t, states[i].SessionID, all[0].SessionID, "the one recording is the winner's")
		}
	}
}

// A resume after the previous recording stopped still starts a new recording
// chained to the one that stopped.
func TestStartRecording_SequentialResumeChainsToStoppedRecording(t *testing.T) {
	projectRoot, _ := createTestSessionProject(t)

	first, err := StartRecording(projectRoot, StartRecordingOptions{
		AgentID: "OxAgentA", AgentSessionID: "native-session-1", AdapterName: "claude-code", Username: "devon",
	})
	require.NoError(t, err)
	require.NoError(t, ClearRecordingStateForAgent(projectRoot, "OxAgentA"))

	second, err := StartRecording(projectRoot, StartRecordingOptions{
		AgentID: "OxAgentA", AgentSessionID: "native-session-1", AdapterName: "claude-code", Username: "devon",
		ContinuedFromSessionID: first.SessionID,
	})
	require.NoError(t, err)
	assert.NotEqual(t, first.SessionID, second.SessionID)
	assert.Equal(t, first.SessionID, second.ContinuedFromSessionID)
}

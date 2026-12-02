package agentwork

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/require"
)

// A stop that could not read the transcript leaves its tail owed, with a pause
// possibly still open and the cursor matching what was captured. The unread
// turns are placed by recovery against the saved pause and stop, never masked
// by the pause's sequence range (which runs to the end and counts only what was
// captured): the turn from before the pause is published once, the turn written
// during it never is.
func TestRecoveryPlacesAnOwedTailAgainstThePause(t *testing.T) {
	for name, lifecycle := range map[string]func(pausedAt time.Time) []session.LifecycleEvent{
		"an open pause": func(pausedAt time.Time) []session.LifecycleEvent {
			return []session.LifecycleEvent{{Action: session.LifecycleActionPause, At: pausedAt, Seq: 5}}
		},
		"a pause the stop closed": func(pausedAt time.Time) []session.LifecycleEvent {
			return []session.LifecycleEvent{
				{Action: session.LifecycleActionPause, At: pausedAt, Seq: 5},
				{Action: session.LifecycleActionStop, At: pausedAt.Add(time.Hour), Seq: 5, Reason: "pause_closed_by_stop"},
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			adapter := &tailAdapter{}
			ledgerPath, recPath, rawPath, _, at := pinnedOwedTail(t, adapter)
			state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
			require.NoError(t, err)
			pausedAt := at(5).Add(30 * time.Second)
			state.Lifecycle = lifecycle(pausedAt)
			writeRecordingState(t, recPath, *state)
			adapter.entries = []adapters.RawEntry{
				{Timestamp: at(5).Add(10 * time.Second), Role: adapterprotocol.RoleUser, Content: "turn 5b, before the pause"},
				{Timestamp: at(5).Add(time.Minute), Role: adapterprotocol.RoleUser, Content: "PAUSE-TIME TURN"},
			}

			NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

			require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "turn 5b, before the pause"}, capturedTurns(t, rawPath))
			require.NoFileExists(t, recPath)
		})
	}
}

// A stop whose drain was deferred is finished by the periodic scan while its
// owner is still alive: the owner may stay open for hours, and nothing it writes
// after the stop is captured.
func TestPeriodicDetectionRecoversADeferredStopWhoseOwnerIsAlive(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, _, _ := pinnedOwedTail(t, adapter)
	state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)
	state.ParentPID = os.Getpid() // the owner is alive
	writeRecordingState(t, recPath, *state)
	require.True(t, state.OwesTailToRecovery())

	NewSessionFinalizeHandlerForTest(nil).Detect(ledgerPath)

	require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "turn 6, the owed tail"}, capturedTurns(t, rawPath))
	require.NoFileExists(t, recPath, "finished while its owner is alive")
}

// A recording that is merely live (no stop) is still left alone.
func TestPeriodicDetectionLeavesALiveRecordingAlone(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, _, _ := pinnedOwedTail(t, adapter)
	state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)
	state.ParentPID = os.Getpid()
	state.StoppedAt, state.FinalDrainPending = nil, false
	writeRecordingState(t, recPath, *state)

	NewSessionFinalizeHandlerForTest(nil).Detect(ledgerPath)

	require.FileExists(t, recPath)
	require.Len(t, capturedTurns(t, rawPath), 5)
}

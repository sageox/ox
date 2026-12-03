package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/require"
)

// pausedRecordingWithAPausedEntry is a Claude recording that captured a turn,
// then a paused entry (a pause at entry 1, resumed at entry 2), with a turn still
// unread: the stop drains it, and publication masks the paused entry.
func pausedRecordingWithAPausedEntry(t *testing.T) (repo, agentID, rawPath string) {
	t.Helper()
	repo, agentID, _, _ = capturedFirstTurn(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	rawPath = filepath.Join(state.SessionPath, "raw.jsonl")
	require.NoError(t, appendRedactedEntries(rawPath, []session.Entry{{Type: session.EntryTypeUser, Content: "PAUSED ENTRY", Timestamp: state.StartedAt}}))
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		at := s.StartedAt.Add(time.Hour)
		s.Lifecycle = []session.LifecycleEvent{
			{Action: session.LifecycleActionPause, At: at, Seq: 1},
			{Action: session.LifecycleActionResume, At: at.Add(time.Minute), Seq: 2},
		}
		s.EntryCount = 2
	}))
	return repo, agentID, rawPath
}

// The masked recording is staged beside the cache and replaces it only after
// every step that can fail the stop; a second stop of the same recording (it
// already masked) stages nothing.
func TestTheMaskReplacesTheCacheOnlyAfterTheFatalSteps(t *testing.T) {
	repo, agentID, rawPath := pausedRecordingWithAPausedEntry(t)

	written, err := stopWith(t, repo, agentID, &recordedOffsets{})
	require.NoError(t, err)

	require.NotContains(t, written, "PAUSED ENTRY", "the cache is the masked recording")
	require.NoFileExists(t, rawPath+".publication", "the snapshot was handed off")
	require.FileExists(t, publicationMaskPath(rawPath))

	again, err := stopWith(t, repo, agentID, &recordedOffsets{})
	require.NoError(t, err, "a cache an earlier attempt already masked stages nothing")
	require.NotContains(t, again, "PAUSED ENTRY")
}

// A mask that cannot be handed off fails the stop with the cache as it was:
// unmasked, consistent with its checkpoint, no snapshot left behind.
func TestAMaskThatCannotBeHandedOffLeavesTheCacheAsItWas(t *testing.T) {
	repo, agentID, rawPath := pausedRecordingWithAPausedEntry(t)
	require.NoError(t, os.Mkdir(publicationMaskPath(rawPath), 0o700)) // the sidecar cannot be written

	written, err := stopWith(t, repo, agentID, &recordedOffsets{})

	require.ErrorContains(t, err, "record publication mask")
	require.Contains(t, written, "PAUSED ENTRY", "unmasked")
	require.NoFileExists(t, rawPath+".publication")
	n, countErr := countCachedEntries(rawPath)
	require.NoError(t, countErr)
	state, loadErr := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, loadErr)
	require.Equal(t, state.EntryCount, n, "consistent with the checkpoint")
}

// A recording whose cache does not match its lifecycle is refused at staging,
// before anything is replaced.
func TestAMaskThatCannotBeStagedFailsTheStopWithTheCacheIntact(t *testing.T) {
	repo, agentID, rawPath := pausedRecordingWithAPausedEntry(t)
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		s.Lifecycle = append(s.Lifecycle, session.LifecycleEvent{Action: session.LifecycleActionPause, At: s.StartedAt.Add(2 * time.Hour), Seq: 99})
	}))

	_, err := stopWith(t, repo, agentID, &recordedOffsets{})

	require.ErrorContains(t, err, "publication aborted")
	require.NoFileExists(t, rawPath+".publication")
}

func TestStagingAndHandingOffAMaskEdges(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.jsonl")
	_, err := countCachedEntries(missing)
	require.ErrorContains(t, err, "open cached recording")
	bad := filepath.Join(dir, "bad.jsonl")
	require.NoError(t, os.WriteFile(bad, []byte("{not json\n"), 0o600))
	_, err = countCachedEntries(bad)
	require.ErrorContains(t, err, "not valid JSONL")

	paused := &session.RecordingState{Lifecycle: []session.LifecycleEvent{{Action: session.LifecycleActionPause}}}
	_, _, err = stagePublicationMask(missing, dir, paused)
	require.Error(t, err)
	snapshot, _, err := stagePublicationMask(missing, dir, &session.RecordingState{})
	require.NoError(t, err)
	require.Empty(t, snapshot, "nothing paused: nothing to stage")
	snapshot, _, err = stagePublicationMask(missing, dir, &session.RecordingState{AdapterName: "cursor", Lifecycle: paused.Lifecycle})
	require.NoError(t, err)
	require.Empty(t, snapshot, "Cursor masks its own capture")

	require.Error(t, publishStagedMask(filepath.Join(dir, "gone", "raw.jsonl"), filepath.Join(dir, "no-snapshot"), publicationMask{}))
	require.Error(t, publishStagedMask(filepath.Join(dir, "raw.jsonl"), filepath.Join(dir, "no-snapshot"), publicationMask{}), "no snapshot to hand off")
}

// A stop that cannot even save itself says so, and still keeps the recording
// for recover.
func TestAStopThatCannotBeSavedSaysSo(t *testing.T) {
	repo, agentID, _, _ := capturedFirstTurn(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	gone := *state
	gone.SessionPath = filepath.Join(t.TempDir(), "gone")

	err = deferStopToRecovery(repo, &gone, time.Now(), nil, errors.New("the drain failed"))

	require.ErrorContains(t, err, "the drain failed")
	require.ErrorContains(t, err, "could not be saved")
}

// A recording the mask empties (every entry was paused) still hands its mask
// off before the stop reports it empty, and fails the stop if it cannot.
func TestAMaskThatEmptiesTheRecordingIsHandedOffToo(t *testing.T) {
	repo, agentID, rawPath := pausedRecordingWithAPausedEntry(t)
	require.NoError(t, session.UpdateRecordingStateForAgent(repo, agentID, func(s *session.RecordingState) {
		s.Lifecycle = []session.LifecycleEvent{{Action: session.LifecycleActionPause, At: s.StartedAt.Add(-time.Hour), Seq: 0}} // open to the end
	}))
	require.NoError(t, os.Mkdir(publicationMaskPath(rawPath), 0o700))

	_, err := stopWith(t, repo, agentID, &recordedOffsets{})
	require.ErrorContains(t, err, "record publication mask")
	require.NoError(t, os.Remove(publicationMaskPath(rawPath)))

	written, err := stopWith(t, repo, agentID, &recordedOffsets{})
	require.NoError(t, err)
	require.NotContains(t, written, "PAUSED ENTRY")
	n, err := countCachedEntries(rawPath)
	require.NoError(t, err)
	require.Zero(t, n, "everything was paused")
}

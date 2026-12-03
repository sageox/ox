//go:build !short

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/pipeline"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/require"
)

// A stop whose final drain repeats the title the recording already wrote
// writes no line for it. The stop path's entry count must follow what was
// written: the pause mask refuses to publish when its count and the file
// disagree, and stop would fail before upload.
func TestStopAfterPauseWithARepeatedTitleInTheFinalDrainPublishes(t *testing.T) {
	root := setupIncrementalTest(t)
	state := startTestRecording(t, root, "OxTitl", "generic")
	rawPath := filepath.Join(state.SessionPath, ledgerFileRaw)
	statePath := filepath.Join(state.SessionPath, ".recording.json")
	require.NoError(t, os.WriteFile(rawPath, []byte(`{"type":"header","metadata":{"agent_id":"OxTitl"}}`+"\n"), 0o600))
	at := state.StartedAt.Add(time.Minute)
	commit := func(offset int64, entries ...session.Entry) {
		t.Helper()
		w, err := session.NewRawWriter(rawPath, root)
		require.NoError(t, err)
		_, err = w.AppendRecordingBatch(statePath, entries, offset, session.TranscriptCheck{})
		require.NoError(t, err)
		require.NoError(t, w.Close())
	}
	paused := func(on bool) {
		t.Helper()
		require.NoError(t, session.MutateRecordingStateFile(statePath, func(s *session.RecordingState) error {
			s.SuspendedAt = nil
			if on {
				now := time.Now()
				s.SuspendedAt = &now
			}
			return nil
		}))
	}
	commit(10, session.Entry{Type: session.EntryTypeTitle, Timestamp: at, Content: "Title A"},
		session.Entry{Type: session.EntryTypeUser, Timestamp: at, Content: "public before pause"})
	paused(true)
	commit(20, session.Entry{Type: session.EntryTypeAssistant, Timestamp: at, Content: pausedPublicationContent})
	paused(false)
	commit(30, session.Entry{Type: session.EntryTypeUser, Timestamp: at, Content: "public after resume"})

	current, err := session.LoadRecordingStateForAgent(root, "OxTitl")
	require.NoError(t, err)
	current.SessionFile = filepath.Join(t.TempDir(), "transcript.jsonl")
	current.Lifecycle = []session.LifecycleEvent{
		{Action: session.LifecycleActionStart, Seq: 0},
		{Action: session.LifecycleActionPause, Seq: 2},
		{Action: session.LifecycleActionResume, Seq: 3},
	}
	drain := &finalDrainAdapter{offset: 40, entries: []adapters.RawEntry{
		{Timestamp: at, Role: adapterprotocol.RoleTitle, Content: "Title A"},
		{Timestamp: at, Role: adapterprotocol.RoleAssistant, Content: "wrapped up"},
	}}

	result, err := finalizeIncrementalSession(root, current, rawPath, drain, &agentSessionResult{})
	require.NoError(t, err)
	data, err := os.ReadFile(result.RawPath)
	require.NoError(t, err)
	require.NotContains(t, string(data), pausedPublicationContent)
	require.Contains(t, string(data), "wrapped up")
	titles := 0
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var head struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &head))
		if head.Type == string(session.EntryTypeTitle) {
			titles++
		}
	}
	require.Equal(t, 1, titles, "the drained repeat wrote no second title")
	require.NoError(t, pipeline.CopySessionToLedger(pipeline.OSFileSystem{}, result, t.TempDir(), result.SessionName))
}

// pausedDrainRecording is a recording paused at byte 200 of its transcript and
// resumed at byte 300, both fingerprinted, with its raw.jsonl started.
func pausedDrainRecording(t *testing.T, agentID string) (root string, current *session.RecordingState, rawPath string, transcript string, pausedAt time.Time) {
	t.Helper()
	root = setupIncrementalTest(t)
	state := startTestRecording(t, root, agentID, "generic")
	rawPath = filepath.Join(state.SessionPath, ledgerFileRaw)
	statePath := filepath.Join(state.SessionPath, ".recording.json")
	require.NoError(t, os.WriteFile(rawPath, []byte(`{"type":"header","metadata":{"agent_id":"`+agentID+`"}}`+"\n"), 0o600))
	transcript = filepath.Join(t.TempDir(), "transcript.jsonl")
	pausedAt = state.StartedAt.Add(time.Minute)
	require.NoError(t, session.MutateRecordingStateFile(statePath, func(s *session.RecordingState) error {
		s.SessionFile = transcript
		require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 200), 0o600))
		pause, pauseMark, err := session.MeasureTranscript(s)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 300), 0o600))
		resume, resumeMark, err := session.MeasureTranscript(s)
		require.NoError(t, err)
		s.Lifecycle = append(s.Lifecycle,
			session.LifecycleEvent{Action: session.LifecycleActionPause, At: pausedAt, Offset: pause, Fingerprint: pauseMark},
			session.LifecycleEvent{Action: session.LifecycleActionResume, At: pausedAt.Add(time.Minute), Offset: resume, Fingerprint: resumeMark})
		return nil
	}))
	current, err := session.LoadRecordingStateForAgent(root, agentID)
	require.NoError(t, err)
	return root, current, rawPath, transcript, pausedAt
}

// A transcript rewritten while the final drain reads it commits nothing from
// that read, but an agent's last writes settle in moments: the drain reads
// again, and once the transcript reads settled it commits what it read.
func TestFinalDrainReadsAgainAfterATransientRewrite(t *testing.T) {
	root, current, rawPath, transcript, pausedAt := pausedDrainRecording(t, "OxDrainRetry")
	var reads int
	start := int64(340)
	drain := &finalDrainAdapter{offset: 400, entries: []adapters.RawEntry{
		{Timestamp: pausedAt.Add(time.Hour), Role: adapterprotocol.RoleUser, Content: "written after the resume", Start: &start, End: 350},
	}, during: rewriteDuring(t, transcript, 1, &reads)}

	_, err := finalizeIncrementalSession(root, current, rawPath, drain, &agentSessionResult{})
	require.NoError(t, err)
	require.Equal(t, 2, reads, "read again once")
	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "written after the resume")
}

// The final drain checks the recording's positions before it reads and again
// at commit. A transcript rewritten in place during every read leaves its
// entries from a version the positions may still describe: the stop reads
// again a few times, commits nothing, keeps the cursor, and fails. The
// recording stays with no StoppedAt of the stop's, so recovery drains the tail.
func TestFinalDrainCommitsNothingReadWhileTheTranscriptWasRewritten(t *testing.T) {
	root, current, rawPath, transcript, pausedAt := pausedDrainRecording(t, "OxDrainRw")
	var reads int
	start := int64(240)
	drain := &finalDrainAdapter{offset: 400, entries: []adapters.RawEntry{
		// written while paused, stamped after the resume
		{Timestamp: pausedAt.Add(time.Hour), Role: adapterprotocol.RoleAssistant, Content: "PAUSED by position", Start: &start, End: 250},
	}, during: rewriteDuring(t, transcript, finalDrainAttempts, &reads)}

	_, err := finalizeIncrementalSession(root, current, rawPath, drain, &agentSessionResult{})
	require.ErrorIs(t, err, session.ErrCaptureDeferred)
	require.Equal(t, finalDrainAttempts, reads)
	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	require.NotContains(t, string(data), "PAUSED", "nothing read during a rewrite is committed")
	after, err := session.LoadRecordingStateForAgent(root, "OxDrainRw")
	require.NoError(t, err)
	require.Equal(t, current.SourceOffset, after.SourceOffset, "the cursor stays")
	require.Nil(t, after.StoppedAt, "a stop persists no StoppedAt: recovery never skips the tail it left")
}

// emptyFirstReadAdapter returns nothing on its first read while the
// transcript is rewritten under it, as Claude Code's reader does for an
// unfinished last record, then its entries.
type emptyFirstReadAdapter struct {
	finalDrainAdapter
	rewrite func()
	reads   int
}

func (a *emptyFirstReadAdapter) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	a.reads++
	if a.reads == 1 {
		a.rewrite()
		return nil, offset, nil
	}
	return a.finalDrainAdapter.ReadFromOffset(path, offset)
}

// A final drain that read nothing has no commit to check the transcript, but
// nothing read while it was rewritten is not a settled end: the drain checks
// it anyway, reads again, and commits what the settled transcript holds.
func TestFinalDrainReadsAgainWhenItReadNothingWhileTheTranscriptChanged(t *testing.T) {
	root, current, rawPath, transcript, pausedAt := pausedDrainRecording(t, "OxDrainEmpty")
	var rewrites int
	start := int64(340)
	drain := &emptyFirstReadAdapter{finalDrainAdapter: finalDrainAdapter{offset: 400, entries: []adapters.RawEntry{
		{Timestamp: pausedAt.Add(time.Hour), Role: adapterprotocol.RoleUser, Content: "the last turn", Start: &start, End: 350},
	}}, rewrite: rewriteDuring(t, transcript, 1, &rewrites)}

	_, err := finalizeIncrementalSession(root, current, rawPath, drain, &agentSessionResult{})
	require.NoError(t, err)
	require.Equal(t, 2, drain.reads, "read again after the empty, unsettled read")
	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "the last turn")
}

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

// finalDrainAdapter is an incremental reader whose final drain returns fixed
// entries, as an agent's would after the last hook.
type finalDrainAdapter struct {
	testClaudeCodeAdapter
	entries []adapters.RawEntry
	offset  int64
	during  func() // runs while the drain reads, as the agent writing on
}

func (a *finalDrainAdapter) Name() string { return "generic" }

func (a *finalDrainAdapter) ReadFromOffset(string, int64) ([]adapters.RawEntry, int64, error) {
	if a.during != nil {
		a.during()
	}
	return a.entries, a.offset, nil
}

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

// The final drain checks the recording's positions before it reads and again
// at commit. A transcript rewritten in place during that read leaves its
// entries from a version the positions may still describe: the stop commits
// nothing, not even by time, the cursor stays, and the stop fails for a retry.
func TestFinalDrainCommitsNothingReadWhileTheTranscriptWasRewritten(t *testing.T) {
	root := setupIncrementalTest(t)
	state := startTestRecording(t, root, "OxDrainRw", "generic")
	rawPath := filepath.Join(state.SessionPath, ledgerFileRaw)
	statePath := filepath.Join(state.SessionPath, ".recording.json")
	require.NoError(t, os.WriteFile(rawPath, []byte(`{"type":"header","metadata":{"agent_id":"OxDrainRw"}}`+"\n"), 0o600))

	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	pausedAt := state.StartedAt.Add(time.Minute)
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
	current, err := session.LoadRecordingStateForAgent(root, "OxDrainRw")
	require.NoError(t, err)
	start := int64(240)
	drain := &finalDrainAdapter{offset: 400, entries: []adapters.RawEntry{
		// written while paused, stamped after the resume
		{Timestamp: pausedAt.Add(time.Hour), Role: adapterprotocol.RoleAssistant, Content: "PAUSED by position", Start: &start, End: 250},
	}, during: func() {
		require.NoError(t, os.WriteFile(transcript, append(bytes.Repeat([]byte("z"), 10), bytes.Repeat([]byte("a"), 400)...), 0o600))
	}}

	_, err = finalizeIncrementalSession(root, current, rawPath, drain, &agentSessionResult{})
	require.ErrorContains(t, err, "changed while it was read")
	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	require.NotContains(t, string(data), "PAUSED", "nothing read during the rewrite is committed")
	after, err := session.LoadRecordingStateForAgent(root, "OxDrainRw")
	require.NoError(t, err)
	require.Equal(t, current.SourceOffset, after.SourceOffset, "the cursor stays")
}

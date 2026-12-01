//go:build !short

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/require"
)

// titleLines returns the titles of a raw.jsonl's title lines, and how many
// lines it holds that are neither header nor footer.
func titleLines(t *testing.T, data []byte) (titles []string, entries int) {
	t.Helper()
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var rec struct {
			Type  string `json:"type"`
			Title string `json:"title"`
		}
		require.NoError(t, json.Unmarshal(line, &rec))
		if rec.Type == "header" || rec.Type == "footer" {
			continue
		}
		entries++
		if rec.Type == "title" {
			titles = append(titles, rec.Title)
		}
	}
	return titles, entries
}

// A paused recording's raw.jsonl is masked before publication under the
// current policy. A title line written under an older policy that the current
// one cannot guard must keep its place (as a declared gap): the mask's record
// of what it retained must match the file, or a stop interrupted after the
// rewrite leaves a recording recovery refuses to publish.
func TestPauseMaskKeepsATitleLineTheCurrentPolicyCannotGuard(t *testing.T) {
	projectRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, ".sageox"), 0o700))
	// a rule added after capture: each pass doubles "Falcon", so the title
	// never settles under it
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, ".sageox", "REDACT.md"),
		[]byte("```redact\nregex \"Falcon\" -> FalconFalcon\n```\n"), 0o600))
	t.Setenv("HOME", t.TempDir())
	rawPath := filepath.Join(t.TempDir(), "raw.jsonl")
	cached := `{"type":"header","metadata":{"agent_id":"OxMask"}}
{"type":"title","timestamp":"2026-11-30T20:41:07Z","title":"Project Falcon launch","source":"agent"}
{"type":"user","content":"public before pause"}
{"type":"assistant","content":"private conversation during pause"}
{"type":"user","content":"public after resume"}
`
	require.NoError(t, os.WriteFile(rawPath, []byte(cached), 0o600))
	state := &session.RecordingState{EntryCount: 4, Lifecycle: []session.LifecycleEvent{
		{Action: session.LifecycleActionStart, Seq: 0},
		{Action: session.LifecycleActionPause, Seq: 2},
		{Action: session.LifecycleActionResume, Seq: 3},
	}}

	require.NoError(t, maskCachedRecordingForPublication(rawPath, projectRoot, state))
	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	titles, entries := titleLines(t, data)
	require.Equal(t, 3, entries, "every retained line keeps its place")
	require.Empty(t, titles)
	require.Contains(t, string(data), `"reason":"title_withheld"`)
	require.NotContains(t, string(data), "Falcon")
	require.NotContains(t, string(data), "private conversation")

	// a stop interrupted after the rewrite runs the mask again: it must know
	// the file it already masked
	require.NoError(t, maskCachedRecordingForPublication(rawPath, projectRoot, state))
	again, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	require.Equal(t, data, again)

	// recovery's copy keeps the same lines
	copied := filepath.Join(t.TempDir(), "raw.jsonl")
	require.NoError(t, copyRecoveredRawSession(rawPath, copied, projectRoot))
	recovered, err := os.ReadFile(copied)
	require.NoError(t, err)
	_, recoveredEntries := titleLines(t, recovered)
	require.Equal(t, entries, recoveredEntries)
}

// reconstructAdapter is a non-incremental reader whose whole-file read returns
// fixed entries, as an agent's would at a stop with nothing captured.
type reconstructAdapter struct {
	testClaudeCodeAdapter
	entries []adapters.RawEntry
}

func (a *reconstructAdapter) Name() string { return "title-reconstruct" }

func (a *reconstructAdapter) Read(string) ([]adapters.RawEntry, error) { return a.entries, nil }

// titleSeedFor is the LastTitleSHA256 a recording holds once it has seen title.
func titleSeedFor(t *testing.T, projectRoot, title string) string {
	t.Helper()
	dir := t.TempDir()
	statePath := filepath.Join(dir, ".recording.json")
	data, err := json.Marshal(session.RecordingState{CommandRedactionVersion: 1})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(statePath, data, 0o600))
	w, err := session.NewRawWriter(filepath.Join(dir, "raw.jsonl"), projectRoot)
	require.NoError(t, err)
	_, err = w.AppendRecordingBatch(statePath, []session.Entry{{Type: session.EntryTypeTitle, Content: title}}, 1)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	data, err = os.ReadFile(statePath)
	require.NoError(t, err)
	var seen session.RecordingState
	require.NoError(t, json.Unmarshal(data, &seen))
	require.NotEmpty(t, seen.LastTitleSHA256)
	return seen.LastTitleSHA256
}

// A stop that rebuilds a recording from the transcript decides titles as the
// live recording would: the title in effect at the start (its seed) is not
// published again, one written before the start is not published whatever
// time it borrowed, whitespace variants are one change, and the count it
// publishes is the lines it wrote.
func TestReconstructionDecidesTitlesAsTheRecordingAndCountsLinesWritten(t *testing.T) {
	root := setupIncrementalTest(t)
	started := time.Now().UTC()
	after := started.Add(time.Minute)
	// the transcript before the start ends on Title B, the recording's seed
	adapter := &reconstructAdapter{entries: []adapters.RawEntry{
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Older pre-start title", End: 30},
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Title B", End: 90},
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Title B", End: 150},
		{Timestamp: after, Role: adapterprotocol.RoleUser, Content: "Fix the login"},
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Fix   login", End: 200},
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Fix login", End: 250},
		{Timestamp: after, Role: adapterprotocol.RoleAssistant, Content: "On it."},
	}}
	adapters.Register(adapter)
	t.Cleanup(func() { adapters.Unregister(adapter.Name()) })
	state := startTestRecording(t, root, "OxRebuild", adapter.Name())
	state.SessionFile = filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(state.SessionFile, []byte(strings.Repeat("x", 300)), 0o600))
	state.StartedAt, state.StartOffset, state.StartOffsetKnown = started, 100, true
	state.LastTitleSHA256 = titleSeedFor(t, root, "Title B")
	require.NoError(t, os.WriteFile(filepath.Join(state.SessionPath, ledgerFileRaw), []byte(`{"type":"header"}`+"\n"), 0o600))

	result, err := processAgentSession(root, state)
	require.NoError(t, err)
	data, err := os.ReadFile(result.RawPath)
	require.NoError(t, err)
	titles, entries := titleLines(t, data)
	require.Equal(t, []string{"Fix login"}, titles)
	require.Equal(t, 3, entries)
	require.Equal(t, entries, result.EntryCount, "the count published is the lines written")
}

// A resume does not read the transcript. A title the agent wrote while the
// recording was paused, read by the first capture after the resume, is placed
// before the resume and never streamed; a change after the resume is.
func TestTitleWrittenWhilePausedIsNotStreamedAfterResume(t *testing.T) {
	projectRoot := pauseResumeProject(t)
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("x"), 100), 0o600))
	const agentID = "OxPausedTitle"
	state, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID: agentID, AdapterName: "generic", SessionFile: transcript, StartOffset: 100, StartOffsetKnown: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.ClearRecordingStateForAgent(projectRoot, agentID) })
	inst := &agentinstance.Instance{AgentID: agentID}
	grow := func(n int) {
		t.Helper()
		f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
		require.NoError(t, err)
		_, err = f.Write(bytes.Repeat([]byte("y"), n))
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}

	captureStdoutForPlanCLI(t, func() { require.NoError(t, runAgentSessionPause(inst, nil)) })
	grow(200) // the paused window: the agent writes a title at byte 250
	captureStdoutForPlanCLI(t, func() { require.NoError(t, runAgentSessionResume(inst, nil)) })
	grow(100) // after the resume: a changed title at byte 350

	at := time.Now().UTC()
	raw := filepath.Join(state.SessionPath, ledgerFileRaw)
	require.NoError(t, os.WriteFile(raw, []byte(`{"type":"header"}`+"\n"), 0o600))
	w, err := session.NewRawWriter(raw, projectRoot)
	require.NoError(t, err)
	batch, err := w.AppendRecordingBatch(filepath.Join(state.SessionPath, ".recording.json"), []session.Entry{
		{Type: session.EntryTypeTitle, Timestamp: at, Content: "Written while paused", SourceEnd: 250},
		{Type: session.EntryTypeUser, Timestamp: at, Content: "after the resume"},
		{Type: session.EntryTypeTitle, Timestamp: at, Content: "Written while paused", SourceEnd: 320},
		{Type: session.EntryTypeTitle, Timestamp: at, Content: "Changed after the resume", SourceEnd: 350},
	}, 400)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.False(t, batch.Suspended)
	titles, _ := titleLines(t, batch.Bytes)
	require.Equal(t, []string{"Changed after the resume"}, titles)
}

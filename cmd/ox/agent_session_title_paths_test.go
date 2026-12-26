//go:build !short

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
	_, err = w.AppendRecordingBatch(statePath, []session.Entry{{Type: session.EntryTypeTitle, Content: title}}, 1, session.TranscriptCheck{})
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
// live recording would: from the title in effect at the start (never the last
// one captured), so its repeat is not published again; by position, so titles
// a rewound read hands back from before the start are not published whatever
// time they borrowed; whitespace variants are one change; and the count it
// publishes is the lines it wrote.
func TestReconstructionDecidesTitlesAsTheRecordingAndCountsLinesWritten(t *testing.T) {
	started := time.Now().UTC()
	after := started.Add(time.Minute)
	recorded := []adapters.RawEntry{
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Title B", End: 150},
		{Timestamp: after, Role: adapterprotocol.RoleUser, Content: "Fix the login"},
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Fix   login", End: 200},
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Fix login", End: 250},
		{Timestamp: after, Role: adapterprotocol.RoleAssistant, Content: "On it."},
	}
	rewound := append([]adapters.RawEntry{
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Older pre-start title", End: 30},
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Title B", End: 90},
	}, recorded...)
	for name, entries := range map[string][]adapters.RawEntry{
		"read from the start boundary": recorded,
		"a read rewound to byte zero":  rewound,
	} {
		t.Run(name, func(t *testing.T) {
			root := setupIncrementalTest(t)
			adapter := &reconstructAdapter{entries: entries}
			adapters.Register(adapter)
			t.Cleanup(func() { adapters.Unregister(adapter.Name()) })
			state := startTestRecording(t, root, "OxRebuild", adapter.Name())
			state.SessionFile = filepath.Join(t.TempDir(), "transcript.jsonl")
			require.NoError(t, os.WriteFile(state.SessionFile, []byte(strings.Repeat("x", 300)), 0o600))
			state.StartedAt, state.StartOffset, state.StartOffsetKnown = started, 100, true
			state.StartTitleSHA256 = titleSeedFor(t, root, "Title B")
			state.LastTitleSHA256 = titleSeedFor(t, root, "Fix login")
			require.NoError(t, os.WriteFile(filepath.Join(state.SessionPath, ledgerFileRaw), []byte(`{"type":"header"}`+"\n"), 0o600))

			result, err := processAgentSession(root, state)
			require.NoError(t, err)
			data, err := os.ReadFile(result.RawPath)
			require.NoError(t, err)
			titles, lines := titleLines(t, data)
			require.Equal(t, []string{"Fix login"}, titles)
			require.Equal(t, 3, lines)
			require.Equal(t, lines, result.EntryCount, "the count published is the lines written")
		})
	}
}

// A header-only stop rebuild must not publish late snapshots whose append
// timestamps look current but whose original turn was outside recording.
func TestReconstructionPreservesDeferredRecordingWindows(t *testing.T) {
	for _, knownStart := range []bool{true, false} {
		t.Run(fmt.Sprintf("known_start_%t", knownStart), func(t *testing.T) {
			root := setupIncrementalTest(t)
			started := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
			var entries []adapters.RawEntry
			for i, from := range []int64{-1, 99, 100} {
				start := int64(150 + i*20)
				entries = append(entries, adapters.RawEntry{
					Role: adapterprotocol.RoleTool, ToolOutput: []string{"unknown origin", "before recording", "authorized output"}[i],
					Start: &start, End: start + 20, CaptureFrom: &from, Timestamp: started.Add(time.Minute),
				})
			}
			adapter := &reconstructAdapter{entries: entries}
			adapters.Register(adapter)
			t.Cleanup(func() { adapters.Unregister(adapter.Name()) })
			state := startTestRecording(t, root, "OxDeferred", adapter.Name())
			state.SessionFile = filepath.Join(t.TempDir(), "transcript.jsonl")
			require.NoError(t, os.WriteFile(state.SessionFile, []byte(strings.Repeat("x", 300)), 0o600))
			state.StartedAt, state.StartOffset, state.StartOffsetKnown = started, 100, knownStart
			require.NoError(t, os.WriteFile(filepath.Join(state.SessionPath, ledgerFileRaw), []byte(`{"type":"header"}`+"\n"), 0o600))

			result, err := processAgentSession(root, state)
			require.NoError(t, err)
			data, err := os.ReadFile(result.RawPath)
			require.NoError(t, err)
			var outputs, gaps []string
			footerCount := -1
			for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
				var row map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(line, &row))
				if count, ok := row["entry_count"]; ok {
					require.NoError(t, json.Unmarshal(count, &footerCount))
				}
				if output, ok := row["tool_output"]; ok {
					var value string
					require.NoError(t, json.Unmarshal(output, &value))
					outputs = append(outputs, value)
				}
				if reason, ok := row["reason"]; ok {
					var value string
					require.NoError(t, json.Unmarshal(reason, &value))
					gaps = append(gaps, value)
				}
			}
			if knownStart {
				require.Equal(t, []string{"authorized output"}, outputs)
				require.Equal(t, []string{"unplaceable_during_pause"}, gaps)
				require.Equal(t, 2, result.EntryCount, "the gap and authorized turn both need publication")
				require.Equal(t, 2, footerCount)
			} else {
				require.Empty(t, outputs)
				require.Equal(t, []string{"unplaceable_during_pause", "unplaceable_during_pause", "unplaceable_during_pause"}, gaps)
				require.Equal(t, 3, result.EntryCount, "gap-only recordings must not be treated as empty")
				require.Equal(t, 3, footerCount)
				require.Equal(t, "Empty session", result.Summary, "withheld turns must not enter the summary")
			}
		})
	}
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
		{Type: session.EntryTypeTitle, Timestamp: at, Content: "Written while paused", SourceStart: 240, SourceEnd: 250},
		{Type: session.EntryTypeUser, Timestamp: at, Content: "after the resume"},
		{Type: session.EntryTypeTitle, Timestamp: at, Content: "Written while paused", SourceStart: 310, SourceEnd: 320},
		{Type: session.EntryTypeTitle, Timestamp: at, Content: "Changed after the resume", SourceStart: 340, SourceEnd: 350},
	}, 400, session.TranscriptCheck{})
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.False(t, batch.Suspended)
	titles, _ := titleLines(t, batch.Bytes)
	require.Equal(t, []string{"Changed after the resume"}, titles)
}

// A resume that cannot measure the transcript records no position, so it must
// not resume: the recording stays paused and says why. A transcript that does
// not exist yet holds nothing written while paused, so that resume goes ahead.
func TestResumeStaysPausedWhenItCannotMeasureTheTranscript(t *testing.T) {
	// Windows maps only the read-only bit, so Chmod(0o000) leaves the
	// transcript readable and the failure this test needs never happens
	if runtime.GOOS == "windows" {
		t.Skip("Chmod(0o000) cannot make a file unreadable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory it has no permission for")
	}
	projectRoot := pauseResumeProject(t)
	locked := filepath.Join(t.TempDir(), "locked")
	require.NoError(t, os.Mkdir(locked, 0o700))
	transcript := filepath.Join(locked, "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte("{}\n"), 0o600))
	const agentID = "OxResumeStat"
	_, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID: agentID, AdapterName: "generic", SessionFile: transcript, StartOffset: 3, StartOffsetKnown: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.ClearRecordingStateForAgent(projectRoot, agentID) })
	inst := &agentinstance.Instance{AgentID: agentID}
	captureStdoutForPlanCLI(t, func() { require.NoError(t, runAgentSessionPause(inst, nil)) })

	require.NoError(t, os.Chmod(locked, 0o000)) // the transcript can no longer be stat'd
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	var resumeErr error
	captureStdoutForPlanCLI(t, func() { resumeErr = runAgentSessionResume(inst, nil) })
	require.ErrorContains(t, resumeErr, "stays paused")
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, state.SuspendedAt, "the recording is still paused")
	for _, e := range state.Lifecycle {
		require.NotEqual(t, session.LifecycleActionResume, e.Action, "no resume was recorded")
	}

	require.NoError(t, os.Chmod(locked, 0o700))
	require.NoError(t, os.Remove(transcript)) // not created yet: nothing was written while paused
	captureStdoutForPlanCLI(t, func() { require.NoError(t, runAgentSessionResume(inst, nil)) })
	state, err = session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.Nil(t, state.SuspendedAt)
	resumed := state.Lifecycle[len(state.Lifecycle)-1]
	require.Equal(t, session.LifecycleActionResume, resumed.Action)
	require.Zero(t, resumed.Offset, "nothing was written: the span closes at the beginning")
}

// A rewrite that withholds a title leaves a declared gap in its place; lint
// knows gap and media lines as lines ox writes, not adapter roles.
func TestLintAcceptsARewrittenRecordingWithAWithheldTitle(t *testing.T) {
	projectRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, ".sageox"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, ".sageox", "REDACT.md"),
		[]byte("```redact\nregex \"Falcon\" -> FalconFalcon\n```\n"), 0o600))
	t.Setenv("HOME", t.TempDir())
	source := filepath.Join(t.TempDir(), "raw.jsonl")
	const sha = "b16a348ab644ef7715b4b6dd35bcdc72a91a43565dcc8bd733337b1df768bc85"
	require.NoError(t, os.WriteFile(source, []byte(`{"type":"header","metadata":{"agent_id":"OxLint"}}
{"type":"user","content":"look at this","ts":"2026-11-30T20:41:07Z"}
{"type":"media","sha256":"`+sha+`","mime":"image/png","size":72,"position":1,"ts":"2026-11-30T20:41:07Z"}
{"type":"title","timestamp":"2026-11-30T20:41:08Z","title":"Project Falcon launch","source":"agent"}
`), 0o600))
	rewritten := filepath.Join(t.TempDir(), "raw.jsonl")
	require.NoError(t, copyRecoveredRawSession(source, rewritten, projectRoot))
	data, err := os.ReadFile(rewritten)
	require.NoError(t, err)
	require.Contains(t, string(data), `"reason":"title_withheld"`)

	result := lintRawJSONLFile(rewritten, "rewritten")
	require.True(t, result.Valid, "errors: %v", result.Errors)
	require.Empty(t, result.Errors)
	require.Equal(t, 1, result.TypeCounts["gap"])
	require.Equal(t, 1, result.TypeCounts["media"])
	require.Equal(t, 3, result.EntryCount)
}

// ox writes gap and media lines itself, so lint holds them to their own
// shape: a digest the live stream could upload under, a mime type, and a
// timestamp it can parse.
func TestLintRejectsMalformedOxLines(t *testing.T) {
	digest := strings.Repeat("a", 64)
	cases := []struct {
		name  string
		entry map[string]any
		field string
	}{
		{"media digest not hex", map[string]any{"type": "media", "sha256": strings.Repeat("Z", 64), "mime": "image/png"}, "sha256"},
		{"media digest short", map[string]any{"type": "media", "sha256": "abc", "mime": "image/png"}, "sha256"},
		{"media without mime", map[string]any{"type": "media", "sha256": digest}, "mime"},
		{"media bad timestamp", map[string]any{"type": "media", "sha256": digest, "mime": "image/png", "timestamp": "yesterday"}, "timestamp"},
		{"gap bad timestamp", map[string]any{"type": "gap", "reason": "title_withheld", "timestamp": "12:00"}, "timestamp"},
		{"gap without reason", map[string]any{"type": "gap"}, "reason"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issues := lintLineIssues(tc.entry, tc.entry["type"].(string), adapterprotocol.RawEntry{}, 1)
			require.NotEmpty(t, issues)
			require.Equal(t, tc.field, issues[0].Field)
		})
	}
	ok := lintLineIssues(map[string]any{"type": "media", "sha256": digest, "mime": "image/png", "timestamp": "2026-11-30T20:41:07Z"}, "media", adapterprotocol.RawEntry{}, 1)
	require.Empty(t, ok, "a well-formed media line passes")
}

// The legacy whole-file stop path keeps a title a title (never a system turn)
// and decides it as a recording would: whitespace variants are one change, and
// the count it reports is the lines it wrote.
func TestLegacyStopPathWritesTitlesAsTitleLines(t *testing.T) {
	root := setupIncrementalTest(t)
	after := time.Now().UTC().Add(time.Minute)
	adapter := &reconstructAdapter{entries: []adapters.RawEntry{
		{Timestamp: after, Role: adapterprotocol.RoleUser, Content: "Fix the login"},
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Fix   login", End: 200},
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Fix login", End: 250},
		{Timestamp: after, Role: adapterprotocol.RoleAssistant, Content: "On it."},
	}}
	adapters.Register(adapter)
	t.Cleanup(func() { adapters.Unregister(adapter.Name()) })
	source := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(source, []byte(strings.Repeat("x", 300)), 0o600))
	stopped := time.Now().UTC()
	state := &session.RecordingState{
		AgentID: "OxLegacyTitles", AdapterName: adapter.Name(), SessionFile: source,
		StartedAt: stopped.Add(-time.Hour), StoppedAt: &stopped,
	}
	result, err := processSession(root, state)
	require.NoError(t, err)
	data, err := os.ReadFile(result.RawPath)
	require.NoError(t, err)
	titles, lines := titleLines(t, data)
	require.Equal(t, []string{"Fix login"}, titles)
	require.Equal(t, 3, lines)
	require.Equal(t, lines, result.EntryCount)
}

// The pause and resume commands record where the transcript ended; a turn the
// agent wrote between them, read only after the resume, is not captured: not
// written, not counted, not streamed. A turn after the resume is.
func TestTurnWrittenWhilePausedIsNotCapturedAfterResume(t *testing.T) {
	t.Run("the transcript as it was written", func(t *testing.T) { pausedTurnAfterResume(t, false) })
	// rewritten in place under the same path, past the pause's position: the
	// positions name content that moved, so the pause places by time, and a
	// turn stamped after the resume is captured
	t.Run("the transcript rewritten in place", func(t *testing.T) { pausedTurnAfterResume(t, true) })
}

func pausedTurnAfterResume(t *testing.T, rewrite bool) {
	projectRoot := pauseResumeProject(t)
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("x"), 100), 0o600))
	const agentID = "OxPausedTurn"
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
	grow(200) // the agent works while paused: a turn ends at byte 250
	captureStdoutForPlanCLI(t, func() { require.NoError(t, runAgentSessionResume(inst, nil)) })
	grow(100) // after the resume: a turn ends at byte 350

	current, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	var pause, resume session.LifecycleEvent
	for _, e := range current.Lifecycle {
		switch e.Action {
		case session.LifecycleActionPause:
			pause = e
		case session.LifecycleActionResume:
			resume = e
		}
	}
	require.Equal(t, int64(100), pause.Offset, "the pause records where the transcript ended")
	require.Equal(t, int64(300), resume.Offset, "so does the resume")
	require.NotNil(t, pause.Fingerprint, "and what it held there")
	require.NotNil(t, resume.Fingerprint)
	if rewrite {
		require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("z"), 420), 0o600))
	}

	at := time.Now().UTC()
	raw := filepath.Join(state.SessionPath, ledgerFileRaw)
	require.NoError(t, os.WriteFile(raw, []byte(`{"type":"header"}`+"\n"), 0o600))
	w, err := session.NewRawWriter(raw, projectRoot)
	require.NoError(t, err)
	batch, err := w.AppendRecordingBatch(filepath.Join(state.SessionPath, ".recording.json"), []session.Entry{
		{Type: session.EntryTypeAssistant, Timestamp: at, Content: "PRIVATE while paused", SourceStart: 240, SourceEnd: 250},
		{Type: session.EntryTypeUser, Timestamp: at, Content: "public after the resume", SourceStart: 340, SourceEnd: 350},
	}, 400, session.CheckTranscript(current)) // as a capture finds it just before its read
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.Contains(t, string(batch.Bytes), "public after the resume")
	if rewrite {
		require.Contains(t, string(batch.Bytes), "PRIVATE while paused", "placed by its time, after the resume")
		require.Equal(t, 2, batch.Entries)
		return
	}
	require.NotContains(t, string(batch.Bytes), "PRIVATE")
	require.Equal(t, 1, batch.Entries)
}

// A pause never waits on measuring the transcript: unmeasured, it records no
// position, so its span starts at the transcript's beginning (holding back
// more, never less), and the recording is paused all the same.
func TestPauseProceedsWhenItCannotMeasureTheTranscript(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the test cannot read")
	}
	projectRoot := pauseResumeProject(t)
	locked := filepath.Join(t.TempDir(), "locked")
	require.NoError(t, os.Mkdir(locked, 0o700))
	transcript := filepath.Join(locked, "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte("{}\n"), 0o600))
	const agentID = "OxPauseStat"
	_, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID: agentID, AdapterName: "generic", SessionFile: transcript, StartOffset: 3, StartOffsetKnown: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.ClearRecordingStateForAgent(projectRoot, agentID) })
	require.NoError(t, os.Chmod(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	inst := &agentinstance.Instance{AgentID: agentID}
	captureStdoutForPlanCLI(t, func() { require.NoError(t, runAgentSessionPause(inst, nil)) })
	require.NoError(t, os.Chmod(locked, 0o700))
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, state.SuspendedAt)
	pause := state.Lifecycle[len(state.Lifecycle)-1]
	require.Equal(t, session.LifecycleActionPause, pause.Action)
	require.Zero(t, pause.Offset)
}

// A transcript whose size can be read but whose bytes cannot gives a position
// with nothing to check it by. A pause still pauses, unmeasured; a resume
// fails and the recording stays paused, as when the size cannot be read.
func TestPauseAndResumeWhenTheTranscriptsBytesCannotBeRead(t *testing.T) {
	projectRoot := pauseResumeProject(t)
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte("{}\n"), 0o600))
	const agentID = "OxUnreadableBytes"
	_, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID: agentID, AdapterName: "generic", SessionFile: transcript, StartOffset: 3, StartOffsetKnown: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.ClearRecordingStateForAgent(projectRoot, agentID) })
	// a directory in its place has a size and no bytes to read
	require.NoError(t, os.Remove(transcript))
	require.NoError(t, os.Mkdir(transcript, 0o700))
	inst := &agentinstance.Instance{AgentID: agentID}

	captureStdoutForPlanCLI(t, func() { require.NoError(t, runAgentSessionPause(inst, nil)) })
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, state.SuspendedAt, "the pause still pauses")
	pause := state.Lifecycle[len(state.Lifecycle)-1]
	require.Equal(t, session.LifecycleActionPause, pause.Action)
	require.Zero(t, pause.Offset, "unmeasured")
	require.Nil(t, pause.Fingerprint)

	var resumeErr error
	captureStdoutForPlanCLI(t, func() { resumeErr = runAgentSessionResume(inst, nil) })
	require.ErrorContains(t, resumeErr, "stays paused")
	state, err = session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, state.SuspendedAt, "the recording is still paused")
	for _, e := range state.Lifecycle {
		require.NotEqual(t, session.LifecycleActionResume, e.Action, "no resume was recorded")
	}
}

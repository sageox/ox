package session

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const resumedNativeID = "5e1f2a3b-4c5d-4e6f-8a9b-0c1d2e3f4a5b"

// How a recording knows its transcript when its first hook runs.
const (
	transcriptUnknown = iota // a hook's lookup has to find it
	transcriptNamed          // named when the recording started, with no start boundary
	transcriptBounded        // named with a start boundary, as `ox agent session start` measures one
)

// resumedHookRecording starts a Claude Code hook recording, through adapter in
// place of the real one, whose conversation began in a folder outside the
// project: its transcript sits in that folder's Claude project bucket and
// opens with two turns from there, stamped before the recording began. known
// says what the recording knows of the transcript (transcriptUnknown, ...).
// Returns the project, the recording, the transcript and the turns' length.
func resumedHookRecording(t *testing.T, adapter *titleReplayAdapter, known int) (string, *RecordingState, string, int64) {
	t.Helper()
	projectRoot, _ := createTestSessionProject(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the started-recordings registry
	original, _ := adapters.GetAdapter("claude-code")
	adapters.Unregister("claude-code")
	adapters.Register(adapter)
	t.Cleanup(func() {
		adapters.Unregister("claude-code")
		if original != nil {
			adapters.Register(original)
		}
	})
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	folder, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	bucket := filepath.Join(home, ".claude", "projects", "-elsewhere")
	require.NoError(t, os.MkdirAll(bucket, 0o700))
	transcript := filepath.Join(bucket, resumedNativeID+".jsonl")
	before := time.Now().UTC().Add(-time.Minute)
	earlier := resumedRecord(folder, before) + resumedRecord(folder, before.Add(time.Second))
	require.NoError(t, os.WriteFile(transcript, []byte(earlier), 0o600))

	opts := StartRecordingOptions{AgentID: "OxResumed", AdapterName: "claude-code", AgentSessionID: resumedNativeID,
		Username: "person-a", WatchMode: "hook", WorkspacePath: projectRoot}
	switch known {
	case transcriptNamed:
		opts.SessionFile = transcript
	case transcriptBounded:
		opts.SessionFile, opts.StartOffset, opts.StartOffsetKnown = transcript, int64(len(earlier)), true
	}
	state, err := StartRecording(projectRoot, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ClearRecordingStateForAgent(projectRoot, "OxResumed") })
	require.NoError(t, os.WriteFile(filepath.Join(state.SessionPath, "raw.jsonl"), []byte(`{"type":"header","metadata":{"agent_id":"OxResumed"}}`+"\n"), 0o600))
	return projectRoot, state, transcript, int64(len(earlier))
}

// resumedRecord is a user record of the resumed conversation taken in cwd.
func resumedRecord(cwd string, at time.Time) string {
	return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q}\n", resumedNativeID, cwd, at.Format(time.RFC3339Nano))
}

// appendResumedTurn appends a turn taken in the project after the recording
// began, and has adapter read it from the recording's start.
func appendResumedTurn(t *testing.T, projectRoot string, state *RecordingState, transcript string, start int64, adapter *titleReplayAdapter) {
	t.Helper()
	repo, err := filepath.EvalSymlinks(projectRoot)
	require.NoError(t, err)
	at := state.StartedAt.Add(time.Second)
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(resumedRecord(repo, at))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	info, err := os.Stat(transcript)
	require.NoError(t, err)
	adapter.reads = map[int64]titleReplay{start: {next: info.Size(), entries: []adapters.RawEntry{
		{Timestamp: at, Role: adapterprotocol.RoleUser, Content: "RESUMED-PROMPT: add the retry budget here"},
	}}}
}

func boundSourceOf(t *testing.T, projectRoot string, state *RecordingState) string {
	t.Helper()
	markers, err := LoadRecordingMarkers(projectRoot)
	require.NoError(t, err)
	return markerIn(t, markers, state.SessionPath).Source
}

// A conversation begun in another folder and resumed in this repo holds that
// folder's turns ahead of the recording. The first hook to read its transcript
// starts the recording where it began, whether the hook named the transcript,
// a lookup found it (told when the recording began), or the recording was
// named it at its start: the start is kept on the recording, and the hook
// binds, reads and checks the transcript from there. Failure prevented (seen
// 2026-12-04): every hook refused the transcript as "cwd outside repo".
func TestHookStartsAResumedTranscriptWhereItsRecordingBegan(t *testing.T) {
	tests := map[string]struct {
		known       int
		hookSession string // the session the hook's stdin names
		lookup      bool
	}{
		// the hook names the recording's own session's transcript: it is read
		// as named, with no lookup
		"named by the hook":                {known: transcriptUnknown, hookSession: resumedNativeID},
		"found by the hook's lookup":       {known: transcriptUnknown, lookup: true},
		"named when the recording started": {known: transcriptNamed, hookSession: resumedNativeID},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			adapter := &titleReplayAdapter{name: "claude-code"}
			projectRoot, state, transcript, start := resumedHookRecording(t, adapter, tt.known)
			adapter.rediscov = transcript
			appendResumedTurn(t, projectRoot, state, transcript, start, adapter)

			capture, err := CaptureHookEntries(t.Context(), projectRoot, "OxResumed", state.SessionPath, state.SessionID,
				HookCaptureOptions{Transcript: &HookTranscript{Path: transcript, SessionID: tt.hookSession}})
			require.NoError(t, err)
			require.Equal(t, HookStatusOK, capture.Status)
			assert.Equal(t, start, capture.FromOffset, "read from where the recording began")
			assert.Equal(t, 1, capture.Entries)
			if tt.lookup {
				require.Len(t, adapter.lookups, 1)
				assert.True(t, adapter.lookups[0].StartedAt.Equal(state.StartedAt), "the lookup judges the transcript from where the recording began")
			} else {
				assert.Empty(t, adapter.lookups, "a transcript the hook named for this session needs no lookup")
			}
			assert.Equal(t, canonicalPath(transcript), boundSourceOf(t, projectRoot, state), "bound for the daemon's catch-up")

			kept, err := ReadRecordingStateFile(state.SessionPath)
			require.NoError(t, err)
			assert.Equal(t, transcript, kept.SessionFile)
			assert.Equal(t, start, kept.StartOffset, "stop and recovery check the transcript from the same start")
			assert.True(t, kept.StartOffsetKnown)
		})
	}
}

// A recording that began with a start boundary in its transcript binds it
// when the transcript passes the check finalize makes: from the boundary.
// Failure prevented: the bind judged the whole transcript, so a recording
// started by hand in a resumed conversation never had its transcript caught up
// by the daemon.
func TestHookBindsATranscriptFromTheRecordingsStartBoundary(t *testing.T) {
	adapter := &titleReplayAdapter{name: "claude-code"}
	projectRoot, state, transcript, start := resumedHookRecording(t, adapter, transcriptBounded)
	appendResumedTurn(t, projectRoot, state, transcript, start, adapter)

	capture, err := CaptureHookEntries(t.Context(), projectRoot, "OxResumed", state.SessionPath, state.SessionID,
		HookCaptureOptions{Transcript: &HookTranscript{Path: transcript, SessionID: resumedNativeID}})
	require.NoError(t, err)
	require.Equal(t, HookStatusOK, capture.Status)
	assert.Equal(t, canonicalPath(transcript), boundSourceOf(t, projectRoot, state))
}

// A hook that cannot read where the recording began in its transcript reads
// none of it, so the next hook places the start rather than reading the
// transcript from its top. Failure prevented: a cursor moved past a start the
// recording never kept, every later check judging the other folder's turns.
func TestHookReadsNothingUntilItCanPlaceTheStart(t *testing.T) {
	adapter := &titleReplayAdapter{name: "claude-code"}
	projectRoot, state, transcript, start := resumedHookRecording(t, adapter, transcriptUnknown)
	found := filepath.Join(t.TempDir(), resumedNativeID+".jsonl")
	require.NoError(t, os.Mkdir(found, 0o700)) // opens, but cannot be read
	adapter.rediscov = found

	capture, err := CaptureHookEntries(t.Context(), projectRoot, "OxResumed", state.SessionPath, state.SessionID, HookCaptureOptions{})
	require.NoError(t, err)
	assert.Equal(t, "read-error", capture.Status)
	assert.False(t, capture.Drained(), "a stop leaves the tail to recovery")
	kept, err := ReadRecordingStateFile(state.SessionPath)
	require.NoError(t, err)
	assert.Zero(t, kept.SourceOffset, "nothing was read")
	assert.False(t, RecordingStartedBoundary(kept))

	// readable now: the next hook places the start and reads from it
	earlier, err := os.ReadFile(transcript)
	require.NoError(t, err)
	require.NoError(t, os.Remove(found))
	require.NoError(t, os.WriteFile(found, earlier, 0o600))
	appendResumedTurn(t, projectRoot, state, found, start, adapter)
	capture, err = CaptureHookEntries(t.Context(), projectRoot, "OxResumed", state.SessionPath, state.SessionID, HookCaptureOptions{})
	require.NoError(t, err)
	require.Equal(t, HookStatusOK, capture.Status)
	assert.Equal(t, start, capture.FromOffset)
}

// The start boundary sets aside only what came before the recording; after
// it, ownership is decided where the session first stood. A recording whose
// first turn since its start stood outside the repo is held back: the hook
// neither binds nor captures the transcript, even when the lookup accepted it.
// One that stood in the repo first keeps capturing after a cd elsewhere.
// Failure prevented: the boundary placed past a foreign turn, letting a
// session that never stood in the repo ride into its Ledger; and (ox 0.4.1)
// a later cd out of the repo holding back everything after it.
func TestHookJudgesTurnsOutsideTheRepoByWhereTheSessionStoodFirst(t *testing.T) {
	for name, strayedFirst := range map[string]bool{"a turn outside the repo before any in it": true, "a turn outside the repo after one in it": false} {
		t.Run(name, func(t *testing.T) {
			adapter := &titleReplayAdapter{name: "claude-code"}
			projectRoot, state, transcript, start := resumedHookRecording(t, adapter, transcriptUnknown)
			adapter.rediscov = transcript
			repo, err := filepath.EvalSymlinks(projectRoot)
			require.NoError(t, err)
			elsewhere, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			first, second := repo, elsewhere
			if strayedFirst {
				first, second = elsewhere, repo
			}
			f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.WriteString(resumedRecord(first, state.StartedAt.Add(time.Second)) + resumedRecord(second, state.StartedAt.Add(2*time.Second)))
			require.NoError(t, err)
			require.NoError(t, f.Close())
			info, err := os.Stat(transcript)
			require.NoError(t, err)
			adapter.reads = map[int64]titleReplay{start: {next: info.Size(), entries: []adapters.RawEntry{
				{Timestamp: state.StartedAt.Add(time.Second), Role: adapterprotocol.RoleUser, Content: "FIRST-PROMPT"},
				{Timestamp: state.StartedAt.Add(2 * time.Second), Role: adapterprotocol.RoleUser, Content: "SECOND-PROMPT"},
			}}}

			capture, err := CaptureHookEntries(t.Context(), projectRoot, "OxResumed", state.SessionPath, state.SessionID,
				HookCaptureOptions{Transcript: &HookTranscript{Path: transcript, SessionID: resumedNativeID}})
			require.NoError(t, err)
			kept, err := ReadRecordingStateFile(state.SessionPath)
			require.NoError(t, err)
			if strayedFirst {
				assert.Zero(t, capture.Entries, "nothing captured")
				assert.Empty(t, boundSourceOf(t, projectRoot, state), "nor bound for the daemon's catch-up")
				assert.True(t, kept.SourceRejected, "held back for review")
				return
			}
			assert.Equal(t, 2, capture.Entries, "both turns captured")
			bound, err := filepath.EvalSymlinks(transcript)
			require.NoError(t, err)
			assert.Equal(t, bound, boundSourceOf(t, projectRoot, state), "bound for the daemon's catch-up")
			assert.False(t, kept.SourceRejected, "never held back")
		})
	}
}

// A transcript that is gone gets no derived start and no error: the stat each
// caller takes before its read reports it, as it does for any recording.
// Failure prevented: recovery of a recording whose transcript was deleted
// failing on the start instead, with a reason that said nothing about why.
func TestDeriveStartBoundaryLeavesAGoneTranscriptToTheRead(t *testing.T) {
	state := &RecordingState{AdapterName: "claude-code", SessionFile: filepath.Join(t.TempDir(), resumedNativeID+".jsonl"),
		StartedAt: time.Now().UTC()}
	began, err := DeriveStartBoundary(t.TempDir(), state)
	require.NoError(t, err)
	assert.False(t, began)
	assert.False(t, RecordingStartedBoundary(state))
	assert.Zero(t, state.SourceOffset)
}

//go:build !short

package main

import (
	"encoding/json"
	"errors"
	"github.com/sageox/ox/internal/daemon/agentwork"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/require"
)

// appendCodexAt writes one Codex message stamped at when.
func appendCodexAt(t *testing.T, sessionPath, role, content string, when time.Time) {
	t.Helper()
	f, err := os.OpenFile(sessionPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	defer f.Close()
	contentType := "input_text"
	if role == "assistant" {
		contentType = "output_text"
	}
	require.NoError(t, json.NewEncoder(f).Encode(map[string]any{
		"timestamp": when.UTC().Format(time.RFC3339Nano),
		"type":      "response_item",
		"payload": map[string]any{
			"type": "message", "role": role,
			"content": []map[string]any{{"type": contentType, "text": content}},
		},
	}))
}

// pausedCodexRecording is a Codex recording with one turn captured and pinned,
// an uncaptured turn from before a real `session pause`, and the instance.
func pausedCodexRecording(t *testing.T) (projectRoot, sourceFile, rawPath string, inst *agentinstance.Instance) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("SAGEOX_DAEMON", "false")
	projectRoot = setupIncrementalTest(t)
	t.Chdir(projectRoot)
	previousCfg := cfg
	cfg = &config.Config{Text: true}
	t.Cleanup(func() { cfg = previousCfg })
	adapter := &testCodexAdapter{}
	adapters.Register(adapter)
	t.Cleanup(func() { adapters.Unregister("codex") })
	sourceFile = writeCodexSessionFile(t, os.Getenv("HOME"), projectRoot)
	inst = &agentinstance.Instance{AgentID: "OxPaused", AgentType: "codex"}
	state, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID: inst.AgentID, AdapterName: "codex", SessionFile: sourceFile,
		WorkspacePath: projectRoot, WatchMode: "tail", ParentPID: os.Getpid(),
	})
	require.NoError(t, err)
	require.NoError(t, writeRawHeader(projectRoot, state))
	rawPath = filepath.Join(state.SessionPath, "raw.jsonl")
	// the recording starts in the past and each turn is stamped seconds before the next
	// step, so "turn before pause" never depends on clock resolution or a sleep
	base := time.Now().Add(-time.Minute)
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) {
		s.StartedAt = base
	}))
	appendCodexAt(t, sourceFile, "user", "captured turn", base.Add(10*time.Second))
	prefix, offset, err := adapter.ReadFromOffset(sourceFile, 0)
	require.NoError(t, err)
	require.Len(t, prefix, 1)
	require.NoError(t, appendRedactedEntries(rawPath, session.ConvertRawEntries(prefix)))
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) {
		s.SourceOffset, s.EntryCount = offset, len(prefix)
		s.CursorMark, err = session.NewCursorMark(s, offset)
	}))
	require.NoError(t, err)
	appendCodexAt(t, sourceFile, "user", "pre-pause turn", base.Add(20*time.Second))
	return projectRoot, sourceFile, rawPath, inst
}

// replaceCodexSession atomically swaps the transcript for one whose first
// record is longer, which moves every byte behind the capture cursor.
func replaceCodexSession(t *testing.T, sourceFile string) {
	t.Helper()
	data, err := os.ReadFile(sourceFile)
	require.NoError(t, err)
	lines := strings.SplitAfterN(string(data), "\n", 2)
	lines[0] = strings.Replace(lines[0], `"type":"session_meta"`, `"type":"session_meta","padding":"`+strings.Repeat("x", 300)+`"`, 1)
	require.NoError(t, os.WriteFile(sourceFile+".replacement", []byte(lines[0]+lines[1]), 0o644))
	require.NoError(t, os.Rename(sourceFile+".replacement", sourceFile))
}

// The real commands, end to end: pause, the session file replaced under the
// cursor, then `session stop`. The stop does not refuse; it closes the pause
// where it stands and reconciles by time, so the turn written before the pause
// is published, the turn written during it is not, and what was captured stays
// once.
func TestSessionStopOfAPausedRecordingWithAReplacedSessionFile(t *testing.T) {
	projectRoot, sourceFile, rawPath, inst := pausedCodexRecording(t)
	require.NoError(t, runAgentSessionPause(inst, nil))
	appendCodexAt(t, sourceFile, "user", "pause-time turn", time.Now().Add(time.Minute))
	replaceCodexSession(t, sourceFile)

	require.NoError(t, runAgentSessionStop(inst))

	stored, err := session.ReadSessionFromPath(rawPath)
	require.NoError(t, err)
	var contents []string
	for _, entry := range stored.Entries {
		if text, ok := entry["content"].(string); ok {
			contents = append(contents, text)
		}
	}
	require.Equal(t, []string{"captured turn", "pre-pause turn"}, contents)
	require.False(t, session.IsRecordingForAgent(projectRoot, inst.AgentID), "the recording was finalized")
}

// recoverySweep is the daemon's recovery of the agent's recording, as it runs
// when it finds one stopped and owing its tail.
func recoverySweep(t *testing.T, inst *agentinstance.Instance, sessionPath string) {
	t.Helper()
	ledgerPath := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(sessionPath))))
	agentwork.NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, inst.AgentID, 0)
}

func rawContents(t *testing.T, rawPath string) []string {
	t.Helper()
	stored, err := session.ReadSessionFromPath(rawPath)
	require.NoError(t, err)
	var contents []string
	for _, entry := range stored.Entries {
		if text, ok := entry["content"].(string); ok {
			contents = append(contents, text)
		}
	}
	return contents
}

// A stop is one-way. A paused stop that fails after the publication mask (here
// the hold marker cannot be saved, in manual-publishing mode) leaves the cache
// unmasked and consistent with its checkpoint, the stop durable with its tail
// owed, and the stop marker in place. Recovery then finishes it: the turn from
// before the pause is published once and the paused entry never is.
func TestAPausedStopThatFailsAfterTheMaskIsFinishedByRecovery(t *testing.T) {
	projectRoot, sourceFile, rawPath, inst := pausedCodexRecording(t)
	require.NoError(t, runAgentSessionPause(inst, nil))
	state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	// an entry the cache holds from while the recording was paused (a manual
	// one, stamped before the unread turn, as a native capture could not leave)
	require.NoError(t, appendRedactedEntries(rawPath, []session.Entry{{Type: session.EntryTypeUser, Content: "PAUSED ENTRY", Timestamp: state.StartedAt}}))
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) { s.EntryCount++ }))
	replaceCodexSession(t, sourceFile)
	original := writeSessionHold
	writeSessionHold = func(string, session.HoldReason, string) error { return errors.New("disk full") }
	t.Cleanup(func() { writeSessionHold = original })

	err = runAgentSessionStop(inst)

	require.ErrorContains(t, err, "hold session on this machine")
	require.ErrorContains(t, err, "recovery will finish it")
	require.NoFileExists(t, rawPath+".publication", "the staged mask is gone")
	require.Contains(t, rawContents(t, rawPath), "PAUSED ENTRY", "the cache is unmasked, as the checkpoint counts it")
	kept, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.NotNil(t, kept)
	require.NotNil(t, kept.StoppedAt, "the stop is durable")
	require.True(t, kept.FinalDrainPending, "its tail is owed to recovery")
	require.Len(t, rawContents(t, rawPath), kept.EntryCount, "the cache is consistent with its checkpoint")
	require.True(t, session.HasExplicitStop(projectRoot, inst.AgentID), "the stop marker stays")

	recoverySweep(t, inst, state.SessionPath)

	contents := rawContents(t, rawPath)
	require.Equal(t, []string{"captured turn", "pre-pause turn"}, contents, "the turn from before the pause once, the paused entry never")
	require.False(t, session.IsRecordingForAgent(projectRoot, inst.AgentID), "recovery finished it")
}

// A stop whose final drain stays deferred does not give capture back: the
// hook is refused, the stop marker stays, and what the agent writes afterwards
// is not captured. Recovery finishes the stop up to where it was taken.
func TestAnUnpausedStopWhoseDrainStaysDeferredCapturesNothingMore(t *testing.T) {
	projectRoot, sourceFile, rawPath, inst := pausedCodexRecording(t)
	state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.NoError(t, os.Rename(sourceFile, sourceFile+".unavailable")) // the transcript cannot be read

	err = runAgentSessionStop(inst)

	require.ErrorContains(t, err, "recording state preserved")
	require.True(t, session.HasExplicitStop(projectRoot, inst.AgentID))
	kept, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.NotNil(t, kept.StoppedAt)
	require.True(t, kept.FinalDrainPending)

	// the agent goes on writing; nothing after the stop is captured
	require.NoError(t, os.Rename(sourceFile+".unavailable", sourceFile))
	appendCodexAt(t, sourceFile, "user", "after the stop", time.Now().Add(time.Hour))
	capture, err := session.CaptureHookEntries(t.Context(), projectRoot, inst.AgentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
	require.NoError(t, err)
	require.Equal(t, session.HookStatusNotCapturing, capture.Status)
	require.Equal(t, []string{"captured turn"}, rawContents(t, rawPath))

	recoverySweep(t, inst, state.SessionPath)

	require.Equal(t, []string{"captured turn", "pre-pause turn"}, rawContents(t, rawPath), "up to the stop, not past it")
}

// `session resume` on a stopped recording does not pretend capture is back; a
// new `session start` records a new conversation beside the one recovery still
// owes.
func TestResumeAfterAFailedStopRefusesAndStartRecordsAgain(t *testing.T) {
	projectRoot, sourceFile, _, inst := pausedCodexRecording(t)
	old, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.NoError(t, os.Rename(sourceFile, sourceFile+".unavailable"))
	require.Error(t, runAgentSessionStop(inst))

	err = runAgentSessionResume(inst, nil)
	require.EqualError(t, err, "This recording was stopped and will be finished by recovery. Run `ox agent "+inst.AgentID+" session start` to record again.")

	require.NoError(t, os.Rename(sourceFile+".unavailable", sourceFile))
	captureStdoutForPlanCLI(t, func() { require.NoError(t, runAgentSessionStart(inst, nil)) })
	fresh, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.NotEqual(t, old.SessionID, fresh.SessionID, "a new recording")
	require.Nil(t, fresh.StoppedAt)
	require.False(t, session.HasExplicitStop(projectRoot, inst.AgentID), "an explicit start re-enables recording")
}

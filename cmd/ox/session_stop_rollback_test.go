//go:build !short

package main

import (
	"encoding/json"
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
	require.False(t, session.HasExplicitStop(projectRoot, inst.AgentID) && session.IsRecordingForAgent(projectRoot, inst.AgentID), "finalized")
}

// A stop that fails leaves capture as it was: the marker it wrote is removed,
// so a resume followed by a hook capture records the new turn, where before the
// marker made the capture skip it while the resume reported success.
func TestAFailedSessionStopDoesNotDisableLaterCapture(t *testing.T) {
	projectRoot, sourceFile, rawPath, inst := pausedCodexRecording(t)
	require.NoError(t, runAgentSessionPause(inst, nil))
	require.NoError(t, os.Rename(sourceFile, sourceFile+".unavailable")) // an unreadable transcript

	err := runAgentSessionStop(inst)
	require.Error(t, err)
	require.Contains(t, err.Error(), "recording state preserved")
	require.False(t, session.HasExplicitStop(projectRoot, inst.AgentID), "the stop's marker is taken back")

	require.NoError(t, os.Rename(sourceFile+".unavailable", sourceFile))
	require.NoError(t, runAgentSessionResume(inst, nil))
	appendCodexAt(t, sourceFile, "user", "after the resume", time.Now().Add(time.Hour))
	state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	capture, err := session.CaptureHookEntries(t.Context(), projectRoot, inst.AgentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
	require.NoError(t, err)
	require.Equal(t, session.HookStatusOK, capture.Status)
	require.Contains(t, string(mustRead(t, rawPath)), "after the resume")
}

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCurrentSessionAgentWithClaudeRuntime(t *testing.T) {
	isolateAgentDetection(t)
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "cli")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "parent-claude-session")
	t.Setenv("PATH", t.TempDir()) // no ps: exercise the fallback without a known ancestor
	for _, tc := range []struct {
		host, marker, value, want string
	}{
		{"antigravity", "ANTIGRAVITY_AGENT", "1", "antigravity"},
		{"agy", "ANTIGRAVITY_CONVERSATION_ID", "conversation", "antigravity"},
		{"pi", "PI_CODING_AGENT", "true", "pi"},
		{"codex", "CODEX_THREAD_ID", "thread", "codex"},
		// A bare Amp prime inherits AGENT_ENV from Claude's environment file.
		{"claude", "AMP_THREAD_URL", "https://ampcode.com/threads/T-child", "amp"},
		// #527: a shared instruction file can hardcode AGENT_ENV.
		{"pi", "", "", "claude-code"},
		{"antigravity", "", "", "claude-code"},
	} {
		t.Run(tc.host+"/"+tc.want, func(t *testing.T) {
			t.Setenv("AGENT_ENV", tc.host)
			if tc.marker != "" {
				t.Setenv(tc.marker, tc.value)
			}
			agent := currentSessionAgent()
			require.NotNil(t, agent)
			assert.Equal(t, tc.want, adapters.CanonicalAdapterName(string(agent.Type())))
		})
	}
}

// Either process can inherit both the parent's AGENT_ENV and its runtime markers.
func TestCurrentSessionAgentNestedClaude(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses ps to identify the calling process")
	}
	isolateAgentDetection(t)
	t.Setenv("CLAUDECODE", "1")
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		host, marker, process, want string
	}{
		{"pi", "PI_CODING_AGENT", "claude", "claude-code"},
		{"pi", "PI_CODING_AGENT", "pi", "pi"},
		{"antigravity", "ANTIGRAVITY_AGENT", "claude", "claude-code"},
		{"antigravity", "ANTIGRAVITY_AGENT", "agy", "antigravity"},
	} {
		t.Run(tc.host+"/"+tc.process, func(t *testing.T) {
			t.Setenv("AGENT_ENV", tc.host)
			t.Setenv(tc.marker, "1")
			require.NoError(t, fakecli.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\necho "+tc.process+"\n"), 0o755))
			agent := currentSessionAgent()
			require.NotNil(t, agent)
			assert.Equal(t, tc.want, adapters.CanonicalAdapterName(string(agent.Type())))
		})
	}
}

// TestRunAgentDispatcher_ResolvesNativeSessionMarkerWithoutEnv exercises the
// production shorthand boundary rather than calling the resolver directly.
// Codex and other non-Claude hosts cannot export SAGEOX_AGENT_ID into their
// parent process, so `ox agent session pause` must recover the primed identity
// from the native-session marker and actually dispatch the requested command.
func TestRunAgentDispatcher_ResolvesNativeSessionMarkerWithoutEnv(t *testing.T) {
	projectRoot := pauseResumeProject(t)
	isolateSessionMarkerDir(t)

	const (
		agentID         = "OxBare"
		nativeSessionID = "codex-native-session-bare-command"
	)
	registerTestInstance(t, projectRoot, agentID)
	_, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID:     agentID,
		AdapterName: "codex",
		Username:    "testuser",
	})
	require.NoError(t, err)
	require.NoError(t, WriteSessionMarker(&SessionMarker{
		AgentID:        agentID,
		AgentSessionID: nativeSessionID,
		PrimedAt:       time.Now(),
	}))

	// Clear competing agent runtime signals FIRST: running the suite inside
	// another coding agent otherwise leaves two agents claiming the process and
	// detection becomes a coin flip.
	isolateAgentDetection(t)
	t.Setenv("SAGEOX_AGENT_ID", "")
	t.Setenv("AGENT_ENV", "codex")
	t.Setenv("CODEX_THREAD_ID", nativeSessionID)

	cmd := &cobra.Command{}
	require.NoError(t, runAgentDispatcher(cmd, []string{"session", "pause"}))

	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.NotNil(t, state.SuspendedAt, "bare session command must dispatch to the marker's AI coworker")
}

// TestFindUnambiguousSessionMarkerByPID_DoesNotGuessAmongAgentIDs pins the
// safety boundary used for agents whose native runtime exposes no session ID.
// Reusing a process across clear/resume boundaries can leave more than one live
// marker; selecting whichever filename sorts first would operate on an
// unrelated session.
func TestFindUnambiguousSessionMarkerByPID_DoesNotGuessAmongAgentIDs(t *testing.T) {
	isolateSessionMarkerDir(t)
	pid := os.Getpid()
	for i, marker := range []*SessionMarker{
		{AgentID: "OxOne1", AgentSessionID: "one", ParentPID: pid},
		{AgentID: "OxTwo2", AgentSessionID: "two", ParentPID: pid},
	} {
		marker.PrimedAt = time.Now().Add(time.Duration(i) * time.Second)
		require.NoError(t, WriteSessionMarker(marker))
	}

	assert.Nil(t, FindUnambiguousSessionMarkerByPID(pid))
}

func TestRunSessionScore_UsesNativeSessionMarker(t *testing.T) {
	isolateSessionMarkerDir(t)
	isolateAgentDetection(t)
	t.Setenv("SAGEOX_AGENT_ID", "")
	t.Setenv("AGENT_ENV", "codex")
	t.Setenv("CODEX_THREAD_ID", "codex-native-session-score")
	require.NoError(t, WriteSessionMarker(&SessionMarker{
		AgentID:        "OxScor",
		AgentSessionID: "codex-native-session-score",
		PrimedAt:       time.Now(),
	}))

	require.NoError(t, runSessionScore(&cobra.Command{}, nil))
}

func TestRunSessionScore_PreservesExplicitCursorIdentity(t *testing.T) {
	isolateSessionMarkerDir(t)
	isolateAgentDetection(t)
	t.Setenv("SAGEOX_AGENT_ID", "OxScor")
	t.Setenv("AGENT_ENV", "cursor")

	require.NoError(t, runSessionScore(&cobra.Command{}, nil))
}

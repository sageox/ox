package prime

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/agentx"
	_ "github.com/sageox/agentx/setup"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Amp on a laptop exports AGENT=amp and AI_AGENT=amp to its shell, but none of
// the variables agentx looks for (seen on Amp 0.0.1793592041), so `ox agent prime` refused to run there.
func TestAmpLaptopShellIsDetected(t *testing.T) {
	laptop := func(extra map[string]string) map[string]string {
		env := map[string]string{"AGENT": "amp", "AI_AGENT": "amp"}
		for k, v := range extra {
			env[k] = v
		}
		return env
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want agentx.AgentType
	}{
		{"amp's own shell", laptop(nil), agentx.AgentTypeAmp},
		{"AGENT alone", map[string]string{"AGENT": "amp"}, agentx.AgentTypeAmp},
		{"an orb", map[string]string{"AMP_ORB": "1"}, agentx.AgentTypeAmp},
		// every agent started from Amp's shell inherits AGENT=amp
		{"Claude Code run from Amp", laptop(map[string]string{"CLAUDECODE": "1", "AI_AGENT": "claude-code_agent"}), agentx.AgentTypeClaudeCode},
		{"Goose run from Amp", laptop(map[string]string{"GOOSE": "1"}), agentx.AgentTypeGoose},
		{"an explicit AGENT_ENV", laptop(map[string]string{"AGENT_ENV": "codex"}), agentx.AgentTypeCodex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := agentx.NewMockEnvironment(tc.env)
			env.ExistingDirs = map[string]bool{".codex": true} // a folder hint must not win
			agent, err := agentx.NewDetectorWithEnv(env).Detect(context.Background())
			require.NoError(t, err)
			require.NotNil(t, agent)
			assert.Equal(t, tc.want, agent.Type())
		})
	}
}

func TestAmpAgentKeepsUpstreamBehavior(t *testing.T) {
	agent, ok := agentx.DefaultRegistry.Get(agentx.AgentTypeAmp)
	require.True(t, ok)
	assert.Equal(t, agentx.AgentTypeAmp, agentx.ResolveAgentENV("amp"))
	assert.NotEmpty(t, agentx.BuildEventPhaseMap()["amp"], "Amp's hook events stay mapped")
	env := agentx.NewMockEnvironment(map[string]string{"AMP_THREAD_URL": "https://ampcode.com/threads/T-1"})
	assert.Equal(t, "https://ampcode.com/threads/T-1", agent.SessionID(env))
}

// Under `amp -x` the shell names no thread, so the thread is the one whose sidecar
// shows a running `ox agent` command from this folder.
func TestAmpSessionIDFromTheRunningCommand(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	now := time.Now()
	call := func(id, command, workdir string, at time.Time) map[string]any {
		input, _ := json.Marshal(map[string]string{"command": command, "workdir": workdir})
		return map[string]any{"type": "tool_use", "tool_name": "shell_command", "tool_input": string(input), "call_id": id, "timestamp": at.UTC().Format(time.RFC3339Nano)}
	}
	result := func(id string) map[string]any {
		return map[string]any{"type": "tool_result", "call_id": id, "timestamp": now.UTC().Format(time.RFC3339Nano)}
	}
	running := call("TU-1", "ox agent prime", cwd, now)
	noWorkdir := func(workspace string) map[string]any {
		c := call("TU-1", "ox agent prime", "", now)
		c["cwd"] = workspace
		return c
	}
	const url = "https://ampcode.com/threads/T-1"

	for _, tc := range []struct {
		name    string
		threads map[string][]map[string]any
		env     map[string]string
		want    string
	}{
		{"the one running it", map[string][]map[string]any{"T-1": {running}, "T-2": {call("TU-2", "go test ./...", cwd, now)}}, nil, url},
		{"named by an interactive session", map[string][]map[string]any{"T-2": {running}}, map[string]string{"AMP_CURRENT_THREAD_ID": "T-1"}, url},
		{"named by something that is no thread id", nil, map[string]string{"AMP_CURRENT_THREAD_ID": "../T-1"}, ""},
		{"a command that chains ox", map[string][]map[string]any{"T-1": {call("TU-1", "git status && ox agent session stop", cwd, now)}}, nil, url},
		{"no workdir, in the workspace", map[string][]map[string]any{"T-1": {noWorkdir(cwd)}}, nil, url},
		{"no workdir, in another workspace", map[string][]map[string]any{"T-1": {noWorkdir(filepath.Join(cwd, "other"))}}, nil, ""},
		{"no workdir and no workspace", map[string][]map[string]any{"T-1": {noWorkdir("")}}, nil, ""},
		{"another Amp server", map[string][]map[string]any{"T-1": {running}}, map[string]string{"AMP_URL": "https://amp.test/"}, "https://amp.test/threads/T-1"},
		{"finished", map[string][]map[string]any{"T-1": {running, result("TU-1")}}, nil, ""},
		{"finished, then another tool runs", map[string][]map[string]any{"T-1": {running, result("TU-1"), call("TU-3", "ls", cwd, now)}}, nil, ""},
		{"two threads run it here", map[string][]map[string]any{"T-1": {running}, "T-2": {running}}, nil, ""},
		{"it runs in another folder", map[string][]map[string]any{"T-1": {call("TU-1", "ox agent prime", filepath.Join(cwd, "other"), now)}}, nil, ""},
		{"left behind by a killed Amp", map[string][]map[string]any{"T-1": {call("TU-1", "ox agent prime", cwd, now.Add(-time.Hour))}}, nil, ""},
		{"a prompt that mentions it", map[string][]map[string]any{"T-1": {{"type": "user", "content": "run ox agent prime"}}}, nil, ""},
		{"not Amp's shell", map[string][]map[string]any{"T-1": {running}}, map[string]string{"AGENT": ""}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := agentx.NewMockEnvironment(map[string]string{"AGENT": "amp"})
			for k, v := range tc.env {
				env.EnvVars[k] = v
			}
			env.Home = t.TempDir()
			dir := filepath.Join(env.Home, ".cache", "amp", "ox-sessions")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			for id, lines := range tc.threads {
				var data []byte
				for _, l := range lines {
					line, err := json.Marshal(l)
					require.NoError(t, err)
					data = append(append(data, line...), '\n')
				}
				require.NoError(t, os.WriteFile(filepath.Join(dir, id+".jsonl"), data, 0o600))
			}
			agent, ok := agentx.DefaultRegistry.Get(agentx.AgentTypeAmp)
			require.True(t, ok)
			assert.Equal(t, tc.want, agent.SessionID(env))
		})
	}
}

// Without a sidecar that can be read, no thread is named: a guess could record
// one person's thread as another's.
func TestAmpSessionIDWithoutAUsableSidecar(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	input, err := json.Marshal(map[string]string{"command": "ox agent prime", "workdir": cwd})
	require.NoError(t, err)
	running, err := json.Marshal(map[string]any{"type": "tool_use", "tool_input": string(input), "call_id": "TU-1", "timestamp": time.Now().UTC().Format(time.RFC3339Nano)})
	require.NoError(t, err)
	running = append(running, '\n')
	sidecars := func(home string) string { return filepath.Join(home, ".cache", "amp", "ox-sessions") }

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, env *agentx.MockEnvironment)
		want  string
	}{
		{"no home folder", func(_ *testing.T, env *agentx.MockEnvironment) { env.Home = "" }, ""},
		{"no sidecar folder", func(*testing.T, *agentx.MockEnvironment) {}, ""},
		{"a sidecar untouched for an hour", func(t *testing.T, env *agentx.MockEnvironment) {
			path := filepath.Join(sidecars(env.Home), "T-1.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, running, 0o600))
			old := time.Now().Add(-time.Hour)
			require.NoError(t, os.Chtimes(path, old, old))
		}, ""},
		{"a sidecar that vanished", func(t *testing.T, env *agentx.MockEnvironment) {
			require.NoError(t, os.MkdirAll(sidecars(env.Home), 0o755))
			require.NoError(t, os.Symlink(filepath.Join(cwd, "gone"), filepath.Join(sidecars(env.Home), "T-1.jsonl")))
		}, ""},
		{"a long thread, beside other files", func(t *testing.T, env *agentx.MockEnvironment) {
			dir := sidecars(env.Home)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			// the bounded read starts inside this line
			long := append(bytes.Repeat([]byte("x"), 2*ampSidecarTailBytes), '\n')
			require.NoError(t, os.WriteFile(filepath.Join(dir, "T-1.jsonl"), append(long, running...), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "T-1.prompt-offset"), []byte("0"), 0o600))
		}, "https://ampcode.com/threads/T-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := agentx.NewMockEnvironment(map[string]string{"AGENT": "amp"})
			env.Home = t.TempDir()
			tc.setup(t, env)
			agent, ok := agentx.DefaultRegistry.Get(agentx.AgentTypeAmp)
			require.True(t, ok)
			assert.Equal(t, tc.want, agent.SessionID(env))
		})
	}
}

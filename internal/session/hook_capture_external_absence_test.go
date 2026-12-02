package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/require"
)

// buildCodexAdapterBinary compiles the real codex adapter, so the hook sees
// the answer the way it does in use: after it crossed a process boundary,
// where an error is only text.
func buildCodexAdapterBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "ox-adapter-codex")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", bin, "github.com/sageox/ox/cmd/ox-adapter-codex").CombinedOutput()
	require.NoError(t, err, "build ox-adapter-codex: %s", out)
	return bin
}

// A Codex conversation that exits before writing a native session file has
// nothing to read: the hook must count that drain finished, or the recording
// stays pending forever. A lookup that could not search must not count it
// finished, or the stop finalizes without the transcript it could not read.
func TestHookCaptureOfACodexRecordingTellsNoSessionFromAFailedLookup(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the codex adapter binary")
	}
	if runtime.GOOS == "windows" {
		// os.UserHomeDir reads USERPROFILE there, and the adapter's sanitized
		// environment carries HOME only, so the child cannot see the fixture
		t.Skip("the adapter subprocess cannot resolve an isolated home on Windows")
	}
	codex, err := adapters.NewExternalAdapter(buildCodexAdapterBinary(t))
	require.NoError(t, err)
	// the registry is process-wide: a codex adapter found by discovery earlier
	// would answer in place of the binary under test
	adapters.Unregister(codex.Name())
	adapters.Register(codex)
	t.Cleanup(func() { adapters.Unregister(codex.Name()) })

	const agentID = "OxCodexAbsent"
	const nativeID = "019d2c0d-ac3c-7b72-bb1d-0f246ad1f0d0"
	for _, tc := range []struct {
		name    string
		arrange func(t *testing.T, sessions string)
		status  string
		drained bool
	}{
		{
			name: "no native session file",
			arrange: func(t *testing.T, sessions string) {
				other := filepath.Join(sessions, "2026", "04", "02", "rollout-other.jsonl")
				require.NoError(t, os.MkdirAll(filepath.Dir(other), 0o755))
				require.NoError(t, os.WriteFile(other, []byte(`{"type":"session_meta","payload":{"id":"other-id","cwd":"/elsewhere"}}`+"\n"), 0o600))
			},
			status:  "session-file-not-found",
			drained: true,
		},
		{
			name: "a lookup that failed",
			arrange: func(t *testing.T, sessions string) {
				// a file where the sessions directory belongs: the search cannot run
				require.NoError(t, os.MkdirAll(filepath.Dir(sessions), 0o755))
				require.NoError(t, os.WriteFile(sessions, nil, 0o600))
			},
			status:  HookStatusDiscoveryFailed,
			drained: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectRoot := t.TempDir()
			home := t.TempDir()
			t.Setenv("OX_XDG_ENABLE", "1")
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			got, err := os.UserHomeDir()
			require.NoError(t, err)
			require.Equal(t, home, got, "home not isolated")
			require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, ".sageox"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(projectRoot, ".sageox", "config.json"),
				[]byte(`{"config_version":"2","repo_id":"repo_codex_absent"}`), 0o644))

			state, err := StartRecording(projectRoot, StartRecordingOptions{
				AgentID: agentID, AdapterName: codex.Name(), AgentSessionID: nativeID,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = ClearRecordingStateForAgent(projectRoot, agentID) })
			require.Empty(t, state.SessionFile, "the recording must start with no native file bound")
			require.NoError(t, os.WriteFile(filepath.Join(state.SessionPath, "raw.jsonl"),
				[]byte(`{"type":"header","metadata":{"agent_id":"`+agentID+`"}}`+"\n"), 0o600))
			tc.arrange(t, filepath.Join(home, ".codex", "sessions"))

			capture, err := CaptureHookEntries(t.Context(), projectRoot, agentID, state.SessionPath, state.SessionID, HookCaptureOptions{})
			require.NoError(t, err)
			require.Equal(t, tc.status, capture.Status)
			require.Equal(t, tc.drained, capture.Drained())
		})
	}
}

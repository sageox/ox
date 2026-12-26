package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
	"github.com/stretchr/testify/require"
)

// TestOxBridgePlugin_BunTests runs the ox-bridge plugin's own tests
// (plugin/ox-bridge.test.ts) under Bun, the runtime Amp loads plugins with.
// They cover the orb session end (sageox/ox#1314). Skips when no working
// bun is on PATH.
func TestOxBridgePlugin_BunTests(t *testing.T) {
	if testing.Short() {
		t.Skip("short: runs bun")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not on PATH")
	}
	if err := exec.Command(bun, "--version").Run(); err != nil {
		t.Skipf("bun on PATH does not run: %v", err)
	}

	cmd := exec.Command(bun, "test")
	cmd.Dir = "plugin"
	// the plugin writes sidecars under HOME, and the tests decide AMP_ORB themselves
	home := t.TempDir()
	cmd.Env = append(os.Environ(), "HOME="+home, "AMP_ORB=") // safe: runs bun, not ox; HOME is overridden

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "bun test failed:\n%s", out)

	// Read the actual bridge-produced sidecar through the daemon's one-shot
	// protocol. Dropping capture_from at either boundary would expose paused
	// work despite the canonical writer's deferred-window check.
	path := filepath.Join(home, ".cache", "amp", "ox-sessions", "T-capture-server.jsonl")
	// Use the same compiled consumer revision the real adapter child receives.
	t.Setenv("OX_PROTOCOL_DATE", adapterprotocol.ProtocolDate)
	var wire bytes.Buffer
	require.NoError(t, adapterruntime.RunWithArgs(newConfig(), []string{"read-from-offset", "--session-file", path, "--offset", "0"}, nil, &wire))
	var result adapterprotocol.ReadFromOffsetResult
	decoder := json.NewDecoder(&wire)
	decoder.DisallowUnknownFields()
	require.NoError(t, decoder.Decode(&result))
	require.Len(t, result.Entries, 6)
	require.Nil(t, result.Entries[0].CaptureFrom)
	for _, entry := range result.Entries[1:] {
		require.NotNil(t, entry.CaptureFrom)
		require.Zero(t, *entry.CaptureFrom)
		require.NotNil(t, entry.Start)
		require.Greater(t, entry.End, *entry.Start)
	}
	require.Equal(t, "remote_job", result.Entries[2].ToolName)
	require.Equal(t, "remote-1", result.Entries[2].CallID)
	require.Equal(t, "remote-1", result.Entries[3].CallID)
	require.Equal(t, "Job ready", result.Entries[3].ToolOutput)
}

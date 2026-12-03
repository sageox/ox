//go:build !short

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `ox init` with Codex selected must leave the command rules next to the hooks,
// reported so that init stages them with the rest of the integration.
// Failure prevented: Codex's sandbox blocks ox's state writes, so recording
// succeeds or fails per run and nothing tells the coworker why. The real
// adapter binary does the writing, so a fake adapter would prove nothing.
func TestInstallAgentHooks_CodexGetsTheSandboxRulesFromTheRealAdapter(t *testing.T) {
	adapterBin := buildCodexCaptureAdapter(t)

	repoRoot := t.TempDir()
	gitInit := exec.Command("git", "init")
	gitInit.Dir = repoRoot
	require.NoError(t, gitInit.Run())
	t.Chdir(repoRoot)
	t.Setenv("HOME", t.TempDir())

	// OX_ADAPTER_PATH takes a directory of ox-adapter-* binaries
	adapterDir := t.TempDir()
	require.NoError(t, os.Rename(adapterBin, filepath.Join(adapterDir, "ox-adapter-codex")))
	t.Setenv("OX_ADAPTER_PATH", adapterDir)
	adapters.Unregister("codex")
	t.Cleanup(func() { adapters.Unregister("codex") })

	installed := installAgentHooks(repoRoot, true, map[string]bool{"codex": true})

	rules := filepath.Join(repoRoot, ".codex", "rules", "sageox.rules")
	assert.FileExists(t, rules)
	assert.Contains(t, installed, rules, "init stages what the adapter reports")
	assert.FileExists(t, filepath.Join(repoRoot, ".codex", "hooks.json"))
	data, err := os.ReadFile(rules)
	require.NoError(t, err)
	assert.Contains(t, string(data), `pattern = ["ox", "agent", "prime"]`)
}

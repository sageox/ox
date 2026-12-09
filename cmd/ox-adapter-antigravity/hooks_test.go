package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHooksLifecycle_ProjectScope(t *testing.T) {
	repo := t.TempDir()
	hooksPath := filepath.Join(repo, ".agents", "hooks.json")

	// Pre-populate a user-owned hook group to verify it is preserved.
	require.NoError(t, os.MkdirAll(filepath.Dir(hooksPath), 0o755))
	existing := `{"custom-lint":{"Stop":[{"type":"command","command":"./lint.sh"}]}}`
	require.NoError(t, os.WriteFile(hooksPath, []byte(existing), 0o600))

	// Initially not installed.
	chk, err := handleCheckHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)
	assert.False(t, chk.Installed)
	assert.False(t, chk.HasOwnedHooks)

	// Install.
	inst, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)
	assert.True(t, inst.Installed)
	assert.Equal(t, []string{hooksPath}, inst.FilesWritten)
	assert.Equal(t, agyHookEvents, inst.Hooks)

	// Verify exact Antigravity schema on disk, with unescaped shell redirects.
	data, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	assert.NotContains(t, string(data), `\u003e`, "shell commands must not be HTML-escaped")
	assert.NotContains(t, string(data), `\u0026`, "shell commands must not be HTML-escaped")
	assert.Contains(t, string(data), ">/dev/null 2>&1")
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))

	assert.Contains(t, doc, "custom-lint", "existing user hooks must be preserved")
	sageox, ok := doc[sageoxHookKey].(map[string]any)
	require.True(t, ok)

	// Flat arrays for SessionStart, PreInvocation, Stop.
	for _, ev := range []string{"SessionStart", "PreInvocation", "Stop"} {
		arr, ok := sageox[ev].([]any)
		require.True(t, ok, "event %s must be a flat array", ev)
		require.Len(t, arr, 1)
		h := arr[0].(map[string]any)
		assert.Equal(t, "command", h["type"])
		assert.Contains(t, h["command"], "AGENT_ENV=antigravity ox agent hook "+ev)
	}

	// Grouped array with matcher for PostToolUse.
	ptu, ok := sageox["PostToolUse"].([]any)
	require.True(t, ok)
	require.Len(t, ptu, 1)
	group := ptu[0].(map[string]any)
	assert.Equal(t, "*", group["matcher"])
	innerHooks := group["hooks"].([]any)
	require.Len(t, innerHooks, 1)
	assert.Contains(t, innerHooks[0].(map[string]any)["command"], "AGENT_ENV=antigravity ox agent hook PostToolUse")

	// Check reports installed.
	chk, err = handleCheckHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)
	assert.True(t, chk.Installed)
	assert.True(t, chk.HasOwnedHooks)

	// Idempotent second install.
	_, err = handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)

	// Uninstall removes only "sageox" and preserves "custom-lint".
	uninst, err := handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)
	assert.True(t, uninst.Uninstalled)
	assert.Equal(t, []string{hooksPath}, uninst.FilesModified)

	data, err = os.ReadFile(hooksPath)
	require.NoError(t, err)
	doc = nil
	require.NoError(t, json.Unmarshal(data, &doc))
	assert.Contains(t, doc, "custom-lint")
	assert.NotContains(t, doc, sageoxHookKey)
}

func TestHooksLifecycle_RemovesEmptyFileOnUninstall(t *testing.T) {
	repo := t.TempDir()
	hooksPath := filepath.Join(repo, ".agents", "hooks.json")

	_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)

	_, err = handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)

	_, err = os.Stat(hooksPath)
	assert.True(t, os.IsNotExist(err), "empty hooks.json should be removed when no other hooks remain")
}

func TestHooksLifecycle_UserScope(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	inst, err := handleInstallHooks(adapterprotocol.HookParams{Scope: "user"})
	require.NoError(t, err)
	wantPath := filepath.Join(home, ".gemini", "config", "hooks.json")
	assert.Equal(t, []string{wantPath}, inst.FilesWritten)

	chk, err := handleCheckHooks(adapterprotocol.HookParams{Scope: "user"})
	require.NoError(t, err)
	assert.True(t, chk.Installed)

	uninst, err := handleUninstallHooks(adapterprotocol.HookParams{Scope: "user"})
	require.NoError(t, err)
	assert.True(t, uninst.Uninstalled)
	assert.Equal(t, []string{wantPath}, uninst.FilesModified)
}

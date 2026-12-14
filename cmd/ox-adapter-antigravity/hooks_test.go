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
	t.Setenv("USERPROFILE", home)

	gotHome, err := os.UserHomeDir()
	require.NoError(t, err)
	if gotHome != home {
		t.Skipf("os.UserHomeDir() returned %q instead of isolated %q", gotHome, home)
	}

	inst, err := handleInstallHooks(adapterprotocol.HookParams{Scope: "user"})
	require.NoError(t, err)
	wantPath := filepath.Join(home, ".gemini", "config", "hooks.json")
	require.Equal(t, []string{wantPath}, inst.FilesWritten)

	chk, err := handleCheckHooks(adapterprotocol.HookParams{Scope: "user"})
	require.NoError(t, err)
	assert.True(t, chk.Installed)

	uninst, err := handleUninstallHooks(adapterprotocol.HookParams{Scope: "user"})
	require.NoError(t, err)
	assert.True(t, uninst.Uninstalled)
	assert.Equal(t, []string{wantPath}, uninst.FilesModified)
}

func TestHooksProjectScope_RejectsSymlinks(t *testing.T) {
	outside := t.TempDir()
	target := filepath.Join(outside, "user-hooks.json")
	orig := `{"user-group":{"Stop":[]}}`
	require.NoError(t, os.WriteFile(target, []byte(orig), 0o600))

	t.Run("symlinked hooks.json file", func(t *testing.T) {
		repo := t.TempDir()
		agentsDir := filepath.Join(repo, ".agents")
		require.NoError(t, os.MkdirAll(agentsDir, 0o755))
		require.NoError(t, os.Symlink(target, filepath.Join(agentsDir, "hooks.json")))

		_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
		require.Error(t, err)
		_, err = handleCheckHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
		require.Error(t, err)
		_, err = handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
		require.Error(t, err)

		got, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, orig, string(got), "target outside repo must remain untouched")
	})

	t.Run("symlinked .agents directory", func(t *testing.T) {
		repo := t.TempDir()
		require.NoError(t, os.Symlink(outside, filepath.Join(repo, ".agents")))

		_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
		require.Error(t, err)
	})
}

func TestCheckHooks_PropagatesInvalidJSONError(t *testing.T) {
	repo := t.TempDir()
	hooksPath := filepath.Join(repo, ".agents", "hooks.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(hooksPath), 0o755))
	require.NoError(t, os.WriteFile(hooksPath, []byte("{not valid json"), 0o600))

	_, err := handleCheckHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.Error(t, err)

	issues := diagnoseHooks(repo)
	require.NotEmpty(t, issues)
	assert.Equal(t, "antigravity:hooks-invalid", issues[0].Slug)
}

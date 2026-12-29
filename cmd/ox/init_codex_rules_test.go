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

// A fresh init must install the hooks without imposing a command policy.
func TestInstallAgentHooks_CodexLeavesCommandApprovalToCodex(t *testing.T) {
	if testing.Short() {
		t.Skip("short: builds and invokes the real Codex adapter")
	}

	repoRoot := t.TempDir()
	gitInit := exec.Command("git", "init")
	gitInit.Dir = repoRoot
	require.NoError(t, gitInit.Run())
	t.Chdir(repoRoot)
	t.Setenv("HOME", t.TempDir())

	// OX_ADAPTER_PATH takes a directory of ox-adapter-* binaries
	t.Setenv("OX_ADAPTER_PATH", cachedAdapterDir(t, "codex"))
	adapters.Unregister("codex")
	t.Cleanup(func() { adapters.Unregister("codex") })

	installed, _ := installAgentHooks(repoRoot, true, map[string]bool{"codex": true})

	rules := filepath.Join(repoRoot, ".codex", "rules", "sageox.rules")
	assert.NoFileExists(t, rules)
	assert.NotContains(t, installed, rules)
	hooks := filepath.Join(repoRoot, ".codex", "hooks.json")
	assert.FileExists(t, hooks)
	assert.Contains(t, installed, hooks)
}

// A linked checkout needs its own .codex layer to load main's hooks. A user
// install works without that layer and must not prompt for a second copy.
func TestIntegrateCodex_WorktreeAndUserHooks(t *testing.T) {
	if testing.Short() {
		t.Skip("short: builds and invokes the real Codex adapter")
	}
	t.Setenv("OX_ADAPTER_PATH", cachedAdapterDir(t, "codex"))
	adapters.Unregister("codex")
	t.Cleanup(func() { adapters.Unregister("codex") })
	mainRoot, worktree := newWorktreeRepo(t)
	t.Setenv("HOME", t.TempDir())
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	require.NoError(t, os.Mkdir(filepath.Join(home, "sessions"), 0o755))
	t.Chdir(worktree)
	require.NoError(t, InstallProjectClaudeHooks(worktree))
	interactive := func() string {
		t.Helper()
		var out string
		var err error
		withStdin(t, "", func() {
			out = captureStdoutForPlanCLI(t, func() { err = runIntegrateInteractive() })
		})
		require.NoError(t, err)
		return out
	}
	var out string
	warning := captureStderr(t, func() { out = interactive() })
	assert.NotContains(t, out, "[ ] OpenAI Codex CLI")
	assert.Contains(t, warning, "ox integrate install --codex in the main checkout")
	assert.Contains(t, warning, "this worktree has a .codex directory")
	assert.Contains(t, warning, "ox integrate install --codex --user")
	assert.NoDirExists(t, ".codex")
	t.Chdir(mainRoot)
	require.NoError(t, installCodexHooks(false))
	t.Chdir(worktree)

	var err error
	list := func() string {
		t.Helper()
		out := captureStdoutForPlanCLI(t, func() { err = runIntegrateList(integrateListCmd, nil) })
		require.NoError(t, err)
		return out
	}
	out = list()
	assert.Contains(t, out, "worktree missing .codex")
	assert.NotContains(t, out, "check hook trust with ox doctor")
	require.NoError(t, os.Mkdir(".codex", 0o755))
	assert.Contains(t, list(), "(main checkout) — installed")

	// Either file can fail inspection independently of the other.
	userHooks := filepath.Join(home, "hooks.json")
	require.NoError(t, os.WriteFile(userHooks, []byte("{"), 0o600))
	out = list()
	assert.Contains(t, out, "(main checkout) — installed")
	assert.Contains(t, out, "cannot inspect user hooks")
	warning = captureStderr(t, func() { out = interactive() })
	assert.Contains(t, warning, "cannot inspect user hooks")
	assert.Contains(t, out, "[ ] OpenAI Codex CLI project skills")
	require.NoError(t, os.Remove(userHooks))
	require.NoError(t, os.Remove(".codex"))

	// A file where Codex expects a directory must not prompt a reinstall.
	require.NoError(t, os.WriteFile(".codex", nil, 0o600))
	assert.Contains(t, list(), "cannot inspect worktree .codex")
	warning = captureStderr(t, func() { out = interactive() })
	assert.Contains(t, warning, "cannot inspect worktree .codex")
	assert.NotContains(t, out, "[ ] OpenAI Codex CLI")
	require.NoError(t, os.Remove(".codex"))

	require.NoError(t, installCodexHooks(true))
	assert.Contains(t, list(), "(user) — installed")
	out = interactive()
	assert.Contains(t, out, "[ ] OpenAI Codex CLI project skills")
	assert.Contains(t, out, "/hooks")
	require.NoError(t, installAdapterInventory(worktree, "codex"))
	assert.Contains(t, interactive(), "All detected AI coworkers are already integrated")
	assert.NoDirExists(t, ".codex")

	t.Chdir(mainRoot)
	assert.Contains(t, list(), "(user and project) — installed")
	require.NoError(t, os.WriteFile(filepath.Join(".codex", "hooks.json"), []byte("{"), 0o600))
	out = list()
	assert.Contains(t, out, "(user) — installed")
	assert.Contains(t, out, "cannot inspect project hooks")
}

// The adapter's stderr is discarded on success. A failed rule refresh must
// reach the CLI even when hook installation succeeded and init can stage it.
func TestIntegrateCodex_ReportsRuleRefreshFailure(t *testing.T) {
	if testing.Short() {
		t.Skip("short: builds and invokes the real Codex adapter")
	}
	repo := setupUninstallAllTest(t, nil)
	t.Setenv("OX_ADAPTER_PATH", cachedAdapterDir(t, "codex"))
	adapters.Unregister("codex")
	t.Cleanup(func() { adapters.Unregister("codex") })
	rules := filepath.Join(repo, ".codex", "rules", "sageox.rules")
	require.NoError(t, os.MkdirAll(rules, 0o755)) // a directory where a file is expected
	require.ErrorContains(t, installCodexHooks(false), "sageox.rules")
	hooks := filepath.Join(repo, ".codex", "hooks.json")
	require.FileExists(t, hooks)
	require.NoError(t, os.Remove(hooks)) // exercise a fresh write through init too
	warning := captureStderr(t, func() {
		installed, _ := installAgentHooks(repo, true, map[string]bool{"codex": true})
		assert.Contains(t, installed, hooks)
		assert.NotContains(t, installed, rules)
	})
	assert.Contains(t, warning, "sageox.rules")

	// A hard error before migration must also surface through quiet init.
	require.NoError(t, os.Remove(hooks))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".codex", "config.toml"), []byte("[features\n"), 0o600))
	warning = captureStderr(t, func() {
		installAgentHooks(repo, true, map[string]bool{"codex": true})
	})
	assert.Contains(t, warning, "config.toml")
	assert.NoFileExists(t, hooks)
}

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/sageox/ox/internal/testguard"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Independent currentHash values from Codex CLI 0.177.4 app-server hooks/list
// against a fresh install. Never derive expected trust from the code under test.
func trustedFixture(path string) string {
	return fmt.Sprintf(`[hooks.state."%[1]s:session_start:0:0"]
trusted_hash = "sha256:d1eb6a7ef1e5c2679391592a4ac2541dad7e21baaf8fd880437d389ce649cc70"
[hooks.state."%[1]s:pre_tool_use:0:0"]
trusted_hash = "sha256:b185bb6b207eb1082b72f21ece0cad547c6f275195e373ec133e7b96f63dcd61"
[hooks.state."%[1]s:post_tool_use:0:0"]
trusted_hash = "sha256:71800ef9843301bb58f448963cd2b32b28aa52023ab61327da5b28855db76ef4"
[hooks.state."%[1]s:user_prompt_submit:0:0"]
trusted_hash = "sha256:6a30ba15f99ad660aa895f06cd6f5257fa01b666d14d7d05082216caec90d5e9"
[hooks.state."%[1]s:stop:0:0"]
trusted_hash = "sha256:0bf98ee65d4ec5e4df0312bb4f4627692d827b0bab964a73c95f5ee06cade491"
[hooks.state."%[1]s:session_end:0:0"]
trusted_hash = "sha256:c20affd2f7d5068d9c9a4bf3b0d3506c535eb176ff60a5386d8bf70ae1c6eaf1"
`, strings.ReplaceAll(filepath.Join(path, "hooks.json"), `\`, `\\`))
}

func TestDiagnoseHookReadiness(t *testing.T) {
	fakeCodexOnPath(t)
	repo := t.TempDir()
	installProject(t, repo)
	project := filepath.Join(repo, ".codex")
	trusted := trustedFixture(project) + fmt.Sprintf("[projects.%q]\ntrust_level = 'trusted'\n", repo)
	for _, tc := range []struct {
		name, userConfig, projectConfig, want string
	}{
		{"no user config", "", "", "No saved trust for SessionStart"},
		{"project cannot grant trust", "", trusted, "No saved trust for SessionStart"},
		{"approved", trusted, "", ""},
		{"project trust absent", trustedFixture(project), "", "trust this project"},
		{"changed", strings.Replace(trusted, "d1eb", "ffff", 1), "", "SessionStart changed"},
		{"disabled handler", strings.Replace(trusted, "[projects.", "enabled = false\n[projects.", 1), "", "SessionEnd disabled"},
		{"wrong file", trustedFixture(t.TempDir()), "", "No saved trust for"},
		{"disabled globally", "features.hooks = false\n" + trusted, "", "features.hooks = false"},
		{"disabled in project", trusted, "[features]\nhooks = false", "features.hooks = false"},
		{"disabled by legacy alias", trusted, "[features]\ncodex_hooks = false", "features.codex_hooks = false"},
		{"current key wins", trusted, "[features]\ncodex_hooks = false\nhooks = true", ""},
		{"project override", "features.hooks = false\n" + trusted, "features.hooks = true", ""},
		{"untrusted override ignored", "features.hooks = false\n" + trustedFixture(project), "features.hooks = true", "features.hooks = false"},
		{"invalid user config", "[broken", "", "Cannot verify"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CODEX_HOME", t.TempDir())
			userPath := resolveConfigPath(repo, "user")
			projectPath := resolveConfigPath(repo, "project")
			if tc.userConfig != "" {
				require.NoError(t, os.WriteFile(userPath, []byte(tc.userConfig), 0600))
			}
			require.NoError(t, os.WriteFile(projectPath, []byte(tc.projectConfig), 0600))
			check, err := handleCheckHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
			require.NoError(t, err)
			assert.True(t, check.Installed)
			result, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repo, Scope: "project"})
			require.NoError(t, err)
			if tc.userConfig == "" {
				assert.NoFileExists(t, userPath)
			} else {
				got, err := os.ReadFile(userPath)
				require.NoError(t, err)
				assert.Equal(t, tc.userConfig, string(got))
			}
			if tc.want == "" {
				assert.Empty(t, result.Issues)
				return
			}
			require.Len(t, result.Issues, 1)
			issue := result.Issues[0]
			assert.Equal(t, "warning", issue.Severity)
			assert.False(t, issue.FixSafe)
			assert.Empty(t, issue.FixArgv)
			assert.Empty(t, issue.Fix)
			for _, part := range []string{tc.want, "/hooks", "manage trust at launch", "new Codex session", "start time", "ox session status"} {
				assert.Contains(t, issue.Detail, part)
			}
		})
	}
}

// A desktop client may have no sessions yet and no CLI on PATH. A user install
// covers a project with a .codex directory and no project hooks.
func TestDiagnoseUserHooksInCustomHome(t *testing.T) {
	isolateHome(t)
	t.Setenv("PATH", t.TempDir())
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	repo := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".codex"), 0755))
	_, err := handleInstallHooks(adapterprotocol.HookParams{Scope: "user"})
	require.NoError(t, err)
	params := adapterprotocol.DiagnoseParams{RepoRoot: repo, Scope: "project"}
	result, err := handleDiagnose(params)
	require.NoError(t, err)
	require.Len(t, result.Issues, 1)
	assert.Equal(t, "codex:hook-readiness-user", result.Issues[0].Slug)
	path := resolveHooksPath(repo, "user")
	hooks, raw, err := readHooksFile(path)
	require.NoError(t, err)
	other := codexHook{Type: "command", Command: "echo other"}
	group := hooks["Stop"][0]
	group.Hooks = append([]codexHook{other}, group.Hooks...)
	hooks["Stop"] = []codexHookEntry{{Hooks: []codexHook{other}}, group}
	require.NoError(t, writeHooksFile(path, hooks, raw, "user"))
	canonicalHome, err := filepath.EvalSymlinks(home)
	require.NoError(t, err)
	// Project config does not affect user hooks until the project is trusted.
	require.NoError(t, os.WriteFile(resolveConfigPath(repo, "project"), []byte("features.hooks = false"), 0600))
	fixture := strings.Replace(trustedFixture(canonicalHome), "stop:0:0", "stop:1:1", 1)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fixture), 0600))
	result, err = handleDiagnose(params)
	require.NoError(t, err)
	assert.Empty(t, result.Issues)

	hooks["Stop"][1].Hooks[1].Timeout++
	require.NoError(t, writeHooksFile(path, hooks, raw, "user"))
	result, err = handleDiagnose(params)
	require.NoError(t, err)
	require.Len(t, result.Issues, 1)
	assert.Contains(t, result.Issues[0].Detail, "Stop changed")
	assert.NotContains(t, result.Issues[0].Detail, "No saved trust")
}

func TestDiagnoseWorktreeUsesMainCheckoutHooks(t *testing.T) {
	isolateHome(t)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	require.NoError(t, os.Mkdir(filepath.Join(home, "sessions"), 0755))
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	worktree := filepath.Join(t.TempDir(), "linked")
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "init"},
		{"worktree", "add", "-q", "--detach", worktree},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = testguard.MinimalEnv([]string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"})
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	// A Git hook for another checkout must not redirect this diagnosis.
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "other.git"))
	installProject(t, worktree)
	params := adapterprotocol.DiagnoseParams{RepoRoot: worktree, Scope: "project"}
	result, err := handleDiagnose(params)
	require.NoError(t, err)
	require.Len(t, result.Issues, 1)
	assert.Contains(t, result.Issues[0].Detail, "main checkout")
	assert.Empty(t, result.Issues[0].FixArgv)
	installProject(t, repo)
	config := filepath.Join(home, "config.toml")
	require.NoError(t, os.WriteFile(config, []byte(trustedFixture(filepath.Join(worktree, ".codex"))), 0600))
	result, err = handleDiagnose(params)
	require.NoError(t, err)
	require.Len(t, result.Issues, 1)
	assert.Contains(t, result.Issues[0].Detail, resolveHooksPath(repo, "project"))
	assert.Contains(t, result.Issues[0].Detail, "No saved trust for SessionStart")
	assert.Contains(t, result.Issues[0].Detail, "from the main checkout")
	approved := trustedFixture(filepath.Join(repo, ".codex")) + fmt.Sprintf("[projects.%q]\ntrust_level = 'trusted'\n", repo)
	require.NoError(t, os.WriteFile(config, []byte(approved), 0600))
	result, err = handleDiagnose(params)
	require.NoError(t, err)
	assert.Empty(t, result.Issues)

	t.Run("local flag repair is independent of main's hooks", func(t *testing.T) {
		mainHooks := resolveHooksPath(repo, "project")
		original, err := os.ReadFile(mainHooks)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, os.WriteFile(mainHooks, original, 0o644)) })
		require.NoError(t, os.WriteFile(mainHooks, []byte("{"), 0o644))
		localConfig := resolveConfigPath(worktree, "project")
		t.Cleanup(func() { require.NoError(t, os.Remove(localConfig)) })
		for _, value := range []string{"true", "false"} {
			require.NoError(t, os.WriteFile(localConfig, []byte("[features]\ncodex_hooks = "+value+"\n"), 0o600))
			result, err := handleDiagnose(params)
			require.NoError(t, err)
			require.NotEmpty(t, result.Issues)
			assert.Equal(t, "codex:hooks-invalid", result.Issues[0].Slug)
			assert.Empty(t, result.Issues[0].FixArgv)
			if value == "true" {
				require.Len(t, result.Issues, 2)
				assert.Equal(t, "codex:legacy-hooks-feature", result.Issues[1].Slug)
				assert.True(t, result.Issues[1].FixSafe)
				assert.Equal(t, []string{"ox", "integrate", "install", "--codex"}, result.Issues[1].FixArgv)
			} else {
				assert.Len(t, result.Issues, 1, "an explicit opt-out must stay in place")
			}
		}
	})

	require.NoError(t, os.Rename(filepath.Join(worktree, ".codex"), filepath.Join(worktree, "saved")))
	result, err = handleDiagnose(params)
	require.NoError(t, err)
	require.Len(t, result.Issues, 1)
	assert.Contains(t, result.Issues[0].Detail, "worktree needs a .codex directory")
	assert.Empty(t, result.Issues[0].FixArgv)
	assert.NoDirExists(t, filepath.Join(worktree, ".codex"))

	t.Run("unreadable worktree layer", func(t *testing.T) {
		err := os.Symlink(".codex", filepath.Join(worktree, ".codex"))
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Skip("Windows did not grant symlink privilege")
		}
		require.NoError(t, err)
		result, err := handleDiagnose(params)
		require.NoError(t, err)
		require.Len(t, result.Issues, 1)
		assert.Equal(t, "codex:project-unreadable", result.Issues[0].Slug)
		assert.Empty(t, result.Issues[0].FixArgv)
	})
}

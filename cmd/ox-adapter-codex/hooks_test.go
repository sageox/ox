package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/sageox/ox/internal/constants"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleInstallHooks_MigratesLegacyFeatureFlag(t *testing.T) {
	repoRoot := t.TempDir()
	configPath := filepath.Join(repoRoot, codexProjectPath, codexConfigFile)
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	require.NoError(t, os.WriteFile(configPath, []byte(`model = "gpt-5"

[features]
codex_hooks = true
hooks = false
other_feature = "preserve"

[profiles.work]
model = "gpt-5-codex"
`), 0o600))

	response, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	assert.True(t, response.Installed)
	assert.Equal(t, codexHookEvents, response.Hooks)

	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	var config map[string]any
	require.NoError(t, toml.Unmarshal(data, &config))
	assert.Equal(t, "gpt-5", config["model"])
	features, ok := config["features"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, features, "codex_hooks")
	assert.Equal(t, false, features["hooks"])
	assert.Equal(t, "preserve", features["other_feature"])
	profiles, ok := config["profiles"].(map[string]any)
	require.True(t, ok)
	work, ok := profiles["work"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "gpt-5-codex", work["model"])

	hooksPath := filepath.Join(repoRoot, codexProjectPath, codexHooksFileName)
	hooksMap, _, err := readHooksFile(hooksPath)
	require.NoError(t, err)
	for _, event := range codexHookEvents {
		assert.Truef(t, eventHasOxHook(hooksMap[event]), "%s is missing an ox hook", event)
	}
}

// Repaired hooks can have different JSON key order from a fresh install.
func TestHandleInstallHooks_StagesRepairedStockHooks(t *testing.T) {
	repo := t.TempDir()
	installProject(t, repo)
	path := resolveHooksPath(repo, "project")
	hooks, raw, err := readHooksFile(path)
	require.NoError(t, err)
	hooks["SessionStart"][0].Hooks[0].StatusMessage = "Old label"
	require.NoError(t, writeHooksFile(path, hooks, raw, "project"))
	require.Contains(t, installProject(t, repo).FilesWritten, path)

	resp := installProject(t, repo)
	assert.Empty(t, resp.FilesWritten)
	assert.Equal(t, []string{path}, resp.StageOnly)
}

// A file can have all current Ox hooks and still contain private settings.
func TestHandleInstallHooks_DoesNotStageCustomizedHooks(t *testing.T) {
	repo := t.TempDir()
	installProject(t, repo)
	path := resolveHooksPath(repo, "project")
	hooks, raw, err := readHooksFile(path)
	require.NoError(t, err)
	hooks["Stop"][0].Hooks = append(hooks["Stop"][0].Hooks, codexHook{Type: "command", Command: "echo mine"})
	require.NoError(t, writeHooksFile(path, hooks, raw, "project"))

	resp := installProject(t, repo)
	assert.Empty(t, resp.FilesWritten)
	assert.Empty(t, resp.StageOnly)
}

// A current label can hide a command for the wrong event.
func TestHandleInstallHooks_RepairsMisplacedCommand(t *testing.T) {
	repo := t.TempDir()
	installProject(t, repo)
	path := resolveHooksPath(repo, "project")
	hooks, raw, err := readHooksFile(path)
	require.NoError(t, err)
	hooks["SessionStart"][0].Hooks[0].Timeout = 30
	hooks["SessionStart"][0].Hooks[0].raw = json.RawMessage(`{"async":true}`)
	hooks["Stop"][0].Hooks[0].Command = hookCommand("SessionStart")
	hooks["Stop"][0].Hooks[0].Timeout = 15
	require.NoError(t, writeHooksFile(path, hooks, raw, "project"))
	hooks, _, err = readHooksFile(path)
	require.NoError(t, err)
	start := hooks["SessionStart"][0]
	require.Contains(t, string(start.Hooks[0].raw), `"async": true`)
	trusted := hookHash("session_start", start, start.Hooks[0])
	require.NotEmpty(t, trusted)

	resp := installProject(t, repo)
	assert.Contains(t, resp.FilesWritten, path)
	hooks, _, err = readHooksFile(path)
	require.NoError(t, err)
	assert.Equal(t, hookCommand("Stop"), hooks["Stop"][0].Hooks[0].Command)
	assert.Equal(t, 15, hooks["Stop"][0].Hooks[0].Timeout)
	start = hooks["SessionStart"][0]
	assert.Equal(t, trusted, hookHash("session_start", start, start.Hooks[0]))
}

func TestHandleInstallHooks_PreservesTOMLFormattingDuringLegacyMigration(t *testing.T) {
	repoRoot := t.TempDir()
	configPath := filepath.Join(repoRoot, codexProjectPath, codexConfigFile)
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	config := []byte(`# User-owned Codex configuration
model = 'gpt-5' # Preserve quote style and comments.

[features]
# This comment describes the old SageOx setting.
codex_hooks = true # Remove only this line.
hooks = false # Explicit opt-out must remain.

[profiles.work]
model = 'gpt-5-codex'
`)
	want := []byte(`# User-owned Codex configuration
model = 'gpt-5' # Preserve quote style and comments.

[features]
# This comment describes the old SageOx setting.
hooks = false # Explicit opt-out must remain.

[profiles.work]
model = 'gpt-5-codex'
`)
	require.NoError(t, os.WriteFile(configPath, config, 0o600))

	_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	got, err := os.ReadFile(configPath)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestHandleInstallHooks_PreservesMultilineTOMLContentDuringLegacyMigration(t *testing.T) {
	repoRoot := t.TempDir()
	configPath := filepath.Join(repoRoot, codexProjectPath, codexConfigFile)
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	config := []byte(`[features]
"notes=internal" = """
codex_hooks = false
codex_hooks = true
"""
codex_hooks = true
hooks = false
`)
	want := []byte(`[features]
"notes=internal" = """
codex_hooks = false
codex_hooks = true
"""
hooks = false
`)
	require.NoError(t, os.WriteFile(configPath, config, 0o600))

	_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	got, err := os.ReadFile(configPath)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestHandleInstallHooks_DoesNotCreateConfigWithoutLegacyFlag(t *testing.T) {
	repoRoot := t.TempDir()
	configPath := filepath.Join(repoRoot, codexProjectPath, codexConfigFile)

	_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	_, err = os.Stat(configPath)
	assert.True(t, os.IsNotExist(err), "install should not create config.toml")
}

func TestHandleInstallHooks_DoesNotModifyConfigWithoutLegacyFlag(t *testing.T) {
	repoRoot := t.TempDir()
	configPath := filepath.Join(repoRoot, codexProjectPath, codexConfigFile)
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	config := []byte("# User-owned configuration\nmodel = \"gpt-5\"\n\n[features]\nhooks = false\n")
	require.NoError(t, os.WriteFile(configPath, config, 0o600))

	_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	got, err := os.ReadFile(configPath)
	require.NoError(t, err)
	assert.Equal(t, config, got)
}

func TestHandleInstallHooks_IsIdempotentAfterLegacyMigration(t *testing.T) {
	repoRoot := t.TempDir()
	configPath := filepath.Join(repoRoot, codexProjectPath, codexConfigFile)
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	require.NoError(t, os.WriteFile(configPath, []byte("[features]\ncodex_hooks = true\nhooks = false\n"), 0o600))

	params := adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"}
	_, err := handleInstallHooks(params)
	require.NoError(t, err)
	firstConfig, err := os.ReadFile(configPath)
	require.NoError(t, err)
	firstHooks, err := os.ReadFile(filepath.Join(repoRoot, codexProjectPath, codexHooksFileName))
	require.NoError(t, err)

	_, err = handleInstallHooks(params)
	require.NoError(t, err)
	secondConfig, err := os.ReadFile(configPath)
	require.NoError(t, err)
	secondHooks, err := os.ReadFile(filepath.Join(repoRoot, codexProjectPath, codexHooksFileName))
	require.NoError(t, err)
	assert.Equal(t, firstConfig, secondConfig)
	assert.Equal(t, firstHooks, secondHooks)
}

// Fresh installs and upgrades must bound hook execution without changing
// another tool's timeout or losing the limits on the next install.
func TestHandleInstallHooks_BoundsExecution(t *testing.T) {
	for _, scope := range []string{"project", "user"} {
		t.Run(scope, func(t *testing.T) {
			isolateHome(t) // user scope writes under HOME, USERPROFILE or CODEX_HOME
			params := adapterprotocol.HookParams{RepoRoot: t.TempDir(), Scope: scope}
			hooksPath := resolveHooksPath(params.RepoRoot, scope)
			legacy := map[string][]codexHookEntry{
				"SessionStart": {{Hooks: []codexHook{{Type: "command", Command: hookCommand("SessionStart"), Timeout: 600}}}},
				"SessionEnd":   {{Hooks: []codexHook{{Type: "command", Command: hookCommand("SessionEnd")}}}},
				"Stop":         {{Hooks: []codexHook{{Type: "command", Command: "echo custom-hook", Timeout: 17}}}},
			}
			require.NoError(t, writeHooksFile(hooksPath, legacy, nil, scope))
			wantTimeouts := map[string]int{
				"SessionStart": 10, "PreToolUse": 10, "PostToolUse": 10,
				"UserPromptSubmit": 10, "Stop": 10, "SessionEnd": 3,
			}
			for range 2 {
				response, err := handleInstallHooks(params)
				require.NoError(t, err)
				require.True(t, response.Installed)
				hooks, _, err := readHooksFile(hooksPath)
				require.NoError(t, err)
				for event, want := range wantTimeouts {
					count := 0
					for _, entry := range hooks[event] {
						for _, hook := range entry.Hooks {
							if hook.Command == "echo custom-hook" {
								assert.Equal(t, 17, hook.Timeout)
								continue
							}
							assert.Equal(t, hookCommand(event), hook.Command)
							assert.Equal(t, want, hook.Timeout, event)
							count++
						}
					}
					assert.Equal(t, 1, count, event)
				}
				assert.Equal(t, "echo custom-hook", hooks["Stop"][0].Hooks[0].Command)
			}
		})
	}
}

func TestHandleUninstallHooks_LeavesCodexConfigUntouched(t *testing.T) {
	repoRoot := t.TempDir()
	params := adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"}
	_, err := handleInstallHooks(params)
	require.NoError(t, err)

	configPath := filepath.Join(repoRoot, codexProjectPath, codexConfigFile)
	config := []byte("[features]\ncodex_hooks = true\nhooks = false\n")
	require.NoError(t, os.WriteFile(configPath, config, 0o600))

	_, err = handleUninstallHooks(params)
	require.NoError(t, err)
	got, err := os.ReadFile(configPath)
	require.NoError(t, err)
	assert.Equal(t, config, got)
}

func TestHandleDiagnose_ReportsDeprecatedHookFeature(t *testing.T) {
	repoRoot := t.TempDir()
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".codex", "sessions"), 0o755))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	configPath := filepath.Join(repoRoot, codexProjectPath, codexConfigFile)
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	require.NoError(t, os.WriteFile(configPath, []byte("[features]\ncodex_hooks = true\n"), 0o600))

	result, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	for _, issue := range result.Issues {
		if issue.Slug == "codex:legacy-hooks-feature" {
			assert.Equal(t, []string{"ox", "integrate", "install", "--codex"}, issue.FixArgv)
			assert.True(t, issue.FixSafe)
			return
		}
	}
	t.Fatal("deprecated Codex hook feature was not reported")
}

func TestHandleDiagnose_CodexAbsentSkipsHookDiagnostics(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PATH", t.TempDir())

	repoRoot := t.TempDir()
	result, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	require.Len(t, result.Issues, 1)
	assert.Equal(t, "codex:not-installed", result.Issues[0].Slug)
	assert.NotContains(t, result.Issues[0].Detail, "hooks")
	assert.NoFileExists(t, filepath.Join(repoRoot, codexProjectPath, codexHooksFileName))
}

// fakeCodexOnPath puts an executable named `codex` on PATH and points HOME at
// an empty dir, so detection succeeds via the CLI alone — the state every user
// with Codex installed is in, for every repo on their machine.
func fakeCodexOnPath(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake binaries require unix")
	}
	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "codex"), []byte("#!/bin/sh\n"), 0o755))
	t.Setenv("PATH", binDir)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
}

// TestHandleDiagnose_CodexOnPathWithoutProjectConfig verifies that a Codex CLI
// merely installed on the machine produces no hook diagnostics for a repo that
// never opted into Codex.
//
// Failure prevented: `ox doctor` warns about Codex in every repo on the
// machine, and `ox doctor --fix` creates .codex/hooks.json in repos that don't
// use Codex — contradicting doctor's core check, which stays silent for
// "CLI detected, no project config".
func TestHandleDiagnose_CodexOnPathWithoutProjectConfig(t *testing.T) {
	fakeCodexOnPath(t)

	repoRoot := t.TempDir()
	result, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	assert.True(t, result.OK)
	assert.Empty(t, result.Issues)
	assert.NoDirExists(t, filepath.Join(repoRoot, codexProjectPath))
}

// TestHandleDiagnose_CodexProjectMissingHooks is the positive control for the
// test above: once a repo opts into Codex, missing hooks ARE reported. Without
// it, the silence assertion would pass even if hook diagnostics were deleted.
func TestHandleDiagnose_CodexProjectMissingHooks(t *testing.T) {
	fakeCodexOnPath(t)

	repoRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, codexProjectPath), 0o755))

	result, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	require.Len(t, result.Issues, 1)
	assert.Equal(t, "codex:hooks-missing", result.Issues[0].Slug)
	assert.True(t, result.Issues[0].FixSafe)
}

// Installs written by older ox versions carry five events. Doctor's check must
// flag them, and a re-install must add SessionEnd without touching the rest,
// or Codex sessions on upgraded machines keep waiting for a manual stop.
func TestHandleInstallHooks_AddsSessionEndToExistingInstall(t *testing.T) {
	repoRoot := t.TempDir()
	hooksPath := filepath.Join(repoRoot, codexProjectPath, codexHooksFileName)
	legacy := map[string][]codexHookEntry{}
	for _, event := range []string{"SessionStart", "PreToolUse", "PostToolUse", "UserPromptSubmit", "Stop"} {
		legacy[event], _ = mergeHookEntries(nil, hookCommand(event), event)
	}
	legacy["Stop"] = append(legacy["Stop"], codexHookEntry{Hooks: []codexHook{{Type: "command", Command: "echo user-hook"}}})
	require.NoError(t, writeHooksFile(hooksPath, legacy, map[string]json.RawMessage{}, "project"))

	check, err := handleCheckHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	assert.False(t, check.Installed, "a five-event install predates SessionEnd and must be reported incomplete")

	response, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	assert.Equal(t, codexHookEvents, response.Hooks)

	hooksMap, _, err := readHooksFile(hooksPath)
	require.NoError(t, err)
	require.Len(t, hooksMap["SessionEnd"], 1)
	require.Len(t, hooksMap["SessionEnd"][0].Hooks, 1)
	assert.Equal(t, hookCommand("SessionEnd"), hooksMap["SessionEnd"][0].Hooks[0].Command)
	assert.Contains(t, hooksMap["SessionEnd"][0].Hooks[0].Command, "ox agent hook SessionEnd")
	assert.Equal(t, "SageOx: finalizing recordings; publishing if configured", hooksMap["SessionEnd"][0].Hooks[0].StatusMessage)
	require.Len(t, hooksMap["Stop"], 2, "the user's own Stop hook must survive the re-install")
	assert.Equal(t, "echo user-hook", hooksMap["Stop"][1].Hooks[0].Command)

	check, err = handleCheckHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	assert.True(t, check.Installed)
}

func TestProjectHooksRejectSymlinks(t *testing.T) {
	for _, component := range []string{codexProjectPath, filepath.Join(codexProjectPath, codexHooksFileName)} {
		t.Run(component, func(t *testing.T) {
			repo, outside := t.TempDir(), t.TempDir()
			victim := filepath.Join(outside, codexHooksFileName)
			stopEntries, _ := mergeHookEntries(nil, hookCommand("Stop"), "Stop")
			hooks := map[string][]codexHookEntry{"Stop": stopEntries}
			require.NoError(t, writeHooksFile(victim, hooks, map[string]json.RawMessage{"keep": json.RawMessage(`true`)}, "user"))
			before, err := os.ReadFile(victim)
			require.NoError(t, err)
			link, target := filepath.Join(repo, component), victim
			if component == codexProjectPath {
				target = outside
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			p := adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"}
			_, err = handleInstallHooks(p)
			require.ErrorContains(t, err, "symlink")
			_, err = handleCheckHooks(p)
			require.ErrorContains(t, err, "symlink")
			_, err = handleUninstallHooks(p)
			require.ErrorContains(t, err, "symlink")
			after, err := os.ReadFile(victim)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestProjectHooksRejectConfigSymlinkBeforeWriting(t *testing.T) {
	repo := t.TempDir()
	victim := filepath.Join(t.TempDir(), "config.toml")
	before := []byte("[features]\ncodex_hooks = true\n")
	require.NoError(t, os.WriteFile(victim, before, 0o600))
	path := resolveConfigPath(repo, "project")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	if err := os.Symlink(victim, path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.ErrorContains(t, err, "symlink")
	assert.NoFileExists(t, resolveHooksPath(repo, "project"))
	_, err = hasLegacyFeatureFlag(repo, "project")
	require.ErrorContains(t, err, "symlink")
	_, err = removeLegacyFeatureFlag(repo, "project")
	require.ErrorContains(t, err, "symlink")
	after, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

// Failure prevented: the hook's words change and ox stops counting the Codex
// sessions where the hook could not find it.
func TestHookCommandPrintsTheLineOxCounts(t *testing.T) {
	assert.Contains(t, hookCommand("SessionStart"), "echo '"+constants.OxNotFoundLine+"'")
}

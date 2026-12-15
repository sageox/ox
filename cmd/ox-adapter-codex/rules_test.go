package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// isolateHome points every home lookup at a temp directory, on Windows too
// (os.UserHomeDir reads USERPROFILE there), and clears CODEX_HOME, so a test
// never writes into the developer's real ~/.codex.
func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	return home
}

func rulesPath(repoRoot string) string {
	return filepath.Join(repoRoot, codexProjectPath, codexRulesDir, codexRulesFile)
}

func writeLegacyRules(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(legacyCodexRules), 0o600))
}

func installProject(t *testing.T, repoRoot string) *adapterprotocol.InstallHooksResponse {
	t.Helper()
	resp, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	return resp
}

// A forced prompt blocks even a standalone prime when approval_policy is never.
// Installing hooks must not decide which commands can leave the sandbox.
func TestInstallHooks_LeavesCommandPolicyToCodex(t *testing.T) {
	for _, scope := range []string{"project", "user"} {
		t.Run(scope, func(t *testing.T) {
			home := isolateHome(t)
			params := adapterprotocol.HookParams{RepoRoot: t.TempDir(), Scope: scope}
			root := params.RepoRoot
			if scope == "user" {
				root = home
			}
			resp, err := handleInstallHooks(params)
			require.NoError(t, err)
			assert.Equal(t, []string{filepath.Join(root, ".codex", "hooks.json")}, resp.FilesWritten)
			assert.NoDirExists(t, filepath.Dir(rulesPath(root)))
		})
	}
}

// A refresh must retire the prompt even when the hooks are already up to date.
// Keep reporting the inert file so init can stage it and roll back a failed run.
func TestInstallHooks_RetiresManagedPrimePrompt(t *testing.T) {
	for _, scope := range []string{"project", "user"} {
		t.Run(scope, func(t *testing.T) {
			home := isolateHome(t)
			codexHome := t.TempDir()
			t.Setenv("CODEX_HOME", codexHome)
			params := adapterprotocol.HookParams{RepoRoot: t.TempDir(), Scope: scope}
			path := rulesPath(params.RepoRoot)
			if scope == "user" {
				path = filepath.Join(codexHome, "rules", "sageox.rules")
			}
			writeLegacyRules(t, path)

			for pass := range 2 {
				resp, err := handleInstallHooks(params)
				require.NoError(t, err)
				if pass == 0 {
					require.Contains(t, resp.FilesWritten, path)
				} else {
					assert.Empty(t, resp.FilesWritten)
					if scope == "project" {
						assert.Contains(t, resp.StageOnly, path)
					} else {
						assert.Empty(t, resp.StageOnly)
					}
				}
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, codexRulesContent, string(data))
				assert.NotContains(t, string(data), "prefix_rule")
			}
			assert.NoDirExists(t, filepath.Join(home, ".codex"))
			resp, err := handleUninstallHooks(params)
			require.NoError(t, err)
			assert.Contains(t, resp.FilesModified, path)
			assert.NoFileExists(t, path)
		})
	}
}

// Otherwise an existing installation with current hook labels can keep
// blocking prime indefinitely, even after upgrading the adapter.
func TestDiagnose_OffersScopedPrimeRuleRefresh(t *testing.T) {
	for _, scope := range []string{"project", "user"} {
		t.Run(scope, func(t *testing.T) {
			fakeCodexOnPath(t)
			params := adapterprotocol.HookParams{RepoRoot: t.TempDir(), Scope: scope}
			_, err := handleInstallHooks(params)
			require.NoError(t, err)
			path, _, err := resolveRulesPath(params.RepoRoot, scope)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			old := strings.ReplaceAll(legacyCodexRules, "\r\n", "\n")
			old = strings.ReplaceAll(old, "\n", "\r\n")
			require.NoError(t, os.WriteFile(path, []byte(old), 0o600))
			probe := adapterprotocol.DiagnoseParams{RepoRoot: params.RepoRoot, Scope: "project"}
			before, err := handleDiagnose(probe)
			require.NoError(t, err)
			require.Len(t, before.Issues, 2)
			issue := before.Issues[0]
			assert.Equal(t, "codex:prime-prompt-"+scope, issue.Slug)
			argv := []string{"ox", "integrate", "install", "--codex"}
			if scope == "user" {
				argv = append(argv, "--user")
			}
			assert.Equal(t, argv, issue.FixArgv)
			assert.True(t, issue.FixSafe)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, old, string(data), "diagnosis must be read-only")

			_, err = handleInstallHooks(params)
			require.NoError(t, err)
			after, err := handleDiagnose(probe)
			require.NoError(t, err)
			require.Len(t, after.Issues, 1)
			assert.Equal(t, "codex:hook-readiness-"+scope, after.Issues[0].Slug, "refresh must not grant hook trust")
		})
	}
}

// Installing into ~/.codex when CODEX_HOME is set leaves the hooks inactive.
func TestInstallHooks_UserScopeHonorsCodexHome(t *testing.T) {
	home := isolateHome(t)
	codexHome := filepath.Join(t.TempDir(), "elsewhere")
	t.Setenv("CODEX_HOME", codexHome)

	resp, err := handleInstallHooks(adapterprotocol.HookParams{Scope: "user"})
	require.NoError(t, err)

	assert.FileExists(t, filepath.Join(codexHome, codexHooksFileName))
	assert.NoDirExists(t, filepath.Join(codexHome, codexRulesDir))
	assert.NoDirExists(t, filepath.Join(home, ".codex"))
	assert.Contains(t, resp.FilesWritten, filepath.Join(codexHome, codexHooksFileName))
}

// A repository can point .codex/rules anywhere, including at the user's own
// rules directory, which would turn a project rule into a global one.
// Failure prevented: ox init in a hostile checkout writes, or deletes, rules
// outside the repository.
func TestRules_RefuseASymlinkedRulesDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	repoRoot := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, codexProjectPath), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(repoRoot, codexProjectPath, codexRulesDir)))

	planted := filepath.Join(outside, codexRulesFile)
	require.NoError(t, os.WriteFile(planted, []byte(legacyCodexRules), 0o644))
	resp := installProject(t, repoRoot)
	assert.True(t, resp.Installed, "the hooks still install")
	assert.NotContains(t, resp.FilesWritten, rulesPath(repoRoot))

	// and uninstall must not delete through the link
	_, err := handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	got, err := os.ReadFile(planted)
	require.NoError(t, err)
	assert.Equal(t, legacyCodexRules, string(got))
}

func TestRules_RefuseASymlinkedRulesFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	repoRoot := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	writeLegacyRules(t, victim)
	require.NoError(t, os.MkdirAll(filepath.Dir(rulesPath(repoRoot)), 0o755))
	require.NoError(t, os.Symlink(victim, rulesPath(repoRoot)))

	installProject(t, repoRoot)

	got, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, legacyCodexRules, string(got))
}

// Without a home directory a user-scope path would be relative, and the rules
// would land in whatever repository the command ran in.
func TestInstallRules_UserScopeWithoutAHomeWritesNothing(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	isolateHome(t)
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")

	path, _, err := installRules("", "user")

	require.Error(t, err)
	assert.Empty(t, path)
	assert.NoDirExists(t, filepath.Join(cwd, ".codex"))
}

// A refresh must never leave a truncated or half-written rules file, or a
// stray temporary file, where Codex loads rules from.
func TestInstallHooks_RulesRefreshLeavesNoTemporaryFiles(t *testing.T) {
	repoRoot := t.TempDir()
	path := rulesPath(repoRoot)
	writeLegacyRules(t, path)

	installProject(t, repoRoot)

	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{codexRulesFile}, names)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, codexRulesContent, string(got))
}

// A coworker can edit the generated policy without removing its marker.
// Neither reinstall nor uninstall may silently erase that decision.
func TestHooks_PreserveCustomRules(t *testing.T) {
	const mine = `prefix_rule(pattern = ["ox"], decision = "forbidden")` + "\n"
	for name, content := range map[string]string{
		"own file":           mine,
		"added rule":         legacyCodexRules + mine,
		"changed decision":   strings.Replace(legacyCodexRules, `decision = "prompt"`, `decision = "forbidden"`, 1),
		"removed marker":     strings.SplitN(legacyCodexRules, "\n", 2)[1],
		"edited replacement": codexRulesContent + mine,
	} {
		t.Run(name, func(t *testing.T) {
			repoRoot := t.TempDir()
			path := rulesPath(repoRoot)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

			resp := installProject(t, repoRoot)
			assert.True(t, resp.Installed)
			assert.NotContains(t, resp.FilesWritten, path)
			_, err := handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
			require.NoError(t, err)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, content, string(got))
		})
	}
}

func TestUninstallHooks_RemovesOnlyTheRulesOxWrote(t *testing.T) {
	repoRoot := t.TempDir()
	writeLegacyRules(t, rulesPath(repoRoot))
	other := filepath.Join(repoRoot, codexProjectPath, codexRulesDir, "default.rules")
	require.NoError(t, os.WriteFile(other, []byte("# someone else\n"), 0o644))

	_, err := handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)

	assert.NoFileExists(t, rulesPath(repoRoot))
	assert.FileExists(t, other)
}

// Ask Codex to evaluate the rules without executing the target command.
func codexDecision(t *testing.T, rulesFiles []string, command ...string) string {
	t.Helper()
	args := []string{"execpolicy", "check"}
	for _, file := range rulesFiles {
		args = append(args, "--rules", file)
	}
	args = append(append(args, "--"), command...)
	out, err := exec.Command("codex", args...).Output()
	require.NoError(t, err, "codex execpolicy check %v", command)
	var result struct {
		Decision string `json:"decision"`
	}
	require.NoError(t, json.Unmarshal(out, &result), string(out))
	return result.Decision
}

func TestCodexRules_RealCodexRespectsExistingDecisions(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("codex is not installed; its rule engine is the only judge of these rules")
	}
	repoRoot := t.TempDir()
	rules := rulesPath(repoRoot)
	isolateHome(t)
	writeLegacyRules(t, rules)
	saved := filepath.Join(filepath.Dir(rules), "default.rules")
	prime := []string{"ox", "agent", "prime"}
	require.NoError(t, os.WriteFile(saved, []byte(`prefix_rule(pattern = ["ox", "agent", "prime"], decision = "allow")`), 0o600))
	// The strictest match wins, even if the coworker saved an approval.
	require.Equal(t, "prompt", codexDecision(t, []string{rules, saved}, prime...))
	installProject(t, repoRoot)
	assert.Equal(t, "allow", codexDecision(t, []string{rules, saved}, prime...))
	require.NoError(t, os.WriteFile(saved, []byte(`prefix_rule(pattern = ["ox"], decision = "forbidden")`), 0o600))
	assert.Equal(t, "forbidden", codexDecision(t, []string{rules, saved}, prime...))

	for _, cmd := range [][]string{
		prime,
		{"ox", "agent", "prime", "--idempotent"},
		{"ox", "login"},
		{"ox", "init"},
		{"ox", "uninstall"},
		{"ox", "upgrade"},
		{"ox", "session", "remove", "abc"},
		{"ox", "session", "push-summary"},
		// Cobra accepts flags before a subcommand, so a murmur allow rule would
		// also approve these
		{"ox", "murmur", "--topic=wip", "editing hooks_codex.go"},
		{"ox", "murmur", "--quiet", "delete", "mur_123"},
		{"ox", "murmur", "delete", "mur_123"},
		// id-bearing agent commands: one of them deletes recordings from the Ledger
		{"ox", "agent", "Oxa7b3", "session", "delete", "abc"},
		{"ox", "agent", "Oxa7b3", "session", "abort"},
		{"ox", "agent", "Oxa7b3", "session", "stop"},
		{"ox", "doctor", "--fix"},
		{"rm", "-rf", "."},
		{"curl", "https://example.com"},
	} {
		assert.Empty(t, codexDecision(t, []string{rules}, cmd...), "%v must keep Codex's default handling", cmd)
	}
}

// A user-scope install without a home directory must stop before it writes
// anything: the hooks path used to fall back to ".codex" in the working
// directory, planting hooks in whatever repository the command ran in.
func TestInstallHooks_UserScopeWithoutAHomeWritesNothing(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	isolateHome(t)
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")

	resp, err := handleInstallHooks(adapterprotocol.HookParams{Scope: "user"})

	require.Error(t, err)
	assert.Nil(t, resp)
	assert.NoDirExists(t, filepath.Join(cwd, ".codex"))
}

// A rule refresh must leave a trusted, customized hook byte-for-byte intact.
func TestPrimeRuleRefreshPreservesHookTrust(t *testing.T) {
	fakeCodexOnPath(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("CODEX_HOME", home)
	params := adapterprotocol.HookParams{Scope: "user", RepoRoot: t.TempDir()}
	_, err = handleInstallHooks(params)
	require.NoError(t, err)
	path := resolveHooksPath("", "user")
	hooks, raw, err := readHooksFile(path)
	require.NoError(t, err)
	hooks["SessionStart"][0].Hooks[0].Timeout = 30
	require.NoError(t, writeHooksFile(path, hooks, raw, "user"))
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	// SessionStart with the same command and label, but a 30-second timeout.
	trusted := strings.Replace(trustedFixture(home),
		"d1eb6a7ef1e5c2679391592a4ac2541dad7e21baaf8fd880437d389ce649cc70",
		"f5c1faa42f26c2786de8de873065fa847e736fb5726a593a803f730d00a6a8ff", 1)
	require.NoError(t, os.WriteFile(resolveConfigPath("", "user"), []byte(trusted), 0o600))
	writeLegacyRules(t, filepath.Join(home, "rules", codexRulesFile))

	probe := adapterprotocol.DiagnoseParams{RepoRoot: params.RepoRoot, Scope: "project"}
	result, err := handleDiagnose(probe)
	require.NoError(t, err)
	require.Len(t, result.Issues, 1)
	require.Equal(t, "codex:prime-prompt-user", result.Issues[0].Slug)
	require.True(t, result.Issues[0].FixSafe)
	_, err = handleInstallHooks(params)
	require.NoError(t, err)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
	result, err = handleDiagnose(probe)
	require.NoError(t, err)
	assert.Empty(t, result.Issues)
}

// The command rule remains active even when Codex hooks need manual repair.
func TestDiagnose_PrimePromptWithInvalidHooks(t *testing.T) {
	for _, scope := range []string{"project", "user"} {
		t.Run(scope, func(t *testing.T) {
			fakeCodexOnPath(t)
			repo := t.TempDir()
			path, _, err := resolveRulesPath(repo, scope)
			require.NoError(t, err)
			writeLegacyRules(t, path)
			require.NoError(t, os.WriteFile(resolveHooksPath(repo, scope), []byte("{"), 0o600))
			require.NoError(t, os.WriteFile(resolveConfigPath(repo, scope), []byte("[features]\ncodex_hooks = true\n"), 0o600))

			result, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repo, Scope: scope})
			require.NoError(t, err)
			require.Len(t, result.Issues, 2)
			assert.Equal(t, "codex:prime-prompt-"+scope, result.Issues[0].Slug)
			assert.Contains(t, result.Issues[0].Detail, path)
			assert.Contains(t, result.Issues[1].Slug, "hooks-invalid")
			for _, issue := range result.Issues {
				assert.False(t, issue.FixSafe)
				assert.Empty(t, issue.FixArgv)
				assert.NotContains(t, issue.Detail, "ox integrate install")
			}
		})
	}
}

// A project reinstall must never change settings through a link into the user scope.
func TestPrimeRuleRefreshRefusesSymlinkedProjectFiles(t *testing.T) {
	for _, file := range []string{codexHooksFileName, codexConfigFile} {
		t.Run(file, func(t *testing.T) {
			fakeCodexOnPath(t)
			repo := t.TempDir()
			installProject(t, repo)
			writeLegacyRules(t, rulesPath(repo))
			target := filepath.Join(t.TempDir(), file)
			path := filepath.Join(repo, ".codex", file)
			if file == codexHooksFileName {
				require.NoError(t, os.Rename(path, target))
			} else {
				require.NoError(t, os.WriteFile(target, []byte("[features]\ncodex_hooks = true\n"), 0o600))
			}
			require.NoError(t, os.Symlink(target, path))
			before, err := os.ReadFile(target)
			require.NoError(t, err)
			result, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repo, Scope: "project"})
			require.NoError(t, err)
			require.Len(t, result.Issues, 2)
			assert.Equal(t, "codex:prime-prompt-project", result.Issues[0].Slug)
			assert.Equal(t, "codex:hooks-invalid", result.Issues[1].Slug)
			for _, issue := range result.Issues {
				assert.Empty(t, issue.FixArgv)
				assert.NotContains(t, issue.Detail, "ox integrate install")
			}
			_, err = handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
			require.ErrorContains(t, err, "symlink")
			if file == codexHooksFileName {
				_, err = handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
				require.ErrorContains(t, err, "symlink")
				assert.NoFileExists(t, rulesPath(repo))
				require.NoError(t, os.Mkdir(rulesPath(repo), 0o755))
				_, err = handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
				require.ErrorContains(t, err, "symlink")
				require.ErrorContains(t, err, "not a regular file")
			}
			after, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after))
		})
	}
}

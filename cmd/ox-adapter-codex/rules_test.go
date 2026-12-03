package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Codex's default sandbox blocks the writes ox makes to ~/.local/share/sageox
// and .sageox/agent_instances, so recording worked on some runs and failed on
// others. A command rule lets those few ox commands run outside the sandbox.
// Failure prevented: a coworker on Codex gets sessions that record or not at
// random, with no sign why.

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

func installProject(t *testing.T, repoRoot string) *adapterprotocol.InstallHooksResponse {
	t.Helper()
	resp, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	return resp
}

func TestInstallHooks_WritesTheCommandRulesAndReportsThemForStaging(t *testing.T) {
	repoRoot := t.TempDir()

	resp := installProject(t, repoRoot)

	data, err := os.ReadFile(rulesPath(repoRoot))
	require.NoError(t, err)
	rules := string(data)
	assert.Contains(t, rules, codexRulesMarker)
	assert.Contains(t, rules, `["ox", "agent", "prime"]`)
	// Priming asks first. Nothing here may allow a command outright: `ox murmur`
	// reaches `delete` through flags placed before the subcommand, and priming
	// rewrites a file inside a workspace the agent controls.
	assert.NotContains(t, rules, `decision = "allow"`)
	assert.NotContains(t, rules, `pattern = ["ox", "murmur"`)
	// ids sit in the third word of every other `ox agent` command and a rule
	// cannot wildcard them; a broad `ox agent` prefix would also approve
	// `session delete`, so it must not appear
	assert.NotContains(t, rules, `pattern = ["ox", "agent"]`)
	assert.NotContains(t, rules, `pattern = ["ox", "session"`)
	// init stages and rolls back what the adapter reports
	assert.Contains(t, resp.FilesWritten, rulesPath(repoRoot))
	assert.Contains(t, resp.FilesWritten, filepath.Join(repoRoot, codexProjectPath, codexHooksFileName))
}

func TestInstallHooks_UserScopeWritesUnderTheCodexHome(t *testing.T) {
	home := isolateHome(t)

	resp, err := handleInstallHooks(adapterprotocol.HookParams{Scope: "user"})
	require.NoError(t, err)

	want := filepath.Join(home, ".codex", codexRulesDir, codexRulesFile)
	assert.FileExists(t, want)
	assert.Contains(t, resp.FilesWritten, want)
}

// init stages what the adapter reports, so an install that finds the rules
// already current must still report them: a file created by an earlier
// `ox integrate install --codex` and never committed would otherwise stay
// out of the commit. Init snapshots a pre-existing file so a failed run
// restores it instead of deleting it.
func TestInstallHooks_ReportsTheRulesEveryTimeSoInitStagesThem(t *testing.T) {
	repoRoot := t.TempDir()

	first := installProject(t, repoRoot)
	second := installProject(t, repoRoot)

	assert.Contains(t, first.FilesWritten, rulesPath(repoRoot))
	assert.Contains(t, second.FilesWritten, rulesPath(repoRoot))
}

// Codex reads hooks and rules from CODEX_HOME when it is set. Installing them in
// different places would report success while Codex loads neither.
func TestInstallHooks_UserScopeKeepsHooksAndRulesTogetherUnderCodexHome(t *testing.T) {
	home := isolateHome(t)
	codexHome := filepath.Join(t.TempDir(), "elsewhere")
	t.Setenv("CODEX_HOME", codexHome)

	resp, err := handleInstallHooks(adapterprotocol.HookParams{Scope: "user"})
	require.NoError(t, err)

	assert.FileExists(t, filepath.Join(codexHome, codexHooksFileName))
	assert.FileExists(t, filepath.Join(codexHome, codexRulesDir, codexRulesFile))
	assert.NoDirExists(t, filepath.Join(home, ".codex"))
	assert.Contains(t, resp.FilesWritten, filepath.Join(codexHome, codexHooksFileName))
}

// Codex reads user rules from CODEX_HOME when it is set.
func TestInstallRules_UserScopeHonorsCodexHome(t *testing.T) {
	home := isolateHome(t)
	codexHome := filepath.Join(t.TempDir(), "elsewhere")
	t.Setenv("CODEX_HOME", codexHome)

	path, err := installRules("", "user")

	require.NoError(t, err)
	assert.Equal(t, filepath.Join(codexHome, codexRulesDir, codexRulesFile), path)
	assert.FileExists(t, path)
	assert.NoDirExists(t, filepath.Join(home, ".codex"))

	removed, err := uninstallRules("", "user")
	require.NoError(t, err)
	assert.Equal(t, path, removed)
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

	resp := installProject(t, repoRoot)

	assert.True(t, resp.Installed, "the hooks still install")
	assert.NoFileExists(t, filepath.Join(outside, codexRulesFile))
	assert.NotContains(t, resp.FilesWritten, rulesPath(repoRoot))

	// and uninstall must not delete through the link
	planted := filepath.Join(outside, codexRulesFile)
	require.NoError(t, os.WriteFile(planted, []byte("# "+codexRulesMarker+"\n"), 0o644))
	_, err := handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	assert.FileExists(t, planted)
}

func TestRules_RefuseASymlinkedRulesFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	repoRoot := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	// stale but ours: without the symlink check, install would overwrite it
	stale := "# " + codexRulesMarker + "\nstale\n"
	require.NoError(t, os.WriteFile(victim, []byte(stale), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Dir(rulesPath(repoRoot)), 0o755))
	require.NoError(t, os.Symlink(victim, rulesPath(repoRoot)))

	installProject(t, repoRoot)

	got, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, stale, string(got))
}

// Without a home directory a user-scope path would be relative, and the rules
// would land in whatever repository the command ran in.
func TestInstallRules_UserScopeWithoutAHomeWritesNothing(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	isolateHome(t)
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")

	path, err := installRules("", "user")

	require.Error(t, err)
	assert.Empty(t, path)
	assert.NoDirExists(t, filepath.Join(cwd, ".codex"))
}

// A refresh must never leave a truncated or half-written rules file, or a
// stray temporary file, where Codex loads rules from.
func TestInstallHooks_RulesRefreshLeavesNoTemporaryFiles(t *testing.T) {
	repoRoot := t.TempDir()
	path := rulesPath(repoRoot)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("# "+codexRulesMarker+"\nstale\n"), 0o644))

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

func TestInstallHooks_RulesRefreshWhenStaleAndStayStableWhenCurrent(t *testing.T) {
	repoRoot := t.TempDir()
	path := rulesPath(repoRoot)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	stale := "# " + codexRulesMarker + "\nprefix_rule(pattern = [\"ox\"], decision = \"allow\")\n"
	require.NoError(t, os.WriteFile(path, []byte(stale), 0o644))

	installProject(t, repoRoot)
	first, err := os.ReadFile(path)
	require.NoError(t, err)
	installProject(t, repoRoot)
	second, err := os.ReadFile(path)
	require.NoError(t, err)

	assert.Equal(t, codexRulesContent, string(first), "a stale ox-owned file must be replaced")
	assert.Equal(t, string(first), string(second), "a second install must change nothing")
}

// The file name is ours, but a person may have put their own rules there.
// Overwriting them would silently delete a security decision.
func TestInstallHooks_NeverOverwritesARulesFileTheUserOwns(t *testing.T) {
	repoRoot := t.TempDir()
	path := rulesPath(repoRoot)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	mine := "prefix_rule(pattern = [\"git\", \"status\"], decision = \"allow\")\n"
	require.NoError(t, os.WriteFile(path, []byte(mine), 0o644))

	resp := installProject(t, repoRoot)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, mine, string(got))
	assert.True(t, resp.Installed, "the hooks still install")
	assert.NotContains(t, resp.FilesWritten, path)
}

func TestUninstallHooks_RemovesOnlyTheRulesOxWrote(t *testing.T) {
	repoRoot := t.TempDir()
	installProject(t, repoRoot)
	other := filepath.Join(repoRoot, codexProjectPath, codexRulesDir, "default.rules")
	require.NoError(t, os.WriteFile(other, []byte("# someone else\n"), 0o644))

	_, err := handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)

	assert.NoFileExists(t, rulesPath(repoRoot))
	assert.FileExists(t, other)

	// a same-named file without our marker is not ours to delete
	mine := []byte("prefix_rule(pattern = [\"ls\"], decision = \"allow\")\n")
	require.NoError(t, os.WriteFile(rulesPath(repoRoot), mine, 0o644))
	_, err = handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)
	assert.FileExists(t, rulesPath(repoRoot))
}

// Uninstall must find the rules even when the hooks file is already gone, e.g.
// after the user deleted .codex/hooks.json by hand.
func TestUninstallHooks_RemovesRulesWhenHooksFileIsGone(t *testing.T) {
	repoRoot := t.TempDir()
	installProject(t, repoRoot)
	require.NoError(t, os.Remove(filepath.Join(repoRoot, codexProjectPath, codexHooksFileName)))

	_, err := handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	require.NoError(t, err)

	assert.NoFileExists(t, rulesPath(repoRoot))
}

// codexDecision asks the real Codex what it would do with a command under the
// rules file. Its answer is the only proof that the Starlark loads and that
// each prefix matches the way the person expects.
func codexDecision(t *testing.T, rulesFile string, command ...string) string {
	t.Helper()
	args := append([]string{"execpolicy", "check", "--rules", rulesFile, "--"}, command...)
	out, err := exec.Command("codex", args...).Output()
	require.NoError(t, err, "codex execpolicy check %v", command)
	var result struct {
		Decision string `json:"decision"`
	}
	require.NoError(t, json.Unmarshal(out, &result), string(out))
	return result.Decision
}

func TestCodexRules_RealCodexAsksBeforePrimingAndDecidesNothingElse(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("codex is not installed; its rule engine is the only judge of these rules")
	}
	repoRoot := t.TempDir()
	installProject(t, repoRoot)
	rules := rulesPath(repoRoot)

	// priming asks to run outside the sandbox instead of failing inside it
	for _, cmd := range [][]string{
		{"ox", "agent", "prime"},
		{"ox", "agent", "prime", "--idempotent"},
	} {
		assert.Equal(t, "prompt", codexDecision(t, rules, cmd...), "%v", cmd)
	}

	// nothing is allowed outright, and every other command keeps Codex's default
	for _, cmd := range [][]string{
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
		assert.Empty(t, codexDecision(t, rules, cmd...), "%v must keep Codex's default handling", cmd)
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

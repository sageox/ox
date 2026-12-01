package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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
	for _, want := range []string{`["ox", "agent"]`, `["ox", "murmur"]`, `["ox", "session", "push-summary"]`} {
		assert.Contains(t, rules, want)
	}
	// init stages and rolls back what the adapter reports
	assert.Contains(t, resp.FilesWritten, rulesPath(repoRoot))
	assert.Contains(t, resp.FilesWritten, filepath.Join(repoRoot, codexProjectPath, codexHooksFileName))
}

func TestInstallHooks_UserScopeWritesUnderTheCodexHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	resp, err := handleInstallHooks(adapterprotocol.HookParams{Scope: "user"})
	require.NoError(t, err)

	want := filepath.Join(home, ".codex", codexRulesDir, codexRulesFile)
	assert.FileExists(t, want)
	assert.Contains(t, resp.FilesWritten, want)
}

// Without a home directory a user-scope path would be relative, and the rules
// would land in whatever repository the command ran in.
func TestInstallRules_UserScopeWithoutAHomeWritesNothing(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	t.Setenv("HOME", "")

	path, err := installRules("", "user")

	require.Error(t, err)
	assert.Empty(t, path)
	assert.NoDirExists(t, filepath.Join(cwd, ".codex"))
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

func TestCodexRules_RealCodexAllowsOnlyTheOxCommandsRecordingNeeds(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("codex is not installed; its rule engine is the only judge of these rules")
	}
	repoRoot := t.TempDir()
	installProject(t, repoRoot)
	rules := rulesPath(repoRoot)

	allowed := [][]string{
		{"ox", "agent", "prime"},
		{"ox", "agent", "prime", "--idempotent"},
		{"ox", "agent", "Oxa7b3", "session", "start"},
		{"ox", "agent", "Oxa7b3", "session", "stop"},
		{"ox", "agent", "Oxa7b3", "heartbeat"},
		{"ox", "murmur", "--topic=wip", "editing hooks_codex.go"},
		{"ox", "session", "push-summary"},
	}
	for _, cmd := range allowed {
		assert.Equal(t, "allow", codexDecision(t, rules, cmd...), "%v", cmd)
	}

	// everything else keeps Codex's default handling: these rules give no decision
	for _, cmd := range [][]string{
		{"ox", "login"},
		{"ox", "init"},
		{"ox", "uninstall"},
		{"ox", "upgrade"},
		{"ox", "session", "remove", "abc"},
		{"ox", "doctor", "--fix"},
		{"rm", "-rf", "."},
		{"curl", "https://example.com"},
	} {
		assert.Empty(t, codexDecision(t, rules, cmd...), "%v must not be allowed outside the sandbox", cmd)
	}
}

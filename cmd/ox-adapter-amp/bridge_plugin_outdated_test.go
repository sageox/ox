package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `ox upgrade` replaces the binary and leaves the installed ox-bridge.ts alone,
// so an upgraded coworker keeps running the old plugin.

// seedInstalledPlugin puts content where Amp loads the plugin and returns its
// path and a repository to diagnose.
func seedInstalledPlugin(t *testing.T, content []byte) (plugin, repo string) {
	t.Helper()
	home := t.TempDir()
	setHome(t, home)
	unsetEnv(t, "XDG_CONFIG_HOME")
	plugin = pluginUnder(filepath.Join(home, ".config"))
	seedPlugin(t, plugin)
	require.NoError(t, os.WriteFile(plugin, content, 0o644))
	return plugin, t.TempDir()
}

func diagnoseBridge(t *testing.T, repo string) *adapterprotocol.DiagnoseIssue {
	t.Helper()
	res, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)
	return bridgeIssue(t, res.Issues)
}

// TestDiagnose_OutdatedBridgeIsRefreshedByItsFix uses the plugin ox v0.8.0
// shipped, byte for byte.
// Failure prevented: ox doctor calling a plugin from an older ox healthy, so
// fixes shipped in the plugin never reach anyone who only upgrades.
func TestDiagnose_OutdatedBridgeIsRefreshedByItsFix(t *testing.T) {
	old, err := os.ReadFile(filepath.Join("testdata", "ox-bridge-v0.8.0.ts"))
	require.NoError(t, err)
	plugin, repo := seedInstalledPlugin(t, old)

	issue := diagnoseBridge(t, repo)
	require.NotNil(t, issue, "a plugin from an older ox must be reported")
	assert.Equal(t, "amp:bridge-plugin-outdated", issue.Slug)
	assert.Equal(t, "warning", issue.Severity)
	assert.Contains(t, issue.Detail, plugin)
	assert.Equal(t, "ox integrate install --amp", issue.Fix)
	assert.Equal(t, []string{"ox", "integrate", "install", "--amp"}, issue.FixArgv)
	assert.True(t, issue.FixSafe, "ox doctor --fix must refresh it")

	_, err = handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)
	assert.Nil(t, diagnoseBridge(t, repo), "the fix must resolve the finding")

	// outside a repository the install cannot run, so it is only shown
	require.NoError(t, os.WriteFile(plugin, old, 0o644))
	issue = diagnoseBridge(t, "")
	require.NotNil(t, issue)
	assert.Empty(t, issue.FixArgv)
}

// TestUnrecognizedBridge_IsNeverReplaced: content ox never shipped is the
// coworker's edit or a newer ox's plugin, and this binary cannot tell which.
// Failure prevented: any install route (ox init, or the amp:hooks-missing repair
// under ox doctor --fix) discarding an edit or downgrading the plugin.
func TestUnrecognizedBridge_IsNeverReplaced(t *testing.T) {
	edited := append([]byte("// my change\n"), oxBridgePluginSrc...)
	plugin, repo := seedInstalledPlugin(t, edited)

	issue := diagnoseBridge(t, repo)
	require.NotNil(t, issue, "a plugin that differs from this ox's must be reported")
	assert.Equal(t, "amp:bridge-plugin-unrecognized", issue.Slug)
	assert.Equal(t, "info", issue.Severity, "a deliberate edit is not a problem to nag about")
	assert.False(t, issue.FixSafe)
	assert.Empty(t, issue.FixArgv)
	assert.Contains(t, issue.Detail, plugin)

	// AGENTS.md has no prime line, so this is the install amp:hooks-missing runs
	params := adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"}
	resp, err := handleInstallHooks(params)
	require.NoError(t, err)
	assert.True(t, resp.Installed)
	assert.NotContains(t, resp.FilesWritten, plugin)
	assert.FileExists(t, filepath.Join(repo, "AGENTS.md"), "the rest of the install still happens")
	got, err := os.ReadFile(plugin)
	require.NoError(t, err)
	assert.Equal(t, edited, got, "install must leave the edited plugin alone")

	// the shown fix: delete the file, then install
	require.NoError(t, os.Remove(plugin))
	_, err = handleInstallHooks(params)
	require.NoError(t, err)
	assert.Nil(t, diagnoseBridge(t, repo))
}

// TestShippedBridgePluginDigests_EndsWithEmbeddedPlugin fails when ox-bridge.ts
// changes without its digest being recorded.
// Failure prevented: the next ox treating this plugin as a coworker's edit and
// never refreshing it.
func TestShippedBridgePluginDigests_EndsWithEmbeddedPlugin(t *testing.T) {
	require.NotEmpty(t, shippedBridgePluginDigests)
	assert.Equal(t, bridgePluginDigest(oxBridgePluginSrc),
		shippedBridgePluginDigests[len(shippedBridgePluginDigests)-1],
		"ox-bridge.ts changed: append its SHA-256 to shippedBridgePluginDigests in plugin_embed.go, "+
			"and keep the earlier entries, so ox doctor can still refresh installs of them")
}

func withCRLF(src []byte) []byte { return bytes.ReplaceAll(src, []byte("\n"), []byte("\r\n")) }

// TestBridgeWithCRLF_IsStillOxsOwn: before .gitattributes pinned the plugin to
// LF, an ox built from a Windows checkout embedded and installed it with CRLF.
// Failure prevented: that untouched copy reading as an edit, so nothing ever
// refreshes it.
func TestBridgeWithCRLF_IsStillOxsOwn(t *testing.T) {
	old, err := os.ReadFile(filepath.Join("testdata", "ox-bridge-v0.8.0.ts"))
	require.NoError(t, err)
	plugin, repo := seedInstalledPlugin(t, withCRLF(old))
	params := adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"}

	issue := diagnoseBridge(t, repo)
	require.NotNil(t, issue)
	assert.Equal(t, "amp:bridge-plugin-outdated", issue.Slug)
	_, err = handleInstallHooks(params)
	require.NoError(t, err)
	got, err := os.ReadFile(plugin)
	require.NoError(t, err)
	assert.Equal(t, oxBridgePluginSrc, got, "install must refresh it")

	// this ox's plugin, differing only in line endings, is not outdated
	require.NoError(t, os.WriteFile(plugin, withCRLF(oxBridgePluginSrc), 0o644))
	assert.Nil(t, diagnoseBridge(t, repo))

	// a real edit is still kept
	edited := withCRLF(append([]byte("// my change\n"), old...))
	require.NoError(t, os.WriteFile(plugin, edited, 0o644))
	issue = diagnoseBridge(t, repo)
	require.NotNil(t, issue)
	assert.Equal(t, "amp:bridge-plugin-unrecognized", issue.Slug)
	_, err = handleInstallHooks(params)
	require.NoError(t, err)
	got, err = os.ReadFile(plugin)
	require.NoError(t, err)
	assert.Equal(t, edited, got)
}

// TestInstall_UnreadableBridgeLeavesAgentsMDAlone uses a directory where the
// plugin belongs, which cannot be read as a file on any platform.
// Failure prevented: a failed install leaving an AGENTS.md edit that ox init
// neither reports nor stages.
func TestInstall_UnreadableBridgeLeavesAgentsMDAlone(t *testing.T) {
	plugin, repo := seedInstalledPlugin(t, nil)
	require.NoError(t, os.Remove(plugin))
	require.NoError(t, os.Mkdir(plugin, 0o755))
	agents := filepath.Join(repo, "AGENTS.md")
	before := []byte("# Mine\n")
	require.NoError(t, os.WriteFile(agents, before, 0o644))

	_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.Error(t, err)
	after, err := os.ReadFile(agents)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

package main

import (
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

func keptCopies(t *testing.T, plugin string) []string {
	t.Helper()
	kept, err := filepath.Glob(plugin + ".*.bak")
	require.NoError(t, err)
	return kept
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
	assert.Empty(t, keptCopies(t, plugin), "a file ox itself shipped needs no backup")

	// outside a repository the install cannot run, so it is only shown
	require.NoError(t, os.WriteFile(plugin, old, 0o644))
	issue = diagnoseBridge(t, "")
	require.NotNil(t, issue)
	assert.Empty(t, issue.FixArgv)
}

// TestDiagnose_UnrecognizedBridgeIsNeverAutoReplaced: content ox never shipped
// is the coworker's edit or a newer ox's plugin, and diagnose cannot tell which.
// Failures prevented: `ox doctor --fix` discarding an edit or downgrading the
// plugin, and an install that destroys the only copy of an edit.
func TestDiagnose_UnrecognizedBridgeIsNeverAutoReplaced(t *testing.T) {
	edited := append([]byte("// my change\n"), oxBridgePluginSrc...)
	plugin, repo := seedInstalledPlugin(t, edited)

	issue := diagnoseBridge(t, repo)
	require.NotNil(t, issue, "a plugin that differs from this ox's must be reported")
	assert.Equal(t, "amp:bridge-plugin-unrecognized", issue.Slug)
	assert.Equal(t, "info", issue.Severity, "a deliberate edit is not a problem to nag about")
	assert.False(t, issue.FixSafe)
	assert.Empty(t, issue.FixArgv, "ox doctor must not run the replacement, even with --yes")
	assert.Equal(t, "ox integrate install --amp", issue.Fix)

	// every install route (init, integrate, doctor's hook checks) keeps a copy
	params := adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"}
	for range 2 {
		_, err := handleInstallHooks(params)
		require.NoError(t, err)
	}
	assert.Nil(t, diagnoseBridge(t, repo))
	kept := keptCopies(t, plugin)
	require.Len(t, kept, 1, "one copy of the edit, and none of the plugin ox wrote")
	got, err := os.ReadFile(kept[0])
	require.NoError(t, err)
	assert.Equal(t, edited, got)

	// a later, different edit must not overwrite the first copy
	require.NoError(t, os.WriteFile(plugin, []byte("// another change\n"), 0o644))
	_, err = handleInstallHooks(params)
	require.NoError(t, err)
	assert.Len(t, keptCopies(t, plugin), 2)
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

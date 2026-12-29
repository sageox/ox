package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain points the home directory at a throwaway sandbox for the whole
// package. handleInstallHooks writes the bridge plugin user-globally, so a test
// that forgets t.Setenv("HOME", ...) would otherwise overwrite the developer's
// real ox-bridge.ts in Amp's plugin dir with whatever branch is under test.
// Failure prevented: `make test` silently replacing a working Amp install.
func TestMain(m *testing.M) {
	sandbox, err := os.MkdirTemp("", "ox-adapter-amp-home-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "ox-adapter-amp tests: cannot create home sandbox: %v\n", err)
		os.Exit(1)
	}
	// USERPROFILE is what os.UserHomeDir reads on Windows.
	_ = os.Setenv("HOME", sandbox)
	_ = os.Setenv("USERPROFILE", sandbox)
	// The plugin follows XDG_CONFIG_HOME ahead of HOME. Unset rather than point
	// into the sandbox, so each test's t.Setenv("HOME", ...) still gives it a
	// plugin dir of its own; tests that need XDG_CONFIG_HOME set it themselves.
	_ = os.Unsetenv("XDG_CONFIG_HOME")

	// Fail fast, before any test runs, if the redirect did not take on this
	// platform: the bridge plugin must resolve inside the sandbox.
	bridge, err := userBridgePluginPath()
	if err != nil || !strings.HasPrefix(bridge, sandbox+string(filepath.Separator)) {
		fmt.Fprintf(os.Stderr,
			"ox-adapter-amp tests: bridge plugin resolves to %q (err=%v), outside home sandbox %s; refusing to run\n",
			bridge, err, sandbox)
		_ = os.RemoveAll(sandbox)
		os.Exit(1)
	}

	code := m.Run()
	_ = os.RemoveAll(sandbox)
	os.Exit(code)
}

// TestAmpMarkers_AreUniqueToAmp guards the #527 fix: Amp must not share
// marker strings with Pi (both write AGENTS.md). A shared marker causes
// the second adapter's install to silently no-op via the other's idempotency
// check, hiding bugs and confusing uninstall.
// Failure prevented: Pi+Amp co-install collapsing to one block or wrong ownership.
func TestAmpMarkers_AreUniqueToAmp(t *testing.T) {
	assert.NotEqual(t, "<!-- ox:prime:start -->", ampPrimeMarkerStart,
		"Amp must use a unique marker pair, not the generic legacy pair")
	assert.Contains(t, ampPrimeMarkerStart, "amp",
		"Amp's unique marker should name amp so cross-adapter collisions are visually obvious")
	// sanity: amp's current marker must also differ from pi's unique marker
	assert.NotEqual(t, "<!-- ox:prime:pi:start -->", ampPrimeMarkerStart,
		"Amp and Pi must not share a marker")
}

func TestAmpHooksRejectEscapingSymlink(t *testing.T) {
	repo := t.TempDir()
	target := filepath.Join(t.TempDir(), "private.md")
	require.NoError(t, os.WriteFile(target, []byte("private\n"), 0600))
	before, err := os.Stat(target)
	require.NoError(t, err)
	if err := os.Symlink(target, filepath.Join(repo, "AGENTS.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	params := adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"}
	_, err = handleInstallHooks(params)
	require.Error(t, err)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "private\n", string(data))

	content := "private\n\n" + ampPrimeBlock + "\n"
	require.NoError(t, os.WriteFile(target, []byte(content), 0600))
	status, err := handleCheckHooks(params)
	require.NoError(t, err)
	assert.False(t, status.Installed)
	_, err = handleUninstallHooks(params)
	require.Error(t, err)
	data, err = os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, content, string(data))
	after, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, before.Mode(), after.Mode())
}

func TestAmpInstall_IdempotentForCurrentMarker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())

	_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: dir, Scope: "project"})
	require.NoError(t, err)
	_, err = handleInstallHooks(adapterprotocol.HookParams{RepoRoot: dir, Scope: "project"})
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(data), ampPrimeMarkerStart))
}

// TestAmpInstall_IdempotentForLegacyMarker confirms a pre-#527 Amp install
// (generic markers) is recognized so a fresh install doesn't stack a second
// block alongside the legacy one.
func TestAmpInstall_IdempotentForLegacyMarker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	agentsPath := filepath.Join(dir, "AGENTS.md")

	seed := ampLegacyPrimeMarkerStart + "\nold block\n" + ampLegacyPrimeMarkerEnd + "\n"
	require.NoError(t, os.WriteFile(agentsPath, []byte(seed), 0644))

	_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: dir, Scope: "project"})
	require.NoError(t, err)

	data, err := os.ReadFile(agentsPath)
	require.NoError(t, err)
	content := string(data)
	assert.Contains(t, content, ampLegacyPrimeMarkerStart)
	assert.NotContains(t, content, ampPrimeMarkerStart)
}

func TestAmpUninstall_RemovesCurrentAndLegacyBlocks(t *testing.T) {
	dir := t.TempDir()
	agentsPath := filepath.Join(dir, "AGENTS.md")

	content := ampPrimeMarkerStart + "\ncurrent\n" + ampPrimeMarkerEnd + "\n\n" +
		ampLegacyPrimeMarkerStart + "\nlegacy\n" + ampLegacyPrimeMarkerEnd + "\n"
	require.NoError(t, os.WriteFile(agentsPath, []byte(content), 0644))

	_, err := handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: dir, Scope: "project"})
	require.NoError(t, err)

	if data, readErr := os.ReadFile(agentsPath); readErr == nil {
		got := string(data)
		assert.NotContains(t, got, ampPrimeMarkerStart)
		assert.NotContains(t, got, ampLegacyPrimeMarkerStart)
	}
}

// TestAmpInstall_WritesUserBridgePlugin guards the new architecture:
// install-hooks writes the embedded plugin to ~/.config/amp/plugins/
// once per machine, regardless of which project triggered the install.
// Failure prevented: silent regression to the old "marker-only" install
// that leaves users with a broken adapter (Amp persists no transcripts
// on its own; the bridge is the only source of session data).
func TestAmpInstall_WritesUserBridgePlugin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())

	resp, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: dir, Scope: "project"})
	require.NoError(t, err)
	require.True(t, resp.Installed)

	bridge, err := userBridgePluginPath()
	require.NoError(t, err)
	data, err := os.ReadFile(bridge)
	require.NoError(t, err, "user-global bridge plugin must be written")
	assert.Equal(t, oxBridgePluginSrc, data)
	assert.Contains(t, resp.FilesWritten, bridge)
}

// TestAmpUninstall_PreservesUserBridgePlugin protects the multi-project
// invariant: removing the marker from project A must NOT delete the
// user-global plugin, because project B on the same machine may still
// rely on it. Failure prevented: cross-project breakage on uninstall.
func TestAmpUninstall_PreservesUserBridgePlugin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())

	_, err := handleInstallHooks(adapterprotocol.HookParams{RepoRoot: dir, Scope: "project"})
	require.NoError(t, err)
	bridge, err := userBridgePluginPath()
	require.NoError(t, err)
	require.FileExists(t, bridge)

	_, err = handleUninstallHooks(adapterprotocol.HookParams{RepoRoot: dir, Scope: "project"})
	require.NoError(t, err)
	assert.FileExists(t, bridge, "user-global bridge plugin must survive project uninstall")
}

// TestAmpHooks_InstallCheckAndDiagnoseAgree covers sageox/ox#2408: Amp is ready
// when AGENTS.md carries any prime instruction AND the bridge plugin exists.
// Failures prevented: a ready repository reported as not installed until a
// redundant block lands in the tracked AGENTS.md, and a committed block with no
// plugin reported as installed although no session can be recorded.
func TestAmpHooks_InstallCheckAndDiagnoseAgree(t *testing.T) {
	// spelled out: the constant lives in package main of cmd/ox
	universal := "# Agents\n\n<!-- ox:prime --> Run SageOx `ox agent prime` on session start\n"
	legacy := ampLegacyPrimeMarkerStart + "\nold block\n" + ampLegacyPrimeMarkerEnd + "\n"

	tests := []struct {
		name            string
		agents          string
		plugin          bool
		installedBefore bool
		hooksMissing    bool // diagnose raises amp:hooks-missing before install
		installAddsAmp  bool
	}{
		{name: "universal line with plugin", agents: universal, plugin: true, installedBefore: true},
		{name: "universal line without plugin", agents: universal},
		{name: "Amp block with plugin", agents: ampPrimeBlock + "\n", plugin: true, installedBefore: true},
		{name: "Amp block without plugin", agents: ampPrimeBlock + "\n"},
		{name: "pre-#527 block with plugin", agents: legacy, plugin: true, installedBefore: true},
		{name: "no prime instruction with plugin", agents: "# Agents\n", plugin: true, hooksMissing: true, installAddsAmp: true},
		{name: "no prime instruction without plugin", agents: "# Agents\n", hooksMissing: true, installAddsAmp: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home, repo := t.TempDir(), t.TempDir()
			setHome(t, home)
			unsetEnv(t, "XDG_CONFIG_HOME")
			agentsPath := filepath.Join(repo, "AGENTS.md")
			require.NoError(t, os.WriteFile(agentsPath, []byte(tt.agents), 0o644))
			if tt.plugin {
				seedPlugin(t, pluginUnder(filepath.Join(home, ".config")))
			}
			params := adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"}

			status, err := handleCheckHooks(params)
			require.NoError(t, err)
			assert.Equal(t, tt.installedBefore, status.Installed, "check before install")
			assert.Equal(t, tt.hooksMissing, hasIssue(t, repo, "amp:hooks-missing"), "diagnose before install")

			// twice: doctor --fix reruns install, and must not grow the file
			for i := range 2 {
				resp, err := handleInstallHooks(params)
				require.NoError(t, err)
				// ox init stages every reported path, so an AGENTS.md this
				// install left alone would drag the person's own edits along
				assert.Equal(t, tt.installAddsAmp && i == 0, slices.Contains(resp.FilesWritten, agentsPath),
					"install %d reports AGENTS.md only when it wrote it", i+1)
			}
			got, err := os.ReadFile(agentsPath)
			require.NoError(t, err)
			if tt.installAddsAmp {
				assert.Equal(t, 1, strings.Count(string(got), ampPrimeMarkerStart))
			} else {
				assert.Equal(t, tt.agents, string(got), "install must leave a primed AGENTS.md alone")
			}

			status, err = handleCheckHooks(params)
			require.NoError(t, err)
			assert.True(t, status.Installed, "check after install")
			assert.False(t, hasIssue(t, repo, "amp:hooks-missing"), "diagnose after install")
		})
	}
}

func hasIssue(t *testing.T, repo, slug string) bool {
	t.Helper()
	res, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)
	for _, issue := range res.Issues {
		if issue.Slug == slug {
			return true
		}
	}
	return false
}

// TestAmpCheck_PluginPathIsDirectory: Amp cannot load a directory.
// Failure prevented: check calling Amp ready while diagnose reports the same
// path as unreadable.
func TestAmpCheck_PluginPathIsDirectory(t *testing.T) {
	home, repo := t.TempDir(), t.TempDir()
	setHome(t, home)
	unsetEnv(t, "XDG_CONFIG_HOME")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte(ampPrimeBlock), 0o644))
	require.NoError(t, os.MkdirAll(pluginUnder(filepath.Join(home, ".config")), 0o755))

	status, err := handleCheckHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)
	assert.False(t, status.Installed)
}

// TestAmpCheck_BlockWithoutPluginIsRemovable: a cloned repository can carry the
// Amp block on a machine with no plugin.
// Failure prevented: `ox integrate uninstall --all` finding nothing to remove
// and leaving the block, because Amp is not ready there.
func TestAmpCheck_BlockWithoutPluginIsRemovable(t *testing.T) {
	for name, tt := range map[string]struct {
		agents string
		want   bool
	}{
		"Amp block":      {ampPrimeBlock + "\n", true},
		"universal line": {"<!-- ox:prime --> Run `ox agent prime`\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			setHome(t, t.TempDir())
			unsetEnv(t, "XDG_CONFIG_HOME")
			repo := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte(tt.agents), 0o644))

			status, err := handleCheckHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
			require.NoError(t, err)
			assert.False(t, status.Installed)
			assert.Equal(t, tt.want, status.HasOwnedHooks)
		})
	}
}

// TestAmpCheck_NoHomeDirectory: with no home there is nowhere Amp could load
// the plugin from.
// Failure prevented: check calling Amp ready on a machine that cannot record.
func TestAmpCheck_NoHomeDirectory(t *testing.T) {
	setHome(t, "")
	unsetEnv(t, "XDG_CONFIG_HOME")
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte(ampPrimeBlock), 0o644))

	status, err := handleCheckHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)
	assert.False(t, status.Installed)
	assert.True(t, status.HasOwnedHooks)
}

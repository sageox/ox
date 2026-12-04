package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The rules file is optional for Codex, so every way of failing to read,
// write or remove it must come back as an error that names the path, never
// as a silent success. Failure prevented: init reports the rules as installed
// (and stages them) when nothing was written, or uninstall claims a removal
// that did not happen.

// skipUnlessPOSIXPermissions skips tests that rely on a directory's mode
// refusing writes: Windows ignores those bits and root bypasses them.
func skipUnlessPOSIXPermissions(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("directory modes do not refuse writes on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
}

// lockDir makes dir read-only for the rest of the test and restores it, so
// t.TempDir can still clean up.
func lockDir(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

func TestEscapesScope_APathOutsideTheRootEscapes(t *testing.T) {
	root := t.TempDir()

	escaped, err := escapesScope(root, filepath.Join(filepath.Dir(root), "elsewhere", codexRulesFile))

	require.NoError(t, err)
	assert.True(t, escaped)
}

func TestResolveRulesPath_EmptyRepoRootUsesTheWorkingDirectory(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	// macOS reports /private/var for a /var temp dir, so compare what Getwd says
	wd, err := os.Getwd()
	require.NoError(t, err)

	path, root, err := resolveRulesPath("", "project")

	require.NoError(t, err)
	assert.Equal(t, wd, root)
	assert.Equal(t, rulesPath(wd), path)
}

// A .codex that is a file, not a directory, cannot hold rules. Both install
// and uninstall must say so instead of treating the path as absent.
func TestRules_ACodexFileInsteadOfADirectoryIsAnError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a file used as a directory as not found")
	}
	repoRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoRoot, codexProjectPath), []byte("not a dir"), 0o644))

	path, err := installRules(repoRoot, "project")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "checking")
	assert.Empty(t, path)

	path, err = uninstallRules(repoRoot, "project")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "checking")
	assert.Empty(t, path)
}

func TestRules_ARulesPathThatIsADirectoryIsAnError(t *testing.T) {
	repoRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(rulesPath(repoRoot), 0o755))

	path, err := installRules(repoRoot, "project")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading")
	assert.Empty(t, path)

	path, err = uninstallRules(repoRoot, "project")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading")
	assert.Empty(t, path)
	assert.DirExists(t, rulesPath(repoRoot))
}

func TestUninstallRules_NothingToRemoveIsNotAnError(t *testing.T) {
	repoRoot := t.TempDir()

	path, err := uninstallRules(repoRoot, "project")

	require.NoError(t, err)
	assert.Empty(t, path)
}

func TestUninstallRules_UserScopeWithoutAHomeIsAnError(t *testing.T) {
	t.Chdir(t.TempDir())
	isolateHome(t)
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")

	path, err := uninstallRules("", "user")

	require.Error(t, err)
	assert.Empty(t, path)
}

func TestInstallRules_ReportsADirectoryItCannotCreate(t *testing.T) {
	skipUnlessPOSIXPermissions(t)
	repoRoot := t.TempDir()
	codexDir := filepath.Join(repoRoot, codexProjectPath)
	require.NoError(t, os.Mkdir(codexDir, 0o755))
	lockDir(t, codexDir)

	path, err := installRules(repoRoot, "project")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "creating")
	assert.Empty(t, path)
}

func TestInstallRules_ReportsAFileItCannotWrite(t *testing.T) {
	skipUnlessPOSIXPermissions(t)
	repoRoot := t.TempDir()
	dir := filepath.Dir(rulesPath(repoRoot))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	lockDir(t, dir)

	path, err := installRules(repoRoot, "project")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "writing")
	assert.Empty(t, path)
	assert.NoFileExists(t, rulesPath(repoRoot))
}

func TestUninstallRules_ReportsAFileItCannotRemove(t *testing.T) {
	skipUnlessPOSIXPermissions(t)
	repoRoot := t.TempDir()
	installProject(t, repoRoot)
	lockDir(t, filepath.Dir(rulesPath(repoRoot)))

	path, err := uninstallRules(repoRoot, "project")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "removing")
	assert.Empty(t, path)
	assert.FileExists(t, rulesPath(repoRoot))
}

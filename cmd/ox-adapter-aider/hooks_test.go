package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAiderHooksRejectEscapingSymlink(t *testing.T) {
	for _, relative := range []bool{false, true} {
		name := "absolute"
		if relative {
			name = "relative"
		}
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			target := filepath.Join(t.TempDir(), "private.md")
			require.NoError(t, os.WriteFile(target, []byte("private\n"), 0600))
			before, err := os.Stat(target)
			require.NoError(t, err)

			linkTarget := target
			if relative {
				linkTarget, err = filepath.Rel(repo, target)
				require.NoError(t, err)
			}
			if err := os.Symlink(linkTarget, filepath.Join(repo, "CONVENTIONS.md")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}

			params := adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"}
			_, err = handleInstallHooks(params)
			require.Error(t, err)
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, "private\n", string(data))

			content := "private\n\n" + aiderPrimeBlock + "\n"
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
		})
	}
}

func TestAiderHooksPreserveInRepoSymlink(t *testing.T) {
	repo := t.TempDir()
	target := filepath.Join(repo, "instructions.md")
	require.NoError(t, os.WriteFile(target, []byte("project rules\n"), 0600))
	before, err := os.Stat(target)
	require.NoError(t, err)

	link := filepath.Join(repo, "CONVENTIONS.md")
	if err := os.Symlink("instructions.md", link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	params := adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"}
	_, err = handleInstallHooks(params)
	require.NoError(t, err)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Contains(t, string(data), aiderPrimeBlock)

	status, err := handleCheckHooks(params)
	require.NoError(t, err)
	assert.True(t, status.Installed)

	_, err = handleUninstallHooks(params)
	require.NoError(t, err)
	data, err = os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "project rules\n", string(data))

	resolved, err := os.Readlink(link)
	require.NoError(t, err)
	assert.Equal(t, "instructions.md", resolved)
	after, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, before.Mode(), after.Mode())
}

func TestAiderHooksLifecycle(t *testing.T) {
	repo := t.TempDir()
	params := adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"}

	status, err := handleCheckHooks(params)
	require.NoError(t, err)
	assert.False(t, status.Installed)

	// Uninstall when CONVENTIONS.md does not exist is a no-op.
	res, err := handleUninstallHooks(params)
	require.NoError(t, err)
	assert.True(t, res.Uninstalled)

	// Install creates CONVENTIONS.md and is idempotent.
	installRes, err := handleInstallHooks(params)
	require.NoError(t, err)
	assert.True(t, installRes.Installed)

	status, err = handleCheckHooks(params)
	require.NoError(t, err)
	assert.True(t, status.Installed)

	// Uninstall removes empty CONVENTIONS.md.
	res, err = handleUninstallHooks(params)
	require.NoError(t, err)
	assert.True(t, res.Uninstalled)
	_, err = os.Stat(filepath.Join(repo, "CONVENTIONS.md"))
	assert.True(t, os.IsNotExist(err))
}

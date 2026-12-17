package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/errkind"
	"github.com/stretchr/testify/require"
)

func TestResolveMurmurTarget_UsesClonedLedgerFromMainCheckout(t *testing.T) {
	if testing.Short() {
		t.Skip("short: creates a Git worktree")
	}
	t.Setenv(config.EnvProjectRoot, "")
	const endpointURL = "http://127.0.0.1:1"
	t.Setenv(endpoint.EnvVar, endpointURL)
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	const repoID = "repo_murmur_worktree"
	main, worktree := setupPreInitMurmurWorktree(t, repoID, endpointURL)
	t.Chdir(worktree)
	projectRoot, err := findProjectRoot()
	require.NoError(t, err)
	require.Equal(t, resolvePathForCompare(worktree), projectRoot)

	_, err = resolveMurmurTarget(projectRoot, "ledger")
	require.Equal(t, errkind.NotInitialized, errkind.Of(err), "an unregistered worktree may not queue before cloning")

	ledgerPath := config.DefaultLedgerPath(repoID, endpoint.GetForProject(main))
	require.NoError(t, os.MkdirAll(ledgerPath, 0o755))
	initGitRepo(t, ledgerPath)
	target, err := resolveMurmurTarget(projectRoot, "ledger")
	require.NoError(t, err)
	require.Equal(t, ledgerPath, target.path)
	require.False(t, target.waitingForLedger)
	require.Equal(t, resolvePathForCompare(main), resolvePathForCompare(target.daemonRoot))

	// The main checkout's configured Ledger wins over the default path, while
	// both are cloned, and is still used once the default is gone.
	custom := filepath.Join(t.TempDir(), "custom-ledger")
	require.NoError(t, os.Mkdir(custom, 0o755))
	initGitRepo(t, custom)
	require.NoError(t, config.SaveLocalConfig(main, &config.LocalConfig{Ledger: &config.LedgerConfig{Path: custom}}))
	for _, defaultExists := range []bool{true, false} {
		if !defaultExists {
			require.NoError(t, os.RemoveAll(ledgerPath))
		}
		target, err = resolveMurmurTarget(projectRoot, "ledger")
		require.NoError(t, err)
		require.Equal(t, custom, target.path, "default Ledger present: %v", defaultExists)
		require.Equal(t, resolvePathForCompare(main), resolvePathForCompare(target.daemonRoot))
	}
}

func setupPreInitMurmurWorktree(t *testing.T, repoID, endpointURL string) (main, worktree string) {
	t.Helper()
	parent := t.TempDir()
	main = filepath.Join(parent, "main")
	require.NoError(t, os.Mkdir(main, 0o755))
	initGitRepo(t, main)
	// Use a sibling checkout so project discovery cannot walk up to main.
	worktree = filepath.Join(parent, "pre-init")
	gitOK(t, main, "worktree", "add", "--detach", worktree)
	require.NoError(t, config.SaveProjectConfig(main, &config.ProjectConfig{RepoID: repoID, Endpoint: endpointURL}))
	gitOK(t, main, "add", ".sageox")
	gitOK(t, main, "commit", "-m", "initialize SageOx")
	require.False(t, config.IsInitialized(worktree))
	return main, worktree
}

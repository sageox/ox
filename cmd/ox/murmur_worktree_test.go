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
	t.Setenv(endpoint.EnvVar, "http://127.0.0.1:1")
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	parent := t.TempDir()
	main := filepath.Join(parent, "main")
	require.NoError(t, os.Mkdir(main, 0o755))
	initGitRepo(t, main)
	// Use a sibling checkout so project discovery cannot walk up to main.
	worktree := filepath.Join(parent, "pre-init")
	gitOK(t, main, "worktree", "add", "--detach", worktree)
	const repoID = "repo_murmur_worktree"
	require.NoError(t, config.SaveProjectConfig(main, &config.ProjectConfig{RepoID: repoID}))
	gitOK(t, main, "add", ".sageox")
	gitOK(t, main, "commit", "-m", "initialize SageOx")
	require.False(t, config.IsInitialized(worktree))
	t.Chdir(worktree)
	projectRoot, err := findProjectRoot()
	require.NoError(t, err)
	require.Equal(t, resolvePathForCompare(worktree), projectRoot)

	_, _, err = resolveMurmurTarget(projectRoot, "ledger")
	require.Equal(t, errkind.NotInitialized, errkind.Of(err), "an unregistered worktree may not queue before cloning")

	ledgerPath := config.DefaultLedgerPath(repoID, endpoint.GetForProject(main))
	require.NoError(t, os.MkdirAll(ledgerPath, 0o755))
	initGitRepo(t, ledgerPath)
	got, waiting, err := resolveMurmurTarget(projectRoot, "ledger")
	require.NoError(t, err)
	require.Equal(t, ledgerPath, got)
	require.False(t, waiting)
}

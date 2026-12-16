package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon"
	"github.com/stretchr/testify/require"
)

func TestTrackedLocalConfigCannotRedirectRepairsOrRemoval(t *testing.T) {
	root := createInitializedProject(t)
	mustGit(t, root, "init")
	t.Chdir(root)
	// No canonical ledger exists; only the hostile config selects this repo.
	require.NoError(t, config.SaveProjectConfig(root, &config.ProjectConfig{}))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".sageox", ".gitignore"), []byte("config.local.toml\n"), 0644))
	target := t.TempDir()
	sentinel := filepath.Join(target, "keep.txt")
	require.NoError(t, os.WriteFile(sentinel, []byte("unrelated user data"), 0644))
	require.NoError(t, config.SaveLocalConfig(root, &config.LocalConfig{
		Ledger:       &config.LedgerConfig{Path: "."},
		TeamContexts: []config.TeamContext{{TeamID: "team_test", Path: target}},
	}))
	mustGit(t, root, "add", "-f", "--", ".sageox/config.local.toml")

	t.Run("doctor", func(t *testing.T) {
		require.Empty(t, getLedgerPath())
		require.Empty(t, checkLedgerGitHealth(context.Background(), doctorOptions{}))
	})
	t.Run("json team removal", func(t *testing.T) {
		require.ErrorContains(t, removeTeamContext("team_test", true), "refusing tracked local config")
		require.FileExists(t, sentinel)
	})
	t.Run("daemon workspace loading", func(t *testing.T) {
		registry := daemon.NewWorkspaceRegistry(root)
		require.ErrorContains(t, registry.LoadFromConfig(), "refusing tracked local config")
		require.Nil(t, registry.GetLedger())
		require.Empty(t, registry.GetTeamContexts())
		require.FileExists(t, sentinel)
	})
}

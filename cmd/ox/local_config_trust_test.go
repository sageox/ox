package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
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
		require.ErrorContains(t, removeTeamContext("team_test", true), "team context not found")
		require.FileExists(t, sentinel)
	})
	t.Run("daemon workspace loading", func(t *testing.T) {
		registry := daemon.NewWorkspaceRegistry(root, filepath.Base(root))
		require.ErrorContains(t, registry.LoadFromConfig(), "refusing tracked local config")
		require.Nil(t, registry.GetLedger())
		require.Empty(t, registry.GetTeamContexts())
		require.FileExists(t, sentinel)
	})
	t.Run("staged deletion", func(t *testing.T) {
		mustGit(t, root, "-c", "commit.gpgsign=false", "commit", "-m", "tracked local config")
		mustGit(t, root, "rm", "--cached", "--", ".sageox/config.local.toml")
		require.ErrorContains(t, removeTeamContext("team_test", true), "team context not found")
		require.FileExists(t, sentinel)
	})
}

func TestStatusRejectsUntrustedLocalConfig(t *testing.T) {
	isolateStatusTestAuth(t)
	t.Setenv("SAGEOX_TOKEN", "")
	for _, source := range []string{"tracked", "symlinked"} {
		t.Run(source, func(t *testing.T) {
			if source == "symlinked" && runtime.GOOS == "windows" {
				t.Skip("symlinks require elevated privileges on Windows")
			}
			root := createInitializedProjectWithConfig(t, &config.ProjectConfig{})
			mustGit(t, root, "init")
			t.Chdir(root)
			configPath := filepath.Join(root, ".sageox", "config.local.toml")
			if source == "tracked" {
				require.NoError(t, config.SaveLocalConfig(root, &config.LocalConfig{}))
				mustGit(t, root, "add", "-f", "--", configPath)
			} else {
				target := filepath.Join(t.TempDir(), "config.local.toml")
				require.NoError(t, os.WriteFile(target, []byte("[ledger]\npath = '.'\n"), 0600))
				require.NoError(t, os.Symlink(target, configPath))
			}
			for _, mode := range []string{"text", "json"} {
				t.Run(mode, func(t *testing.T) {
					oldJSONFlag := statusJSONFlag
					statusJSONFlag = mode == "json"
					t.Cleanup(func() { statusJSONFlag = oldJSONFlag })
					var err error
					require.NotPanics(t, func() { err = statusCmd.RunE(statusCmd, nil) })
					require.ErrorContains(t, err, "load local config")
					require.ErrorContains(t, err, "refusing "+source+" local config")
				})
			}
		})
	}
}

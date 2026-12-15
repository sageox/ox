//go:build darwin || linux || freebsd

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/testguard"
	"github.com/stretchr/testify/require"
)

// An older worktree has no repo ID. Its first murmur must wake the registered
// checkout's daemon, and notes queued through a path alias must still publish.
func TestMurmurFromPreInitWorktreeRoutesToOwnerDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("short: builds ox and starts a real daemon")
	}
	oxBin := testguard.BuildOxBinary(t, filepath.Dir(filepath.Dir(packageDir)))
	// Keep daemon socket paths within the Unix socket address limit.
	runtimeDir, err := os.MkdirTemp("/tmp", "ox-murmur-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })
	home := t.TempDir()
	configHome := filepath.Join(home, "config")
	require.NoError(t, os.Mkdir(configHome, 0o700)) // the daemon viability probe needs a writable config parent
	dataHome := filepath.Join(home, "data")
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	main, worktree := setupPreInitMurmurWorktree(t, filepath.Base(runtimeDir), "http://127.0.0.1:1")
	ledgerPath := config.DefaultLedgerPath(filepath.Base(runtimeDir), "http://127.0.0.1:1")
	require.NoError(t, os.MkdirAll(ledgerPath, 0o755))
	initGitRepo(t, ledgerPath)
	require.NoError(t, config.SaveLocalConfig(main, &config.LocalConfig{Ledger: &config.LedgerConfig{Path: ledgerPath}}))
	remote := filepath.Join(t.TempDir(), "ledger.git")
	cloneBareRemote(t, ledgerPath, remote)
	gitOK(t, ledgerPath, "remote", "add", "origin", remote)
	gitOK(t, ledgerPath, "push", "--set-upstream", "origin", "HEAD")

	env := []string{
		"HOME=" + home,
		"USER=" + filepath.Base(runtimeDir),
		"XDG_CONFIG_HOME=" + configHome,
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
		"XDG_DATA_HOME=" + dataHome,
		"XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"XDG_RUNTIME_DIR=" + runtimeDir,
		"OX_XDG_ENABLE=1", "SAGEOX_DAEMON=true", "OX_NO_DAEMON=0",
		"SAGEOX_ENDPOINT=http://127.0.0.1:1",
		"HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1,localhost",
	}
	killTestDaemons(t, oxBin)
	testguard.StopDaemonCleanup(t, oxBin, worktree, env)
	testguard.StopDaemonCleanup(t, oxBin, main, env)

	out, code, _ := testguard.RunOx(t, oxBin, worktree, env, "murmur", "cold-start note")
	require.Zero(t, code, "%s", out)
	require.Contains(t, out, "Murmur queued")
	// Boot sync drains the durable outbox and pushes the resulting commit.
	require.Eventually(t, func() bool {
		cmd := exec.Command("git", "-C", remote, "log", "-1", "--format=%s")
		cmd.Env = isolatedGitEnv(remote)
		out, err := cmd.Output()
		return err == nil && strings.TrimSpace(string(out)) == "murmur: cold-start note"
	}, 25*time.Second, 100*time.Millisecond, "the cold-start note must reach the Ledger remote")

	// Keep the daemon's registered Ledger path physical and give only the
	// CLI an alias, so one-way IPC would drop the note on target validation.
	dataAlias := filepath.Join(home, "data-alias")
	require.NoError(t, os.Symlink(dataHome, dataAlias))
	out, code, _ = testguard.RunOx(t, oxBin, worktree, append(env, "XDG_DATA_HOME="+dataAlias), "murmur", "aliased Ledger note")
	require.Zero(t, code, "%s", out)
	// A queue inside the checkout could recreate it during a clone swap.
	entries, err := os.ReadDir(daemon.MurmurOutboxDir(ledgerPath))
	if err != nil {
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	require.Empty(t, entries)
	queued, err := daemon.ReadOutboxMurmurs(ledgerPath)
	require.NoError(t, err)
	require.Len(t, queued, 1)

	// Trigger the owner's normal sync pass without waiting for its periodic tick.
	client := daemon.NewClientForRepoWithTimeout(main, 10*time.Second)
	require.NoError(t, client.SyncWithProgress(nil))
	require.Equal(t, "murmur: aliased Ledger note", strings.TrimSpace(runGit(t, remote, "log", "-1", "--format=%s")))
	require.Contains(t, out, "Murmur queued")
}

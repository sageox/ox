//go:build !windows

package daemon

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/ox/internal/paths"
	"github.com/stretchr/testify/require"
)

// startPreMigrationServer runs a daemon IPC server on the shared-temp socket an
// older ox used, then switches the environment so that path is "pre-migration".
func startPreMigrationServer(t *testing.T, workspacePath string) *atomic.Int32 {
	t.Helper()
	tmp, err := os.MkdirTemp("", "oxpm")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("TMPDIR", tmp)
	t.Setenv("XDG_RUNTIME_DIR", tmp)
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	var stops atomic.Int32
	server := NewServer(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	server.SetHandlers(func() error { return nil }, func() { stops.Add(1) }, func() *StatusData {
		return &StatusData{Running: true, WorkspacePath: workspacePath}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	socket := SocketPath()
	require.Eventually(t, func() bool { _, err := os.Lstat(socket); return err == nil }, 5*time.Second, 10*time.Millisecond)
	t.Setenv("XDG_RUNTIME_DIR", "")
	require.Equal(t, socket, paths.PreMigrationDaemonSocketFile(CurrentWorkspaceID()), "test setup must place the server on the pre-migration socket")
	require.NotEqual(t, socket, SocketPath())
	return &stops
}

func TestStopPreMigrationDaemons_StopsConfirmedWorkspace(t *testing.T) {
	orig := preMigrationStopWait
	preMigrationStopWait = 0
	t.Cleanup(func() { preMigrationStopWait = orig })
	cwd, err := os.Getwd()
	require.NoError(t, err)
	stops := startPreMigrationServer(t, cwd)
	stopPreMigrationDaemons(CurrentWorkspaceID(), LegacyWorkspaceID())
	require.Eventually(t, func() bool { return stops.Load() == 1 }, 10*time.Second, 20*time.Millisecond)
}

func TestStopPreMigrationDaemons_LeavesUnconfirmedWorkspace(t *testing.T) {
	stops := startPreMigrationServer(t, "/somewhere/else")
	stopPreMigrationDaemons(CurrentWorkspaceID(), LegacyWorkspaceID())
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, stops.Load(), "a daemon reporting another workspace must not be stopped")
}

// The daemon behind the symlink reports this workspace, so only the socket-type
// check keeps it running.
func TestStopPreMigrationDaemons_IgnoresSymlinkedSocket(t *testing.T) {
	cwd, err := os.Getwd()
	require.NoError(t, err)
	stops := startPreMigrationServer(t, cwd)
	socket := paths.PreMigrationDaemonSocketFile(CurrentWorkspaceID())
	real := socket + ".real"
	require.NoError(t, os.Rename(socket, real))
	require.NoError(t, os.Symlink(real, socket))
	stopPreMigrationDaemons(CurrentWorkspaceID(), LegacyWorkspaceID())
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, stops.Load(), "a symlinked pre-migration socket must not be stopped")
}

func TestStopPreMigrationDaemons_SkipsDeadSocket(t *testing.T) {
	cwd, err := os.Getwd()
	require.NoError(t, err)
	stops := startPreMigrationServer(t, cwd)
	socket := paths.PreMigrationDaemonSocketFile(CurrentWorkspaceID())
	require.NoError(t, os.Remove(socket))
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	require.NoError(t, err)
	ln.SetUnlinkOnClose(false)
	require.NoError(t, ln.Close())

	stopPreMigrationDaemons(CurrentWorkspaceID(), LegacyWorkspaceID())
	require.Zero(t, stops.Load(), "a socket nobody answers on must be left alone")
}

// A caller that fails the replacement preflight must stop nothing, not even a
// pre-migration daemon, which the start path stops outside KillStaleDaemon's
// gate. Failure prevented: a sandboxed caller stops a healthy older daemon,
// then cannot run its own, and the workspace is left with none.
func TestEnsureDaemon_UnprovenCallerLeavesPreMigrationDaemonRunning(t *testing.T) {
	orig := preMigrationStopWait
	preMigrationStopWait = 0
	t.Cleanup(func() { preMigrationStopWait = orig })
	cwd, err := os.Getwd()
	require.NoError(t, err)
	stops := startPreMigrationServer(t, cwd)

	origHost, origLedger, origSpawn := probeDaemonHostFn, replacementLedgerPathFn, spawnDaemonFn
	t.Cleanup(func() { probeDaemonHostFn, replacementLedgerPathFn, spawnDaemonFn = origHost, origLedger, origSpawn })
	probeDaemonHostFn = func(string) error { return nil }
	ledger := filepath.Join(t.TempDir(), "ledger")
	require.NoError(t, os.WriteFile(ledger, []byte("not a directory"), 0o600))
	replacementLedgerPathFn = func(string) (string, error) { return ledger, nil }
	var spawns atomic.Int32
	spawnDaemonFn = func(bool) (int, error) { spawns.Add(1); return 0, nil }

	err = ensureDaemonImpl(false)

	require.ErrorContains(t, err, "write probe in Ledger")
	require.Zero(t, spawns.Load(), "a caller that cannot run a daemon spawned one")
	require.Zero(t, stops.Load(), "a caller that cannot run a daemon stopped the pre-migration one")
	require.NoError(t, NewClientWithSocket(paths.PreMigrationDaemonSocketFile(CurrentWorkspaceID())).Ping(), "the pre-migration daemon is no longer reachable")
}

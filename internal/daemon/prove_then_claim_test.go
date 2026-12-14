//go:build !windows

// Unix only: the incumbent below is a Unix-socket file, and occupying the
// socket path with a directory is how a test makes the path unclaimable.
// Windows named pipes have no file to occupy.

package daemon

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- A. A daemon that cannot serve must not claim the workspace ---
//
// Failure prevented (sageox/ox#2081): a daemon spawned inside an AI coworker's
// sandbox registered itself first and only then tried to bind its socket and
// write the Ledger. Both were denied, yet the registry already named it, so the
// healthy daemon read "superseded" and shut down. Session uploads stopped for
// hours. Every case here asserts the contract from the issue: the registry is
// unchanged and the incumbent keeps running and answering.

// incumbent is a healthy daemon already serving the workspace: a live process
// named in the registry and PID file, and (when serving) a socket that answers.
type incumbent struct {
	pid        int
	socketPath string
	pidPath    string
}

// startIncumbent registers a live stand-in daemon for the current workspace.
// When serve is true, a real IPC server answers on the workspace socket.
func startIncumbent(t *testing.T, serve bool) incumbent {
	t.Helper()
	pid, _ := startFakeOxDaemon(t, fakeDaemonExitsOnTerm)
	wsID := CurrentWorkspaceID()
	inc := incumbent{pid: pid, socketPath: SocketPathForWorkspace(wsID), pidPath: PidPathForWorkspace(wsID)}

	reg, err := LoadRegistry()
	require.NoError(t, err)
	require.NoError(t, reg.Register(DaemonInfo{WorkspaceID: wsID, PID: pid, SocketPath: inc.socketPath}))
	require.NoError(t, os.MkdirAll(filepath.Dir(inc.pidPath), 0o700))
	require.NoError(t, os.WriteFile(inc.pidPath, []byte(strconv.Itoa(pid)), 0o600))

	if serve {
		ctx, cancel := context.WithCancel(context.Background())
		server := newPingServer()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = server.Start(ctx)
		}()
		t.Cleanup(func() {
			cancel()
			wg.Wait()
		})
		require.Eventually(t, func() bool { return NewClientWithSocket(inc.socketPath).Ping() == nil },
			5*time.Second, 20*time.Millisecond, "precondition: the incumbent must answer before the newcomer starts")
	}
	return inc
}

// assertIncumbentUntouched checks the contract from the issue's "Done when".
func assertIncumbentUntouched(t *testing.T, inc incumbent, serving bool) {
	t.Helper()
	reg, err := LoadRegistry()
	require.NoError(t, err)
	entry := reg.FindByWorkspaceID(CurrentWorkspaceID())
	if assert.NotNil(t, entry, "the incumbent's registry entry was removed") {
		assert.Equal(t, inc.pid, entry.PID, "the registry no longer names the incumbent")
	}
	assert.NoError(t, signalProcess(inc.pid, 0), "the incumbent process was stopped")
	pidData, err := os.ReadFile(inc.pidPath)
	if assert.NoError(t, err, "the incumbent's PID file was removed") {
		assert.Equal(t, strconv.Itoa(inc.pid), string(pidData), "the incumbent's PID file was overwritten")
	}
	if serving {
		assert.NoError(t, NewClientWithSocket(inc.socketPath).Ping(), "the incumbent no longer answers on its socket")
	}
}

// claimEnv isolates daemon state (registry, socket, PID file) and the restart
// history, which Start reads before anything else.
func claimEnv(t *testing.T) {
	t.Helper()
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("XDG_RUNTIME_DIR", recoveryRuntimeDir(t, "ox-claim-"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

// startNewcomer runs Start on a second daemon for the same workspace and
// returns its error. A Start that is still running after the deadline means the
// newcomer kept running as the workspace's daemon: the registry is captured at
// that moment (before Stop's cleanup can rewrite it) and the test fails.
func startNewcomer(t *testing.T, cfg *Config) error {
	t.Helper()
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	done := make(chan error, 1)
	go func() { done <- d.Start() }()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		reg, _ := LoadRegistry()
		var named int
		if reg != nil {
			if e := reg.FindByWorkspaceID(CurrentWorkspaceID()); e != nil {
				named = e.PID
			}
		}
		_ = d.Stop()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
		t.Fatalf("Start kept running a daemon that cannot serve this workspace; registry names PID %d (newcomer is %d)", named, os.Getpid())
		return nil
	}
}

func TestDaemonStart_UnprovenDaemonLeavesIncumbentInPlace(t *testing.T) {
	if testing.Short() {
		t.Skip("short: starts a stand-in daemon process and a full daemon Start")
	}

	tests := []struct {
		name    string
		serving bool   // the incumbent answers on the socket path
		wantErr string // names the gate that refused, so a pass cannot come from an earlier one
		setup   func(t *testing.T, cfg *Config, inc incumbent)
	}{
		{
			// The sandbox in the issue denied every Ledger write
			// (sparse-checkout.lock, the whisper DB, session folders). A
			// regular file where the Ledger directory should be fails every
			// write on every platform, the portable stand-in for that denial.
			name:    "Ledger is not writable",
			serving: true,
			wantErr: "write probe in Ledger",
			setup: func(t *testing.T, cfg *Config, _ incumbent) {
				ledger := filepath.Join(t.TempDir(), "ledger")
				require.NoError(t, os.WriteFile(ledger, []byte("not a directory"), 0o600))
				cfg.LedgerPath = ledger
			},
		},
		{
			// A non-empty directory at the socket path: neither unlink nor
			// rename can replace it, so the newcomer cannot own the path.
			name:    "socket path cannot be claimed",
			serving: false,
			wantErr: "claim socket path",
			setup: func(t *testing.T, cfg *Config, inc incumbent) {
				require.NoError(t, os.MkdirAll(filepath.Join(inc.socketPath, "occupied"), 0o700))
				cfg.LedgerPath = t.TempDir()
			},
		},
		{
			// The issue's log line: "bind: operation not permitted" while the
			// state directory stayed writable. The incumbent must still answer,
			// so the newcomer did not unlink its socket on the way.
			name:    "socket bind is denied",
			serving: true,
			wantErr: "bind IPC socket",
			setup: func(t *testing.T, cfg *Config, _ incumbent) {
				cfg.LedgerPath = t.TempDir()
				original := listenFn
				t.Cleanup(func() { listenFn = original })
				listenFn = func(string) (net.Listener, error) {
					return nil, &net.OpError{Op: "listen", Net: "unix", Err: os.NewSyscallError("bind", syscall.EPERM)}
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claimEnv(t)
			inc := startIncumbent(t, tt.serving)
			cfg := DefaultConfig()
			cfg.ProjectRoot = t.TempDir()
			tt.setup(t, cfg, inc)

			err := startNewcomer(t, cfg)

			require.Error(t, err, "a daemon that cannot serve must refuse to start")
			assert.ErrorContains(t, err, tt.wantErr)
			assertIncumbentUntouched(t, inc, tt.serving)
		})
	}
}

// --- B. A spawner must not evict an incumbent it cannot prove is gone ---

// denyAllSignals models the sandbox: the kernel refuses to let this process
// signal anything outside it, liveness probes included (EPERM, not ESRCH).
func denyAllSignals(t *testing.T) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	original := signalProcessFn
	t.Cleanup(func() { signalProcessFn = original })
	signalProcessFn = func(int, syscall.Signal) error {
		calls.Add(1)
		return syscall.EPERM
	}
	return &calls
}

// TestKillStaleDaemon_SignalDeniedIsNotDeath: EPERM from signal 0 means the
// process exists and belongs to someone this process may not signal. Reading it
// as "dead" unregistered the healthy daemon and deleted its socket file.
func TestKillStaleDaemon_SignalDeniedIsNotDeath(t *testing.T) {
	if testing.Short() {
		t.Skip("short: starts a stand-in daemon process")
	}
	claimEnv(t)
	inc := startIncumbent(t, false)
	// a socket file that does not answer: IPC from inside the sandbox fails
	require.NoError(t, os.WriteFile(inc.socketPath, nil, 0o600))
	denyAllSignals(t)

	err := KillStaleDaemon(CurrentWorkspaceID())

	require.Error(t, err, "an incumbent this process cannot signal must not be reported as stopped")
	assert.ErrorContains(t, err, "not permitted to stop daemon")
	assertIncumbentUntouched(t, inc, false)
	_, statErr := os.Stat(inc.socketPath)
	assert.NoError(t, statErr, "the incumbent's socket file was deleted")
}

// TestEnsureDaemon_SandboxedCallerNeverReplacesIncumbent drives the real
// decision path a hook takes (ox agent prime -> EnsureDaemonAttached): the
// incumbent looks stuck from inside the sandbox, and the caller can signal
// nothing. It must neither evict the incumbent nor spawn a competitor.
func TestEnsureDaemon_SandboxedCallerNeverReplacesIncumbent(t *testing.T) {
	if testing.Short() {
		t.Skip("short: starts a stand-in daemon process")
	}
	claimEnv(t)
	inc := startIncumbent(t, false)
	// past the startup window, so GetState reports Stuck and the spawner
	// moves on to replacing it instead of waiting
	old := time.Now().Add(-2 * startupStuckThreshold)
	require.NoError(t, os.Chtimes(inc.pidPath, old, old))

	var spawns atomic.Int32
	orig := spawnDaemonFn
	t.Cleanup(func() { spawnDaemonFn = orig })
	spawnDaemonFn = func(bool) (int, error) { spawns.Add(1); return 0, nil }
	denyAllSignals(t)

	err := ensureDaemonImpl(true)

	require.ErrorContains(t, err, "failed to stop stale daemon")
	assert.Equal(t, int32(0), spawns.Load(), "a caller that cannot replace the incumbent spawned a competitor")
	assertIncumbentUntouched(t, inc, false)
}

// TestKillStaleDaemon_UnprovenReplacementLeavesIncumbent covers the other ways
// a caller can fail to show it may replace a live daemon. Signals are real
// here; only the caller's view of the world is restricted.
func TestKillStaleDaemon_UnprovenReplacementLeavesIncumbent(t *testing.T) {
	if testing.Short() {
		t.Skip("short: starts a stand-in daemon process")
	}

	tests := []struct {
		name     string
		wantErr  string
		restrict func(t *testing.T)
	}{
		{
			// a sandbox that denies Unix-socket bind or connect: the caller's
			// failed ping says nothing, and its daemon could not serve
			name:    "caller cannot host a daemon",
			wantErr: "cannot replace it",
			restrict: func(t *testing.T) {
				original := probeDaemonHostFn
				t.Cleanup(func() { probeDaemonHostFn = original })
				probeDaemonHostFn = func() error { return syscall.EPERM }
			},
		},
		{
			// a sandbox that hides other processes' arguments: "could not
			// look" used to read as "not an ox daemon", which unregistered it
			name:    "caller cannot identify the incumbent",
			wantErr: "cannot identify live process",
			restrict: func(t *testing.T) {
				original := processCmdlineFn
				t.Cleanup(func() { processCmdlineFn = original })
				processCmdlineFn = func(int) (string, bool) { return "", false }
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claimEnv(t)
			inc := startIncumbent(t, false)
			require.NoError(t, os.WriteFile(inc.socketPath, nil, 0o600))
			delivered := swallowSignals(t) // drops nothing; records what was sent
			tt.restrict(t)

			err := KillStaleDaemon(CurrentWorkspaceID())

			require.ErrorContains(t, err, tt.wantErr)
			assert.Empty(t, *delivered, "a signal was sent to an incumbent the caller cannot replace")
			assertIncumbentUntouched(t, inc, false)
			_, statErr := os.Stat(inc.socketPath)
			assert.NoError(t, statErr, "the incumbent's socket file was deleted")
		})
	}
}

// TestProbeDaemonHost_SucceedsWhereSocketsWork is the negative control for the
// cases above: outside a sandbox the probe passes, so a stuck daemon can still
// be replaced, and it leaves no probe directory behind.
func TestProbeDaemonHost_SucceedsWhereSocketsWork(t *testing.T) {
	tmp := recoveryRuntimeDir(t, "ox-probe-")
	t.Setenv("TMPDIR", tmp)

	require.NoError(t, probeDaemonHost())

	entries, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, entries, "the probe left files in the temp directory")
}

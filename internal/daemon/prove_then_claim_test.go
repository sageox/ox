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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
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
				probeDaemonHostFn = func(string) error { return syscall.EPERM }
			},
		},
		{
			// Sockets work but the Ledger write is denied. The replacement
			// would fail its own Ledger probe and exit, so stopping the
			// incumbent first left the workspace with no daemon.
			name:    "socket probe passes but the Ledger is not writable",
			wantErr: "write probe in Ledger",
			restrict: func(t *testing.T) {
				origHost, origLedger := probeDaemonHostFn, replacementLedgerPathFn
				t.Cleanup(func() { probeDaemonHostFn, replacementLedgerPathFn = origHost, origLedger })
				probeDaemonHostFn = func(string) error { return nil }
				ledger := filepath.Join(t.TempDir(), "ledger")
				require.NoError(t, os.WriteFile(ledger, []byte("not a directory"), 0o600))
				replacementLedgerPathFn = func(string) (string, error) { return ledger, nil }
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
// be replaced. It probes beside the real socket, leaves nothing behind, and
// never touches the socket path itself.
func TestProbeDaemonHost_SucceedsWhereSocketsWork(t *testing.T) {
	dir := recoveryRuntimeDir(t, "ox-probe-")
	socket := filepath.Join(dir, "daemon-probe.sock")
	require.NoError(t, os.WriteFile(socket, []byte("incumbent"), 0o600))

	require.NoError(t, probeDaemonHost(socket))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "the probe left files beside the socket")
	data, err := os.ReadFile(socket)
	require.NoError(t, err)
	assert.Equal(t, "incumbent", string(data), "the probe touched the socket path")
}

// deepRuntimeDir sets XDG_RUNTIME_DIR so the workspace socket path is exactly
// one byte too long to bind or dial, while the short names bound beside it
// still fit. Returns the socket path.
func deepRuntimeDir(t *testing.T) string {
	t.Helper()
	limit := len(syscall.RawSockaddrUnix{}.Path) // Go also needs the NUL
	base := recoveryRuntimeDir(t, "ox-deep-")
	t.Setenv("XDG_RUNTIME_DIR", base)
	pad := limit - len(SocketPath()) - 1
	require.Positive(t, pad, "precondition: the base runtime directory is already too deep")
	deep := filepath.Join(base, strings.Repeat("d", pad))
	require.NoError(t, os.MkdirAll(deep, 0o700))
	t.Setenv("XDG_RUNTIME_DIR", deep)

	socket := SocketPath()
	require.Len(t, socket, limit, "precondition: the socket path must be just too long")
	require.Less(t, len(claimTempPath(filepath.Dir(socket))), limit,
		"precondition: the temporary bind name must still fit")
	return socket
}

// TestDaemonStart_SocketPathTooLongDoesNotClaim: under a deep runtime
// directory the short temporary name bound, the rename published a socket
// path too long to dial, and the daemon registered. GetState then reported an
// unreachable daemon as running.
func TestDaemonStart_SocketPathTooLongDoesNotClaim(t *testing.T) {
	if testing.Short() {
		t.Skip("short: runs a full daemon Start")
	}
	claimEnv(t)
	socket := deepRuntimeDir(t)
	cfg := DefaultConfig()
	cfg.ProjectRoot = t.TempDir()
	cfg.LedgerPath = t.TempDir()

	err := startNewcomer(t, cfg)

	require.ErrorContains(t, err, "socket path is")
	reg, err := LoadRegistry()
	require.NoError(t, err)
	assert.Nil(t, reg.FindByWorkspaceID(CurrentWorkspaceID()), "a daemon no client can reach registered itself")
	_, statErr := os.Lstat(socket)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "an undialable socket path was published")
	_, statErr = os.Stat(PidPathForWorkspace(CurrentWorkspaceID()))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "a daemon no client can reach wrote its PID file")
	assert.ErrorContains(t, PreflightReplacement(CurrentWorkspaceID()), "socket path is",
		"the replacement preflight must refuse the same path")
}

// TestKillStaleDaemon_LongTMPDIRStillRecovers: the host probe used to bind
// under TMPDIR, so a long TMPDIR failed it even though the workspace socket
// lives in a short runtime directory, and a wedged daemon could not be
// replaced.
func TestKillStaleDaemon_LongTMPDIRStillRecovers(t *testing.T) {
	if testing.Short() {
		t.Skip("short: starts a stand-in daemon process")
	}
	claimEnv(t)
	inc := startIncumbent(t, false)
	require.NoError(t, os.WriteFile(inc.socketPath, nil, 0o600)) // wedged: does not answer
	original := replacementLedgerPathFn
	t.Cleanup(func() { replacementLedgerPathFn = original })
	ledgerDir := t.TempDir()
	replacementLedgerPathFn = func(string) (string, error) { return ledgerDir, nil }

	longTmp := filepath.Join(recoveryRuntimeDir(t, "ox-longtmp-"), strings.Repeat("t", len(syscall.RawSockaddrUnix{}.Path)))
	require.NoError(t, os.MkdirAll(longTmp, 0o700))
	t.Setenv("TMPDIR", longTmp)

	require.NoError(t, KillStaleDaemon(CurrentWorkspaceID()))

	assert.True(t, WaitForProcessExit(inc.pid, 5*time.Second), "the wedged daemon is still running")
	reg, err := LoadRegistry()
	require.NoError(t, err)
	assert.Nil(t, reg.FindByWorkspaceID(CurrentWorkspaceID()), "the stopped daemon is still registered")
}

// TestGetState_SignalDeniedIsAlive: GetState read EPERM from signal 0 as a
// dead owner, deleted the daemon's socket, and reported Stopped, so a
// sandboxed caller went on to replace a healthy daemon. PID 1 is a real
// process a non-root caller may not signal.
func TestGetState_SignalDeniedIsAlive(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may signal PID 1, so EPERM cannot be staged")
	}
	claimEnv(t)
	wsID := CurrentWorkspaceID()
	socket := SocketPathForWorkspace(wsID)
	pidPath := PidPathForWorkspace(wsID)
	reg, err := LoadRegistry()
	require.NoError(t, err)
	require.NoError(t, reg.Register(DaemonInfo{WorkspaceID: wsID, PID: 1, SocketPath: socket}))
	require.NoError(t, os.MkdirAll(filepath.Dir(pidPath), 0o700))
	require.NoError(t, os.WriteFile(pidPath, []byte("1"), 0o600))
	require.NoError(t, os.WriteFile(socket, nil, 0o600)) // exists, does not answer
	require.ErrorIs(t, signalProcess(1, 0), syscall.EPERM, "precondition: signal 0 to PID 1 must be denied")

	assert.Equal(t, DaemonStateRunning, GetState())
	_, statErr := os.Stat(socket)
	assert.NoError(t, statErr, "GetState deleted the socket of a daemon it may not signal")
}

// TestEnsureDaemon_UnprovenCallerStopsNothingWithoutARegistryEntry covers the
// start path when the registry names no daemon for this workspace. That path
// skips KillStaleDaemon's gate, yet still stops legacy and pre-migration
// daemons and spawns a replacement.
// Failure prevented: a sandboxed caller stops a healthy legacy daemon and
// spawns one that exits on its own Ledger probe, leaving no daemon at all.
func TestEnsureDaemon_UnprovenCallerStopsNothingWithoutARegistryEntry(t *testing.T) {
	claimEnv(t)
	origLedger, origSpawn := replacementLedgerPathFn, spawnDaemonFn
	t.Cleanup(func() { replacementLedgerPathFn, spawnDaemonFn = origLedger, origSpawn })
	ledger := filepath.Join(t.TempDir(), "ledger")
	require.NoError(t, os.WriteFile(ledger, []byte("not a directory"), 0o600))
	var probedRoot string
	replacementLedgerPathFn = func(root string) (string, error) {
		probedRoot = root
		return ledger, nil
	}
	var spawns atomic.Int32
	spawnDaemonFn = func(bool) (int, error) { spawns.Add(1); return 0, nil }

	err := ensureDaemonImpl(false)

	require.ErrorContains(t, err, "write probe in Ledger")
	assert.Empty(t, probedRoot)

	owner := t.TempDir()
	target := daemonStartTarget{repoRoot: owner, workspaceID: RepoBasedWorkspaceID(owner), legacyID: WorkspaceID(owner)}
	require.ErrorContains(t, target.ensure(false), "write probe in Ledger")
	assert.Equal(t, owner, probedRoot, "the scoped preflight must probe the replacement checkout")
	assert.Equal(t, int32(0), spawns.Load(), "a caller that cannot run a daemon spawned one")
}

func TestEnsureDaemon_ProjectOverrideProvesSelectedCheckout(t *testing.T) {
	claimEnv(t)
	t.Chdir(t.TempDir())
	owner := t.TempDir()
	require.NoError(t, config.SaveProjectConfig(owner, &config.ProjectConfig{RepoID: "repo_override"}))
	t.Setenv(config.EnvProjectRoot, owner)
	root := config.ResolveProjectRootOverride()
	require.NotEmpty(t, root)

	origLedger, origHost := replacementLedgerPathFn, probeDaemonHostFn
	t.Cleanup(func() { replacementLedgerPathFn, probeDaemonHostFn = origLedger, origHost })
	replacementLedgerPathFn = func(probedRoot string) (string, error) {
		assert.Equal(t, root, probedRoot)
		return "", nil // The selected project's first clone is still pending.
	}
	probeDaemonHostFn = func(socket string) error {
		assert.Equal(t, SocketPathForWorkspace(RepoBasedWorkspaceID(root)), socket)
		return syscall.EPERM // Stop after proving the target without launching a child.
	}
	require.ErrorContains(t, ensureDaemonImpl(false), "probe IPC socket")
}

func TestReplacementLedgerPath_MalformedLocalConfigKeepsDefaultClone(t *testing.T) {
	const repoID = "repo_malformed_local_config"
	const endpointURL = "http://127.0.0.1:1"
	t.Setenv(endpoint.EnvVar, endpointURL)
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	project := t.TempDir()
	initGitRepo(t, project)
	t.Chdir(project)
	require.NoError(t, config.SaveProjectConfig(project, &config.ProjectConfig{RepoID: repoID, Endpoint: endpointURL}))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".sageox", "config.local.toml"), []byte("[ledger\n"), 0o600))

	_, err := ReplacementLedgerPath()
	require.ErrorContains(t, err, "parse local config")
	path := config.DefaultLedgerPath(repoID, endpointURL)
	require.NoError(t, os.MkdirAll(path, 0o755))
	initGitRepo(t, path)
	got, err := ReplacementLedgerPath()
	require.NoError(t, err)
	require.Equal(t, path, got)
}

// --- B. Stop-only callers and probe failures ---

// TestStopDaemon_StopOnlyCallerStopsADaemonItCannotReplace: `ox daemon stop`
// and duplicate cleanup start nothing afterwards, so they must not be held to
// the replacement preflight.
// Failure prevented: a caller that cannot host a daemon could never stop a
// wedged one, and `ox daemon stop` would report a daemon it left running.
func TestStopDaemon_StopOnlyCallerStopsADaemonItCannotReplace(t *testing.T) {
	if testing.Short() {
		t.Skip("short: starts a stand-in daemon process")
	}
	claimEnv(t)
	inc := startIncumbent(t, false)
	original := probeDaemonHostFn
	t.Cleanup(func() { probeDaemonHostFn = original })
	probeDaemonHostFn = func(string) error { return syscall.EPERM }
	require.Error(t, PreflightReplacementForCurrentWorkspace(), "precondition: this caller cannot host a daemon")

	require.NoError(t, StopDaemonForCurrentWorkspace())

	assert.False(t, processAlive(inc.pid), "the stop-only caller left the daemon running")
	reg, err := LoadRegistry()
	require.NoError(t, err)
	assert.Nil(t, reg.FindByWorkspaceID(CurrentWorkspaceID()), "the stopped daemon is still registered")
}

// TestKillStaleDaemon_IncumbentExitsDuringIdentityCheck: the incumbent is
// alive at the first check and gone when its command line is read. "Could not
// look" plus "no longer alive" is a dead owner, so its entry is cleaned up.
// Failure prevented: the workspace stays registered to a dead PID and every
// later start refuses with "cannot identify live process".
func TestKillStaleDaemon_IncumbentExitsDuringIdentityCheck(t *testing.T) {
	if testing.Short() {
		t.Skip("short: starts a stand-in daemon process")
	}
	claimEnv(t)
	pid, done := startFakeOxDaemon(t, fakeDaemonExitsOnTerm)
	wsID := CurrentWorkspaceID()
	socket := SocketPathForWorkspace(wsID)
	reg, err := LoadRegistry()
	require.NoError(t, err)
	require.NoError(t, reg.Register(DaemonInfo{WorkspaceID: wsID, PID: pid, SocketPath: socket}))
	require.NoError(t, os.WriteFile(socket, nil, 0o600)) // exists, does not answer
	origHost, origCmdline := probeDaemonHostFn, processCmdlineFn
	t.Cleanup(func() { probeDaemonHostFn, processCmdlineFn = origHost, origCmdline })
	probeDaemonHostFn = func(string) error { return nil }
	processCmdlineFn = func(p int) (string, bool) {
		_ = syscall.Kill(p, syscall.SIGKILL)
		<-done // reaped, so signal 0 now fails
		return "", false
	}

	require.NoError(t, KillStaleDaemon(wsID))

	reg, err = LoadRegistry()
	require.NoError(t, err)
	assert.Nil(t, reg.FindByWorkspaceID(wsID), "the dead owner is still registered")
	_, statErr := os.Stat(socket)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "the dead owner's socket file was left behind")
}

// TestProbeDaemonHost_UnbindableDirectoryFails: a socket directory this
// process cannot bind in must fail the probe, not pass it.
// Failure prevented: the preflight passes, the caller stops the incumbent,
// and its replacement cannot bind.
func TestProbeDaemonHost_UnbindableDirectoryFails(t *testing.T) {
	dir := recoveryRuntimeDir(t, "ox-probe-")
	// a regular file where the socket's directory should be: no bind can
	// succeed there, whatever the permissions
	parent := filepath.Join(dir, "not-a-dir")
	require.NoError(t, os.WriteFile(parent, nil, 0o600))
	socket := filepath.Join(parent, "daemon-probe.sock")

	assert.ErrorContains(t, probeDaemonHost(socket), "bind probe socket")
}

// TestProbeLedgerWritable_ReadOnlyLedgerFails: a Ledger the caller cannot
// write fails the preflight even though the directory exists.
// Failure prevented: the replacement exits on its first Ledger write after
// the incumbent was already stopped.
func TestProbeLedgerWritable_ReadOnlyLedgerFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through read-only permission bits")
	}
	ledger := t.TempDir()
	require.NoError(t, os.Chmod(ledger, 0o500))
	t.Cleanup(func() { _ = os.Chmod(ledger, 0o700) })

	assert.ErrorContains(t, probeLedgerWritable(ledger), "write probe in Ledger")
}

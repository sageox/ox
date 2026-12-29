package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/proc"
	"github.com/sageox/ox/internal/repotools"
	"github.com/sageox/ox/internal/selfexec"
)

// TryConnectOrDirect attempts to connect to the daemon.
// Returns nil if daemon is not running or unreachable.
// On transient connection failures, retries once with exponential backoff.
func TryConnectOrDirect() *Client {
	return TryConnectWithRetry(1, 100*time.Millisecond)
}

// TryConnectOrDirectForSync is like TryConnectOrDirect but uses longer timeouts for sync operations.
func TryConnectOrDirectForSync() *Client {
	return TryConnectForSyncWithRetry(1, 100*time.Millisecond)
}

// TryConnectOrDirectForCheckout is like TryConnectOrDirect but uses longer timeouts for checkout operations.
func TryConnectOrDirectForCheckout() *Client {
	return TryConnectForCheckoutWithRetry(1, 100*time.Millisecond)
}

// TryConnectWithRetry attempts to connect to the daemon with retry logic.
// On transient failures, retries up to maxRetries times with exponential backoff.
// initialDelay is the delay before the first retry.
func TryConnectWithRetry(maxRetries int, initialDelay time.Duration) *Client {
	client := NewClientForCurrentRepo()

	// first attempt
	if err := client.Ping(); err == nil {
		return client
	}

	// retry with exponential backoff
	delay := initialDelay
	for i := 0; i < maxRetries; i++ {
		time.Sleep(delay)

		if err := client.Ping(); err == nil {
			return client
		}

		// exponential backoff: 100ms -> 200ms -> 400ms ...
		delay *= 2
	}

	return nil
}

// TryConnectForSyncWithRetry is like TryConnectWithRetry but uses longer timeouts for sync operations.
func TryConnectForSyncWithRetry(maxRetries int, initialDelay time.Duration) *Client {
	client := NewClientForCurrentRepoWithTimeout(30 * time.Second)

	// first attempt
	if err := client.Ping(); err == nil {
		return client
	}

	// retry with exponential backoff
	delay := initialDelay
	for i := 0; i < maxRetries; i++ {
		time.Sleep(delay)

		if err := client.Ping(); err == nil {
			return client
		}

		delay *= 2
	}

	return nil
}

// TryConnectForCheckoutWithRetry is like TryConnectWithRetry but uses longer timeouts for checkout operations.
func TryConnectForCheckoutWithRetry(maxRetries int, initialDelay time.Duration) *Client {
	client := NewClientForCurrentRepoWithTimeout(60 * time.Second)

	// first attempt
	if err := client.Ping(); err == nil {
		return client
	}

	// retry with exponential backoff
	delay := initialDelay
	for i := 0; i < maxRetries; i++ {
		time.Sleep(delay)

		if err := client.Ping(); err == nil {
			return client
		}

		delay *= 2
	}

	return nil
}

// ShouldUseDaemon returns true if we should attempt to use the daemon.
// Returns true if the daemon is currently running.
func ShouldUseDaemon() bool {
	return IsRunning()
}

// EnsureDaemon ensures the daemon is running, starting it if necessary.
// The daemon outlives the starting command and relies on its inactivity
// timeout to self-exit when no heartbeats arrive.
// Returns nil on success (daemon is running), or an error if it couldn't be started.
// This is a no-op if daemon is already running or disabled via SAGEOX_DAEMON=false.
//
// The function waits up to 2 seconds for the daemon to become available after starting.
func EnsureDaemon() error {
	if IsDaemonDisabled() {
		return nil
	}
	return ensureDaemonInternal()
}

// EnsureDaemonAttached is an alias for EnsureDaemon.
// Both detach the background daemon from the caller's process group.
func EnsureDaemonAttached() error {
	if IsDaemonDisabled() {
		return nil
	}
	return ensureDaemonInternal()
}

// ensureDaemonInternal starts the daemon if it's not already running and
// waits up to 2 seconds for it to become responsive.
func ensureDaemonInternal() error {
	return ensureDaemonImpl(true)
}

// StartDaemonNoWait starts the daemon if it's not already running and returns
// immediately without waiting for it to become responsive. It is a no-op if the
// daemon is already running, already starting, or disabled. Used by best-effort
// callers (e.g. `ox murmur`) that must not block the foreground — the spawned
// daemon picks up any queued work (e.g. the murmur outbox) once it boots.
func StartDaemonNoWait() error {
	return StartDaemonNoWaitForRepo("")
}

// StartDaemonNoWaitForRepo starts the daemon for the given checkout. An empty
// root uses the current workspace or its explicit project override.
func StartDaemonNoWaitForRepo(repoRoot string) error {
	if IsDaemonDisabled() {
		return nil
	}
	if repoRoot == "" {
		return ensureDaemonImpl(false)
	}
	return daemonTargetForRepo(repoRoot).ensure(false)
}

type daemonStartTarget struct {
	repoRoot    string
	workspaceID string
	legacyID    string
}

func daemonTargetForRepo(repoRoot string) daemonStartTarget {
	return daemonStartTarget{
		repoRoot:    repoRoot,
		workspaceID: RepoBasedWorkspaceID(repoRoot),
		legacyID:    WorkspaceID(repoRoot),
	}
}

func (t daemonStartTarget) state() DaemonState {
	return getState(resolveSocketPathForRepo(t.repoRoot), PidPathForWorkspace(t.workspaceID))
}

// startLockTimeout bounds how long a caller waits for another process that is
// already starting the daemon before giving up.
var startLockTimeout = 5 * time.Second

// startLockPollTimeout is the per-attempt lock acquire window; between attempts
// the caller re-checks whether the daemon came up so it can return as soon as
// the holder succeeds.
var startLockPollTimeout = 100 * time.Millisecond

// startReadyPollInterval is the delay between readiness checks while waiting
// for a newly spawned or starting daemon to accept IPC connections.
var startReadyPollInterval = 100 * time.Millisecond

// startReadyTimeout bounds how long a caller waits for a newly spawned or
// starting daemon to accept IPC connections before giving up.
var startReadyTimeout = 2 * time.Second

// supersedeEnvVar tells a freshly spawned daemon that it replaces a live one
// killed by the spawner, so the replacement is not counted in the
// restart-loop history (the killer caused it, not a crash loop).
const supersedeEnvVar = "SAGEOX_DAEMON_SUPERSEDE"

// spawnDaemonFn starts the daemon process and returns its PID. Package-level so
// tests can count spawns without exec'ing a real binary.
var spawnDaemonFn = spawnDaemonProcess

// startLockTarget is the path whose advisory lock serializes daemon starts for
// this workspace across processes.
func startLockTarget(workspaceID string) string {
	return filepath.Join(filepath.Dir(PidPathForWorkspace(workspaceID)), "start-"+workspaceID)
}

func ensureDaemonImpl(wait bool) error {
	if root := config.ResolveProjectRootOverride(); root != "" {
		return daemonTargetForRepo(root).ensure(wait)
	}
	return daemonStartTarget{workspaceID: CurrentWorkspaceID(), legacyID: LegacyWorkspaceID()}.ensure(wait)
}

// ensure starts the daemon if it's not already running. When wait is
// true it blocks up to 2 seconds for the daemon to become responsive; when
// false it returns as soon as the process is spawned (or a startup is already
// in flight).
//
// The whole check-and-spawn runs under a per-workspace file lock. Without it,
// N hook processes observing "not running" in the same window each spawned a
// daemon and the new daemons killed each other. A caller that cannot get the
// lock never spawns: it waits (bounded) for the holder's daemon to come up.
func (t daemonStartTarget) ensure(wait bool) error {
	if t.state() == DaemonStateRunning {
		return nil // already running on new (repo-based) socket
	}

	target := startLockTarget(t.workspaceID)
	deadline := time.Now().Add(startLockTimeout)
	for {
		err := fileutil.WithFileLockTimeout(context.Background(), target, startLockPollTimeout, func() error {
			return t.startLocked(wait)
		})
		var lockErr *fileutil.ErrLockTimeout
		if !errors.As(err, &lockErr) {
			return err
		}
		// another process holds the start lock: it is spawning the daemon
		if !wait {
			return nil
		}
		if t.state() == DaemonStateRunning {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for another process to start the daemon: %w", err)
		}
	}
}

// startLocked is the check-then-spawn sequence. The caller holds the workspace start lock.
func (t daemonStartTarget) startLocked(wait bool) error {
	// re-check under the lock: the previous holder may have just finished
	state := t.state()
	if state == DaemonStateRunning {
		return nil
	}

	// A daemon may be alive but not yet listening on its socket (startup/throttle).
	// Wait for it rather than killing it. Skip the wait if it's stuck (past the
	// startup window) — that process needs to be killed and restarted.
	if state == DaemonStateStarting {
		if !wait {
			return nil // coming up — don't block, don't kill
		}
		readyDeadline := time.Now().Add(startReadyTimeout)
		for {
			time.Sleep(startReadyPollInterval)
			if state := t.state(); state != DaemonStateStarting {
				if state == DaemonStateRunning {
					return nil
				}
				break // stopped or stuck — fall through to kill+restart
			}
			if time.Now().After(readyDeadline) {
				// A live child younger than the stuck threshold (e.g. delayed by
				// restart-loop throttling) is still the in-flight startup. Expiry of
				// this short wait is not permission to spawn a competitor.
				return fmt.Errorf("daemon is still starting")
			}
		}
	}

	// Kill any stale daemon for this workspace before starting a new one.
	// Reached when: daemon stopped, daemon stuck (past startup window), or
	// wait loop expired. IPC stop will likely fail; SIGTERM is the fallback.
	// The migration stops below never pass through KillStaleDaemon's gate.
	// Prove the replacement can run before stopping or spawning anything.
	if err := preflightReplacement(t.workspaceID, t.repoRoot); err != nil {
		return fmt.Errorf("this process cannot start a daemon here, leaving any running one in place: %w", err)
	}
	supersede := liveDaemonRegistered(t.workspaceID)
	if err := stopDaemon(t.workspaceID, t.repoRoot, true); err != nil {
		return fmt.Errorf("failed to stop stale daemon: %w", err)
	}

	// migration: stop old path-based daemon if one exists on a legacy socket
	stopLegacyDaemon(t.workspaceID, t.legacyID)
	stopPreMigrationDaemons(t.workspaceID, t.legacyID)

	spawn := spawnDaemonFn
	if t.repoRoot != "" {
		spawn = func(supersede bool) (int, error) { return spawnDaemonForRepo(t.repoRoot, supersede) }
	}
	pid, err := spawn(supersede)
	if err != nil {
		return err // nothing was marked, so state stays Stopped
	}
	markDaemonStarting(t.workspaceID, pid)

	if !wait {
		return nil // spawned — caller does not need readiness
	}

	// wait for daemon to be ready (up to startReadyTimeout)
	readyDeadline := time.Now().Add(startReadyTimeout)
	for {
		time.Sleep(startReadyPollInterval)
		if t.state() == DaemonStateRunning {
			return nil
		}
		if time.Now().After(readyDeadline) {
			break
		}
	}

	return fmt.Errorf("daemon started but not responding")
}

// liveDaemonRegistered reports whether the registry names a live process for
// the workspace, i.e. whether KillStaleDaemon is about to supersede a daemon.
func liveDaemonRegistered(workspaceID string) bool {
	reg, err := LoadRegistry()
	if err != nil {
		return false
	}
	info := reg.FindByWorkspaceID(workspaceID)
	return info != nil && processAlive(info.PID)
}

// markDaemonStarting records the spawned PID so GetState reports Starting while
// the daemon boots, closing the gap in which concurrent callers saw "stopped".
// The daemon overwrites the file with its own PID on startup; if the child dies
// instead, the PID is dead and GetState reports Stopped again.
func markDaemonStarting(workspaceID string, pid int) {
	if pid <= 0 {
		return
	}
	pidPath := PidPathForWorkspace(workspaceID)
	if err := os.MkdirAll(filepath.Dir(pidPath), 0700); err != nil {
		slog.Debug("failed to mark daemon starting", "error", err)
		return
	}
	if err := os.WriteFile(pidPath, []byte(fmt.Sprintf("%d", pid)), 0600); err != nil {
		slog.Debug("failed to mark daemon starting", "error", err)
	}
}

// spawnDaemonProcess execs a detached daemon and returns its PID. supersede is
// passed to the child so it skips the restart-loop history.
func spawnDaemonProcess(supersede bool) (int, error) {
	return spawnDaemonForRepo("", supersede)
}

func spawnDaemonForRepo(repoRoot string, supersede bool) (int, error) {
	// get the path to the current executable
	exe, err := selfexec.Path()
	if err != nil {
		return 0, fmt.Errorf("failed to get executable path: %w", err)
	}
	return startDaemonProcess(exe, repoRoot, supersede)
}

// startDaemonProcess execs exe as a detached daemon. Split from
// spawnDaemonProcess so tests can drive it with a stand-in executable; the real
// os.Executable() under `go test` is the test binary, which selfexec refuses.
func startDaemonProcess(exe, repoRoot string, supersede bool) (int, error) {
	if repoRoot == "" {
		repoRoot = findProjectRootForDaemon()
	}
	logFile, err := openLog(logPathsForRepo(repoRoot))
	if err != nil {
		return 0, err
	}

	// start daemon process
	cmd := exec.Command(exe, buildDaemonArgs(repotools.GetRepoName(repoRoot))...)
	proc.Detach(cmd)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if supersede {
		cmd.Env = append(os.Environ(), supersedeEnvVar+"=1")
	}
	// set CWD to project root so daemon computes correct repo-based workspace ID
	// from .sageox/config.json (without this, subdirectory CWDs cause fallback
	// to path-based hashing, creating duplicate daemons per clone/worktree)
	cmd.Dir = repoRoot

	if err := cmd.Start(); err != nil {
		logFile.Close()
		return 0, fmt.Errorf("failed to start daemon: %w", err)
	}

	// don't wait for the process
	logFile.Close()
	return cmd.Process.Pid, nil
}

// signalProcessFn is the process-signaling seam KillStaleDaemon uses.
// Production points it at signalProcess.
//
// Tests substitute it to drive the escalation ladder deterministically. The
// alternative — a shell child that ignores SIGTERM via a trap — makes the
// test's PROOF depend on which /bin/sh the runner ships and on how loaded the
// machine is: observed locally passing while silently taking the SIGTERM
// branch, asserting the outcome without ever exercising the escalation it
// exists to cover. Liveness (signal 0) still goes to a real process; only
// delivery is simulated.
var signalProcessFn = signalProcess

// stopDaemon wait budgets and poll cadence. Production uses the defaults;
// tests override them to exercise the full IPC → SIGTERM → SIGKILL ladder
// without multi-second wall-clock waits.
var (
	stopIPCWaitTimeout      = 5 * time.Second
	stopSIGTERMWaitTimeout  = 2 * time.Second
	stopSIGKILLWaitTimeout  = 2 * time.Second
	processExitPollInterval = 50 * time.Millisecond
)

// KillStaleDaemon kills any existing daemon for the given workspace before starting a new one.
// Escalation: IPC stop (graceful) → SIGTERM (forceful) → error.
// Returns nil if the stale daemon was successfully stopped or none existed.
// Returns an error if the stale daemon could not be stopped (caller should not start a new one).
// KillStaleDaemon stops a daemon by workspace ID using the full cleanup flow:
// IPC stop → wait → SIGTERM (with PID-reuse guard) → wait → cleanup registry/files.
//
// A live daemon is stopped only after PreflightReplacement passes, because
// the caller starts a replacement next.
func KillStaleDaemon(workspaceID string) error {
	return stopDaemon(workspaceID, "", true)
}

// StopDaemon is KillStaleDaemon for callers that only stop (`ox daemon stop`,
// duplicate cleanup). No replacement follows, so it does not ask whether this
// process could host one: a caller that cannot must still be able to stop a
// wedged daemon.
func StopDaemon(workspaceID string) error {
	return stopDaemon(workspaceID, "", false)
}

// StopDaemonForCurrentWorkspace is StopDaemon for the current workspace.
func StopDaemonForCurrentWorkspace() error {
	return StopDaemon(CurrentWorkspaceID())
}

func stopDaemon(workspaceID, repoRoot string, replacing bool) error {
	reg, err := LoadRegistry()
	if err != nil {
		slog.Debug("failed to load registry for stale daemon check", "error", err)
		return nil
	}

	info := reg.FindByWorkspaceID(workspaceID)
	if info == nil {
		return nil // no existing entry
	}

	if !processAlive(info.PID) {
		// process is dead — clean up stale registry entry and files
		slog.Debug("stale daemon entry (process dead), cleaning up", "workspace_id", workspaceID, "pid", info.PID)
		_ = reg.Unregister(workspaceID)
		_ = os.Remove(PidPathForWorkspace(workspaceID))
		_ = os.Remove(info.SocketPath)
		return nil
	}

	// The incumbent is alive. Replace it only if this process could run its
	// replacement (sageox/ox#2081): a sandboxed caller's failed ping says
	// nothing about the incumbent, and the daemon it would spawn cannot serve.
	if err := gateReplacement(replacing, workspaceID, repoRoot, info.PID); err != nil {
		return err
	}

	// process is alive — try graceful IPC stop first (2s timeout for busy daemons)
	client := &Client{socketPath: info.SocketPath, timeout: 2 * time.Second}
	if err := client.Ping(); err == nil {
		slog.Info("stopping existing daemon via IPC", "workspace_id", workspaceID, "pid", info.PID)
		if err := client.Stop(); err != nil {
			slog.Warn("IPC stop failed, falling back to SIGTERM", "workspace_id", workspaceID, "pid", info.PID, "error", err)
		}
		if WaitForProcessExit(info.PID, stopIPCWaitTimeout) {
			_ = reg.Unregister(workspaceID)
			_ = os.Remove(PidPathForWorkspace(workspaceID))
			_ = os.Remove(info.SocketPath)
			return nil
		}
		slog.Warn("daemon did not exit after IPC stop, escalating to SIGTERM", "workspace_id", workspaceID, "pid", info.PID)
	}

	// IPC unreachable or stop didn't work — verify this is actually an ox daemon
	// before sending SIGTERM (guards against PID reuse by an unrelated process)
	isOx, known := identifyOxDaemon(info.PID)
	if !known {
		// "could not look" is not "looked and it is not ours": a sandbox can
		// deny reading another process's arguments. Re-check liveness, since
		// a process that exited mid-query also leaves nothing to read.
		if processAlive(info.PID) {
			return fmt.Errorf("cannot identify live process %d registered as the daemon; leaving it in place", info.PID)
		}
		_ = reg.Unregister(workspaceID)
		_ = os.Remove(PidPathForWorkspace(workspaceID))
		_ = os.Remove(info.SocketPath)
		return nil
	}
	if !isOx {
		slog.Info("PID is not an ox daemon, cleaning up stale entry", "workspace_id", workspaceID, "pid", info.PID)
		_ = reg.Unregister(workspaceID)
		_ = os.Remove(PidPathForWorkspace(workspaceID))
		_ = os.Remove(info.SocketPath)
		return nil
	}

	slog.Info("sending SIGTERM to stale daemon", "workspace_id", workspaceID, "pid", info.PID)
	if err := signalProcessFn(info.PID, sigTERM); err != nil {
		if errors.Is(err, syscall.EPERM) {
			// not ours to stop; waiting out the escalation cannot change that
			return fmt.Errorf("not permitted to stop daemon %d: %w", info.PID, err)
		}
		slog.Warn("failed to SIGTERM stale daemon", "workspace_id", workspaceID, "pid", info.PID, "error", err)
	}

	if WaitForProcessExit(info.PID, stopSIGTERMWaitTimeout) {
		_ = reg.Unregister(workspaceID)
		_ = os.Remove(PidPathForWorkspace(workspaceID))
		_ = os.Remove(info.SocketPath)
		return nil
	}

	// SIGTERM ignored. Without this escalation a single wedged daemon blocks
	// every subsequent `ox daemon start` for the workspace, forever.
	slog.Warn("stale daemon ignored SIGTERM, escalating to SIGKILL", "workspace_id", workspaceID, "pid", info.PID)
	if err := signalProcessFn(info.PID, sigKILL); err != nil {
		slog.Warn("failed to SIGKILL stale daemon", "workspace_id", workspaceID, "pid", info.PID, "error", err)
	}

	if WaitForProcessExit(info.PID, stopSIGKILLWaitTimeout) {
		_ = reg.Unregister(workspaceID)
		_ = os.Remove(PidPathForWorkspace(workspaceID))
		_ = os.Remove(info.SocketPath)
		return nil
	}
	return fmt.Errorf("stale daemon %d did not exit after SIGKILL", info.PID)
}

// gateReplacement runs the target preflight when the caller stops pid to
// replace it; a stop-only caller passes.
func gateReplacement(replacing bool, workspaceID, repoRoot string, pid int) error {
	if !replacing {
		return nil
	}
	if err := preflightReplacement(workspaceID, repoRoot); err != nil {
		slog.Info("leaving the running daemon in place: this process cannot host its replacement",
			"workspace_id", workspaceID, "pid", pid, "error", err)
		return fmt.Errorf("daemon %d is running and this process cannot replace it: %w", pid, err)
	}
	return nil
}

// WaitForProcessExit polls signal 0 until the process exits or timeout is reached.
// Returns true if the process exited, false if it's still alive after timeout.
func WaitForProcessExit(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return true // process exited
		}
		time.Sleep(processExitPollInterval)
	}
	return false
}

// processAlive reports whether pid names a live process. EPERM from signal 0
// means the process exists but this caller may not signal it, the normal
// answer inside a sandbox. Reading it as "dead" unregistered a healthy daemon
// and deleted its socket (sageox/ox#2081). Only other errors (ESRCH) mean gone.
func processAlive(pid int) bool {
	err := signalProcessFn(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// probeDaemonHostFn is the socket half of PreflightReplacement. A seam so
// tests can stage a sandboxed caller.
var probeDaemonHostFn = probeDaemonHost

// probeDaemonHost proves this process could bind the daemon socket at
// socketPath and connect to it, the two things a sandbox denied while still
// allowing file writes. It binds a short unused name beside socketPath, in the
// directory the replacement binds in, and never touches socketPath itself: a
// temp-directory probe failed on a long TMPDIR even where the real socket
// fits, and passed where the real directory is denied.
func probeDaemonHost(socketPath string) error {
	if err := checkSocketPathFits(socketPath); err != nil {
		return err
	}
	path := claimTempPath(filepath.Dir(socketPath))
	l, err := listen(path)
	if err != nil {
		return fmt.Errorf("bind probe socket: %w", err)
	}
	// the listener does not unlink on close (see listen)
	defer cleanupSocket(path)
	defer func() { _ = l.Close() }()
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		if c, err := l.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	c, err := dial(path)
	if err != nil {
		return fmt.Errorf("connect probe socket: %w", err)
	}
	_ = c.Close()
	<-accepted
	return nil
}

// KillStaleDaemonForCurrentWorkspace is the public entry point for pre-start kill.
// Called by `ox daemon start` CLI command.
func KillStaleDaemonForCurrentWorkspace() error {
	return KillStaleDaemon(CurrentWorkspaceID())
}

// buildDaemonArgs constructs command-line arguments for starting a daemon subprocess.
// Includes --repo flag for ps identification when repoName is non-empty.
func buildDaemonArgs(repoName string) []string {
	args := []string{"daemon", "start", "--foreground"}
	if repoName != "" {
		args = append(args, "--repo="+repoName)
	}
	return args
}

// findProjectRootForDaemon returns the project root for setting daemon CWD.
// Uses canonical config.FindProjectRoot; falls back to os.Getwd if no .sageox/ found.
// NOTE: must be called BEFORE StabilizeCWD() which changes cwd to $HOME.
func findProjectRootForDaemon() string {
	if root := config.FindProjectRoot(); root != "" {
		return root
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	slog.Warn("findProjectRootForDaemon: no .sageox/ found, falling back to cwd", "cwd", cwd)
	return cwd
}

// stopPreMigrationDaemons stops daemons an older ox left listening in the
// shared temp directory. dial authenticates the peer UID, so another user's
// socket planted there is never trusted.
func stopPreMigrationDaemons(currentID, legacyID string) {
	ids := []string{currentID}
	if legacyID != currentID {
		ids = append(ids, legacyID)
	}
	for _, id := range ids {
		socket := paths.PreMigrationDaemonSocketFile(id)
		if socket == "" || socket == SocketPathForWorkspace(id) {
			continue
		}
		// The shared temp directory is writable by others, so the name may be a
		// symlink to some other daemon's socket. Stop only a real socket whose
		// daemon reports this very workspace.
		if info, err := os.Lstat(socket); err != nil || info.Mode().Type() != os.ModeSocket {
			continue
		}
		client := NewClientWithSocket(socket)
		if err := client.Ping(); err != nil {
			continue
		}
		status, err := client.Status()
		if err != nil || status.WorkspacePath == "" ||
			(RepoBasedWorkspaceID(status.WorkspacePath) != id && WorkspaceID(status.WorkspacePath) != id) {
			slog.Warn("leaving daemon on pre-migration socket: workspace not confirmed", "workspace_id", id, "socket", socket)
			continue
		}
		slog.Info("stopping daemon on pre-migration socket", "workspace_id", id, "socket", socket)
		if err := client.Stop(); err != nil {
			slog.Warn("failed to stop pre-migration daemon", "workspace_id", id, "error", err)
			continue
		}
		time.Sleep(preMigrationStopWait)
	}
}

// preMigrationStopWait gives a stopped pre-migration daemon time to release
// its socket and lock before the new daemon starts; tests shorten it.
var preMigrationStopWait = 500 * time.Millisecond

// stopLegacyDaemon stops a daemon running under the old path-based workspace ID.
// This handles migration from path-hash to repo_id-hash identity: when the new
// repo-based ID differs from the old path-based ID, we stop the old daemon so
// the new one can take over.
func stopLegacyDaemon(currentID, legacyID string) {
	// same hash means no migration needed (non-initialized repo, or hash collision)
	if legacyID == currentID {
		return
	}

	legacySocket := SocketPathForWorkspace(legacyID)
	client := NewClientWithSocket(legacySocket)

	if err := client.Ping(); err != nil {
		// legacy daemon not running, clean up stale socket if present
		_ = os.Remove(legacySocket)
		return
	}

	slog.Info("stopping legacy path-based daemon", "legacy_id", legacyID, "new_id", currentID)

	if err := client.Stop(); err != nil {
		slog.Warn("failed to stop legacy daemon", "legacy_id", legacyID, "error", err)
		return
	}

	// brief wait for graceful shutdown
	time.Sleep(500 * time.Millisecond)

	// clean up stale socket if still present
	_ = os.Remove(legacySocket)
}

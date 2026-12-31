package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/daemon/hooks"
	"github.com/sageox/ox/internal/doctor/autofix"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/flags"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/observability"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/perf"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/version"
	whisperstore "github.com/sageox/ox/internal/whisper/store"
)

// daemonGCPercent is the GC target (GOGC) applied at startup when the operator
// hasn't set GOGC. Lower than the default 100 to cap the heap high-water during
// allocation-heavy CodeDB indexing. See Start() for the rationale and numbers.
const daemonGCPercent = 50

// Version returns the daemon version including build timestamp.
// Used for heartbeat version comparison to detect when CLI has been rebuilt.
// Includes BuildDate so dirty rebuilds (same git hash) still trigger restart.
func Version() string {
	return version.Full()
}

// Restart loop detection constants.
// If daemon restarts more than maxRestartsInWindow times within restartWindow,
// it's considered a restart loop and we add throttle delays.
const (
	restartWindow       = 5 * time.Minute // window to detect restart loops
	maxRestartsInWindow = 3               // max restarts before throttling
	maxThrottleDelay    = 2 * time.Minute // max delay between restart attempts
	minThrottleDelay    = 5 * time.Second // starting delay
	restartHistoryFile  = "daemon-restarts.json"
)

// Shutdown budgets. shutdown() waits for the CodeDB indexer, then for the
// daemon's own goroutines; these bound each wait.
const (
	shutdownCodeDBDrainTimeout   = 30 * time.Second
	shutdownGoroutineWaitTimeout = 5 * time.Second

	// MaxGracefulShutdown is the longest a healthy daemon takes to exit after a
	// stop request: the two waits above, back to back. Callers that wait for the
	// daemon to exit (`ox daemon stop`/`restart`) derive their patience from
	// this so the two can never drift apart — a CLI that gives up after 2s
	// reports "did not stop" for a daemon that is correctly draining.
	MaxGracefulShutdown = shutdownCodeDBDrainTimeout + shutdownGoroutineWaitTimeout
)

// daemonMaxProcs bounds how many cores the daemon's Go code runs on at once.
// Indexing and reconcile finish later, never hotter.
const daemonMaxProcs = 2

// ErrNotRunning indicates the daemon is not running.
var ErrNotRunning = errors.New("daemon not running")

// ErrShutdownTimeout indicates goroutines did not finish within the timeout.
var ErrShutdownTimeout = errors.New("shutdown timeout: goroutines did not finish in time")

// restartHistory tracks recent daemon starts for loop detection.
type restartHistory struct {
	Restarts []time.Time `json:"restarts"`
}

// restartHistoryPath returns the path to the restart history file.
func restartHistoryPath() string {
	return filepath.Join(config.GetUserConfigDir(), restartHistoryFile)
}

// loadRestartHistory loads the restart history from disk.
func loadRestartHistory() (*restartHistory, error) {
	data, err := os.ReadFile(restartHistoryPath())
	if err != nil {
		if os.IsNotExist(err) {
			return &restartHistory{}, nil
		}
		return nil, err
	}
	var h restartHistory
	if err := json.Unmarshal(data, &h); err != nil {
		return &restartHistory{}, nil // corrupt file, start fresh
	}
	return &h, nil
}

// saveRestartHistory saves the restart history to disk.
func saveRestartHistory(h *restartHistory) error {
	// prune old entries (keep only those within window)
	cutoff := time.Now().Add(-restartWindow)
	var recent []time.Time
	for _, t := range h.Restarts {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	h.Restarts = recent

	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return os.WriteFile(restartHistoryPath(), data, 0600)
}

// recordRestart adds the current time to restart history.
func recordRestart() error {
	h, err := loadRestartHistory()
	if err != nil {
		h = &restartHistory{} // unreadable history: start fresh rather than dereference nil
	}
	h.Restarts = append(h.Restarts, time.Now())
	return saveRestartHistory(h)
}

// checkRestartLoop checks if we're in a restart loop and returns throttle delay.
// Returns 0 if no throttling needed.
func checkRestartLoop(logger *slog.Logger) time.Duration {
	h, err := loadRestartHistory()
	if err != nil {
		return 0
	}

	// count restarts within window
	cutoff := time.Now().Add(-restartWindow)
	count := 0
	for _, t := range h.Restarts {
		if t.After(cutoff) {
			count++
		}
	}

	if count < maxRestartsInWindow {
		return 0
	}

	// calculate exponential backoff: 5s, 10s, 20s, 40s, ... up to 2min
	excess := count - maxRestartsInWindow
	delay := minThrottleDelay
	for i := 0; i < excess && delay < maxThrottleDelay; i++ {
		delay *= 2
	}
	if delay > maxThrottleDelay {
		delay = maxThrottleDelay
	}

	logger.Warn("restart loop detected, throttling",
		"restart_count", count,
		"window", restartWindow,
		"delay", delay,
	)
	return delay
}

// Daemon manages background ledger sync operations.
type Daemon struct {
	config *Config
	logger *slog.Logger

	// lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// components
	server                 *Server
	service                *daemonServiceImpl
	scheduler              *SyncScheduler
	watcher                *Watcher
	heartbeat              *HeartbeatHandler
	telemetry              *TelemetryCollector
	friction               *FrictionCollector
	issues                 *IssueTracker
	codedb                 *CodeDBManager
	agentWorker            *agentwork.Manager
	sessionFinalizeHandler *agentwork.SessionFinalizeHandler
	sessionWatcher         *agentwork.SessionWatcherManager
	liveSessions           *LiveSessions // real-time session streaming (ADR-247); nil without a ledger/endpoint
	teammateComments       *teammateCommentInbox
	whisperRegistry        *WhisperRegistry
	murmurNudgeSource      *MurmurNudgeSource
	projectWatcher         *GitPollWatcher
	dbMaintenance          *DBMaintenanceScheduler
	settingsFetcher        *SettingsFetcher
	eventBus               *hooks.EventBus
	tracer                 *observability.DaemonTracer
	autofixSched           *autofix.Scheduler

	// state
	mu               sync.Mutex
	running          bool
	restartRequested bool      // set when version mismatch triggers restart
	wasSuperseded    bool      // set when exiting because another daemon took over
	startTime        time.Time // daemon start time for uptime tracking
	envToken         string    // auth.EnvTokenFingerprint when created, reported as StatusData.EnvToken
	lastActivity     time.Time // tracks last activity for inactivity timeout
	pendingWorkSince time.Time // when pending work was first detected during inactivity (zero = no pending work)

	// cachedWorkspacePath is set BEFORE StabilizeCWD() so that later code
	// never falls back to os.Getwd() (which returns $HOME post-stabilize)
	cachedWorkspacePath string

	// startup timing (written once in Start(), read by IPC status handler)
	startupDurationMs  atomic.Int64
	throttleDurationMs atomic.Int64

	// doctorRunning is the single-flight guard for the async Doctor()
	// RPC. CompareAndSwap from false→true claims the slot for a new
	// pass; concurrent callers get AlreadyRunning=true and no work.
	// The goroutine clears it via Store(false) on exit.
	doctorRunning atomic.Bool

	// globalSyncLease is the per-(user, endpoint) flock lease that
	// authorizes this daemon to do team-context pulls and KB
	// ListBubbles. nil when another daemon owns the lease — the
	// daemon still runs every per-repo ticker. Acquired in
	// initComponents and released in shutdown. See bead ox-6zme.
	globalSyncLease *Lease

	// ledgerSymlinkStartupBoundOverride overrides ledgerSymlinkStartupBound
	// in tests (0 = use default 2s).
	ledgerSymlinkStartupBoundOverride time.Duration
}

// New creates a new daemon instance.
func New(config *Config, logger *slog.Logger) *Daemon {
	if config == nil {
		config = DefaultConfig()
	}
	if logger == nil {
		logger = slog.Default()
	}

	return &Daemon{
		config:       config,
		logger:       logger,
		envToken:     auth.EnvTokenFingerprint(endpoint.GetForProject(config.ProjectRoot)),
		lastActivity: time.Now(), // initialize activity timestamp
	}
}

// activeAgentIDs lists the agents the heartbeat handler has seen, the candidates
// for owning a live recording folder. Nil before the handler exists.
func (d *Daemon) activeAgentIDs() []string {
	if d.heartbeat == nil {
		return nil
	}
	var ids []string
	for _, a := range d.heartbeat.GetActivitySummary().Agents {
		ids = append(ids, a.Key)
	}
	return ids
}

// recordActivity updates the last activity timestamp.
func (d *Daemon) recordActivity() {
	d.mu.Lock()
	d.lastActivity = time.Now()
	d.mu.Unlock()
}

// timeSinceLastActivity returns duration since last activity.
func (d *Daemon) timeSinceLastActivity() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return time.Since(d.lastActivity)
}

// checkDeadAgentsAndFinalize scans tracked agents for dead PIDs and immediately
// enqueues orphaned sessions for finalization. This is the fast path: agent dies
// → heartbeat check detects (~seconds) → finalization queued → daemon stays alive.
func (d *Daemon) checkDeadAgentsAndFinalize() {
	if d.heartbeat == nil || d.agentWorker == nil || d.config.LedgerPath == "" {
		return
	}

	tracker := d.heartbeat.GetAgentActivity()
	keys := tracker.Keys()
	now := time.Now()

	var evicted int
	for _, agentID := range keys {
		last := tracker.Last(agentID)
		if now.Sub(last) <= IdleThreshold {
			continue // recently active, skip
		}

		pid := d.heartbeat.GetAgentPID(agentID)
		if pid <= 0 {
			continue // no PID known
		}

		proc, err := os.FindProcess(pid)
		if err != nil || proc.Signal(syscall.Signal(0)) != nil {
			d.logger.Debug("agent PID dead, checking for orphaned sessions",
				"agent_id", agentID, "pid", pid,
			)

			if d.sessionFinalizeHandler != nil {
				if d.sessionWatcher != nil {
					d.sessionWatcher.Cleanup()
				}
				items := d.sessionFinalizeHandler.DetectOrphanedForAgent(d.config.LedgerPath, agentID, pid)
				for _, item := range items {
					if d.agentWorker.Enqueue(item) {
						d.logger.Info("enqueued orphaned session for finalization",
							"agent_id", agentID, "dedup_key", item.DedupKey,
						)
					}
				}
			}

			tracker.Clear(agentID)
			d.heartbeat.ClearAgentPID(agentID)
			evicted++
		}
	}
	if evicted > 0 {
		d.logger.Info("evicted dead agents from tracker", "count", evicted)
	}
}

// hasPendingWork returns true if there are queued/in-flight finalization items
// or active session watchers.
func (d *Daemon) hasPendingWork() bool {
	if d.agentWorker != nil && d.agentWorker.HasPendingWork() {
		return true
	}
	if d.sessionWatcher != nil && len(d.sessionWatcher.ActiveSessions()) > 0 {
		return true
	}
	// a first Ledger clone can download for many minutes with no IPC traffic;
	// exiting idle would cancel it and the next start would begin from zero
	if d.scheduler != nil && d.scheduler.clonesInFlight() {
		return true
	}
	return false
}

// RestartRequested returns true if the daemon stopped to be re-executed: after
// a version mismatch, to run the updated binary, or under disposable_machine
// once the Ledger's first clone lands.
func (d *Daemon) RestartRequested() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.restartRequested
}

// startAutofix starts the periodic auto-fix scheduler (ox-0xgx). It runs the
// registered auto-fix-safe doctor checks on a slow cadence so silent drift
// (init artifacts reverted from git, legacy hook formats in settings.json,
// etc.) gets repaired without anyone typing `ox doctor`. The set of checks
// lives in internal/doctor/autofix/default_checks.go and is intentionally
// small at first — incremental migration of cmd/ox/doctor_*.go auto-safe
// checks happens in follow-up beads.
//
// Off under disposable_machine: the machine runs one job, and the checks
// rewrite files in every Ledger under the home, not only this job's.
func (d *Daemon) startAutofix() {
	if d.config.ProjectRoot == "" || d.config.DisposableMachine {
		return
	}
	autofixReg := autofix.Default()
	d.autofixSched = autofix.NewScheduler(autofixReg, d.logger,
		func() []string { return []string{d.config.ProjectRoot} },
		d.routeAutofixResult)
	d.autofixSched.SetLedgerPaths(d.autofixLedgerPaths)
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.autofixSched.Run(d.ctx)
	}()
}

// restartAfterFirstLedgerClone picks up a Ledger cloned after startup.
// LedgerPath and its dependent components are fixed at start on every machine.
func (d *Daemon) restartAfterFirstLedgerClone() {
	if d.config.LedgerPath != "" {
		return
	}
	d.scheduler.SetLedgerClonedCallback(func(ledgerPath string) {
		if d.config.DisposableMachine {
			// This machine made the clone. Its restarted disposable daemon must
			// not clear git locks that this machine's own commands now hold.
			if err := writeLedgerLockMarker(ledgerLocksClearedMarker(ledgerPath)); err != nil {
				d.logger.Warn("could not record that the Ledger's git locks were cleared", "path", ledgerPath, "error", err)
				return
			}
		}
		d.logger.Info("restarting to pick up the Ledger's first clone", "path", ledgerPath)
		d.requestRestart()
	})
}

// requestRestart stops the daemon so that runDaemonForeground re-executes it.
func (d *Daemon) requestRestart() {
	d.mu.Lock()
	d.restartRequested = true
	d.mu.Unlock()
	go func() {
		_ = d.Stop() // best-effort; caller checks RestartRequested() and re-execs regardless
	}()
}

// Start starts the daemon in the foreground.
// This blocks until Stop is called or a termination signal is received.
func (d *Daemon) Start() error {
	startTotal := time.Now()

	// check for restart loop before proceeding
	var throttleDuration time.Duration
	if delay := checkRestartLoop(d.logger); delay > 0 {
		d.logger.Info("throttling startup due to restart loop", "delay", delay)
		throttleStart := time.Now()
		time.Sleep(delay)
		throttleDuration = time.Since(throttleStart)
	}

	// record this startup attempt for loop detection, unless the spawner
	// killed a live daemon to make room for us: that restart is deliberate
	if os.Getenv(supersedeEnvVar) != "" {
		_ = os.Unsetenv(supersedeEnvVar) // don't leak to children we spawn
		d.logger.Debug("startup supersedes a live daemon, not recording restart")
	} else if err := recordRestart(); err != nil {
		d.logger.Debug("failed to record restart", "error", err)
	}

	d.mu.Lock()
	if d.running {
		d.mu.Unlock()
		return errors.New("daemon already running")
	}

	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.running = true
	d.mu.Unlock()

	d.logger.Info("daemon starting", "ledger", d.config.LedgerPath, "version", Version())

	// register in daemon registry for multi-daemon support
	// use ProjectRoot (the actual workspace), not LedgerPath
	// NOTE: must happen BEFORE StabilizeCWD() which changes cwd to $HOME
	workspacePath := d.config.ProjectRoot
	if workspacePath == "" {
		d.logger.Warn("daemon config missing ProjectRoot, falling back to cwd")
		workspacePath, _ = os.Getwd()
	}
	// cache for later use (after StabilizeCWD, os.Getwd returns $HOME)
	d.cachedWorkspacePath = workspacePath

	// Self-heal "init was reverted from git" before we cache the workspace ID.
	// If .sageox/config.json is missing but the surviving local state still
	// encodes a repo_id (config.local.toml ledger path or .repo_<uuid> marker),
	// write it back so RegisterDaemon → CurrentWorkspaceID picks the
	// repo-id-derived workspace_id the CLI will also compute. Without this,
	// the daemon registers under a path-hash workspace_id the CLI provably
	// cannot recompute, and every IPC call sees "daemon unavailable".
	if backfilled, err := config.BackfillProjectConfigFromLocalState(workspacePath); err != nil {
		d.logger.Warn("config.json backfill failed", "error", err, "workspace", workspacePath)
	} else if backfilled {
		d.logger.Info("recovered .sageox/config.json from local state",
			"workspace", workspacePath,
			"reason", "init artifacts likely reverted from git")
	}

	// Prove, then claim (sageox/ox#2081). The registry entry, PID file and
	// socket path are how a running daemon learns it was replaced, so a daemon
	// that cannot serve must touch none of them. One spawned inside an AI
	// coworker's sandbox registered first, then could neither bind nor write
	// the Ledger, and the healthy daemon shut down as "superseded".
	listener, err := d.proveCanServe()
	if err != nil {
		d.logger.Error("daemon cannot serve this workspace from here, exiting without claiming it",
			"workspace", workspacePath, "ledger", d.config.LedgerPath, "error", err)
		d.mu.Lock()
		d.running = false
		cancel := d.cancel
		d.mu.Unlock()
		cancel()
		return fmt.Errorf("daemon cannot serve workspace %s: %w", workspacePath, err)
	}

	// Memory footprint: CodeDB indexing is allocation-heavy (tree-sitter parsing
	// churns multiple GB). At the default GOGC=100 the heap grows to ~2x live
	// before a collection, which roughly doubled the daemon's RSS high-water
	// during indexing (measured ~1.5 GB peak → ~0.7 GB at GOGC=50, ~10% more GC
	// CPU during heavy phases — a good trade for a background daemon). Respect an
	// explicit operator GOGC; only apply the tighter default when unset.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(daemonGCPercent)
		d.logger.Debug("set GC target", "gogc", daemonGCPercent)
	}

	// Background work must never compete with the coworker's foreground work.
	// Do this before any worker starts so the threads and git children they
	// spawn inherit the lower priority.
	if err := lowerDaemonPriority(); err != nil {
		d.logger.Debug("could not lower daemon priority", "error", err)
	}
	// Cap parallelism too: the daemon's work is batch work, and an unbounded
	// index pass used every core it could get (185% measured).
	if runtime.GOMAXPROCS(0) > daemonMaxProcs {
		runtime.GOMAXPROCS(daemonMaxProcs)
	}
	d.logger.Info("daemon priority", "nice", daemonNiceness, "gomaxprocs", runtime.GOMAXPROCS(0))

	// write PID file (informational only)
	if err := d.writePidFile(); err != nil {
		d.logger.Warn("failed to write pid file", "error", err)
	}

	if err := RegisterDaemon(workspacePath, Version()); err != nil {
		d.logger.Warn("failed to register daemon", "error", err)
	}

	// move CWD to $HOME so git commands don't fail if the original CWD
	// is deleted (e.g. tmpdir cleanup on macOS). Must happen after
	// workspace ID is cached and PID file is written.
	StabilizeCWD()

	// start IPC server — daemonServiceImpl is a thin shim over *Daemon that
	// implements DaemonService; components (scheduler, heartbeat, etc.) are
	// initialized below, so all methods guard against nil receivers.
	d.service = &daemonServiceImpl{d}
	d.server = NewServerWithService(d.logger, d.service)
	d.server.adoptListener(listener)

	setupDuration := d.initComponents()

	d.startWorkers()

	// record startup timing
	totalDuration := time.Since(startTotal)
	d.startupDurationMs.Store(totalDuration.Milliseconds())
	d.throttleDurationMs.Store(throttleDuration.Milliseconds())
	d.logger.Info("daemon startup complete",
		"total", totalDuration,
		"throttle", throttleDuration,
		"setup", setupDuration,
	)

	// NOTE: no activity callback on scheduler — the daemon's own background
	// syncs must NOT reset the inactivity timer, or it will never self-exit.

	// handle shutdown signals (SIGINT, SIGTERM, SIGHUP on Unix)
	// these handle explicit kills (e.g., `ox daemon stop` sends SIGTERM via IPC)
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, shutdownSignals()...)

	// inactivity check ticker (only if timeout is configured)
	var inactivityTicker *time.Ticker
	var inactivityChan <-chan time.Time
	if d.config.InactivityTimeout > 0 {
		// check every 5 minutes or 1/10th of timeout, whichever is smaller
		checkInterval := d.config.InactivityTimeout / 10
		if checkInterval > 5*time.Minute {
			checkInterval = 5 * time.Minute
		}
		if checkInterval < time.Minute {
			checkInterval = time.Minute
		}
		inactivityTicker = time.NewTicker(checkInterval)
		inactivityChan = inactivityTicker.C
		defer inactivityTicker.Stop()
		d.logger.Info("inactivity timeout enabled", "timeout", d.config.InactivityTimeout, "check_interval", checkInterval)
	}

	// socket self-check ticker: detect when another daemon has taken over our socket
	var socketCheckTicker *time.Ticker
	var socketCheckChan <-chan time.Time
	if d.config.SocketCheckInterval > 0 {
		socketCheckTicker = time.NewTicker(d.config.SocketCheckInterval)
		socketCheckChan = socketCheckTicker.C
		defer socketCheckTicker.Stop()
		d.logger.Info("socket self-check enabled", "interval", d.config.SocketCheckInterval)
	}

	for {
		select {
		case sig := <-sigChan:
			d.logger.Info("received signal", "signal", sig)
			return d.shutdown()
		case <-d.ctx.Done():
			d.logger.Info("context canceled")
			return d.shutdown()
		case <-socketCheckChan:
			if superseded() {
				d.logger.Info("registry PID changed, shutting down (superseded by new daemon)")
				d.wasSuperseded = true
				return d.shutdown()
			}
		case <-inactivityChan:
			// fast-path: detect dead agent PIDs and immediately enqueue orphaned sessions
			d.checkDeadAgentsAndFinalize()

			// check if ledger path still exists (handles directory renames/moves)
			if d.config.LedgerPath != "" {
				if _, err := os.Stat(d.config.LedgerPath); os.IsNotExist(err) {
					d.logger.Info("ledger path no longer exists, exiting", "path", d.config.LedgerPath)
					return d.shutdown()
				}
			}

			inactiveDuration := d.timeSinceLastActivity()
			uptime := time.Since(d.startTime)
			if d.inactivityExitDue(inactiveDuration, uptime) {
				d.logger.Info("shutting down due to inactivity", "inactive_duration", inactiveDuration, "timeout", d.config.InactivityTimeout, "uptime", uptime)
				return d.shutdown()
			}
		}
	}
}

// inactivityExitDue decides one inactivity tick: true means the daemon should
// shut down now. It also keeps the pending-work grace bookkeeping.
func (d *Daemon) inactivityExitDue(inactiveDuration, uptime time.Duration) bool {
	minUptime := time.Minute // don't exit before 1 minute of runtime
	if inactiveDuration < d.config.InactivityTimeout || uptime < minUptime {
		// reset pending work tracker when not past inactivity timeout
		d.mu.Lock()
		d.pendingWorkSince = time.Time{}
		d.mu.Unlock()
		d.logger.Debug("inactivity check", "inactive_duration", inactiveDuration, "timeout", d.config.InactivityTimeout)
		return false
	}

	// Indexing outranks the pending-work grace period below: a first index of
	// a large repo runs for an hour or more, so exiting when the grace period
	// lapsed would cancel it just as the inactivity timeout did (a live daemon
	// lost a 55 minute index this way). The pass ends on its own, capped by
	// maxIndexDuration, so this cannot keep the daemon alive indefinitely.
	if d.codedbIndexing() {
		d.logger.Info("inactivity timeout reached but codedb indexing is running, delaying exit",
			"inactive_duration", inactiveDuration,
		)
		return false
	}

	// check for pending work before exiting
	if d.hasPendingWork() {
		d.mu.Lock()
		if d.pendingWorkSince.IsZero() {
			d.pendingWorkSince = time.Now()
			d.mu.Unlock()
			d.logger.Info("inactivity timeout reached but pending work exists, delaying exit",
				"inactive_duration", inactiveDuration,
				"grace_period", d.config.PendingWorkGracePeriod,
			)
			return false
		}
		graceElapsed := time.Since(d.pendingWorkSince)
		d.mu.Unlock()
		if graceElapsed < d.config.PendingWorkGracePeriod {
			d.logger.Debug("pending work grace period active",
				"elapsed", graceElapsed,
				"grace_period", d.config.PendingWorkGracePeriod,
			)
			return false
		}
		d.logger.Warn("pending work grace period exceeded, shutting down anyway",
			"grace_elapsed", graceElapsed,
			"grace_period", d.config.PendingWorkGracePeriod,
		)
	}
	return true
}

// codedbIndexing reports whether the code index manager has an index pass in
// flight. The manager exists only when the daemon has a project root.
func (d *Daemon) codedbIndexing() bool {
	return d.codedb != nil && d.codedb.IsIndexing()
}

// getAgentSessions returns active agent sessions from the heartbeat handler.
// Converts the activity tracker data into AgentSession structs.
// Deprecated: Use getAgentInstances instead.
func (d *Daemon) getAgentSessions() []AgentSession {
	if d.heartbeat == nil {
		return nil
	}

	// use cached workspace path (set before StabilizeCWD changed cwd to $HOME)
	workspacePath := d.cachedWorkspacePath
	if workspacePath == "" {
		workspacePath = d.config.ProjectRoot
	}

	tracker := d.heartbeat.GetAgentActivity()
	keys := tracker.Keys()
	sessions := make([]AgentSession, 0, len(keys))

	now := time.Now()
	idleThreshold := IdleThreshold

	for _, agentID := range keys {
		last := tracker.Last(agentID)
		count := tracker.Count(agentID)

		status := StatusActive
		if now.Sub(last) > idleThreshold {
			status = StatusIdle
		}

		sessions = append(sessions, AgentSession{
			AgentID:        agentID,
			WorkspacePath:  workspacePath,
			LastHeartbeat:  last,
			HeartbeatCount: count,
			Status:         status,
		})
	}

	return sessions
}

// heartbeatAgentResolver adapts HeartbeatHandler to ActiveAgentResolver
// for use by the file-change murmur publisher.
type heartbeatAgentResolver struct {
	heartbeat *HeartbeatHandler
}

func (r *heartbeatAgentResolver) ActiveAgentIDs() []string {
	if r.heartbeat == nil {
		return nil
	}
	tracker := r.heartbeat.GetAgentActivity()
	keys := tracker.Keys()
	now := time.Now()
	var active []string
	for _, id := range keys {
		last := tracker.Last(id)
		elapsed := now.Sub(last)
		if elapsed > StaleThreshold {
			continue
		}
		// Check PID liveness — a dead PID with a stale-ish heartbeat means exited.
		pid := r.heartbeat.GetAgentPID(id)
		if pid > 0 {
			proc, err := os.FindProcess(pid)
			if err != nil || proc.Signal(syscall.Signal(0)) != nil {
				if elapsed > IdleThreshold {
					continue
				}
			}
		}
		active = append(active, id)
	}
	return active
}

// getAgentInstances returns active agent instances from the heartbeat handler.
// Converts the activity tracker data into InstanceInfo structs.
func (d *Daemon) getAgentInstances() []InstanceInfo {
	if d.heartbeat == nil {
		return nil
	}

	// use cached workspace path (set before StabilizeCWD changed cwd to $HOME)
	workspacePath := d.cachedWorkspacePath
	if workspacePath == "" {
		workspacePath = d.config.ProjectRoot
	}

	tracker := d.heartbeat.GetAgentActivity()
	keys := tracker.Keys()
	instances := make([]InstanceInfo, 0, len(keys))

	now := time.Now()

	for _, agentID := range keys {
		last := tracker.Last(agentID)
		count := tracker.Count(agentID)

		elapsed := now.Sub(last)

		// Instant liveness check: if we know the PID, trust it over heartbeat timing.
		// A living process is always shown (no stale cutoff). A dead PID is always exited.
		agentPID := d.heartbeat.GetAgentPID(agentID)
		pidAlive := false
		if agentPID > 0 {
			proc, procErr := os.FindProcess(agentPID)
			pidAlive = procErr == nil && proc.Signal(syscall.Signal(0)) == nil
		}

		// skip stale instances with no known-live PID — likely ended session
		if elapsed > StaleThreshold && !pidAlive {
			continue
		}

		status := StatusActive
		if elapsed > IdleThreshold {
			status = StatusIdle
		}
		// Only mark exited if PID is dead AND the heartbeat is stale.
		// Hook heartbeats set ParentPID to the short-lived shell subprocess PID, which
		// dies immediately after the hook. A fresh heartbeat means the agent is still
		// active even if the most-recently-recorded PID is gone.
		if agentPID > 0 && !pidAlive && elapsed > IdleThreshold {
			status = StatusExited
		}

		ctxStats := d.heartbeat.GetAgentContextStats(agentID)
		instances = append(instances, InstanceInfo{
			AgentID:                         agentID,
			WorkspacePath:                   workspacePath,
			LastHeartbeat:                   last,
			HeartbeatCount:                  count,
			Status:                          status,
			CumulativeContextTokens:         ctxStats.ContextTokens,
			CumulativeContextTokensBySource: ctxStats.ContextTokensBySource,
			CumulativeContextTokensByKBType: ctxStats.ContextTokensByKBType,
			CommandCount:                    ctxStats.CommandCount,
			ParentAgentID:                   d.heartbeat.GetAgentParentID(agentID),
			AgentType:                       d.heartbeat.GetAgentType(agentID),
			ParentPID:                       d.heartbeat.GetAgentPID(agentID),
			LastWhisper:                     d.heartbeat.GetAgentLastWhisper(agentID),
			PrincipalID:                     d.heartbeat.GetAgentPrincipalID(agentID),
		})
	}

	return instances
}

// Stop stops the daemon gracefully.
func (d *Daemon) Stop() error {
	d.mu.Lock()
	if !d.running {
		d.mu.Unlock()
		return ErrNotRunning
	}
	d.running = false // set before cancel to prevent Start() race
	cancel := d.cancel
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	return nil
}

// shutdown performs graceful shutdown.
func (d *Daemon) shutdown() error {
	d.logger.Info("shutting down")

	// emit daemon.stopped event before tearing down
	if d.eventBus != nil {
		d.eventBus.Emit(context.Background(), hooks.Event{
			Name:    hooks.EventDaemonStopped,
			Project: d.config.ProjectRoot,
			RepoID:  config.GetRepoID(d.config.ProjectRoot),
		})
	}

	// record shutdown telemetry and flush before stopping
	if d.telemetry != nil {
		uptime := time.Since(d.startTime)
		d.telemetry.RecordDaemonShutdown(uptime, "graceful")
		d.telemetry.Stop() // flush and stop background sender
	}

	// stop friction collector and flush pending events
	if d.friction != nil {
		d.friction.Stop()
	}

	// flush pending trace spans before canceling context (exporter needs live HTTP)
	observability.Shutdown(context.Background())

	// close whisper registry (flush SQLite WAL before exit)
	if d.whisperRegistry != nil {
		if err := d.whisperRegistry.Close(); err != nil {
			d.logger.Warn("failed to close whisper registry", "error", err)
		}
	}

	// stop session watchers before canceling context
	if d.sessionWatcher != nil {
		d.sessionWatcher.StopAll()
	}

	// cancel context to stop all goroutines
	if d.cancel != nil {
		d.cancel()
	}

	// Release the global-sync lease as soon as global work is canceled so a
	// replacement daemon can acquire ownership during its startup path —
	// well before the CodeDB drain + wg.Wait below complete. cleanup() also
	// calls Release() (idempotent) for the supersession + early-failure
	// paths that bypass shutdown().
	d.releaseGlobalSyncLease()
	if d.scheduler != nil {
		d.scheduler.ReleaseGlobalSyncLease()
	}

	// CodeDB drain: the CheckFreshness indexing goroutine is NOT tracked by
	// d.wg (it owns its own per-pass context). Killing the daemon mid-bleve-
	// batch leaves a torn `_mapping` doc — store.openOrCreateBleveIndex
	// self-heals on next open, but draining cleanly avoids the recovery
	// cycle entirely. Wait up to 30s explicitly; bleve batches typically
	// flush in well under that. We do this BEFORE wg.Wait so the wg timeout
	// only governs the daemon's own goroutines.
	if d.codedb != nil {
		drainCtx, drainCancel := context.WithTimeout(context.Background(), shutdownCodeDBDrainTimeout)
		drainStart := time.Now()
		if err := d.codedb.WaitIdle(drainCtx); err != nil {
			d.logger.Warn("codedb did not drain before shutdown timeout; in-flight bleve batch may be killed",
				"waited", time.Since(drainStart), "err", err)
		} else if time.Since(drainStart) > 100*time.Millisecond {
			// only log when we actually waited — silent in the common case
			d.logger.Info("codedb drained before shutdown", "waited", time.Since(drainStart))
		}
		drainCancel()
	}

	// Wait for goroutines — codedb drain handled above out-of-band.
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()

	return d.awaitGoroutines(done, shutdownGoroutineWaitTimeout)
}

// awaitGoroutines finishes shutdown once the daemon's goroutines have exited
// (done is closed) or timeout elapses, whichever comes first. Either way the
// socket, PID file and registry entry are cleaned up; on timeout it returns
// ErrShutdownTimeout.
func (d *Daemon) awaitGoroutines(done <-chan struct{}, timeout time.Duration) error {
	select {
	case <-done:
		d.logger.Info("graceful shutdown complete")
		d.cleanup()
	case <-time.After(timeout):
		d.logger.Warn("shutdown timeout, forcing exit")
		// The process exits right after this returns, so straggler goroutines
		// die with it. What must NOT outlive it is the socket file, PID file
		// and registry entry: left behind they make the daemon look alive
		// (GetState trusts a socket file plus a registry PID) and leave the
		// next `ox daemon stop` dialing a socket with no listener. cleanup()
		// touches only those files and the already-released lease, never state
		// the stragglers use, and refuses to remove files a replacement daemon
		// now owns.
		d.cleanup()
		d.mu.Lock()
		d.running = false
		d.mu.Unlock()
		return ErrShutdownTimeout
	}

	d.mu.Lock()
	d.running = false
	d.mu.Unlock()

	return nil
}

// Liveness Detection: Socket Ping
//
// Claude manages the daemon process lifecycle (launching and killing), so flock-based
// locking is unnecessary. Having two daemons briefly run is harmless — one will shut
// down via inactivity timeout within 1 hour.
//
// We detect liveness by pinging the daemon over its Unix socket. PID file is kept
// as a secondary safety net for recovery scenarios (kill -9 to force-stop a hung daemon).
//
// See: docs/analysis/february-2026-ipc-analysis.md

// writePidFile writes the daemon PID to a file.
func (d *Daemon) writePidFile() error {
	pidPath := PidPath()

	// 0700 = owner-only directory access
	if err := os.MkdirAll(filepath.Dir(pidPath), 0700); err != nil {
		return err
	}

	// 0600 = owner read/write only (security: prevent other users from reading)
	return os.WriteFile(pidPath, []byte(fmt.Sprintf("%d", os.Getpid())), 0600)
}

// acquireGlobalSyncLease attempts to claim the per-endpoint global-sync
// flock for this daemon's lifetime. On success d.globalSyncLease is set
// and the scheduler will run team-context + KB ListBubbles ticks; on
// ErrNotOwner d.globalSyncLease stays nil and another daemon owns those
// responsibilities. Any other error is treated like ErrNotOwner — we'd
// rather have a daemon with degraded global sync than a daemon that
// refuses to start.
//
// Endpoint is normalized via NormalizeEndpoint before path resolution
// (the lease file path uses NormalizeSlug internally). An empty
// endpoint short-circuits without attempting the flock; there is no
// "global sync" to coordinate for an unconfigured daemon.
func (d *Daemon) acquireGlobalSyncLease(projectEndpoint string) {
	if projectEndpoint == "" {
		d.logger.Debug("global-sync lease: no endpoint, skipping acquire")
		return
	}
	ep := endpoint.NormalizeEndpoint(projectEndpoint)
	lease, err := AcquireGlobalSyncLease(ep)
	if err != nil {
		if errors.Is(err, ErrNotOwner) {
			d.logger.Info("global-sync lease held by another daemon", "endpoint", ep)
			return
		}
		d.logger.Warn("global-sync lease acquire failed; running as non-owner", "endpoint", ep, "error", err)
		return
	}
	d.globalSyncLease = lease
	d.logger.Info("global-sync lease acquired", "endpoint", ep)
}

// releaseGlobalSyncLease releases the per-endpoint flock if held. Safe
// to call when the lease was never acquired (nil receiver inside).
func (d *Daemon) releaseGlobalSyncLease() {
	if d.globalSyncLease == nil {
		return
	}
	if err := d.globalSyncLease.Release(); err != nil {
		d.logger.Warn("global-sync lease release failed", "error", err)
	} else {
		d.logger.Info("global-sync lease released", "endpoint", d.globalSyncLease.Endpoint())
	}
	d.globalSyncLease = nil
}

// cleanup removes PID and socket files.
// When the daemon was superseded by a new instance, skip removing the socket
// and registry entry — those now belong to the replacement daemon.
//
// Supersession is checked twice: d.wasSuperseded covers a takeover noticed by
// the socket self-check, and superseded() re-reads the registry now because
// shutdown can take up to MaxGracefulShutdown, long enough for `ox daemon
// restart` to start a replacement that registers under this same workspace ID
// and binds this same socket path after the self-check loop has already exited.
func (d *Daemon) cleanup() {
	// Release the global-sync lease regardless of supersession. flock is
	// auto-released on process exit, but Release() also unblocks the
	// next daemon's acquire attempt promptly when shutdown is graceful.
	d.releaseGlobalSyncLease()
	if d.scheduler != nil {
		d.scheduler.ReleaseGlobalSyncLease()
	}
	if !d.wasSuperseded && !superseded() {
		if err := UnregisterDaemon(); err != nil {
			d.logger.Warn("failed to unregister daemon", "error", err)
		}
		os.Remove(SocketPath())
		os.Remove(PidPath())
	}
}

// superseded returns true if another daemon has taken over this workspace.
// Checks the registry to see if a different PID is now registered for our workspace ID.
// This handles the case where a new daemon replaces the socket file (same path, different process).
func superseded() bool {
	reg, err := LoadRegistry()
	if err != nil {
		return false // can't tell, assume not superseded
	}
	info := reg.FindByWorkspaceID(CurrentWorkspaceID())
	if info == nil {
		// Entry missing — could be a race in registry writes or a cleared file.
		// Only evict when the registry positively names a different PID.
		return false
	}
	return info.PID != os.Getpid()
}

// DaemonState describes the lifecycle state of the daemon process.
type DaemonState int

const (
	// DaemonStateStopped: no PID file, dead process, or unreadable PID.
	DaemonStateStopped DaemonState = iota
	// DaemonStateStarting: process is alive but IPC not yet ready.
	// Normal during throttled restarts (up to 2 min) or fast initial startup.
	DaemonStateStarting
	// DaemonStateStuck: process alive, IPC unreachable, past the startup window.
	// PID file is older than startupStuckThreshold — the process likely hung in init.
	DaemonStateStuck
	// DaemonStateRunning: IPC socket is up and responding to pings.
	DaemonStateRunning
)

// startupStuckThreshold is how long a process can be alive without IPC before
// it's considered stuck rather than starting. Must exceed the maximum restart
// throttle delay (2 min) plus a generous startup window.
const startupStuckThreshold = 3 * time.Minute

// resolveSocketPath returns the socket path for the current repo's running daemon.
// Tries the current workspace socket first; falls back to a registry lookup by
// repo_id to handle workspace ID drift between binary versions (e.g., when the
// workspace ID computation changes but an older daemon is still running).
func resolveSocketPath() string {
	return resolveSocketPathForRepo("")
}

// resolveSocketPathForRepo returns the socket path for repoRoot's running
// daemon. When repoRoot is empty it falls back to the current working directory
// (and config.FindProjectRoot), preserving resolveSocketPath's behavior.
func resolveSocketPathForRepo(repoRoot string) string {
	var sock, dir string
	if repoRoot != "" {
		sock = SocketPathForWorkspace(RepoBasedWorkspaceID(repoRoot))
		dir = repoRoot
	} else {
		sock = SocketPath()
	}
	if _, err := os.Stat(sock); err == nil {
		return sock // fast path: workspace socket exists
	}

	// Socket missing for workspace ID — check registry for a daemon
	// registered under the same repo_id with a different workspace ID.
	if dir == "" {
		dir = config.FindProjectRoot()
	}
	if dir == "" {
		return sock
	}
	repoID := config.GetRepoID(dir)
	if info := FindDaemonForRepo(repoID); info != nil {
		if _, err := os.Stat(info.SocketPath); err == nil {
			slog.Debug("resolved daemon via registry fallback",
				"workspace_dir", dir,
				"registry_workspace", info.WorkspaceID,
				"repo_id", repoID)
			return info.SocketPath
		}
	}
	return sock
}

// pidForSocket looks up the PID registered for a given socket path in the daemon registry.
// Returns 0 if the socket path is not found in the registry.
func pidForSocket(socketPath string) int {
	reg, err := LoadRegistry()
	if err != nil {
		return 0
	}
	for _, info := range reg.Daemons {
		if info.SocketPath == socketPath {
			return info.PID
		}
	}
	return 0
}

// GetState returns the current lifecycle state of the daemon.
// This is the canonical way to check daemon status — prefer it over
// the boolean helpers IsRunning/IsStarting, which are thin wrappers.
func GetState() DaemonState {
	return getState(resolveSocketPath(), PidPath())
}

func getState(socketPath, pidPath string) DaemonState {
	// IPC ping is the authoritative check for a fully-running daemon.
	// Uses resolveSocketPath to handle workspace ID drift across binary versions.
	client := &Client{socketPath: socketPath, timeout: 2 * time.Second}
	if client.Ping() == nil {
		return DaemonStateRunning
	}

	// Ping failed. If the socket file exists AND the owning process is still alive,
	// the daemon is running but temporarily unable to respond (busy with GC, large sync).
	// Don't classify as stuck based on a timeout alone.
	// Cross-check with the registry: a stale socket from an ungraceful exit is NOT running.
	if _, err := os.Stat(socketPath); err == nil {
		if pid := pidForSocket(socketPath); pid > 0 {
			// processAlive reads EPERM as alive: a sandboxed caller may not
			// signal the daemon, and calling that "dead" deleted a healthy
			// daemon's socket (sageox/ox#2081).
			if processAlive(pid) {
				return DaemonStateRunning
			}
			// Registry positively identified a dead owner — safe to remove stale socket.
			_ = os.Remove(socketPath)
		}
		// pid == 0 means registry entry missing or unreadable — don't remove the socket
		// since we can't confirm the owner is gone; treat as unknown state.
	}

	// No socket — check whether a process is alive via PID file.
	data, err := os.ReadFile(pidPath)
	if err != nil {
		return DaemonStateStopped
	}
	var pid int
	if _, err := fmt.Sscanf(string(data), "%d", &pid); err != nil {
		return DaemonStateStopped
	}
	if !processAlive(pid) {
		return DaemonStateStopped // process is dead
	}

	// Process is alive but no socket yet (still initializing).
	// Use PID file mtime to distinguish legitimate startup from stuck.
	if info, err := os.Stat(pidPath); err == nil {
		if time.Since(info.ModTime()) > startupStuckThreshold {
			return DaemonStateStuck
		}
	}
	return DaemonStateStarting
}

// IsRunning checks if the daemon is fully running and responsive to IPC.
func IsRunning() bool { return GetState() == DaemonStateRunning }

// IsStarting checks if a daemon process exists but is not yet responding to IPC.
// Returns true for both Starting and Stuck states — callers that need to distinguish
// them should call GetState() directly.
func IsStarting() bool {
	s := GetState()
	return s == DaemonStateStarting || s == DaemonStateStuck
}

// ensureLedgerSparseCheckout refreshes the Ledger cone at daemon startup. It
// takes the repo lock (RefreshSparseCheckout) because a CLI process can be
// committing to the Ledger while the daemon starts.
func (d *Daemon) ensureLedgerSparseCheckout(ctx context.Context) {
	if !pathIsGitRepo(d.config.LedgerPath) {
		return
	}
	if err := ledger.RefreshSparseCheckout(ctx, d.config.LedgerPath); err != nil {
		d.logger.Warn("failed to set ledger sparse-checkout at startup", "error", err)
		return
	}
	d.logger.Info("ledger sparse-checkout verified at startup")
}

// ledgerSymlinkStartupBound caps the symlink neutralization in setup. It runs
// git, and setup must never wait long on the Ledger: the IPC server and the
// live-session drainer start after it. A run cut short is safe: cache readers
// refuse a symlinked path anyway (paths.CheckNoSymlinksBelow), and the
// sync's sparse refresh runs DisableSymlinks again.
const ledgerSymlinkStartupBound = 2 * time.Second

// neutralizeLedgerSymlinks turns tracked Ledger symlinks into plain files
// before anything in setup opens a .sageox/cache path. It takes no repo lock:
// it never writes the index, only the links and .git/config.
func (d *Daemon) neutralizeLedgerSymlinks() {
	if !pathIsGitRepo(d.config.LedgerPath) {
		return
	}
	bound := ledgerSymlinkStartupBound
	if d.ledgerSymlinkStartupBoundOverride > 0 {
		bound = d.ledgerSymlinkStartupBoundOverride
	}
	ctx, cancel := context.WithTimeout(d.ctx, bound)
	defer cancel()
	if err := ledger.DisableSymlinksContext(ctx, d.config.LedgerPath); err != nil {
		d.logger.Warn("ledger_symlinks_not_neutralized_at_startup", "path", d.config.LedgerPath, "bound_ms", bound.Milliseconds(), "error", err)
	}
}

// removeLedgerLocksAtStart cleans up git lock files that crashed processes left
// in the Ledger, before sync starts.
func (d *Daemon) removeLedgerLocksAtStart() {
	if d.config.LedgerPath == "" {
		return
	}
	if d.config.DisposableMachine {
		clearLedgerLocksOnFirstStart(d.ctx, d.config.LedgerPath, d.logger)
	}
	gitDir := filepath.Join(d.config.LedgerPath, ".git")
	if removed, _ := gitutil.RemoveStaleLockFiles(gitDir); len(removed) > 0 {
		d.logger.Info("removed stale git lock files at startup", "path", d.config.LedgerPath, "locks", removed)
	}
}

// initComponents creates and wires all daemon subsystems. Returns setup duration.
func (d *Daemon) initComponents() time.Duration {
	startSetup := time.Now()

	// load project endpoint early - needed by friction collector and credential loading
	projectEndpoint := endpoint.GetForProject(d.config.ProjectRoot)

	d.removeLedgerLocksAtStart()
	d.neutralizeLedgerSymlinks()

	// telemetry + friction collectors
	d.telemetry = NewTelemetryCollector(d.logger)
	d.startTime = time.Now()
	d.friction = NewFrictionCollector(d.logger, projectEndpoint)

	// OTel tracing for per-task operational visibility (traces → Honeycomb).
	// Separate from the TelemetryCollector which handles product events.
	if isTelemetryEnabled() && projectEndpoint != "" {
		apiEndpoint := endpoint.GetForProject(d.config.ProjectRoot)
		daemonAttrs := []attribute.KeyValue{
			attribute.String("client.id", d.telemetry.clientID),
			attribute.String("client.class", "daemon"),
			attribute.String("service.version", version.Version),
			attribute.String("os.type", runtime.GOOS),
			attribute.String("host.arch", runtime.GOARCH),
			// Mirror the CLI attribute keys so dashboards can query
			// "ox.version" and "host.os" uniformly across ox-cli and
			// ox-daemon traces. The legacy service.version / os.type
			// keys above are kept to avoid breaking existing queries.
			attribute.String(observability.AttrOXVersion, version.Version),
			attribute.String(observability.AttrHostOS, runtime.GOOS),
		}
		// AGENT_ENV is inherited from the parent process — typically the
		// AI coworker that spawned the daemon via `ox agent prime`. Tag
		// daemon traces with it so background work is attributable to
		// the adapter that triggered it.
		if env := os.Getenv("AGENT_ENV"); env != "" {
			daemonAttrs = append(daemonAttrs, attribute.String(observability.AttrAgentEnv, env))
		}
		// The OTLP proxy is JWT-gated. The daemon is long-running and the
		// stored token rotates on refresh, so resolve per-export via this
		// closure rather than baking a static header at Init time.
		tokenFunc := func() string { return auth.ExportBearerForEndpoint(apiEndpoint) }
		// Install perf processor BEFORE Init so the daemon's tree sink
		// receives every span the OTLP exporter does. Per-span slog is
		// gated by duration (>=100ms) and OX_TRACE; tree rendering to
		// the daemon log is gated on OX_TRACE only — both are
		// configured inside the perf sinks themselves.
		observability.AddSpanProcessor(perf.NewTreeProcessor(perf.Options{
			OnSpan: perf.PerSpanSlog(d.logger),
			OnTree: perf.DaemonTreeSink(d.logger),
		}))
		if err := observability.Init(d.ctx, "ox-daemon", apiEndpoint, tokenFunc, daemonAttrs...); err != nil {
			d.logger.Warn("otel tracing init failed", "error", err)
		}
		d.tracer = observability.NewDaemonTracer()
	}

	// health check + notification infrastructure
	d.issues = NewIssueTracker()

	// whisper store for persistent agent signal delivery
	repoID := config.GetRepoID(d.config.ProjectRoot)
	if repoID != "" && projectEndpoint != "" {
		whisperDir := paths.WhisperDBDir(repoID, projectEndpoint)
		whisperDBPath := filepath.Join(whisperDir, "whisper.db")
		if err := paths.CheckNoSymlinksBelow(paths.LedgersDataDir(repoID, projectEndpoint), whisperDir); err != nil {
			// a tracked Ledger symlink would aim the database anywhere on disk
			d.logger.Error("whisper_store_refused", "path", whisperDir, "reason", "symlink_in_ledger_cache", "error", err)
		} else if ledgerWhisperStore, err := whisperstore.Open(whisperDBPath); err != nil {
			d.logger.Warn("failed to open whisper store", "error", err)
		} else {
			d.whisperRegistry = NewWhisperRegistry(ledgerWhisperStore, d.logger)
			d.whisperRegistry.Prune(24 * time.Hour)
			d.whisperRegistry.EnforceMaxSize(10 * 1024 * 1024) // 10MB
			d.logger.Info("whisper registry initialized", "path", whisperDBPath)
		}
	}

	// heartbeat handler
	d.heartbeat = NewHeartbeatHandler(d.logger)
	d.heartbeat.SetActivityCallback(d.recordActivity)
	d.heartbeat.SetTeamNeededCallback(func(teamID string) {
		d.logger.Debug("team context needed", "team_id", teamID)
	})
	d.heartbeat.SetVersionMismatchCallback(func(cliVersion, daemonVersion string) {
		d.logger.Info("restarting due to version mismatch",
			"cli_version", cliVersion,
			"daemon_version", daemonVersion,
		)
		d.requestRestart()
	})
	// pre-populate credentials from credential store (cold-start)
	if creds, err := gitserver.LoadCredentialsForEndpoint(projectEndpoint); err == nil && creds != nil {
		hbCreds := &HeartbeatCreds{
			Token:     creds.Token,
			ServerURL: creds.ServerURL,
			ExpiresAt: creds.ExpiresAt,
		}
		if token, err := auth.GetTokenForEndpoint(projectEndpoint); err == nil && token != nil {
			hbCreds.AuthToken = token.AccessToken
			hbCreds.AuthEndpoint = projectEndpoint
		}
		d.heartbeat.SetInitialCredentials(hbCreds)
	}

	// event bus for hooks (must init before wiring to scheduler/relay)
	d.eventBus = hooks.New(d.logger)
	hookCfgs, err := hooks.LoadHooks()
	if err != nil {
		d.logger.Warn("failed to load hooks config", "error", err)
	}
	if len(hookCfgs) > 0 {
		runner := hooks.NewHookRunner(hookCfgs, d.logger)
		d.eventBus.SetHookDispatch(runner.Dispatch)
	}

	// sync scheduler
	d.scheduler = NewSyncScheduler(d.config, d.logger)
	d.scheduler.SetTracer(d.tracer)
	d.scheduler.SetEventBus(d.eventBus)
	d.restartAfterFirstLedgerClone()

	// Per-(user, endpoint) global-sync leader election (ox-6zme).
	// Acquire the flock lease BEFORE the scheduler runs so the first
	// teamContextChan tick sees the correct ownership state. Failure
	// to acquire is not a startup error — non-owner daemons keep doing
	// per-repo work and just skip team-context + KB ListBubbles ticks.
	d.acquireGlobalSyncLease(projectEndpoint)
	d.scheduler.SetGlobalSyncLease(endpoint.NormalizeEndpoint(projectEndpoint), d.globalSyncLease)
	if err := UpdateGlobalSyncOwnership(endpoint.NormalizeEndpoint(projectEndpoint), d.globalSyncLease != nil); err != nil {
		d.logger.Debug("failed to update global-sync ownership in registry", "error", err)
	}

	// code index manager
	if d.config.ProjectRoot != "" {
		d.codedb = NewCodeDBManager(d.config.ProjectRoot, d.logger, d.telemetry)
		d.heartbeat.SetCallerPathCallback(func(path string) {
			d.codedb.UpdateProjectRoot(path)
		})
	}

	// agent work manager
	if d.config.LedgerPath != "" {
		agentWorkSignal := make(chan struct{}, 1)
		configLoader := func() *config.AgentWorkerConfig {
			cfg, err := config.LoadUserConfig()
			if err != nil {
				d.logger.Debug("failed to load user config for agent worker", "error", err)
				return (&config.AgentWorkerConfig{}).WithDefaults()
			}
			awCfg := cfg.GetAgentWorkerConfig()
			if awCfg == nil {
				return (&config.AgentWorkerConfig{}).WithDefaults()
			}
			return awCfg
		}
		initialCfg := configLoader()
		resolved := agentwork.ResolveAgent(initialCfg.GetAgent())
		runner := agentwork.NewRunner(resolved, d.logger)
		d.agentWorker = agentwork.NewManager(runner, d.logger, configLoader, agentWorkSignal, d.config.LedgerPath, d.config.ProjectRoot)
		sfh := agentwork.NewSessionFinalizeHandler(d.logger)
		sfh.SetPIDLookup(d.heartbeat.GetAgentPID)
		sfh.SetLedgerMu(d.scheduler.LedgerMu())
		sfh.SetProjectRoot(d.config.ProjectRoot)
		// Wire the LLM-as-judge completer to re-use the same Runner the
		// summarizer path uses. Activation is still gated at call time
		// by OX_SUMMARY_JUDGE=on — configuring the completer unconditionally
		// here keeps the daemon ready for per-run judging without paying
		// any LLM cost until operators flip the env switch.
		sfh.SetJudgeCompleter(agentwork.NewRunnerCompleter(runner, d.config.ProjectRoot))
		// Supply the daemon's root context so judge work cancels promptly
		// on daemon shutdown instead of blocking up to its 3-minute
		// deadline and triggering ErrShutdownTimeout.
		sfh.SetDaemonContext(d.ctx)
		// Wire the cost-shape telemetry sink. Auto-disabled when telemetry
		// is opt-out; the recorder no-ops on the daemon side.
		if d.telemetry != nil {
			sfh.SetTelemetry(d.telemetry)
		}
		awCfg := configLoader()
		sfh.SetQualityDiscardThreshold(awCfg.GetQualityDiscardThreshold())
		d.sessionFinalizeHandler = sfh
		d.agentWorker.RegisterHandler(sfh)
		d.agentWorker.SetOnComplete(func(result agentwork.WorkResult) {
			status := "success"
			if !result.Success {
				status = "failed"
			}
			d.logger.Info("agent work complete",
				"type", result.Item.Type,
				"status", status,
				"duration", result.Duration,
			)
			if d.telemetry != nil && result.Item.Type == "session-finalize" {
				d.telemetry.Record("session:finalize", map[string]any{
					"status":      status,
					"duration_ms": result.Duration.Milliseconds(),
				})
			}
		})
		d.scheduler.SetAgentWorkSignal(agentWorkSignal)
	}

	// session watcher for tail-mode recordings (hookless agents like Codex)
	d.sessionWatcher = agentwork.NewSessionWatcherManager(d.logger)
	if d.agentWorker != nil {
		d.agentWorker.SetSessionWatcher(d.sessionWatcher)
	}
	// An agent heartbeat (every ox hook sends one, as do other ox commands)
	// arms the hook catch-up for that agent's recording. A heartbeat proves
	// nothing about a marker, so NoteHook arms only a recording ox started on
	// this machine (session.LoadRecordingMarkers): a marker planted in the
	// Ledger checkout or legacy sessions/ under a live agent's ID is refused.
	if projectRoot := d.config.ProjectRoot; projectRoot != "" {
		d.heartbeat.SetAgentHeartbeatCallback(func(agentID string) {
			d.sessionWatcher.NoteHook(d.ctx, projectRoot, agentID)
		})
	}

	// wire cross-component dependencies
	d.scheduler.SetAuthTokenGetter(d.heartbeat.GetAuthToken)
	d.friction.SetAuthTokenGetter(d.heartbeat.GetAuthToken)
	d.scheduler.SetIssueTracker(d.issues)

	// ox-21cb: wire daemon-side LLM merge tier when an LLM binary is
	// configured. OX_DAEMON_LLM_MERGE_BIN is the daemon-only env var so
	// LLM access can be enabled server-side independent of the user's
	// CLI environment. Falls back to OX_LLM_MERGE_BIN (shared with the
	// CLI's session_upload escalation) for single-machine setups where
	// the same binary serves both.
	if llmBin := llmMergeBinary(); llmBin != "" {
		d.scheduler.SetLLMResolver(newDaemonLLMResolver(llmBin, d.logger))
	}

	if d.whisperRegistry != nil {
		d.scheduler.SetWhisperRegistry(d.whisperRegistry)
		// always wire relay + nudge tracker; they re-check MurmuringEnabled()
		// on every tick so config changes take effect without daemon restart
		murmurRelay := NewMurmurRelay(d.whisperRegistry, d.config.ProjectRoot, d.logger)
		d.scheduler.SetMurmurRelay(murmurRelay)
		murmurRelay.SetEventBus(d.eventBus)
	}
	if d.codedb != nil {
		d.codedb.SetIssueTracker(d.issues)
		d.scheduler.SetCodeDBManager(d.codedb)
	}
	if d.config.ProjectRoot != "" {
		githubSync := NewGitHubSyncManager(d.config.ProjectRoot, d.scheduler.LedgerMu(), d.logger)
		githubSync.SetIssueTracker(d.issues)
		if d.codedb != nil {
			githubSync.SetCodeDBManager(d.codedb)
		}
		// the settings fetcher is created after this block, so the flag is
		// looked up lazily; nil settings (not fetched yet) mean the mirror is off
		githubSync.SetMirrorRelayer(newProjectGitHubMirrorRelayer(d.config.ProjectRoot, func() *flags.CLISettingsResponse {
			if d.settingsFetcher == nil {
				return nil
			}
			return d.settingsFetcher.CachedSettings()
		}, d.heartbeat.GetAuthToken, d.logger))
		d.scheduler.SetGitHubSyncManager(githubSync)
	}
	d.scheduler.SetTelemetryCallback(func(syncType, operation, status string, duration time.Duration) {
		if d.telemetry != nil {
			d.telemetry.RecordSyncComplete(syncType, operation, status, duration, 0)
		}
	})

	// settings fetcher — background polling for CLI feature flags from cloud API
	if projectEndpoint != "" {
		d.settingsFetcher = NewSettingsFetcher(d.logger, projectEndpoint)
		d.settingsFetcher.SetAuthTokenGetter(d.heartbeat.GetAuthToken)
		d.scheduler.SetSettingsFetcher(d.settingsFetcher)
	}

	// real-time session streaming: drains the spools hooks and the tail watcher fill.
	// The session cache is keyed by repo id and endpoint, the same path the hooks
	// write to, and exists before the Ledger is cloned: a fresh repo's daemon
	// starts before its Ledger clone and must still stream.
	if cacheBase := paths.LedgerSessionCacheBase(config.GetRepoID(d.config.ProjectRoot), projectEndpoint); cacheBase != "" {
		d.liveSessions = NewLiveSessions(d.logger, filepath.Join(cacheBase, "sessions"), endpoint.NormalizeEndpoint(projectEndpoint))
		// one switch for both halves: what each open tells the server, and
		// whether a note that still arrives is stored. Resolved per call and
		// per session's checkout (see teammateNotesSwitch).
		notesOn := teammateNotesSwitch(d.config.ProjectRoot)
		d.liveSessions.acceptsNotes = notesOn
		d.teammateComments = &teammateCommentInbox{
			logger:       d.logger,
			registry:     func() *WhisperRegistry { return d.whisperRegistry },
			live:         func() *LiveSessions { return d.liveSessions },
			recipientFor: agentRecordingDir(d.config.ProjectRoot, d.activeAgentIDs),
			now:          time.Now,
			enabled:      notesOn,
		}
		d.liveSessions.onTeammateComments = d.teammateComments.receive
		d.liveSessions.drainShown = d.teammateComments.drainAllShown
		d.sessionWatcher.SetLiveDrainer(func(sessionDir string) {
			d.liveSessions.Spooled(d.ctx, sessionDir)
		})
		if d.sessionFinalizeHandler != nil {
			d.sessionFinalizeHandler.SetLiveVerdict(func(dir, sessionID, category string) error {
				return d.liveSessions.RecordVerdict(d.ctx, dir, sessionID, category)
			})
		}
	}

	return time.Since(startSetup)
}

// startWorkers launches all background goroutines (IPC server, scheduler,
// whisper, watcher, agent work, code index freshness).
func (d *Daemon) startWorkers() {
	d.telemetry.Start()
	d.friction.Start()
	d.telemetry.RecordDaemonStartup()

	// emit daemon.started event
	if d.eventBus != nil {
		d.eventBus.Emit(d.ctx, hooks.Event{
			Name:    hooks.EventDaemonStarted,
			Project: d.config.ProjectRoot,
			RepoID:  config.GetRepoID(d.config.ProjectRoot),
		})
	}

	// initialize whisper sources before IPC server starts, so pause/resume
	// handlers can safely read d.murmurNudgeSource without a data race
	if d.whisperRegistry != nil {
		ws := NewWhisperScheduler(d.whisperRegistry, d.logger)
		ws.RegisterSource(NewActivitySummarySource(d.heartbeat, d.scheduler))
		if d.config.MurmurNudgeInterval > 0 {
			d.murmurNudgeSource = NewMurmurNudgeSource(d.whisperRegistry.LedgerStore(), d.heartbeat, d.config.MurmurNudgeInterval, d.config.ProjectRoot)
			ws.RegisterSource(d.murmurNudgeSource)
		}
		if d.config.RecordingReminderInterval > 0 {
			src := NewRecordingReminderSource(
				d.whisperRegistry.LedgerStore(), d.heartbeat,
				d.config.RecordingReminderInterval, d.config.ProjectRoot,
			)
			if d.config.RecordingReminderTick > 0 {
				src.SetTick(d.config.RecordingReminderTick)
			}
			ws.RegisterSource(src)
		}
		if d.config.ProjectRoot != "" && d.config.LedgerPath != "" {
			accumulator := NewChangeAccumulator(3 * time.Second)
			d.projectWatcher = NewGitPollWatcher(d.config.ProjectRoot, accumulator, d.logger)
			murmurPub := NewFileChangeMurmurPublisher(
				accumulator, d.service,
				d.config.LedgerPath, d.config.ProjectRoot,
				d.logger,
			)
			murmurPub.SetAgentResolver(&heartbeatAgentResolver{heartbeat: d.heartbeat})
			// wire poll-triggered dirty overlay rebuilds to codedb
			if d.codedb != nil {
				debouncer := NewDirtyOverlayDebouncer(d.codedb, d.logger)
				debouncer.Start(d.ctx)
				accumulator.SetOnSettled(debouncer.OnSettled)
			}
			d.wg.Add(2)
			go func() {
				defer d.wg.Done()
				d.projectWatcher.Start(d.ctx)
			}()
			go func() {
				defer d.wg.Done()
				murmurPub.Start(d.ctx)
			}()
		}
		ws.Start(d.ctx, &d.wg)
		// release team whisper SQLite FDs that have been idle for a while.
		// Whispers are an every-few-minutes workload, so holding every team
		// DB open between operations leaks ~3 FDs per team for no benefit.
		ws.RunIdleCloseJanitor(d.ctx, &d.wg, DefaultIdleCloseInterval, DefaultIdleCloseThreshold)
	}

	// IPC checkouts read the scheduler's context to stop a clone at shutdown,
	// so bind it before the server can accept one; scheduler.Start runs
	// concurrently and must not write it then.
	d.scheduler.ctx = d.ctx
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		if err := d.server.Start(d.ctx); err != nil && !errors.Is(err, context.Canceled) {
			d.logger.Error("server error", "error", err)
		}
	}()
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		// The Ledger's cone must be right before the first sync: a corrupt cone
		// from a previous session made every sync cycle wipe .sageox/cache/ via
		// ConfigureSparseCheckout's rolling-window refresh. It runs here, not in
		// setup, because it waits on the Ledger (the repo lock for up to 2 min,
		// git for longer), and setup must never wait on the Ledger: the IPC
		// server and the live-session drainer start after it, and a session
		// streams while its Ledger is wedged.
		d.ensureLedgerSparseCheckout(d.ctx)
		if d.ctx.Err() != nil {
			// stopped while the refresh waited on the Ledger: Start would
			// still spawn sync work that outlives the daemon's wait group
			return
		}
		d.scheduler.Start(d.ctx)
	}()

	d.startAutofix()

	// unified DB maintenance: prune, vacuum, integrity check for all SQLite databases
	d.dbMaintenance = NewDBMaintenanceScheduler(d.logger)
	if d.whisperRegistry != nil {
		d.dbMaintenance.Register(NewWhisperDBMaintainer(
			"whisper", d.whisperRegistry, 24*time.Hour, 10*1024*1024))
	}
	if d.codedb != nil {
		d.dbMaintenance.Register(NewCodeDBMaintainer("codedb", d.codedb))
	}
	d.dbMaintenance.Start(d.ctx, &d.wg, 1*time.Hour)

	if d.config.LedgerPath != "" {
		d.watcher = NewWatcher(d.config.LedgerPath, d.config.DebounceWindow, d.logger)
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.watcher.Start(d.ctx, func() {
				d.recordActivity()
				d.scheduler.TriggerSync()
			})
		}()
	}

	if d.agentWorker != nil {
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.agentWorker.Start(d.ctx)
		}()
	}

	if d.liveSessions != nil {
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.liveSessions.Run(d.ctx)
		}()
	}

	// Hook-mode recordings read the transcript only when a hook fires. This
	// sweep captures what the agent wrote after its last one (Claude Code can
	// fire Stop before its final answer is on disk).
	if d.sessionWatcher != nil && d.config.ProjectRoot != "" {
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.sessionWatcher.RunHookCatchUp(d.ctx, d.config.ProjectRoot)
		}()
	}

	if d.codedb != nil {
		go d.codedb.CheckFreshness(d.ctx)
	}
}

// daemonServiceImpl implements DaemonService on top of *Daemon.
// All methods guard against nil component fields because the server is created
// before components finish initializing — connections only arrive after Start()
// completes, so nil guards are defensive rather than reachable in practice.
type daemonServiceImpl struct{ d *Daemon }

func (s *daemonServiceImpl) Sync() error {
	return s.d.scheduler.Sync()
}

func (s *daemonServiceImpl) SyncWithProgress(progress *ProgressWriter) error {
	return s.d.scheduler.SyncWithProgress(progress)
}

func (s *daemonServiceImpl) TeamSync(progress *ProgressWriter) ([]TeamSyncResult, error) {
	return s.d.scheduler.TeamSync(progress)
}

func (s *daemonServiceImpl) SyncHistory() []SyncEvent {
	return s.d.scheduler.SyncHistory()
}

func (s *daemonServiceImpl) Status() *StatusData {
	lastErr, lastErrTime := s.d.scheduler.LastError()
	lastErrTimeStr := ""
	if !lastErrTime.IsZero() {
		lastErrTimeStr = lastErrTime.Format(time.RFC3339)
	}
	stats := s.d.scheduler.SyncStats()

	// prefer most recent caller path from heartbeats (stays fresh across clones)
	// fall back to config.ProjectRoot (the clone that started the daemon)
	workspacePath := s.d.config.ProjectRoot
	if s.d.heartbeat != nil {
		if callerPath := s.d.heartbeat.LastCallerPath(); callerPath != "" {
			workspacePath = callerPath
		}
	}

	var activitySummary *ActivitySummary
	if s.d.heartbeat != nil {
		summary := s.d.heartbeat.GetActivitySummary()
		activitySummary = &summary
	}

	var authUser *AuthenticatedUser
	if s.d.heartbeat != nil {
		authUser = s.d.heartbeat.GetAuthenticatedUser()
	}

	var callers []CallerInfo
	if s.d.heartbeat != nil {
		callers = s.d.heartbeat.GetCallers()
	}

	var issues []DaemonIssue
	needsHelp := false
	if s.d.issues != nil {
		issues = s.d.issues.GetIssues()
		needsHelp = s.d.issues.NeedsHelp()
	}

	var codeDBStats *CodeDBStats
	if s.d.codedb != nil {
		st := s.d.codedb.Stats()
		codeDBStats = &st
	}

	var agentWorkStatus *agentwork.AgentWorkStatus
	if s.d.agentWorker != nil {
		st := s.d.agentWorker.Status()
		agentWorkStatus = &st
	}

	// collect all workspaces being synced, keyed by type
	workspaces := make(map[string][]WorkspaceSyncStatus)
	projectTeamID := ""
	if registry := s.d.scheduler.WorkspaceRegistry(); registry != nil {
		projectTeamID = registry.ProjectTeamID()
		for _, ws := range registry.GetAllWorkspaces() {
			// A different daemon may own global sync; its cache is fresher
			// than this project's config. Only update the status snapshot.
			if ws.Type == WorkspaceTypeTeamContext {
				if state := LoadSyncState(ws.Path); state.LastSync.After(ws.ConfigLastSync) {
					ws.ConfigLastSync = state.LastSync
				}
			}
			wsType := string(ws.Type)
			// normalize type to match API convention (team_context -> team-context)
			if wsType == "team_context" {
				wsType = "team-context"
			}
			workspaces[wsType] = append(workspaces[wsType], WorkspaceSyncStatus{
				ID:             ws.ID,
				Type:           wsType,
				Path:           ws.Path,
				CloneURL:       ws.CloneURL,
				Exists:         ws.Exists,
				TeamID:         ws.TeamID,
				TeamName:       ws.TeamName,
				TeamSlug:       ws.TeamSlug,
				LastSync:       ws.ConfigLastSync,
				LastErr:        ws.LastErr,
				Syncing:        ws.SyncInProgress,
				LastGCTime:     ws.LastGCTime,
				GCIntervalDays: ws.GCIntervalDays,
			})
		}
	}

	// knowledge bubbles: scanned from disk so any daemon (owner or follower)
	// reports what's synced. Only the global-sync owner actually writes these
	// dirs (see sync.go:920-928), but the on-disk state is the shared truth.
	if kbRows := s.d.scheduler.kbWorkspaceStatus(); len(kbRows) > 0 {
		workspaces["kb"] = kbRows
	}

	globalSyncOwner := s.d.scheduler.IsGlobalSyncOwner()
	globalSyncEndpoint := endpoint.NormalizeEndpoint(endpoint.GetForProject(s.d.config.ProjectRoot))

	return &StatusData{
		Running: true,
		Pid:     os.Getpid(),
		Version: Version(),
		// Round(0) strips the monotonic reading so this is a wall-clock
		// difference. macOS suspends the monotonic clock across system sleep,
		// so time.Since under-reported uptime by exactly the time the laptop
		// was asleep — a daemon started 19h ago reported 16h while the issues
		// it raised, timestamped with wall clock, correctly read "19h ago".
		Uptime:             time.Since(s.d.startTime.Round(0)),
		WorkspacePath:      workspacePath,
		LedgerPath:         s.d.config.LedgerPath,
		LastSync:           s.d.scheduler.LastSync(),
		LastSyncAny:        s.d.scheduler.LatestSyncAnyType(),
		SyncIntervalRead:   s.d.config.SyncIntervalRead,
		RecentErrorCount:   s.d.scheduler.RecentErrorCount(),
		LastError:          lastErr,
		LastErrorTime:      lastErrTimeStr,
		TotalSyncs:         stats.TotalSyncs,
		SyncsLastHour:      stats.SyncsLastHour,
		AvgSyncTime:        stats.AvgDuration,
		Workspaces:         workspaces,
		ProjectTeamID:      projectTeamID,
		GlobalSyncOwner:    globalSyncOwner,
		GlobalSyncEndpoint: globalSyncEndpoint,
		EnvToken:           s.d.envToken,
		TeamContexts:       s.d.scheduler.TeamContextStatus(),
		InactivityTimeout:  s.d.config.InactivityTimeout,
		TimeSinceActivity:  s.d.timeSinceLastActivity(),
		Activity:           activitySummary,
		AuthenticatedUser:  authUser,
		NeedsHelp:          needsHelp,
		Issues:             issues,
		StartupDurationMs:  s.d.startupDurationMs.Load(),
		ThrottleDurationMs: s.d.throttleDurationMs.Load(),
		OpenFDs:            CurrentProcessFDCount(),
		OpenFDLimit:        CurrentProcessFDLimit(),
		CodeDB:             codeDBStats,
		AgentWork:          agentWorkStatus,
		Callers:            callers,
	}
}

func (s *daemonServiceImpl) SettingsGet() *flags.CLISettingsResponse {
	if s.d.settingsFetcher == nil {
		return nil
	}
	return s.d.settingsFetcher.CachedSettings()
}

func (s *daemonServiceImpl) GetErrors() []StoredError {
	// error store not yet wired; returns nil (handler sends empty array)
	return nil
}

func (s *daemonServiceImpl) Sessions() []AgentSession {
	return s.d.getAgentSessions()
}

func (s *daemonServiceImpl) Instances() []InstanceInfo {
	return s.d.getAgentInstances()
}

func (s *daemonServiceImpl) Whispers(agentID string, attention whisperstore.Attention, topics []string) ([]whisperstore.WhisperEntry, error) {
	if s.d.whisperRegistry == nil {
		return nil, nil
	}
	entries, err := s.d.whisperRegistry.GetWhispers(agentID, attention, topics)
	if err == nil && len(entries) > 0 && agentID != "" && s.d.heartbeat != nil {
		s.d.heartbeat.RecordWhisperDelivery(agentID)
	}
	return entries, err
}

func (s *daemonServiceImpl) WhisperHistory(agentID string, before time.Time, limit int) (*WhisperHistoryResponse, error) {
	if s.d.whisperRegistry == nil {
		return &WhisperHistoryResponse{Entries: []whisperstore.WhisperEntry{}}, nil
	}
	entries, hasMore, err := s.d.whisperRegistry.GetWhispersPage(agentID, before, limit)
	if err != nil {
		return nil, err
	}
	cursor, err := s.d.whisperRegistry.GetCursor(agentID)
	if err != nil {
		return nil, fmt.Errorf("get cursor: %w", err)
	}
	resp := &WhisperHistoryResponse{
		Entries:   entries,
		Cursor:    cursor,
		HasCursor: !cursor.IsZero(),
		HasMore:   hasMore,
	}
	if hasMore && len(entries) > 0 {
		// oldest entry in this page is the cursor for the next page
		resp.NextCursor = entries[len(entries)-1].CreatedAt
	}
	return resp, nil
}

func (s *daemonServiceImpl) CodeStatus() *CodeDBStats {
	if s.d.codedb == nil {
		return nil
	}
	st := s.d.codedb.Stats()
	return &st
}

func (s *daemonServiceImpl) Stop() {
	s.d.Stop() //nolint:errcheck
}

func (s *daemonServiceImpl) Checkout(payload CheckoutPayload, progress *ProgressWriter) (*CheckoutResult, error) {
	// Trust boundary: same-UID IPC peer could pass repo_path=~/.ssh (or any other
	// $HOME subdirectory). The scheduler's Checkout path renames the existing
	// directory aside as a backup and clones an attacker-supplied URL into the
	// original location, which would silently replace ~/.ssh/authorized_keys.
	// isValidRepoPath only enforces "under $HOME or tmp" — too permissive.
	// Gate on the workspace registry allow-list: only paths the daemon already
	// considers a managed workspace are legal Checkout destinations.
	if !s.isAllowedWorkspaceTarget(payload.RepoPath) {
		s.d.logger.Warn("rejected checkout: repo_path not in workspace registry",
			"repo_path", payload.RepoPath,
			"clone_url", payload.CloneURL,
			"repo_type", payload.RepoType)
		return nil, ErrInvalidRepoPath
	}
	return s.d.scheduler.Checkout(payload, progress)
}

func (s *daemonServiceImpl) MarkErrors(ids []string) {
	// error store not yet wired; no-op
	_ = ids
}

func (s *daemonServiceImpl) TriggerGC() *TriggerGCResponse {
	return s.d.scheduler.TriggerGC(s.d.ctx)
}

func (s *daemonServiceImpl) TriggerGCAsync() *TriggerGCResponse {
	return s.d.scheduler.TriggerGCAsync(s.d.ctx)
}

func (s *daemonServiceImpl) TriggerKBGC() {
	s.d.scheduler.TriggerKBGC(s.d.ctx)
}

func (s *daemonServiceImpl) CodeIndex(payload CodeIndexPayload, progress *ProgressWriter) (*CodeIndexResult, error) {
	if s.d.codedb == nil {
		return nil, nil
	}
	result, err := s.d.codedb.Index(s.d.ctx, payload, progress)
	if s.d.telemetry != nil && result != nil {
		status := "success"
		if err != nil {
			status = "error"
		}
		s.d.telemetry.RecordCodeIndexComplete(result, status)
	}
	return result, err
}

// Doctor kicks off a doctor pass (anti-entropy + autofix RunNow +
// ForceDetect + session-watcher cleanup) in a background goroutine and
// returns immediately. On large ledgers this work walks thousands of
// session directories and would routinely exceed the IPC read timeout
// if invoked synchronously; results surface instead via the daemon's
// IssueTracker (visible in `ox daemon status`) and the agent worker
// queue.
//
// Single-flight: concurrent Doctor() calls while a pass is already
// running return AlreadyRunning=true and do not start a second pass.
// That keeps the autofix walk + ForceDetect from racing themselves on
// the same ledger when a user mashes the button.
func (s *daemonServiceImpl) Doctor() *DoctorResponse {
	if !s.d.doctorRunning.CompareAndSwap(false, true) {
		return &DoctorResponse{AlreadyRunning: true}
	}
	s.d.wg.Add(1)
	go func() {
		defer s.d.wg.Done()
		defer s.d.doctorRunning.Store(false)
		s.runDoctorPass()
	}()
	return &DoctorResponse{BackgroundStarted: true}
}

// runDoctorPass performs the heavy doctor work. Side effects only:
// results land in the autofix scheduler's emit callback (which writes
// to d.issues), in the agent worker queue, and in the daemon log.
// Always called on a goroutine owned by Doctor(); never call directly.
func (s *daemonServiceImpl) runDoctorPass() {
	logger := s.d.logger.With("op", "doctor")
	logger.Info("doctor pass starting")
	start := time.Now()

	// trigger anti-entropy (self-healing for missing repos). Already
	// internally async — returns immediately. Nil-guarded for tests
	// that drive Doctor() against a zero-value Daemon.
	if s.d.scheduler != nil {
		s.d.scheduler.TriggerAntiEntropy()
	}

	// Run the auto-fix-safe checks NOW (bypassing the 30m throttle) so
	// the user-triggered Doctor() RPC actually performs meta.json
	// recovery instead of waiting for the next slow tick. This catches
	// the "summary.json has a clean title but meta.title is empty /
	// leaky" case that the LLM-retry path can't see.
	if s.d.autofixSched != nil {
		results := s.d.autofixSched.RunNow(s.d.ctx)
		nonClean := 0
		for _, r := range results {
			if r.Status == autofix.StatusClean {
				continue
			}
			nonClean++
			if r.Status == autofix.StatusError {
				logger.Warn("autofix check error",
					"slug", r.Slug, "summary", r.Summary, "repo", r.Repo)
			}
		}
		logger.Info("autofix RunNow complete",
			"checks", len(results), "non_clean", nonClean)
	}

	// trigger session finalization detection (bypasses ticker cooldown)
	if s.d.agentWorker != nil {
		queued := s.d.agentWorker.ForceDetect()
		logger.Info("ForceDetect complete", "queued", queued)
	}
	// restart tail-mode watchers for recordings that lost their watcher
	// (daemon restart) and clean up watchers for stopped/orphaned sessions
	if s.d.sessionWatcher != nil {
		s.d.sessionWatcher.DetectAndRestart(s.d.config.LedgerPath)
		s.d.sessionWatcher.Cleanup()
	}

	logger.Info("doctor pass complete", "duration_ms", time.Since(start).Milliseconds())
}

// finalizeSessionDir returns the session folder a finalize request names. A
// CachePath is trusted only when, cleaned, it lies inside the ledger and its
// last element is the session name: every hold and quarantine check keys on
// that name, and a path ending in "/." would name "." instead (an untrusted
// CachePath reports false and the ledger-derived folder is used).
func finalizeSessionDir(ledgerPath, sessionName, cachePath string) (string, bool) {
	fallback := filepath.Join(ledgerPath, "sessions", sessionName)
	if cachePath == "" {
		return fallback, true
	}
	absCache, cacheErr := filepath.Abs(cachePath) // Abs cleans the path
	absLedger, ledgerErr := filepath.Abs(ledgerPath)
	if cacheErr != nil || ledgerErr != nil ||
		!strings.HasPrefix(absCache, absLedger+string(filepath.Separator)) ||
		filepath.Base(absCache) != sessionName {
		return fallback, false
	}
	return absCache, true
}

func (s *daemonServiceImpl) SessionFinalize(payload SessionFinalizeIPCPayload) {
	// the recording stopped: notes still waiting for it must not outlive it
	if s.d.teammateComments != nil && validateSessionName(payload.SessionName) == nil {
		s.d.teammateComments.purgeSession(s.d.ctx, payload.SessionName)
	}
	if s.d.agentWorker == nil {
		s.d.logger.Warn("session_finalize received but agent worker not initialized")
		return
	}
	// Trust boundary: SessionName flows into filepath.Join under sessions/ —
	// any traversal component (`..`) would let an IPC peer point sessionDir at
	// arbitrary subdirs of the ledger and have the agent worker process
	// attacker-staged raw.jsonl as a trusted session.
	if err := validateSessionName(payload.SessionName); err != nil {
		s.d.logger.Warn("rejected session_finalize: invalid session_name",
			"session_name", payload.SessionName, "error", err)
		return
	}
	// Trust boundary: same-UID IPC peer could supply a ledger path pointing at an
	// attacker-controlled git repo (remote pointing at exfil server). The daemon's
	// own config.LedgerPath is the only authoritative source. Mirrors the
	// SessionWatchStart pattern below.
	authorityLedger := s.d.config.LedgerPath
	if authorityLedger == "" {
		s.d.logger.Warn("session_finalize received but daemon has no configured ledger path",
			"session", payload.SessionName)
		return
	}
	if payload.LedgerPath != "" && filepath.Clean(payload.LedgerPath) != filepath.Clean(authorityLedger) {
		s.d.logger.Warn("session_finalize: ignoring caller-supplied ledger path, using daemon authority",
			"caller_ledger", payload.LedgerPath,
			"authority_ledger", authorityLedger,
			"session", payload.SessionName)
	}
	payload.LedgerPath = authorityLedger
	s.d.logger.Info("session_finalize received, enqueueing",
		"session", payload.SessionName,
		"ledger", payload.LedgerPath,
	)
	// prefer CachePath from the stop hook (actual session location under .sageox/cache/sessions/)
	// fall back to ledger-derived path for backwards compatibility
	sessionDir, trusted := finalizeSessionDir(payload.LedgerPath, payload.SessionName, payload.CachePath)
	if !trusted {
		s.d.logger.Warn("ignoring untrusted CachePath from IPC",
			"cache_path", payload.CachePath, "ledger", payload.LedgerPath)
	}

	// defense in depth: reject header-only sessions before enqueueing.
	// the primary guard is in processAgentSession (CLI), but this prevents any
	// empty session from reaching the LLM and being committed to the ledger.
	rawPath := filepath.Join(sessionDir, "raw.jsonl")
	if !session.HasSubstantiveEntries(rawPath) {
		s.d.logger.Info("session_finalize skipped: header-only raw.jsonl, nothing to upload",
			"session", payload.SessionName)
		return
	}

	s.d.agentWorker.Enqueue(&agentwork.WorkItem{
		Type:     "session-finalize",
		Priority: 1, // high priority (vs 10 for doctor-detected)
		DedupKey: "session-finalize:" + payload.SessionName,
		Payload: &agentwork.SessionFinalizePayload{
			SessionDir: sessionDir,
			RawPath:    filepath.Join(sessionDir, "raw.jsonl"),
			Missing:    []string{"summary.md", "summary.json", "session.html", "session.md"},
			LedgerPath: payload.LedgerPath,
		},
	})
}

func (s *daemonServiceImpl) SessionWatchStart(payload SessionWatchStartPayload) {
	if s.d.sessionWatcher == nil {
		s.d.logger.Warn("session_watch_start received but session watcher not initialized")
		return
	}
	// Trust boundary: SessionName is joined into the cache path under sessions/.
	// Without validation, "../../" components would let an IPC peer redirect the
	// watcher's writes to arbitrary subdirs of the ledger.
	if err := validateSessionName(payload.SessionName); err != nil {
		s.d.logger.Warn("rejected session_watch_start: invalid session_name",
			"session_name", payload.SessionName, "error", err)
		return
	}
	// Trust boundary: SessionFile flows straight into the watcher's tail loop
	// and the resulting bytes get uploaded as session content. A same-UID IPC
	// peer that controls SessionFile can exfiltrate any file the daemon can
	// read — auth tokens, SSH keys, AWS credentials — by routing it through
	// the session pipeline. Restrict SessionFile to roots the adapter is
	// known to own. The set is static because all adapters ship in the ox
	// release; see internal/session/adapters/session_roots.go.
	if !adapters.IsSessionFileAllowed(payload.AdapterName, payload.SessionFile, s.userHomeDir()) {
		s.d.logger.Warn("rejected session_watch_start: session_file outside adapter's allowed roots",
			"adapter", payload.AdapterName,
			"session_file", payload.SessionFile)
		return
	}
	// derive paths server-side; never trust client-supplied destinations
	ledgerPath := s.d.config.LedgerPath
	if ledgerPath == "" {
		s.d.logger.Warn("session_watch_start deferred until the Ledger is available", "session", payload.SessionName)
		return
	}
	cachePath := filepath.Join(ledgerPath, ".sageox", "cache", "sessions", payload.SessionName)
	if err := s.d.sessionWatcher.StartWatch(
		payload.SessionName, payload.SessionFile,
		payload.AdapterName, ledgerPath, cachePath,
	); err != nil {
		s.d.logger.Error("failed to start session watcher",
			"session", payload.SessionName, "error", err)
	}
}

// userHomeDir returns the home dir we use as the root for the SessionFile
// allow-list. Pinned to os.UserHomeDir for now; a future change may pass a
// per-daemon-instance value (e.g., for the ox-fault test daemon) without
// touching the call site.
func (s *daemonServiceImpl) userHomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

func (s *daemonServiceImpl) SessionWatchStop(payload SessionWatchStopPayload) {
	if s.d.sessionWatcher == nil {
		s.d.logger.Warn("session_watch_stop received but session watcher not initialized")
		return
	}
	if err := validateSessionName(payload.SessionName); err != nil {
		s.d.logger.Warn("rejected session_watch_stop: invalid session_name",
			"session_name", payload.SessionName, "error", err)
		return
	}
	s.d.sessionWatcher.StopWatch(payload.SessionName)
}

func (s *daemonServiceImpl) LiveSessionDrain(payload LiveSessionDrainPayload) {
	if s.d.liveSessions == nil {
		return
	}
	s.d.liveSessions.Drain(s.d.ctx, payload.SessionPath)
}

func (s *daemonServiceImpl) TeammateCommentsTake(payload TeammateCommentsTakePayload) (TeammateCommentsTakeResponse, error) {
	if s.d.teammateComments == nil {
		return TeammateCommentsTakeResponse{}, nil
	}
	return s.d.teammateComments.lease(s.d.ctx, payload)
}

func (s *daemonServiceImpl) TeammateCommentsConfirm(payload TeammateCommentsConfirmPayload) error {
	if s.d.teammateComments == nil {
		return nil
	}
	return s.d.teammateComments.confirm(s.d.ctx, payload)
}

func (s *daemonServiceImpl) Activity() {
	s.d.recordActivity()
}

func (s *daemonServiceImpl) Heartbeat(callerID string, payload json.RawMessage) {
	if s.d.heartbeat != nil {
		s.d.heartbeat.Handle(callerID, payload)
	}
}

func (s *daemonServiceImpl) Telemetry(payload json.RawMessage) {
	if s.d.telemetry == nil {
		return
	}
	var p TelemetryPayload
	if err := json.Unmarshal(payload, &p); err == nil {
		s.d.telemetry.RecordFromIPC(p.Event, p.Props)
	}
}

func (s *daemonServiceImpl) Friction(payload FrictionPayload) {
	if s.d.friction != nil {
		s.d.friction.RecordFromIPC(payload)
	}
}

// sessionNameRe pins the legal shape of an IPC-supplied session name. Names
// flow into filepath.Join under sessions/, so any traversal component (`..`,
// `/`, leading `.`) would let a same-UID IPC peer escape the sessions/ subtree
// and target other parts of the ledger. The shape mirrors the names produced
// by adapters at session-start time:
//
//	YYYY-MM-DDTHH-MM-<user-or-agent-slug>
//
// Continued recordings add a two-character delimiter and a 40-character
// recording ID to the trailing slug, which previously had a 64-byte limit.
var sessionNameRe = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}-[0-9]{2}-[A-Za-z0-9_-]{1,106}$`)

// validateSessionName rejects any IPC-supplied SessionName that could escape
// the sessions/ subtree or otherwise break the documented session-folder
// layout. Returns nil on accept.
func validateSessionName(name string) error {
	if name == "" {
		return fmt.Errorf("session_name is empty")
	}
	if len(name) > 128 {
		return fmt.Errorf("session_name exceeds 128 bytes")
	}
	if !sessionNameRe.MatchString(name) {
		return fmt.Errorf("session_name does not match expected format")
	}
	return nil
}

// isAllowedWorkspaceTarget reports whether path matches one of the daemon's
// registered workspace paths (ledger or team contexts). Used to gate IPC writes
// against an attacker-controlled TargetDir.
//
// Returns false if the scheduler or registry is not yet initialized — fail
// closed when we cannot verify, since the only path that would call this
// before init is a malicious IPC peer.
func (s *daemonServiceImpl) isAllowedWorkspaceTarget(target string) bool {
	if target == "" {
		return false
	}
	if s.d.scheduler == nil {
		return false
	}
	reg := s.d.scheduler.WorkspaceRegistry()
	if reg == nil {
		return false
	}
	want := filepath.Clean(target)
	for _, ws := range reg.GetAllWorkspaces() {
		if ws.Path == "" {
			continue
		}
		if filepath.Clean(ws.Path) == want {
			return true
		}
	}
	return false
}

// validateMurmurRelPath ensures relPath cannot escape targetDir via traversal
// and stays under the expected data/murmurs/ tree. Both checks are defensive:
// filepath.Clean normalizes `..` sequences so a check against targetDir prefix
// catches relative-path escapes, and the data/murmurs/ prefix enforces the
// documented MurmurFile layout (see ledger.MurmurFilePath).
func validateMurmurRelPath(targetDir, relPath string) error {
	if relPath == "" {
		return fmt.Errorf("rel_path is empty")
	}
	// reject absolute or rooted rel paths up front — they ignore targetDir.
	if filepath.IsAbs(relPath) {
		return fmt.Errorf("rel_path must be relative")
	}
	targetClean := filepath.Clean(targetDir)
	joined := filepath.Clean(filepath.Join(targetClean, relPath))
	if joined != targetClean && !strings.HasPrefix(joined, targetClean+string(filepath.Separator)) {
		return fmt.Errorf("rel_path escapes target_dir")
	}
	// defense in depth: every legitimate murmur write lands under data/murmurs/
	// per ledger.MurmurFilePath. Use forward slashes for the prefix check so the
	// invariant is platform-independent (the on-disk separator may be `\` on
	// Windows but the documented layout is unix-style).
	relClean := filepath.ToSlash(filepath.Clean(relPath))
	const murmurPrefix = "data/murmurs/"
	if !strings.HasPrefix(relClean, murmurPrefix) {
		return fmt.Errorf("rel_path must be under %s", murmurPrefix)
	}
	return nil
}

// decodeMurmurPayload rejects malformed inner JSON before any filesystem write.
// The stored path must agree with the schema's partition and ID, not just have
// the data/murmurs/ prefix.
func decodeMurmurPayload(payload MurmurPayload) (ledger.MurmurFile, error) {
	var mf ledger.MurmurFile
	if err := json.Unmarshal(payload.MurmurJSON, &mf); err != nil {
		return mf, fmt.Errorf("invalid murmur JSON: %w", err)
	}
	if mf.SchemaVersion != "1" || mf.ID == "" || mf.Timestamp.IsZero() || mf.Topic == "" || mf.Content == "" {
		return mf, fmt.Errorf("invalid murmur schema or missing required fields")
	}
	if mf.Importance != "critical" && mf.Importance != "normal" && mf.Importance != "ambient" {
		return mf, fmt.Errorf("invalid murmur importance")
	}
	if strings.ContainsAny(mf.ID, `/\`) || mf.ID == "." || mf.ID == ".." ||
		filepath.Clean(payload.RelPath) != ledger.MurmurFilePath(mf.Timestamp, mf.ID) {
		return mf, fmt.Errorf("murmur path does not match timestamp and ID")
	}
	return mf, nil
}

// PublishMurmur queues a murmur and drains the queue in the background. The
// file watcher calls it in process; any same-UID IPC peer can reach it too.
// Queueing first means a failed commit is retried by the next drain and a
// delete finds the note in the queue it already cleans up.
func (s *daemonServiceImpl) PublishMurmur(payload MurmurPayload) {
	if err := s.queueMurmur(payload); err != nil {
		s.d.logger.Warn("murmur publish failed", "error", err, "rel_path", payload.RelPath)
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.d.scheduler.drainMurmurOutbox(ctx)
	}()
}

// queueMurmur validates a published murmur and writes it to the outbox.
// Invalid or untrusted payloads return errMurmurRejected and are never queued.
func (s *daemonServiceImpl) queueMurmur(payload MurmurPayload) error {
	// Trust boundary: validate TargetDir against the workspace registry
	// allow-list and ensure RelPath cannot escape the workspace via traversal.
	if !s.isAllowedWorkspaceTarget(payload.TargetDir) {
		return fmt.Errorf("%w: target_dir not in workspace registry: %s", errMurmurRejected, payload.TargetDir)
	}
	if err := validateMurmurRelPath(payload.TargetDir, payload.RelPath); err != nil {
		return fmt.Errorf("%w: rel_path validation failed: %w", errMurmurRejected, err)
	}
	if _, err := decodeMurmurPayload(payload); err != nil {
		return fmt.Errorf("%w: %w", errMurmurRejected, err)
	}
	// While GC is swapping the checkout, a note written into its .git could be
	// left behind in the old clone, so use the pending queue instead. Use it
	// too when the lock cannot be taken at all: the file watcher has already
	// cleared its batch, so an error here would lose the note.
	lockPath := filepath.Clean(payload.TargetDir) + ".gc-lock"
	lock, err := acquireGCLock(lockPath)
	if err != nil {
		return WritePendingOutboxMurmur(payload.TargetDir, payload)
	}
	defer releaseGCLock(lock, lockPath)
	return WriteOutboxMurmur(payload.TargetDir, payload)
}

var errMurmurWorkspaceBusy = errors.New("murmur workspace is locked for GC or another murmur commit")

// errMurmurRejected marks a payload that failed validation before any write.
// Such payloads are dropped, never queued for retry.
var errMurmurRejected = errors.New("murmur payload rejected")

// errMurmurDequeued means the queued note was deleted before the drain wrote it.
var errMurmurDequeued = errors.New("queued murmur was deleted")

// writeAndCommitMurmur writes the murmur file to disk (the daemon owns all I/O)
// and commits it, scoped to the murmur's own path. The caller MUST have already
// validated targetDir and payload.RelPath. Shared by the IPC path and the
// outbox drain. queued is the drained outbox entry, or "" for a note that was
// never queued; a missing entry means `ox murmur delete` removed the note, and
// it returns errMurmurDequeued without writing anything.
//
// The commit is scoped to payload.RelPath, not the whole data/murmurs/ tree: a
// neighbor's valid but unrelated staged edit under that directory must not
// ride along into this murmur's commit.
func writeAndCommitMurmur(ctx context.Context, targetDir string, payload MurmurPayload, queued string) error {
	if _, err := decodeMurmurPayload(payload); err != nil {
		return fmt.Errorf("%w: %w", errMurmurRejected, err)
	}

	// Exclude GC from before it captures local state until it finishes the
	// swap and restore. Use the same lock so a check cannot race a new GC.
	lockPath := filepath.Clean(targetDir) + ".gc-lock"
	lock, err := acquireGCLock(lockPath)
	if errors.Is(err, os.ErrExist) {
		return errMurmurWorkspaceBusy
	}
	if err != nil {
		return err
	}
	defer releaseGCLock(lock, lockPath)

	summary := payload.Content
	if len(summary) > 50 {
		summary = summary[:50] + "..."
	}
	return gitutil.WithRepoLock(ctx, targetDir, func() error {
		if queued != "" {
			if _, err := os.Lstat(queued); errors.Is(err, fs.ErrNotExist) {
				return errMurmurDequeued
			}
		}
		// The commit refuses mid-rebase too, but by then the note is staged,
		// and staging during a paused rebase can resolve its conflict.
		if err := gitutil.IsSafeForGitOps(targetDir); err != nil {
			return fmt.Errorf("murmur write: %w", err)
		}
		if err := ledger.WriteMurmurRaw(targetDir, payload.RelPath, payload.MurmurJSON); err != nil {
			return fmt.Errorf("write murmur: %w", err)
		}
		if _, err := gitutil.RunGit(ctx, targetDir, "add", "--sparse", "--", payload.RelPath); err != nil {
			return fmt.Errorf("git add murmur: %w", err)
		}
		if _, err := gitutil.CommitLedgerSnapshot(ctx, targetDir, fmt.Sprintf("murmur: %s", summary), payload.RelPath); err != nil {
			return fmt.Errorf("commit murmur: %w", err)
		}
		return nil
	})
}

// MurmurQueued publishes the notes the CLI queued without waiting for the
// next sync tick. A note that cannot be committed yet stays queued.
func (s *daemonServiceImpl) MurmurQueued() {
	if s.d.scheduler == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(s.d.ctx, 30*time.Second)
		defer cancel()
		s.d.scheduler.PublishQueuedMurmurs(ctx)
	}()
}

func (s *daemonServiceImpl) PauseMurmuring(agentID string) {
	if s.d.murmurNudgeSource != nil {
		s.d.murmurNudgeSource.PauseAgent(agentID)
		s.d.logger.Debug("murmur nudging paused", "agent_id", agentID)
	}
}

func (s *daemonServiceImpl) ResumeMurmuring(agentID string) {
	if s.d.murmurNudgeSource != nil {
		s.d.murmurNudgeSource.ResumeAgent(agentID)
		s.d.logger.Debug("murmur nudging resumed", "agent_id", agentID)
	}
}

func (s *daemonServiceImpl) SessionUploaded(name, url, agentID string, dur time.Duration) {
	if s.d.eventBus != nil {
		s.d.eventBus.Emit(context.Background(), hooks.Event{
			Name:    hooks.EventSessionUploaded,
			Project: s.d.config.ProjectRoot,
			RepoID:  config.GetRepoID(s.d.config.ProjectRoot),
			Payload: hooks.SessionUploadedPayload(name, url, agentID, dur),
		})
	}
}

// routeAutofixResult turns one autofix check result into issue-tracker state.
//
// Clean and Fixed RETIRE the issue; only Found (needs a human) and Error (the
// check itself broke) are open issues. Both halves matter: nothing else clears
// an "autofix_*" issue, so before Clean was routed here an issue raised once
// persisted for the daemon's whole lifetime, and filing Fixed as a warning
// meant a successful repair reported itself as an outstanding problem —
// "session meta titles: recovered=1" sat in `ox daemon status` long after the
// titles it names were recovered.
func (d *Daemon) routeAutofixResult(r autofix.CheckResult) {
	if d.issues == nil {
		return
	}
	issueType := "autofix_" + r.Slug
	if r.Status == autofix.StatusClean || r.Status == autofix.StatusFixed {
		d.issues.ClearIssue(issueType, r.Repo)
		return
	}
	severity := SeverityWarning
	if r.Status == autofix.StatusError {
		severity = SeverityError
	}
	d.issues.SetIssue(DaemonIssue{
		Type:     issueType,
		Severity: severity,
		Repo:     r.Repo,
		Summary:  r.Summary,
	})
}

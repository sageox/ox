package agentwork

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/sageox/ox/internal/config"
)

const (
	// maxRetries is the maximum number of attempts for a work item before it is dropped.
	maxRetries = 3
	// maxRecentEntries is the number of completed processes to keep for observability.
	maxRecentEntries = 10
	// doctorInterval is the periodic timer for running detection scans
	// independent of sync signals. Catches orphaned sessions, stale
	// recordings, and other time-based conditions. Kept short (5m) because
	// detection is cheap (directory listing + PID checks) and the daemon
	// auto-exits after 1h idle — a long interval risks never running.
	doctorInterval = 5 * time.Minute
	// detectCooldown is the minimum interval between detection scans for a handler.
	// Prevents expensive ledger scans from running on every sync signal.
	detectCooldown = 5 * time.Minute
	// orphanedUploadProbeInterval is how often the manager looks for a session
	// upload whose stop died before publishing (a push killed when the coding
	// agent exited, sageox/ox#1936). The look is a directory listing and a stat
	// per cached session, so 10 s costs nothing next to the full repair scan
	// it triggers only when one is found, and it brings the retry from that
	// scan's minutes down to seconds.
	orphanedUploadProbeInterval = 10 * time.Second

	// parkBackoffBase is how long an item that exhausted maxRetries (or a work
	// type paused by an unresolved ledger) stays out of detection. It doubles
	// per further failure up to parkBackoffMax so a wedge that a human fixes
	// resumes within an hour without the daemon hammering it meanwhile.
	parkBackoffBase = detectCooldown
	parkBackoffMax  = time.Hour

	// stopGracePeriod bounds how long Start waits for in-flight work items once
	// its context is canceled. Items observe that same cancellation (their git
	// runs with it), so they normally return at once; the bound only matters for
	// one stuck outside a context-aware call. It stays below the daemon's 5s
	// goroutine-wait deadline so waiting never turns a clean stop into a forced one.
	stopGracePeriod = 3 * time.Second

	// status constants for AgentProcess
	statusRunning   = "running"
	statusCompleted = "completed"
	statusFailed    = "failed"
)

// ErrLedgerUnresolved is returned by a handler whose work cannot succeed until
// a human resolves the ledger (unmerged index entries). The manager pauses the
// whole work type instead of counting a failure per item, because every item
// would fail identically and re-running the expensive part (LFS upload) of each
// one achieves nothing.
var ErrLedgerUnresolved = errors.New("ledger has unresolved index conflicts")

// ErrLedgerPushWedged is returned by a handler whose work cannot reach the
// remote because the ledger's push is wedged: the remote rejects it for LFS
// objects it does not have and the repair could not fix that. Like
// ErrLedgerUnresolved it pauses the whole work type — every item's push would be
// refused the same way — rather than burning a retry per item.
var ErrLedgerPushWedged = errors.New("ledger push is wedged")

// retryState tracks consecutive ProcessResult failures for one dedup key. It
// outlives the queue entry: Complete() clears the dedup key, so without this the
// next detector scan re-enqueues the item as brand new with Attempts=0.
type retryState struct {
	failures int
	retryAt  time.Time
}

// typePause suspends detection and execution for a work type.
type typePause struct {
	failures int
	until    time.Time
}

// parkBackoff returns how long to park after the given number of consecutive
// failures (>= maxRetries): base, then doubling, capped at parkBackoffMax.
func parkBackoff(failures int) time.Duration {
	shift := failures - maxRetries
	if shift < 0 {
		shift = 0
	}
	if shift > 10 {
		return parkBackoffMax
	}
	return min(parkBackoffBase<<shift, parkBackoffMax)
}

// AgentWorkStats tracks cumulative invocation metrics.
type AgentWorkStats struct {
	TotalInvocations int `json:"total_invocations"`
	Successes        int `json:"successes"`
	Failures         int `json:"failures"`
}

// AgentProcess describes a single agent invocation (active or completed).
type AgentProcess struct {
	PID       int           `json:"pid"`
	WorkType  string        `json:"work_type"`
	Target    string        `json:"target"`
	StartedAt time.Time     `json:"started_at"`
	Status    string        `json:"status"` // "running", "completed", "failed"
	Duration  time.Duration `json:"duration,omitempty"`
	Error     string        `json:"error,omitempty"`
	ExitCode  int           `json:"exit_code,omitempty"`
}

// WorkResult captures the outcome of processing a work item.
type WorkResult struct {
	Item     *WorkItem
	Success  bool
	Output   string
	Duration time.Duration
	Error    string
}

// AgentWorkStatus is the IPC-friendly snapshot of Manager state.
type AgentWorkStatus struct {
	Enabled    bool           `json:"enabled"`
	AgentType  string         `json:"agent_type"`
	AgentAvail bool           `json:"agent_available"`
	QueueDepth int            `json:"queue_depth"`
	Active     []AgentProcess `json:"active,omitempty"`
	Recent     []AgentProcess `json:"recent,omitempty"`
	Stats      AgentWorkStats `json:"stats"`
}

// Manager coordinates agent work items in the daemon.
type Manager struct {
	runner   Runner
	queue    *WorkQueue
	logger   *slog.Logger
	handlers map[string]WorkHandler

	// rate limiting
	rateLimiter *RateLimiter

	// concurrency control
	sem chan struct{}

	// detection cooldown: tracks last detect time per handler type
	lastDetect map[string]time.Time

	// retry tracking across detector scans (guarded by mu)
	retries     map[string]*retryState // keyed by dedup key
	pausedTypes map[string]*typePause  // keyed by work type
	now         func() time.Time       // injectable clock for tests

	// observability
	mu     sync.Mutex
	stats  AgentWorkStats
	active map[string]AgentProcess // keyed by WorkItem.ID
	recent []AgentProcess

	// inFlight tracks work-item goroutines so Start can wait for them on stop.
	// Only processQueue adds, and only Start's own goroutine calls it and waits,
	// so Add never races a Wait.
	inFlight  sync.WaitGroup
	stopGrace time.Duration // injectable for tests; defaults to stopGracePeriod

	// callbacks
	onComplete func(result WorkResult)

	// configuration (reloaded each cycle)
	configLoader func() *config.AgentWorkerConfig

	// ledger path for handler detection
	ledgerPath string

	// cross-process claim on this ledger's anti-entropy work. nil means not held;
	// guarded by mu.
	ledgerLease *ledgerLease

	// project root (the actual working repo) for writing project-local agent
	// tasks. Empty disables the task producer.
	projectRoot string

	// optional session watcher for tail-mode recordings (hookless agents)
	sessionWatcher *SessionWatcherManager

	// signals
	syncSignal    <-chan struct{}
	processSignal chan struct{}
}

// NewManager creates a Manager wired to the given runner and config loader.
// syncSignal is a channel that fires after each ledger sync to trigger immediate
// detection and processing. ledgerPath is passed to handler Detect calls.
func NewManager(
	runner Runner,
	logger *slog.Logger,
	configLoader func() *config.AgentWorkerConfig,
	syncSignal <-chan struct{},
	ledgerPath string,
	projectRoot string,
) *Manager {
	if logger == nil {
		logger = slog.Default()
	}

	cfg := configLoader()
	if cfg == nil {
		cfg = (&config.AgentWorkerConfig{}).WithDefaults()
	}

	maxConcurrent := cfg.GetMaxConcurrent()
	maxPerHour := cfg.GetMaxInvocationsPerHour()

	return &Manager{
		runner:        runner,
		queue:         NewWorkQueue(logger),
		logger:        logger,
		handlers:      make(map[string]WorkHandler),
		lastDetect:    make(map[string]time.Time),
		retries:       make(map[string]*retryState),
		pausedTypes:   make(map[string]*typePause),
		now:           time.Now,
		stopGrace:     stopGracePeriod,
		active:        make(map[string]AgentProcess),
		rateLimiter:   NewRateLimiter(maxPerHour, time.Hour),
		sem:           make(chan struct{}, maxConcurrent),
		configLoader:  configLoader,
		ledgerPath:    ledgerPath,
		projectRoot:   projectRoot,
		syncSignal:    syncSignal,
		processSignal: make(chan struct{}, 1),
	}
}

// RegisterHandler adds a WorkHandler keyed by its Type().
func (m *Manager) RegisterHandler(handler WorkHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handlers[handler.Type()] = handler
	m.logger.Info("registered agent work handler", "type", handler.Type())
}

// SetOnComplete sets a callback invoked after each work item completes.
func (m *Manager) SetOnComplete(fn func(result WorkResult)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onComplete = fn
}

// Enqueue adds a work item to the queue. Safe for external callers (e.g., IPC).
// Signals the main loop to process immediately so externally-enqueued items
// (e.g., from IPC) don't wait for syncSignal or doctorTicker.
func (m *Manager) Enqueue(item *WorkItem) bool {
	ok := m.queue.Enqueue(item)
	if ok {
		// notify main loop to process immediately
		select {
		case m.processSignal <- struct{}{}:
		default:
		}
	}
	return ok
}

// Start runs the main loop until ctx is canceled.
//
// Two triggers drive work:
//   - syncSignal: fires after a successful ledger pull. Only drains the
//     existing queue — does NOT trigger detection scans (syncs are too
//     frequent for doctor-style work).
//   - doctorTicker: fires every doctorInterval (5m). Runs detect+process.
//     This is the sole trigger for detection scans, catching both
//     newly-synced incomplete sessions and time-based conditions (e.g.,
//     stale recordings with dead parent PIDs).
func (m *Manager) Start(ctx context.Context) {
	doctorTicker := time.NewTicker(doctorInterval)
	defer doctorTicker.Stop()
	uploadProbeTicker := time.NewTicker(orphanedUploadProbeInterval)
	defer uploadProbeTicker.Stop()
	defer m.releaseLedgerAntiEntropy()
	// Runs before the lease is released (defers are LIFO): an item still
	// finishing its git work must not have lost the claim on the ledger.
	defer m.waitForInFlight()

	m.logger.Info("agent work manager started")

	for {
		select {
		case <-ctx.Done():
			m.logger.Info("agent work manager stopping")
			return
		case _, ok := <-m.syncSignal:
			if !ok {
				m.logger.Info("sync signal channel closed, stopping agent work manager")
				return
			}
			// drain queue only — detection runs on the doctor timer
			m.processQueue(ctx)
		case <-m.processSignal:
			m.processQueue(ctx)
		case <-uploadProbeTicker.C:
			m.retryOrphanedUploads(ctx)
		case <-doctorTicker.C:
			m.logger.Debug("doctor timer fired, running detection")
			// Hand work to live agents first. This runs independent of
			// agent_worker.enabled: even when the daemon cannot (or should
			// not) fork its own LLM worker, it can still schedule tasks for
			// the next interactive AI coworker to execute.
			//
			// ONE config snapshot for the whole tick: the fallback-task
			// producer and the local-worker fork must agree on whether a
			// worker is enabled. Two independent configLoader() reads could
			// straddle a disabled→enabled flip and both enqueue the task AND
			// fork the worker — duplicate finalize.
			cfg := m.loadConfig()
			m.produceAgentTasks(cfg)
			m.detectAndEnqueue(cfg)
			m.processQueue(ctx)
		}
	}
}

// waitForInFlight blocks until every started work item has returned, or the
// stop grace period elapses. Without it the daemon's goroutine wait never saw
// these items (they were bare goroutines), so a finalize mid-push could outlive
// shutdown still holding the ledger lock the sync scheduler needs to exit.
func (m *Manager) waitForInFlight() {
	done := make(chan struct{})
	go func() {
		m.inFlight.Wait()
		close(done)
	}()
	timer := time.NewTimer(m.stopGrace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		m.logger.Warn("agent work items still running at shutdown", "waited", m.stopGrace)
	}
}

// loadConfig returns a single agent-worker config snapshot, tolerating a nil
// loader (some unit harnesses construct a Manager without one). Callers that
// must coordinate multiple decisions within one tick snapshot once and thread
// the result, rather than re-reading config between decisions.
func (m *Manager) loadConfig() *config.AgentWorkerConfig {
	if m.configLoader == nil {
		return nil
	}
	return m.configLoader()
}

// isEffectivelyEnabled returns true if the agent worker should run.
// Resolves auto-detection: unconfigured ("") checks PATH for available agents.
func isEffectivelyEnabled(cfg *config.AgentWorkerConfig) bool {
	if cfg == nil {
		return false
	}
	return ResolveAgent(cfg.GetAgent()) != "none"
}

// isHandlerEnabled checks whether a handler's work type is enabled in config.
// Uses resolved agent state (auto-detection) rather than raw config.
func isHandlerEnabled(cfg *config.AgentWorkerConfig, handlerType string) bool {
	if !isEffectivelyEnabled(cfg) {
		return false
	}
	switch handlerType {
	case "session-finalize":
		// SessionFinalize defaults to true when agent worker is enabled.
		// Only disabled if explicitly set to false.
		if cfg != nil && cfg.SessionFinalize != nil {
			return *cfg.SessionFinalize
		}
		return true
	default:
		return true
	}
}

// detectAndEnqueue runs Detect on every registered handler and enqueues the results.
// Handlers are skipped if their work type is disabled in config.
//
// Before running full detection, lightweight session cleanup (ghost removal) runs
// unconditionally — it requires no LLM and is safe regardless of agent_worker.enabled.
func (m *Manager) detectAndEnqueue(cfg *config.AgentWorkerConfig) {
	// ghost cleanup always runs — filesystem-only, no LLM needed
	m.runSessionCleanup()

	if cfg == nil || !isEffectivelyEnabled(cfg) {
		// Hand the lease back. A daemon that acquired it in an earlier cycle and
		// then had its worker disabled would otherwise hold it until process exit,
		// blocking every other daemon on this ledger from ever running detection.
		m.releaseLedgerAntiEntropy()
		return
	}

	// Only one process scans a given ledger. Without this, two daemons for the
	// same repo each walked every session directory every 5 minutes and each
	// enforced its own invocation ceiling, doubling both.
	if !m.ownsLedgerAntiEntropy() {
		return
	}

	m.mu.Lock()
	handlers := make([]WorkHandler, 0, len(m.handlers))
	for _, h := range m.handlers {
		handlers = append(handlers, h)
	}
	m.mu.Unlock()

	now := m.now()
	for _, h := range handlers {
		if !isHandlerEnabled(cfg, h.Type()) {
			m.logger.Debug("handler disabled by config", "type", h.Type())
			continue
		}

		// cooldown: skip detection if we ran recently
		m.mu.Lock()
		last := m.lastDetect[h.Type()]
		m.mu.Unlock()
		if !last.IsZero() && now.Sub(last) < detectCooldown {
			m.logger.Debug("handler detect skipped, cooldown active",
				"type", h.Type(),
				"last_detect", last.Format(time.RFC3339),
				"next_detect_after", last.Add(detectCooldown).Format(time.RFC3339),
			)
			continue
		}
		m.detectHandler(h, now)
	}
}

// detectHandler runs one handler's Detect and enqueues what it finds, leaving
// parked and paused items out. It does not consult the cooldown.
func (m *Manager) detectHandler(h WorkHandler, now time.Time) {
	items, err := h.Detect(m.ledgerPath)
	if err != nil {
		m.logger.Warn("handler detect failed", "type", h.Type(), "error", err)
		return
	}

	m.mu.Lock()
	m.lastDetect[h.Type()] = now
	m.mu.Unlock()

	suppressed := 0
	for _, item := range items {
		if m.isSuppressed(item, now) {
			suppressed++
			continue
		}
		if m.queue.Enqueue(item) {
			m.logger.Info("detected agent work", "type", item.Type, "dedup_key", item.DedupKey)
		}
	}
	if suppressed > 0 {
		m.logger.Debug("detected work suppressed (parked or paused)", "type", h.Type(), "suppressed", suppressed)
	}

	// one line per cycle, not one per rejected item
	if rejected := m.queue.TakeRejected(); rejected > 0 {
		m.logger.Info("detect backlog exceeds queue capacity",
			"type", h.Type(),
			"detected", len(items),
			"rejected", rejected,
			"max_depth", maxQueueDepth,
		)
	}
}

// orphanedUploadProber is a handler that can tell, cheaply, that a session
// upload was left unfinished since it last looked (SessionFinalizeHandler).
type orphanedUploadProber interface {
	HasNewOrphanedUpload(ledgerPath string) bool
}

// retryOrphanedUploads runs detection at once, past the cooldown, for a
// handler that reports an orphaned session upload, so a push killed when the
// coding agent exited is retried within seconds rather than at the next
// repair scan. Same gates as a scan: the worker enabled and the ledger's
// anti-entropy lease held.
func (m *Manager) retryOrphanedUploads(ctx context.Context) {
	cfg := m.loadConfig()
	if cfg == nil || !isEffectivelyEnabled(cfg) || !m.ownsLedgerAntiEntropy() {
		return
	}
	m.mu.Lock()
	handlers := make([]WorkHandler, 0, len(m.handlers))
	for _, h := range m.handlers {
		handlers = append(handlers, h)
	}
	m.mu.Unlock()

	detected := false
	for _, h := range handlers {
		p, ok := h.(orphanedUploadProber)
		if !ok || !isHandlerEnabled(cfg, h.Type()) || !p.HasNewOrphanedUpload(m.ledgerPath) {
			continue
		}
		m.logger.Info("orphaned session upload, detecting now", "type", h.Type(), "ledger", m.ledgerPath)
		m.detectHandler(h, m.now())
		detected = true
	}
	if detected {
		m.processQueue(ctx)
	}
}

// ownsLedgerAntiEntropy reports whether this process holds the ledger's
// anti-entropy lease, acquiring it if free. Retried every cycle rather than once
// at startup so a daemon that loses the race still takes over when the owner
// exits — the kernel drops the flock on process death.
//
// Fails open: if the lock cannot be evaluated (no ledger path, filesystem
// error), anti-entropy runs. A ledger that stops self-healing is a worse outcome
// than one scanned twice.
func (m *Manager) ownsLedgerAntiEntropy() bool {
	if m.ledgerPath == "" {
		return true
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.ledgerLease != nil {
		return true
	}

	lease, err := acquireLedgerLease(m.ledgerPath)
	if err != nil {
		m.logger.Warn("could not evaluate ledger anti-entropy lease, proceeding", "ledger", m.ledgerPath, "error", err)
		return true
	}
	if lease == nil {
		m.logger.Debug("another daemon owns anti-entropy for this ledger, skipping detection", "ledger", m.ledgerPath)
		return false
	}

	m.ledgerLease = lease
	m.logger.Info("acquired ledger anti-entropy lease", "ledger", m.ledgerPath)
	return true
}

// releaseLedgerAntiEntropy drops the lease so another daemon can take over
// without waiting for this process to die. Safe to call when no lease is held.
//
// The reference is cleared unconditionally, including when Release reports an
// error: the fd is closed either way, so the kernel has already dropped the
// flock. Retaining it for a retry would only let this Manager believe it still
// owns a lease another process can now hold.
func (m *Manager) releaseLedgerAntiEntropy() {
	m.mu.Lock()
	lease := m.ledgerLease
	m.ledgerLease = nil
	m.mu.Unlock()

	if lease == nil {
		return
	}
	if err := lease.Release(); err != nil {
		m.logger.Warn("failed to release ledger anti-entropy lease", "error", err)
	}
}

// SetSessionWatcher sets an optional SessionWatcherManager for periodic detection
// and cleanup of tail-mode session watchers. Called during daemon startup.
func (m *Manager) SetSessionWatcher(sw *SessionWatcherManager) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionWatcher = sw
}

// runSessionCleanup runs lightweight filesystem cleanup for the session-finalize
// handler regardless of agent_worker.enabled. Only removes ghost sessions (dead PID
// + no data). Does NOT clear .recording.json markers on sessions with recoverable
// data — those markers are preserved until full Detect() + LLM processing can run.
//
// Also runs session watcher detect/cleanup for tail-mode recordings.
func (m *Manager) runSessionCleanup() {
	m.mu.Lock()
	h, ok := m.handlers[sessionFinalizeType]
	sw := m.sessionWatcher
	m.mu.Unlock()

	// Quiesce finished watchers before cleanup or finalization reads their cursor.
	if sw != nil {
		sw.Cleanup()
	}

	if ok {
		if sfh, ok := h.(*SessionFinalizeHandler); ok {
			sfh.Cleanup(m.ledgerPath)
		}
	}

	// tail-mode watcher anti-entropy: restart orphaned watchers, stop finished ones
	if sw != nil {
		sw.DetectAndRestart(m.ledgerPath)
	}
}

// ForceDetect runs detection on all enabled handlers, bypassing the cooldown.
// Returns the total number of work items enqueued. Safe to call from IPC handlers.
// Always runs session cleanup (ghost removal) regardless of agent_worker.enabled.
func (m *Manager) ForceDetect() int {
	// ghost cleanup always runs
	m.runSessionCleanup()

	// schedule agent tasks for live coworkers (independent of agent_worker).
	// One snapshot threads into both the producer and the worker-enable gate.
	cfg := m.loadConfig()
	m.produceAgentTasks(cfg)

	if cfg == nil || !isEffectivelyEnabled(cfg) {
		return 0
	}

	m.mu.Lock()
	handlers := make([]WorkHandler, 0, len(m.handlers))
	for _, h := range m.handlers {
		handlers = append(handlers, h)
	}
	m.mu.Unlock()

	// an explicit operator retry (e.g. after fixing the ledger) must not wait out
	// a backoff window
	m.clearSuppression()

	total := 0
	now := m.now()
	for _, h := range handlers {
		if !isHandlerEnabled(cfg, h.Type()) {
			m.logger.Debug("handler disabled by config", "type", h.Type())
			continue
		}

		items, err := h.Detect(m.ledgerPath)
		if err != nil {
			m.logger.Warn("handler detect failed", "type", h.Type(), "error", err)
			continue
		}

		// update cooldown timestamp even on forced detect
		m.mu.Lock()
		m.lastDetect[h.Type()] = now
		m.mu.Unlock()

		for _, item := range items {
			if m.queue.Enqueue(item) {
				m.logger.Info("detected agent work", "type", item.Type, "dedup_key", item.DedupKey)
				total++
			}
		}
	}

	// signal queue processor
	select {
	case m.processSignal <- struct{}{}:
	default:
	}

	m.logger.Info("force detect complete", "items_queued", total)
	return total
}

// processQueue drains the queue, respecting config, rate limits, and concurrency.
func (m *Manager) processQueue(ctx context.Context) {
	cfg := m.configLoader()
	if cfg == nil || !isEffectivelyEnabled(cfg) {
		return
	}

	if !m.runner.Available() {
		m.logger.Debug("agent runner not available, skipping queue processing")
		return
	}

	for {
		if ctx.Err() != nil {
			return
		}

		// try to acquire a semaphore slot before consuming a rate limit token;
		// this prevents wasting tokens when concurrency is saturated
		select {
		case m.sem <- struct{}{}:
			// slot acquired
		default:
			m.logger.Debug("concurrency limit reached, pausing queue processing")
			return
		}

		// check rate limit after acquiring slot
		if !m.rateLimiter.Allow() {
			<-m.sem // release the slot we just acquired
			m.logger.Debug("rate limit reached, pausing queue processing")
			return
		}

		item := m.queue.Dequeue()
		if item == nil {
			<-m.sem // release the slot, nothing to process
			return
		}

		m.inFlight.Add(1)
		go func(item *WorkItem) {
			defer m.inFlight.Done()
			defer func() {
				<-m.sem
				// signal queue to pick up next item immediately
				select {
				case m.processSignal <- struct{}{}:
				default:
				}
			}()
			m.executeItem(ctx, item)
		}(item)
	}
}

// executeItem runs a single work item through its handler pipeline.
func (m *Manager) executeItem(ctx context.Context, item *WorkItem) {
	defer func() {
		if r := recover(); r != nil {
			m.logger.Error("panic in agent work execution",
				"type", item.Type,
				"dedup_key", item.DedupKey,
				"panic", fmt.Sprintf("%v", r),
				"stack", string(debug.Stack()),
			)
			m.queue.Complete(item.DedupKey)
			m.recordFailure(item, time.Now(), 0, fmt.Sprintf("panic: %v", r))
		}
	}()

	// the type was paused after this item was queued (an earlier item hit an
	// unresolved ledger); drop it, detection re-offers it after the pause
	if m.isTypePaused(item.Type, m.now()) {
		m.queue.Complete(item.DedupKey)
		return
	}

	m.mu.Lock()
	handler, ok := m.handlers[item.Type]
	m.mu.Unlock()
	if !ok {
		m.logger.Error("no handler registered for work type", "type", item.Type)
		m.queue.Complete(item.DedupKey)
		return
	}

	// build prompt
	req, err := handler.BuildPrompt(item)
	if err != nil {
		m.logger.Error("failed to build prompt", "type", item.Type, "error", err)
		m.queue.Complete(item.DedupKey)
		m.recordFailure(item, time.Now(), 0, fmt.Sprintf("build prompt: %v", err))
		return
	}

	target := item.DedupKey
	start := time.Now()
	proc := AgentProcess{
		WorkType:  item.Type,
		Target:    target,
		StartedAt: start,
		Status:    statusRunning,
	}

	m.logger.Info("starting agent work",
		"type", item.Type,
		"target", target,
		"attempt", item.Attempts+1,
		"reason", describeWorkReason(item),
	)

	// add to active map (keyed by item ID for race-safe removal)
	m.mu.Lock()
	m.active[item.ID] = proc
	m.mu.Unlock()

	var result *RunResult
	var runErr error
	var duration time.Duration

	if req.SkipLLM {
		// no LLM invocation needed — call ProcessResult directly with empty output
		result = &RunResult{}
		duration = time.Since(start)
		m.mu.Lock()
		delete(m.active, item.ID)
		m.mu.Unlock()
	} else {
		// run the agent
		result, runErr = m.runner.Run(ctx, req)
		duration = time.Since(start)

		// remove from active map
		m.mu.Lock()
		delete(m.active, item.ID)
		m.mu.Unlock()

		if runErr != nil {
			if h, ok := handler.(runErrorHandler); ok && h.HandleRunError(item, runErr) {
				m.queue.Complete(item.DedupKey)
				return
			}

			item.Attempts++
			item.LastErr = runErr.Error()

			exitCode := 0
			if result != nil {
				exitCode = result.ExitCode
			}

			if item.Attempts < maxRetries {
				m.logger.Warn("agent run failed, will retry",
					"type", item.Type,
					"attempt", item.Attempts,
					"max_attempts", maxRetries,
					"error", runErr,
				)
				m.queue.Requeue(item)
			} else {
				m.logger.Error("agent run failed after max retries",
					"type", item.Type,
					"attempts", item.Attempts,
					"error", runErr,
				)
				m.queue.Complete(item.DedupKey)
				m.recordFailure(item, start, exitCode, runErr.Error())
			}
			return
		}
	}

	// process result through handler
	if err := handler.ProcessResult(item, result); err != nil {
		m.logProcessFailure(item, err)
		m.queue.Complete(item.DedupKey)
		m.recordFailure(item, start, result.ExitCode, fmt.Sprintf("process result: %v", err))
		return
	}

	// success
	m.queue.Complete(item.DedupKey)
	m.clearFailures(item)

	m.mu.Lock()
	m.stats.TotalInvocations++
	m.stats.Successes++

	completed := AgentProcess{
		WorkType:  item.Type,
		Target:    target,
		StartedAt: start,
		Status:    statusCompleted,
		Duration:  duration,
		ExitCode:  result.ExitCode,
	}
	m.recent = append(m.recent, completed)
	if len(m.recent) > maxRecentEntries {
		m.recent = m.recent[len(m.recent)-maxRecentEntries:]
	}

	cb := m.onComplete
	m.mu.Unlock()

	if cb != nil {
		cb(WorkResult{
			Item:     item,
			Success:  true,
			Output:   result.Output,
			Duration: duration,
		})
	}

	m.logger.Info("agent work completed",
		"type", item.Type,
		"target", target,
		"duration", duration,
	)
}

// logProcessFailure counts a ProcessResult failure against the item's dedup key
// and parks the key once maxRetries is reached. Logs exactly one warn when the
// key is first parked; later failures after a backoff resume log at debug.
func (m *Manager) logProcessFailure(item *WorkItem, err error) {
	now := m.now()

	if errors.Is(err, ErrLedgerUnresolved) || errors.Is(err, ErrLedgerPushWedged) {
		if until, started := m.pauseType(item, now); started {
			msg := "ledger has unresolved index conflicts; session finalize paused until resolved (run `ox doctor`)"
			if errors.Is(err, ErrLedgerPushWedged) {
				msg = "ledger push is wedged by LFS objects missing from the remote; session finalize paused until pushes recover"
			}
			m.logger.Warn(msg,
				"type", item.Type,
				"retry_after", until.Sub(now),
			)
		}
		return
	}

	item.Attempts++
	item.LastErr = err.Error()

	m.mu.Lock()
	st := m.retries[item.DedupKey]
	if st == nil {
		st = &retryState{}
		m.retries[item.DedupKey] = st
	}
	st.failures++
	failures := st.failures
	parked := failures >= maxRetries
	var backoff time.Duration
	if parked {
		backoff = parkBackoff(failures)
		st.retryAt = now.Add(backoff)
	}
	m.mu.Unlock()

	switch {
	case failures == maxRetries:
		m.logger.Warn("agent work parked after repeated failures",
			"type", item.Type,
			"dedup_key", item.DedupKey,
			"attempts", failures,
			"retry_after", backoff,
			"error", err,
		)
	case parked:
		m.logger.Debug("agent work failed again after backoff, parked longer",
			"type", item.Type,
			"dedup_key", item.DedupKey,
			"attempts", failures,
			"retry_after", backoff,
			"error", err,
		)
	default:
		m.logger.Error("handler process result failed",
			"type", item.Type,
			"dedup_key", item.DedupKey,
			"attempt", failures,
			"max_attempts", maxRetries,
			"error", err,
		)
	}
}

// pauseType suspends a work type after a ledger-wide blocker. Items already
// queued are dropped as they are dequeued. Reports when the pause ends and
// whether this call started it (false: one was already active), so the caller
// logs once per pause window.
func (m *Manager) pauseType(item *WorkItem, now time.Time) (until time.Time, started bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pausedTypes[item.Type]
	if p == nil {
		p = &typePause{}
		m.pausedTypes[item.Type] = p
	}
	if now.Before(p.until) {
		return p.until, false
	}
	p.failures++
	p.until = now.Add(parkBackoff(maxRetries + p.failures - 1))
	return p.until, true
}

// isSuppressed reports whether detection should skip this item: its type is
// paused, or its dedup key is parked and the backoff has not elapsed.
func (m *Manager) isSuppressed(item *WorkItem, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.pausedTypes[item.Type]; p != nil && now.Before(p.until) {
		return true
	}
	if st := m.retries[item.DedupKey]; st != nil && now.Before(st.retryAt) {
		return true
	}
	return false
}

func (m *Manager) isTypePaused(workType string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pausedTypes[workType]
	return p != nil && now.Before(p.until)
}

// clearFailures forgets failure history after a success: the condition that
// wedged the item is gone, so the next failure starts a fresh count.
func (m *Manager) clearFailures(item *WorkItem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.retries, item.DedupKey)
	// a success from an item already in flight when the type was paused proves
	// nothing about the ledger (several ProcessResult paths return nil before
	// touching git), so an unexpired pause stays; ForceDetect lifts it explicitly
	if p := m.pausedTypes[item.Type]; p != nil && !m.now().Before(p.until) {
		delete(m.pausedTypes, item.Type)
	}
}

// clearSuppression lifts every park and pause. Failure counts stay, so an item
// that is still broken re-parks on its next failure instead of getting fresh
// attempts.
func (m *Manager) clearSuppression() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, st := range m.retries {
		st.retryAt = time.Time{}
	}
	for _, p := range m.pausedTypes {
		p.until = time.Time{}
	}
}

// recordFailure updates stats and recent list for a failed item, then fires
// the onComplete callback.
func (m *Manager) recordFailure(item *WorkItem, startedAt time.Time, exitCode int, errMsg string) {
	target := item.DedupKey

	m.mu.Lock()
	m.stats.TotalInvocations++
	m.stats.Failures++

	failed := AgentProcess{
		WorkType:  item.Type,
		Target:    target,
		StartedAt: startedAt,
		Status:    statusFailed,
		Error:     errMsg,
		ExitCode:  exitCode,
	}
	m.recent = append(m.recent, failed)
	if len(m.recent) > maxRecentEntries {
		m.recent = m.recent[len(m.recent)-maxRecentEntries:]
	}

	cb := m.onComplete
	m.mu.Unlock()

	if cb != nil {
		cb(WorkResult{
			Item:    item,
			Success: false,
			Error:   errMsg,
		})
	}
}

// Status returns a point-in-time snapshot of the manager for IPC status responses.
func (m *Manager) Status() AgentWorkStatus {
	cfg := m.configLoader()
	enabled := cfg != nil && isEffectivelyEnabled(cfg)
	agentType := "none"
	if cfg != nil {
		agentType = ResolveAgent(cfg.GetAgent())
	}

	// read these outside the lock to avoid holding mu during syscalls
	agentAvail := m.runner.Available()
	queueDepth := m.queue.Len()

	m.mu.Lock()
	defer m.mu.Unlock()

	activeCopy := make([]AgentProcess, 0, len(m.active))
	for _, proc := range m.active {
		activeCopy = append(activeCopy, proc)
	}

	recentCopy := make([]AgentProcess, len(m.recent))
	copy(recentCopy, m.recent)

	return AgentWorkStatus{
		Enabled:    enabled,
		AgentType:  agentType,
		AgentAvail: agentAvail,
		QueueDepth: queueDepth,
		Active:     activeCopy,
		Recent:     recentCopy,
		Stats:      m.stats,
	}
}

// HasPendingWork returns true if there are queued or in-flight finalization items.
func (m *Manager) HasPendingWork() bool {
	return m.queue.Len() > 0 || m.queue.InProgressCount() > 0
}

// describeWorkReason returns a human-readable reason for why a work item exists.
func describeWorkReason(item *WorkItem) string {
	if p, ok := item.Payload.(*SessionFinalizePayload); ok && len(p.Missing) > 0 {
		return fmt.Sprintf("missing artifacts: %s", strings.Join(p.Missing, ", "))
	}
	return item.DedupKey
}

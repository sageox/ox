// Package daemon implements the background sync daemon for ledger and team contexts.
//
// The daemon performs git pull (read) operations for ledger and team context sync.
// The CLI handles add/commit/push (write) operations via the session upload pipeline.
// Exception: GitHubSyncManager also performs add/commit/push for data/github/ files,
// since these are idempotent and last-write-wins safe (accept-theirs conflict resolution).
//
// # NETWORK DISCONNECTION HANDLING
//
// The daemon operates normally when the internet is disconnected. This is NOT a
// failure mode - developers frequently work offline (planes, cafes, etc.).
//
// Design principles:
//   - Network failures are expected and handled gracefully
//   - Logs should NOT fill up during disconnection (use Warn, not Error)
//   - Operations retry on the next sync interval when connectivity returns
//   - The daemon should return to normal operation automatically when reconnected
//
// SageOx is multiplayer, but the underlying git repos work fine offline.
// Only API calls and git fetch require daemon connectivity; push is CLI-side.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon/hooks"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/flags"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/observability"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/perf"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/version"
	whisperstore "github.com/sageox/ox/internal/whisper/store"
)

// Sync timing constants - extracted for clarity and testability.
const (
	// teamDiscoveryInterval is how often we re-fetch the team list from the API,
	// independent of credential token expiry. This ensures new teams are discovered
	// without waiting for the next credential refresh.
	//
	// 1h is a deliberate trade-off: team membership changes are rare (admin adds
	// a member, user joins a new team), so the previous 5min cadence cost ~12x
	// the API load for no perceptible UX gain. New-team discovery still happens
	// opportunistically on credential refresh and on explicit user actions
	// (`ox status`, `ox doctor`).
	teamDiscoveryInterval = 1 * time.Hour

	// maxConcurrentClones limits background clone operations to prevent resource exhaustion.
	// 100 team contexts shouldn't spawn 100 concurrent git clones.
	maxConcurrentClones = 3

	// cloneSemTimeout is the maximum time to wait for a clone semaphore slot.
	// Prevents indefinite blocking when all clone slots are hung.
	cloneSemTimeout = 2 * time.Minute
)

// gitHTTPTimeoutFlags returns flags for daemon git commands. See gitutil.GitHTTPTimeoutFlags.
var gitHTTPTimeoutFlags = gitutil.GitHTTPTimeoutFlags

// ErrInvalidRepoPath indicates the repo path failed security validation.
var ErrInvalidRepoPath = errors.New("invalid repo path: path traversal or unsafe location detected")

// ErrCloneSemaphoreTimeout indicates all clone slots were busy and the wait timed out.
// This is a transient error that should be retried on the next sync cycle without
// exponential backoff — the slots will free up when in-progress clones finish.
var ErrCloneSemaphoreTimeout = errors.New("clone semaphore timeout")

// SyncOption configures optional SyncScheduler dependencies.
type SyncOption func(*SyncScheduler)

// WithGitRunner overrides the default git command runner.
func WithGitRunner(g gitutil.GitRunner) SyncOption {
	return func(s *SyncScheduler) { s.git = g }
}

// WithCredentialProvider overrides the default credential loader.
func WithCredentialProvider(c CredentialProvider) SyncOption {
	return func(s *SyncScheduler) { s.creds = c }
}

// SyncScheduler manages periodic sync operations.
type SyncScheduler struct {
	config *Config
	logger *slog.Logger

	// injectable dependencies (nil = production defaults, set in constructor)
	git   gitutil.GitRunner
	creds CredentialProvider

	// llmResolver is the optional tier-3 LLM merge escalator for the
	// pull cycle (ox-21cb). Wired by daemon startup when an LLM merge
	// binary is available; nil otherwise — pullManagedRepo treats nil
	// as "no daemon-side LLM tier configured" and falls through to the
	// existing surface-and-wait error path. CLI-side escalation
	// (cmd/ox/session_upload.go::ledgerLLMResolveHook) handles the
	// case where the user invokes a session-stop while ox is already
	// running under an LLM.
	llmResolver func(ctx context.Context, repoPath string, paths []string) (bool, error)

	// state
	mu       sync.Mutex
	lastSync time.Time

	// per-operation flags to reduce lock contention
	// each operation only blocks itself, not unrelated operations
	pullInProgress              bool
	lastCredentialRefresh       time.Time // dedup concurrent credential refresh calls
	lastCredentialBearerHash    string
	credentialRefreshInProgress bool
	lastTeamDiscovery           time.Time // dedup concurrent team discovery calls

	// teamPullSlots is the scheduler-wide cap on concurrent team pulls, shared
	// by the background cycle and on-demand TeamSync so overlapping calls
	// cannot exceed teamPullConcurrency together. Built lazily (see
	// teamPullSemaphore) so zero-value schedulers in tests still work.
	teamPullSlotsOnce sync.Once
	teamPullSlots     chan struct{}

	// lastWedgeCheck tracks when checkAndRunGC last attempted a ledger
	// wedge check (the live-fetch-confirming call to ledgerSyncWedged) —
	// deliberately separate from workspaceRegistry's LastGCTime, which any
	// successful GC updates regardless of trigger reason. Sharing that
	// clock would let an unrelated interval/full-clone GC silently push
	// back the wedge check's cooldown, delaying detection of a genuinely
	// forming wedge by up to 2x ledgerSyncWedgeAge. In-memory only
	// (resets on daemon restart) — acceptable here since the cost of a
	// reset is "check slightly more often," not "escalate incorrectly"
	// (contrast with issue Since, which must survive restarts).
	lastWedgeCheck time.Time

	// error tracking
	recentErrors  []syncError
	maxRecentErrs int

	// sync history (for insights/sparklines)
	syncHistory    []SyncEvent
	maxSyncHistory int

	// observability metrics
	metrics *SyncMetrics

	// remote change tracking - tracks FETCH_HEAD mtime to distinguish
	// "when we synced" from "when remote had new content"
	remoteChangeTracker *ActivityTracker

	// unified workspace registry - tracks ledger and team contexts
	workspaceRegistry *WorkspaceRegistry

	// channels
	triggerChan chan struct{}

	// serializes outbox drains so a queued note is committed once
	murmurDrainMu sync.Mutex

	// worker pool for bounded clone concurrency
	cloneSem      chan struct{}  // semaphore limiting concurrent clones
	cloneInFlight sync.Map       // tracks workspace IDs with clone in progress (dedup)
	cloneWg       sync.WaitGroup // tracks in-flight background clone goroutines
	checkouts     atomic.Int32   // Checkout calls running, background or over IPC

	// cloneClock is the clock for clone retry windows (nil = time.Now); tests inject one.
	cloneClock func() time.Time
	// cloneBackoffLogged remembers, per team context, the retry time whose
	// "clone backoff" line was already written, so a context waiting out its
	// backoff logs once per failure instead of on every sync cycle.
	cloneBackoffLogged sync.Map // workspace ID -> time.Time

	// cloneMu guards cloneWg.Add against a concurrent Wait during shutdown.
	// Without this, a pullChanges goroutine still running after ctx cancel
	// can race Add(1) with Wait() and trip WaitGroup's reuse panic.
	cloneMu       sync.Mutex
	cloneShutdown bool

	// lifecycle context — canceled when scheduler stops
	ctx context.Context

	// GC state — only one GC runs at a time across all workspaces
	gcInProgress int32

	// per-workspace locks for sync state file updates (load-mutate-save)
	syncStateLocks sync.Map // map[string]*sync.Mutex

	// workspace IDs where UpdateConfigLastSync is known to fail (e.g., uninitialized projects)
	configSyncSkipped sync.Map

	// test hooks (nil in production)
	onBeforeCloneSem                func()        // called just before acquiring cloneSem; tests use this to observe blocking
	cloneSemTimeoutOverride         time.Duration // override cloneSemTimeout for tests (0 = use default)
	teamContextCloneTimeoutOverride time.Duration // override teamContextCloneTimeout for tests (0 = use default)
	ledgerCloneTimeoutOverride      time.Duration // override ledgerCloneTimeout for tests (0 = use default)
	cloneProgressIntervalOverride   time.Duration // override cloneProgressInterval for tests (0 = use default)
	cloneProgressLogEveryOverride   time.Duration // override cloneProgressLogEvery for tests (0 = use default)
	httpLowSpeedTimeOverride        int           // override git http.lowSpeedTime in seconds for tests (0 = use default)
	disableKBSyncForTest            bool          // skip syncBubbles without mutating OX_KB_DISABLE env var
	gcAsyncTestHook                 func()        // called at the start of TriggerGCAsync's goroutine, before runTriggerGC; tests use this to hold the goroutine open deterministically
	gcSwapWindowTestHook            func()        // called right after runBlueGreenGCOpts writes .gc-swap-lock, before the rename; tests use this to observe the lock file mid-swap
	ledgerRepairTestHook            func()        // called after doPull moves a corrupt Ledger's queued murmurs out, before it moves the checkout aside
	retractLockedTestHook           func()        // called on entry to retractOrphanedDrafts' locked closure; tests use it to prove the reaper reached locked revalidation rather than timing out on the lock

	// disableSymlinksTestHook replaces ledger.DisableSymlinks in
	// pullManagedRepo; tests use it to make the protection fail.
	disableSymlinksTestHook func(string) error

	// callbacks
	onActivity   func()                                                           // called on any sync activity
	onTelemetry  func(syncType, operation, status string, duration time.Duration) // called on sync complete for telemetry
	getAuthToken func(destination string) string                                  // returns cached auth token scoped to the destination

	onLedgerCloned func(ledgerPath string)

	// issues tracker for health check system
	issues *IssueTracker

	// version cache for GitHub release checks
	versionCache *VersionCache

	// code index manager for periodic freshness checks
	codedb *CodeDBManager

	// github sync manager for automatic PR/issue sync
	githubSync *GitHubSyncManager

	// shared mutex for all ledger git operations (pull, push, etc.)
	ledgerMu sync.Mutex

	// backoffWarned remembers, per workspace id, the failure count the "sync in
	// backoff" warning last announced, so a workspace that stays in backoff warns
	// when it enters it (or fails again) rather than on every tick.
	backoffWarned sync.Map

	// agent work signal channel — notified after successful ledger pull
	agentWorkSignal chan<- struct{}

	// whisper registry for trigger whispers on sync events
	whisperRegistry *WhisperRegistry

	// murmur relay for converting murmur files to whisper entries
	murmurRelay *MurmurRelay

	// tracks last ledger HEAD sha to detect changes and trigger ledger index rebuilds
	lastLedgerSha string

	// single-flight + cooldown state for ledger index rebuilds (guarded by mu).
	// a full rebuild walks every ledger commit, so it must never overlap itself
	// and must not re-run more often than LedgerIndexMinInterval.
	ledgerBuildRunning  bool
	lastLedgerBuildDone time.Time
	// retry state for builds that failed because the repository changed under
	// them (pull/repack). Retries skip the cooldown but are delayed and capped per
	// hour so a persistently racing ledger cannot become a storm.
	ledgerRetryNotBefore time.Time
	ledgerRetryTimes     []time.Time

	// settings fetcher for CLI feature flag polling
	settingsFetcher *SettingsFetcher

	// kbListerFactory builds the kb API client used by syncBubbles. nil in
	// production (real api.KBClient is constructed lazily); tests inject
	// fakes via SetKBBubbleListerFactory.
	kbListerFactory kbBubbleListerFactory

	// kbScopeParks backs off kb scopes the server rejects with 401.
	kbScopeParks kbScopeParks

	// OTel tracer for per-task trace contexts (nil = tracing disabled)
	tracer *observability.DaemonTracer

	// event bus for emitting sync events to hooks/notifications
	eventBus *hooks.EventBus

	// globalSyncLease is the per-(user, endpoint) leader-election handle
	// for global-sync work (team-context pulls). Owned
	// by the daemon; injected via SetGlobalSyncLease at startup. nil
	// means another daemon owns the lease for this endpoint and this
	// scheduler must skip those global tickers — per-repo work
	// (pullChanges, codedb, github sync, sessions) is unaffected. See
	// bead ox-6zme.
	//
	// globalSyncLeaseSet tracks whether SetGlobalSyncLease was ever
	// invoked. We must distinguish "production daemon attempted
	// acquisition and got nil (follower)" from "no leader-election
	// wiring ran yet (test harness, single-daemon legacy)". Before any
	// SetGlobalSyncLease call, the scheduler behaves as owner so legacy
	// single-daemon tests and any code path that constructs a scheduler
	// without going through the daemon's leader-election startup keep
	// working. The production daemon always calls SetGlobalSyncLease
	// (success or failure) before Start, so followers correctly skip.
	globalSyncLease    *Lease
	globalSyncEndpoint string
	globalSyncLeaseSet bool

	// lastBubbleSync is when this daemon last listed its team's bubbles. The
	// team-sync goroutine writes it; the event loop reads it only when none runs.
	lastBubbleSync time.Time
}

// syncError tracks a sync error with timestamp.
type syncError struct {
	Time    time.Time
	Repo    string // what clearErrors matches: "ledger", or a team context's directory name
	Message string
}

// SyncEvent tracks a successful sync with metadata.
type SyncEvent struct {
	Time         time.Time     `json:"time"`
	Type         string        `json:"type"`                   // "pull", "push", "full", "team_context"
	WorkspaceID  string        `json:"workspace_id,omitempty"` // workspace that was synced (e.g., "ledger", team_id)
	Duration     time.Duration `json:"duration"`
	FilesChanged int           `json:"files_changed"`
}

// TeamContextSyncStatus tracks sync status for a team context repo.
type TeamContextSyncStatus struct {
	TeamID   string    `json:"team_id"`
	TeamName string    `json:"team_name"`
	Path     string    `json:"path"`
	CloneURL string    `json:"clone_url,omitempty"` // git remote URL
	LastSync time.Time `json:"last_sync"`
	LastErr  string    `json:"last_error,omitempty"`
	Exists   bool      `json:"exists"` // whether the local path exists
}

// NewSyncScheduler creates a new sync scheduler.
// Optional SyncOption values override default dependencies for testing.
func NewSyncScheduler(cfg *Config, logger *slog.Logger, opts ...SyncOption) *SyncScheduler {
	// get repo name for workspace registry
	repoName := filepath.Base(cfg.ProjectRoot)

	s := &SyncScheduler{
		config:              cfg,
		logger:              logger,
		triggerChan:         make(chan struct{}, 1), // buffered to prevent blocking on trigger
		cloneSem:            make(chan struct{}, maxConcurrentClones),
		maxRecentErrs:       10,  // keep last 10 errors
		maxSyncHistory:      100, // keep last 100 syncs for sparklines
		metrics:             NewSyncMetrics(),
		remoteChangeTracker: NewActivityTracker(100),
		workspaceRegistry:   NewWorkspaceRegistry(cfg.ProjectRoot, repoName),
		versionCache:        NewVersionCache(logger),
	}

	for _, opt := range opts {
		opt(s)
	}

	// production defaults for nil dependencies
	if s.git == nil {
		s.git = gitutil.DefaultRunner()
	}
	if s.creds == nil {
		s.creds = &realCredentialProvider{}
	}

	return s
}

// SetActivityCallback sets the callback for activity tracking.
func (s *SyncScheduler) SetActivityCallback(cb func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onActivity = cb
}

// SetLLMResolver wires the daemon-side tier-3 LLM merge escalator
// (ox-21cb). Daemon startup calls this when OX_DAEMON_LLM_MERGE_BIN (or
// equivalent server-side config) is set. Pass nil to disable; the pull
// cycle then falls through to the existing surface-and-wait path
// without the LLM tier — same as before this issue.
//
// The resolver should follow automerge.Resolve semantics: returns
// (true, nil) on full resolution including rebase --continue, (false,
// nil) for "nothing I could do," ErrLLMUnavailable when no binary is
// configured, or any other error to abort.
func (s *SyncScheduler) SetLLMResolver(cb func(ctx context.Context, repoPath string, paths []string) (bool, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.llmResolver = cb
}

// SetTelemetryCallback sets the callback for telemetry events.
// Called when sync operations complete with syncType, operation, status, and duration.
func (s *SyncScheduler) SetTelemetryCallback(cb func(syncType, operation, status string, duration time.Duration)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onTelemetry = cb
}

// SetAuthTokenGetter sets the callback to get a destination-scoped heartbeat token.
// Used for lazy credential refresh via /api/v1/cli/repos.
func (s *SyncScheduler) SetAuthTokenGetter(cb func(destination string) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getAuthToken = cb
}

// SetIssueTracker sets the issue tracker for reporting sync issues.
// Issues are reported when the daemon encounters problems it cannot resolve
// with deterministic code (e.g., merge conflicts requiring LLM reasoning).
func (s *SyncScheduler) SetIssueTracker(tracker *IssueTracker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issues = tracker
}

// SetCodeDBManager sets the CodeDB manager for periodic freshness checks.
func (s *SyncScheduler) SetCodeDBManager(m *CodeDBManager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codedb = m
}

// SetGitHubSyncManager sets the GitHub sync manager for periodic PR/issue sync.
func (s *SyncScheduler) SetGitHubSyncManager(m *GitHubSyncManager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.githubSync = m
}

// LedgerMu returns the shared ledger mutex for git operations.
func (s *SyncScheduler) LedgerMu() *sync.Mutex {
	return &s.ledgerMu
}

// SetAgentWorkSignal sets the channel used to notify the agent work manager
// after a successful ledger pull.
func (s *SyncScheduler) SetAgentWorkSignal(ch chan<- struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.agentWorkSignal = ch
}

// SetWhisperRegistry sets the whisper registry for trigger whispers on sync events.
func (s *SyncScheduler) SetWhisperRegistry(r *WhisperRegistry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.whisperRegistry = r
}

// SetMurmurRelay sets the murmur relay for converting murmur files to whisper entries.
func (s *SyncScheduler) SetMurmurRelay(r *MurmurRelay) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.murmurRelay = r
}

func (s *SyncScheduler) SetSettingsFetcher(f *SettingsFetcher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settingsFetcher = f
}

// SetTracer sets the OTel daemon tracer for per-task trace contexts.
func (s *SyncScheduler) SetTracer(t *observability.DaemonTracer) {
	s.tracer = t
}

// SetEventBus sets the event bus for emitting sync events.
func (s *SyncScheduler) SetEventBus(bus *hooks.EventBus) {
	s.eventBus = bus
}

// gcCheckInterval is how often Start checks for workspaces due a GC reclone,
// or 0 for never. Never under disposable_machine: an hour into a job, the
// first check would reclone the Ledger, because the daemon's first clone is a
// full clone and GC upgrades every full clone to a partial one.
func (s *SyncScheduler) gcCheckInterval() time.Duration {
	if s.config.ProjectRoot == "" || s.config.DisposableMachine {
		return 0
	}
	return s.config.GCCheckInterval
}

// SetLedgerClonedCallback registers fn to run when a background clone lands
// the Ledger this scheduler started without (config.LedgerPath empty). Call it
// before Start.
func (s *SyncScheduler) SetLedgerClonedCallback(fn func(ledgerPath string)) {
	s.onLedgerCloned = fn
}

// SetGlobalSyncLease wires the per-endpoint global-sync leader-election
// handle. Pass nil when the daemon failed to acquire the lease — the
// scheduler will skip team-context pulls, but
// continue running every per-repo ticker. See bead ox-6zme.
//
// Calling this method — even with nil — flips the scheduler out of
// "legacy owner" mode and into explicit leader-election mode. Before
// any call, IsGlobalSyncOwner defaults to true (preserves single-daemon
// behavior for tests and call sites that don't go through the daemon's
// leader-election startup).
func (s *SyncScheduler) SetGlobalSyncLease(endpoint string, l *Lease) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.globalSyncEndpoint = endpoint
	s.globalSyncLease = l
	s.globalSyncLeaseSet = true
}

// ReleaseGlobalSyncLease releases any lease currently held by the scheduler.
// Idempotent and safe to call alongside daemon-level release logic.
func (s *SyncScheduler) ReleaseGlobalSyncLease() {
	s.mu.Lock()
	lease := s.globalSyncLease
	s.globalSyncLease = nil
	s.mu.Unlock()

	if lease == nil {
		return
	}
	if err := lease.Release(); err != nil {
		s.logger.Warn("global-sync lease release failed", "error", err)
	}
}

// IsGlobalSyncOwner reports whether this scheduler should run
// global-sync work (team-context pulls).
//
// Three states, only the first is "follower":
//   - SetGlobalSyncLease(nil) was called — explicit follower, skip global ticks.
//   - SetGlobalSyncLease(lease) was called and the lease is held — owner.
//   - SetGlobalSyncLease was never called — legacy owner (default).
//     Preserves the pre-ox-6zme behavior for tests and any path that
//     constructs a scheduler without wiring leader election.
func (s *SyncScheduler) IsGlobalSyncOwner() bool {
	s.mu.Lock()
	if !s.globalSyncLeaseSet {
		s.mu.Unlock()
		return true
	}
	if s.globalSyncLease != nil && s.globalSyncLease.IsHeld() {
		s.mu.Unlock()
		return true
	}
	endpoint := s.globalSyncEndpoint
	s.mu.Unlock()
	return s.tryAcquireGlobalSyncLease(endpoint)
}

func (s *SyncScheduler) tryAcquireGlobalSyncLease(endpoint string) bool {
	if endpoint == "" {
		return false
	}

	lease, err := AcquireGlobalSyncLease(endpoint)
	if err != nil {
		if !errors.Is(err, ErrNotOwner) {
			s.logger.Debug("global-sync lease retry failed", "endpoint", endpoint, "error", err)
		}
		return false
	}

	s.mu.Lock()
	if s.globalSyncLease != nil && s.globalSyncLease.IsHeld() {
		s.mu.Unlock()
		_ = lease.Release()
		return true
	}
	s.globalSyncLease = lease
	s.mu.Unlock()

	if err := UpdateGlobalSyncOwnership(endpoint, true); err != nil {
		s.logger.Debug("failed to update global-sync ownership after retry", "endpoint", endpoint, "error", err)
	}
	s.logger.Info("global-sync lease acquired after retry", "endpoint", endpoint)
	return true
}

// captureHEAD returns the current HEAD SHA for a git repo.
// Used before a pull to establish a baseline for change detection.
func (s *SyncScheduler) captureHEAD(repoPath string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "rev-parse", "HEAD")
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

// detectChangedFiles runs git diff to find files changed between baseSHA and HEAD.
// Returns nil if baseSHA is empty or on error — graceful degradation.
func (s *SyncScheduler) detectChangedFiles(repoPath, baseSHA string) []string {
	if baseSHA == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "git", "-C", repoPath,
		"diff", "--name-only", baseSHA, "HEAD")
	output, err := cmd.Output()
	if err != nil {
		return nil
	}

	lines := strings.TrimSpace(string(output))
	if lines == "" {
		return nil
	}

	var files []string
	for _, line := range strings.Split(lines, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			files = append(files, line)
		}
	}
	return files
}

// Metrics returns the sync metrics for observability.
func (s *SyncScheduler) Metrics() *SyncMetrics {
	return s.metrics
}

// WorkspaceRegistry returns the workspace registry for status queries.
func (s *SyncScheduler) WorkspaceRegistry() *WorkspaceRegistry {
	return s.workspaceRegistry
}

// recordActivity calls the activity callback if set.
func (s *SyncScheduler) recordActivity() {
	s.mu.Lock()
	cb := s.onActivity
	s.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// recordSync records a successful sync event and emits telemetry.
func (s *SyncScheduler) recordSync(syncType string, workspaceID string, duration time.Duration, filesChanged int) {
	s.mu.Lock()

	s.syncHistory = append(s.syncHistory, SyncEvent{
		Time:         time.Now(),
		Type:         syncType,
		WorkspaceID:  workspaceID,
		Duration:     duration,
		FilesChanged: filesChanged,
	})

	// keep only recent history
	if len(s.syncHistory) > s.maxSyncHistory {
		s.syncHistory = s.syncHistory[len(s.syncHistory)-s.maxSyncHistory:]
	}

	// capture callback under lock
	cb := s.onTelemetry
	s.mu.Unlock()

	// emit telemetry outside lock
	if cb != nil {
		// map sync type to operation (pull/push/team_context -> pull/push/sync)
		operation := syncType
		if syncType == "team_context" {
			operation = "sync"
		}
		cb("ledger", operation, "success", duration)
	}
}

// recordRemoteChange records when remote changes were observed for a repo.
// Uses FETCH_HEAD mtime to track when the remote had new content,
// distinct from when we actually synced/pulled.
func (s *SyncScheduler) recordRemoteChange(repoPath string, mtime time.Time) {
	s.remoteChangeTracker.RecordAt(repoPath, mtime)
}

// RemoteChangeActivity returns the remote change tracker for status display.
func (s *SyncScheduler) RemoteChangeActivity() *ActivityTracker {
	return s.remoteChangeTracker
}

// LastRemoteChange returns the most recent FETCH_HEAD mtime for a repo.
// Returns zero time if no remote changes have been observed.
func (s *SyncScheduler) LastRemoteChange(repoPath string) time.Time {
	return s.remoteChangeTracker.Last(repoPath)
}

// SyncHistory returns recent sync events for display.
func (s *SyncScheduler) SyncHistory() []SyncEvent {
	s.mu.Lock()
	defer s.mu.Unlock()

	// return a copy
	result := make([]SyncEvent, len(s.syncHistory))
	copy(result, s.syncHistory)
	return result
}

// SyncStats returns aggregate statistics about recent syncs.
func (s *SyncScheduler) SyncStats() SyncStatistics {
	s.mu.Lock()
	defer s.mu.Unlock()

	stats := SyncStatistics{}
	if len(s.syncHistory) == 0 {
		return stats
	}

	stats.TotalSyncs = len(s.syncHistory)

	// calculate stats from last hour
	cutoff := time.Now().Add(-time.Hour)
	var lastHourCount int
	var totalDuration time.Duration

	for _, e := range s.syncHistory {
		totalDuration += e.Duration
		if e.Time.After(cutoff) {
			lastHourCount++
		}
	}

	stats.SyncsLastHour = lastHourCount
	stats.AvgDuration = totalDuration / time.Duration(len(s.syncHistory))

	// oldest and newest
	stats.OldestSync = s.syncHistory[0].Time
	stats.NewestSync = s.syncHistory[len(s.syncHistory)-1].Time

	return stats
}

// SyncStatistics holds aggregate sync metrics.
type SyncStatistics struct {
	TotalSyncs    int
	SyncsLastHour int
	AvgDuration   time.Duration
	OldestSync    time.Time
	NewestSync    time.Time
}

// recordError records a sync error for diagnostics.
func (s *SyncScheduler) recordError(repo, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.recentErrors = append(s.recentErrors, syncError{
		Time:    time.Now(),
		Repo:    repo,
		Message: msg,
	})

	// keep only recent errors
	if len(s.recentErrors) > s.maxRecentErrs {
		s.recentErrors = s.recentErrors[len(s.recentErrors)-s.maxRecentErrs:]
	}
}

// clearErrors drops repo's recorded errors once it syncs again. Without it the
// status kept a fixed repo's last error, its error count, and the Warning that
// count produces for up to recentErrorWindow.
func (s *SyncScheduler) clearErrors(repo string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.recentErrors = slices.DeleteFunc(s.recentErrors, func(e syncError) bool {
		return e.Repo == repo
	})
}

// recentErrorWindow bounds how far back "recent" reaches for both the error
// count and the last-error line, so the two can never disagree on screen.
const recentErrorWindow = time.Hour

// RecentErrorCount returns the count of recent errors (last hour).
func (s *SyncScheduler) RecentErrorCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	cutoff := time.Now().Add(-recentErrorWindow)
	count := 0
	for _, e := range s.recentErrors {
		if e.Time.After(cutoff) {
			count++
		}
	}
	return count
}

// LastError returns the most recent error message and time, or empty when the
// newest error is older than the recentErrorWindow.
//
// recentErrors is bounded by COUNT (maxRecentErrs), not age, so without this
// window a single transient failure — a DNS blip while the laptop slept —
// stayed rendered as "Last error: ✗ ..." indefinitely, directly beside the
// "0 errors" that RecentErrorCount (which does window by age) reported from
// the same struct.
func (s *SyncScheduler) LastError() (string, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.recentErrors) == 0 {
		return "", time.Time{}
	}
	last := s.recentErrors[len(s.recentErrors)-1]
	if time.Since(last.Time) > recentErrorWindow {
		return "", time.Time{}
	}
	return last.Message, last.Time
}

// addClone is a race-free replacement for cloneWg.Add(1). Returns false if
// the scheduler is shutting down, in which case the caller must NOT spawn
// the background goroutine. Callers must not touch cloneWg.Add directly.
func (s *SyncScheduler) addClone() bool {
	s.cloneMu.Lock()
	defer s.cloneMu.Unlock()
	if s.cloneShutdown {
		return false
	}
	s.cloneWg.Add(1)
	return true
}

// waitClones signals shutdown (blocking further Adds) and waits up to
// timeout for in-flight clone goroutines to finish.
func (s *SyncScheduler) waitClones(timeout time.Duration) {
	s.cloneMu.Lock()
	s.cloneShutdown = true
	s.cloneMu.Unlock()

	done := make(chan struct{})
	go func() { s.cloneWg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		s.logger.Warn("timed out waiting for background clones")
	}
}

// initialTeamSyncDelay is the startup delay before the first team context pull.
// Production uses 5s; tests override it to avoid multi-second startup waits.
var initialTeamSyncDelay = 5 * time.Second

// Start runs the scheduler until cancellation, then joins the active Team
// Context cycle. Tracked background clones receive a bounded drain period.
func (s *SyncScheduler) Start(ctx context.Context) {
	if s.ctx == nil { // the daemon binds it before the IPC server starts
		s.ctx = ctx
	}

	// load initial workspace state from config
	if err := s.workspaceRegistry.LoadFromConfig(); err != nil {
		s.logger.Warn("failed to load workspace registry", "error", err)
	}

	// One-shot credential migration sweep (ox-eeqi). Walk every workspace
	// the daemon knows about; for each ledger with an https:// origin,
	// strip any embedded oauth2:TOKEN userinfo and install the ox
	// credential helper into .git/config. Idempotent — safe on every
	// daemon startup, including restarts in steady state.
	//
	// Backups taken AFTER this migration won't contain the embedded PAT.
	// Backups taken BEFORE it still do, which is what the user has to
	// rotate the leaked PAT to fully recover from. The migration is
	// best-effort: per-ledger failures log warnings and continue.
	s.migrateLedgerCredentialsOnStartup()

	readTicker := time.NewTicker(s.config.SyncIntervalRead)
	defer readTicker.Stop()

	// Daemon is read-only: CLI handles ledger pushes directly.

	// heartbeat ticker - write heartbeats every 5 minutes
	heartbeatInterval := 5 * time.Minute
	heartbeatTicker := time.NewTicker(heartbeatInterval)
	defer heartbeatTicker.Stop()

	// version check ticker - check GitHub for new releases (ETag conditional requests)
	var versionCheckTicker *time.Ticker
	var versionCheckChan <-chan time.Time
	if s.config.VersionCheckInterval > 0 {
		versionCheckTicker = time.NewTicker(s.config.VersionCheckInterval)
		versionCheckChan = versionCheckTicker.C
		defer versionCheckTicker.Stop()

		// load cached version data and do initial check on startup
		_ = s.versionCache.Load()
		go s.checkLatestVersion(ctx)
	}

	// team context sync (lower priority, less frequent)
	var teamContextTicker *time.Ticker
	var teamContextChan <-chan time.Time
	var teamSyncDone <-chan struct{}
	if s.config.TeamContextSyncInterval > 0 && s.config.ProjectRoot != "" {
		teamContextTicker = time.NewTicker(s.config.TeamContextSyncInterval)
		teamContextChan = teamContextTicker.C
		defer teamContextTicker.Stop()

		s.logger.Info("sync scheduler started",
			"read_interval", s.config.SyncIntervalRead,
			"team_context_interval", s.config.TeamContextSyncInterval,
			"heartbeat_interval", heartbeatInterval,
		)

		// delayed team context sync for regular pulls (not just cloning).
		// Gated on global-sync ownership — non-owner daemons leave team
		// contexts to the owning daemon for this endpoint (ox-6zme).
		teamSyncDone = startDelayedTeamContextSync(ctx, initialTeamSyncDelay, func(ctx context.Context) {
			if !s.IsGlobalSyncOwner() {
				return
			}
			s.pullTeamContexts(ctx)
		})
	} else {
		s.logger.Info("sync scheduler started",
			"read_interval", s.config.SyncIntervalRead,
			"heartbeat_interval", heartbeatInterval,
		)
	}

	// GC reclone ticker — checks hourly if any workspace needs a fresh reclone
	var gcTicker *time.Ticker
	var gcChan <-chan time.Time
	if every := s.gcCheckInterval(); every > 0 {
		gcTicker = time.NewTicker(every)
		gcChan = gcTicker.C
		defer gcTicker.Stop()
	}

	// codedb freshness check ticker — detects new commits (branch switch, manual commit, pulled history).
	// Decoupled from git pull: dirty overlay via fsnotify handles file edits with ~5s latency.
	var codedbCheckTicker *time.Ticker
	var codedbCheckChan <-chan time.Time
	if s.config.CodeDBCheckInterval > 0 && s.config.ProjectRoot != "" && s.codedb != nil {
		codedbCheckTicker = time.NewTicker(s.config.CodeDBCheckInterval)
		codedbCheckChan = codedbCheckTicker.C
		defer codedbCheckTicker.Stop()
	}

	// ledger index check ticker — checks if codedb ledger index needs rebuild
	var ledgerIndexTicker *time.Ticker
	var ledgerIndexChan <-chan time.Time
	if s.config.LedgerCheckInterval > 0 && s.config.ProjectRoot != "" && s.codedb != nil {
		ledgerIndexTicker = time.NewTicker(s.config.LedgerCheckInterval)
		ledgerIndexChan = ledgerIndexTicker.C
		defer ledgerIndexTicker.Stop()
	}

	// github sync ticker — fetches PRs/issues from GitHub API
	var githubSyncTicker *time.Ticker
	var githubSyncChan <-chan time.Time
	if s.config.GitHubSyncInterval > 0 && s.config.ProjectRoot != "" && s.githubSync != nil {
		githubSyncTicker = time.NewTicker(s.config.GitHubSyncInterval)
		githubSyncChan = githubSyncTicker.C
		defer githubSyncTicker.Stop()

		// initial sync after short delay (let ledger pull complete first)
		go func() {
			time.Sleep(30 * time.Second)
			if l := s.workspaceRegistry.GetLedger(); l != nil && l.Path != "" && l.Exists {
				s.githubSync.CheckAndSync(ctx, l.Path)
			}
		}()
	}

	// CLI settings polling — fetch feature flags from cloud API on a background interval.
	// Uses CLISettingsMaxAge (1h) as the ticker interval.
	var settingsTicker *time.Ticker
	var settingsChan <-chan time.Time
	if s.settingsFetcher != nil {
		settingsTicker = time.NewTicker(flags.CLISettingsMaxAge)
		settingsChan = settingsTicker.C
		defer settingsTicker.Stop()

		// initial fetch after short delay (let credentials settle from heartbeat)
		go func() {
			time.Sleep(3 * time.Second)
			s.settingsFetcher.Fetch(ctx)
		}()
	}

	// write initial heartbeat
	s.writeHeartbeats()

	// immediate anti-entropy check on startup (same logic as periodic ticker)
	s.triggerMissingClones(ctx)

	// immediate initial pull so last_sync gets populated right away
	// (don't wait 5 minutes for the first readTicker)
	startupPullDone := make(chan struct{})
	go func(done chan struct{}) {
		defer close(done)
		s.pullChanges(ctx)
	}(startupPullDone)

	// initial codedb check on startup (don't wait for CodeDBCheckInterval)
	go s.checkCodeDBFreshness(ctx)

	var periodicGCDone <-chan struct{}
	var watcherTrigger <-chan struct{} = s.triggerChan
	for {
		select {
		case <-ctx.Done():
			if teamSyncDone != nil {
				<-teamSyncDone
			}
			// wait briefly for in-flight background clones to finish,
			// blocking any further clone spawns from still-running sync goroutines
			s.waitClones(3 * time.Second)
			s.logger.Info("sync scheduler stopped")
			return

		case <-readTicker.C:
			// not traced: high-frequency sync dominates span volume with little diagnostic value
			// Periodic GC may own the Ledger lock during preservation.
			// Keep the event loop responsive and resume on the next tick.
			if periodicGCDone == nil {
				s.pullChanges(ctx)
			}
			readTicker.Reset(jitteredDuration(s.config.SyncIntervalRead, 0.10))

		case <-teamContextChan:
			// Coalesce ticks with the startup pull or a periodic cycle so
			// slow Team Context remotes never stall Ledger work.
			if periodicGCDone == nil && teamSyncDone == nil && (s.IsGlobalSyncOwner() || s.bubbleSyncDue()) {
				teamSyncDone = startDelayedTeamContextSync(ctx, 0, s.syncTeamsAndBubbles)
			}
			if teamContextTicker != nil {
				teamContextTicker.Reset(jitteredDuration(s.config.TeamContextSyncInterval, 0.10))
			}

		case <-teamSyncDone:
			teamSyncDone = nil

		case <-heartbeatTicker.C:
			// not traced: lightweight liveness ping, not useful in telemetry
			s.writeHeartbeats()

		case <-versionCheckChan:
			taskCtx, span := s.tracer.StartTask(ctx, "daemon:version_check")
			s.checkLatestVersion(taskCtx)
			span.End()

		case <-startupPullDone:
			startupPullDone = nil

		case <-gcChan:
			if periodicGCDone == nil && startupPullDone == nil && teamSyncDone == nil {
				periodicGCDone = s.startPeriodicGC(ctx)
				if periodicGCDone != nil {
					// Leave one coalesced watcher event queued until GC releases
					// the checkout. Heartbeats must still run during preservation.
					watcherTrigger = nil
				}
			}

		case <-periodicGCDone:
			periodicGCDone = nil
			watcherTrigger = s.triggerChan

		case <-githubSyncChan:
			if periodicGCDone == nil && s.githubSync != nil {
				if l := s.workspaceRegistry.GetLedger(); l != nil && l.Path != "" && l.Exists {
					taskCtx, span := s.tracer.StartTask(ctx, "daemon:github_sync")
					s.githubSync.CheckAndSync(taskCtx, l.Path)
					span.End()
				}
			}

		case <-codedbCheckChan:
			taskCtx, span := s.tracer.StartTask(ctx, "daemon:codedb_freshness")
			s.checkCodeDBFreshness(taskCtx)
			span.End()
			if codedbCheckTicker != nil {
				codedbCheckTicker.Reset(jitteredDuration(s.config.CodeDBCheckInterval, 0.10))
			}

		case <-ledgerIndexChan:
			taskCtx, span := s.tracer.StartTask(ctx, "daemon:ledger_index")
			s.triggerLedgerIndexRebuild(taskCtx)
			span.End()

		case <-settingsChan:
			if s.settingsFetcher != nil {
				go func() {
					taskCtx, span := s.tracer.StartTask(ctx, "daemon:settings_fetch")
					s.settingsFetcher.Fetch(taskCtx)
					span.End()
				}()
			}

		case <-watcherTrigger:
			// watcher-triggered sync: skip sparse-checkout refresh to avoid
			// feedback loop where .sageox/cache/ writes trigger sync which
			// runs ConfigureSparseCheckout which could wipe cache
			taskCtx, span := s.tracer.StartTask(ctx, "daemon:watcher_sync")
			s.syncFromWatcher(taskCtx)
			span.End()
		}
	}
}

// syncTeamsAndBubbles runs one team-context tick. The global-sync owner pulls every
// Team Context for the endpoint. Each daemon syncs its own project's bubbles: the
// owner lists only its own team's, so leaving bubbles to it stopped sync for every
// other team. Daemons that share a team are kept apart by the per-kb lock.
func (s *SyncScheduler) syncTeamsAndBubbles(ctx context.Context) {
	if s.IsGlobalSyncOwner() {
		s.pullTeamContexts(ctx)
	}
	if ctx.Err() == nil && s.bubbleSyncDue() {
		s.lastBubbleSync = time.Now()
		s.syncBubbles(ctx)
	}
}

// bubbleSyncDue reports whether to list bubbles again. No bubble is pulled more
// often than this, so listing more often is wasted.
func (s *SyncScheduler) bubbleSyncDue() bool {
	return time.Since(s.lastBubbleSync) >= intervalForType(s.config, "")
}

// startDelayedTeamContextSync schedules a background team cycle and reports when
// its callback has finished, including when cancellation skips the pull.
func startDelayedTeamContextSync(ctx context.Context, delay time.Duration, pull func(context.Context)) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if ctx.Err() != nil {
			return
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		// The timer and cancellation can become ready together.
		if ctx.Err() == nil {
			pull(ctx)
		}
	}()
	return done
}

// TriggerSync triggers an immediate sync (debounced by watcher).
func (s *SyncScheduler) TriggerSync() {
	select {
	case s.triggerChan <- struct{}{}:
	default:
		// already triggered, skip
	}
}

// PublishQueuedMurmurs commits the notes the CLI queued, then starts a sync
// that pushes them. Committing first keeps a note visible locally even when
// the pull that carries the push fails.
func (s *SyncScheduler) PublishQueuedMurmurs(ctx context.Context) {
	s.drainMurmurOutbox(ctx)
	s.TriggerSync()
}

// TriggerAntiEntropy triggers self-healing checks for missing workspaces.
// This is called by IPC when doctor or other commands want to ensure
// ledgers and team contexts are cloned.
func (s *SyncScheduler) TriggerAntiEntropy() {
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	s.triggerMissingClones(ctx)
}

// LastSync returns the timestamp of the last successful Ledger sync. The
// heartbeat files read it, so Team Context syncs must not move it.
func (s *SyncScheduler) LastSync() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSync
}

// LatestSyncAnyType returns the time of the newest sync of any type: the last
// Ledger sync or the newest entry in the sync history, whichever is later. The
// status reply reports this, so a daemon whose counters show syncs (Team
// Context syncs enter the history but do not set lastSync) never reports a zero
// last sync next to a non-zero sync count.
func (s *SyncScheduler) LatestSyncAnyType() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	latest := s.lastSync
	if n := len(s.syncHistory); n > 0 && s.syncHistory[n-1].Time.After(latest) {
		latest = s.syncHistory[n-1].Time
	}
	return latest
}

// pullChanges fetches and pulls from remote (used by scheduler).
// Also performs anti-entropy: checks for missing workspaces and triggers clones.
// Errors from doPull are already logged and recorded; background sync continues.
func (s *SyncScheduler) pullChanges(ctx context.Context) {
	// Open a root span for this pull cycle. Child spans (do_pull,
	// managed_repo, fetch, rebase, ...) nest under it so the daemon
	// log tree shows each cycle as one self-contained block.
	ctx, span := s.tracer.StartTask(ctx, "daemon:pull_cycle")
	defer span.End()

	// anti-entropy: ensure missing workspaces get cloned
	s.triggerMissingClones(ctx)

	// bound background sync to 60s so a DNS/network hang doesn't block
	// the scheduler for minutes (the caller ctx has no deadline)
	pullCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_ = s.doPull(pullCtx, nil, false, true)
}

// checkCodeDBFreshness runs the codedb freshness check on its own schedule.
// Decoupled from pullChanges because dirty overlay (via fsnotify) handles
// uncommitted file search with ~5s latency — this only catches new commits.
func (s *SyncScheduler) checkCodeDBFreshness(ctx context.Context) {
	if s.codedb == nil {
		return
	}
	// update ledger path so CodeDB can index GitHub data from the ledger
	if ledger := s.workspaceRegistry.GetLedger(); ledger != nil && ledger.Path != "" && ledger.Exists {
		s.codedb.SetLedgerPath(ledger.Path)
	}
	s.codedb.CheckFreshness(ctx)
}

// checkLatestVersion fetches the latest GitHub release using ETag conditional requests.
// Called periodically by the sync scheduler to keep the version cache warm.
// If a newer version is detected, injects a broadcast whisper so all active agents are notified.
func (s *SyncScheduler) checkLatestVersion(ctx context.Context) {
	if auth.EnvTokenIsTeamFamily(endpoint.GetForProject(s.config.ProjectRoot)) {
		return
	}
	if err := s.versionCache.CheckAndUpdate(ctx); err != nil {
		s.logger.Warn("version check failed", "error", err)
		return
	}

	// check if the cached version is newer than what we're running
	data := s.versionCache.Data()
	if data == nil {
		return
	}

	latest := strings.TrimPrefix(data.LatestVersion, "v")
	current := strings.TrimPrefix(version.Version, "v")
	if latest == "" || latest == current {
		return
	}

	// simple semver comparison: is latest newer than current?
	if !isNewerSemver(latest, current) {
		return
	}

	// inject a broadcast whisper (agent_id="" = all agents receive it)
	s.mu.Lock()
	registry := s.whisperRegistry
	s.mu.Unlock()

	if registry == nil {
		return
	}

	id, err := uuid.NewV7()
	if err != nil {
		return
	}

	_ = registry.Add("ledger", whisperstore.WhisperEntry{
		ID:         id.String(),
		Scope:      "ledger",
		Type:       whisperstore.WhisperStructural,
		Source:     "version-check",
		Topic:      "upgrade",
		Content:    fmt.Sprintf("ox v%s → v%s available. Run `ox upgrade` to update.", current, latest),
		Importance: whisperstore.ImportanceNormal,
		CreatedAt:  time.Now(),
		AgentID:    "", // broadcast to all agents
	})

	s.logger.Info("upgrade whisper injected", "current", current, "latest", latest)
}

// isNewerSemver returns true if a is newer than b (simple dot-separated numeric comparison).
func isNewerSemver(a, b string) bool {
	aParts := strings.Split(a, ".")
	bParts := strings.Split(b, ".")
	for i := 0; i < len(aParts) && i < len(bParts); i++ {
		var aNum, bNum int
		_, _ = fmt.Sscanf(aParts[i], "%d", &aNum)
		_, _ = fmt.Sscanf(bParts[i], "%d", &bNum)
		if aNum > bNum {
			return true
		}
		if aNum < bNum {
			return false
		}
	}
	return len(aParts) > len(bParts)
}

// shouldSyncOrBypass checks if a sync should proceed given backoff state.
// If forceSync is true (user-initiated), clears backoff and proceeds.
// If forceSync is false (background ticker) and backoff is active, logs and returns false.
func (s *SyncScheduler) shouldSyncOrBypass(id string, forceSync bool) bool {
	if s.workspaceRegistry.ShouldSync(id) {
		// the backoff (if any) is over; the next one announces itself again
		s.backoffWarned.Delete(id)
		return true
	}
	if forceSync {
		s.workspaceRegistry.ClearSyncFailures(id)
		s.backoffWarned.Delete(id)
		return true
	}
	if s.workspaceRegistry.IsSyncSuspended(id) {
		s.logger.Warn("sync suspended after repeated identical dirty tree", "id", id)
		if s.issues != nil {
			// Names `ox sync --all-teams` specifically: bare `ox sync` reaches
			// only the ledger (cmd/ox/sync.go syncViaDaemon), and `ox doctor`
			// has no team-context force-sync path at all — the previous wording
			// pointed at two commands that cannot clear this state.
			s.issues.SetIssue(DaemonIssue{
				Type:     IssueTypeSyncBackoff,
				Severity: SeverityWarning,
				Repo:     id,
				Summary:  "Sync slowed to once every 6 hours: the same local changes failed twice. To retry now, resolve the checkout, then run `ox sync --all-teams` (bare `ox sync` syncs only the ledger)",
			})
		}
		return false
	}
	failures, nextRetry := s.workspaceRegistry.GetSyncRetryInfo(id)
	// Warn on entering backoff and whenever another failure extends it; the
	// ticks in between skip silently. This line was ~800 per day per workspace.
	if prev, announced := s.backoffWarned.Load(id); !announced || prev != failures {
		s.backoffWarned.Store(id, failures)
		s.logger.Warn("sync in backoff, skipping", "id", id, "failures", failures, "next_retry", nextRetry)
	} else {
		s.logger.Debug("sync in backoff, skipping", "id", id, "failures", failures, "next_retry", nextRetry)
	}
	if s.issues != nil {
		s.issues.SetIssue(DaemonIssue{
			Type:     IssueTypeSyncBackoff,
			Severity: SeverityWarning,
			Repo:     id,
			Summary:  fmt.Sprintf("Sync suspended after %d consecutive failures (retrying at %s)", failures, nextRetry.Format(time.Kitchen)),
		})
	}
	return false
}

// pathIsGitRepo checks whether path has a .git directory or file (shallow check).
// For a deeper validity check (catches corrupt repos), use isValidGitRepo.
func pathIsGitRepo(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil
}

// isValidGitRepo runs git rev-parse --git-dir to verify the repo is functional,
// not just that .git directory exists. Catches partial/corrupt clones from interrupted operations.
func isValidGitRepo(path string) bool {
	cmd := exec.Command("git", "-C", path, "rev-parse", "--git-dir")
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run() == nil
}

// doPull fetches and pulls from remote with optional progress updates.
// If ledger doesn't exist locally but has a clone URL, spawns background clone.
// Returns an error if fetch or pull fails (for on-demand sync error reporting).
// Callers that don't need the error (background scheduler) can ignore it.
// forceSync=true bypasses backoff (user-initiated syncs via IPC).
//
// Architecture note: uses exec.Command("git") rather than go-git because:
//   - process isolation: a hung or crashed git subprocess can be killed without
//     taking down the daemon; an in-process go-git hang blocks the goroutine
//   - --rebase and --autostash: go-git's PullOptions lacks rebase support, which
//     is required for clean linear history on shared ledger repos
//   - lock file safety: if a git process crashes, its .git/index.lock is released
//     by the OS; an in-process crash may leave stale locks in the same process

// escalateSessionConflictSeverity sets Severity/RequiresConfirm as a
// function of how long this (Type, Repo) issue has existed. SetIssue already
// preserves Since across repeated calls with the same key, so the tracker
// alone is normally sufficient — a genuine content conflict that survives
// several sync cycles becomes progressively louder instead of retrying
// silently forever at the same warning level.
//
// gitPlumbingAge is a second, restart-durable signal (see
// ManagedRepoPullResult.SessionConflictAge / oldestUnpushedCommitAge in
// sync_managed.go). The daemon's IssueTracker is pure in-memory —
// daemon.go's `d.issues = NewIssueTracker()` runs fresh on every daemon
// startup with no persistence and no reload — so a restart mid-incident
// (crash, `ox upgrade`, reboot, manual `ox daemon restart`) makes the
// tracker-derived elapsed reset to zero even though the underlying conflict
// never resolved. Git commit timestamps survive a restart, so we take
// whichever signal reports the LONGER elapsed time: severity can only go up
// when the tracker under-reports (fresh tracker, long-lived conflict),
// never down while the conflict remains unresolved. Zero means "no
// git-plumbing signal available for this call" and is ignored.
func escalateSessionConflictSeverity(tracker *IssueTracker, issue *DaemonIssue, gitPlumbingAge time.Duration) {
	var elapsed time.Duration
	if existing, ok := tracker.GetIssue(issue.Type, issue.Repo); ok {
		elapsed = time.Since(existing.Since)
	}
	elapsed = max(elapsed, gitPlumbingAge)
	switch {
	case elapsed >= 24*time.Hour:
		issue.Severity = SeverityCritical
		issue.RequiresConfirm = true
	case elapsed >= 6*time.Hour:
		issue.Severity = SeverityError
		issue.RequiresConfirm = true
	default:
		issue.Severity = SeverityWarning
		issue.RequiresConfirm = false
	}
}

// doPull serializes Ledger pulls and applies retry/backoff policy. Discovery and
// pull work honor ctx; a missing Ledger starts a tracked clone with daemon lifetime.
func (s *SyncScheduler) doPull(ctx context.Context, progress *ProgressWriter, forceSync bool, refreshSparse bool) error {
	ctx, span := perf.Start(ctx, "daemon:do_pull")
	defer span.End()
	ledgerPath := s.config.LedgerPath
	if ledgerPath == "" {
		// The registry records the first clone even when the daemon started
		// without a Ledger path. Read it per pull without mutating startup config.
		workspace := s.workspaceRegistry.GetLedger()
		if workspace == nil || !workspace.Exists || workspace.Path == "" {
			return nil
		}
		ledgerPath = workspace.Path
	}
	s.reportLedgerPushWedge(ledgerPath)

	// check if ledger is a valid git repo - if not, try to auto-clone
	// handles both missing directories and directories left behind by failed clones
	if !pathIsGitRepo(ledgerPath) {
		// reload workspace registry to get clone URL
		if err := s.workspaceRegistry.LoadFromConfig(); err == nil {
			if ledger := s.workspaceRegistry.GetLedger(); ledger != nil {
				// if no clone URL from credentials, try fetching from API
				if ledger.CloneURL == "" {
					s.fetchLedgerURLFromAPI(ctx)
					// reload ledger after API fetch
					ledger = s.workspaceRegistry.GetLedger()
				}

				if ledger != nil && ledger.CloneURL != "" {
					// check if we should retry (respects exponential backoff)
					if !s.workspaceRegistry.ShouldRetryClone(ledger.ID) {
						attempts, nextRetry := s.workspaceRegistry.GetCloneRetryInfo(ledger.ID)
						s.logger.Debug("ledger clone in backoff, skipping",
							"attempts", attempts, "next_retry", nextRetry)
						return nil
					}

					s.logger.Info("ledger not cloned, starting background clone", "path", ledger.Path)
					if progress != nil {
						_ = progress.WriteStage("cloning", "Cloning ledger in background...")
					}
					// clone in background goroutine - don't block sync loop
					if s.addClone() {
						go s.cloneInBackground(s.backgroundCloneContext(), ledger.CloneURL, ledger.Path, "ledger", ledger.ID)
					}
				}
			}
		}
		return nil // can't pull from repo that isn't cloned yet
	}

	// corruption check: move aside for re-clone on next cycle, keeping the
	// local cache (session recordings) where its writers expect it
	if !isValidGitRepo(ledgerPath) {
		backupPath := fmt.Sprintf("%s.bak.%d", ledgerPath, time.Now().Unix())
		s.logger.Warn("ledger repo corrupt, moving aside for re-clone",
			"path", ledgerPath, "backup", backupPath)
		// The re-clone gets a fresh .git, so its queued notes must not stay
		// behind in the backup.
		if err := movePendingMurmursOutOfCheckout(ledgerPath, ledgerPath); err != nil {
			s.logger.Error("failed to keep queued murmurs from the corrupt ledger", "error", err)
			return fmt.Errorf("corrupt ledger at %s: keep queued murmurs: %w", ledgerPath, err)
		}
		if s.ledgerRepairTestHook != nil {
			s.ledgerRepairTestHook()
		}
		if err := s.moveAsideKeepingCache(ledgerPath, backupPath); err != nil {
			s.logger.Error("failed to move corrupt ledger aside", "error", err)
			return fmt.Errorf("corrupt ledger at %s but rename failed: %w", ledgerPath, err)
		}
		// A writer that checked the checkout before the move may have queued
		// a note in it since the first pass; once moved, new notes go to the
		// pending queue on their own.
		if err := movePendingMurmursOutOfCheckout(backupPath, ledgerPath); err != nil {
			s.logger.Error("queued murmurs left in the corrupt ledger backup", "backup", backupPath, "error", err)
		}
		return nil
	}

	// sync backoff — skip if recent sync failures triggered backoff
	if !s.shouldSyncOrBypass("ledger", forceSync) {
		return nil
	}

	// pull-in-progress mutex (ledger-specific: only one ledger pull at a time)
	s.mu.Lock()
	if s.pullInProgress {
		s.mu.Unlock()
		if progress != nil {
			_ = progress.WriteStage("skipped", "Pull already in progress")
		}
		return nil
	}
	s.pullInProgress = true
	s.mu.Unlock()

	startTime := time.Now()

	defer func() {
		s.mu.Lock()
		s.pullInProgress = false
		s.mu.Unlock()
	}()

	if progress != nil {
		_ = progress.WriteStage("fetching", "Fetching from remote...")
	}
	s.logger.Debug("pulling changes")

	// acquire ledger mutex to prevent concurrent git operations with GitHub sync push
	s.ledgerMu.Lock()
	result := func() ManagedRepoPullResult {
		defer s.ledgerMu.Unlock()

		// refresh sparse checkout so the rolling murmur window stays current.
		// Without this, hourly directories computed at clone time go stale and
		// new murmur files pulled from remote are not materialized on disk.
		if refreshSparse {
			if err := ledger.RefreshSparseCheckout(ctx, ledgerPath); err != nil {
				s.logger.Warn("failed to refresh ledger sparse checkout", "error", err)
			}
		}

		// ledger repos don't have a sync.manifest — use the manifest defaults
		// (data/) which cover all idempotent import paths (github, linear, murmurs).
		return s.pullManagedRepo(ctx, ManagedRepoPullOpts{
			ImmutablePaths:     true, // the Ledger: session and plan dirs never move
			NoSymlinks:         true,
			RepoPath:           ledgerPath,
			RepoName:           "ledger",
			ProjectRoot:        s.config.ProjectRoot,
			SyncInterval:       s.config.SyncIntervalRead,
			DetectDivergence:   true,
			ResolveRules:       ledger.DefaultResolveRules,
			EnsureKBMergeAttrs: true,          // shared kb resilience for both ledger + team-context
			LLMResolver:        s.llmResolver, // ox-21cb: tier 3 escalation when configured
			Logger:             s.logger,
		})
	}()

	// handle skip results
	if result.Skipped {
		// lock file skip: report the issue
		if result.Issue != nil && s.issues != nil {
			s.issues.SetIssue(*result.Issue)
		} else if s.issues != nil {
			// clear lock issue if previously set but now resolved
			s.issues.ClearIssue(IssueTypeGitLock, "ledger")
		}

		s.clearDisprovedBySkip("ledger", result.SkipReason)
		if s.issues != nil {
			// a skipped pull still found a cloned ledger; a clone_failed issue
			// from before an out-of-band repair (`ox doctor --fix`) is stale
			s.issues.ClearIssue(IssueTypeCloneFailed, "ledger")
		}

		// remote-unchanged or recently-fetched: update sync timestamps
		if result.SkipReason == skipReasonRemoteUnchanged || result.SkipReason == skipReasonRecentlyFetched {
			s.workspaceRegistry.ClearSyncFailures("ledger")
			if s.issues != nil {
				// ClearSyncFailures just ended the backoff this issue reports.
				s.issues.ClearIssue(IssueTypeSyncBackoff, "ledger")
			}
			s.mu.Lock()
			s.lastSync = time.Now()
			s.mu.Unlock()
			if err := s.workspaceRegistry.UpdateConfigLastSync("ledger"); err != nil {
				s.logger.Warn("failed to update ledger config last sync", "error", err)
			}
			s.recordSyncState(ctx, ledgerPath)
			s.syncLedgerMurmurs(ctx)
		}

		if progress != nil {
			_ = progress.WriteStage("skipped", result.SkipReason)
		}
		return nil
	}

	if progress != nil {
		_ = progress.WriteStage("pulling", "Pulling changes...")
	}

	// handle errors
	if result.Err != nil {
		s.refreshAfterAuthFailure(ctx, result.Err)
		s.recordError("ledger", result.Err.Error())
		s.metrics.RecordPullFailure()
		s.workspaceRegistry.RecordSyncFailure("ledger")
		s.recordSyncStateFailure(ledgerPath)

		if result.Issue != nil {
			if result.Issue.Type == IssueTypeMergeConflict {
				s.metrics.RecordConflict()
			}
			if s.issues != nil {
				issue := *result.Issue
				if issue.Type == IssueTypeSessionConflictWedge {
					escalateSessionConflictSeverity(s.issues, &issue, result.SessionConflictAge)
				}
				s.issues.SetIssue(issue)
			}
		}
		if s.eventBus != nil {
			s.eventBus.Emit(ctx, hooks.Event{
				Name:    hooks.EventSyncFailed,
				Project: s.config.ProjectRoot,
				RepoID:  config.GetRepoID(s.config.ProjectRoot),
				Payload: hooks.SyncFailedPayload("ledger", "pull", result.Err.Error()),
			})
		}
		return fmt.Errorf("ledger %w", result.Err)
	}

	// handle divergence metric
	if result.Diverged {
		s.metrics.RecordDivergence()
	}

	// clear lock issue now that we've pulled successfully
	if s.issues != nil {
		s.issues.ClearIssue(IssueTypeGitLock, "ledger")
	}

	// sync succeeded - clear all failure-related issues
	s.workspaceRegistry.ClearSyncFailures("ledger")
	s.clearErrors("ledger")
	if s.issues != nil {
		// a pulling ledger is cloned: drop a stale clone_failed (it would
		// otherwise keep `ox sync` reporting NOT synced after recovery)
		s.issues.ClearIssue(IssueTypeCloneFailed, "ledger")
		s.issues.ClearIssue(IssueTypeMergeConflict, "ledger")
		s.issues.ClearIssue(IssueTypeSyncBackoff, "ledger")
		s.issues.ClearIssue(IssueTypeDiverged, "ledger")
		s.issues.ClearIssue(IssueTypeSessionConflictWedge, "ledger")
		// bd ox-baz5.3 / COE 2026-09-02: IssueTypeRebaseStuck was raised by a
		// prior failed cycle's recovery ladder and had NO clear path — a
		// ledger that recovered on its own next cycle kept showing `ox
		// status` a confirm-required "stuck in a broken rebase state" error,
		// with instructions (`git rebase --abort`) that did nothing, until
		// the daemon was restarted. A successful pull is proof the clone is
		// not stuck, the same evidence the other issue types above rely on.
		s.issues.ClearIssue(IssueTypeRebaseStuck, "ledger")
		// A pull that reached this point read the index successfully, which
		// is the exact fact IssueTypeRepoIntegrity denies. Without this
		// clear the issue would outlive the repair, the way
		// IssueTypeRebaseStuck did before ox-baz5.3.
		s.issues.ClearIssue(IssueTypeRepoIntegrity, "ledger")
	}

	duration := time.Since(startTime)
	s.recordSync("pull", "ledger", duration, 0)
	s.metrics.RecordPullSuccess(duration)
	s.recordActivity()

	if s.eventBus != nil {
		s.eventBus.Emit(ctx, hooks.Event{
			Name:    hooks.EventSyncCompleted,
			Project: s.config.ProjectRoot,
			RepoID:  config.GetRepoID(s.config.ProjectRoot),
			Payload: hooks.SyncPayload("ledger", "pull", duration),
		})
	}

	s.mu.Lock()
	s.lastSync = time.Now()
	s.mu.Unlock()

	if err := s.workspaceRegistry.UpdateConfigLastSync("ledger"); err != nil {
		s.logger.Warn("failed to update ledger config last sync", "error", err)
	}
	s.recordSyncState(ctx, ledgerPath)

	// notify agent work manager that new ledger content may be available
	if s.agentWorkSignal != nil {
		select {
		case s.agentWorkSignal <- struct{}{}:
		default:
		}
	}

	s.syncLedgerMurmurs(ctx)

	// retract orphaned draft placeholders (crashed sessions), then push any
	// unpushed session-draft commits (both batched by sync cycle). Retraction
	// commits use the session-draft: subject prefix, so the push below carries
	// them. Not gated on whisperRegistry — drafts are unrelated to murmurs, and a
	// repo with whispers disabled still needs its /c/ links to resolve.
	if l := s.workspaceRegistry.GetLedger(); l != nil && l.Path != "" && l.Exists {
		s.retractOrphanedDrafts(ctx, l.Path)
		s.pushSessionDraftCommits(ctx, l.Path)
	}

	if progress != nil {
		_ = progress.WriteStage("complete", "Pull complete")
	}
	s.logger.Debug("pull complete", "duration", duration)
	return nil
}

// syncLedgerMurmurs runs after a successful pull or when the checkout is
// already current. Local murmurs can be queued while GC holds the checkout,
// and publishing them does not require a new remote commit.
func (s *SyncScheduler) syncLedgerMurmurs(ctx context.Context) {
	s.drainMurmurOutbox(ctx)

	l := s.workspaceRegistry.GetLedger()
	if l == nil || l.Path == "" {
		return
	}
	if s.murmurRelay != nil {
		s.murmurRelay.RelayFromPath(l.Path, "ledger")
	}
	if s.whisperRegistry != nil && l.Exists {
		s.pushMurmurCommits(ctx, l.Path)
	}
}

// drainMurmurOutbox writes and commits queued murmurs. Entries older than the
// murmur window are dropped rather than resurfaced. A commit failure leaves
// the queued file in place for the next cycle.
//
// Each workspace in the registry is its own allow-list entry, so the registry
// path (not the file's stored TargetDir) is used as the trusted commit target.
func (s *SyncScheduler) drainMurmurOutbox(ctx context.Context) {
	if s.workspaceRegistry == nil {
		return
	}
	s.murmurDrainMu.Lock()
	defer s.murmurDrainMu.Unlock()
	cutoff := time.Now().UTC().Add(-time.Duration(ledger.MaxMurmurWindowHours) * time.Hour)
	for _, ws := range s.workspaceRegistry.GetAllWorkspaces() {
		// Notes for a checkout that is not cloned yet wait in the pending
		// queue. Committing now would create the path the clone needs.
		if ws.Path == "" || !gitutil.IsGitRepo(ws.Path) {
			continue
		}
		// A queue that cannot be read must not hold back the readable ones.
		entries, err := ReadOutboxMurmurs(ws.Path)
		if err != nil {
			s.logger.Warn("murmur outbox partly unreadable", "path", ws.Path, "error", err)
		}
		for _, e := range entries {
			// trust the registry path, not the file's stored TargetDir
			payload := e.payload
			payload.TargetDir = ws.Path

			// defensive traversal check on the stored RelPath
			if err := validateMurmurRelPath(payload.TargetDir, payload.RelPath); err != nil {
				s.logger.Warn("dropping malformed queued murmur", "path", e.path, "error", err)
				_ = RemoveOutboxMurmur(e.path)
				continue
			}

			mf, err := decodeMurmurPayload(payload)
			if err != nil {
				s.logger.Warn("dropping malformed queued murmur", "path", e.path, "error", err)
				_ = RemoveOutboxMurmur(e.path)
				continue
			}

			// drop stale murmurs (older than the 24h window) so old WIP never resurfaces
			if mf.Timestamp.Before(cutoff) {
				s.logger.Debug("dropping stale queued murmur", "path", e.path, "ts", mf.Timestamp)
				_ = RemoveOutboxMurmur(e.path)
				continue
			}

			commit := func() error { return writeAndCommitMurmur(ctx, ws.Path, payload, e.path) }
			var commitErr error
			if ws.Type == WorkspaceTypeTeamContext {
				var acquired bool
				acquired, commitErr = gitutil.TryWithPreCloneLock(ws.Path, commit)
				if !acquired && commitErr == nil {
					continue // leave the outbox entry until the checkout is available
				}
			} else {
				commitErr = commit()
			}
			if errors.Is(commitErr, errMurmurDequeued) {
				s.logger.Debug("skipping deleted queued murmur", "path", e.path)
				continue
			}
			if commitErr != nil {
				s.logger.Warn("queued murmur commit failed (will retry)", "path", e.path, "error", commitErr)
				continue // leave for next cycle
			}
			s.logger.Debug("drained queued murmur", "path", e.path, "rel_path", payload.RelPath)
			_ = RemoveOutboxMurmur(e.path)
		}
	}
}

// pushMurmurCommits pushes any local murmur commits to the ledger remote.
// Called during the ledger sync cycle for natural batching (~60s).
// Non-fatal: failures are logged but don't block the sync cycle.
// murmurCommitPrefix is the commit-subject marker for every daemon-written
// murmur commit (see daemon.go's "murmur: %s" / "murmur: delete %s"). The daemon
// uses it to decide whether an unpushed branch consists exclusively of murmur
// commits before batching a push.
const murmurCommitPrefix = "murmur: "

// shouldPushMurmurs decides whether an unpushed commit set is safe for the daemon
// to batch-push, given the newline-separated commit subjects. Mirrors
// shouldPushSessionDrafts and enforces the same rule daemon-git.md mandates for
// every daemon push: `git push` moves the WHOLE branch, and this path runs
// neither pushLedger's pre-push secret gate nor its LFS reconcile. So pushing
// when any non-murmur commit is unpushed could ship a commit the CLI deliberately
// refused (a secret-gate rejection) or a pointer whose LFS blob is not yet
// uploaded — the GH #810 wedge, but smuggled via the murmur path. Only push when
// every unpushed commit is a murmur; otherwise defer entirely to the CLI, which
// has the full gate stack.
//
// Returns (blockingSubject, false) when a non-murmur commit is present so the
// caller can log which one blocked; ("", false) when there is nothing to push.
func shouldPushMurmurs(logOutput string) (blockingSubject string, ok bool) {
	trimmed := strings.TrimSpace(logOutput)
	if trimmed == "" {
		return "", false
	}
	sawMurmur := false
	for _, subject := range strings.Split(trimmed, "\n") {
		subject = strings.TrimSpace(subject)
		if subject == "" {
			continue
		}
		if !strings.HasPrefix(subject, murmurCommitPrefix) {
			return subject, false
		}
		sawMurmur = true
	}
	return "", sawMurmur
}

// reportLedgerPushWedge mirrors the push circuit breaker into the issue
// tracker, so a ledger whose pushes are suspended shows up in `ox status` and
// the prime warning instead of only in the daemon log. While wedged, every
// commit stays local: the coworker's sessions are not reaching the team.
func (s *SyncScheduler) reportLedgerPushWedge(ledgerPath string) {
	if s.issues == nil {
		return
	}
	until, wedged := gitutil.PushWedgedUntil(ledgerPath)
	if !wedged {
		s.issues.ClearIssue(IssueTypeLedgerPushWedged, "ledger")
		return
	}
	s.issues.SetIssue(DaemonIssue{
		Type:     IssueTypeLedgerPushWedged,
		Severity: SeverityWarning,
		Repo:     "ledger",
		Summary:  ledgerPushWedgedSummary(until),
	})
}

// ledgerPushDoctorFix repairs a Ledger whose unpushed commits hold hydrated session
// content where LFS pointers belong (#1174), the most common cause of a wedge.
const ledgerPushDoctorFix = "ox doctor --fix-slug=session-pointer-restore"

func ledgerPushWedgedSummary(until time.Time) string {
	return fmt.Sprintf("Ledger push blocked: LFS objects are missing and the automatic repair could not restore them; work is saved locally, retrying at %s. If sessions were hydrated into the Ledger, run `%s`", until.Format(time.Kitchen), ledgerPushDoctorFix)
}

func (s *SyncScheduler) pushMurmurCommits(ctx context.Context, ledgerPath string) {
	ctx, span := perf.Start(ctx, "daemon:push_murmurs")
	defer span.End()

	// the murmur commits are already local; a wedged ledger only means they ride
	// out with the next push that gets through
	if until, wedged := gitutil.PushWedgedUntil(ledgerPath); wedged {
		s.logger.Debug("skipping murmur push: ledger push wedged", "path", ledgerPath, "until", until)
		return
	}

	// Subjects of every unpushed commit, one per line. Detection is by subject,
	// NOT a data/murmurs/ pathspec: a pathspec finds murmur commits but is blind
	// to a NON-murmur commit sitting unpushed underneath them, which the
	// whole-branch push would carry along without any gate. shouldPushMurmurs
	// refuses in that case.
	out, err := s.git.RunGit(ctx, ledgerPath, "log", "--format=%s", "@{upstream}..HEAD")
	if err != nil || strings.TrimSpace(out) == "" {
		return
	}

	if blocker, ok := shouldPushMurmurs(out); !ok {
		if blocker != "" {
			s.logger.Debug("skipping murmur push: a non-murmur commit is unpushed",
				"path", ledgerPath, "blocking_subject", blocker)
		}
		return
	}

	s.logger.Debug("pushing unpushed murmur commits", "path", ledgerPath)

	s.ledgerMu.Lock()
	defer s.ledgerMu.Unlock()

	ep := s.workspaceRegistry.GetEndpoint()
	if err := gitutil.PushWithRetry(ctx, ledgerPath, gitutil.PushOpts{
		ImmutablePaths:      true, // the Ledger never renames paths
		AutoResolvePrefixes: ledger.AutoResolvePrefixes,
		Logger:              s.logger,
		SuspendWhenWedged:   true,
		PrePush: func(repoPath string) error {
			if ep != "" {
				return gitserver.RefreshRemoteCredentials(repoPath, ep)
			}
			return nil
		},
	}); err != nil {
		if errors.Is(err, gitutil.ErrPushWedged) {
			s.logger.Debug("murmur push skipped: ledger push wedged", "error", err)
			return
		}
		s.logger.Warn("murmur push failed (non-fatal)", "error", err)
	}
}

// pushSessionDraftCommits pushes local session-draft commits to the ledger
// remote, batched onto the sync cycle (~60s) exactly like pushMurmurCommits.
//
// Why the daemon and not the CLI: the draft commit is made by a Stop hook, on a
// turn boundary. pushLedger is a pre-push secret scan plus a credential refresh
// plus an LFS reconcile plus a three-attempt pull-rebase loop — seconds of
// latency the user would feel on every publish. Deferring the push here keeps
// the hook at a local `git commit` (tens of milliseconds) while still getting
// the placeholder to the server, which is the entire point of drafts. The CLI
// still owns the write; only the push is batched.
//
// Detection is by commit SUBJECT, deliberately NOT by a pathspec on sessions/.
// A pathspec would also match session FINALIZE commits, and pushing one of
// those before the CLI has uploaded its LFS blobs is rejected by the ledger's
// pre-receive hook ("LFS objects are missing"). The CLI owns that ordering.
//
// # Why this refuses to push when ANY non-draft commit is unpushed
//
// `git push` moves the whole branch, so a draft commit sitting on top of an
// unpushed CLI commit would carry that commit along. The CLI's pushLedger runs
// a pre-push secret gate and an LFS reconcile before every push; this path runs
// neither. Pushing here would therefore ship a commit the CLI may have
// deliberately REFUSED to push — including one the secret scanner rejected for
// containing a credential — and would ship a finalize commit before its LFS
// blobs are uploaded, which the ledger's pre-receive hook rejects anyway.
//
// So the rule is: push only when every unpushed commit is a draft commit.
// Otherwise leave it entirely to the CLI, which has the full gate stack. This
// is strictly narrower than the murmur equivalent, deliberately — drafts fire
// far more often, and this path is not gated on any feature registry.
// sessionDraftCommitPrefix is the commit-subject marker the CLI writes for
// every draft-placeholder commit (publish, refresh, supersede, retract,
// discard). The daemon uses it to decide whether an unpushed branch consists
// exclusively of draft commits.
const sessionDraftCommitPrefix = "session-draft: "

// shouldPushSessionDrafts decides whether an unpushed commit set is safe for
// the daemon to push, given the newline-separated commit subjects.
//
// Extracted as a pure function on purpose. This is the single security
// property of the draft-push path — it is what stands between the daemon and
// pushing a commit the CLI's pre-push secret gate refused — and the push itself
// goes through gitutil.PushWithRetry, which is not injectable. Left inline, a
// test could only observe "one git call happened" either way, which
// distinguishes nothing.
//
// Returns (blockingSubject, false) when a non-draft commit is present, so the
// caller can say WHICH commit blocked it; ("", false) when there is nothing to
// push at all.
func shouldPushSessionDrafts(logOutput string) (blockingSubject string, ok bool) {
	trimmed := strings.TrimSpace(logOutput)
	if trimmed == "" {
		return "", false
	}
	sawDraft := false
	for _, subject := range strings.Split(trimmed, "\n") {
		subject = strings.TrimSpace(subject)
		if subject == "" {
			continue
		}
		if !strings.HasPrefix(subject, sessionDraftCommitPrefix) {
			return subject, false
		}
		sawDraft = true
	}
	return "", sawDraft
}

// retractOrphanedDrafts git-removes committed draft placeholders whose recording
// is gone, so a crashed session's "in progress" /c/ page stops resolving and the
// phantom row leaves `ox session list`. Runs on the sync cycle just before
// pushSessionDraftCommits, which carries the resulting `session-draft: retract`
// commits to the remote.
//
// Why the daemon and not only `ox doctor --fix`: a draft is invisible to every
// other reclaimer, and a crashed agent never reaches the clean-stop/abort paths
// that would retract it. Without an automatic sweep the ledger accumulates
// orphaned drafts until a human happens to run doctor. `checkSessionDraftOrphan`
// remains the on-demand equivalent; both share session.FindOrphanedDrafts so
// "orphaned" means exactly the same thing in both.
//
// Safety: only session.OrphanedDraftAge-stale drafts with no local recording are
// touched (the updated_at heartbeat is committed to the shared ledger, so a
// session live on another machine is never reaped). The mid-rebase guard is
// load-bearing — an unguarded git rm/commit during a conflicted rebase marks the
// conflict resolved and consumes the replay step, silently destroying whatever
// was being replayed (see .claude/rules/cache-only-design.md).
func (s *SyncScheduler) retractOrphanedDrafts(ctx context.Context, ledgerPath string) {
	if gitutil.IsRebaseInProgress(ledgerPath) {
		return
	}

	cacheDirs := s.draftCacheDirs(ledgerPath)
	ownerID, knownOwner := identity.LocalAttributionUserID(endpoint.GetForProject(s.config.ProjectRoot))
	if !knownOwner {
		ownerID = ""
	}
	orphans, err := session.FindOrphanedDrafts(ledgerPath, cacheDirs, ownerID)
	if err != nil || len(orphans) == 0 {
		return
	}

	s.ledgerMu.Lock()
	defer s.ledgerMu.Unlock()

	var removed int
	lockErr := gitutil.WithRepoLock(ctx, ledgerPath, func() error {
		if s.retractLockedTestHook != nil {
			s.retractLockedTestHook()
		}
		// Re-check after taking both locks: ledgerMu coordinates this daemon,
		// while the repo lock excludes CLI pulls and commits in other processes.
		if gitutil.IsRebaseInProgress(ledgerPath) {
			return nil
		}
		// The optimistic scan above avoids taking both locks when there is no
		// work. Repeat the full orphan predicate now: a peer may have pulled a
		// fresh cross-machine heartbeat while this reaper waited for the lock.
		// Rechecking only local cache data would still delete that live draft.
		currentOrphans, err := session.FindOrphanedDrafts(ledgerPath, cacheDirs, ownerID)
		if err != nil {
			return fmt.Errorf("revalidate orphaned drafts: %w", err)
		}

		for _, name := range currentOrphans {
			if err := session.ValidateDraftSessionName(name); err != nil {
				continue
			}
			// Revalidate under the lock. SaveRecordingState writes .recording.json /
			// raw.jsonl WITHOUT ledgerMu, so a recording could have appeared for this
			// name between detection and here. Never git-rm a draft that now has
			// local recording data — recovering it is upload-retry's job.
			if session.DraftHasLocalSessionData(cacheDirs, name) {
				continue
			}
			rel := filepath.ToSlash(filepath.Join("sessions", name))
			pathspec := ":(literal)" + rel

			// Only retract drafts that are ALREADY on the remote. If a draft's publish
			// commit is still local/unpushed, stacking a retraction on top of it would
			// make pushSessionDraftCommits ship BOTH — manufacturing a publish the
			// daemon never should. An unpushed draft belongs to the publish flow, not
			// this reaper. Unknown/unresolvable upstream fails safe to skip.
			if !s.draftPublishedOnRemote(ctx, ledgerPath, rel) {
				continue
			}

			if _, err := s.git.RunGit(ctx, ledgerPath, "rm", "-r", "--force", "--ignore-unmatch", "--", pathspec); err != nil {
				s.logger.Warn("retract orphaned draft: git rm failed", "session", name, "error", err)
				continue
			}
			// Remove any untracked leftovers git rm --ignore-unmatch left behind. If
			// that fails, do NOT commit a partial retraction — restore and retry next
			// scan, otherwise the remote loses meta.json while leftover files linger
			// locally and no future scan rediscovers them.
			if err := os.RemoveAll(filepath.Join(ledgerPath, "sessions", name)); err != nil {
				s.restoreDraftForRetry(ctx, ledgerPath, rel, name, fmt.Errorf("remove leftovers: %w", err))
				continue
			}

			// A published draft's meta.json is tracked, so git rm must have staged a
			// deletion. If the diff errors or shows nothing staged, we cannot safely
			// commit — restore the index + worktree from HEAD so a dangling staged
			// deletion can't be swept into an unrelated commit, and the next scan
			// rediscovers the orphan to retry.
			staged, diffErr := s.git.RunGit(ctx, ledgerPath, "diff", "--cached", "--name-only", "--", pathspec)
			if diffErr != nil || strings.TrimSpace(staged) == "" {
				s.restoreDraftForRetry(ctx, ledgerPath, rel, name, diffErr)
				continue
			}
			committed, err := gitutil.CommitLedgerSnapshot(ctx, ledgerPath, sessionDraftCommitPrefix+"retract "+name, pathspec)
			if err != nil {
				// Commit failed: the deletion is staged and the dir is gone, which
				// would orphan the candidate. Restore so the next scan retries.
				s.restoreDraftForRetry(ctx, ledgerPath, rel, name, err)
				continue
			}
			if !committed {
				// The staged deletion diff was non-empty above, so a scoped tree
				// equal to HEAD here means nothing actually changed — restore
				// rather than leave a dangling staged deletion for a later,
				// unrelated commit to sweep up.
				s.restoreDraftForRetry(ctx, ledgerPath, rel, name, fmt.Errorf("retraction produced no change"))
				continue
			}
			removed++
		}
		return nil
	})
	if lockErr != nil {
		message := "retract orphaned drafts failed"
		if gitutil.IsRepoLockBusy(lockErr) {
			message = "retract orphaned drafts: ledger busy"
		}
		s.logger.Warn(message, "path", ledgerPath, "error", lockErr)
		return
	}
	if removed > 0 {
		s.logger.Info("retracted orphaned session drafts", "path", ledgerPath, "count", removed)
	}
}

// draftPublishedOnRemote reports whether the draft at rel exists in the ledger's
// upstream tree — i.e. it has actually been published to the remote. Fails safe
// to false (skip retraction) when the upstream cannot be resolved, so the daemon
// never stacks a retraction on a draft the remote has not seen.
func (s *SyncScheduler) draftPublishedOnRemote(ctx context.Context, ledgerPath, rel string) bool {
	_, err := s.git.RunGit(ctx, ledgerPath, "cat-file", "-e", "@{upstream}:"+rel+"/meta.json")
	return err == nil
}

// restoreDraftForRetry undoes a partial retraction — unstages the deletion and
// restores the draft dir from HEAD — so a failed retract leaves no dangling
// staged deletion (which an unrelated commit could sweep under the wrong
// message) and the next scan can rediscover the orphan and retry it.
func (s *SyncScheduler) restoreDraftForRetry(ctx context.Context, ledgerPath, rel, name string, cause error) {
	s.logger.Warn("retract orphaned draft: restoring after failed retraction", "session", name, "error", cause)
	// Not the caller's ctx: when it is what failed the retraction, a restore on
	// it fails too and leaves the deletion staged for the next autostash (#1648).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	pathspec := ":(literal)" + rel
	if _, err := s.git.RunGit(ctx, ledgerPath, "reset", "-q", "--", pathspec); err != nil {
		s.logger.Warn("retract orphaned draft: reset failed", "session", name, "error", err)
	}
	if _, err := s.git.RunGit(ctx, ledgerPath, "checkout", "-q", "HEAD", "--", pathspec); err != nil {
		s.logger.Warn("retract orphaned draft: checkout restore failed", "session", name, "error", err)
	}
}

// draftCacheDirs returns the local cache session directories a draft's recording
// could live in, for the orphan detector to consult.
func (s *SyncScheduler) draftCacheDirs(ledgerPath string) []string {
	dirs := []string{filepath.Join(ledgerPath, ".sageox", "cache", "sessions")}
	// Resolve the repo ID the way the CLI does — from the configured project —
	// so the XDG cache paths match where StartRecording actually wrote. A custom
	// ledger path whose basename differs from the repo ID would otherwise miss a
	// live recording and let a recoverable draft be retracted.
	repoID := config.GetRepoID(s.config.ProjectRoot)
	if repoID == "" {
		repoID = filepath.Base(ledgerPath) // fallback: ledger dirs are named by repo id
	}
	if repoID != "" && repoID != "." {
		dirs = append(dirs, filepath.Join(paths.SessionCacheDir(repoID), "sessions"))
		for _, altDir := range paths.AlternateSessionCacheDirs(repoID) {
			dirs = append(dirs, filepath.Join(altDir, "sessions"))
		}
	}
	return dirs
}

func (s *SyncScheduler) pushSessionDraftCommits(ctx context.Context, ledgerPath string) {
	ctx, span := perf.Start(ctx, "daemon:push_session_drafts")
	defer span.End()

	// the draft commits are already local; see pushMurmurCommits
	if until, wedged := gitutil.PushWedgedUntil(ledgerPath); wedged {
		s.logger.Debug("skipping session-draft push: ledger push wedged", "path", ledgerPath, "until", until)
		return
	}

	// Subjects of every unpushed commit, one per line.
	out, err := s.git.RunGit(ctx, ledgerPath, "log", "--format=%s", "@{upstream}..HEAD")
	if err != nil || strings.TrimSpace(out) == "" {
		return
	}

	if blocker, ok := shouldPushSessionDrafts(out); !ok {
		if blocker != "" {
			s.logger.Debug("skipping session-draft push: a non-draft commit is unpushed",
				"path", ledgerPath, "blocking_subject", blocker)
		}
		return
	}

	s.logger.Debug("pushing unpushed session-draft commits", "path", ledgerPath)

	s.ledgerMu.Lock()
	defer s.ledgerMu.Unlock()

	ep := s.workspaceRegistry.GetEndpoint()
	if err := gitutil.PushWithRetry(ctx, ledgerPath, gitutil.PushOpts{
		ImmutablePaths:      true, // the Ledger never renames paths
		AutoResolvePrefixes: ledger.AutoResolvePrefixes,
		Logger:              s.logger,
		SuspendWhenWedged:   true,
		PrePush: func(repoPath string) error {
			if ep != "" {
				return gitserver.RefreshRemoteCredentials(repoPath, ep)
			}
			return nil
		},
	}); err != nil {
		if errors.Is(err, gitutil.ErrPushWedged) {
			s.logger.Debug("session-draft push skipped: ledger push wedged", "error", err)
			return
		}
		s.logger.Warn("session-draft push failed (non-fatal)", "error", err)
	}
}

// detectDivergedBranches checks if local and remote have both progressed independently.
func (s *SyncScheduler) detectDivergedBranches(ctx context.Context) bool {
	return detectDivergedBranchesAt(ctx, s.config.LedgerPath)
}

// syncAll performs a full sync (pull-only — CLI handles push via LFS pipeline).
func (s *SyncScheduler) syncAll(ctx context.Context) {
	s.pullChanges(ctx)
}

// syncFromWatcher handles watcher-triggered sync without sparse-checkout refresh.
// The file watcher fires on .sageox/cache/ writes (codedb indexing), and running
// ConfigureSparseCheckout on that path creates a feedback loop that can wipe the
// cache mid-index. The watcher only needs to pull remote changes, not reconfigure
// the sparse-checkout cone.
func (s *SyncScheduler) syncFromWatcher(ctx context.Context) {
	s.triggerMissingClones(ctx)
	pullCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_ = s.doPull(pullCtx, nil, false, false)
	// watcher events may indicate branch switch or commit — check for new commits
	s.checkCodeDBFreshness(ctx)
}

// triggerLedgerIndexRebuild checks if the ledger has changed since the last
// ledger index build and fires a background rebuild if so.
// Runs on its own tick (LedgerCheckInterval), independent of ledger pull cadence.
//
// A full rebuild walks every ledger commit (minutes to tens of minutes on large
// ledgers), so rebuilds are single-flight and rate limited: a trigger that arrives
// while a build is running, or inside the LedgerIndexMinInterval cooldown after
// one finished, is coalesced. The fingerprint is recomputed on every tick, so the
// next eligible tick always builds against the latest HEAD (latest wins).
func (s *SyncScheduler) triggerLedgerIndexRebuild(ctx context.Context) {
	if s.codedb == nil {
		return
	}
	ledger := s.workspaceRegistry.GetLedger()
	if ledger == nil || ledger.Path == "" || !ledger.Exists {
		return
	}

	fingerprint := s.contentSourceFingerprint(ctx, ledger.Path)

	s.mu.Lock()
	if fingerprint == "" || fingerprint == s.lastLedgerSha {
		s.mu.Unlock()
		return
	}
	oldFingerprint := s.lastLedgerSha
	if s.ledgerBuildRunning {
		s.mu.Unlock()
		s.logger.Info("codedb ledger index rebuild coalesced", "reason", "build_in_progress", "new_fingerprint", fingerprint)
		return
	}
	if wait := time.Until(s.ledgerRetryNotBefore); wait > 0 {
		s.mu.Unlock()
		s.logger.Info("codedb ledger index rebuild deferred", "reason", "retry_delay", "retry_after", wait.Round(time.Second), "new_fingerprint", fingerprint)
		return
	}
	minInterval := s.config.LedgerIndexMinInterval
	if sinceDone := time.Since(s.lastLedgerBuildDone); !s.lastLedgerBuildDone.IsZero() && sinceDone < minInterval {
		s.mu.Unlock()
		s.logger.Info("codedb ledger index rebuild deferred", "reason", "cooldown", "retry_after", (minInterval - sinceDone).Round(time.Second), "new_fingerprint", fingerprint)
		return
	}
	// yield to the pull: a pull/rebase or gc swap on the ledger replaces pack files,
	// which is what kills a long walk. Pulls are the daemon's primary job, so the
	// build waits (no cooldown charged) and the next tick re-checks.
	if reason := s.ledgerMutationInFlight(); reason != "" {
		s.mu.Unlock()
		s.logger.Info("codedb ledger index rebuild deferred", "reason", reason, "new_fingerprint", fingerprint)
		return
	}
	s.ledgerBuildRunning = true
	s.mu.Unlock()

	s.logger.Info("codedb ledger index rebuild triggered", "old_fingerprint", oldFingerprint, "new_fingerprint", fingerprint)
	go func(fp, ledgerPath string) {
		err := s.codedb.BuildLedgerIndex(ctx, ledgerPath)
		s.finishLedgerBuild(fp, err)
	}(fingerprint, ledger.Path)
}

// ledgerMutationInFlight reports why the ledger's objects may be replaced right
// now ("pull_in_progress", "gc_in_progress", "ledger_busy"), or "" when idle.
// Caller must hold s.mu. The ledgerMu probe is released immediately: it only
// detects a pull/push/gc swap that is mid-flight, it does not serialize the build.
func (s *SyncScheduler) ledgerMutationInFlight() string {
	if s.pullInProgress {
		return "pull_in_progress"
	}
	if atomic.LoadInt32(&s.gcInProgress) != 0 {
		return "gc_in_progress"
	}
	if !s.ledgerMu.TryLock() {
		return "ledger_busy"
	}
	s.ledgerMu.Unlock()
	return ""
}

// finishLedgerBuild records a build outcome. Success and real failures advance the
// fingerprint and start the cooldown together (a failed build still starts it so
// errors cannot turn into a retry storm). A build that yielded, or that failed
// because the repository changed under it, leaves both untouched so the next
// eligible tick retries against the latest HEAD; repository-changed retries are
// delayed and capped per hour, after which the full cooldown applies.
func (s *SyncScheduler) finishLedgerBuild(fingerprint string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ledgerBuildRunning = false

	now := time.Now()
	switch {
	case errors.Is(err, ErrLedgerBuildYielded):
		s.logger.Info("codedb ledger index rebuild deferred", "reason", "worktree_index_running", "new_fingerprint", fingerprint)
		return
	case errors.Is(err, ErrLedgerRepoChanged):
		recent := make([]time.Time, 0, len(s.ledgerRetryTimes)+1)
		for _, at := range s.ledgerRetryTimes {
			if now.Sub(at) < time.Hour {
				recent = append(recent, at)
			}
		}
		if len(recent) < s.config.LedgerIndexMaxRetriesPerHour {
			s.ledgerRetryTimes = append(recent, now)
			s.ledgerRetryNotBefore = now.Add(s.config.LedgerIndexRetryDelay)
			s.logger.Info("codedb ledger index rebuild will retry", "reason", "repository_changed", "retry_after", s.config.LedgerIndexRetryDelay, "attempts_last_hour", len(s.ledgerRetryTimes))
			return
		}
		s.ledgerRetryTimes = recent
		s.logger.Warn("codedb ledger index retry budget exhausted", "attempts_last_hour", len(recent), "cooldown", s.config.LedgerIndexMinInterval)
	}
	s.lastLedgerSha = fingerprint
	s.lastLedgerBuildDone = now
}

// contentSourceFingerprint returns the HEAD sha of the ledger, the only content
// source BuildLedgerIndex indexes (it runs IndexLocalRepo on the ledger path alone).
// Team context repos are deliberately excluded: they are not indexed here, so their
// commits must not force a full rebuild.
func (s *SyncScheduler) contentSourceFingerprint(ctx context.Context, ledgerPath string) string {
	out, err := exec.CommandContext(ctx, "git", "-C", ledgerPath, "rev-parse", "HEAD").Output()
	if err != nil {
		s.logger.Debug("codedb ledger: failed to get ledger HEAD", "error", err)
		return ""
	}
	return "ledger=" + strings.TrimSpace(string(out))
}

// Sync performs an immediate full sync. Used for manual requests via IPC.
func (s *SyncScheduler) Sync() error {
	return s.SyncWithProgress(nil)
}

// SyncWithProgress performs a full sync with progress updates.
// If progress is nil, no progress updates are sent.
// Returns an error if the ledger sync fails (surfaced to CLI via IPC).
func (s *SyncScheduler) SyncWithProgress(progress *ProgressWriter) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	return s.doSyncAll(ctx, progress)
}

// doSyncAll performs pull with optional progress updates.
// Returns an error if the pull fails.
func (s *SyncScheduler) doSyncAll(ctx context.Context, progress *ProgressWriter) error {
	// refresh credentials if expired or near expiry
	s.refreshCredentialsIfNeeded(ctx)

	return s.doPull(ctx, progress, true, true)
}

// isValidRepoPath validates that a repo path is safe to use.
// Rejects paths with traversal attempts or outside expected directories.
// Resolves symlinks to prevent symlink-based path traversal attacks.
// Returns true if the path is safe, false otherwise.
func isValidRepoPath(path string) bool {
	// reject empty paths
	if path == "" {
		return false
	}

	// reject paths containing traversal sequences before any resolution
	if strings.Contains(path, "..") {
		return false
	}

	// clean the path to resolve any . components
	cleaned := filepath.Clean(path)

	// must be absolute path
	if !filepath.IsAbs(cleaned) {
		return false
	}

	// resolve symlinks in the path to get the real path
	// this prevents symlink-based path traversal attacks
	// (e.g., /allowed/dir/symlink -> /etc/passwd)
	//
	// we use filepath.EvalSymlinks on the parent directory if the path doesn't exist yet,
	// since the target may not exist during clone operations
	realPath := cleaned
	if info, err := os.Lstat(cleaned); err == nil {
		// path exists, resolve it fully
		if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
			realPath = resolved
		}
		// if path is a symlink and we couldn't resolve it, reject
		if info.Mode()&os.ModeSymlink != 0 && realPath == cleaned {
			return false
		}
	} else if os.IsNotExist(err) {
		// path doesn't exist yet (clone target) - resolve the parent directory
		parentDir := filepath.Dir(cleaned)
		if resolved, err := filepath.EvalSymlinks(parentDir); err == nil {
			realPath = filepath.Join(resolved, filepath.Base(cleaned))
		}
	}

	// get expected base directories
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return false
	}

	// resolve home directory symlinks for consistent comparison
	if resolvedHome, err := filepath.EvalSymlinks(homeDir); err == nil {
		homeDir = resolvedHome
	}

	tmpDir := os.TempDir()
	// resolve and clean tmpDir to normalize (e.g., /var/folders/... on macOS)
	if resolvedTmp, err := filepath.EvalSymlinks(tmpDir); err == nil {
		tmpDir = resolvedTmp
	}
	cleanedTmpDir := filepath.Clean(tmpDir)

	// allow paths under home directory or temp directory (for tests)
	if strings.HasPrefix(realPath, homeDir+string(filepath.Separator)) || realPath == homeDir {
		return true
	}
	if strings.HasPrefix(realPath, cleanedTmpDir+string(filepath.Separator)) || realPath == cleanedTmpDir {
		return true
	}

	// on macOS, /var is symlinked to /private/var, so check both variants
	// this handles cases where resolution might give us either form
	if strings.HasPrefix(realPath, "/private"+cleanedTmpDir+string(filepath.Separator)) {
		return true
	}
	if after, found := strings.CutPrefix(cleanedTmpDir, "/private"); found {
		if strings.HasPrefix(realPath, after+string(filepath.Separator)) {
			return true
		}
	}

	// allow /tmp and /private/tmp (system-wide temp, distinct from os.TempDir() per-user temp)
	// useful for testing and development workflows
	if strings.HasPrefix(realPath, "/tmp"+string(filepath.Separator)) {
		return true
	}
	if strings.HasPrefix(realPath, "/private/tmp"+string(filepath.Separator)) {
		return true
	}

	return false
}

// moveAsideKeepingCache sets a broken checkout aside for a re-clone without
// taking its .sageox/cache along (gitserver.MoveAsideKeepingCache) and says
// what it kept, so the log shows the session recordings never left.
func (s *SyncScheduler) moveAsideKeepingCache(path, backup string) error {
	kept, err := gitserver.MoveAsideKeepingCache(path, backup)
	if err != nil {
		return err
	}
	if kept != "" {
		entries, _ := os.ReadDir(filepath.Join(kept, "sessions"))
		s.logger.Info("checkout: kept the local cache in place while moving the checkout aside",
			"path", path, "cache", kept, "session_folders", len(entries), "backup", backup)
	}
	return nil
}

// checkoutComplete reports whether payload's repo is already cloned: it has a
// .git, and a team context also has the .sageox/ its two-phase clone
// materializes last.
func checkoutComplete(payload CheckoutPayload) bool {
	if _, err := os.Stat(filepath.Join(payload.RepoPath, ".git")); err != nil {
		return false
	}
	if payload.RepoType != "team-context" {
		return true
	}
	_, err := os.Stat(filepath.Join(payload.RepoPath, ".sageox"))
	return err == nil
}

// Checkout clones a repository if it doesn't exist.
// Sends progress updates via ProgressWriter during long operations.
// Uses cloneSem to bound concurrent clone operations (blocks until a slot is available).
// Returns InProgress, at once, when another clone of the same path holds its
// pre-clone lock.
// After successful clone of ledger/team-context repos, creates AGENTS.md.
// Checkout clones a repository to the specified path.
//
// ┌─────────────────────────────────────────────────────────────────────────────┐
// │ DAEMON IPC HANDLER: checkout                                                │
// │ Classification: CRITICAL PATH WITH FALLBACK                                 │
// │ (see docs/specs/ipc-architecture.md)                                     │
// │                                                                             │
// │ Clone is CRITICAL for product functionality - without it, SageOx cannot     │
// │ be initialized at all. However, IPC to this handler is NOT strictly         │
// │ required because the CLI has a FALLBACK:                                    │
// │                                                                             │
// │   cmd/ox/doctor_git_repos.go:cloneViaDaemon()                              │
// │   → Falls back to gitserver.CloneFromURLWithEndpoint() when daemon unavailable │
// │                                                                             │
// │ This handler is PREFERRED over direct clone because it provides:            │
// │ - Centralized credential handling                                           │
// │ - Progress streaming to CLI                                                 │
// │ - Consistent locking for concurrent operations                              │
// │ - AGENTS.md creation after clone                                            │
// │ - Workspace registry cache invalidation                                     │
// └─────────────────────────────────────────────────────────────────────────────┘
func (s *SyncScheduler) Checkout(payload CheckoutPayload, progress *ProgressWriter) (*CheckoutResult, error) {
	// a running checkout is pending work for the inactivity exit (clonesInFlight):
	// IPC traffic counts as activity only when a message arrives, not while a
	// long clone it asked for is still downloading
	s.checkouts.Add(1)
	defer s.checkouts.Add(-1)

	// validate path before any operations to prevent path traversal attacks
	if !isValidRepoPath(payload.RepoPath) {
		return nil, ErrInvalidRepoPath
	}

	result := &CheckoutResult{Path: payload.RepoPath}

	// ensure parent directory exists first (needed for both clone and backup rename)
	parentDir := filepath.Dir(payload.RepoPath)
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return nil, fmt.Errorf("create parent directory: %w", err)
	}

	// a finished clone needs no lock to recognize
	if checkoutComplete(payload) {
		s.logger.Debug("checkout: repo already exists", "path", payload.RepoPath)
		result.AlreadyExists = true
		return result, nil
	}

	// ox-baz5.6: everything from here through a completed clone runs under a
	// lock keyed on payload.RepoPath. Two Checkout() calls racing for the
	// same target (a background clone retry, GC self-heal, and a codedb
	// indexing kickoff have all been observed firing within ~1-2s of each
	// other) would otherwise both pass the exists-check above and both start
	// cloning into the same destination — the cloneSem acquired below
	// bounds TOTAL concurrent clones, not clones-per-target. gitutil.
	// WithRepoLock can't cover this phase: it keys on <clone>/.git/ox-sync,
	// which doesn't exist until a clone has already created a .git
	// directory. See gitutil.WithPreCloneLock's doc comment for the full
	// reproduction.
	//
	// The lock is tried, not waited on, and a clone slot is only taken once
	// it is held. Whoever holds it is cloning this path, and a Ledger clone
	// holds it for as long as its download runs, which can be many minutes.
	// A caller that waited would learn nothing it is not told now (the clone
	// lands on its own), while holding a clone slot for the whole wait: two
	// `ox doctor --fix` runs during one Ledger download used to fill every
	// slot, and team-context clones failed with ErrCloneSemaphoreTimeout.
	acquired, err := gitutil.TryWithPreCloneLock(payload.RepoPath, func() error {
		// A symlinked target is a coworker's relocation. Moving it aside or
		// renaming a clone over it could replace the link (and the data behind
		// it), so refuse before any rename and surface it through doctor.
		// A symlink to a complete checkout never reaches here (AlreadyExists).
		if symErr := gitserver.RejectSymlinkTarget(payload.RepoPath); symErr != nil && !checkoutComplete(payload) {
			s.logger.Error("checkout: refusing symlinked clone target", "path", payload.RepoPath, "error", symErr)
			s.recordError(filepath.Base(payload.RepoPath), fmt.Sprintf("clone %s failed: %v", payload.RepoType, symErr))
			return symErr
		}
		// Re-verify directory state now that we hold the lock — a peer
		// that held it may have finished cloning since the check above.
		if info, statErr := os.Stat(payload.RepoPath); statErr == nil && info.IsDir() {
			// directory exists - check if it's a git repo
			gitDir := filepath.Join(payload.RepoPath, ".git")
			if _, err := os.Stat(gitDir); err == nil {
				// for team-context repos, detect incomplete two-phase clones
				// (.git exists but .sageox/ never materialized). Nobody else
				// is cloning it: we hold the lock.
				if !checkoutComplete(payload) {
					s.logger.Warn("checkout: .git exists but .sageox missing, treating as incomplete clone",
						"path", payload.RepoPath)
					backupPath := fmt.Sprintf("%s.bak.%d", payload.RepoPath, time.Now().Unix())
					if rErr := s.moveAsideKeepingCache(payload.RepoPath, backupPath); rErr != nil {
						s.logger.Error("checkout: failed to move incomplete clone aside", "error", rErr)
					}
				} else {
					s.logger.Debug("checkout: repo appeared while acquiring the pre-clone lock", "path", payload.RepoPath)
					result.AlreadyExists = true
					return nil
				}
				// fall through to clone below
			} else if gitserver.IsCacheOnlyDir(payload.RepoPath) {
				// CodeDB opened its shared index before the first clone: keep the
				// cache in place; MoveCloneIntoPlace carries it into the clone.
				s.logger.Debug("checkout: target holds only a CodeDB cache, keeping it", "path", payload.RepoPath)
			} else {
				// directory exists but not a git repo - self-healing: move aside and clone fresh
				// this handles corrupt/incomplete clones that need recovery. A Ledger
				// that never cloned still holds session recordings under its cache,
				// so the cache stays in place and the clone adopts it.
				backupPath := fmt.Sprintf("%s.bak.%d", payload.RepoPath, time.Now().Unix())
				s.logger.Warn("checkout: directory exists but not a git repo, moving aside for self-healing",
					"path", payload.RepoPath, "backup", backupPath)
				if err := s.moveAsideKeepingCache(payload.RepoPath, backupPath); err != nil {
					// if rename fails, log and continue - git clone will fail if there's a real problem
					s.logger.Error("checkout: failed to move directory aside, will attempt clone anyway",
						"path", payload.RepoPath, "error", err)
				}
			}
			// continue with clone below
		}

		// acquire clone slot — blocks until a slot is available (up to maxConcurrentClones)
		// replaces the old single-boolean lock that rejected concurrent clones with an error,
		// which triggered unnecessary exponential backoff on internal contention.
		// Only a lock holder waits here, so at most one waiter per path.
		// There is no recheck after the wait: another ox clone of this path
		// would have needed this lock. (Doctor's direct team-context clone
		// does not take it; a clone into a target that one filled fails
		// rather than merging into it.)
		if s.onBeforeCloneSem != nil {
			s.onBeforeCloneSem()
		}
		// acquire clone slot with timeout to prevent indefinite blocking
		semTimeout := s.cloneSemTimeoutOverride
		if semTimeout == 0 {
			semTimeout = cloneSemTimeout
		}
		select {
		case s.cloneSem <- struct{}{}:
			// acquired
		case <-time.After(semTimeout):
			return fmt.Errorf("%w after %v: all %d slots busy", ErrCloneSemaphoreTimeout, semTimeout, maxConcurrentClones)
		}
		defer func() { <-s.cloneSem }()

		// validate clone URL to prevent SSRF attacks
		// must be done before any network operations
		if err := isValidCloneURL(payload.CloneURL); err != nil {
			s.logger.Warn("checkout: rejected unsafe clone URL", "url", payload.CloneURL, "error", err)
			return fmt.Errorf("invalid clone URL: %w", err)
		}

		// The clone's own network deadline starts HERE, only once we actually
		// hold the lock and a clone slot — not before waiting for them.
		// Starting it earlier (the original bug, flagged on review) let a long
		// wait consume the budget: a waiter that got through after, say, 55s
		// of a 60s deadline would have its `git clone` killed almost
		// immediately by "context deadline exceeded", which IsPreCloneLockBusy
		// then misclassifies as benign lock contention (matches
		// context.DeadlineExceeded) — masking a real clone failure as a
		// harmless retry-next-cycle.
		//
		// Both budgets are long backstops; a stalled transfer is aborted by
		// curl's stall check instead. See ledgerCloneTimeout.
		cloneBudget := s.teamContextCloneBudget()
		if payload.RepoType != "team-context" {
			cloneBudget = s.ledgerCloneBudget()
		}
		cloneCtx, cloneCancel := s.cloneContext(cloneBudget)
		defer cloneCancel()
		if s.httpLowSpeedTimeOverride > 0 {
			cloneCtx = gitutil.WithHTTPLowSpeedTime(cloneCtx, s.httpLowSpeedTimeOverride)
		}

		// send progress: connecting
		if progress != nil {
			_ = progress.WriteStage("connecting", "Connecting to remote...")
		}
		s.logger.Info("checkout: starting clone", "url", payload.CloneURL, "path", payload.RepoPath, "type", payload.RepoType)

		// send progress: cloning
		if progress != nil {
			_ = progress.WriteStage("cloning", "Cloning repository...")
		}

		// Clone with bare URL + an in-argv credential helper instead of embedding
		// the PAT into the origin URL. Per ox-eeqi, embedded credentials persist
		// into .git/config and leak via backups, `git remote -v`, and GIT_TRACE.
		// After clone succeeds, we install the helper into the cloned repo's
		// .git/config (see post-clone block) so future fetch/push operations
		// resolve credentials the same way.
		//
		// The `-c credential.helper=` (empty) before the real helper resets any
		// inherited helpers so ours is authoritative for this single invocation.
		cloneURL := payload.CloneURL
		endpointURL := s.workspaceRegistry.GetEndpoint()
		s.logger.Info("checkout: clone via credential helper",
			"endpoint", endpointURL, "clone_url", payload.CloneURL)
		// Sanity check: we have credentials for this endpoint (caller already
		// authenticated). Without them, the helper will return nothing and git
		// falls back to its own prompt — fine for interactive use, broken for
		// daemon. So we log clearly when creds are missing.
		if creds, err := s.creds.LoadCredentialsForEndpoint(endpointURL); err != nil {
			s.logger.Error("checkout: failed to load git credentials", "error", err, "endpoint", endpointURL)
		} else if creds == nil || creds.Token == "" {
			s.logger.Warn("checkout: no git credentials found; clone may fail",
				"endpoint", endpointURL)
		}

		// branch on repo type: team contexts use two-phase partial clone,
		// ledgers use full clone (they need complete history for CLI writes)
		if payload.RepoType == "team-context" {
			if progress != nil {
				_ = progress.WriteStage("cloning", "Fetching repository structure...")
			}
			// Clone into a hidden temp sibling and move it into place, like the
			// ledger: the clone refuses a non-empty target, and a local-only
			// skeleton (a whisper cache created before the first clone) is
			// adopted by MoveCloneIntoPlace instead of being set aside in the
			// teams directory where enumerators would list it as a team.
			sweepStaleTeamCloneTemps(payload.RepoPath)
			teamTemp := teamCloneTempPath(payload.RepoPath)
			defer func() { _ = os.RemoveAll(teamTemp) }() // no-op once renamed away
			if markErr := markTeamCloneStaging(teamTemp); markErr != nil {
				// unmarked staging is never swept; the clone itself is unaffected
				s.logger.Warn("checkout: could not mark team clone staging", "path", teamTemp, "error", markErr)
			}
			defer unmarkTeamCloneStaging(teamTemp)
			mCfg, err := s.twoPhaseClone(cloneCtx, cloneURL, teamTemp, progress)
			if err == nil {
				err = gitserver.MoveCloneIntoPlace(teamTemp, payload.RepoPath)
			}
			if err != nil {
				err = s.teamContextCloneError(cloneCtx, cloneBudget, err)
				if errors.Is(err, errCloneInterrupted) {
					s.logger.Info("checkout: clone stopped, daemon is shutting down", "type", payload.RepoType)
					return err
				}
				s.logger.Error("checkout: two-phase clone failed", "error", err)
				// Keyed by pullTeamContext's repoName, the key clearErrors is
				// called with once this team context syncs.
				s.recordError(filepath.Base(payload.RepoPath), fmt.Sprintf("clone %s failed: %v", payload.RepoType, err))
				return err
			}
			if mCfg != nil {
				if mCfg.SyncIntervalMin > 0 {
					s.workspaceRegistry.SetSyncIntervalMin(payload.RepoPath, mCfg.SyncIntervalMin)
				}
				if mCfg.GCIntervalDays > 0 {
					s.workspaceRegistry.SetGCInterval(payload.RepoPath, mCfg.GCIntervalDays)
				}
			}
			return nil
		}

		// ledger: full clone, into a temp sibling directory first — never
		// straight into payload.RepoPath. ox-baz5.6: a clone that drops
		// mid-transfer (observed on a 711MB ledger over HTTPS: "fetch-pack:
		// unexpected disconnect while reading sideband packet") used to leave
		// a half-initialized .git in the FINAL location, which the daemon
		// and every CLI command thereafter treated as a real ledger —
		// HEAD pointing at refs/heads/.invalid, every commit failing with
		// "cannot lock ref HEAD: reference already exists". Renaming into
		// place only after a verified-complete clone means a failure at any
		// point leaves nothing at payload.RepoPath for anything else to
		// mistake for a real clone.
		if progress != nil {
			_ = progress.WriteStage("cloning", "Cloning repository...")
		}
		tempPath := fmt.Sprintf("%s.tmp-%d", payload.RepoPath, time.Now().UnixNano())
		defer func() { _ = os.RemoveAll(tempPath) }() // no-op once renamed away

		// Per ox-eeqi: clone with ox-managed credential helper, not embedded
		// URL credentials. CredentialHelperArgs clears inherited helpers and
		// installs ours for this single invocation. Shared with the
		// team-context two-phase clone so the two paths cannot drift.
		cloneArgs := append(gitserver.CredentialHelperArgs(), gitutil.GitHTTPTimeoutFlagsForContext(cloneCtx)...)
		// Belt-and-suspenders hardening on the daemon's auto-clone path:
		//   - protocol.{file,ext}.allow=never disables ext::sh:// transport (CVE-2017-1000117
		//     class) and file:// fetch from submodules / .gitmodules, even though we already
		//     reject those at the URL parse step. A compromised cloud API can't sneak them
		//     past the parser via, say, a redirect into a submodule that uses ext::.
		//   - "--" terminates option parsing so an attacker URL beginning with "-" can never
		//     be reinterpreted as a flag, regardless of future scheme/host policy changes.
		//
		// gitserver.TestAllowFileTransport is a test-only override that lets
		// bubble/sync tests clone from a local bare repo via file://. Production
		// must never set it; see its godoc.
		if !gitserver.TestAllowFileTransport {
			cloneArgs = append(cloneArgs, "-c", "protocol.file.allow=never")
		}
		// core.symlinks=false: a symlink committed to the Ledger checks out as a
		// plain file, so the AGENTS.md written below (and every later write)
		// cannot follow one out of the clone. See ledger.DisableSymlinks.
		cloneArgs = append(cloneArgs,
			"-c", "protocol.ext.allow=never",
			"clone", "--quiet", "--config", "core.symlinks=false", "--config", gitutil.NoAutoMaintenance, "--", cloneURL, tempPath,
		)
		// NewNetworkCmd sets GIT_TERMINAL_PROMPT=0 so a credential gap fails
		// fast instead of EOFing on a username prompt in the daemon's TTY-less
		// environment.
		cloneCmd := gitutil.NewNetworkCmd(cloneCtx, cloneArgs...)
		// set cmd.Dir so git doesn't fail when daemon CWD has been deleted
		if parentDir := filepath.Dir(payload.RepoPath); parentDir != "" {
			_ = os.MkdirAll(parentDir, 0755)
			cloneCmd.Dir = parentDir
		}
		cloneStart := time.Now()
		stopProgress := s.watchCloneProgress(tempPath, cloneStart, progress)
		output, err := cloneCmd.CombinedOutput()
		received := stopProgress()
		if err != nil {
			return s.ledgerCloneError(cloneCtx, payload.RepoType, cloneBudget, time.Since(cloneStart), received, output, err)
		}
		s.logger.Info("checkout: clone downloaded", "path", payload.RepoPath,
			"elapsed", time.Since(cloneStart).Round(time.Millisecond), "size_bytes", dirSize(tempPath))

		// verify the temp clone is actually complete before it ever becomes
		// visible at payload.RepoPath — an early-EOF clone can exit non-zero
		// (caught above) or, less commonly, leave a .git without a
		// resolvable HEAD despite git reporting success.
		if err := gitserver.VerifyClone(cloneCtx, tempPath); err != nil {
			return err
		}

		// create AGENTS.md for newly cloned ledger repos — inside the temp
		// dir, before it becomes visible, so a failure here can't leave a
		// half-initialized ledger at the final path either.
		if progress != nil {
			_ = progress.WriteStage("initializing", "Creating AGENTS.md...")
		}
		agentsOpts := &gitserver.AgentsMDOptions{
			RepoType: payload.RepoType,
		}
		if err := gitserver.CreateAgentsMD(cloneCtx, tempPath, agentsOpts); err != nil {
			s.logger.Warn("checkout: failed to create AGENTS.MD", "error", err)
		}

		// atomic swap: the only moment payload.RepoPath goes from
		// non-existent to a complete, verified clone. If another actor
		// somehow created it meanwhile (shouldn't happen — this whole closure
		// runs under the pre-clone lock for this exact path), the rename
		// fails loudly instead of silently corrupting either side. A target
		// holding only CodeDB's cache is adopted, not refused.
		return gitserver.MoveCloneIntoPlace(tempPath, payload.RepoPath)
	})
	if err != nil {
		return nil, err
	}
	if !acquired {
		s.logger.Info("checkout: another clone of this path is already running", "path", payload.RepoPath, "type", payload.RepoType)
		result.InProgress = true
		return result, nil
	}
	if result.AlreadyExists {
		return result, nil
	}

	// send progress: verifying
	if progress != nil {
		_ = progress.WriteStage("verifying", "Verifying clone...")
	}

	// verify clone succeeded
	gitDir := filepath.Join(payload.RepoPath, ".git")
	if _, err := os.Stat(gitDir); err != nil {
		return nil, fmt.Errorf("clone verification failed: .git directory not found")
	}

	// configure pull strategy to use rebase (avoids merge commits, cleaner history)
	// own short-lived context: this is local config, not network I/O, and must
	// not inherit whatever budget the clone above happened to have left.
	configCtx, configCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer configCancel()
	configCmd := exec.CommandContext(configCtx, "git", "-C", payload.RepoPath, "config", "pull.rebase", "true")
	if output, err := configCmd.CombinedOutput(); err != nil {
		s.logger.Warn("checkout: failed to set pull.rebase config", "error", err, "output", string(output))
	}

	// Install the ox-managed credential helper into the fresh clone's
	// .git/config so subsequent fetch/push/LFS operations resolve creds
	// via the helper instead of via embedded URL userinfo. Idempotent on
	// re-clone. Per ox-eeqi.
	if changed, err := gitserver.MigrateLedgerCredentials(payload.RepoPath, gitserver.DefaultHelperCommand()); err != nil {
		s.logger.Warn("checkout: failed to install credential helper",
			"error", err, "path", payload.RepoPath)
	} else if changed {
		s.logger.Info("checkout: stripped embedded PAT from origin",
			"path", payload.RepoPath)
	}

	result.Cloned = true
	s.logger.Info("checkout: clone complete", "path", payload.RepoPath, "type", payload.RepoType)
	s.recordActivity()

	// invalidate workspace registry cache after cloning new repo
	s.workspaceRegistry.InvalidateConfigCache()

	return result, nil
}

// remoteRefCheck checks whether the remote tracking branch tip is already in local HEAD.
// Returns true if equal or an ancestor (nothing new to pull), false otherwise or on error.
// On error, returns false to fall through to the existing fetch+pull path.
//
// Uses the local tracking branch (e.g. refs/heads/main) rather than remote HEAD,
// because remote HEAD is a symbolic ref that may point to a different default branch
// than the local checkout tracks. There is an inherent race between ls-remote and
// the subsequent fetch (the remote can advance between the two calls), but this is
// safe — we just pull slightly stale data and catch up on the next cycle.
//
// This is cheaper than git fetch because ls-remote only hits /info/refs (1 HTTP
// round-trip) without git-upload-pack negotiation or packfile transfer.
// offline-safe: returns false on any error, causing fallback to normal fetch+pull path
func (s *SyncScheduler) remoteRefCheck(ctx context.Context, repoPath string) bool {
	lsCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// resolve the upstream tracking branch (e.g. "refs/remotes/origin/main" -> "refs/heads/main")
	upstreamCmd := exec.CommandContext(ctx, "git", "-C", repoPath, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
	upstreamOut, err := upstreamCmd.Output()
	if err != nil {
		// no tracking branch configured — fall through to fetch
		return false
	}
	upstream := strings.TrimSpace(string(upstreamOut))
	// convert "origin/main" to "refs/heads/main" for ls-remote
	remoteRef := upstream
	if strings.HasPrefix(upstream, "origin/") {
		remoteRef = "refs/heads/" + strings.TrimPrefix(upstream, "origin/")
	}

	// git ls-remote origin <ref> — single HTTP round-trip, no local locks.
	// NewNetworkCmd disables the credential prompt so a missing/expired PAT
	// fails fast here instead of hanging, then falls through to the full fetch.
	lsCmd := gitutil.NewNetworkCmd(lsCtx, "-C", repoPath, "ls-remote", "origin", remoteRef)
	lsOut, err := lsCmd.Output()
	if err != nil {
		s.logger.Debug("ls-remote failed, falling through to fetch", "path", repoPath, "error", err)
		return false
	}
	fields := strings.Fields(string(lsOut))
	if len(fields) == 0 {
		return false
	}
	remoteSHA := fields[0]

	// A missing tip in a partial clone can make merge-base fetch its entire
	// history without negotiation. Keep both probes local so a miss falls
	// through to the regular fetch. Deny transports for older Git versions
	// that ignore GIT_NO_LAZY_FETCH. Never pass these limits to sync itself.
	localEnv := append(os.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
	localCmd := exec.CommandContext(ctx, "git", "-C", repoPath, "rev-parse", "HEAD")
	localCmd.Env = localEnv
	localOut, err := localCmd.Output()
	if err != nil {
		return false
	}
	localSHA := strings.TrimSpace(string(localOut))

	match := remoteSHA == localSHA
	if !match {
		// Unpushed local commits already contain the remote's content. Comparing
		// only tips would fetch on every poll until those local commits are pushed.
		// Missing objects or incomplete history fall through to the normal fetch.
		ancestorCmd := exec.CommandContext(lsCtx, "git", "-C", repoPath, "merge-base", "--is-ancestor", remoteSHA, localSHA)
		ancestorCmd.Env = localEnv
		match = ancestorCmd.Run() == nil
	}
	if match {
		s.logger.Debug("remote ref unchanged", "path", repoPath, "ref", remoteRef, "sha", remoteSHA[:min(8, len(remoteSHA))])
	}
	return match
}

// trustedGitHosts is the allowlist of hosts permitted for the DAEMON's
// auto-clone path. It is intentionally narrower than the CLI's manual-clone
// surface: the daemon only ever clones what the SageOx cloud API directed it
// to, and the cloud API should only ever direct it at SageOx-controlled hosts.
//
// Threat collapsed by narrowing: a compromised cloud API could previously
// return a `repo.URL` pointing at `github.com/attacker/evil.git` and have
// the daemon clone it as a "team context" — landing attacker-controlled bytes
// inside the user's workspace without any further compromise. See SECREVIEW
// threat-model finding on the cloud-API trust boundary (workspace_registry.go).
//
// Includes base domains (sageox.ai, sageox.io) to allow staging subdomains
// like git.test.sageox.ai.
//
// If a future product feature ever requires the daemon to clone from
// non-SageOx hosts, add an explicit, scoped allow-list keyed on the workspace
// type — do NOT widen this list.
var trustedGitHosts = []string{
	"sageox.io",
	"sageox.ai",
}

// isValidCloneURL validates that a clone URL is safe to use.
// Prevents SSRF by only allowing https:// URLs from trusted git hosts.
//
// Security considerations:
//   - Blocks file:// URLs (local file access)
//   - Blocks git:// URLs (unauthenticated, can be used for SSRF)
//   - Blocks ssh:// URLs (not needed for daemon operations)
//   - Blocks http:// URLs for remote hosts (insecure, credentials would leak)
//   - Only allows specific trusted hosts to prevent connections to arbitrary servers
//
// Exception: http:// is allowed for local development (localhost, 127.0.0.1, *.local)
func isValidCloneURL(cloneURL string) error {
	if cloneURL == "" {
		return fmt.Errorf("clone URL is empty")
	}

	parsed, err := url.Parse(cloneURL)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", cloneURL, err)
	}

	// extract host without port
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return fmt.Errorf("URL has no host: %s", cloneURL)
	}

	// check if this is a local development URL (http:// allowed for localhost only)
	isLocalHost := host == "localhost" || host == "127.0.0.1"

	// allow http:// only for local development hosts
	if parsed.Scheme == "http" {
		if isLocalHost {
			return nil // allow http for local development
		}
		return fmt.Errorf("only https:// URLs are supported for remote hosts, got: %s", cloneURL)
	}

	// require https for remote hosts
	if parsed.Scheme != "https" {
		return fmt.Errorf("only https:// URLs are supported, got %s:// in: %s", parsed.Scheme, cloneURL)
	}

	// check against trusted hosts (exact match or subdomain)
	for _, trusted := range trustedGitHosts {
		if host == trusted || strings.HasSuffix(host, "."+trusted) {
			return nil
		}
	}

	return fmt.Errorf("untrusted git host: %s (allowed: %v)", parsed.Host, trustedGitHosts)
}

// migrateLedgerCredentialsOnStartup walks every known workspace and runs
// the ox-eeqi credential-helper migration. Per-workspace failures log and
// continue — one broken ledger can't block daemon startup.
//
// Migration semantics per workspace:
//   - SSH remotes, file:// remotes, missing-origin repos: skipped (no-op).
//   - https:// origin with embedded oauth2:TOKEN: strip + install helper.
//   - https:// origin already bare: install helper only.
//   - Repo with no git config (path doesn't exist yet, not cloned):
//     skipped — checkout flow installs the helper when the clone completes.
//
// The migration sweep is intentionally non-fatal at every level. The user
// can recover from a botched migration by deleting the helper config from
// .git/config manually; that's a strictly weaker failure mode than
// continuing to leak the PAT.
func (s *SyncScheduler) migrateLedgerCredentialsOnStartup() {
	workspaces := s.workspaceRegistry.GetAllWorkspaces()
	if len(workspaces) == 0 {
		return
	}
	helper := gitserver.DefaultHelperCommand()
	migrated := 0
	for _, ws := range workspaces {
		if ws.Path == "" {
			continue
		}
		// Skip workspaces whose path doesn't yet exist — they'll be handled
		// at checkout time.
		if _, err := os.Stat(filepath.Join(ws.Path, ".git")); err != nil {
			continue
		}
		changed, err := gitserver.MigrateLedgerCredentials(ws.Path, helper)
		if err != nil {
			s.logger.Warn("startup migration: helper install failed",
				"path", ws.Path, "error", err)
			continue
		}
		if changed {
			migrated++
			s.logger.Info("startup migration: stripped embedded PAT", "path", ws.Path)
		}
	}
	if migrated > 0 {
		s.logger.Info("startup migration: complete",
			"workspaces_total", len(workspaces),
			"workspaces_migrated", migrated)
	}
}

// injectGitCredentials embeds username:password into a git URL for authentication.
// For GitLab, use "oauth2" as the username with the PAT as password.
// Example: https://git.example.com/repo.git -> https://oauth2:TOKEN@git.example.com/repo.git
// Returns the original URL unchanged if it's not a supported URL scheme.
// Supports https:// URLs and http://localhost URLs (for local development).
func injectGitCredentials(gitURL, username, password string) string {
	if username == "" || password == "" {
		return gitURL
	}

	// support https:// URLs
	if strings.HasPrefix(gitURL, "https://") {
		rest := strings.TrimPrefix(gitURL, "https://")
		return fmt.Sprintf("https://%s:%s@%s", username, password, rest)
	}

	// support http://localhost URLs for local development
	// this is safe because traffic never leaves the machine
	if strings.HasPrefix(gitURL, "http://localhost") || strings.HasPrefix(gitURL, "http://127.0.0.1") {
		rest := strings.TrimPrefix(gitURL, "http://")
		return fmt.Sprintf("http://%s:%s@%s", username, password, rest)
	}

	// don't inject credentials into other http:// URLs (security risk)
	return gitURL
}

// syncStateLock returns a per-workspace mutex for serializing sync state updates.
func (s *SyncScheduler) syncStateLock(path string) *sync.Mutex {
	actual, _ := s.syncStateLocks.LoadOrStore(path, &sync.Mutex{})
	return actual.(*sync.Mutex)
}

// recordSyncState captures git HEAD SHA and persists sync state for a workspace.
// Called after successful pull/clone operations. Failures are logged but not propagated
// since sync state is best-effort observability.
func (s *SyncScheduler) recordSyncState(ctx context.Context, workspacePath string) {
	lock := s.syncStateLock(workspacePath)
	lock.Lock()
	defer lock.Unlock()

	ctx, cancel := s.localSyncCompletionContext(ctx)
	defer cancel()
	state := LoadSyncState(workspacePath)
	sha, err := gitHeadSHA(ctx, workspacePath)
	if err != nil {
		s.logger.Debug("failed to get HEAD SHA for sync state", "path", workspacePath, "error", err)
		sha = state.LastSyncCommit
	}

	state.RecordSuccess(sha)
	if err := SaveSyncState(workspacePath, state); err != nil {
		s.logger.Warn("failed to save sync state", "path", workspacePath, "error", err)
	}
}

// recordSyncStateFailure increments the failure counter in sync state.
func (s *SyncScheduler) recordSyncStateFailure(workspacePath string) {
	lock := s.syncStateLock(workspacePath)
	lock.Lock()
	defer lock.Unlock()

	state := LoadSyncState(workspacePath)
	state.RecordFailure()
	if err := SaveSyncState(workspacePath, state); err != nil {
		s.logger.Debug("failed to save sync state failure", "path", workspacePath, "error", err)
	}
}

// gitHeadSHA returns the current HEAD commit SHA for the repo at the given path.
func gitHeadSHA(ctx context.Context, repoPath string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "rev-parse", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	gh "github.com/sageox/ox/internal/github"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/repotools"
)

// GitHubSyncManager handles automatic GitHub PR/issue sync in the daemon.
// It fetches from the GitHub API, writes JSON files to the ledger, and
// commits+pushes so the data is available for distillation and cross-coworker search.
type GitHubSyncManager struct {
	projectRoot string
	logger      *slog.Logger
	ledgerMu    *sync.Mutex // shared with SyncScheduler; guards all ledger git ops
	issues      *IssueTracker
	codedb      *CodeDBManager       // trigger indexing after extraction
	mirror      *GitHubMirrorRelayer // bulletin-board mirror; independent of the Ledger sync below

	// ledgerFetcher builds the GitHub reader for the Ledger sync; nil means the
	// real client. A field so tests can run a full cycle without the network.
	ledgerFetcher func(token string) ledger.GitHubFetcher

	mu           sync.Mutex
	syncing      bool
	lastSync     time.Time
	lastErr      error
	owner, repo  string    // cached from first detection
	failCount    int       // consecutive failures for backoff
	backoffUntil time.Time // rate limit or auth backoff
}

// GitHubSyncStats exposes sync status for ox status / IPC.
type GitHubSyncStats struct {
	LastSync  time.Time `json:"last_sync,omitempty"`
	LastError string    `json:"last_error,omitempty"`
	Syncing   bool      `json:"syncing"`
	Owner     string    `json:"owner,omitempty"`
	Repo      string    `json:"repo,omitempty"`
	// Mirror is the bulletin-board mirror's status; absent while the mirror is
	// off and has never run.
	Mirror *GitHubMirrorStats `json:"mirror,omitempty"`
}

// NewGitHubSyncManager creates a new sync manager.
func NewGitHubSyncManager(projectRoot string, ledgerMu *sync.Mutex, logger *slog.Logger) *GitHubSyncManager {
	return &GitHubSyncManager{
		projectRoot: projectRoot,
		logger:      logger,
		ledgerMu:    ledgerMu,
	}
}

// SetIssueTracker sets the issue tracker for reporting auth/sync problems.
func (m *GitHubSyncManager) SetIssueTracker(tracker *IssueTracker) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.issues = tracker
}

// SetCodeDBManager sets the CodeDB manager so indexing is triggered
// immediately after extraction (rather than waiting for the next 5m cycle).
func (m *GitHubSyncManager) SetCodeDBManager(codedb *CodeDBManager) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.codedb = codedb
}

// SetMirrorRelayer sets the bulletin-board mirror that runs at the end of every
// sync cycle. nil (the default) leaves the mirror off.
func (m *GitHubSyncManager) SetMirrorRelayer(r *GitHubMirrorRelayer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mirror = r
}

// Status returns current sync status.
func (m *GitHubSyncManager) Status() GitHubSyncStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	stats := GitHubSyncStats{
		LastSync: m.lastSync,
		Syncing:  m.syncing,
		Owner:    m.owner,
		Repo:     m.repo,
	}
	if m.lastErr != nil {
		stats.LastError = m.lastErr.Error()
	}
	stats.Mirror = m.mirror.Stats()
	return stats
}

// CheckAndSync runs a non-blocking GitHub sync if conditions are met.
func (m *GitHubSyncManager) CheckAndSync(ctx context.Context, ledgerPath string) {
	m.mu.Lock()
	if m.syncing {
		m.mu.Unlock()
		return
	}
	// A Ledger sync in backoff or suspended must not silence the mirror: they
	// fail for unrelated reasons, so the cycle still runs without the Ledger half.
	ledgerBlocked := false
	if time.Now().Before(m.backoffUntil) {
		m.logger.Debug("github sync in backoff", "until", m.backoffUntil.Format(time.RFC3339))
		ledgerBlocked = true
	} else if m.failCount > 5 {
		m.logger.Debug("github sync suspended after too many failures", "fail_count", m.failCount)
		ledgerBlocked = true
	}
	if ledgerBlocked && m.mirror == nil {
		m.mu.Unlock()
		return
	}
	m.syncing = true
	m.mu.Unlock()

	go func() {
		defer func() {
			m.mu.Lock()
			m.syncing = false
			m.mu.Unlock()
		}()

		m.runCycle(ctx, ledgerPath, !ledgerBlocked)
	}()
}

// doSync runs a full cycle: the Ledger sync, then the mirror.
func (m *GitHubSyncManager) doSync(ctx context.Context, ledgerPath string) {
	m.runCycle(ctx, ledgerPath, true)
}

// runCycle resolves what both halves share (config toggles, GitHub token,
// remote), then runs the Ledger sync (unless includeLedger is false) and the
// mirror. The mirror runs on every path out of the Ledger sync, failures
// included, and shares none of its accounting: failCount, backoffUntil,
// lastErr and the issue tracker belong to the Ledger sync alone.
func (m *GitHubSyncManager) runCycle(ctx context.Context, ledgerPath string, includeLedger bool) {
	// check config toggle
	if config.ResolveGitHubSync(m.projectRoot) == config.GitHubSyncDisabled {
		m.logger.Debug("github sync disabled via config")
		return
	}

	// resolve token
	token := identity.GetGitHubToken()
	if token == "" {
		m.logger.Debug("github sync skipped: no token available")
		return
	}

	// detect GitHub remote (cached after first detection)
	owner, repo, err := m.resolveRemote()
	if err != nil {
		m.logger.Debug("github sync skipped: no GitHub remote", "error", err)
		return
	}

	// determine what to sync
	syncPRs := config.ResolveGitHubSyncPRs(m.projectRoot) == config.GitHubSyncEnabled
	syncIssues := config.ResolveGitHubSyncIssues(m.projectRoot) == config.GitHubSyncEnabled
	if !syncPRs && !syncIssues {
		m.logger.Debug("github sync skipped: both PR and issue sync disabled")
		return
	}

	defer m.relayMirror(ctx, MirrorTarget{
		LedgerPath:   ledgerPath,
		Owner:        owner,
		Repo:         repo,
		GitHubToken:  token,
		PullRequests: syncPRs,
		Issues:       syncIssues,
	})

	if includeLedger {
		m.syncLedger(ctx, ledgerPath, token, owner, repo, syncPRs, syncIssues)
	}
}

// relayMirror runs the mirror, if one is set. It deliberately returns nothing
// and touches none of the Ledger sync's state. A panic is contained here: the
// mirror is feature-flagged and handles server and GitHub data, and the daemon
// must outlive it.
//
// The mirror runs while m.syncing is held, so a slow mirror would make
// CheckAndSync skip the Ledger's next cycle. Run therefore bounds itself
// (githubMirrorCycleTimeout, below the sync interval) instead of this method
// imposing a second deadline.
func (m *GitHubSyncManager) relayMirror(ctx context.Context, target MirrorTarget) {
	m.mu.Lock()
	relayer := m.mirror
	m.mu.Unlock()
	if relayer == nil {
		return
	}
	defer func() {
		if rec := recover(); rec != nil {
			m.logger.Error("github mirror cycle panicked", "panic", fmt.Sprint(rec))
		}
	}()
	relayer.Run(ctx, target)
}

// syncLedger syncs PRs and issues into the Ledger's data/github and pushes.
func (m *GitHubSyncManager) syncLedger(ctx context.Context, ledgerPath, token, owner, repo string, syncPRs, syncIssues bool) {
	m.logger.Info("starting github sync", "owner", owner, "repo", repo)
	start := time.Now()

	newFetcher := m.ledgerFetcher
	if newFetcher == nil {
		newFetcher = func(token string) ledger.GitHubFetcher { return gh.NewFetcher(gh.NewClient(token)) }
	}
	fetcher := newFetcher(token)
	maxDays := ledger.DefaultGitHubDataWindowDays
	combined := &ledger.SyncResult{}

	if syncPRs {
		prResult, prErr := ledger.SyncPRs(ctx, fetcher, ledgerPath, owner, repo, maxDays, m.logger)
		if prErr != nil {
			m.handleError(fmt.Errorf("sync PRs: %w", prErr))
			return
		}
		combined.PRTotal = prResult.PRTotal
		combined.PRCreated = prResult.PRCreated
		combined.PRUpdated = prResult.PRUpdated
	}

	if syncIssues {
		issueResult, issueErr := ledger.SyncIssues(ctx, fetcher, ledgerPath, owner, repo, maxDays, m.logger)
		if issueErr != nil {
			m.handleError(fmt.Errorf("sync issues: %w", issueErr))
			return
		}
		combined.IssueTotal = issueResult.IssueTotal
		combined.IssueCreated = issueResult.IssueCreated
		combined.IssueUpdated = issueResult.IssueUpdated
	}

	totalItems := combined.PRTotal + combined.IssueTotal
	if totalItems > 0 {
		// acquire ledger mutex before git operations
		m.ledgerMu.Lock()
		pushErr := func() error {
			defer m.ledgerMu.Unlock()
			return ledger.CommitAndPushGitHubData(ctx, ledgerPath, owner, repo, combined, m.pushLedger)
		}()

		if pushErr != nil {
			m.handlePushError(pushErr)
			return
		}
	}

	duration := time.Since(start)
	m.mu.Lock()
	m.lastSync = time.Now()
	m.lastErr = nil
	m.failCount = 0
	m.mu.Unlock()

	// Clear any prior GitHub auth issue now that sync succeeded.
	if m.issues != nil {
		m.issues.ClearIssue(IssueTypeGitHubAuth, "")
	}

	m.logger.Info("github sync completed",
		"prs", combined.PRTotal, "issues", combined.IssueTotal,
		"duration", duration.Round(time.Millisecond))

	// trigger immediate CodeDB indexing so new PRs/issues are searchable
	// without waiting for the next 5m freshness check cycle
	if totalItems > 0 && m.codedb != nil {
		m.codedb.CheckFreshness(ctx)
	}
}

// resolveRemote detects the GitHub owner/repo from git remotes.
// Results are cached after first successful detection.
func (m *GitHubSyncManager) resolveRemote() (string, string, error) {
	m.mu.Lock()
	if m.owner != "" && m.repo != "" {
		owner, repo := m.owner, m.repo
		m.mu.Unlock()
		return owner, repo, nil
	}
	m.mu.Unlock()

	// offline-safe: returns error for local-only repos; GitHub sync skips entirely
	urls, err := repotools.GetRemoteURLsForDir(m.projectRoot)
	if err != nil {
		return "", "", fmt.Errorf("get git remotes: %w", err)
	}

	for _, url := range urls {
		o, r, ok := gh.ParseGitHubRemote(url)
		if ok {
			m.mu.Lock()
			m.owner = o
			m.repo = r
			m.mu.Unlock()
			return o, r, nil
		}
	}

	return "", "", fmt.Errorf("no GitHub remote found")
}

// handlePushError records a failed commit/push. The data is committed locally
// and rides out with the next push that gets through, so a wedged ledger is not
// a GitHub failure: counting it would suspend GitHub sync for good once
// failCount passes its limit, long after the ledger recovered.
func (m *GitHubSyncManager) handlePushError(pushErr error) {
	if errors.Is(pushErr, gitutil.ErrPushWedged) {
		m.logger.Debug("github sync push deferred: ledger push wedged", "error", pushErr)
		return
	}
	m.handleError(fmt.Errorf("commit/push: %w", pushErr))
}

func (m *GitHubSyncManager) handleError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.lastErr = err
	m.failCount++

	if errors.Is(err, gh.ErrGitHubAuth) {
		m.backoffUntil = time.Now().Add(1 * time.Hour)
		m.logger.Warn("github auth failed, backing off 1h", "error", err)
		if m.issues != nil {
			// Surface the specific API error (e.g. "Resource not accessible by
			// personal access token") instead of a generic message.
			summary := "GitHub authentication failed — check GITHUB_TOKEN or gh auth login"
			if detail := extractGitHubDetail(err); detail != "" {
				summary = fmt.Sprintf("GitHub authentication failed — %s", detail)
			}
			m.issues.SetIssue(DaemonIssue{
				Type:     IssueTypeGitHubAuth,
				Severity: SeverityWarning,
				Summary:  summary,
			})
		}
		return
	}

	if errors.Is(err, gh.ErrGitHubRateLimited) {
		m.backoffUntil = time.Now().Add(30 * time.Minute)
		m.logger.Warn("github rate limited, backing off 30m", "error", err)
		return
	}

	m.logger.Warn("github sync failed", "error", err, "fail_count", m.failCount)
}

// extractGitHubDetail extracts the human-readable message from a GitHub API
// error. The error chain from the client looks like:
//
//	"sync PRs: list PRs: github authentication failed: status 403: {\"message\":\"...\",…}"
//
// We try to parse the JSON body first; if that fails we fall back to the raw
// text after the status code prefix.
func extractGitHubDetail(err error) string {
	s := err.Error()

	// Find the JSON body embedded in the error string.
	idx := strings.Index(s, "{\"")
	if idx >= 0 {
		var body struct {
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(s[idx:]), &body) == nil && body.Message != "" {
			return body.Message
		}
	}

	// Fallback: grab text after "status NNN: "
	if i := strings.Index(s, ": status "); i >= 0 {
		rest := s[i+2:] // "status NNN: …"
		if j := strings.Index(rest, ": "); j >= 0 {
			return rest[j+2:]
		}
	}

	return ""
}

// pushLedger pushes the ledger with retry and conflict resolution.
// This is the daemon's version — uses shared ledgerMu (already held by caller).
func (m *GitHubSyncManager) pushLedger(ctx context.Context, ledgerPath string) error {
	ep := endpoint.GetForProject(m.projectRoot)
	return gitutil.PushWithRetry(ctx, ledgerPath, gitutil.PushOpts{
		ImmutablePaths:      true, // the Ledger never renames paths
		DropDeletedSessions: true, // a session deleted upstream stays deleted (#1103)
		AutoResolvePrefixes: ledger.AutoResolvePrefixes,
		Logger:              m.logger,
		SuspendWhenWedged:   true,
		PrePush: func(repoPath string) error {
			if ep != "" {
				if err := gitserver.RefreshRemoteCredentials(repoPath, ep); err != nil {
					return fmt.Errorf("credential refresh: %w", err)
				}
			}
			return nil
		},
		ReconcileLFS: func(repoPath string) (bool, error) {
			if ep == "" {
				return false, nil
			}
			result, err := lfs.ReconcileUnpushedPointers(ctx, repoPath, ep, m.logger)
			if err != nil {
				return false, err
			}
			return result.Changed(), nil
		},
	})
}

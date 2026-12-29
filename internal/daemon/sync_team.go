package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/manifest"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/perf"
	whisperstore "github.com/sageox/ox/internal/whisper/store"
)

// Team sync budgets. A pull gets its own timeout so one slow team cannot
// expire the others; the cycle bound only guarantees the scheduler never hangs.
// Vars (not consts) so tests can shrink them.
var (
	// teamPullTimeout bounds a single team's git pull. Matches the old
	// shared 60s budget, now applied per team.
	teamPullTimeout = 60 * time.Second

	// teamCycleTimeout bounds one whole sync cycle: with 3 pulls in flight it
	// leaves room for several slow teams while still capping a hung network.
	teamCycleTimeout = 5 * time.Minute

	// runTeamPull is the per-team pull; tests replace it to avoid real git.
	runTeamPull = (*SyncScheduler).pullTeamContext
)

// teamPullConcurrency caps simultaneous team pulls. Each is a `git pull
// --rebase`; fanning out one per team made a loaded host slower, which is what
// made the pulls time out in the first place.
const teamPullConcurrency = 3

// teamPullSemaphore returns the scheduler-wide pull slots, creating them on
// first use.
func (s *SyncScheduler) teamPullSemaphore() chan struct{} {
	s.teamPullSlotsOnce.Do(func() {
		s.teamPullSlots = make(chan struct{}, teamPullConcurrency)
	})
	return s.teamPullSlots
}

// teamBudgetExhaustedMsg is the skip reason reported for teams the cycle
// budget ran out before reaching. It is not a sync failure.
const teamBudgetExhaustedMsg = "sync budget exhausted before this team started"

// pullTeamContexts syncs all team context repos from workspace registry (used by scheduler).
// For repos that exist locally: pulls latest changes.
// For repos that don't exist: spawns background clone (non-blocking).
//
// Auto-clone rationale: Team contexts are designed to be shared across repos.
// When the API returns a team context, the user has already consented (by installing
// ox and initializing a repo). Cloning happens in background goroutines to avoid
// blocking the sync scheduler event loop.
// Also performs anti-entropy: checks for missing workspaces and triggers clones.
func (s *SyncScheduler) pullTeamContexts(ctx context.Context) {
	ctx, span := s.tracer.StartTask(ctx, "daemon:team_pull_cycle")
	defer span.End()

	// anti-entropy: ensure missing workspaces get cloned
	s.triggerMissingClones(ctx)

	// bound the whole cycle so a DNS/network hang can't block the scheduler
	// (the caller ctx has no deadline); each pull has its own, shorter budget
	teamCtx, cancel := context.WithTimeout(ctx, teamCycleTimeout)
	defer cancel()
	// background scheduler path: per-team outcomes and setup errors are
	// recorded on the workspace registry / logged inside doTeamSync, so the
	// return values aren't needed here.
	_, _ = s.doTeamSync(teamCtx, nil, false)
}

// TeamSync performs an on-demand sync of all team contexts with progress updates.
//
// It returns the per-team results and a non-nil error if any team failed to
// sync, so the IPC caller (and ultimately `ox sync`) can report accurate
// per-team status instead of inferring "synced" from the bare success of the
// IPC round-trip.
func (s *SyncScheduler) TeamSync(progress *ProgressWriter) ([]TeamSyncResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), teamCycleTimeout)
	defer cancel()

	// a manual sync means the user wants a retry now; lift kb scope backoff
	s.clearKBScopeParks()

	results, err := s.doTeamSync(ctx, progress, true)
	if err != nil {
		// setup failure (e.g. config load) — propagate as-is; there are no
		// per-team results to aggregate.
		return results, err
	}

	var failed []string
	for _, r := range results {
		if r.Status == "error" {
			name := r.TeamName
			if name == "" {
				name = r.TeamID
			}
			failed = append(failed, fmt.Sprintf("%s: %s", name, r.Error))
		}
	}
	if len(failed) > 0 {
		return results, fmt.Errorf("team sync failed: %s", strings.Join(failed, "; "))
	}
	return results, nil
}

// doTeamSync syncs all team context repos with optional progress updates.
// Uses the WorkspaceRegistry to avoid repeated config file reads.
//
// Auto-clone behavior: If a team context doesn't exist locally but has a clone URL,
// spawns a background goroutine to clone it. This doesn't block the sync loop.
// Note: Ledger auto-clone is handled separately in doPull() on the ledger sync ticker.
// The returned error is reserved for *setup* failures that prevent the sync
// from running at all (e.g. a config that can't be loaded) — these are real
// failures that must not be reported as a successful no-op. "No project root"
// and "no team contexts configured" are legitimate nothing-to-do states and
// return (nil, nil). Per-team sync failures are NOT returned here; they are
// carried in the result entries' Status/Error and aggregated by the caller.
func (s *SyncScheduler) doTeamSync(ctx context.Context, progress *ProgressWriter, forceSync bool) ([]TeamSyncResult, error) {
	ctx, span := perf.Start(ctx, "daemon:do_team_sync")
	defer span.End()

	// refresh credentials if expired or near expiry
	s.refreshCredentialsIfNeeded(ctx)

	// discover new teams independently of token refresh — ensures new teams
	// are found even when the credential token is still fresh
	s.discoverTeams(ctx)

	if s.config.ProjectRoot == "" {
		if progress != nil {
			_ = progress.WriteStage("skipped", "No project root configured")
		}
		return nil, nil
	}

	// reload workspace state from config (uses cache if fresh). A failure here
	// is a genuine setup error — propagate it so callers don't report a
	// successful no-op while the real config read/parse/permission error is
	// silently swallowed.
	if err := s.workspaceRegistry.LoadFromConfig(); err != nil {
		s.logger.Warn("failed to load workspace registry for team context sync", "error", err)
		if progress != nil {
			_ = progress.WriteMessage(fmt.Sprintf("Failed to load config: %v", err))
		}
		return nil, fmt.Errorf("load workspace registry: %w", err)
	}

	// get team contexts from registry
	teamContexts := s.workspaceRegistry.GetTeamContexts()
	if len(teamContexts) == 0 {
		s.logger.Debug("no team contexts configured")
		if progress != nil {
			_ = progress.WriteStage("skipped", "No team contexts configured")
		}
		return nil, nil
	}

	// per-team outcomes accumulated across the partition + sync phases below,
	// returned to the IPC caller so the CLI can report accurate status.
	outcomes := make([]TeamSyncResult, 0, len(teamContexts))
	addResult := func(ws WorkspaceState, status, errMsg string) {
		outcomes = append(outcomes, TeamSyncResult{
			TeamID:   ws.TeamID,
			TeamName: ws.TeamName,
			TeamSlug: ws.TeamSlug,
			Path:     ws.Path,
			Status:   status,
			Error:    errMsg,
		})
	}

	s.logger.Debug("syncing team contexts", "count", len(teamContexts))
	if progress != nil {
		_ = progress.WriteStage("starting", fmt.Sprintf("Syncing %d team context(s)...", len(teamContexts)))
	}

	var skippedCount, cloningCount int

	// partition: repos ready to sync vs skipped/cloning
	type syncTarget struct {
		ws WorkspaceState
	}
	var targets []syncTarget

	for _, ws := range teamContexts {
		if ws.Path == "" {
			s.workspaceRegistry.SetWorkspaceError(ws.ID, "no path configured")
			addResult(ws, "error", "no path configured")
			skippedCount++
			continue
		}

		if !ws.Exists {
			if ws.CloneURL != "" {
				if !s.workspaceRegistry.ShouldRetryClone(ws.ID) {
					attempts, nextRetry := s.workspaceRegistry.GetCloneRetryInfo(ws.ID)
					s.logger.Debug("team context clone in backoff, skipping",
						"team", ws.TeamName, "attempts", attempts, "next_retry", nextRetry)
					// clone-backoff is a deferred *failure*, not a benign skip: the
					// repo isn't present and the last clone attempt failed. Report it
					// as an error so callers don't treat the team as usable.
					addResult(ws, "error", fmt.Sprintf("clone in backoff after %d failed attempt(s)", attempts))
					skippedCount++
					continue
				}

				s.logger.Info("team context not cloned, starting background clone",
					"team", ws.TeamName, "path", ws.Path)
				if progress != nil {
					_ = progress.WriteStage("cloning", fmt.Sprintf("Cloning team %s in background...", ws.TeamName))
				}
				if s.addClone() {
					go s.cloneInBackground(s.backgroundCloneContext(), ws.CloneURL, ws.Path, "team-context", ws.ID)
					cloningCount++
				}
				addResult(ws, "cloning", "")
			} else {
				s.workspaceRegistry.SetWorkspaceError(ws.ID, "path does not exist and no clone URL available")
				s.logger.Debug("team context path not found and no clone URL", "team", ws.TeamName, "path", ws.Path)
				if progress != nil {
					_ = progress.WriteStage("skipped", fmt.Sprintf("Team %s: not cloned, no URL", ws.TeamName))
				}
				addResult(ws, "error", "path does not exist and no clone URL available")
				skippedCount++
			}
			continue
		}

		if !s.shouldSyncOrBypass(ws.ID, forceSync) {
			addResult(ws, "skipped", "recently synced")
			skippedCount++
			continue
		}

		targets = append(targets, syncTarget{ws: ws})
	}

	// sync eligible repos in parallel, at most teamPullConcurrency at a time —
	// each operates on its own repo path, and the network I/O (ls-remote,
	// fetch, pull) dominates wall time
	type syncResult struct {
		ws         WorkspaceState
		err        error
		pullRan    bool
		busy       bool // checkout lock held by a clone or GC
		skipped    bool // cycle budget ran out before this team started
		duration   time.Duration
		prePullSHA string
	}
	results := make([]syncResult, len(targets))
	sem := s.teamPullSemaphore()
	var wg sync.WaitGroup

	// pulls finish out of order from several goroutines; serialize writes and
	// report each completion so the client's idle timer sees steady progress
	// while later teams wait for a slot
	var progressMu sync.Mutex
	reportProgress := func(stage, msg string) {
		if progress == nil {
			return
		}
		progressMu.Lock()
		defer progressMu.Unlock()
		_ = progress.WriteStage(stage, msg)
	}

	for i, t := range targets {
		// waiting for a slot is bounded by the cycle budget: once it is gone
		// the team is skipped, never started, and never marked as failed
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			results[i] = syncResult{ws: t.ws, skipped: true}
			continue
		}
		// select picks at random when a freed slot and an expired budget are
		// both ready; never start a pull on a context that is already done
		if ctx.Err() != nil {
			<-sem
			results[i] = syncResult{ws: t.ws, skipped: true}
			continue
		}

		s.workspaceRegistry.SetSyncInProgress(t.ws.ID, true)
		reportProgress("syncing", fmt.Sprintf("Syncing team: %s", t.ws.TeamName))

		wg.Add(1)
		go func(idx int, ws WorkspaceState) {
			defer wg.Done()
			defer func() { <-sem }()
			preSHA := s.captureHEAD(ws.Path)
			start := time.Now()
			// own budget per team, still bounded by the cycle context
			pullCtx, cancelPull := context.WithTimeout(ctx, teamPullTimeout)
			defer cancelPull()
			outcome, pullErr := runTeamPull(s, pullCtx, ws.Path)
			results[idx] = syncResult{ws: ws, err: pullErr, pullRan: outcome.PullRan, busy: outcome.CheckoutBusy, duration: time.Since(start), prePullSHA: preSHA}
			reportProgress("syncing", fmt.Sprintf("Pulled team: %s", ws.TeamName))
		}(i, t.ws)
	}
	wg.Wait()

	// one line per cycle instead of one WARN per untried team
	var budgetSkipped int
	for _, r := range results {
		if r.skipped {
			budgetSkipped++
		}
	}
	if budgetSkipped > 0 {
		s.logger.Warn("team sync budget exhausted", "skipped", budgetSkipped, "total", len(targets), "cycle_budget", teamCycleTimeout)
	}

	// process results sequentially (registry updates, progress messages)
	var syncedCount int
	for _, r := range results {
		if r.skipped {
			// never tried: no failure, no workspace error, no backoff
			addResult(r.ws, "skipped", teamBudgetExhaustedMsg)
			skippedCount++
			continue
		}
		s.workspaceRegistry.SetSyncInProgress(r.ws.ID, false)
		if r.busy {
			const busyMsg = "checkout is busy with clone or cleanup"
			if forceSync {
				addResult(r.ws, "error", busyMsg)
			} else {
				addResult(r.ws, "skipped", busyMsg)
				skippedCount++
			}
			continue
		}

		if r.err != nil {
			s.refreshAfterAuthFailure(ctx, r.err)
			s.workspaceRegistry.SetWorkspaceError(r.ws.ID, r.err.Error())
			// See teamFailureTakesBackoff for why this is a two-input
			// decision and not an error-shape test.
			var suspended bool
			if teamFailureTakesBackoff(r.err, r.pullRan) {
				s.workspaceRegistry.RecordSyncFailure(r.ws.ID)
			} else {
				fingerprint, fpErr := worktreeFingerprint(ctx, r.ws.Path)
				suspended = fpErr == nil && s.workspaceRegistry.RecordSyncFailureFingerprint(r.ws.ID, fingerprint)
				if fpErr != nil {
					s.workspaceRegistry.RecordSyncFailure(r.ws.ID)
				}
			}
			s.recordSyncStateFailure(r.ws.Path)
			s.logger.Debug("team context pull failed", "team", r.ws.TeamName, "error", r.err, "suspended", suspended)
			s.metrics.RecordTeamSyncError()
			if progress != nil {
				_ = progress.WriteStage("error", fmt.Sprintf("Team %s: %v", r.ws.TeamName, r.err))
			}
			addResult(r.ws, "error", r.err.Error())
			continue
		}

		s.workspaceRegistry.ClearWorkspaceError(r.ws.ID)
		s.workspaceRegistry.ClearSyncFailures(r.ws.ID)
		if s.issues != nil {
			// Keyed on ws.ID because that's what shouldSyncOrBypass(ws.ID,
			// ...) actually set it with — NOT the same key pullTeamContext
			// uses for its own repo-scoped issues (repoName :=
			// filepath.Base(path)). The two read alike but are set by
			// different code with different keys; pullManagedRepo-raised
			// issues (GitLock, MergeConflict, Diverged, RebaseStuck) are
			// cleared inside pullTeamContext instead, next to where they're
			// raised, so the key is never re-derived or guessed here.
			s.issues.ClearIssue(IssueTypeSyncBackoff, r.ws.ID)
			// the clone-failure issue is also keyed on the workspace ID
			s.issues.ClearIssue(IssueTypeCloneFailed, r.ws.ID)
		}

		mCfg := s.applySparseCheckout(ctx, r.ws.Path)
		if mCfg != nil {
			if mCfg.SyncIntervalMin > 0 {
				s.workspaceRegistry.SetSyncIntervalMin(r.ws.Path, mCfg.SyncIntervalMin)
			}
			if mCfg.GCIntervalDays > 0 {
				s.workspaceRegistry.SetGCInterval(r.ws.Path, mCfg.GCIntervalDays)
			}
		}

		if _, skipped := s.configSyncSkipped.Load(r.ws.ID); !skipped {
			if err := s.workspaceRegistry.UpdateConfigLastSync(r.ws.ID); err != nil {
				if strings.Contains(err.Error(), "project not initialized") {
					s.logger.Debug("skipping config last sync for uninitialized workspace", "team", r.ws.TeamName, "path", r.ws.Path)
					s.configSyncSkipped.Store(r.ws.ID, true)
				} else {
					s.logger.Warn("failed to update config last sync", "team", r.ws.TeamName, "path", r.ws.Path, "error", err)
				}
			}
		}

		s.recordSyncState(ctx, r.ws.Path)

		// open team whisper store (once per team) and relay murmurs after successful sync
		if s.whisperRegistry != nil && s.murmurRelay != nil {
			if !s.whisperRegistry.HasTeamStore(r.ws.TeamID) {
				ep := s.workspaceRegistry.GetEndpoint()
				teamWhisperDir := paths.TeamWhisperDBDir(r.ws.TeamID, ep)
				// defense-in-depth: never open a whisper store against a GC
				// staging directory. The canonical path should never have
				// these suffixes; this guards against a partial GC swap.
				if teamWhisperDir != "" && !isGCStagingPath(teamWhisperDir) {
					dbPath := filepath.Join(teamWhisperDir, "whisper.db")
					if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err == nil {
						teamStore, err := whisperstore.Open(dbPath)
						if err != nil {
							s.logger.Warn("failed to open team whisper store", "team", r.ws.TeamName, "error", err)
						} else {
							s.whisperRegistry.AddTeamStore(r.ws.TeamID, teamStore)
						}
					}
				}
			}
			// always relay murmurs (even if store was already registered)
			s.murmurRelay.RelayFromPath(r.ws.Path, "team")
		}

		syncedCount++

		s.recordSync("team_context", r.ws.ID, r.duration, 0)
		s.metrics.RecordTeamSync()
		s.recordActivity()

		// What this pull actually changed, computed once for the two consumers
		// below. Primary team only — it avoids whisper noise from secondary team
		// contexts, and it is also the correct scope for skills:
		// config.FindRepoTeamContext resolves THIS repo's own team and never a
		// cross-team context, so a secondary team's skills could not materialize
		// here even if they changed.
		var changedFiles []string
		if r.ws.TeamID == s.workspaceRegistry.ProjectTeamID() {
			changedFiles = s.detectChangedFiles(r.ws.Path, r.prePullSHA)
		}

		// emit trigger whispers for team context file changes
		if s.whisperRegistry != nil {
			if len(changedFiles) > 0 {
				s.logger.Debug("team context changes detected",
					"team", r.ws.TeamName, "count", len(changedFiles))
				for _, cf := range changedFiles {
					id, _ := uuid.NewV7()
					if err := s.whisperRegistry.Add("ledger", whisperstore.WhisperEntry{
						ID:         id.String(),
						Scope:      "ledger",
						Type:       whisperstore.WhisperTrigger,
						Source:     "team-context",
						Topic:      "team-context",
						Content:    fmt.Sprintf("Team context updated: %s", cf),
						Importance: whisperstore.ImportanceNormal,
						CreatedAt:  time.Now(),
					}); err != nil {
						s.logger.Warn("failed to add team context trigger whisper", "team", r.ws.TeamName, "file", cf, "error", err)
					}
				}
			}
		}

		// A team skill that changed in the remote is still not in any repository
		// until something reconciles it. This is that something.
		s.reconcileTeamSkills(changedFiles)

		s.logger.Debug("team context synced", "team", r.ws.TeamName, "duration", r.duration)
		if progress != nil {
			_ = progress.WriteStage("synced", fmt.Sprintf("Team %s synced", r.ws.TeamName))
		}
		addResult(r.ws, "synced", "")
	}

	if progress != nil {
		msg := fmt.Sprintf("Synced %d, skipped %d team context(s)", syncedCount, skippedCount)
		if cloningCount > 0 {
			msg += fmt.Sprintf(", cloning %d in background", cloningCount)
		}
		_ = progress.WriteStage("complete", msg)
	}

	// reconcile open whisper stores against the current team set: if a team
	// has been removed from config / credentials, close its store so we
	// don't pin SQLite FDs for teams the user no longer works with. The
	// next sync that re-discovers the team will lazily reopen via
	// AddTeamStore above.
	if s.whisperRegistry != nil {
		currentTeamIDs := make(map[string]struct{}, len(teamContexts))
		for _, ws := range teamContexts {
			currentTeamIDs[ws.TeamID] = struct{}{}
		}
		for _, openTeamID := range s.whisperRegistry.TeamIDs() {
			if _, ok := currentTeamIDs[openTeamID]; ok {
				continue
			}
			s.logger.Debug("closing whisper store for team no longer in config",
				"team_id", openTeamID)
			s.whisperRegistry.CloseTeamStore(openTeamID)
		}
	}

	return outcomes, nil
}

// worktreeFingerprint returns a content-independent identifier for the
// worktree state that caused a failed sync. It deliberately hashes porcelain
// output so logs and status never expose local filenames or data.
//
// Returns "" for a CLEAN worktree. A clean tree hashes to sha256("") — the
// same constant on every repo, every time — so "the fingerprint repeated"
// would carry no evidence that the checkout caused the failure.
// RecordSyncFailureFingerprint skips suspension on an empty fingerprint, so
// this routes clean-tree failures to ordinary backoff. Nothing is lost: the
// unbounded-autostash harm that motivated suspension needs local changes to
// stash, which a clean tree does not have.
func worktreeFingerprint(ctx context.Context, repoPath string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "status", "--porcelain=v1", "--untracked-files=all")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return "", nil
	}
	sum := sha256.Sum256(out)
	return fmt.Sprintf("%x", sum), nil
}

// teamFailureTakesBackoff decides how one failed team-context sync cycle is
// recorded: true for the ordinary bounded exponential backoff, false for the
// permanent worktree-fingerprint suspension.
//
// Permanent suspension is reserved for failures the LOCAL checkout causes
// deterministically (ADR-024 / issue #767: an LFS double-encode that no pull
// could ever settle, whose retries piled up autostash entries without bound).
// A network failure repeats identically too, but resolves on its own —
// suspending it stopped team-context sync for hours after a laptop sleep while
// getErrorHint still promised "Will retry automatically" (#906).
//
// A PRE-pull index-probe failure joins the transient failures, even though it
// is local. "git could not read the index" is produced identically by a corrupt
// .git/index and by a momentary fork/IO/timeout blip, so nothing in the error
// separates settled from unclassifiable and this codebase's retry rule makes it
// retryable. It is also not the failure the fingerprint guard was built for:
// #767's unbounded autostash pile needs a pull that RAN, and a probe that
// aborted the cycle before any fetch leaves nothing to accumulate. The durable
// case is not hidden by that — it is already loud as IssueTypeRepoIntegrity,
// which a silent permanent suspension would only bury.
//
// pullRan is what makes that reasoning sound, and the sentinel alone is NOT
// enough: classifyAutostashFailure JOINS gitutil.ErrConflictProbeFailed onto an
// existing pull error, so a pull that ran, failed deterministically (a dirty
// worktree it can never settle), and was then followed by a failed index read
// carries the very same sentinel — and that is precisely the #767 case that
// must reach suspension. The bool is a structural fact about the cycle that no
// joined error chain can report.
func teamFailureTakesBackoff(err error, pullRan bool) bool {
	if isTransientSyncError(err) {
		return true
	}
	return !pullRan && errors.Is(err, gitutil.ErrConflictProbeFailed)
}

// isTransientSyncError reports whether a failed pull is environmental —
// network, DNS, or a server that was unreachable — rather than caused by the
// local checkout. Transient failures must never trigger the permanent
// fingerprint suspension: they clear on their own, and bounded exponential
// backoff already paces the retries.
//
// The matched substrings are git/curl transport wording, deliberately kept in
// sync with humanizeError's network cases in status_display.go — that function
// renders these same errors to users as "network may be offline".
func isTransientSyncError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"could not resolve host",
		"resolving timed out",
		"no such host",
		"connection timed out",
		"operation timed out",
		"connection refused",
		"connection reset",
		"network is unreachable",
		"network is down",
		"temporary failure in name resolution",
		"ssl connect error",
		"gnutls_handshake() failed",
		"empty reply from server",
		"failed to connect to",
		"unexpected disconnect",
		"the remote end hung up unexpectedly",
		"early eof",
		"context deadline exceeded",
		"i/o timeout",
		"502 bad gateway",
		"503 service unavailable",
		"504 gateway",
		// Git's OWN wording for an HTTP error, which is what actually reaches
		// this function. git-remote-https reports
		//   "The requested URL returned error: 503"
		// and never the reason phrase, so the three markers above — written
		// from how a browser or proxy phrases it — matched nothing. A real
		// sageox.ai 503 was therefore classified as a HARD failure: no retry,
		// and the operator told their sync "failed" for an outage that would
		// have cleared itself.
		"returned error: 500",
		"returned error: 502",
		"returned error: 503",
		"returned error: 504",
		// A 5xx often returns an HTML error page where git expects the smart-HTTP
		// protocol, and git reports the parse failure rather than the status.
		// Same cause, same retryable answer.
		"expected flush after ref listing",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// teamPullOutcome carries the structural facts about one team-context pull
// that its error value cannot express. doTeamSync's retry routing needs to know
// whether the cycle actually ran a pull, and no error chain can say so:
// classifyAutostashFailure JOINS a failed index probe onto whatever the pull
// already reported, so the same gitutil.ErrConflictProbeFailed sentinel turns
// up both when nothing ran and when a pull ran and failed deterministically.
type teamPullOutcome struct {
	// PullRan mirrors ManagedRepoPullResult.PullRan for this cycle. False for
	// every path that returns before the fetch+pull — including a corrupt-repo
	// move-aside and every skip.
	PullRan      bool
	CheckoutBusy bool
}

// pullTeamContext performs a git pull on a single team context repo.
// Returns a nil error if the remote is unchanged.
//
// Multi-daemon deduplication: Users often work on multiple repos that share
// the same team context (e.g., 5-6 project repos all pointing to one team
// context directory). Each repo has its own daemon, so without coordination,
// they'd all try to git pull the same team context simultaneously.
//
// The endpoint ownership lease selects one background sync daemon, and the
// per-repository lock serializes it with on-demand syncs. Under that lock,
// ls-remote skips unchanged repos. A recent fetch must not delay a new commit.
//
// Change Detection: After a successful pull, this function compares file states
// before and after to detect changes in key team context files (distilled discussions,
// agent definitions, etc.). When changes are detected, a notification marker is written
// so that CLI commands can "whisper" updates to agents.
func (s *SyncScheduler) pullTeamContext(ctx context.Context, path string) (teamPullOutcome, error) {
	var outcome teamPullOutcome
	var acquired bool
	err := gitutil.WithPreCloneLock(ctx, path, func() error {
		acquired = true
		var err error
		outcome, err = s.pullTeamContextWithCheckout(ctx, path)
		return err
	})
	if !acquired && gitutil.IsPreCloneLockBusy(err) {
		return teamPullOutcome{CheckoutBusy: true}, nil
	}
	return outcome, err
}

func (s *SyncScheduler) pullTeamContextWithCheckout(ctx context.Context, path string) (teamPullOutcome, error) {
	repoName := filepath.Base(path)

	// read manifest before pull to get auto-resolve prefixes. The manifest
	// is already on disk from the previous clone/pull. If missing, ParseFile
	// returns the team-context fallback config, which includes
	// DefaultResolveRules.
	manifestPath := filepath.Join(path, ".sageox", "sync.manifest")
	mCfg := manifest.ParseFile(manifestPath, manifest.RepoKindTeamContext)

	result := s.pullManagedRepo(ctx, ManagedRepoPullOpts{
		// Discussion dirs are ID-named and full of near-identical JSON, so when
		// upstream deletes one discussion and adds another, rename detection
		// pairs them and any local change to the deleted one becomes a false
		// rename/delete conflict that suspends sync. Cost: a real upstream
		// rename racing a local edit of that same file now surfaces as
		// modify/delete instead of following the rename, which suspends sync
		// the same way until it is resolved. The local edit is kept (in the
		// worktree and the autostash), never discarded.
		ImmutablePaths:    true,
		NoSymlinks:        true,
		RepoPath:          path,
		RepoName:          repoName,
		ProjectRoot:       s.config.ProjectRoot,
		SyncInterval:      s.config.TeamContextSyncInterval,
		SkipFetchAgeCheck: true,
		ValidateIntegrity: true,
		DetectDivergence:  true,
		ResolveRules:      mCfg.ResolveRules,
		MayResolveDiscussionsIndex: func() bool {
			cfg := manifest.ParseFile(manifestPath, manifest.RepoKindTeamContext)
			// Without the team's own rules, an opt-out could go unseen.
			return !cfg.Fallback && !slices.ContainsFunc(manifest.AutoResolveDenyPaths(cfg.ResolveRules), func(deny string) bool {
				return strings.HasPrefix(gitutil.DiscussionsIndexPath, deny)
			})
		},
		EnsureKBMergeAttrs: true, // shared kb resilience for team-context wedges
		Logger:             s.logger,
	})
	outcome := teamPullOutcome{PullRan: result.PullRan}

	// corrupt repo: move aside so background clone picks it up next cycle.
	// The local path is now GONE, so this sync did not produce usable context —
	// return an error (not nil) so callers report it as failed rather than
	// "synced". The next sync cycle re-clones it (anti-entropy); until then the
	// team context is genuinely not present.
	if result.CorruptRepo {
		backupPath := fmt.Sprintf("%s.bak.%d", path, time.Now().Unix())
		s.logger.Warn("team context repo corrupt, moving aside for re-clone",
			"path", path, "backup", backupPath)
		if err := os.Rename(path, backupPath); err != nil {
			s.logger.Error("failed to move corrupt team context aside", "error", err)
			return outcome, fmt.Errorf("corrupt team context at %s but rename failed: %w", path, err)
		}
		return outcome, fmt.Errorf("team context repo was corrupt and moved aside for re-clone; re-run after the daemon re-clones it (path: %s)", path)
	}

	// The repo exists and is not corrupt, so it is cloned: drop a clone_failed
	// issue left by an earlier attempt. `ox doctor --fix` repairs a clone
	// without going through the daemon's clone path, which is the only other
	// place that clears it, so the warning would otherwise print every session.
	// Before the skip branch: an unchanged remote skips every cycle.
	if s.issues != nil {
		s.issues.ClearIssue(IssueTypeCloneFailed, repoName)
	}

	// handle skip
	if result.Skipped {
		if result.Issue != nil && s.issues != nil {
			s.issues.SetIssue(*result.Issue)
		} else if s.issues != nil {
			s.issues.ClearIssue(IssueTypeGitLock, repoName)
		}
		s.clearDisprovedBySkip(repoName, result.SkipReason)
		// A rebase in progress leaves the working tree in a partial, possibly
		// inconsistent state — the team context is NOT safely usable, so return an
		// error rather than letting the caller report it as "synced". The other
		// skip reasons are benign and the on-disk context is usable: "remote
		// unchanged"/"recently fetched" mean already current, and "lock files
		// present" means another live daemon is actively syncing this shared
		// context (ox's multi-daemon dedup) while the files stay consistent.
		if result.SkipReason == skipReasonRebaseInProgress {
			return outcome, fmt.Errorf("team context not synced: rebase in progress (resolve the rebase, then re-run)")
		}
		// "Remote unchanged" is also how a clone AHEAD of its remote reads
		// (remoteRefCheck accepts a remote tip that is an ancestor of HEAD), so
		// this skip is exactly where an unpushed publish waits. The busy and
		// lock-file skips are not: something else holds the clone.
		if result.SkipReason == skipReasonRemoteUnchanged || result.SkipReason == skipReasonRecentlyFetched {
			s.pushTeamPublishCommits(ctx, path)
		}
		return outcome, nil
	}

	// handle errors
	if result.Err != nil {
		if result.Issue != nil {
			if result.Issue.Type == IssueTypeMergeConflict {
				s.metrics.RecordConflict()
			}
			if s.issues != nil {
				s.issues.SetIssue(*result.Issue)
			}
		}
		return outcome, result.Err
	}

	// clear lock issue on success
	if s.issues != nil {
		s.issues.ClearIssue(IssueTypeGitLock, repoName)
	}

	// sync succeeded - clear merge conflict, diverged, and stuck-rebase issues
	if s.issues != nil {
		s.issues.ClearIssue(IssueTypeMergeConflict, repoName)
		s.issues.ClearIssue(IssueTypeDiverged, repoName)
		// bd ox-baz5.3: team-context clones go through the same
		// pullManagedRepo recovery ladder as the ledger and can raise the
		// same stuck-rebase issue, keyed on this same repoName
		// (ManagedRepoPullOpts.RepoName above). See sync.go's doPull.
		s.issues.ClearIssue(IssueTypeRebaseStuck, repoName)
		// Same reasoning as doPull: a completed pull proves the index is
		// readable again, so the repo-integrity issue must not persist.
		s.issues.ClearIssue(IssueTypeRepoIntegrity, repoName)
	}
	s.clearErrors(repoName)

	// The one push leg a team context has on the daemon side, deliberately
	// narrow: only `ox skills publish` commits, and only when nothing else is
	// ahead (see ShouldPushTeamPublishes). Best-effort; it never fails the pull.
	s.pushTeamPublishCommits(ctx, path)

	return outcome, nil
}

// applySparseCheckout reads the manifest from a team context repo and applies
// sparse-checkout rules. Returns the parsed ManifestConfig so callers can use
// SyncIntervalMin. Thin wrapper over applySparseFromManifest (sync_sparse.go)
// so kb sync and team-context sync share the same sparse application logic.
func (s *SyncScheduler) applySparseCheckout(ctx context.Context, tcPath string) *manifest.ManifestConfig {
	cfg := manifest.ParseFile(filepath.Join(tcPath, ".sageox", "sync.manifest"), manifest.RepoKindTeamContext)
	// a done context fails every git call; the refresh retries next cycle and
	// the pull error (if any) already explains why
	if ctx.Err() != nil {
		s.logger.Debug("skipping sparse-checkout refresh, context done", "path", tcPath, "error", ctx.Err())
		return cfg
	}
	_ = applySparseFromManifest(ctx, tcPath, cfg, manifest.RepoKindTeamContext, s.logger)
	return cfg
}

// twoPhaseClone delegates to the shared gitserver.TwoPhaseClone implementation,
// adding progress reporting and validation on top.
func (s *SyncScheduler) twoPhaseClone(ctx context.Context, cloneURL, repoPath string, progress *ProgressWriter) (*manifest.ManifestConfig, error) {
	if progress != nil {
		_ = progress.WriteStage("materializing", "Reading manifest and materializing files...")
	}

	result, err := gitserver.TwoPhaseClone(ctx, cloneURL, repoPath, manifest.RepoKindTeamContext)
	if err != nil {
		return nil, err
	}

	gitserver.ValidateTeamContextClone(repoPath, result.ManifestConfig)

	s.logger.Info("two-phase clone complete", "path", repoPath, "sparse_paths", result.SparsePaths)
	return result.ManifestConfig, nil
}

// TeamContextStatus returns the current team context sync status.
// Uses the WorkspaceRegistry for a unified view of workspace state.
func (s *SyncScheduler) TeamContextStatus() []TeamContextSyncStatus {
	return s.workspaceRegistry.GetTeamContextStatus()
}

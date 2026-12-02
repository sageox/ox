package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/manifest"
	"github.com/sageox/ox/internal/paths"
)

// gcResult indicates the outcome of a blue-green GC attempt.
type gcResult int

const (
	gcSuccess        gcResult = iota // reclone completed successfully
	gcSkippedDirty                   // skipped: local changes could not be preserved
	gcSkippedLocked                  // skipped: another GC holds the workspace lock
	gcFailed                         // reclone attempted but failed (clone, validation, or swap error)
	gcSkippedNoSpace                 // Team Context only: no room for a second copy, or the clone was stopped at the free-space floor
)

// gcMinFreeBytes is the free space a Team Context reclone leaves for everything
// else on the machine. The reclone starts only if a fresh clone, sized by
// gcSecondCopyFits, fits above it. A running reclone reads free space every
// gcFreeSpacePoll and is stopped once it is below the floor, so what it writes
// between two readings can go past it. On a 15 GB disk, a reclone that did not
// fit filled the disk, and the ENOSPC killed an agent's turn.
const gcMinFreeBytes = 1 << 30

// gcFreeSpacePoll is how often a running Team Context reclone measures free
// space.
const gcFreeSpacePoll = time.Second

// startPeriodicGC keeps reclone I/O off the scheduler loop. Track it for the
// same bounded shutdown drain as manually triggered GC.
func (s *SyncScheduler) startPeriodicGC(ctx context.Context) <-chan struct{} {
	if atomic.LoadInt32(&s.gcInProgress) != 0 || !s.addClone() {
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer s.cloneWg.Done()
		defer close(done)
		taskCtx, span := s.tracer.StartTask(ctx, "daemon:gc_check")
		defer span.End()
		s.checkAndRunGC(taskCtx)
	}()
	return done
}

func gcBackupPath(path string) string {
	return filepath.Clean(path) + ".old"
}

// gcKeptMarkerPath marks the previous checkout at gcBackupPath(path) as kept on
// purpose: its swap finished, so it is never recovered as an interrupted one.
func gcKeptMarkerPath(path string) string {
	return filepath.Clean(path) + ".gc-kept"
}

// checkAndRunGC keeps the Ledger phase serialized with watcher validation and
// outbox draining. The scheduler pauses both until Ledger cleanup completes. Launch Team Context cleanup before the Ledger phase so a stalled
// Ledger reclone cannot prevent recovery of an interrupted Team Context swap.
func (s *SyncScheduler) checkAndRunGC(ctx context.Context) <-chan struct{} {
	// only one GC at a time
	if !atomic.CompareAndSwapInt32(&s.gcInProgress, 0, 1) {
		s.logger.Debug("gc: already in progress, skipping check")
		return nil
	}
	var active atomic.Int32
	active.Store(1)
	finish := func() {
		if active.Add(-1) == 0 {
			atomic.StoreInt32(&s.gcInProgress, 0)
		}
	}
	defer finish()

	if err := s.workspaceRegistry.LoadFromConfig(); err != nil {
		s.logger.Warn("gc: failed to load workspace registry", "error", err)
		return nil
	}

	teams := s.workspaceRegistry.GetTeamContexts()
	var teamDone chan struct{}
	if len(teams) > 0 && ctx.Err() == nil && s.addClone() {
		active.Add(1)
		teamDone = make(chan struct{})
		go func() {
			defer s.cloneWg.Done()
			defer close(teamDone)
			defer finish()
			taskCtx, span := s.tracer.StartTask(ctx, "daemon:team_context_gc")
			defer span.End()
			s.checkTeamContextGC(taskCtx, teams)
		}()
	}
	s.checkLedgerAndBubbleGC(ctx)
	return teamDone
}

func (s *SyncScheduler) checkTeamContextGC(ctx context.Context, teamContexts []WorkspaceState) {
	for _, ws := range teamContexts {
		if ws.Exists {
			s.reportIncompleteTeamContext(ws)
			s.reportKeptCheckout(ws)
		}
	}
	for _, ws := range teamContexts {
		// a kept previous checkout waits for the triggers and backoff below
		_, keptErr := os.Stat(gcKeptMarkerPath(ws.Path))
		interruptedSwap := keptErr != nil && gitutil.IsGitRepo(gcBackupPath(ws.Path))
		if (!ws.Exists && !interruptedSwap) || ws.CloneURL == "" {
			continue
		}

		// skip if clone is in flight
		if _, loaded := s.cloneInFlight.Load(ws.ID); loaded {
			continue
		}

		// trigger 1: GC interval exceeded
		intervalDays := ws.GCIntervalDays
		if intervalDays <= 0 {
			intervalDays = manifest.DefaultGCIntervalDays
		}
		interval := time.Duration(intervalDays) * 24 * time.Hour
		intervalExceeded := ws.LastGCTime.IsZero() || time.Since(ws.LastGCTime) >= interval

		// trigger 2: full clone detected (upgrade pre-v4 installs to partial clone)
		fullClone := !isPartialClone(ws.Path)

		if !intervalExceeded && !fullClone && !interruptedSwap {
			continue
		}
		// A reclone that failed or did not fit waits out its backoff, whichever
		// trigger made it due. An interrupted swap does not wait: recovering it
		// clones nothing, and the reclone that follows is still checked for space.
		if !interruptedSwap && time.Now().Before(ws.NextGCAttempt) {
			continue
		}

		reason := "interval exceeded"
		if fullClone {
			reason = "full clone upgrade"
		}
		if interruptedSwap {
			reason = "interrupted swap"
		}
		s.logger.Info("gc: workspace due for reclone", "team", ws.TeamName, "id", ws.ID,
			"reason", reason, "interval_days", intervalDays, "last_gc", ws.LastGCTime)

		// Process one reclone at a time within the GC worker.
		result := s.runBlueGreenGC(ctx, ws)
		if result == gcSkippedLocked {
			continue // no reclone started, so try the next due checkout
		}

		if result == gcFailed || result == gcSkippedNoSpace {
			next := s.workspaceRegistry.RecordGCFailure(ws.ID)
			s.logger.Info("gc: reclone backing off", "team", ws.TeamName, "id", ws.ID, "next_attempt", next)
		}

		repoName := ws.TeamName
		if repoName == "" {
			repoName = ws.ID
		}
		if s.issues != nil {
			switch result {
			case gcSkippedDirty:
				// surface dirty workspace so ox doctor / ox daemon status can notify the user
				s.issues.SetIssue(DaemonIssue{
					Type:     IssueTypeDirtyWorkspace,
					Severity: SeverityWarning,
					Repo:     repoName,
					Summary:  "local changes could not be preserved for GC reclone (push failed or changes could not be captured)",
				})
			case gcSkippedNoSpace:
				s.issues.SetIssue(DaemonIssue{
					Type:     IssueTypeGCFailed,
					Severity: SeverityWarning,
					Repo:     repoName,
					Summary:  gcNoSpaceSummary,
				})
			case gcSuccess:
				s.issues.ClearIssue(IssueTypeDirtyWorkspace, repoName)
				s.issues.ClearIssue(IssueTypeGCFailed, repoName)
				s.issues.ClearIssue(IssueTypeSyncBackoff, ws.ID)
				// re-checked, not cleared: restoring local changes can delete a core file again
				s.reportIncompleteTeamContext(ws)
			}
		}
		// A reclone replaces the entire checkout, so any suspension recorded
		// against the OLD worktree's fingerprint no longer describes anything
		// that exists. Without this, a suspended team context stayed suspended
		// across reclones and only `ox sync --all-teams` could revive it.
		// Mirrors the ledger's post-GC ClearSyncFailures below.
		if result == gcSuccess {
			s.workspaceRegistry.ClearSyncFailures(ws.ID)
		}

		break // one GC per check cycle to avoid overloading
	}
}

func (s *SyncScheduler) checkLedgerAndBubbleGC(ctx context.Context) {
	// ledger GC reclone — same blue-green pattern as team contexts
	if l := s.workspaceRegistry.GetLedger(); l != nil && (l.Exists || gitutil.IsGitRepo(gcBackupPath(l.Path))) && l.CloneURL != "" {
		s.reportKeptCheckout(*l)
		if _, loaded := s.cloneInFlight.Load(l.ID); !loaded {
			intervalDays := l.GCIntervalDays
			if intervalDays <= 0 {
				intervalDays = manifest.DefaultGCIntervalDays
			}
			interval := time.Duration(intervalDays) * 24 * time.Hour
			intervalExceeded := l.LastGCTime.IsZero() || time.Since(l.LastGCTime) >= interval
			fullClone := !isPartialClone(l.Path)
			_, keptErr := os.Stat(gcKeptMarkerPath(l.Path))
			interruptedSwap := keptErr != nil && gitutil.IsGitRepo(gcBackupPath(l.Path))

			// trigger 3: a genuinely wedged ledger (ahead AND behind for
			// longer than ledgerSyncWedgeAge) — checkAndRunGC's normal
			// triggers never catch this on their own because a wedge can
			// persist indefinitely without ever exceeding the GC interval.
			// Checked independently of the other two triggers whenever the
			// cooldown permits. An overdue interval or full-clone upgrade must
			// not hide divergence: those ordinary paths skip when the safety
			// push is rejected, which otherwise leaves the wedge untouched.
			//
			// Cooldown is tracked via s.lastWedgeCheck, NOT l.LastGCTime —
			// LastGCTime is updated by any successful GC regardless of
			// trigger reason, so an unrelated interval-triggered reclone
			// would otherwise silently delay the wedge CHECK itself (not
			// just repeated recovery attempts) by up to 2x
			// ledgerSyncWedgeAge if it happened to land shortly before an
			// unrelated wedge started forming.
			s.mu.Lock()
			wedgeCooldownElapsed := s.lastWedgeCheck.IsZero() || time.Since(s.lastWedgeCheck) >= ledgerGCWedgeCooldown
			s.mu.Unlock()
			wedged := false
			var wedgeAge time.Duration
			if wedgeCooldownElapsed {
				var lockBusy bool
				wedged, wedgeAge, _, lockBusy = s.ledgerSyncWedged(ctx, l.Path)
				// A lock-busy result means no check actually ran — spending
				// the cooldown on it would let frequent contention from the
				// daemon's own sync cycle silently disable wedge detection.
				// A canceled probe must remain retryable too.
				if !lockBusy && ctx.Err() == nil {
					s.mu.Lock()
					s.lastWedgeCheck = time.Now()
					s.mu.Unlock()
				}
			}

			if intervalExceeded || fullClone || wedged || interruptedSwap {
				reason := "interval exceeded"
				switch {
				case interruptedSwap:
					reason = "interrupted swap"
				case wedged:
					reason = "sync wedge detected"
				case fullClone:
					reason = "full clone upgrade"
				}
				s.logger.Info("gc: ledger due for reclone", "id", l.ID,
					"reason", reason, "interval_days", intervalDays, "last_gc", l.LastGCTime, "wedge_age", wedgeAge)

				// A confirmed wedge asks the reclone to capture and
				// carry forward unpushed commits that a plain push can't
				// land (diverged from remote), even when an interval or
				// full-clone trigger is due too. Fresh divergence keeps the
				// conservative gcSkippedDirty behavior.
				result, recovered := s.runBlueGreenGCOpts(ctx, *l, wedged)
				if s.issues != nil {
					switch {
					case result == gcSkippedDirty:
						s.issues.SetIssue(DaemonIssue{
							Type:     IssueTypeDirtyWorkspace,
							Severity: SeverityWarning,
							Repo:     "ledger",
							Summary:  "local changes could not be preserved for GC reclone (push failed or changes could not be captured)",
						})
					case result == gcSuccess && recovered:
						// recovered (not just wedged) means the diverge-capture
						// path actually ran and actually captured content — a
						// reclone that succeeded via the ordinary path (e.g.
						// the wedge resolved itself between detection and this
						// call) must not raise a "review and commit" alert for
						// content that was never actually recovered.
						s.issues.ClearIssue(IssueTypeDirtyWorkspace, "ledger")
						s.issues.ClearIssue(IssueTypeSessionConflictWedge, "ledger")
						// (sync-failure backoff is cleared inside
						// runBlueGreenGCOpts itself, gated on `recovered` —
						// see the comment there for why it lives at that
						// layer instead of here.)
						// the daemon never commits (.claude/rules/daemon-git.md)
						// — recovered content is uncommitted working-tree
						// changes after this reclone. Loud on purpose: this
						// needs a human/agent to review and commit it.
						s.issues.SetIssue(DaemonIssue{
							Type:            IssueTypeSessionConflictRecovered,
							Severity:        SeverityError,
							Repo:            "ledger",
							Summary:         "sessions recovered as uncommitted changes after a wedged-ledger reclone — review and commit",
							RequiresConfirm: true,
						})
					case result == gcSuccess:
						s.issues.ClearIssue(IssueTypeDirtyWorkspace, "ledger")
						if wedged {
							s.issues.ClearIssue(IssueTypeSessionConflictWedge, "ledger")
						}
					}
				}

				// reopen whisper store after ledger GC — the old sql.DB handle
				// points to a deleted inode after the rename-swap
				if result == gcSuccess {
					s.reopenWhisperStoreAfterGC()
				}
			}
		}
	}

	// knowledge-bubble GC — independent of ledger / team-context GC.
	s.TriggerKBGC(ctx)
}

// ledgerSyncWedgeAge is how long a ledger must be simultaneously ahead
// (unpushed local commits) and behind (remote has advanced) before it's
// considered wedged rather than transient lag an ordinary pull cycle will
// resolve on its own. Comfortably past the 30-minute backoff cap in
// workspace_registry.go's exponentialBackoff, so this never fires on a
// repo that's still within its normal retry window.
const ledgerSyncWedgeAge = 3 * time.Hour

// ledgerGCWedgeCooldown bounds how often a detected wedge can re-trigger a
// reclone. If the wedge condition persists after one reclone attempt (e.g.
// a concurrent writer keeps recreating divergence — see ox-q42i/ox-50d5),
// that's a signal to stop auto-acting and let severity escalation
// (escalateSessionConflictSeverity) raise the alarm instead of retrying
// every cycle.
const ledgerGCWedgeCooldown = 6 * time.Hour

// ledgerSyncWedged detects a ledger stuck simultaneously ahead and behind
// its remote for longer than ledgerSyncWedgeAge — the state a sessions/
// meta.json content conflict produces (see sessionConflictPaths in
// sync_managed.go), which checkAndRunGC's interval/full-clone triggers
// never catch on their own since a wedge can persist indefinitely without
// ever exceeding the GC interval.
//
// Deliberately git-plumbing only, not based on any in-memory daemon state
// (unlike workspace_registry.go's SyncFailures counter, which resets on
// daemon restart) — so detection survives across restarts during a
// multi-hour incident. Confirmed via a live fetch so a merely-offline
// machine, an explicitly supported normal state, is never mistaken for
// wedged.
func (s *SyncScheduler) ledgerSyncWedged(ctx context.Context, path string) (wedged bool, oldestUnpushedAge time.Duration, unpushedCount int, lockBusy bool) {
	ahead, err := revListCount(ctx, path, "@{upstream}..HEAD", "origin/main..HEAD")
	if err != nil || ahead <= 0 {
		return false, 0, 0, false
	}

	// bounded fetch to confirm we're actually online before concluding
	// wedged — a fetch failure means offline, not stuck. Locked (ADR-030
	// D1): this probe runs on its own schedule, concurrently with the
	// regular sync scheduler pull cycle in the SAME daemon process, so
	// without the per-clone lock its fetch could interleave with the pull
	// cycle's and corrupt FETCH_HEAD exactly like the 2026-09-02 incident.
	// A lock-busy result is treated the same as offline: not confirmed, not
	// wedged, retry next cycle.
	fetchErr := gitutil.WithRepoLock(ctx, path, func() error {
		_, err := gitutil.NewNetworkCmd(ctx, "-C", path, "fetch", "--quiet").CombinedOutput()
		return err
	})
	if fetchErr != nil {
		// A lock held by a concurrent ox process (the sync scheduler's own
		// pull cycle, most likely, since this probe now shares its lock)
		// is NOT the same signal as offline: the caller must not spend the
		// 6h cooldown on a cycle where no check actually happened, or
		// frequent lock contention could starve this detector indefinitely.
		return false, 0, ahead, gitutil.IsRepoLockBusy(fetchErr)
	}

	behind, err := revListCount(ctx, path, "HEAD..@{upstream}", "HEAD..origin/main")
	if err != nil || behind <= 0 {
		// ahead only, not behind — a plain push (gcPushUnpushedCommits)
		// resolves this; not wedged.
		return false, 0, ahead, false
	}

	oldestOutput, err := gitutil.RunGit(ctx, path, "log", "@{upstream}..HEAD", "--format=%ct")
	if err != nil {
		oldestOutput, err = gitutil.RunGit(ctx, path, "log", "origin/main..HEAD", "--format=%ct")
	}
	if err != nil {
		return false, 0, ahead, false
	}
	timestamps := strings.Fields(strings.TrimSpace(oldestOutput))
	if len(timestamps) == 0 {
		return false, 0, ahead, false
	}
	// git log lists newest-first; the last line is the oldest unpushed commit.
	oldestUnix, err := strconv.ParseInt(timestamps[len(timestamps)-1], 10, 64)
	if err != nil {
		return false, 0, ahead, false
	}

	age := time.Since(time.Unix(oldestUnix, 0))
	return age >= ledgerSyncWedgeAge, age, ahead, false
}

// revListCount runs `git rev-list --count <range>`, falling back to
// fallbackRange when the primary range fails (typically because
// @{upstream} has no tracking branch configured).
func revListCount(ctx context.Context, path, primaryRange, fallbackRange string) (int, error) {
	output, err := gitutil.RunGit(ctx, path, "rev-list", "--count", primaryRange)
	if err != nil {
		output, err = gitutil.RunGit(ctx, path, "rev-list", "--count", fallbackRange)
		if err != nil {
			return 0, err
		}
	}
	return strconv.Atoi(strings.TrimSpace(output))
}

// isNonFastForwardErr reports whether a git push failure looks like a
// non-fast-forward rejection (remote has commits we don't have) rather than
// an auth/network/LFS/protected-branch failure — mirrors the substring-match
// style already used for LFS errors in gcPushUnpushedCommits.
//
// Deliberately does NOT match on the bare word "rejected": both a genuine
// non-fast-forward push and a protected-branch/hook rejection use "rejected"
// somewhere in their git output ("[rejected]" is the generic push-refusal
// prefix; the actual reason is a separate suffix like "(non-fast-forward)"
// or "(protected branch hook declined)"). Matching on "rejected" alone would
// route protected-branch/hook failures into the diverge-capture path, which
// is only correct for genuine divergence.
func isNonFastForwardErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "non-fast-forward") ||
		strings.Contains(msg, "fetch first")
}

// TriggerGC forces a GC reclone of all eligible team contexts, bypassing the interval check.
// Returns immediately if GC is already in progress. Runs synchronously.
//
// Do not convert this to run in the background: CLI binaries that predate
// trigger_gc_async (before v0.12.0) send trigger_gc from `ox doctor --gc` and
// print the reclone counts from this response. Use TriggerGCAsync for callers
// that must not block on a multi-minute reclone.
//
// This does not run kb GC; TriggerKBGC does.
func (s *SyncScheduler) TriggerGC(ctx context.Context) *TriggerGCResponse {
	if !atomic.CompareAndSwapInt32(&s.gcInProgress, 0, 1) {
		return &TriggerGCResponse{Skipped: 1}
	}
	defer atomic.StoreInt32(&s.gcInProgress, 0)
	return s.runTriggerGC(ctx)
}

// TriggerGCAsync forces a GC reclone of all eligible team contexts in a
// background goroutine, mirroring daemonServiceImpl.Doctor()'s async
// pattern: the caller's IPC read deadline is milliseconds, but a
// blue-green reclone can take minutes, so the work must not run on the
// request path. Single-flight via the same gcInProgress guard TriggerGC
// uses — a concurrent call while GC is running returns AlreadyRunning
// instead of queuing a second sweep. The goroutine is tracked via the
// same cloneWg used for background clones so daemon shutdown can bound
// how long it waits for in-flight GC work (see waitClones).
func (s *SyncScheduler) TriggerGCAsync(ctx context.Context) *TriggerGCResponse {
	if !atomic.CompareAndSwapInt32(&s.gcInProgress, 0, 1) {
		return &TriggerGCResponse{AlreadyRunning: true}
	}
	if !s.addClone() {
		// scheduler is shutting down — don't spawn new background work
		atomic.StoreInt32(&s.gcInProgress, 0)
		return &TriggerGCResponse{Skipped: 1}
	}
	go func() {
		defer s.cloneWg.Done()
		defer atomic.StoreInt32(&s.gcInProgress, 0)
		if s.gcAsyncTestHook != nil {
			s.gcAsyncTestHook()
		}
		s.runTriggerGC(ctx)
	}()
	return &TriggerGCResponse{BackgroundStarted: true}
}

// runTriggerGC performs the forced-reclone sweep across team contexts and
// the ledger. Callers must already hold the gcInProgress single-flight
// guard (both TriggerGC and TriggerGCAsync do).
func (s *SyncScheduler) runTriggerGC(ctx context.Context) *TriggerGCResponse {
	if err := s.workspaceRegistry.LoadFromConfig(); err != nil {
		return &TriggerGCResponse{Errors: []string{fmt.Sprintf("load registry: %v", err)}}
	}

	resp := &TriggerGCResponse{}
	teamContexts := s.workspaceRegistry.GetTeamContexts()
	for _, ws := range teamContexts {
		if (!ws.Exists && !gitutil.IsGitRepo(gcBackupPath(ws.Path))) || ws.CloneURL == "" {
			continue
		}
		if _, loaded := s.cloneInFlight.Load(ws.ID); loaded {
			resp.Skipped++
			continue
		}

		s.logger.Info("trigger_gc: forced reclone", "team", ws.TeamName, "id", ws.ID)
		name := ws.TeamName
		if name == "" {
			name = ws.ID
		}

		result := s.runBlueGreenGC(ctx, ws)
		// A forced reclone ignores the backoff, but one that fails still sets it,
		// so the next periodic check does not repeat the same clone at once.
		if result == gcFailed || result == gcSkippedNoSpace {
			s.workspaceRegistry.RecordGCFailure(ws.ID)
		}
		switch result {
		case gcSuccess:
			resp.Triggered++
			if s.issues != nil {
				s.issues.ClearIssue(IssueTypeDirtyWorkspace, name)
				s.issues.ClearIssue(IssueTypeGCFailed, name)
				s.reportIncompleteTeamContext(ws)
				// Keyed on ws.ID, not name: shouldSyncOrBypass raises
				// SyncBackoff with the workspace ID, while the two issues
				// above are keyed by display name. The two read alike.
				s.issues.ClearIssue(IssueTypeSyncBackoff, ws.ID)
			}
			// A forced reclone replaces the checkout just as the interval-driven
			// one does, so it must also retire a suspension recorded against the
			// worktree that no longer exists. Without this, `ox doctor --gc`
			// looked like a recovery path but left background sync skipped.
			s.workspaceRegistry.ClearSyncFailures(ws.ID)
		case gcSkippedDirty:
			resp.Errors = append(resp.Errors, fmt.Sprintf("%s: local changes could not be preserved for GC", name))
			if s.issues != nil {
				s.issues.SetIssue(DaemonIssue{
					Type:     IssueTypeDirtyWorkspace,
					Severity: SeverityWarning,
					Repo:     name,
					Summary:  "local changes could not be preserved for GC reclone (push failed or changes could not be captured)",
				})
			}
		case gcSkippedLocked:
			// another GC holds the workspace lock — not a dirty workspace,
			// just a concurrency skip
			resp.Skipped++
		case gcSkippedNoSpace:
			resp.Errors = append(resp.Errors, name+": "+gcNoSpaceSummary)
			if s.issues != nil {
				s.issues.SetIssue(DaemonIssue{
					Type:     IssueTypeGCFailed,
					Severity: SeverityWarning,
					Repo:     name,
					Summary:  gcNoSpaceSummary,
				})
			}
		case gcFailed:
			resp.Errors = append(resp.Errors, fmt.Sprintf("%s: reclone failed (check daemon logs)", name))
			// TriggerGCAsync discards this response's return value, so the
			// IssueTracker is the only way a background GC failure becomes
			// visible (via `ox daemon status`).
			if s.issues != nil {
				s.issues.SetIssue(DaemonIssue{
					Type:     IssueTypeGCFailed,
					Severity: SeverityError,
					Repo:     name,
					Summary:  "GC reclone failed (check daemon logs)",
				})
			}
		}
	}

	// ledger GC reclone
	if l := s.workspaceRegistry.GetLedger(); l != nil && (l.Exists || gitutil.IsGitRepo(gcBackupPath(l.Path))) && l.CloneURL != "" {
		if _, loaded := s.cloneInFlight.Load(l.ID); !loaded {
			s.logger.Info("trigger_gc: forced ledger reclone", "id", l.ID)
			// A forced repair is an explicit recovery request, so preserve
			// diverged local commits as working-tree changes rather than
			// skipping the one broken state the repair is meant to fix.
			result, recovered := s.runBlueGreenGCOpts(ctx, *l, true)
			switch result {
			case gcSuccess:
				resp.LedgerTriggered = true
				if s.issues != nil {
					s.issues.ClearIssue(IssueTypeDirtyWorkspace, "ledger")
					s.issues.ClearIssue(IssueTypeGCFailed, "ledger")
					if recovered {
						s.issues.ClearIssue(IssueTypeSessionConflictWedge, "ledger")
						s.issues.SetIssue(DaemonIssue{
							Type:            IssueTypeSessionConflictRecovered,
							Severity:        SeverityError,
							Repo:            "ledger",
							Summary:         "sessions recovered as uncommitted changes after a forced Ledger reclone — review and commit",
							RequiresConfirm: true,
						})
					}
				}
				// runBlueGreenGC closes the whisper store before the rename to release
				// SQLite's mmap; reopen it now so writes don't silently fail until the
				// next daemon restart.
				s.reopenWhisperStoreAfterGC()
			case gcSkippedDirty:
				resp.Errors = append(resp.Errors, "ledger: local changes could not be preserved for GC")
				if s.issues != nil {
					s.issues.SetIssue(DaemonIssue{
						Type:     IssueTypeDirtyWorkspace,
						Severity: SeverityWarning,
						Repo:     "ledger",
						Summary:  "local changes could not be preserved for GC reclone (push failed or changes could not be captured)",
					})
				}
			case gcSkippedLocked:
				// another GC holds the workspace lock — counted as skip
				resp.Skipped++
			case gcFailed:
				resp.Errors = append(resp.Errors, "ledger: reclone failed (check daemon logs)")
				if s.issues != nil {
					s.issues.SetIssue(DaemonIssue{
						Type:     IssueTypeGCFailed,
						Severity: SeverityError,
						Repo:     "ledger",
						Summary:  "GC reclone failed (check daemon logs)",
					})
				}
			}
		}
	}

	return resp
}

// acquireGCLock creates an exclusive filesystem lock for workspace GC.
// Returns the lock file handle on success, or an error if the lock is already held.
func acquireGCLock(lockPath string) (*os.File, error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("gc lock create failed: %w", err)
		}
		// lock file exists — check if stale (>5 min old = likely crashed process)
		if info, statErr := os.Stat(lockPath); statErr == nil {
			if time.Since(info.ModTime().UTC()) > 5*time.Minute {
				// stale lock from a crashed process — remove and retry once
				_ = os.Remove(lockPath)
				return os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
			}
		}
		return nil, fmt.Errorf("gc lock held: %w", err)
	}
	return f, nil
}

// releaseGCLock closes and removes the GC lock file.
func releaseGCLock(f *os.File, lockPath string) {
	_ = f.Close()
	_ = os.Remove(lockPath)
}

// runBlueGreenGC performs a blue-green reclone for a single workspace (team context or ledger).
// Steps: preserve local state → clone .new → validate → atomic swap → remove old → restore state.
//
// GC is a disk-space optimization — it should never impair the user experience.
// Local changes (unpushed commits, uncommitted edits, untracked files) are preserved
// across the reclone. If preservation fails, GC is skipped rather than risk data loss.
func (s *SyncScheduler) runBlueGreenGC(ctx context.Context, ws WorkspaceState) gcResult {
	result, _ := s.runBlueGreenGCOpts(ctx, ws, false)
	return result
}

// runBlueGreenGCOpts is runBlueGreenGC with captureUnpushedOnDiverge
// exposed. Kept as a separate entry point (rather than adding the param to
// runBlueGreenGC directly) so every existing caller — 50+ call sites across
// the test suite — keeps its current, unchanged behavior with zero edits;
// only the new ledger-wedge trigger in checkAndRunGC calls this directly.
//
// The second return value is true only when the diverge-capture path
// actually ran AND actually captured content (gcCaptureDiff found a
// non-empty diff). It is NOT a synonym for "captureUnpushedOnDiverge was
// requested" or "the reclone succeeded" — a reclone can succeed via the
// ordinary path even when the caller passed captureUnpushedOnDiverge=true
// (e.g. the wedge condition resolved itself between detection and this
// call, so the push just succeeded normally). Callers must gate anything
// implying "there is recovered content for a human to review" on this
// value specifically, not on gcSuccess or on their own pre-call wedge
// sample.
func (s *SyncScheduler) runBlueGreenGCOpts(ctx context.Context, ws WorkspaceState, captureUnpushedOnDiverge bool) (result gcResult, recovered bool) {
	ws.Path = filepath.Clean(ws.Path)
	if ws.Type != WorkspaceTypeTeamContext {
		return s.recloneWorkspaceForGC(ctx, ws, captureUnpushedOnDiverge)
	}
	// The Git lock lives in the clone being replaced. Use the stable path
	// lock shared by Team Context pulls and clone setup across the swap.
	acquired, err := gitutil.TryWithPreCloneLock(ws.Path, func() error {
		result, recovered = s.recloneWorkspaceForGC(ctx, ws, captureUnpushedOnDiverge)
		return nil
	})
	if err != nil {
		s.logger.Warn("gc: cannot lock Team Context checkout", "path", ws.Path, "error", err)
		return gcFailed, false
	}
	if !acquired {
		return gcSkippedLocked, false
	}
	return result, recovered
}

func (s *SyncScheduler) recloneWorkspaceForGC(ctx context.Context, ws WorkspaceState, captureUnpushedOnDiverge bool) (result gcResult, recovered bool) {
	newPath := ws.Path + ".new"
	oldPath := gcBackupPath(ws.Path)
	diffFile := ws.Path + ".gc-diff"
	untrackedDir := ws.Path + ".gc-untracked"
	lockPath := ws.Path + ".gc-lock"
	cacheBackupDir := ws.Path + ".gc-cache"
	swapLockPath := ws.Path + ".gc-swap-lock"
	isLedger := ws.Type == WorkspaceTypeLedger

	wsLabel := ws.TeamName
	if wsLabel == "" {
		wsLabel = ws.ID
	}

	// acquire the GC lock up front (before cloning, not just around the swap)
	// so concurrent GC attempts on the same workspace don't race on .new/.old
	// or erase each other's in-flight artifacts. Stale locks (>5min) are
	// reclaimed by acquireGCLock itself — we refresh the lock file mtime below
	// so a long clone/restore cycle doesn't get its lock stolen.
	gcLock, lockErr := acquireGCLock(lockPath)
	if lockErr != nil {
		s.logger.Info("gc: another GC holds the lock for this workspace, skipping",
			"path", ws.Path, "workspace", wsLabel, "lock", lockPath)
		return gcSkippedLocked, false
	}
	defer releaseGCLock(gcLock, lockPath)
	if isLedger {
		defer os.Remove(swapLockPath)
	}

	// Heartbeat the lock mtime every 30s so acquireGCLock's 5-minute
	// stale-lock reclaim doesn't steal an actively-held lock when the
	// clone/restore phase legitimately runs long.
	stopLockHeartbeat := make(chan struct{})
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stopLockHeartbeat:
				return
			case <-t.C:
				now := time.Now()
				_ = os.Chtimes(lockPath, now, now)
			}
		}
	}()
	defer close(stopLockHeartbeat)

	swapMarker := ws.Path + ".gc-swap-done"
	// A previous checkout kept on purpose after a completed swap is not an
	// interrupted swap: recovering it would replay the pre-swap backups over
	// files edited since. It goes only once the live checkout holds everything
	// it held, and then its backups are copies of nothing still needed.
	keptMarker := gcKeptMarkerPath(ws.Path)
	if _, err := os.Stat(keptMarker); err == nil {
		if _, err := os.Stat(oldPath); err == nil && !s.gcRemoveOldCopy(ctx, ws, oldPath, gcCapture{}) {
			return gcFailed, false
		}
		s.reportKeptCheckout(ws)
		_ = os.Remove(swapMarker)
	}
	var carryErr error
	if _, err := os.Stat(oldPath); err == nil {
		// Recover .old before cleanup: it may hold the only copy of a retry.
		if isLedger {
			if err := os.WriteFile(swapLockPath, nil, 0o600); err != nil {
				s.logger.Error("gc: cannot protect interrupted swap recovery", "path", ws.Path, "error", err)
				return gcFailed, false
			}
		}
		err := func() error {
			if isLedger {
				s.ledgerMu.Lock()
				defer s.ledgerMu.Unlock()
			}
			if _, err := os.Stat(ws.Path); errors.Is(err, fs.ErrNotExist) {
				// The process stopped between the two renames.
				if err := os.Rename(oldPath, ws.Path); err != nil {
					return err
				}
				s.workspaceRegistry.RefreshExists()
				return nil
			} else if err != nil {
				return err
			}
			if err := os.WriteFile(swapMarker, nil, 0o600); err != nil {
				return err
			}
			// .old holds the live cache when the swap finished but the carry did
			// not; it is newer than the preserved copy, so it goes first.
			if err := s.gcCarryCache(oldPath, ws.Path); err != nil {
				return err
			}
			carryErr = gcCarryPlanRetries(oldPath, ws.Path)
			return nil
		}()
		if err != nil {
			s.logger.Error("gc: cannot recover interrupted swap, retaining old clone", "path", oldPath, "error", err)
			return gcFailed, false
		}
		if carryErr != nil {
			s.logger.Error("gc: cannot recover plan retries, retaining old clone", "path", oldPath, "error", carryErr)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		s.logger.Error("gc: cannot inspect old clone", "path", oldPath, "error", err)
		return gcFailed, false
	}
	if isLedger {
		_ = os.Remove(swapLockPath)
	}

	// If a prior GC attempt on this workspace crashed AFTER completing the
	// rename-swap but BEFORE finishing phase 2's restore, ws.Path already
	// holds the fresh clone and diffFile/untrackedDir/cacheBackupDir (if
	// present) are the ONLY surviving copy of whatever that prior run
	// captured — the pre-GC tree is already gone. The swap marker (written
	// right after the swap succeeds, removed only once phase 2 fully
	// completes — see below) is how this is told apart from the ordinary
	// "a prior attempt died before ever cloning" case: an earlier version
	// of this code treated diffFile/untrackedDir as generic leftover
	// artifacts and deleted them unconditionally here regardless of which
	// case it was, silently discarding live wedge-recovered content on
	// exactly this crash timing.
	if _, err := os.Stat(swapMarker); err == nil {
		s.logger.Warn("gc: found an interrupted prior GC that completed its swap but not its restore, recovering before continuing",
			"path", ws.Path, "workspace", wsLabel)
		// Not ledger-only: team contexts now have a preserved cache too, and
		// the leftover sweep below deletes cacheBackupDir unconditionally. A
		// crash between the swap and phase 1.5 would otherwise discard the
		// backup — taking sync-state.json with it, which is the file a
		// non-owner daemon reads to learn when a team context last synced.
		if _, statErr := os.Stat(cacheBackupDir); statErr == nil && cacheHoldsFiles(ws.Path) {
			// the carry already put the live cache in place; the copy taken
			// before the clone is older and would overwrite newer lines
			_ = os.RemoveAll(cacheBackupDir)
		} else if statErr == nil {
			if applyErr := gcRestoreCache(cacheBackupDir, ws.Path); applyErr != nil {
				s.logger.Error("gc: failed to restore orphaned cache backup, preserving for manual recovery",
					"path", ws.Path, "cache_backup", cacheBackupDir, "error", applyErr)
				return gcFailed, false
			}
			_ = os.RemoveAll(cacheBackupDir)
		}
		if _, statErr := os.Stat(diffFile); statErr == nil {
			if applyErr := s.gcRestoreDiff(ctx, ws.Path, diffFile); applyErr != nil {
				s.logger.Error("gc: failed to apply orphaned diff, preserving for manual recovery",
					"path", ws.Path, "workspace", wsLabel, "diff_file", diffFile, "error", applyErr)
				return gcFailed, false
			}
			_ = os.Remove(diffFile)
		}
		if _, statErr := os.Stat(untrackedDir); statErr == nil {
			if applyErr := s.gcRestoreUntracked(ws.Path, untrackedDir); applyErr != nil {
				s.logger.Error("gc: failed to restore orphaned untracked backup, preserving for manual recovery",
					"path", ws.Path, "workspace", wsLabel, "untracked_dir", untrackedDir, "error", applyErr)
				return gcFailed, false
			}
			_ = os.RemoveAll(untrackedDir)
		}
		_ = os.Remove(swapMarker)
		s.logger.Info("gc: recovered orphaned artifacts from an interrupted prior GC", "path", ws.Path, "workspace", wsLabel)
	}
	if carryErr != nil {
		return gcFailed, false
	}

	// clean up leftover artifacts from a previous failed GC (safe under the
	// lock) — reaching here means there was no pending swap-marker recovery
	// above, so newPath/diffFile/untrackedDir/cacheBackupDir (if any still
	// exist) are genuinely from an attempt that died before ever cloning;
	// the original content at ws.Path was never touched, and it's safe to
	// discard these and let this call redo capture/clone from scratch.
	leftovers := []string{newPath, diffFile, untrackedDir, cacheBackupDir}
	for _, leftover := range leftovers {
		if _, err := os.Stat(leftover); err == nil {
			s.logger.Info("gc: cleaning up leftover artifact", "path", leftover)
			if err := os.RemoveAll(leftover); err != nil {
				s.logger.Error("gc: failed to remove leftover artifact", "path", leftover, "error", err)
				return gcFailed, false
			}
		}
	}

	// A recovered swap leaves .old behind with its cache and retries carried
	// out. Remove it before the space check counts it, but only once the live
	// checkout holds everything it held; until then this workspace is not
	// recloned.
	if _, err := os.Stat(oldPath); err == nil {
		if cacheHoldsFiles(oldPath) {
			s.logger.Error("gc: retained old clone still holds local cache files, refusing to remove it",
				"path", oldPath, "cache", filepath.Join(oldPath, ".sageox", "cache"))
			return gcFailed, false
		}
		if !s.gcRemoveOldCopy(ctx, ws, oldPath, gcCapture{}) {
			return gcFailed, false
		}
	}

	// A reclone holds two copies of the checkout until the swap. Checked after
	// the leftover cleanup above, so a crashed attempt's .new does not count
	// against the space it frees.
	if !isLedger {
		if fits, need, free := s.gcSecondCopyFits(ws.Path); !fits {
			s.logger.Warn("gc: skipping reclone, not enough free disk space for a second copy",
				"workspace", wsLabel, "need_bytes", need, "free_bytes", free)
			return gcSkippedNoSpace, false
		}
	}

	// --- phase 0: preserve local state ---

	// step 0a: push unpushed commits so they survive reclone. When the push
	// is rejected because the remote diverged (not auth/network/LFS) and
	// the caller opted in, capture everything not on the remote — unpushed
	// commits AND any uncommitted changes, combined into one diff against
	// the merge-base — instead of bailing gcSkippedDirty. This is the one
	// scenario a wedged ledger sync actually needs GC to rescue: a plain
	// push can never land here (that's the definition of wedged), so
	// today's push-then-bail sequencing is exactly what makes GC unable to
	// help the one case that most needs it.
	divergeCaptured := false
	diffBase := "HEAD"
	var captured gcCapture
	if err := s.gcPushUnpushedCommits(ctx, ws); err != nil {
		if !captureUnpushedOnDiverge || !isNonFastForwardErr(err) {
			s.logger.Warn("gc: skipping reclone, cannot push unpushed commits",
				"path", ws.Path, "workspace", wsLabel, "error", err)
			return gcSkippedDirty, false
		}

		mergeBase, mbErr := gitutil.RunGit(ctx, ws.Path, "merge-base", "@{upstream}", "HEAD")
		if mbErr != nil {
			mergeBase, mbErr = gitutil.RunGit(ctx, ws.Path, "merge-base", "origin/main", "HEAD")
		}
		if mbErr != nil {
			s.logger.Warn("gc: skipping reclone, cannot determine merge-base for diverge capture",
				"path", ws.Path, "workspace", wsLabel, "error", mbErr)
			return gcSkippedDirty, false
		}

		s.logger.Warn("gc: push rejected (diverged), capturing unpushed commits as a diff instead of skipping",
			"path", ws.Path, "workspace", wsLabel, "push_error", err)
		captured, capErr := s.gcCaptureDiff(ctx, ws.Path, diffFile, strings.TrimSpace(mergeBase))
		if capErr != nil {
			s.logger.Warn("gc: skipping reclone, cannot capture diverged commits as diff",
				"path", ws.Path, "workspace", wsLabel, "error", capErr)
			return gcSkippedDirty, false
		}
		divergeCaptured = captured
		diffBase = strings.TrimSpace(mergeBase)
	}

	// step 0b: capture uncommitted tracked changes (staged + unstaged).
	// Skipped when step 0a's diverge-capture already ran — that diff was
	// taken against the merge-base, so it already includes any uncommitted
	// changes; capturing again here against HEAD would double them up.
	hasDiff := divergeCaptured
	var err error
	if !divergeCaptured {
		// a commit, not "HEAD", so a later diff against it means the same thing
		if head, headErr := gitutil.RunGit(ctx, ws.Path, "rev-parse", "HEAD"); headErr == nil {
			diffBase = strings.TrimSpace(head)
		}
		hasDiff, err = s.gcCaptureDiff(ctx, ws.Path, diffFile, diffBase)
		if err != nil {
			s.logger.Warn("gc: skipping reclone, cannot capture uncommitted changes",
				"path", ws.Path, "workspace", wsLabel, "error", err)
			return gcSkippedDirty, false
		}
	}
	// What phase 0 took: the commit it found, so a commit made after it stands
	// out, and the saved patch, so a file the patch restores by a clean merge
	// with upstream is not taken for one the new checkout lacks.
	if head, headErr := gitutil.RunGit(ctx, ws.Path, "rev-parse", "HEAD"); headErr == nil {
		captured.head = strings.TrimSpace(head)
	}
	if hasDiff {
		captured.base, captured.patchHash = diffBase, fileSHA256(diffFile)
	}

	// step 0c: capture untracked files
	hasUntracked, err := s.gcCaptureUntracked(ctx, ws.Path, untrackedDir)
	if err != nil {
		s.logger.Warn("gc: skipping reclone, cannot capture untracked files",
			"path", ws.Path, "workspace", wsLabel, "error", err)
		return gcSkippedDirty, false
	}

	// step 0d: preserve .sageox/cache/ (gitignored: codedb indexes on the
	// ledger, sync-state.json on every workspace).
	// cache must survive reclones — abort GC if preservation fails
	//
	// Not ledger-only: recordSyncState writes each team context's
	// sync-state.json here, and that file is how a non-owner daemon learns
	// when the global-sync owner last pulled (see the LoadSyncState fallback
	// in daemon.go Status). Dropping it on reclone left every follower daemon
	// reporting a healthy team context as "not synced".
	hasCache := false
	if err := gcPreserveCache(ws.Path, cacheBackupDir); err != nil {
		s.logger.Warn("gc: skipping reclone, cannot preserve cache",
			"path", ws.Path, "error", err)
		return gcFailed, false
	} else if _, err := os.Stat(cacheBackupDir); err == nil {
		hasCache = true
	}

	// Before the swap the live checkout still holds everything phase 0
	// copied, so a reclone that stops here frees those copies with .new.
	discardAttempt := func() {
		for _, p := range []string{newPath, diffFile, untrackedDir, cacheBackupDir} {
			_ = os.RemoveAll(p)
		}
	}

	// --- phase 1: clone, validate, swap ---

	// GC reclones use the bare clone URL with the ox credential helper
	// instead of embedded credentials. Per ox-eeqi — embedded credentials
	// in the cloned .git/config leak via backups, `git remote -v`, etc.
	cloneURL := ws.CloneURL
	ep := s.workspaceRegistry.GetEndpoint()
	// Sanity check that credentials exist for this endpoint; the helper
	// resolves them at clone time but a missing-creds situation should
	// surface as a clear log line, not a silent git prompt.
	if creds, err := gitserver.LoadCredentialsForEndpoint(ep); err != nil || creds == nil || creds.Token == "" {
		s.logger.Warn("gc: clone may fail — no credentials for endpoint", "endpoint", ep)
	}

	s.logger.Info("gc: starting reclone", "workspace", wsLabel, "path", newPath)

	// step 1: clone into .new (method depends on workspace type)
	var mCfg *manifest.ManifestConfig
	if isLedger {
		if err := ledger.CloneWithSparseCheckout(newPath, cloneURL); err != nil {
			s.logger.Error("gc: reclone failed, keeping old", "workspace", wsLabel, "error", err)
			discardAttempt()
			return gcFailed, false
		}
		// Install the credential helper into the freshly cloned ledger so
		// subsequent pulls/pushes resolve auth via the helper.
		if _, err := gitserver.MigrateLedgerCredentials(newPath, gitserver.DefaultHelperCommand()); err != nil {
			s.logger.Warn("gc: failed to install credential helper after reclone",
				"path", newPath, "error", err)
		}
	} else {
		var lowSpace bool
		lowSpace, err = s.gcCloneAboveFloor(ctx, filepath.Dir(newPath), func(ctx context.Context) error {
			var cloneErr error
			mCfg, cloneErr = s.twoPhaseClone(ctx, cloneURL, newPath, nil)
			return cloneErr
		})
		if lowSpace {
			s.logger.Warn("gc: reclone stopped, free disk space fell below the floor, keeping old",
				"workspace", wsLabel, "floor_bytes", gcMinFreeBytes)
			discardAttempt()
			return gcSkippedNoSpace, false
		}
		if err != nil {
			s.logger.Error("gc: reclone failed, keeping old", "workspace", wsLabel, "error", err)
			discardAttempt()
			return gcFailed, false
		}
	}

	// step 2: validate new clone
	valid := false
	if isLedger {
		valid = s.validateLedgerGCClone(newPath)
	} else {
		valid = s.validateGCClone(newPath, mCfg)
	}
	if !valid {
		s.logger.Error("gc: validation failed, keeping old", "workspace", wsLabel)
		discardAttempt()
		return gcFailed, false
	}

	// configure pull.rebase=true on the new clone (ledger's ConfigureSparseCheckout already sets this)
	if !isLedger {
		if _, err := gitutil.RunGit(ctx, newPath, "config", "pull.rebase", "true"); err != nil {
			s.logger.Warn("gc: failed to set pull.rebase on new clone", "error", err)
		}
	}

	// ensure .sageox/.gitignore excludes daemon-written files (cache/, checkout.json, etc.)
	if err := gitserver.EnsureCheckoutGitignoreCtx(ctx, newPath); err != nil {
		s.logger.Warn("gc: failed to ensure checkout .gitignore on new clone", "error", err)
	}

	// Close any whisper SQLite store rooted under ws.Path BEFORE the rename.
	// SQLite keeps -shm/-wal files mmap'd; on POSIX, os.Rename + os.RemoveAll
	// unlinks the underlying inodes but the kernel pins them as long as the
	// mmap region is alive, leaking FDs across every reclone. Ledger reopens
	// via reopenWhisperStoreAfterGC; team stores reopen lazily on next sync.
	if s.whisperRegistry != nil {
		if isLedger {
			s.whisperRegistry.CloseLedgerStore()
		} else if ws.TeamID != "" {
			s.whisperRegistry.CloseTeamStore(ws.TeamID)
		}
	}

	// step 3: atomic swap — the GC lock (held since entry) serializes against
	// concurrent GCs on this same workspace. For ledger repos, also acquire
	// ledgerMu to prevent concurrent pull/push conflicts during the swap —
	// but ledgerMu is an in-process sync.Mutex, and the CLI's direct
	// ledger writes (cmd/ox/session_upload.go's commitAndPushLedger) run
	// as a SEPARATE OS process per .claude/rules/daemon-git.md's own
	// architecture, so it cannot serialize against them. A CLI git
	// operation whose open file descriptors are still resolving through
	// ws.Path at the exact moment of the rename below can end up writing
	// into what becomes oldPath, which is then removed a few lines down —
	// silently losing that write. swapLockPath is a filesystem-based,
	// genuinely cross-process signal scoped tightly to just this
	// rename+cleanup window (not the whole, potentially multi-minute GC)
	// so the CLI can check it without risking a long wait; see
	// commitAndPushLedger's corresponding check.
	if isLedger {
		if err := os.WriteFile(swapLockPath, nil, 0o600); err != nil {
			s.logger.Warn("gc: failed to write swap lock, CLI writes racing this swap would be undetected",
				"path", ws.Path, "error", err)
		}
		s.ledgerMu.Lock()
	}
	if s.gcSwapWindowTestHook != nil {
		s.gcSwapWindowTestHook()
	}

	// A leftover .old was removed above, or this reclone stopped there; one
	// that is back may hold local work, so it is never removed here.
	if _, err := os.Stat(oldPath); err == nil {
		if isLedger {
			s.ledgerMu.Unlock()
		}
		s.logger.Error("gc: previous checkout still in place, refusing to replace it", "path", oldPath)
		discardAttempt()
		return gcFailed, false
	}

	if err := os.Rename(ws.Path, oldPath); err != nil {
		if isLedger {
			s.ledgerMu.Unlock()
			_ = os.Remove(swapLockPath)
		}
		s.logger.Error("gc: failed to move old repo aside", "path", ws.Path, "error", err)
		discardAttempt()
		return gcFailed, false
	}

	if err := os.Rename(newPath, ws.Path); err != nil {
		s.logger.Error("gc: failed to move new repo into place, restoring old", "error", err)
		if restoreErr := os.Rename(oldPath, ws.Path); restoreErr != nil {
			s.logger.Error("gc: CRITICAL failed to restore old repo", "error", restoreErr)
		}
		if isLedger {
			s.ledgerMu.Unlock()
			_ = os.Remove(swapLockPath)
		}
		return gcFailed, false
	}

	// Carry the live cache across by rename, still inside the swap window.
	// The copy preserved before the clone is only a crash backstop: a hook
	// appends to raw.jsonl and the live spool by path the whole time the clone
	// runs, and the old clone is removed afterwards, so restoring that copy
	// lost every line written in between.
	cacheCarryErr := s.gcCarryCache(oldPath, ws.Path)
	cacheCarried := cacheCarryErr == nil && !cacheHoldsFiles(oldPath)

	if isLedger {
		s.ledgerMu.Unlock()
	}

	// The swap just succeeded: ws.Path now holds the fresh clone, and
	// diffFile/untrackedDir/cacheBackupDir (if any) are the ONLY surviving
	// copy of whatever phase 0 captured — the original pre-GC tree at
	// oldPath is removed after phase 2. If the process dies anywhere
	// between here and the end of phase 2, the next invocation must NOT
	// treat those backup files as ordinary leftovers to discard; this
	// marker is how it tells the difference (see the orphan-recovery
	// check at the top of this function). Keep .old if the marker cannot be
	// written, so a restart can still recognize and recover the swap.
	if err := os.WriteFile(swapMarker, nil, 0o600); err != nil {
		s.logger.Error("gc: failed to write swap marker, retaining old clone",
			"path", ws.Path, "error", err)
		return gcFailed, false
	}

	// Carry .git/ retries, including those written during cloning. Keep .old
	// until every entry is copied; an entry may hold the only record (#1356).
	carryErr = gcCarryPlanRetries(oldPath, ws.Path)
	if carryErr != nil {
		s.logger.Error("gc: failed to carry plan retries, retaining old clone", "path", oldPath, "error", carryErr)
	}
	// A cache that did not fully move is logged in phase 1.5; .old holds the
	// only copy of what stayed behind.
	removeOld := carryErr == nil && cacheCarryErr == nil && !cacheHoldsFiles(oldPath)

	// The rename window for a concurrent CLI write (see the comment where
	// swapLockPath was written, above) is over: release the cross-process
	// signal now rather than holding it through the (potentially much longer)
	// phase 2 restore below. A write that still landed in oldPath is found
	// before oldPath is removed.
	if isLedger {
		_ = os.Remove(swapLockPath)
	}

	// --- phase 1.5: restore cache ---
	switch {
	case !hasCache:
	case cacheCarried:
		// the live cache is in place and newer than the copy
		_ = os.RemoveAll(cacheBackupDir)
	case cacheCarryErr != nil:
		s.logger.Error("gc: could not carry the whole cache into the new clone, old clone and backup retained",
			"path", ws.Path, "old", oldPath, "backup", cacheBackupDir, "error", cacheCarryErr)
	default:
		if err := gcRestoreCache(cacheBackupDir, ws.Path); err != nil {
			// keep backup so manual recovery is possible
			s.logger.Error("gc: failed to restore cache, backup retained",
				"path", ws.Path, "backup", cacheBackupDir, "error", err)
		} else {
			_ = os.RemoveAll(cacheBackupDir)
		}
	}

	// --- phase 2: restore local state ---

	diffApplied := true
	if hasDiff {
		if err := s.gcRestoreDiff(ctx, ws.Path, diffFile); err != nil {
			diffApplied = false
			s.logger.Warn("gc: reclone succeeded but failed to restore uncommitted changes",
				"path", ws.Path, "workspace", wsLabel, "error", err,
				"recovery_file", diffFile)
		}
	}

	untrackedRestored := true
	if hasUntracked {
		if err := s.gcRestoreUntracked(ws.Path, untrackedDir); err != nil {
			untrackedRestored = false
			s.logger.Warn("gc: reclone succeeded but failed to restore some untracked files, backup retained",
				"path", ws.Path, "workspace", wsLabel, "error", err,
				"recovery_dir", untrackedDir)
		}
	}

	// clean up preservation artifacts — but only the ones that actually
	// landed. gcRestoreUntracked is a best-effort walk that can fail
	// partway through (one locked/colliding file) and still return an
	// error; deleting untrackedDir unconditionally here would silently
	// discard the only surviving copy of whatever didn't make it, which is
	// exactly the data-loss GC's own doc comment says this mechanism must
	// never risk. Mirrors the diffFile gate immediately above.
	if hasDiff && diffApplied {
		_ = os.Remove(diffFile)
	}
	if hasUntracked && untrackedRestored {
		_ = os.RemoveAll(untrackedDir)
	}

	// phase 2 has now been fully attempted (successfully or with a
	// preserved-for-manual-recovery fallback above) — this invocation is
	// no longer in the "crashed mid-restore" state the marker exists to
	// flag, so clear it regardless of diffApplied/untrackedRestored.
	// Leaving it set here would make the next GC re-attempt an
	// auto-recovery apply on top of whatever a human already did with the
	// preserved files, which is the wrong kind of "recovery".
	// Only now that local state is restored can the live checkout be checked
	// for everything the previous one held. Checked before the swap marker
	// goes, so a crash in between never replays a restore over a kept copy.
	if removeOld {
		if !diffApplied {
			captured.patchHash = ""
		}
		s.gcRemoveOldCopy(ctx, ws, oldPath, captured)
	}
	_ = os.Remove(swapMarker)
	if carryErr != nil {
		return gcFailed, false
	}

	if isLedger && divergeCaptured {
		// The conflict that caused the wedge also drove RecordSyncFailure
		// on every failed pull cycle leading up to this recovery (doPull,
		// sync.go), climbing workspace_registry's exponential backoff
		// toward its 30-min cap. Without clearing it here, the very next
		// scheduled pull can still hit that stale backoff and re-log "sync
		// in backoff, skipping" — the literal diagnostic line from the
		// original incident report — immediately after the incident was
		// supposedly resolved. Lives here (gated on divergeCaptured, i.e.
		// what the caller sees as `recovered`) rather than in
		// checkAndRunGC's caller-side switch so it fires for any future
		// caller of the diverge-capture path, not just this one call site.
		s.workspaceRegistry.ClearSyncFailures("ledger")
	}

	s.workspaceRegistry.UpdateLastGC(ws.ID)
	if mCfg != nil {
		if mCfg.SyncIntervalMin > 0 {
			s.workspaceRegistry.SetSyncIntervalMin(ws.Path, mCfg.SyncIntervalMin)
		}
		if mCfg.GCIntervalDays > 0 {
			s.workspaceRegistry.SetGCInterval(ws.Path, mCfg.GCIntervalDays)
		}
	}

	s.logger.Info("gc: reclone complete", "workspace", wsLabel, "path", ws.Path)
	return gcSuccess, divergeCaptured
}

// gcNoSpaceSummary is the issue summary for a Team Context reclone that was
// skipped or stopped for lack of disk space.
const gcNoSpaceSummary = "GC reclone skipped: not enough free disk space for a second copy of the checkout (see `ox daemon logs`)"

func (s *SyncScheduler) gcFreeBytes(dir string) (uint64, error) {
	if s.gcFreeBytesTestHook != nil {
		return s.gcFreeBytesTestHook(dir)
	}
	return diskFreeBytes(dir)
}

// gcSecondCopyFits reports whether the filesystem holding path can take a
// fresh clone of the checkout and keep gcMinFreeBytes free. The clone is sized
// as the checked-out files plus a .git no bigger than them: a fresh partial
// clone's .git holds its history's commits and trees and compressed copies of
// those files, while a full clone's or a long-lived .git is far bigger, and
// counting it whole would refuse the reclones that reclaim it. Entries it
// cannot read are left out; gcCloneAboveFloor still stops a reclone that turns
// out bigger. Free space it cannot measure counts as enough: that is logged,
// and the reclone runs without either check.
func (s *SyncScheduler) gcSecondCopyFits(path string) (fits bool, need, free uint64) {
	free, err := s.gcFreeBytes(filepath.Dir(path))
	if err != nil {
		s.logger.Warn("gc: cannot measure free disk space, recloning without the space checks", "path", path, "error", err)
		return true, 0, 0
	}
	gitDir := filepath.Join(path, ".git") + string(filepath.Separator)
	var files, git uint64
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			size := uint64(info.Size()) //nolint:gosec // G115: a regular file's size is not negative
			if strings.HasPrefix(p, gitDir) {
				git += size
			} else {
				files += size
			}
		}
		return nil
	})
	need = files + min(git, files) + gcMinFreeBytes
	return free >= need, need, free
}

// gcCloneAboveFloor runs clone with a context that is canceled once free space
// in dir falls below gcMinFreeBytes, and reports whether that happened. The
// size check before the clone cannot see a checkout that is smaller than the
// clone will be: when a sparse checkout fails on a full disk, git rolls it back
// to .sageox/, and the checkout left behind measures a fraction of what a fresh
// clone writes. A reading that fails does not stop the clone.
func (s *SyncScheduler) gcCloneAboveFloor(ctx context.Context, dir string, clone func(context.Context) error) (lowSpace bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var low atomic.Bool
	stop := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		tick := time.NewTicker(gcFreeSpacePoll)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				if free, err := s.gcFreeBytes(dir); err == nil && free < gcMinFreeBytes {
					low.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	err = clone(ctx)
	close(stop)
	<-watcherDone
	return low.Load(), err
}

// gcCarryCache moves the old clone's .sageox/cache into the new one by rename
// (gitserver.CarryCache) and logs what moved, so a reclone never leaves session
// recordings behind in a tree it is about to delete.
func (s *SyncScheduler) gcCarryCache(oldPath, newPath string) error {
	carried, err := gitserver.CarryCache(oldPath, newPath)
	if err != nil {
		return err
	}
	if carried {
		entries, _ := os.ReadDir(filepath.Join(newPath, ".sageox", "cache", "sessions"))
		s.logger.Info("gc: carried the local cache into the new clone", "path", newPath, "session_folders", len(entries))
	}
	return nil
}

// cacheHoldsFiles reports whether repo's .sageox/cache contains anything but
// directories. An unreadable tree counts as holding files: it is never safe to
// delete what could not be checked.
func cacheHoldsFiles(repo string) bool {
	found := false
	err := filepath.WalkDir(filepath.Join(repo, ".sageox", "cache"), func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	return found || err != nil
}

// gcRemoveOldCopy removes the checkout a reclone replaced, once the live
// checkout holds everything it held. Work can land in the old checkout after
// the GC captured local state: a commit made while the clone ran whose push
// failed, an import, a hand edit. Removing the old checkout then would lose
// it. Otherwise this keeps the copy, marks it kept on purpose, raises an issue
// naming the first such path, and returns false. captured is what phase 0
// took from the old checkout, as gcUnpreservedPaths takes it.
//
// The check and the removal hold the old checkout's repo lock. An ox process
// that took it before the swap, such as a CLI commit, still writes into the
// renamed directory; the lock file moved with .git, so this waits for it.
func (s *SyncScheduler) gcRemoveOldCopy(ctx context.Context, ws WorkspaceState, oldPath string, captured gcCapture) bool {
	repoName := ws.TeamName
	if repoName == "" {
		repoName = ws.ID
	}
	keptMarker := gcKeptMarkerPath(ws.Path)
	var reason string
	removed := false
	if lockErr := gitutil.WithRepoLock(ctx, oldPath, func() error {
		paths, err := gcUnpreservedPaths(ctx, oldPath, ws.Path, captured)
		switch {
		case err != nil:
			reason = fmt.Sprintf("could not check it for local changes (%v); review it, then delete it", err)
		case len(paths) > 0:
			reason = fmt.Sprintf("it holds %d local change(s) the new checkout does not, starting with %s; copy what you need, then delete it", len(paths), paths[0])
		default:
			if err := os.RemoveAll(oldPath); err != nil {
				reason = fmt.Sprintf("it held no local changes, but removing it failed (%v); delete it", err)
			} else {
				removed = true
			}
		}
		return nil
	}); lockErr != nil {
		reason = fmt.Sprintf("could not check it for local changes (%v); review it, then delete it", lockErr)
	}
	if removed {
		_ = os.Remove(keptMarker)
		if s.issues != nil {
			s.issues.ClearIssue(IssueTypeGCKeptPreviousCheckout, repoName)
		}
		return true
	}
	summary := "previous checkout kept at " + oldPath + ": " + reason
	s.logger.Warn("gc: keeping the previous checkout", "path", oldPath, "reason", reason)
	s.markKeptCheckout(ws, summary)
	if s.issues != nil {
		s.issues.SetIssue(DaemonIssue{
			Type:            IssueTypeGCKeptPreviousCheckout,
			Severity:        SeverityWarning,
			Repo:            repoName,
			Summary:         summary,
			RequiresConfirm: true,
		})
	}
	return false
}

// gcUnpreservedPaths returns what the old checkout holds that the live
// checkout does not: commits no remote has that were made after captured.head
// (any such commit when the head is unknown), files changed by commits its
// upstream lacks, its uncommitted changes, and its untracked files. A path the
// old checkout does not have holds nothing to lose, and .sageox/cache/ is
// carried by rename. When the old checkout still diffs to exactly the captured
// patch, the files the patch adds or changes were carried even where the live
// copy also holds upstream edits merged in. An error means it could not tell.
func gcUnpreservedPaths(ctx context.Context, oldPath, livePath string, captured gcCapture) ([]string, error) {
	// A commit's own content lives only in this .git once it is gone from
	// the worktree, so a new one is kept whatever the files show.
	since := "HEAD"
	if captured.head != "" {
		since = captured.head + "..HEAD"
	}
	commits, err := gitutil.RunGit(ctx, oldPath, "rev-list", since, "--not", "--remotes")
	if err != nil {
		return nil, fmt.Errorf("list the old checkout's unpushed commits: %w", err)
	}
	var unpreserved []string
	for _, sha := range strings.Fields(commits) {
		unpreserved = append(unpreserved, "unpushed commit "+sha[:min(len(sha), 12)])
	}
	base, err := gitutil.RunGit(ctx, oldPath, "merge-base", "@{upstream}", "HEAD")
	if err != nil {
		if base, err = gitutil.RunGit(ctx, oldPath, "merge-base", "origin/main", "HEAD"); err != nil {
			return nil, fmt.Errorf("find what the old checkout has pushed: %w", err)
		}
	}
	// path -> the execute bits it must keep. git records one, the owner's,
	// and writes the others by its umask; nothing records an untracked
	// file's, so all three must survive.
	listed := map[string]fs.FileMode{}
	for _, list := range []struct {
		execBits fs.FileMode
		args     []string
	}{
		{0o100, []string{"diff", "--name-only", "--no-renames", "-z", strings.TrimSpace(base), "HEAD"}},
		{0o100, []string{"diff", "--name-only", "--no-renames", "-z", "HEAD"}},
		{0o111, []string{"ls-files", "--others", "--exclude-standard", "-z"}},
	} {
		out, err := gitutil.RunGitStdout(ctx, oldPath, list.args...)
		if err != nil {
			return nil, err
		}
		for _, p := range bytes.Split(out, []byte{0}) {
			if len(p) > 0 && !bytes.HasPrefix(p, []byte(".sageox/cache/")) {
				listed[string(p)] = list.execBits
			}
		}
	}
	carried := map[string]bool{}
	if captured.patchHash != "" {
		if now, err := gitDiffSHA256(ctx, oldPath, captured.base); err == nil && now == captured.patchHash {
			// a deletion carries no content: a file it removed from the index can
			// still sit on disk, ignored and not backed up
			if out, err := gitutil.RunGitStdout(ctx, oldPath, "diff", "--name-only", "--no-renames", "--diff-filter=d", "-z", captured.base); err == nil {
				for _, p := range bytes.Split(out, []byte{0}) {
					carried[string(p)] = true
				}
			}
		}
	}
	for p, execBits := range listed {
		if carried[p] {
			continue
		}
		if same, err := sameContent(filepath.Join(oldPath, p), filepath.Join(livePath, p), execBits); err != nil || !same {
			unpreserved = append(unpreserved, p)
		}
	}
	slices.Sort(unpreserved)
	return unpreserved, nil
}

// gcCapture is what GC's phase 0 took from a checkout: the commit HEAD was at,
// and, when a clean diff restore applied it, the commit the patch was taken
// against and the patch's SHA-256. The zero value means nothing is known.
type gcCapture struct {
	head, base, patchHash string
}

// gitDiffSHA256 returns the SHA-256 of `git diff --binary base` in repoPath,
// run exactly as gcCaptureDiff runs it, so equal hashes mean equal patches.
func gitDiffSHA256(ctx context.Context, repoPath, base string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "diff", "--binary", base)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, out)
	if err := cmd.Wait(); err != nil {
		return "", err
	}
	if copyErr != nil {
		return "", copyErr
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// fileSHA256 returns the hex SHA-256 of a regular file's bytes, or "" when it
// is not a regular file or cannot be read.
func fileSHA256(path string) string {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// sameContent reports whether live holds what old holds: the same target for a
// symbolic link; for a regular file, the same bytes and the same execBits of
// its mode. A path old does not have is the same only where live lacks it too;
// otherwise old's deletion is a change live does not hold.
func sameContent(old, live string, execBits fs.FileMode) (bool, error) {
	oldInfo, err := os.Lstat(old)
	if errors.Is(err, fs.ErrNotExist) {
		_, err := os.Lstat(live)
		return errors.Is(err, fs.ErrNotExist), nil
	}
	if err != nil {
		return false, err
	}
	liveInfo, err := os.Lstat(live)
	if err != nil || liveInfo.Mode().Type() != oldInfo.Mode().Type() {
		return false, nil
	}
	switch {
	case oldInfo.IsDir():
		return true, nil
	case oldInfo.Mode()&fs.ModeSymlink != 0:
		oldTarget, err := os.Readlink(old)
		if err != nil {
			return false, err
		}
		liveTarget, err := os.Readlink(live)
		return err == nil && oldTarget == liveTarget, err
	case oldInfo.Mode().IsRegular():
		sameMode := oldInfo.Mode()&execBits == liveInfo.Mode()&execBits
		return sameMode && oldInfo.Size() == liveInfo.Size() && sameBytes(old, live), nil
	}
	return false, nil
}

// sameBytes reports whether two files of equal size hold the same bytes. A
// file it cannot read counts as different.
func sameBytes(a, b string) bool {
	fa, err := os.Open(a)
	if err != nil {
		return false
	}
	defer fa.Close()
	fb, err := os.Open(b)
	if err != nil {
		return false
	}
	defer fb.Close()
	bufA, bufB := make([]byte, 32<<10), make([]byte, 32<<10)
	for {
		nA, errA := io.ReadFull(fa, bufA)
		nB, errB := io.ReadFull(fb, bufB)
		if nA != nB || !bytes.Equal(bufA[:nA], bufB[:nB]) {
			return false
		}
		endA := errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF)
		endB := errors.Is(errB, io.EOF) || errors.Is(errB, io.ErrUnexpectedEOF)
		if (errA != nil && !endA) || (errB != nil && !endB) {
			return false
		}
		if endA || endB {
			return endA && endB
		}
	}
}

// Link retries without overwriting destination entries. Retire each source
// after its link is durable so cleared retries cannot return from .old.
func gcCarryPlanRetries(oldPath, newPath string) error {
	for _, dir := range []string{ledger.PlanPushPendingDir, ledger.PlanReviewPendingDir, murmurOutboxGitDir} {
		srcDir, dstDir := filepath.Join(oldPath, dir), filepath.Join(newPath, dir)
		entries, err := os.ReadDir(srcDir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := os.MkdirAll(dstDir, 0o755); err != nil {
			return err
		}
		for _, entry := range entries {
			src, dst := filepath.Join(srcDir, entry.Name()), filepath.Join(dstDir, entry.Name())
			if !entry.Type().IsRegular() {
				return fmt.Errorf("retry entry is not a regular file: %s", src)
			}
			if err := os.Link(src, dst); err != nil {
				if !errors.Is(err, fs.ErrExist) {
					return err
				}
				info, err := os.Lstat(dst)
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() {
					return fmt.Errorf("retry destination is not a regular file: %s", dst)
				}
				source, err := os.ReadFile(src)
				if err != nil {
					return err
				}
				destination, err := os.ReadFile(dst)
				if err != nil {
					return err
				}
				if !bytes.Equal(source, destination) {
					return fmt.Errorf("conflicting retry entries: %s and %s", src, dst)
				}
			}
			// Persist the link and clone swap before removing its source.
			// Windows cannot fsync directories.
			if runtime.GOOS != "windows" {
				for _, path := range []string{dstDir, filepath.Dir(dstDir), newPath, filepath.Dir(newPath)} {
					d, err := os.Open(path)
					if err != nil {
						return err
					}
					if err := errors.Join(d.Sync(), d.Close()); err != nil {
						return fmt.Errorf("sync retry destination %s: %w", path, err)
					}
				}
			}
			if err := os.Remove(src); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("remove copied retry %s: %w", src, err)
			}
			if runtime.GOOS != "windows" {
				d, err := os.Open(srcDir)
				if err != nil {
					return err
				}
				if err := errors.Join(d.Sync(), d.Close()); err != nil {
					return fmt.Errorf("sync retired retries %s: %w", srcDir, err)
				}
			}
		}
	}
	return nil
}

// gcPushUnpushedCommits pushes any local commits not yet on the remote.
// Returns nil if there are no unpushed commits or if push succeeds.
// Returns an error if unpushed commits exist and push fails.
//
// GC uses explicit credential-helper arguments and a destination ref. Its push
// still shares mandatory exact-history validation with every other publisher.
func (s *SyncScheduler) gcPushUnpushedCommits(ctx context.Context, ws WorkspaceState) error {
	// count unpushed commits against the upstream tracking branch
	countOutput, err := gitutil.RunGit(ctx, ws.Path, "rev-list", "--count", "@{upstream}..HEAD")
	if err != nil {
		// no tracking branch — fall back to origin/main
		countOutput, err = gitutil.RunGit(ctx, ws.Path, "rev-list", "--count", "origin/main..HEAD")
		if err != nil {
			return fmt.Errorf("cannot determine unpushed commit count: %w", err)
		}
	}

	count := strings.TrimSpace(countOutput)
	if count == "" || count == "0" {
		return nil
	}

	s.logger.Info("gc: pushing unpushed commits before reclone", "path", ws.Path, "count", count)

	// Per ox-eeqi: push via the ox credential helper rather than embedding
	// the PAT in the remote URL. The helper installed in the repo's
	// .git/config resolves credentials; we still pass an explicit
	// `-c credential.helper=...` to make this push self-contained — in
	// case migration hasn't run on this repo yet (e.g., a fresh daemon
	// that just adopted an old ledger without sweeping it).
	ep := s.workspaceRegistry.GetEndpoint()
	if creds, err := gitserver.LoadCredentialsForEndpoint(ep); err != nil || creds == nil || creds.Token == "" {
		s.logger.Warn("gc: push may fail — no credentials for endpoint", "endpoint", ep)
	}
	helperCmd := gitserver.DefaultHelperCommand()

	// Hold the ledger lock from validation through each attempt. Never interpret
	// a validation refusal as an LFS failure eligible for a fallback push.
	push := func(args ...string) error {
		return gitutil.WithRepoLock(ctx, ws.Path, func() error {
			if err := gitutil.IsSafeForGitOps(ws.Path); err != nil {
				return err
			}
			if err := gitutil.ValidateSessionPublication(ctx, ws.Path); err != nil {
				return err
			}
			_, err := gitutil.RunGit(ctx, ws.Path, args...)
			return err
		})
	}
	pushArgs := []string{
		"-c", "credential.helper=",
		"-c", "credential.helper=" + helperCmd,
		"push", "origin", "HEAD", "--quiet",
	}
	if pushErr := push(pushArgs...); pushErr != nil {
		errMsg := pushErr.Error()
		if strings.Contains(errMsg, "LFS") || strings.Contains(errMsg, "lfs") || strings.Contains(errMsg, "allowincompletepush") {
			s.logger.Warn("gc: LFS objects missing, retrying push with allowincompletepush",
				"path", ws.Path, "error", pushErr)
			retryArgs := []string{
				"-c", "credential.helper=",
				"-c", "credential.helper=" + helperCmd,
				"-c", "lfs.allowincompletepush=true",
				"push", "origin", "HEAD", "--quiet",
			}
			if retryErr := push(retryArgs...); retryErr != nil {
				return fmt.Errorf("push failed (even with allowincompletepush): %w", retryErr)
			}
			s.logger.Info("gc: push succeeded with allowincompletepush", "path", ws.Path)
			return nil
		}
		return fmt.Errorf("push failed: %w", pushErr)
	}

	return nil
}

// maxGCDiffSize is the maximum diff size (50 MB) we'll capture during GC.
// Diffs larger than this are skipped to prevent OOM from a rogue agent
// committing and then modifying a huge binary.
const maxGCDiffSize = 50 * 1024 * 1024

// workingTreeEmpty reports whether the repo's working tree contains only .git
// (nothing else — no tracked files, no untracked files, no directories). This
// is the "rogue agent nuked the working tree" signal: treat it as corruption,
// not as a diff to preserve.
func workingTreeEmpty(repoPath string) (bool, error) {
	entries, err := os.ReadDir(repoPath)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}
		return false, nil
	}
	return true, nil
}

// gcCaptureDiff captures everything not yet reflected at baseRef — working
// tree plus index, diffed against baseRef — as a binary-safe patch file.
// Returns (hasDiff, error). Streams diff directly to disk (not into memory)
// to avoid OOM on large diffs. Diffs exceeding maxGCDiffSize are skipped
// with a warning.
//
// baseRef is "HEAD" for the normal uncommitted-changes-only capture (step
// 0b); callers that need to also carry forward committed-but-unpushed
// commits (the ledger-wedge diverge-capture path in
// runBlueGreenGCOpts) pass the merge-base with the remote instead, which
// folds both into one diff.
//
// If the working tree is empty (only .git remains), treat this as corruption
// rather than an intentional mass-delete and skip diff capture so the reclone
// restores the committed content from remote.
func (s *SyncScheduler) gcCaptureDiff(ctx context.Context, repoPath, diffFile, baseRef string) (bool, error) {
	if empty, err := workingTreeEmpty(repoPath); err == nil && empty {
		s.logger.Info("gc: working tree empty, skipping diff capture (will restore from remote)", "path", repoPath)
		return false, nil
	}

	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "diff", "--binary", baseRef)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, fmt.Errorf("git diff pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("git diff start: %w", err)
	}

	outFile, err := os.OpenFile(diffFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		_ = cmd.Wait()
		return false, fmt.Errorf("create diff file: %w", err)
	}

	written, copyErr := io.Copy(outFile, io.LimitReader(stdout, maxGCDiffSize+1))
	outFile.Close()

	if waitErr := cmd.Wait(); waitErr != nil {
		_ = os.Remove(diffFile)
		return false, fmt.Errorf("git diff HEAD: %w", waitErr)
	}

	if copyErr != nil {
		_ = os.Remove(diffFile)
		return false, fmt.Errorf("write diff file: %w", copyErr)
	}

	if written == 0 {
		_ = os.Remove(diffFile)
		return false, nil
	}

	if written > maxGCDiffSize {
		_ = os.Remove(diffFile)
		s.logger.Warn("gc: diff too large, cannot preserve changes", "path", repoPath, "size", written, "max", maxGCDiffSize)
		return false, fmt.Errorf("diff too large (%d bytes, max %d) — cannot safely preserve uncommitted changes", written, maxGCDiffSize)
	}

	s.logger.Info("gc: captured uncommitted changes", "path", repoPath, "diff_size", written)
	return true, nil
}

// gcCaptureUntracked copies untracked files (excluding gitignored) to a temp directory.
// Returns (hasFiles, error).
func (s *SyncScheduler) gcCaptureUntracked(ctx context.Context, repoPath, destDir string) (bool, error) {
	output, err := gitutil.RunGit(ctx, repoPath, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return false, fmt.Errorf("git ls-files: %w", err)
	}

	// A .gitignore that misses .sageox/cache lists the cache here. gcPreserveCache
	// already copies it and gcRestoreUntracked skips it, so a copy here would
	// only take a second cache's worth of disk.
	var files []string
	for _, relPath := range strings.Split(strings.TrimSpace(output), "\n") {
		if relPath = strings.TrimSpace(relPath); relPath != "" && !strings.HasPrefix(relPath, ".sageox/cache/") {
			files = append(files, relPath)
		}
	}
	if len(files) == 0 {
		return false, nil
	}

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return false, fmt.Errorf("create untracked dir: %w", err)
	}

	copied := 0
	for _, relPath := range files {
		// guard against path traversal and symlink escape
		absResolved, err := filepath.Abs(filepath.Join(repoPath, relPath))
		if err != nil {
			s.logger.Warn("gc: skipping untracked file, cannot resolve path", "path", relPath, "error", err)
			continue
		}
		absRepo, _ := filepath.Abs(repoPath)
		// use filepath.Rel for separator-aware containment (prevents /tmp/repo-evil matching /tmp/repo)
		rel, err := filepath.Rel(absRepo, absResolved)
		if err != nil || strings.HasPrefix(rel, "..") {
			s.logger.Warn("gc: skipping untracked file outside repo boundary", "path", relPath)
			continue
		}

		srcPath := filepath.Join(repoPath, relPath)
		dstPath := filepath.Join(destDir, relPath)

		if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
			s.logger.Warn("gc: failed to create dir for untracked file", "path", relPath, "error", err)
			continue
		}

		if err := copyFile(srcPath, dstPath); err != nil {
			s.logger.Warn("gc: failed to copy untracked file", "path", relPath, "error", err)
			continue
		}
		// Restore moves this copy into place, and creating it applied the
		// daemon's umask. If the chmod fails, the check before .old is
		// removed sees any execute bit it lost and keeps .old.
		if info, err := os.Lstat(srcPath); err == nil && info.Mode().IsRegular() {
			_ = os.Chmod(dstPath, info.Mode())
		}
		copied++
	}

	s.logger.Info("gc: captured untracked files", "path", repoPath, "count", copied)
	return copied > 0, nil
}

// gcRestoreDiff applies a previously captured diff to the recloned repo.
// Tries --3way first for merge support, falls back to --reject for partial apply.
func (s *SyncScheduler) gcRestoreDiff(ctx context.Context, repoPath, diffFile string) error {
	// try clean apply with 3-way merge
	if _, err := gitutil.RunGit(ctx, repoPath, "apply", "--3way", diffFile); err == nil {
		s.logger.Info("gc: restored uncommitted changes", "path", repoPath)
		return nil
	}

	// Fall back to --reject: applies whatever hunks it can and writes .rej
	// files for the rest. `git apply --reject` exits non-zero whenever AT
	// LEAST ONE hunk is rejected — even when every other hunk in the same
	// invocation applied cleanly — so the exit code alone cannot tell
	// "nothing was restored" from "most of it was, a few hunks conflicted".
	// Judge the outcome by what's actually on disk (.rej files) instead of
	// by rejectErr, and always sweep .rej markers regardless of the exit
	// code — previously that sweep only ran on the (in practice
	// unreachable, since any real reject makes the exit code non-zero)
	// success path, so real partial-reject runs left .rej files sitting in
	// the working tree permanently, unswept, and undocumented as such.
	_, rejectErr := gitutil.RunGit(ctx, repoPath, "apply", "--reject", diffFile)

	// Delete the .rej artifacts immediately. They are useless conflict markers
	// that, left in the tree, get swept into ledger history by the broad
	// `git add -A` commit paths AND keep the checkout permanently "dirty"
	// (blocking future GC reclone). The complete change is still recoverable
	// from diffFile, which we surface in the log.
	removed := removeRejFiles(repoPath)

	switch {
	case removed > 0:
		// partial apply: some hunks landed, some were rejected and
		// discarded. Report this as an error so the caller keeps diffFile
		// around (diffApplied=false) — the rejected content isn't purely
		// gone, but it's not been cleanly restored either, and a human
		// should know that rather than assume everything came back.
		s.logger.Warn("gc: restored uncommitted changes with conflicts; some hunks could not be applied",
			"path", repoPath, "rej_discarded", removed, "diff_preserved_at", diffFile)
		return fmt.Errorf("partial apply: %d hunk(s) rejected (diff preserved at %s)", removed, diffFile)
	case rejectErr != nil:
		// --reject itself failed and produced no .rej markers at all — a
		// harder failure than "some hunks conflicted" (e.g. the patch
		// doesn't apply to this tree in any form). Nothing was restored.
		return fmt.Errorf("git apply failed (diff preserved at %s): %w", diffFile, rejectErr)
	default:
		// no error and nothing rejected — every hunk applied via --reject
		// with zero conflicts (the --3way attempt above failed for some
		// other reason, e.g. a 3-way-specific limitation, not an actual
		// content conflict).
		s.logger.Info("gc: restored uncommitted changes (reject fallback, no conflicts)", "path", repoPath)
		return nil
	}
}

// removeRejFiles deletes every *.rej file under repoPath (excluding .git) and
// returns the count removed. Best-effort: individual delete failures are
// skipped so one unreadable path can't abort the sweep.
func removeRejFiles(repoPath string) int {
	removed := 0
	_ = filepath.WalkDir(repoPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		// only regular files (skip symlinks) to avoid following a link out of
		// the repo; the tree is ox-managed, not adversarial input.
		if strings.HasSuffix(d.Name(), ".rej") && d.Type().IsRegular() {
			if os.Remove(path) == nil { //nolint:gosec // G122: ox-managed repo tree, symlinks skipped above
				removed++
			}
		}
		return nil
	})
	return removed
}

// gcRestoreUntracked moves previously captured untracked files back into the
// repo. Moving needs no second copy on disk while the previous checkout is
// still kept, and leaves the backup holding only the files that did not
// restore, so nothing replays one that did over later edits. It never
// replaces a path the repo already has: a different file stays in the backup,
// and the previous checkout is then kept with it.
func (s *SyncScheduler) gcRestoreUntracked(repoPath, untrackedDir string) error {
	var firstErr error
	err := filepath.WalkDir(untrackedDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		relPath, err := filepath.Rel(untrackedDir, path)
		if err != nil {
			return nil
		}
		// The cache was carried across by rename and is newer than this copy,
		// taken before the clone; a Ledger whose .gitignore misses .sageox/cache
		// lists it as untracked, and copying it back truncated raw.jsonl.
		if strings.HasPrefix(filepath.ToSlash(relPath), ".sageox/cache/") {
			return nil
		}

		dstPath := filepath.Join(repoPath, relPath)
		if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
			s.logger.Warn("gc: failed to create dir for untracked restore", "path", relPath, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			return nil
		}

		err = moveNoReplace(path, dstPath)
		if errors.Is(err, fs.ErrExist) {
			if same, _ := sameContent(path, dstPath, 0o111); same {
				if err := os.Remove(path); err != nil && firstErr == nil { //nolint:gosec // G122: GC's own backup, written under the GC lock
					firstErr = err
				}
				return nil
			}
			s.logger.Warn("gc: untracked file collides with one the new checkout has, kept in the backup", "path", relPath)
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: the new checkout has this path", relPath)
			}
			return nil
		}
		if err != nil {
			s.logger.Warn("gc: failed to restore untracked file", "path", relPath, "error", err)
			if firstErr == nil {
				firstErr = err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return firstErr
}

// moveNoReplace moves the file or symbolic link at src to dst, failing with an
// fs.ErrExist error if dst exists, even when something creates it meanwhile.
// src and dst must be on the same filesystem. A file it cannot move stays at
// src, and dst is never half-written.
func moveNoReplace(src, dst string) error {
	err := renameNoReplace(src, dst)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	// Any other failure, such as a platform or volume without exclusive
	// renames, falls back to a hard link, which refuses an existing name too.
	return linkNoReplace(src, dst)
}

// linkNoReplace is moveNoReplace by linking dst first and only then removing
// src.
func linkNoReplace(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		err = os.Symlink(target, dst)
		if err != nil {
			return err
		}
	} else if err := os.Link(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}

// validateGCClone checks that a freshly cloned repo has the minimum expected
// content for a team context. Returns false if validation fails.
func (s *SyncScheduler) validateGCClone(repoPath string, cfg *manifest.ManifestConfig) bool {
	// .git must exist
	if _, err := os.Stat(filepath.Join(repoPath, ".git")); err != nil {
		s.logger.Error("gc validate: .git missing", "path", repoPath)
		return false
	}

	// .sageox must exist
	if _, err := os.Stat(filepath.Join(repoPath, ".sageox")); err != nil {
		s.logger.Error("gc validate: .sageox missing", "path", repoPath)
		return false
	}

	if !hasTeamCoreFile(repoPath) {
		s.logger.Error("gc validate: no core files (SOUL.md, TEAM.md, MEMORY.md)", "path", repoPath)
		return false
	}

	// verify no denied paths materialized
	if cfg != nil {
		for _, denied := range cfg.Denies {
			if _, err := os.Stat(filepath.Join(repoPath, denied)); err == nil {
				s.logger.Error("gc validate: denied path materialized", "path", repoPath, "denied", denied)
				return false
			}
		}
	}

	return true
}

// hasTeamCoreFile reports whether a team context checkout holds at least one of
// SOUL.md, TEAM.md and MEMORY.md.
func hasTeamCoreFile(repoPath string) bool {
	for _, f := range []string{"SOUL.md", "TEAM.md", "MEMORY.md"} {
		if info, err := os.Stat(filepath.Join(repoPath, f)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// reportIncompleteTeamContext keeps an issue raised while the team context
// checkout at ws.Path has none of the core files validateGCClone requires of a
// fresh clone. That is the checkout git leaves when a sparse checkout fails on
// a full disk: it rolls back to .sageox/ only.
func (s *SyncScheduler) reportIncompleteTeamContext(ws WorkspaceState) {
	if s.issues == nil {
		return
	}
	repoName := ws.TeamName
	if repoName == "" {
		repoName = ws.ID
	}
	if hasTeamCoreFile(ws.Path) {
		s.issues.ClearIssue(IssueTypeTeamContextIncomplete, repoName)
		return
	}
	s.issues.SetIssue(DaemonIssue{
		Type:     IssueTypeTeamContextIncomplete,
		Severity: SeverityWarning,
		Repo:     repoName,
		Summary:  "checkout has no SOUL.md, TEAM.md or MEMORY.md, so AI coworkers get incomplete Team Context (check free disk space and `ox daemon logs`)",
	})
}

// markKeptCheckout records that the previous checkout at gcBackupPath(ws.Path)
// is kept on purpose, so no check recovers it as an interrupted swap, and
// stores summary for reportKeptCheckout. A full disk can refuse to create the
// marker yet allow a rename (HFS+), or the reverse (APFS), so it tries both.
// If both fail, it deletes the restore's leftover copies, which the kept
// checkout holds too: recovery then has nothing to replay over later edits,
// and the create is tried again in the space they freed.
func (s *SyncScheduler) markKeptCheckout(ws WorkspaceState, summary string) {
	marker := gcKeptMarkerPath(ws.Path)
	if os.WriteFile(marker, []byte(summary), 0o600) == nil {
		return
	}
	if _, err := os.Stat(marker); err == nil {
		return // created, but the summary did not fit
	}
	if os.Rename(ws.Path+".gc-swap-done", marker) == nil {
		_ = os.WriteFile(marker, []byte(summary), 0o600)
		return
	}
	_ = os.Remove(ws.Path + ".gc-diff")
	_ = os.RemoveAll(ws.Path + ".gc-untracked")
	if err := os.WriteFile(marker, []byte(summary), 0o600); err != nil {
		s.logger.Error("gc: cannot mark the previous checkout as kept", "path", marker, "error", err)
	}
}

// reportKeptCheckout keeps gc_kept_previous_checkout in step with the previous
// checkout GC kept, at every check rather than only when GC runs. While that
// checkout exists, the issue is raised from the summary its marker carries, so
// a daemon restart does not drop it. Once a person deletes the checkout, the
// issue and any marker left go.
func (s *SyncScheduler) reportKeptCheckout(ws WorkspaceState) {
	repoName := ws.TeamName
	if repoName == "" {
		repoName = ws.ID
	}
	marker := gcKeptMarkerPath(ws.Path)
	if _, err := os.Lstat(gcBackupPath(ws.Path)); errors.Is(err, fs.ErrNotExist) {
		_ = os.Remove(marker)
		if s.issues != nil {
			s.issues.ClearIssue(IssueTypeGCKeptPreviousCheckout, repoName)
		}
		return
	}
	summary, err := os.ReadFile(marker)
	if err != nil || s.issues == nil {
		return // without a marker the copy is an interrupted swap, which GC recovers
	}
	if len(summary) == 0 { // writing the summary failed, as on a full disk
		summary = []byte("previous checkout kept at " + gcBackupPath(ws.Path) + ": review it, then delete it")
	}
	s.issues.SetIssue(DaemonIssue{
		Type:            IssueTypeGCKeptPreviousCheckout,
		Severity:        SeverityWarning,
		Repo:            repoName,
		Summary:         string(summary),
		RequiresConfirm: true,
	})
}

// validateLedgerGCClone checks that a freshly cloned repo has the minimum expected
// content for a ledger. Returns false if validation fails.
func (s *SyncScheduler) validateLedgerGCClone(repoPath string) bool {
	// .git must exist
	if _, err := os.Stat(filepath.Join(repoPath, ".git")); err != nil {
		s.logger.Error("gc validate: .git missing", "path", repoPath)
		return false
	}

	// sessions/ directory must exist (core ledger directory)
	if _, err := os.Stat(filepath.Join(repoPath, "sessions")); err != nil {
		s.logger.Error("gc validate: sessions/ missing", "path", repoPath)
		return false
	}

	return true
}

// Cache preservation and file copying moved to shared packages so ledger read
// sync preserves a cache through the same code (ox #1045). The GC keeps its
// names for them.
var (
	gcPreserveCache = ledger.PreserveCache
	gcRestoreCache  = ledger.RestoreCache
	copyFile        = fileutil.CopyFile
)

// reopenWhisperStoreAfterGC reopens the ledger whisper store after a
// successful GC reclone. The rename-swap invalidates the old sql.DB handle
// because the underlying inode is deleted — even though cache files are
// preserved and copied back, the daemon's open file descriptor is stale.
func (s *SyncScheduler) reopenWhisperStoreAfterGC() {
	s.mu.Lock()
	registry := s.whisperRegistry
	s.mu.Unlock()

	if registry == nil {
		return
	}

	ep := s.workspaceRegistry.GetEndpoint()
	repoID := config.GetRepoID(s.config.ProjectRoot)
	if ep == "" || repoID == "" {
		s.logger.Warn("gc: cannot reopen whisper store, endpoint or repoID not yet loaded",
			"endpoint", ep, "repoID", repoID)
		return
	}

	whisperDir := paths.WhisperDBDir(repoID, ep)
	if err := paths.CheckNoSymlinksBelow(paths.LedgersDataDir(repoID, ep), whisperDir); err != nil {
		s.logger.Error("whisper_store_refused", "path", whisperDir, "reason", "symlink_in_ledger_cache", "error", err)
		return
	}
	dbPath := filepath.Join(whisperDir, "whisper.db")
	if err := registry.ReopenLedgerStore(dbPath); err != nil {
		s.logger.Error("gc: failed to reopen whisper store after ledger reclone", "error", err)
	}
}

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"log/slog"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
)

// Ledger Git Health check slug constants
const (
	CheckSlugLedgerRemoteReachable = "ledger-remote-reachable"
	CheckSlugLedgerBranchStatus    = "ledger-branch-status"
	CheckSlugLedgerCleanWorkdir    = "ledger-clean-workdir"
	CheckSlugLedgerURLAPIMatch     = "ledger-url-api-match"
	CheckSlugLedgerCacheTracked    = "ledger-cache-tracked"
	CheckSlugLedgerRejTracked      = "ledger-rej-tracked"
	// CheckSlugLedgerUnmergedPaths detects an in-progress merge/rebase/cherry-pick
	// that has left files in U-state. These wedges silently block every future
	// commit on the ledger (push-summary, doctor auto-commit, session uploads)
	// until cleared. See bd ox-8zd3 for the original incident.
	CheckSlugLedgerUnmergedPaths = "ledger-unmerged-paths"
	// CheckSlugLedgerStuckOperation detects an in-progress merge/rebase/cherry-pick
	// that has NO unresolved conflicts — the blind spot the unmerged-paths check
	// misses. Its worst case is a structurally-incomplete "zombie" rebase-merge
	// dir (only an autostash entry, no head-name/orig-head) left by a process
	// killed mid-rebase: `git rebase --abort` cannot clear it, so every ledger
	// pull fails with "already a rebase-merge directory" until it is quit. See
	// bd ox-j3cl for the original incident.
	CheckSlugLedgerStuckOperation = "ledger-stuck-operation"
	// CheckSlugLedgerStrandedAutostash counts `autostash` entries in the ledger's
	// stash list: working-tree changes a pull or rebase abort could not put back.
	// Detection only; the stashes are never applied or dropped automatically.
	CheckSlugLedgerStrandedAutostash = "ledger-stranded-autostash"
)

func init() {
	// ============================================================
	// Ledger Git Health checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerRemoteReachable,
		Name:        "Ledger remote connectivity",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Verifies ledger remote is reachable",
		Run:         func(fix bool) checkResult { return checkLedgerRemoteReachable() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerBranchStatus,
		Name:        "Ledger branch status",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelAuto,
		Description: "Checks if local ledger branch is up-to-date with remote",
		Run:         func(fix bool) checkResult { return checkLedgerBranchStatus(fix) },
	})

	// Register the unmerged-paths check ahead of the clean-workdir check so
	// the wedge — which silently blocks every future commit — surfaces with
	// a higher-priority status before the dirty-workdir check tries (and
	// fails) to auto-commit on top of it. The actual ordering in the
	// doctor run is established in checkLedgerGitHealth (doctor.go); this
	// note documents the intent for anyone touching either site.
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerUnmergedPaths,
		Name:        "Ledger unmerged paths",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelAuto,
		Description: "Detects ledger files left in U-state by a stuck merge/rebase/cherry-pick",
		Run:         func(fix bool) checkResult { return checkLedgerUnmergedPaths(fix) },
	})

	// Register the stuck-operation check alongside unmerged-paths: together they
	// cover both wedge shapes — WITH conflicts (unmerged-paths) and WITHOUT
	// conflicts (stuck-operation, incl. the zombie rebase dir that git rebase
	// --abort cannot clear). Ordering in the doctor run is set in
	// checkLedgerGitHealth (doctor.go).
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerStuckOperation,
		Name:        "Ledger stuck operation",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelAuto,
		Description: "Detects a stuck merge/rebase/cherry-pick (incl. a corrupt rebase dir) blocking ledger sync",
		Run:         func(fix bool) checkResult { return checkLedgerStuckOperation(fix) },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerStrandedAutostash,
		Name:        "Ledger stranded autostash",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Counts autostash entries git parked in the ledger stash list because it could not re-apply them",
		Run:         func(fix bool) checkResult { return checkLedgerStrandedAutostash() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerCleanWorkdir,
		Name:        "Ledger clean workdir",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelAuto,
		Description: "Checks for uncommitted changes in ledger repository outside data/plans/",
		Run:         func(fix bool) checkResult { return checkLedgerCleanWorkdir(fix) },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerCacheTracked,
		Name:        "Ledger cache files untracked",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelAuto,
		Description: "Detects local-only cache files that were accidentally committed to the ledger",
		Run:         func(fix bool) checkResult { return checkLedgerCacheTracked(fix) },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerRejTracked,
		Name:        "Ledger .rej files untracked",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelAuto,
		Description: "Detects git apply --reject artifacts (.rej) swept into the ledger",
		Run:         func(fix bool) checkResult { return checkLedgerRejTracked(fix) },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerURLAPIMatch,
		Name:        "Ledger remote URL vs API",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelConfirm,
		Description: "Verifies local ledger remote URL matches the API-authoritative URL",
		Run:         checkLedgerURLAPIMatch,
	})
}

// getLedgerPath returns the ledger path from local config or default.
// Returns empty string if no ledger is configured or found.
func getLedgerPath() string {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return ""
	}

	localCfg, err := config.LoadLocalConfig(gitRoot)
	if err == nil && localCfg != nil && localCfg.Ledger != nil && localCfg.Ledger.Path != "" {
		return localCfg.Ledger.Path
	}

	// try default path
	defaultPath, err := ledger.DefaultPath()
	if err != nil {
		return ""
	}

	if ledger.Exists(defaultPath) {
		return defaultPath
	}

	return ""
}

// checkLedgerRemoteReachable verifies the ledger remote is reachable.
// Uses git ls-remote with a timeout to check connectivity.
func checkLedgerRemoteReachable() checkResult {
	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck("Ledger remote connectivity", "no ledger found", "")
	}

	if !isGitRepo(ledgerPath) {
		return SkippedCheck("Ledger remote connectivity", "ledger not a git repo", "")
	}

	// check if remote is configured
	remoteCmd := exec.Command("git", "-C", ledgerPath, "remote", "get-url", "origin")
	output, err := remoteCmd.Output()
	if err != nil {
		return SkippedCheck("Ledger remote connectivity", "no origin remote", "")
	}

	remoteURL := strings.TrimSpace(string(output))
	if remoteURL == "" {
		return SkippedCheck("Ledger remote connectivity", "empty remote URL", "")
	}

	// test connectivity with git ls-remote (with timeout)
	lsCmd := exec.Command("git", "-C", ledgerPath, "ls-remote", "--exit-code", "-q", "origin", "HEAD")

	// capture stderr for error classification
	var stderrBuf strings.Builder
	lsCmd.Stderr = &stderrBuf

	done := make(chan error, 1)
	go func() {
		done <- lsCmd.Run()
	}()

	select {
	case err := <-done:
		if err != nil {
			stderrOutput := stderrBuf.String()
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
				// distinguish 403 (access denied) from 401 (auth failed)
				stderrLower := strings.ToLower(stderrOutput)
				if gitutil.IsHTTP403(stderrOutput) || strings.Contains(stderrLower, "forbidden") {
					return WarningCheck("Ledger remote connectivity", "access denied",
						"You are not a member of this team. Request an invite URL from a team admin.")
				}
				return WarningCheck("Ledger remote connectivity", "auth failed",
					"Check git credentials or SSH keys for ledger remote")
			}
			return WarningCheck("Ledger remote connectivity", "unreachable",
				"Check network connection or verify remote URL is correct")
		}
		return PassedCheck("Ledger remote connectivity", "reachable")
	case <-time.After(10 * time.Second):
		_ = lsCmd.Process.Kill()
		return WarningCheck("Ledger remote connectivity", "timeout",
			"Remote did not respond within 10s - check network or firewall")
	}
}

// checkLedgerBranchStatus checks if local ledger branch is up-to-date with remote.
// Reports if the branch is ahead, behind, or diverged from remote.
// With fix=true, auto-syncs: pushes when ahead, pulls when behind, rebase+push when diverged.
// The ledger is fully ox-managed, so auto-sync is safe.
func checkLedgerBranchStatus(fix bool) checkResult {
	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck("Ledger branch status", "no ledger found", "")
	}

	if !isGitRepo(ledgerPath) {
		return SkippedCheck("Ledger branch status", "ledger not a git repo", "")
	}

	// check if remote is configured
	remoteCmd := exec.Command("git", "-C", ledgerPath, "remote")
	output, err := remoteCmd.Output()
	if err != nil || strings.TrimSpace(string(output)) == "" {
		return SkippedCheck("Ledger branch status", "no remote configured", "")
	}

	// Determine the branch WITHOUT `rev-parse --abbrev-ref HEAD`. On an unborn
	// repo that command prints "HEAD" to stdout AND exits 128, so trusting its
	// output reads as detached-HEAD while trusting its error reads as
	// "can't tell" — the old code took the second path and returned Skipped,
	// making a ledger that had never synced completely invisible to doctor.
	//
	// symbolic-ref works on an unborn branch; rev-parse --verify HEAD is what
	// actually distinguishes unborn (no commits) from detached (commits, no branch).
	symRefCmd := exec.Command("git", "-C", ledgerPath, "symbolic-ref", "--short", "HEAD")
	symRefOutput, symRefErr := symRefCmd.Output()
	hasCommits := exec.Command("git", "-C", ledgerPath, "rev-parse", "--verify", "-q", "HEAD").Run() == nil

	if symRefErr != nil {
		// no symbolic ref: HEAD points straight at a commit (or is unreadable)
		if hasCommits {
			return WarningCheck("Ledger branch status", "detached HEAD",
				"Ledger is in detached HEAD state - checkout a branch")
		}
		return SkippedCheck("Ledger branch status", "failed to get branch", "")
	}
	branch := strings.TrimSpace(string(symRefOutput))

	if !hasCommits {
		return unbornLedgerFailure(ledgerPath, branch, fix)
	}

	// check if tracking branch exists
	trackingCmd := exec.Command("git", "-C", ledgerPath, "rev-parse", "--abbrev-ref", branch+"@{upstream}")
	if _, err := trackingCmd.Output(); err != nil {
		return InfoCheck("Ledger branch status", "no tracking branch",
			"Run `git -C "+ledgerPath+" push -u origin "+branch+"` to set up tracking")
	}

	// NOTE: We intentionally do NOT fetch here. Read-side git operations (fetch/pull)
	// are handled by the daemon. We use cached data from the last daemon sync,
	// which should be recent enough for diagnostics. CLI handles writes (add/commit/push)
	// during session upload, but that's not relevant for this diagnostic check.

	// count commits ahead/behind (using cached remote tracking data)
	aheadCmd := exec.Command("git", "-C", ledgerPath, "rev-list", "--count", branch+"@{upstream}..HEAD")
	aheadOutput, _ := aheadCmd.Output()
	ahead := strings.TrimSpace(string(aheadOutput))

	behindCmd := exec.Command("git", "-C", ledgerPath, "rev-list", "--count", "HEAD.."+branch+"@{upstream}")
	behindOutput, _ := behindCmd.Output()
	behind := strings.TrimSpace(string(behindOutput))

	aheadCount := 0
	behindCount := 0
	_, _ = fmt.Sscanf(ahead, "%d", &aheadCount)   // git rev-list --count always emits digits
	_, _ = fmt.Sscanf(behind, "%d", &behindCount) // git rev-list --count always emits digits

	if aheadCount > 0 && behindCount > 0 {
		if fix {
			return fixLedgerBranchDiverged(ledgerPath, aheadCount, behindCount)
		}
		return WarningCheck("Ledger branch status",
			fmt.Sprintf("diverged: %d ahead, %d behind", aheadCount, behindCount),
			"Run `ox doctor --fix` to reconcile ledger changes")
	}

	if aheadCount > 0 {
		if fix {
			return fixLedgerBranchAhead(ledgerPath, aheadCount)
		}
		return WarningCheck("Ledger branch status",
			fmt.Sprintf("%d commit(s) ahead", aheadCount),
			"Run `ox doctor --fix` to push ledger changes to remote")
	}

	if behindCount > 0 {
		if fix {
			return fixLedgerBranchBehind(ledgerPath, behindCount)
		}
		return WarningCheck("Ledger branch status",
			fmt.Sprintf("%d commit(s) behind", behindCount),
			"Run `ox doctor --fix` to pull latest ledger changes")
	}

	return PassedCheck("Ledger branch status", "up to date")
}

// unbornLedgerFailure reports a ledger whose branch has no commits at all.
//
// This is never benign once the worktree has content: it means every session
// ever recorded for that repo is sitting on one machine and has NEVER reached
// the team. A real ledger sat this way with 184 uncommitted files while doctor
// reported it "skipped".
//
// THREE outcomes, and conflating any two of them is dangerous:
//   - remote has commits → the local clone lost its branch (interrupted clone).
//     Recoverable automatically: fetch and check the branch back out.
//   - remote verifiably empty → never provisioned, or the first push never
//     landed. Committing here would define the repo's initial history, so it is
//     surfaced for a human rather than guessed at.
//   - remote UNREACHABLE → we cannot tell which of the above it is, so we must
//     not suggest seeding. Seeding a ledger that actually has remote history
//     fabricates a divergent root commit.
func unbornLedgerFailure(ledgerPath, branch string, fix bool) checkResult {
	const name = "Ledger branch status"

	untracked := 0
	if out, err := exec.Command("git", "-C", ledgerPath, "status", "--porcelain").Output(); err == nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			untracked = len(strings.Split(s, "\n"))
		}
	}

	// critical marks a result as critical AND tags it with the slug. FailedCheck
	// leaves priority empty, and categorizeCheck routes anything non-critical to
	// the "attention" bucket — so a FAILED REPAIR of a never-synced ledger would
	// otherwise be quieter than the detection that preceded it, and would lose
	// the slug needed to correlate the two.
	critical := func(r checkResult) checkResult {
		r.priority = "critical"
		r.slug = CheckSlugLedgerBranchStatus
		return r
	}

	// Three outcomes, not two. "ls-remote failed" must NEVER be conflated with
	// "remote is genuinely empty": the empty case tells the user to author a
	// brand-new initial commit, and doing that on a ledger that actually has
	// remote history fabricates a divergent root. A transient network blip or an
	// expired token is enough to trigger it — an expired PAT on a real ledger
	// produced exactly this ls-remote failure in the field.
	lsOut, lsErr := exec.Command("git", "-C", ledgerPath, "ls-remote", "--heads", "origin").CombinedOutput()
	if lsErr != nil {
		return critical(FailedCheck(name,
			fmt.Sprintf("branch %q has no commits and the remote could not be reached", branch),
			fmt.Sprintf("%d uncommitted file(s) have never synced, but we could NOT verify whether the "+
				"remote has history.\n       Do not seed this ledger until the remote is reachable — "+
				"seeding one that already has history creates a divergent root commit.\n       "+
				"Check connectivity and credentials (`ox doctor`). %s Then re-run.\n       "+
				"ls-remote: %s",
				untracked, auth.ReauthenticationRemedy(endpoint.GetForProject(findGitRoot())), gitutil.SanitizeOutput(strings.TrimSpace(string(lsOut))))))
	}

	if strings.TrimSpace(string(lsOut)) != "" {
		// Remote has history: the local clone lost its branch. Safe to restore.
		if !fix {
			r := critical(CriticalCheck(name,
				fmt.Sprintf("branch %q has no commits (remote does)", branch),
				fmt.Sprintf("The local clone lost its branch — %d uncommitted file(s) have never synced.\n       "+
					"Run `ox doctor --fix` to restore it from the remote.", untracked)))
			r.fixLevel = FixLevelAuto
			return r
		}
		// Try the checkout FIRST. A clone that merely lost its branch ref almost
		// always still has the objects, so this usually succeeds with no network
		// at all — which keeps `ox doctor --fix` out of the daemon's fetch lane
		// (.claude/rules/daemon-git.md: daemon reads, CLI writes) and avoids
		// contending with a concurrent daemon ref update.
		if _, err := exec.Command("git", "-C", ledgerPath, "checkout", branch).CombinedOutput(); err == nil {
			return PassedCheck(name, fmt.Sprintf("restored branch %q from local objects", branch))
		}
		// Objects genuinely missing — one narrow fetch is the only way back, and
		// a ledger that has never synced is worth it. Locked (ADR-030 D1): the
		// daemon may be mid-fetch on this same clone; without the per-clone
		// lock the two could interleave FETCH_HEAD exactly as in the
		// 2026-09-02 incident.
		var fetchOut []byte
		fetchCtx, fetchCancel := context.WithTimeout(context.Background(), 30*time.Second)
		fetchErr := gitutil.WithRepoLock(fetchCtx, ledgerPath, func() error {
			var err error
			// NewNetworkCmd, not a bare exec.Command: binds the fetch itself
			// to fetchCtx (a stalled network fetch would otherwise run
			// unbounded once the lock is held — fetchCtx only bounded the
			// wait to ACQUIRE it) and disables the interactive credential
			// prompt the daemon/doctor have no TTY to answer.
			fetchOut, err = gitutil.NewNetworkCmd(fetchCtx, "-C", ledgerPath, "fetch", "origin", branch).CombinedOutput()
			return err
		})
		fetchCancel()
		if fetchErr != nil {
			detail := strings.TrimSpace(string(fetchOut))
			if detail == "" {
				detail = fetchErr.Error() // lock could not be acquired — no CombinedOutput to show
			}
			return critical(FailedCheck(name, "fetch failed", gitutil.SanitizeOutput(detail)))
		}
		if out, err := exec.Command("git", "-C", ledgerPath, "checkout", branch).CombinedOutput(); err != nil {
			return critical(FailedCheck(name, "checkout failed", gitutil.SanitizeOutput(strings.TrimSpace(string(out)))))
		}
		return PassedCheck(name, fmt.Sprintf("restored branch %q from remote", branch))
	}

	// Remote verifiably has zero heads. Do NOT auto-commit: this would author the
	// ledger's initial history from whatever happens to be on disk.
	return critical(CriticalCheck(name,
		fmt.Sprintf("ledger has zero commits and %d uncommitted file(s) — nothing has ever synced", untracked),
		fmt.Sprintf("The remote is empty too, so this ledger was never provisioned or its first "+
			"push never landed.\n       Every session recorded here exists only on this machine.\n       "+
			"Verify the ledger is provisioned (`ox status`), then seed it:\n       "+
			"  git -C %s add -A && git -C %s commit -m 'seed ledger' && git -C %s push -u origin %s",
			ledgerPath, ledgerPath, ledgerPath, branch)))
}

// fixLedgerBranchAhead pushes local ledger commits to remote.
func fixLedgerBranchAhead(ledgerPath string, aheadCount int) checkResult {
	// pushLedger refreshes credentials before pushing (same as session upload path)
	if err := pushLedger(context.Background(), ledgerPath); err != nil {
		return FailedCheck("Ledger branch status",
			"push failed",
			fmt.Sprintf("push error: %s", err))
	}
	return PassedCheck("Ledger branch status",
		fmt.Sprintf("pushed %d commit(s)", aheadCount))
}

// fixLedgerBranchBehind pulls remote changes into local ledger.
func fixLedgerBranchBehind(ledgerPath string, behindCount int) checkResult {
	// Locked (ADR-030 D1): the whole pull + conflict-resolution + abort
	// sequence runs under the per-clone lock. A concurrent daemon sync
	// cycle fetching or rebasing the same clone mid-sequence is exactly
	// the 2026-09-02 incident's shape. 30s to ACQUIRE the lock, matching
	// this file's other fetch sites (fixLedgerBranchDiverged, the
	// unborn-branch repair) — this bounds only the wait to get the lock,
	// not the work once inside it, which has its own budgets below.
	var result checkResult
	lockCtx, lockCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer lockCancel()
	lockErr := gitutil.WithRepoLock(lockCtx, ledgerPath, func() error {
		// ADR-030 D3, applied here too: a rebase that already existed
		// before this call's own pull is not this call's to resolve or
		// abort — it belongs to whoever started it (a human running raw
		// git is the one realistic case once the lock is held). Only a
		// rebase this specific pull created is safe to touch below.
		hadRebaseBefore := gitutil.IsRebaseInProgress(ledgerPath)

		// --autostash: uncommitted local changes must not block the pull.
		// Bounded so a hung network pull can't hold the lock forever.
		ahead := gitutil.CommitsAhead(context.Background(), ledgerPath)
		baseCtx, baseCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer baseCancel()
		pullCtx, pullCancel := gitutil.PullContext(baseCtx, ahead, nil)
		if !hadRebaseBefore {
			// Existing autostash conflicts need a lossless metadata repair,
			// not the positional resolution used for an active rebase.
			if _, err := gitutil.ResolveAutostashConflicts(pullCtx, ledgerPath, ledger.AutoResolvePrefixes, nil); err != nil {
				pullCancel()
				result = FailedCheck("Ledger branch status", "autostash recovery failed",
					fmt.Sprintf("Local changes remain unresolved before pull: %s", err))
				return nil
			}
		}
		pullCmd := gitutil.NewNetworkCmd(pullCtx, "-C", ledgerPath, "pull", "--rebase", "--autostash")
		output, err := pullCmd.CombinedOutput()
		timedOut := gitutil.PullTimedOut(pullCtx, err)
		pullCancel()
		if timedOut {
			// the killed pull leaves its rebase behind; clear it now
			if found, abortErr := gitutil.RecoverPullTimeoutInRebase(lockCtx, ledgerPath, "ledger", ahead, slog.Default()); found {
				if abortErr != nil {
					result = FailedCheck("Ledger branch status", "pull timed out and rebase abort failed", abortErr.Error())
				} else {
					result = FailedCheck("Ledger branch status", "pull timed out", "The pull exceeded its time budget and was aborted cleanly; rerun ox doctor --fix")
				}
				return nil
			}
		}
		if err != nil {
			errStr := strings.TrimSpace(string(output))
			if hadRebaseBefore {
				result = FailedCheck("Ledger branch status",
					"pull --rebase failed",
					fmt.Sprintf("A rebase was already in progress before this pull (not started by ox doctor --fix) — not touching it: %s", errStr))
				return nil
			}
			// Route through automerge, not the bare accept-theirs call. This was the
			// one reconcile path that skipped the tiered resolver, so it got no union
			// tier and no LLM tier while every other path (CLI push, daemon pull,
			// diverged fix) went through ledgerLLMResolveHook. Behind-only pulls hit
			// exactly the same sessions/ conflicts as the others.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			resolved, resolveErr := ledgerLLMResolveHook()(ctx, ledgerPath, nil)
			cancel()
			// resolved MUST be honored, not just resolveErr. The hook maps
			// automerge's ErrLLMUnavailable to (false, nil) on purpose: the LLM
			// tier is opt-in via OX_LLM_MERGE_BIN, so "no binary configured" is
			// the ordinary state of a default install, not an error worth
			// shouting about. Checking only the error therefore reads "I could
			// not resolve this" as success, skips the abort, and leaves the
			// rebase in progress — and ADR-030 D3 makes every later run decline
			// to touch a rebase it did not start, so the ledger stays wedged
			// until a human does git surgery. internal/gitutil/push.go states
			// the contract every other caller already honors: "(false, nil) ...
			// PushWithRetry aborts the rebase and returns an error."
			if resolveErr != nil || !resolved {
				slog.Debug("rebase auto-resolve failed", "error", resolveErr, "resolved", resolved)
				// AuditAndAbort: log HEAD SHA, unmerged files, and stash count
				// before discarding rebase state so silent recovery is not
				// invisible. See ox-ooy3 and .claude/rules/daemon-git.md.
				abortCtx, abortCancel := context.WithTimeout(context.Background(), 15*time.Second)
				_ = gitutil.AuditAndAbort(abortCtx, ledgerPath, gitutil.AuditOpRebase, "doctor --fix auto-resolve failed", slog.Default())
				abortCancel()
				reason := "auto-resolve could not resolve every conflicted path"
				if resolveErr != nil {
					reason = resolveErr.Error()
				}
				result = FailedCheck("Ledger branch status",
					"pull --rebase failed (aborted)",
					fmt.Sprintf("Conflict during rebase (aborted to restore clean state): %s: %s", errStr, reason))
				return nil
			}
			result = PassedCheck("Ledger branch status",
				fmt.Sprintf("pulled %d commit(s) (auto-resolved conflicts)", behindCount))
		} else {
			result = PassedCheck("Ledger branch status",
				fmt.Sprintf("pulled %d commit(s)", behindCount))
		}
		// Git can finish the pull or rebase successfully while restoring the
		// autostash leaves an unmerged index. Verify both success paths.
		recoveryCtx, recoveryCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer recoveryCancel()
		if _, err := gitutil.ResolveAutostashConflicts(recoveryCtx, ledgerPath, ledger.AutoResolvePrefixes, nil); err != nil {
			result = FailedCheck("Ledger branch status",
				"autostash recovery failed",
				fmt.Sprintf("Pull completed, but local changes remain unresolved: %s", err))
		}
		return nil
	})
	if lockErr != nil {
		detail := lockErr.Error()
		if gitutil.IsRepoLockBusy(lockErr) {
			detail = "a concurrent ox process (daemon sync, another doctor run) held the ledger; try again"
		}
		return FailedCheck("Ledger branch status", "could not acquire ledger lock", detail)
	}
	return result
}

// fixLedgerBranchDiverged reconciles a diverged ledger by rebasing then pushing.
// The daemon proactively rebases diverged branches, so by the time a user runs
// ox doctor --fix the divergence may already be resolved. Re-check before
// attempting the heavier PushWithRetry path.
func fixLedgerBranchDiverged(ledgerPath string, aheadCount, behindCount int) checkResult {
	// re-fetch so we compare against the latest remote state. Locked
	// (ADR-030 D1): serializes against a concurrent daemon fetch on the same
	// clone. Best-effort either way — a stale re-check just falls through to
	// the ahead/behind counts the caller already has.
	fetchCtx, fetchCancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := gitutil.WithRepoLock(fetchCtx, ledgerPath, func() error {
		// NewNetworkCmd binds the fetch to fetchCtx too, not just the lock
		// wait — see the matching comment in the unborn-branch repair above.
		_, err := gitutil.NewNetworkCmd(fetchCtx, "-C", ledgerPath, "fetch", "--quiet").CombinedOutput()
		return err
	}); err != nil {
		slog.Debug("fetch before diverged re-check failed", "error", err)
	}
	fetchCancel()

	// re-check ahead/behind — daemon may have already reconciled
	revCmd := exec.Command("git", "-C", ledgerPath, "rev-list", "--left-right", "--count", "origin/main...HEAD")
	if revOut, err := revCmd.Output(); err == nil {
		parts := strings.Fields(strings.TrimSpace(string(revOut)))
		if len(parts) == 2 {
			behind, ahead := 0, 0
			_, _ = fmt.Sscanf(parts[0], "%d", &behind) // git rev-list --count always emits digits
			_, _ = fmt.Sscanf(parts[1], "%d", &ahead)  // git rev-list --count always emits digits

			switch {
			case ahead == 0 && behind == 0:
				return PassedCheck("Ledger branch status", "already reconciled (synced by daemon)")
			case ahead > 0 && behind == 0:
				return fixLedgerBranchAhead(ledgerPath, ahead)
			case ahead == 0 && behind > 0:
				return fixLedgerBranchBehind(ledgerPath, behind)
			}
			// still diverged — update counts and fall through
			aheadCount = ahead
			behindCount = behind
		}
	}

	// pushLedger handles pull --rebase + auto-resolve + push with credential refresh
	if err := pushLedger(context.Background(), ledgerPath); err != nil {
		return FailedCheck("Ledger branch status",
			"reconcile failed",
			fmt.Sprintf("push error: %s", err))
	}
	return PassedCheck("Ledger branch status",
		fmt.Sprintf("reconciled: rebased %d + pushed %d commit(s)", behindCount, aheadCount))
}

// checkLedgerUnmergedPaths detects ledger files left in U-state by a stuck
// merge / rebase / cherry-pick. These wedges silently block every future
// commit on the ledger — including push-summary and ox doctor's own
// auto-commit path — until the operation is aborted or the conflicts are
// resolved.
//
// Failure prevented: a 6-day-old wedge in sessions/<name>/ that blocked
// every coworker's push-summary while ox doctor reported "Ledger clean
// workdir: 3 modified" (the wedge was silently lumped into the modified
// counter). See bd ox-8zd3 for the original incident.
func checkLedgerUnmergedPaths(fix bool) checkResult {
	const name = "Ledger unmerged paths"

	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck(name, "no ledger found", "")
	}

	if !isGitRepo(ledgerPath) {
		return SkippedCheck(name, "ledger not a git repo", "")
	}

	statusCmd := exec.Command("git", "-C", ledgerPath, "status", "--porcelain=v1")
	output, err := statusCmd.Output()
	if err != nil {
		return SkippedCheck(name, "status check failed", "")
	}

	unmerged := parseUnmergedPaths(string(output))
	if len(unmerged) == 0 {
		return PassedCheck(name, "no conflicts")
	}

	if !fix {
		return unmergedPathsFailure(name, ledgerPath, unmerged)
	}

	return fixLedgerUnmergedPaths(ledgerPath, unmerged)
}

// unmergedPathsFailure constructs the P0 failure surfaced when unmerged
// paths are present. Extracted so the message shape is unit-testable
// without standing up a real git repo.
func unmergedPathsFailure(name, ledgerPath string, unmerged []unmergedPath) checkResult {
	sample := make([]string, 0, 3)
	for i, u := range unmerged {
		if i >= 3 {
			break
		}
		sample = append(sample, fmt.Sprintf("%s %s", u.Code, u.Path))
	}
	more := ""
	if len(unmerged) > len(sample) {
		more = fmt.Sprintf(" (+%d more)", len(unmerged)-len(sample))
	}
	detail := fmt.Sprintf(
		"%d file(s) in U-state at %s%s:\n       %s\n       Run `ox doctor --fix` to abort the stuck operation and clear the wedge.",
		len(unmerged), ledgerPath, more, strings.Join(sample, "\n       "),
	)
	// CriticalCheck — this silently blocks every future commit (push-summary,
	// session uploads, doctor auto-commit). It must be loud.
	r := CriticalCheck(name, fmt.Sprintf("%d unresolved conflict(s)", len(unmerged)), detail)
	r.slug = CheckSlugLedgerUnmergedPaths
	r.fixLevel = FixLevelAuto
	return r
}

// unmergedPath represents a single `git status --porcelain` entry whose
// XY pair indicates an unmerged path (per git-status(1)).
type unmergedPath struct {
	Code string // e.g. "UU", "AA", "DD"
	Path string
}

// isUnmergedCode reports whether the XY pair from `git status --porcelain`
// indicates an unmerged path. Per git-status(1):
//
//	DD    unmerged, both deleted
//	AU    unmerged, added by us
//	UD    unmerged, deleted by them
//	UA    unmerged, added by them
//	DU    unmerged, deleted by us
//	AA    unmerged, both added
//	UU    unmerged, both modified
//
// Any other XY combination (e.g. " M", "M ", "??", "A ") is NOT unmerged.
func isUnmergedCode(x, y byte) bool {
	switch string([]byte{x, y}) {
	case "DD", "AU", "UD", "UA", "DU", "AA", "UU":
		return true
	}
	return false
}

// parseUnmergedPaths scans `git status --porcelain=v1` output and returns
// the subset of entries that are in U-state. Lines that don't fit the
// porcelain shape are silently skipped — they would also be invisible to
// `git commit` so callers can't act on them anyway.
func parseUnmergedPaths(porcelain string) []unmergedPath {
	if porcelain == "" {
		return nil
	}
	var out []unmergedPath
	for _, raw := range strings.Split(porcelain, "\n") {
		if len(raw) < 4 {
			// "XY <space> <path>" — minimum 4 bytes
			continue
		}
		x, y := raw[0], raw[1]
		if !isUnmergedCode(x, y) {
			continue
		}
		// raw[2] is always a space; the path begins at raw[3].
		// Rename entries (`R  old -> new`) don't appear for unmerged
		// codes per the porcelain spec, so we don't need to split on " -> ".
		path := raw[3:]
		out = append(out, unmergedPath{Code: string([]byte{x, y}), Path: path})
	}
	return out
}

// fixLedgerUnmergedPaths attempts to clear an unmerged-path wedge by aborting
// the in-progress operation that created it. Aborts are intentionally chosen
// over `git reset` / `checkout --theirs` because they're reversible — they
// only undo the operation in flight, never user-authored commits.
//
// Without an in-progress operation, only agreeing autostash metadata is
// repaired automatically. Other conflicts are surfaced for manual resolution.
func fixLedgerUnmergedPaths(ledgerPath string, unmerged []unmergedPath) checkResult {
	const name = "Ledger unmerged paths"

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var result checkResult
	lockErr := gitutil.WithRepoLock(ctx, ledgerPath, func() error {
		// Re-detect under the clone lock so doctor never aborts an operation
		// that replaced the one observed by the initial read-only check.
		op, hint := detectInProgressGitOp(ledgerPath)
		if op == "" {
			resolved, resolveErr := gitutil.ResolveAutostashConflicts(ctx, ledgerPath, ledger.AutoResolvePrefixes, nil)
			if resolveErr == nil {
				if resolved {
					result = PassedCheck(name, "resolved agreeing session metadata from autostash")
				} else {
					result = PassedCheck(name, "conflicts already resolved")
				}
				return nil
			}
			sample := unmerged[0].Path
			if len(unmerged) > 1 {
				sample = fmt.Sprintf("%s (+%d more)", sample, len(unmerged)-1)
			}
			prefix := ""
			if hint != "" {
				prefix = fmt.Sprintf("could not inspect .git for in-progress operation (%s).\n       ", hint)
			}
			prefix += fmt.Sprintf("Automatic recovery could not resolve the conflict: %s.\n       ", resolveErr)
			detail := prefix + fmt.Sprintf(
				"%d unmerged file(s) but no merge/rebase/cherry-pick in progress (%s).\n       "+
					"This can happen when restoring an autostash or after manual edits. Resolve by hand:\n       "+
					"  cd %s\n       "+
					"  git status                       # inspect the conflict\n       "+
					"  git checkout --ours <file>       # or --theirs, depending on intent\n       "+
					"  git reset HEAD <file>            # if you want to discard the staged conflict",
				len(unmerged), sample, ledgerPath,
			)
			result = FailedCheck(name, "manual resolution required", detail)
			result.slug = CheckSlugLedgerUnmergedPaths
			return nil
		}

		var rescueRef string
		var abortErr error
		if op == "rebase" {
			if age, ok := gitutil.RebaseAge(ledgerPath); ok && age < gitutil.StaleRebaseThreshold {
				result = WarningCheck(name, "fresh rebase left in progress", "The rebase may still be active; retry `ox doctor --fix` after five minutes if it remains stuck.")
				result.slug = CheckSlugLedgerUnmergedPaths
				return nil
			}
			rescueRef, abortErr = gitutil.RescueIfNeededThenAbort(ctx, ledgerPath, "doctor --fix unmerged-paths wedge", slog.Default())
		} else {
			abortErr = gitutil.AuditAndAbort(ctx, ledgerPath, gitutil.AuditableOp(op), "doctor --fix unmerged-paths wedge", slog.Default())
		}
		if abortErr != nil {
			result = FailedCheck(name,
				fmt.Sprintf("git %s --abort failed", op),
				fmt.Sprintf("error: %s\n       %s\n       rescue ref: %s", abortErr, hint, rescueRef))
			return nil
		}

		slog.Info("ledger unmerged-paths wedge cleared", "op", op, "ledger", ledgerPath, "files", len(unmerged), "rescue_ref", rescueRef)
		result = PassedCheck(name, fmt.Sprintf("aborted stuck %s (%d file(s) cleared, rescue ref %q)", op, len(unmerged), rescueRef))
		return nil
	})
	if lockErr == nil {
		return result
	}
	if gitutil.IsRepoLockBusy(lockErr) {
		result = WarningCheck(name, "ledger busy, recovery deferred", "Another ox operation is using the ledger; retry `ox doctor --fix` shortly.")
		result.slug = CheckSlugLedgerUnmergedPaths
		return result
	}
	result = FailedCheck(name, "could not acquire ledger lock", lockErr.Error())
	result.slug = CheckSlugLedgerUnmergedPaths
	return result
}

// detectInProgressGitOp inspects the ledger's .git directory for markers
// of an in-progress merge / rebase / cherry-pick and returns the
// corresponding `git <op> --abort` operation name. Returns "" if no
// marker is present.
//
// The second return value is a human-readable hint used when the abort
// itself fails, to help a human follow up by hand.
func detectInProgressGitOp(ledgerPath string) (op, hint string) {
	gitDir := filepath.Join(ledgerPath, ".git")
	// .git may be a file (gitlink) in worktree-style layouts; we don't
	// support that for ledgers today, so a missing dir means "no op."
	// Distinguish "doesn't exist" (clean no-op) from permission/IO failures
	// (caller surfaces hint so a human can investigate) so we don't silently
	// downgrade an inspection error to "nothing to do."
	if _, err := os.Stat(gitDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", ""
		}
		return "", fmt.Sprintf("stat .git: %v", err)
	}

	// rebase-merge / rebase-apply are state directories. They exist for
	// the duration of an interactive or non-interactive rebase respectively.
	if _, err := os.Stat(filepath.Join(gitDir, "rebase-merge")); err == nil {
		return "rebase", "rebase state dir present: .git/rebase-merge/"
	}
	if _, err := os.Stat(filepath.Join(gitDir, "rebase-apply")); err == nil {
		return "rebase", "rebase state dir present: .git/rebase-apply/"
	}

	// MERGE_HEAD / CHERRY_PICK_HEAD / REVERT_HEAD are single-file markers
	// written by git when those operations begin and removed when they
	// complete (or are aborted).
	if _, err := os.Stat(filepath.Join(gitDir, "CHERRY_PICK_HEAD")); err == nil {
		return "cherry-pick", "CHERRY_PICK_HEAD present"
	}
	if _, err := os.Stat(filepath.Join(gitDir, "MERGE_HEAD")); err == nil {
		return "merge", "MERGE_HEAD present"
	}
	// REVERT_HEAD doesn't typically produce U-state conflicts ox cares
	// about, but we include it for completeness — `git revert --abort`
	// is the documented escape hatch.
	if _, err := os.Stat(filepath.Join(gitDir, "REVERT_HEAD")); err == nil {
		return "revert", "REVERT_HEAD present"
	}
	return "", ""
}

// checkLedgerStuckOperation detects an in-progress merge / rebase / cherry-pick
// that has left NO unresolved conflicts — the blind spot checkLedgerUnmergedPaths
// (gated on U-state files) misses. The worst case is a structurally-incomplete
// "zombie" rebase-merge directory (only an autostash entry, no head-name /
// orig-head) left by a process killed mid-rebase: git thinks a rebase is in
// progress, `git rebase --abort` cannot clear it (nothing to reset to), and
// every ledger pull fails with "already a rebase-merge directory" — the exact
// production wedge in bd ox-j3cl.
//
// With fix=true, a rebase first rescues any otherwise-unreachable commits, then
// clears via abort (or `--quit` for an attached zombie dir); a
// merge/cherry-pick/revert clears via the audited abort.
// A fresh rebase (younger than StaleRebaseThreshold) is left alone — it's almost
// always a live daemon pull --rebase or a human mid-operation.
func checkLedgerStuckOperation(fix bool) checkResult {
	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck("Ledger stuck operation", "no ledger found", "")
	}
	return checkLedgerStuckOperationAt(ledgerPath, fix)
}

// checkLedgerStuckOperationAt is the path-explicit core shared by the current
// project's doctor row and the endpoint-wide Ledger fleet check.
func checkLedgerStuckOperationAt(ledgerPath string, fix bool) checkResult {
	const name = "Ledger stuck operation"

	if !isGitRepo(ledgerPath) {
		return SkippedCheck(name, "ledger not a git repo", "")
	}

	op, hint := detectInProgressGitOp(ledgerPath)
	if op == "" {
		return PassedCheck(name, "no operation in progress")
	}

	// A fresh rebase is likely in flight (daemon pull --rebase or a human) —
	// leave it alone. Only a stale one is a wedge. Non-rebase markers
	// (MERGE_HEAD, CHERRY_PICK_HEAD) never appear during normal ox operation on
	// the ledger, so treat their presence as a wedge regardless of age.
	if op == "rebase" {
		if age, ok := gitutil.RebaseAge(ledgerPath); ok && age < gitutil.StaleRebaseThreshold {
			return PassedCheck(name, fmt.Sprintf("rebase in progress (%s, fresh)", age.Round(time.Second)))
		}
	}

	if !fix {
		return stuckOperationFailure(name, ledgerPath, op, hint)
	}
	return fixLedgerStuckOperation(ledgerPath, op, hint)
}

// stuckOperationFailure constructs the P0 surfaced when a stuck operation with
// no unresolved conflicts is blocking ledger sync. Extracted so the message
// shape is unit-testable without standing up a real git repo (mirrors
// unmergedPathsFailure).
func stuckOperationFailure(name, ledgerPath, op, hint string) checkResult {
	detail := fmt.Sprintf(
		"a %s is in progress at %s with no unresolved conflicts (%s).\n       "+
			"This wedge blocks every ledger pull. Run `ox doctor --fix` to clear it.",
		op, ledgerPath, hint,
	)
	// CriticalCheck — a stuck operation silently blocks all ledger sync (pull)
	// and every future commit; it must be loud.
	r := CriticalCheck(name, fmt.Sprintf("stuck %s blocking ledger sync", op), detail)
	r.slug = CheckSlugLedgerStuckOperation
	r.fixLevel = FixLevelAuto
	return r
}

// fixLedgerStuckOperation clears a stuck operation. A rebase goes through
// gitutil.RescueIfNeededThenAbort so unique commits are anchored before a
// reversible `git rebase --abort` can move HEAD. Attached zombie state may
// escalate to `git rebase --quit`; detached zombie state remains surfaced for
// human review. Other operation types clear via the audited abort.
func fixLedgerStuckOperation(ledgerPath, _, _ string) checkResult {
	const name = "Ledger stuck operation"

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var result checkResult
	lockErr := gitutil.WithRepoLock(ctx, ledgerPath, func() error {
		op, hint := detectInProgressGitOp(ledgerPath)
		if op == "" {
			result = PassedCheck(name, "operation already cleared")
			return nil
		}
		if op == "rebase" {
			if age, ok := gitutil.RebaseAge(ledgerPath); ok && age < gitutil.StaleRebaseThreshold {
				result = PassedCheck(name, fmt.Sprintf("rebase in progress (%s, fresh)", age.Round(time.Second)))
				return nil
			}
		}

		var rescueRef string
		var clearErr error
		if op == "rebase" {
			rescueRef, clearErr = gitutil.RescueIfNeededThenAbort(ctx, ledgerPath, "doctor --fix stuck rebase", slog.Default())
		} else {
			clearErr = gitutil.AuditAndAbort(ctx, ledgerPath, gitutil.AuditableOp(op), "doctor --fix stuck "+op, slog.Default())
		}
		if clearErr != nil {
			result = FailedCheck(name,
				fmt.Sprintf("could not clear stuck %s", op),
				fmt.Sprintf("error: %s\n       %s\n       rescue ref: %s", clearErr, hint, rescueRef))
			result.slug = CheckSlugLedgerStuckOperation
			return nil
		}

		slog.Info("ledger stuck-operation wedge cleared", "op", op, "ledger", ledgerPath, "rescue_ref", rescueRef)
		result = PassedCheck(name, fmt.Sprintf("cleared stuck %s (rescue ref %q)", op, rescueRef))
		return nil
	})
	if lockErr == nil {
		return result
	}
	if gitutil.IsRepoLockBusy(lockErr) {
		result = WarningCheck(name, "ledger busy, recovery deferred", "Another ox operation is using the ledger; retry `ox doctor --fix` shortly.")
		result.slug = CheckSlugLedgerStuckOperation
		return result
	}
	result = FailedCheck(name, "could not acquire ledger lock", lockErr.Error())
	result.slug = CheckSlugLedgerStuckOperation
	return result
}

// checkLedgerCleanWorkdir checks for uncommitted changes in the ledger repository
// outside data/plans/ (allButPlansPathspec).
// Reports if there are staged, unstaged, or untracked files.
// With fix=true, auto-commits them. The ledger is fully ox-managed.
//
// Unmerged paths (U-state from a stuck merge/rebase/cherry-pick) are
// intentionally skipped here — they're surfaced separately by
// checkLedgerUnmergedPaths, which runs first. Folding them into the
// "modified" counter (as this function used to) let a 6-day-old wedge
// hide behind a benign "3 modified" line.
func checkLedgerCleanWorkdir(fix bool) checkResult {
	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck("Ledger clean workdir", "no ledger found", "")
	}

	if !isGitRepo(ledgerPath) {
		return SkippedCheck("Ledger clean workdir", "ledger not a git repo", "")
	}

	// skip if a rebase is in progress — committing during a broken rebase
	// sweeps conflict debris into a generic commit, making things worse
	if gitutil.IsRebaseInProgress(ledgerPath) {
		return SkippedCheck("Ledger clean workdir", "rebase in progress",
			"Resolve or abort the rebase first: git -C <ledger> rebase --abort")
	}

	// check for any uncommitted changes but those of withheld sessions
	statusCmd := exec.Command("git", append([]string{"-C", ledgerPath, "status", "--porcelain", "-z", "--untracked-files=all", "--"}, allButPlansPathspec...)...)
	output, err := statusCmd.Output()
	if err != nil {
		return SkippedCheck("Ledger clean workdir", "status check failed", "")
	}

	// count different types of changes
	entries := parsePorcelainZ(output)
	staged := 0
	unstaged := 0
	untracked := 0
	var withheldDirty []string

	for _, entry := range entries {
		indexStatus := entry.indexStatus
		workTreeStatus := entry.workTreeStatus

		// Skip unmerged entries — they're counted by checkLedgerUnmergedPaths.
		// Without this guard the wedge gets double-counted as "N modified"
		// and the more actionable unmerged-paths failure gets buried.
		if isUnmergedCode(indexStatus, workTreeStatus) {
			continue
		}

		if sessionName, ok := ledgerSessionName(entry.path); ok && isSessionWithheld(ledgerPath, sessionName) {
			withheldDirty = append(withheldDirty, sessionName)
			continue
		}

		if indexStatus == '?' && workTreeStatus == '?' {
			untracked++
		} else {
			if indexStatus != ' ' && indexStatus != '?' {
				staged++
			}
			if workTreeStatus != ' ' && workTreeStatus != '?' {
				unstaged++
			}
		}
	}
	slices.Sort(withheldDirty)
	withheldDirty = slices.Compact(withheldDirty)

	// build status message
	var parts []string
	if staged > 0 {
		parts = append(parts, fmt.Sprintf("%d staged", staged))
	}
	if unstaged > 0 {
		parts = append(parts, fmt.Sprintf("%d modified", unstaged))
	}
	if untracked > 0 {
		parts = append(parts, fmt.Sprintf("%d untracked", untracked))
	}

	msg := strings.Join(parts, ", ")
	total := staged + unstaged + untracked

	if total > 0 {
		if fix {
			return fixLedgerDirtyWorkdir(ledgerPath, total)
		}
		return WarningCheck("Ledger clean workdir", msg,
			"Run `ox doctor --fix` to commit and sync ledger changes")
	}
	if len(withheldDirty) > 0 {
		return withheldSessionsWarning("Ledger clean workdir", "", withheldDirty)
	}

	// plan changes are reported by Ledger plan retries, Ledger plan saves and
	// Ledger plan edits
	return PassedCheck("Ledger clean workdir", "clean")
}

type porcelainEntry struct {
	indexStatus    byte
	workTreeStatus byte
	path           string
}

// parsePorcelainZ parses `git status --porcelain -z` output into entries,
// consuming the extra NUL-terminated source path on renames and copies.
func parsePorcelainZ(data []byte) []porcelainEntry {
	var out []porcelainEntry
	for len(data) > 0 {
		end := bytes.IndexByte(data, 0)
		var rec []byte
		if end < 0 {
			rec = data
			data = nil
		} else {
			rec = data[:end]
			data = data[end+1:]
		}
		if len(rec) < 4 {
			continue
		}
		x, y := rec[0], rec[1]
		path := string(rec[3:])
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if next := bytes.IndexByte(data, 0); next >= 0 {
				data = data[next+1:]
			} else {
				data = nil
			}
		}
		out = append(out, porcelainEntry{indexStatus: x, workTreeStatus: y, path: path})
	}
	return out
}

// ledgerSessionName extracts <name> from "sessions/<name>" or "sessions/<name>/...".
func ledgerSessionName(path string) (string, bool) {
	cleaned := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(path)), "/")
	rest, ok := strings.CutPrefix(cleaned, "sessions/")
	if !ok || rest == "" {
		return "", false
	}
	name, _, _ := strings.Cut(rest, "/")
	if name == "" || name == "." || name == ".." {
		return "", false
	}
	return name, true
}

// sessionWithheldReason reports why sessionName must not be published by
// automatic doctor commits, or "" when it is eligible. It reads only local
// cache markers (never the git-tracked sessions/ tree).
func sessionWithheldReason(ledgerPath, sessionName string) string {
	if session.IsHeldInLedger(ledgerPath, sessionName) {
		return "held on this machine (run `ox session upload " + sessionName + "` to publish)"
	}
	if agentwork.IsPublicationRefusedInLedger(ledgerPath, sessionName) {
		return "publication refused by secret guard (remove the secret, then run `ox session upload " + sessionName + "` or delete the session)"
	}
	return ""
}

func isSessionWithheld(ledgerPath, sessionName string) bool {
	return sessionWithheldReason(ledgerPath, sessionName) != ""
}

func doctorUnitPolicy(_ context.Context, repoPath, unit string) string {
	name, ok := ledgerSessionName(unit)
	if !ok {
		return ""
	}
	return sessionWithheldReason(repoPath, name)
}

func withheldSessionsWarning(check, committed string, names []string) checkResult {
	msg := fmt.Sprintf("left out %d session(s) withheld from publication", len(names))
	if committed != "" {
		msg = committed + "; " + msg
	}
	detail := "Publication refused or held on this machine: " + strings.Join(names, ", ") +
		"\n       Run `ox agent doctor` to see why, then remove the secret, `ox session upload <name>`, or delete the session"
	return WarningCheck(check, msg, detail)
}

// extraWithheld returns names in withheld that are not already reported in report.Held.
func extraWithheld(report *gitutil.LedgerCommitReport, withheld []string) []string {
	if len(withheld) == 0 {
		return nil
	}
	inReport := make(map[string]bool, len(report.Held))
	for _, h := range report.Held {
		if name, ok := ledgerSessionName(h.Unit); ok {
			inReport[name] = true
		}
	}
	var extra []string
	for _, name := range withheld {
		if !inReport[name] {
			extra = append(extra, name)
		}
	}
	return extra
}

// ledgerDirtyWorkdirPaths lists non-withheld dirty paths to stage alongside
// any withheld session names that have uncommitted files in the workdir.
func ledgerDirtyWorkdirPaths(ledgerPath string) (stagePaths []string, withheldNames []string, err error) {
	statusCmd := exec.Command("git", append([]string{"-C", ledgerPath, "status", "--porcelain", "-z", "--untracked-files=all", "--"}, allButPlansPathspec...)...)
	output, err := statusCmd.Output()
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range parsePorcelainZ(output) {
		if isUnmergedCode(entry.indexStatus, entry.workTreeStatus) {
			continue
		}
		if name, ok := ledgerSessionName(entry.path); ok && isSessionWithheld(ledgerPath, name) {
			withheldNames = append(withheldNames, name)
			continue
		}
		if entry.workTreeStatus != ' ' {
			stagePaths = append(stagePaths, entry.path)
		}
	}
	slices.Sort(withheldNames)
	withheldNames = slices.Compact(withheldNames)
	return stagePaths, withheldNames, nil
}

// fixLedgerDirtyWorkdir stages and commits all changes in the ledger outside
// data/plans/ (allButPlansPathspec) but those of withheld sessions.
func fixLedgerDirtyWorkdir(ledgerPath string, fileCount int) checkResult {
	// Re-check for unmerged (U-state) paths immediately before staging.
	// checkLedgerCleanWorkdir deliberately excludes U-state entries from the
	// dirty count that triggers this fix — a lone conflict is
	// checkLedgerUnmergedPaths's job, not this one's. But that exclusion is
	// COUNTING logic only; it does not reach the `git add -A` below. `-A`
	// stages every changed path unconditionally, including any conflicted
	// one sitting alongside genuinely dirty files that DID trigger this fix.
	// git has no concept of "refuse to stage a conflict" — `git add` on a
	// conflicted path takes its current working-tree content, markers
	// included, and marks it resolved. The commit that follows would then
	// bake those markers permanently into the ledger. This is the exact
	// mechanism behind #749: a `git stash pop` conflict (from the daemon's
	// `pull --rebase --autostash`) leaves UU files with no MERGE_HEAD/
	// rebase-merge marker — autostash pop isn't a resumable operation, so
	// detectInProgressGitOp can't see it either. They just sit there until
	// an unrelated dirty file triggers this auto-commit and sweeps them in.
	// Refuse instead of guessing at a resolution.
	statusCmd := exec.Command("git", "-C", ledgerPath, "status", "--porcelain=v1")
	if statusOut, statusErr := statusCmd.Output(); statusErr == nil {
		if unmerged := parseUnmergedPaths(string(statusOut)); len(unmerged) > 0 {
			sample := unmerged[0].Path
			if len(unmerged) > 1 {
				sample = fmt.Sprintf("%s (+%d more)", sample, len(unmerged)-1)
			}
			return FailedCheck("Ledger clean workdir",
				"unresolved conflicts present, refusing to auto-commit",
				fmt.Sprintf("%d unmerged file(s) at %s, e.g. %s.\n       "+
					"Auto-committing over them would bake the conflict markers into "+
					"the ledger permanently, so this is refused instead. A stash-pop "+
					"conflict like this one has no in-progress merge/rebase to abort, "+
					"so it needs manual resolution:\n       "+
					"  cd %s\n       "+
					"  git status                       # inspect the conflict\n       "+
					"  git checkout --ours <file>       # or --theirs — only if that side HAS the file\n       "+
					"  git rm <file>                    # instead, if the side you want deleted it\n       "+
					"  git add <file> && git commit",
					len(unmerged), ledgerPath, sample, ledgerPath))
		}
	}

	// ensure .gitignore exists and untrack any cache files BEFORE staging.
	// without this, git add -A will commit local-only files like sync-state.json.
	gitserver.EnsureGitignoreBeforeCommit(ledgerPath)

	// Persist commit.gpgsign=false into the ledger's local config so every
	// FUTURE CLI/daemon commit succeeds too. A ledger that inherited the
	// user's SSH/GPG signing config commits non-interactively and dies on the
	// passphrase prompt; this is the root cause of a wedged, non-syncing
	// ledger. The commit below routes through gitutil.RunGit (which forces the
	// flag inline regardless), so a persistence failure doesn't block THIS
	// recovery — but we surface it so `ox doctor --fix` doesn't report a clean
	// repair while the durable fix silently didn't land.
	_, signErr := gitserver.DisableCommitSigning(ledgerPath)

	// stage all changes but plans and withheld sessions via stdin pathspec (no ARG_MAX limit)
	// --sparse: ledger repos use sparse-checkout
	stagePaths, withheldUnstaged, err := ledgerDirtyWorkdirPaths(ledgerPath)
	if err != nil {
		return FailedCheck("Ledger clean workdir",
			"staging failed",
			fmt.Sprintf("git status error: %v", err))
	}
	if len(stagePaths) > 0 {
		var stdin bytes.Buffer
		for _, p := range stagePaths {
			stdin.WriteString(p)
			stdin.WriteByte(0)
		}
		addCmd := exec.Command("git", "-C", ledgerPath, "--literal-pathspecs", "add", "--sparse", "-A", "--pathspec-from-file=-", "--pathspec-file-nul")
		addCmd.Stdin = &stdin
		if output, err := addCmd.CombinedOutput(); err != nil {
			return FailedCheck("Ledger clean workdir",
				"staging failed",
				fmt.Sprintf("git add error: %s", strings.TrimSpace(string(output))))
		}
	}

	// `add -A` swept in any hydrated session content; swap it back to its LFS pointer or
	// unstage it, so the commit below cannot publish raw bytes where pointers belong (#1174).
	// Skip withheld sessions so pointer restoration cannot mutate their cache dir and lift a refusal (#1864).
	if _, err := newSessionStageGuard(ledgerPath, filepath.Join(ledgerPath, "sessions")).
		withholdFunc(func(sessionName string) bool { return isSessionWithheld(ledgerPath, sessionName) }).
		guardIndex(context.Background()); err != nil {
		return FailedCheck("Ledger clean workdir", "session pointer guard failed", err.Error())
	}

	// The pre-add U-state check above only catches a LIVE conflict — one
	// `git add -A` hasn't touched yet. But `git add` on a conflicted path
	// doesn't just stage it, it resolves the U-state (git now considers it
	// "modified", not "unmerged"), while the staged content is still the
	// literal markers. A file that was already staged-with-markers before
	// this function ran (never U-state at all — e.g. plain-modified, or
	// unrelated leftover content from an interrupted prior operation) is
	// invisible to the pre-add check for the same reason. firstUnstageableFileInIndex
	// (session_upload.go) covers exactly this by reading the actual staged
	// blobs post-add, the same guard the session-stop commit paths use —
	// parity here closes the gap instead of leaving doctor's auto-commit
	// weaker than the routine commit path it's meant to be backing up.
	if conflicted, err := firstUnstageableFileInIndexExcluding(ledgerPath, func(rel string) bool {
		name, ok := ledgerSessionName(rel)
		return ok && isSessionWithheld(ledgerPath, name)
	}); err != nil {
		return FailedCheck("Ledger clean workdir",
			"unable to verify staged content is conflict-free",
			fmt.Sprintf("checking staged blobs: %s", err))
	} else if conflicted != "" {
		return FailedCheck("Ledger clean workdir",
			"unresolved conflict staged, refusing to auto-commit",
			fmt.Sprintf("%s still carries unresolved conflict markers even though `git add` "+
				"accepted it. This is not a live git conflict — `git add` already resolved "+
				"whatever U-state existed, so there's no --ours/--theirs to choose between "+
				"anymore (running it here silently does nothing and re-commits the same "+
				"broken content). It's literal marker text baked into the staged file. "+
				"Resolve it manually:\n       cd %s\n       git show :./%s   # inspect the staged content\n       "+
				"# edit %s by hand to remove the markers, or `git checkout HEAD -- %s` to discard the local change\n       "+
				"git add %s && git commit",
				conflicted, ledgerPath, conflicted, conflicted, conflicted, conflicted))
	}

	// Commit the validated index as an immutable tree snapshot so a concurrent
	// daemon autostash-pop can't stage an unchecked blob between the pre-check
	// above and the commit (PR #811 validation↔commit TOCTOU). It carries the same
	// managed-git hardening (gpgsign off, non-interactive, cmd.Dir), runs its own
	// snapshot scan, and refuses mid-rebase. It leaves data/plans/ out, so a plan
	// file that was already staged stays staged.
	//
	// One unit that cannot be committed (a session refused or held on this
	// machine, a guard-refused file, or an LFS pointer whose object is not known
	// to be uploaded) is held back and named below; it never blocks the rest, and
	// ox never makes a commit the remote would refuse.
	report, err := commitDoctorLedger(context.Background(), ledgerPath,
		"ox doctor: auto-commit ledger changes", allButPlansPathspec...)
	if err != nil {
		return FailedCheck("Ledger clean workdir",
			"commit failed",
			fmt.Sprintf("git commit error: %s", strings.TrimSpace(err.Error())))
	}
	if len(report.Held) > 0 {
		msg := heldSummary(report)
		detail := heldDetail(report, ledgerPath)
		if extra := extraWithheld(report, withheldUnstaged); len(extra) > 0 {
			r := withheldSessionsWarning("Ledger clean workdir", "", extra)
			msg += "; " + r.message
			detail += "\n       " + r.detail
		}
		if signErr != nil {
			detail += fmt.Sprintf("\n       persist signing config: %v — rerun `ox doctor --fix` or set it manually: git -C %s config --local commit.gpgsign false", signErr, ledgerPath)
		}
		return WarningCheck("Ledger clean workdir", msg, detail)
	}
	committed := report.Committed
	if !committed {
		if len(withheldUnstaged) > 0 {
			return withheldSessionsWarning("Ledger clean workdir", "", withheldUnstaged)
		}
		// nothing to commit (race with session auto-stage) is fine.
		return PassedCheck("Ledger clean workdir", "clean (already committed)")
	}

	// Commit landed, but flag a partial repair: the inline override saved this
	// commit while the persisted local config didn't take, so future non-ox
	// commits in this ledger could still wedge.
	if signErr != nil {
		msg := fmt.Sprintf("committed %d file(s), but could not persist commit.gpgsign=false", fileCount)
		detail := fmt.Sprintf("persist signing config: %v — rerun `ox doctor --fix` or set it manually: git -C %s config --local commit.gpgsign false", signErr, ledgerPath)
		if len(withheldUnstaged) > 0 {
			r := withheldSessionsWarning("Ledger clean workdir", "", withheldUnstaged)
			msg += "; " + r.message
			detail += "\n       " + r.detail
		}
		return WarningCheck("Ledger clean workdir", msg, detail)
	}

	if len(withheldUnstaged) > 0 {
		return withheldSessionsWarning("Ledger clean workdir", fmt.Sprintf("committed %d file(s)", fileCount), withheldUnstaged)
	}
	return PassedCheck("Ledger clean workdir",
		fmt.Sprintf("committed %d file(s)", fileCount))
}

// ledgerPointerVerifier is how the automatic commit proves an LFS pointer's
// object is uploaded; a variable so tests can supply a deterministic proof.
var ledgerPointerVerifier = func() gitutil.PointerVerifier {
	return lfs.NewPushableVerifier(endpoint.GetForProject(findGitRoot()))
}

// commitDoctorLedger is the one commit every doctor repair uses for what it
// staged. A unit one repair holds stays staged, so any later repair in the same
// run that committed the index through the strict path would publish it; every
// repair holding through the same check (including refused/held sessions) is
// what keeps it out of history.
func commitDoctorLedger(ctx context.Context, ledgerPath, message string, pathspecs ...string) (*gitutil.LedgerCommitReport, error) {
	report, err := gitutil.CommitLedgerSnapshotHoldingWithPolicy(ctx, ledgerPath, message, ledgerPointerVerifier(), doctorUnitPolicy, pathspecs...)
	if err == nil {
		slog.Info("doctor.ledger_commit", "message", message, "offered", report.Offered, "committed", report.Included, "held", len(report.Held), "created_commit", report.Committed)
	}
	return report, err
}

// heldWarning reports a repair that did its job while units stayed held.
func heldWarning(name, done string, report *gitutil.LedgerCommitReport, ledgerPath string) checkResult {
	return WarningCheck(name, done+"; "+heldSummary(report), heldDetail(report, ledgerPath))
}

func heldSummary(report *gitutil.LedgerCommitReport) string {
	return fmt.Sprintf("committed %d of %d unit(s); %d held back (not committed): %s",
		report.Included, report.Offered, len(report.Held), heldNames(report))
}

func heldNames(report *gitutil.LedgerCommitReport) string {
	names := make([]string, 0, len(report.Held))
	for _, held := range report.Held {
		names = append(names, held.Unit)
	}
	return strings.Join(names, ", ")
}

func heldDetail(report *gitutil.LedgerCommitReport, ledgerPath string) string {
	var b strings.Builder
	for _, held := range report.Held {
		fmt.Fprintf(&b, "%s (%d file(s)): %s\n       ", held.Unit, held.Files, held.Reason)
	}
	fmt.Fprintf(&b, "held units stay staged in %s; the rest of the ledger was committed and can push.\n       "+
		"Fix the file each names by hand and `git add` it (or let a pending upload finish), then rerun `ox doctor --fix`", ledgerPath)
	return b.String()
}

// checkLedgerCacheTracked detects .sageox/cache/ files that are tracked by git in the ledger.
// Cache files are local-only machine state (e.g., sync-state.json) and must never be committed.
// This can happen when commits occurred before .sageox/.gitignore was in place.
// With fix=true, untracks them via `git rm --cached` (preserves local files).
func checkLedgerCacheTracked(fix bool) checkResult {
	const name = "Ledger cache files untracked"

	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck(name, "no ledger found", "")
	}

	if !isGitRepo(ledgerPath) {
		return SkippedCheck(name, "ledger not a git repo", "")
	}

	if !gitserver.CacheFilesTracked(ledgerPath) {
		return PassedCheck(name, "no cache files tracked")
	}

	if !fix {
		return WarningCheck(name,
			"local-only cache files are tracked in ledger git history",
			"run `ox doctor --fix` to untrack (local files preserved)")
	}

	// untrack cache files and ensure gitignore is in place
	gitserver.EnsureGitignoreBeforeCommit(ledgerPath)

	// commit the untracking, and never a plan file someone already staged
	report, err := commitDoctorLedger(context.Background(), ledgerPath, "chore: untrack local-only cache files", allButPlansPathspec...)
	if err != nil {
		return FailedCheck(name, "commit failed after untracking",
			fmt.Sprintf("git commit error: %s", strings.TrimSpace(err.Error())))
	}
	if len(report.Held) > 0 {
		return heldWarning(name, "untracked cache files from ledger", report, ledgerPath)
	}

	return PassedCheck(name, "untracked cache files from ledger")
}

// checkLedgerRejTracked detects *.rej patch-reject artifacts tracked in the
// ledger. These come from `git apply --reject` during blue-green GC carry and
// are junk conflict markers, never real ledger content. With fix=true it adds
// the *.rej ignore, untracks them (git rm --cached, local files preserved),
// removes the working-tree copies, and commits.
func checkLedgerRejTracked(fix bool) checkResult {
	const name = "Ledger .rej files untracked"

	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck(name, "no ledger found", "")
	}
	if !isGitRepo(ledgerPath) {
		return SkippedCheck(name, "ledger not a git repo", "")
	}

	tracked, err := rejFilesTrackedOrCommitted(ledgerPath)
	if err != nil {
		return FailedCheck(name, ".rej detection failed",
			fmt.Sprintf("could not check tracked .rej files: %v", err))
	}
	if !tracked {
		return PassedCheck(name, "no .rej files tracked")
	}

	if !fix {
		return WarningCheck(name,
			".rej patch-reject artifacts are tracked in ledger git history",
			"run `ox doctor --fix` to untrack and ignore them (local files preserved)")
	}

	// EnsureGitignoreBeforeCommit now adds the *.rej ignore and untracks any
	// tracked .rej (git rm --cached). Run it, then delete working-tree copies so
	// they don't linger as ignored-but-present clutter, then commit the removal.
	gitserver.EnsureGitignoreBeforeCommit(ledgerPath)

	// delete the working-tree .rej copies so they don't linger as ignored
	// clutter (the index removal alone leaves the files on disk).
	_ = filepath.WalkDir(ledgerPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		// regular files only (skip symlinks); ledger tree is ox-managed.
		if strings.HasSuffix(d.Name(), ".rej") && d.Type().IsRegular() {
			_ = os.Remove(path) //nolint:gosec // G122: ox-managed ledger tree, symlinks skipped above
		}
		return nil
	})

	// stage only .gitignore (EnsureGitignoreBeforeCommit already ran git rm --cached *.rej);
	// never sweep unrelated or withheld session files into the index
	if _, statErr := os.Stat(filepath.Join(ledgerPath, ".gitignore")); statErr == nil {
		addCmd := exec.Command("git", "-C", ledgerPath, "add", "--sparse", "--", ".gitignore")
		if out, err := addCmd.CombinedOutput(); err != nil {
			return FailedCheck(name, "staging failed",
				fmt.Sprintf("git add error: %s", strings.TrimSpace(string(out))))
		}
	}

	// commit only the untrack and its ignore rule: a .rej inside a session whose
	// other staged changes are held must still leave history, and pathspecs
	// restrict this commit strictly to conflict-artifact removals and .gitignore.
	report, err := gitutil.CommitLedgerSnapshotHolding(context.Background(), ledgerPath, "chore: untrack and ignore .rej patch-reject artifacts", ledgerPointerVerifier(), "*.rej", ".gitignore")
	if err != nil {
		return FailedCheck(name, "commit failed after untracking",
			fmt.Sprintf("git commit error: %s", strings.TrimSpace(err.Error())))
	}

	// re-verify before claiming success: EnsureGitignoreBeforeCommit, the
	// deletion walk, and the commit all tolerate individual failures, so a
	// tracked .rej could survive every step. Without this guard `ox doctor
	// --fix` would report a clean repair while the artifacts remain in history.
	stillTracked, err := rejFilesTrackedOrCommitted(ledgerPath)
	if err != nil {
		return FailedCheck(name, ".rej verification failed",
			fmt.Sprintf("could not re-check tracked .rej files after commit: %v", err))
	}
	if stillTracked {
		return FailedCheck(name, "fix incomplete",
			".rej files are still tracked after untrack and commit")
	}
	if len(report.Held) > 0 {
		return heldWarning(name, "untracked .rej files from ledger", report, ledgerPath)
	}

	return PassedCheck(name, "untracked .rej files from ledger")
}

// rejFilesTrackedOrCommitted reports a .rej in the index or in HEAD. The index
// alone misses one whose deletion is staged but was never committed, which
// would let doctor report a clean ledger while history still carries it.
func rejFilesTrackedOrCommitted(ledgerPath string) (bool, error) {
	if tracked, err := gitserver.RejFilesTracked(ledgerPath); err != nil || tracked {
		return tracked, err
	}
	out, err := exec.Command("git", "-C", ledgerPath, "ls-tree", "-r", "--name-only", "-z", "HEAD").Output()
	if err != nil {
		if exec.Command("git", "-C", ledgerPath, "rev-parse", "--verify", "--quiet", "HEAD").Run() != nil {
			return false, nil // no commit yet, so nothing committed
		}
		return false, fmt.Errorf("git ls-tree HEAD: %w", err)
	}
	for _, path := range strings.Split(string(out), "\x00") {
		if strings.HasSuffix(path, ".rej") {
			return true, nil
		}
	}
	return false, nil
}

// checkLedgerURLAPIMatch compares the local ledger's git remote URL path against
// the authoritative URL from the API. This catches cases where the ledger was
// cloned with an old or incorrect URL that still authenticates but points to the
// wrong repository.
func checkLedgerURLAPIMatch(fix bool) checkResult {
	const checkName = "Ledger remote URL vs API"

	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck(checkName, "no ledger found", "")
	}

	if !isGitRepo(ledgerPath) {
		return SkippedCheck(checkName, "ledger not a git repo", "")
	}

	// get local remote URL
	localCmd := exec.Command("git", "-C", ledgerPath, "remote", "get-url", "origin")
	localOutput, err := localCmd.Output()
	if err != nil {
		return SkippedCheck(checkName, "no origin remote", "")
	}
	localURL := strings.TrimSpace(string(localOutput))

	// get repo_id from project config
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return SkippedCheck(checkName, "not in git repo", "")
	}

	cfg, err := config.LoadProjectConfig(gitRoot)
	if err != nil || cfg.RepoID == "" {
		return SkippedCheck(checkName, "no repo_id configured", "")
	}

	// create API client with auth
	projectEndpoint := endpoint.GetForProject(gitRoot)
	client := api.NewRepoClientForProject(gitRoot)
	if token, tokenErr := auth.GetTokenForEndpoint(projectEndpoint); tokenErr == nil && token != nil && token.AccessToken != "" {
		client.WithAuthToken(token.AccessToken)
	}

	// call API for authoritative ledger URL
	ledgerStatus, apiErr := client.GetLedgerStatus(cfg.RepoID)
	if apiErr != nil {
		// don't fail doctor for network issues
		return SkippedCheck(checkName, "API unavailable", "")
	}
	if ledgerStatus == nil || ledgerStatus.RepoURL == "" {
		return SkippedCheck(checkName, "no API URL available", "")
	}

	// strip credentials from both URLs for comparison
	localStripped := stripURLCredentials(localURL)
	apiStripped := stripURLCredentials(ledgerStatus.RepoURL)

	if localStripped == apiStripped {
		return PassedCheck(checkName, "URLs match")
	}

	// URLs differ
	if !fix {
		return FailedCheck(checkName, "URL mismatch",
			fmt.Sprintf("Local:    %s\n       Expected: %s\n       Run `ox doctor --fix` to update",
				localStripped, apiStripped))
	}

	if applyResult := applyCorrectedLedgerURL(ledgerPath, ledgerStatus.RepoURL, checkName); applyResult != nil {
		return *applyResult
	}

	// verify connectivity with a timeout. Authentication will use the
	// freshly-installed helper, so this also proves the helper is wired
	// correctly end-to-end.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	verifyCmd := exec.CommandContext(ctx, "git", "-C", ledgerPath, "ls-remote", "--heads", "origin")
	if verifyErr := verifyCmd.Run(); verifyErr != nil {
		if ctx.Err() != nil {
			return WarningCheck(checkName, "URL updated (verification timed out)",
				"Remote URL was updated but connectivity check timed out after 5s")
		}
		return WarningCheck(checkName, "URL updated but verification failed",
			"Remote URL was updated but could not verify connectivity. "+auth.ReauthenticationRemedy(projectEndpoint))
	}
	return PassedCheck(checkName, "URL updated, helper installed, and verified")
}

// applyCorrectedLedgerURL writes the API-provided ledger URL to origin in
// its bare form (no userinfo) and installs the ox credential helper for the
// resulting host. Returns nil on success; on failure returns a non-nil
// pointer to the checkResult the caller should propagate.
//
// Per ox-eeqi this is the load-bearing invariant: the corrected origin URL
// MUST NOT carry an embedded oauth2:TOKEN. The PAT lives in the credential
// helper; embedding it here would re-create the leak the redesign was
// supposed to eliminate. Extracted so the invariant is unit-testable
// without standing up a fake API client.
func applyCorrectedLedgerURL(ledgerPath, apiURL, checkName string) *checkResult {
	parsed, parseErr := url.Parse(apiURL)
	if parseErr != nil {
		// In --fix mode this means the remediation did NOT happen — the
		// origin URL is still stale. Returning a Warning here would let
		// `ox doctor --fix` look successful; surface it as a real failure.
		r := FailedCheck(checkName, "cannot fix (invalid API URL)", parseErr.Error())
		return &r
	}
	parsed.User = nil
	bareURL := parsed.String()

	setCmd := exec.Command("git", "-C", ledgerPath, "remote", "set-url", "origin", bareURL)
	if output, setErr := setCmd.CombinedOutput(); setErr != nil {
		safeOutput := stripURLCredentials(strings.TrimSpace(string(output)))
		r := FailedCheck(checkName, "set-url failed",
			fmt.Sprintf("git remote set-url error: %s", safeOutput))
		return &r
	}

	// Install (or refresh) the credential helper for the new host. The new
	// URL may live on a different host than the old one; even when it
	// doesn't, MigrateLedgerCredentials is idempotent. Same primitive
	// checkLedgerEmbeddedCreds uses, so behavior stays consistent across
	// the two fix paths.
	if _, migErr := gitserver.MigrateLedgerCredentials(ledgerPath, gitserver.DefaultHelperCommand()); migErr != nil {
		r := FailedCheck(checkName, "URL updated but helper install failed",
			fmt.Sprintf("MigrateLedgerCredentials: %v", migErr))
		return &r
	}
	return nil
}

// stripURLCredentials removes userinfo (credentials) from a URL for safe comparison.
// Returns the original string if parsing fails.
func stripURLCredentials(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	parsed.User = nil
	return parsed.String()
}

// checkLedgerStrandedAutostash warns when the ledger's stash list holds
// autostash entries. git stores an autostash there only when it could not
// re-apply it after a pull or rebase abort, so each entry is working-tree
// content (staged murmurs, session metadata) that may exist nowhere else. It
// never applies or drops one (a pull puts back only what it parked itself, see
// gitutil.WatchAutostash): whether an entry is already committed is a human
// call, made by diffing it against HEAD.
func checkLedgerStrandedAutostash() checkResult {
	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck("Ledger stranded autostash", "no ledger found", "")
	}
	return checkLedgerStrandedAutostashAt(ledgerPath)
}

func checkLedgerStrandedAutostashAt(ledgerPath string) checkResult {
	const name = "Ledger stranded autostash"
	r := func(c checkResult) checkResult { c.slug = CheckSlugLedgerStrandedAutostash; return c }

	if !isGitRepo(ledgerPath) {
		return r(SkippedCheck(name, "ledger not a git repo", ""))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	stashes, err := gitutil.ListStashes(ctx, ledgerPath)
	if err != nil {
		return r(SkippedCheck(name, "could not read the stash list", err.Error()))
	}
	var stranded []gitutil.StashEntry
	for _, e := range stashes {
		if e.IsAutostash() {
			stranded = append(stranded, e)
		}
	}
	if len(stranded) == 0 {
		return r(PassedCheck(name, "no stranded autostash entries"))
	}

	// newest and oldest are enough to find the rest; the list is one command away.
	// A stash holds two snapshots: the worktree (the stash itself) and the index
	// (its second parent). A staged add, such as a murmur, exists only in the
	// second, so both must be read before anything is dropped.
	gitC := "git -C " + shellQuote(ledgerPath)
	detail := fmt.Sprintf(
		"git parked %d change set(s) it could not re-apply after a pull or rebase abort. They may exist nowhere else.\n       "+
			"Worktree changes: %s stash show --name-only %s   (oldest: %s)\n       "+
			"Staged changes (the saved index): %s diff --name-only %s^1 %s^2\n       "+
			"Compare with what is committed: %s diff HEAD %s -- <path>\n       "+
			"Sync puts back what it parked itself. It leaves these alone: check both snapshots, and drop one only after you confirm its content is in HEAD.",
		len(stranded), gitC, stranded[0].Ref, stranded[len(stranded)-1].Ref,
		gitC, stranded[0].Ref, stranded[0].Ref, gitC, stranded[0].Ref)
	return r(WarningCheck(name, fmt.Sprintf("%d autostash entries in the stash list", len(stranded)), detail))
}

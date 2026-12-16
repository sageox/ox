package main

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sageox/ox/internal/skillmanager"
	"github.com/sageox/ox/internal/version"
)

// reconcileSkillInventoryIfStale brings a project's managed skill files back in
// line with the catalog and current project approvals, and does nothing at all
// when they already match.
//
// This is the mechanism that makes locally-materialized, gitignored skills
// correct without a shared on-disk store. Staleness in a skill file is only ever
// observable at the moment an agent READS it, which is session start, which
// already runs `ox agent prime`. Reconciling here collapses the observable
// staleness window to zero for any agent whose SessionStart hook completes
// before it scans its skill directory.
//
// Cost discipline matters because this runs on every session start:
//   - the healthy path reads inventory state and approvals, then compares revisions;
//   - skills.Digest() is memoized per process;
//   - a full plan (which reads and digests every managed file across every
//     target) is built only after a mismatch is already proven.
//
// Fail closed if policy cannot be read or a stale inventory cannot be reconciled:
// continuing could expose executable content whose approval has been revoked.
// It also returns the team skills the reconcile DECLINED to materialize, so
// prime can say so once. A withheld skill leaves the repository looking exactly
// as it would if nobody had authored it, and the team member who wrote it has no
// way to discover that from their own machine.
//
// Reported on CHANGE, not every session: the withheld set can only shift when
// the catalog revision does, and the fast path proves that has not happened
// without building a plan. Re-emitting a line into every prime forever would
// spend context on an unchanged fact — the cost this whole path exists to avoid.
func reconcileSkillInventoryIfStale(projectRoot string) (changed int, withheld []skillmanager.TeamSkillDecision, err error) {
	if projectRoot == "" {
		return 0, nil, nil
	}
	revision, oxVersion, selected := skillmanager.InstalledSource(projectRoot)
	if selected {
		// Record this checkout so `ox upgrade` can reconcile it later without
		// waiting for someone to open a session here. Cheap and best-effort.
		skillmanager.RememberRepo(projectRoot)
	}
	if !selected {
		// A damaged lockfile also reads as "nothing selected", yet the files it
		// managed may include runnable content whose approval was revoked.
		if err := skillmanager.CheckInstalledState(projectRoot); err != nil {
			return 0, nil, fmt.Errorf("verify skill inventory state (run `ox doctor` to repair): %w", err)
		}
		// No targets recorded: this project has never selected an AI coworker with
		// native skills, or has never been initialized. `ox init` owns first
		// install; prime must not silently install into a repo that never asked.
		return 0, nil, nil
	}
	// Must be the SAME value the planner records, hence one shared function.
	// Comparing against the built-in catalog digest alone was the bug: once a
	// team context existed the planner recorded a team component too, the two
	// could never be equal, and this fast path ran a full plan on every single
	// session start in every repo with a team.
	wantRevision, err := skillmanager.ExpectedRevision(projectRoot)
	if err != nil {
		return 0, nil, fmt.Errorf("verify skill inventory policy: %w", err)
	}
	if revision == wantRevision && oxVersion == version.Version {
		return 0, nil, nil // the common path
	}

	plan, err := reconcileCommittedSkillsNonBlocking(projectRoot)
	if err != nil {
		// Lock contention is not proof that the other process has removed revoked
		// content yet. The caller must retry rather than start with stale policy.
		return 0, nil, fmt.Errorf("reconcile skill inventory before prime: %w", err)
	}
	if plan == nil {
		return 0, nil, fmt.Errorf("skill inventory reconciliation returned no plan")
	}
	if len(plan.Warnings) > 0 {
		// Apply refuses a plan with warnings (a newer ox owns this install, or the
		// lockfile schema is newer) and writes nothing, so no revision is recorded
		// and this path runs again next session. The planner still carries the team
		// decisions on that plan, but none of them was acted on: reporting them
		// would repeat the same line at every session start, and would blame a
		// held-back skill for what is really a binary too old to touch the repo.
		return 0, nil, fmt.Errorf("skill inventory reconciliation refused: %v", plan.Warnings)
	}
	if installed, _, _ := skillmanager.InstalledSource(projectRoot); installed != wantRevision {
		return 0, nil, fmt.Errorf("skill inventory policy is not reconciled; run `ox doctor` and retry `ox agent prime`")
	}
	changed = len(plan.Creates) + len(plan.Updates) + len(plan.Removes)
	withheld = plan.WithheldTeamSkills()
	if changed > 0 || len(withheld) > 0 {
		slog.Info("skills: reconciled inventory at prime",
			"changed", changed, "withheld", len(withheld), "revision", wantRevision, "version", version.Version)
	}
	return changed, withheld, nil
}

// skillReconcileWait bounds how long prime waits for another ox process to
// finish reconciling this repository's skills, and skillReconcilePoll is how
// often it tries again.
var (
	skillReconcileWait = 5 * time.Second
	skillReconcilePoll = 100 * time.Millisecond
)

// skillReconcileWaiting is a test hook, called each time prime finds another
// ox process reconciling and is about to wait.
var skillReconcileWaiting = func() {}

// skillReconcileDeadline is a test hook, called once when prime's wait runs out,
// just before it decides whether to proceed past the held lock.
var skillReconcileDeadline = func() {}

// reconcileSkillInventoryForPrime is reconcileSkillInventoryIfStale, tried
// again for up to skillReconcileWait while it returns
// skillmanager.ErrApplyInProgress.
//
// Two coding agent sessions that start together in a checkout whose inventory
// is stale both reconcile, and the one that loses the lock gets that error. A
// new worktree with skill targets selected always starts stale: the recorded
// revision is in the gitignored .sageox/cache/skills-state.json. A prime that
// stopped on the error left its session unprimed and unrecorded, because
// handleStart runs prime once and no later hook phase runs it. The holder is
// reconciling the same repository, so once it finishes this call finds the
// inventory current or brings it current itself.
//
// Past skillReconcileWait prime proceeds only when safeToProceedPastHeldLock
// proves the inventory both now and after the holder finishes. Refusing every
// time cost sessions their recording: the SessionStart hook failed after the
// full wait and every prompt up to the next manual prime was lost. Otherwise
// prime still refuses, as it does for every other reconcile error.
//
// The wait is counted from the first attempt that finds the other process, not
// from the call: a slow first attempt must not use it up.
func reconcileSkillInventoryForPrime(projectRoot string) (changed int, withheld []skillmanager.TeamSkillDecision, err error) {
	var deadline time.Time
	var waitStart time.Time
	for {
		changed, withheld, err = reconcileSkillInventoryIfStale(projectRoot)
		if !errors.Is(err, skillmanager.ErrApplyInProgress) {
			if !waitStart.IsZero() {
				slog.Info("skills: reconcile lock released during prime wait",
					"waited_ms", time.Since(waitStart).Milliseconds(), "outcome", reconcileOutcome(err), "err", err)
			}
			return changed, withheld, err
		}
		if deadline.IsZero() {
			waitStart = time.Now()
			deadline = waitStart.Add(skillReconcileWait)
		} else if !time.Now().Before(deadline) {
			skillReconcileDeadline()
			if unsafe := safeToProceedPastHeldLock(projectRoot); unsafe != nil {
				// A holder that finished after the last attempt has deleted its
				// journal, which the gate reads as "not started". One more attempt
				// tells "just finished" from "still busy" before the session loses
				// its recording to a refusal.
				changed, withheld, err = reconcileSkillInventoryIfStale(projectRoot)
				if !errors.Is(err, skillmanager.ErrApplyInProgress) {
					slog.Info("skills: reconcile lock released at the prime deadline",
						"waited_ms", time.Since(waitStart).Milliseconds(), "outcome", reconcileOutcome(err), "err", err)
					return changed, withheld, err
				}
				slog.Warn("skills: reconcile lock still held after prime wait, refusing",
					"waited_ms", time.Since(waitStart).Milliseconds(), "outcome", "refused", "reason", unsafe)
				return changed, withheld, err
			}
			slog.Warn("skills: reconcile lock still held after prime wait, proceeding: holder applies current policy",
				"waited_ms", time.Since(waitStart).Milliseconds(), "outcome", "proceed_unreconciled")
			return 0, nil, nil
		}
		skillReconcileWaiting()
		time.Sleep(skillReconcilePoll)
	}
}

func reconcileOutcome(err error) string {
	if err != nil {
		return "failed"
	}
	return "reconciled"
}

// safeToProceedPastHeldLock returns nil only when starting the session before
// the lock holder finishes cannot expose content the current policy forbids,
// neither now nor once the holder's writes land. Each check closes a way a
// timed-out prime once reported success with revoked content installed:
//
//   - the holder must already be applying the current policy revision. Its
//     future writes are invisible to any read-only check, and a holder that
//     planned before a revocation was pulled installs the revoked skill after
//     this returns. A holder still planning has committed to no policy yet.
//   - the files on disk must need nothing removed or rewritten. Creates are
//     tolerated: a missing skill exposes nothing.
//   - the planner must certify the current policy, the same predicate the
//     uncontended path checks after Apply. Revoked content can be retained
//     without appearing as a Remove: behind a blind Team Context, or as an
//     untracked script beside a checked-in manifest.
//
// Plan never writes, so it runs without the lock.
func safeToProceedPastHeldLock(projectRoot string) error {
	want, err := skillmanager.ExpectedRevision(projectRoot)
	if err != nil {
		return fmt.Errorf("verify skill inventory policy: %w", err)
	}
	if want == "" {
		return errors.New("current policy has no revision")
	}
	converging, writing, err := skillmanager.InFlightRevision(projectRoot)
	if err != nil {
		return fmt.Errorf("read the holder's apply journal: %w", err)
	}
	if !writing {
		return errors.New("the holder has not started applying, so the policy it applies is unknown")
	}
	if converging != want {
		return fmt.Errorf("the holder is applying policy revision %q, not the current %q", converging, want)
	}
	desired, targets, err := committedSkillState(projectRoot)
	if err != nil {
		return fmt.Errorf("load skill selection: %w", err)
	}
	plan, err := skillmanager.Plan(projectRoot, version.Version, desired, targets)
	if err != nil {
		return fmt.Errorf("plan against current policy: %w", err)
	}
	if plan == nil {
		return errors.New("planning returned no plan")
	}
	if len(plan.Warnings) > 0 {
		return fmt.Errorf("planning refused: %v", plan.Warnings)
	}
	if pending := len(plan.Removes) + len(plan.Updates); pending > 0 {
		return fmt.Errorf("%d installed skill files differ from current policy", pending)
	}
	if plan.RecordedRevision() != want {
		return errors.New("the installed skills cannot be certified against current policy")
	}
	return nil
}

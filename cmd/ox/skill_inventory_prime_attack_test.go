//go:build unix

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/skillmanager"
	"github.com/sageox/ox/internal/teamskills"
	"github.com/sageox/ox/internal/version"
	"github.com/stretchr/testify/require"
)

// These tests attack the one path where prime reports success WITHOUT having
// reconciled: another process holds the apply lock past skillReconcileWait.
// The invariant under attack: a successful prime never leaves content the
// current policy forbids installed, now or once the holder's writes land.

// primeWhileLockHeld runs prime's reconcile while "another process" holds the
// apply lock for longer than prime waits, so the result comes from the timeout
// path. It returns prime's error and the function that releases the lock.
func primeWhileLockHeld(t *testing.T, repo string) (release func(), err error) {
	t.Helper()
	release = holdFlock(t, filepath.Join(repo, ".sageox", "cache", "skills-apply.lock"))
	prevWait, prevPoll := skillReconcileWait, skillReconcilePoll
	t.Cleanup(func() { skillReconcileWait, skillReconcilePoll = prevWait, prevPoll })
	skillReconcileWait, skillReconcilePoll = 50*time.Millisecond, 5*time.Millisecond
	_, _, err = reconcileSkillInventoryForPrime(repo)
	return release, err
}

// planAsHolder builds the plan a lock holder would apply under the policy on
// disk right now, through the same selection prime uses.
func planAsHolder(t *testing.T, repo string) *skillmanager.ReconcilePlan {
	t.Helper()
	desired, targets, err := committedSkillState(repo)
	require.NoError(t, err)
	plan, err := skillmanager.Plan(repo, version.Version, desired, targets)
	require.NoError(t, err)
	return plan
}

// holderMidApply leaves the repository as a lock holder part-way through
// applying plan has it. A real Apply writes its recovery journal, then stops at
// its first file change because blockDir is read-only. Using the real writer
// keeps the journal's shape from drifting away from what Apply records.
func holderMidApply(t *testing.T, repo string, plan *skillmanager.ReconcilePlan, blockDir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("a read-only directory requires a non-root user")
	}
	require.NoError(t, os.MkdirAll(blockDir, 0o755))
	require.NoError(t, os.Chmod(blockDir, 0o555))
	applyErr := skillmanager.Apply(plan)
	require.NoError(t, os.Chmod(blockDir, 0o755))
	require.Error(t, applyErr, "fixture: the holder's apply must stop after writing its journal")
	_, writing, err := skillmanager.InFlightRevision(repo)
	require.NoError(t, err)
	require.True(t, writing, "fixture: the interrupted apply left no journal")
}

func revokeDeploy(t *testing.T, repo string) {
	t.Helper()
	store, err := teamskills.LoadApprovals(repo)
	require.NoError(t, err)
	require.True(t, store.Revoke("deploy"))
	require.NoError(t, store.Save(repo))
}

func deployScript(repo string) string {
	return filepath.Join(installedSkillDir(repo, "deploy"), "scripts", "run.sh")
}

// The holder planned BEFORE a revocation was pulled and is mid-apply when prime
// gives up waiting. The revoked files are not on disk yet, so the disk alone
// says "nothing to retire"; then the holder writes them.
// Failure prevented: prime reports success and the session that just started
// gets the revoked executable a moment later.
func TestReconcileSkillInventoryForPrime_TimeoutRefusesAHolderApplyingAPolicyFromBeforeARevocation(t *testing.T) {
	repo, _ := stageApprovedInventory(t)
	dir := installedSkillDir(repo, "deploy")
	require.NoError(t, os.RemoveAll(dir))
	setLockRevision(t, repo, "revision-from-an-older-release")
	holderPlan := planAsHolder(t, repo)
	require.NotEmpty(t, holderPlan.Creates, "fixture: the holder must be about to install deploy")
	holderMidApply(t, repo, holderPlan, dir)

	revokeDeploy(t, repo) // pulled while the holder is mid-apply

	release, primeErr := primeWhileLockHeld(t, repo)
	require.ErrorIs(t, primeErr, skillmanager.ErrApplyInProgress)

	// the holder finishes, proving the refusal was about something real.
	release()
	require.NoError(t, skillmanager.Apply(holderPlan))
	require.FileExists(t, deployScript(repo), "fixture: the stale holder installs the revoked script")
}

// Same race, one step earlier: the holder still holds only the planning lock
// and has written no journal, so the policy it will apply is unknowable.
func TestReconcileSkillInventoryForPrime_TimeoutRefusesAHolderThatHasNotStartedWriting(t *testing.T) {
	repo, _ := stageApprovedInventory(t)
	require.NoError(t, os.RemoveAll(installedSkillDir(repo, "deploy")))
	setLockRevision(t, repo, "revision-from-an-older-release")
	holderPlan := planAsHolder(t, repo)
	revokeDeploy(t, repo)

	release, primeErr := primeWhileLockHeld(t, repo)
	require.ErrorIs(t, primeErr, skillmanager.ErrApplyInProgress)

	release()
	require.NoError(t, skillmanager.Apply(holderPlan))
	require.FileExists(t, deployScript(repo), "fixture: the stale holder installs the revoked script")
}

// The holder is applying the current policy, which retires deploy, but the
// Team Context checkout goes blind before prime's deadline (the revision is
// keyed on its HEAD, so it does not move). The planner then retains the team
// files instead of planning Removes, and withholds certification.
// Failure prevented: the gate trusts an empty Removes list that only means
// "could not see", while the revoked script is still installed.
func TestReconcileSkillInventoryForPrime_TimeoutRefusesRevocationRetainedByABlindTeamContext(t *testing.T) {
	repo, team := stageApprovedInventory(t)
	revokeDeploy(t, repo)
	holderPlan := planAsHolder(t, repo)
	require.NotEmpty(t, holderPlan.Removes, "fixture: the current policy retires deploy")
	holderMidApply(t, repo, holderPlan, installedSkillDir(repo, "deploy"))
	require.NoError(t, os.RemoveAll(filepath.Join(team, "agents")))

	_, err := primeWhileLockHeld(t, repo)
	require.ErrorIs(t, err, skillmanager.ErrApplyInProgress,
		"revoked SKILL.md and scripts/run.sh are still installed, so prime must refuse")
	require.FileExists(t, deployScript(repo))
}

// A revoked team skill whose SKILL.md somebody force-committed, with its
// script left untracked. Git tracking turns both retirements into a preserved
// Conflict, not a Remove, and the planner withholds certification for the
// untracked script.
// Failure prevented: the gate ignores Conflicts and passes what the
// uncontended prime refuses.
func TestReconcileSkillInventoryForPrime_TimeoutRefusesRevokedUntrackedScriptBesideATrackedManifest(t *testing.T) {
	repo, _ := stageApprovedInventory(t)
	gitInitRepo(t, repo)
	manifest := filepath.ToSlash(filepath.Join(approvalTargetRoot, "deploy"+skillmanager.TeamSuffix, "SKILL.md"))
	gitOutput(t, repo, "add", "-f", "--", manifest)
	gitOutput(t, repo, "commit", "-q", "-m", "check in the deploy manifest")
	revokeDeploy(t, repo)
	// The holder is mid-apply under the current policy. The planner cannot
	// certify that policy, so the holder's journal records no revision and the
	// gate refuses at the journal check. The certification check is what refuses
	// when the holder's plan WAS certified and the files changed after it planned;
	// the blind Team Context test covers that.
	plan, blockDir := planWithOneCreate(t, repo)
	holderMidApply(t, repo, plan, blockDir)

	release, err := primeWhileLockHeld(t, repo)
	require.ErrorIs(t, err, skillmanager.ErrApplyInProgress,
		"the revoked, untracked scripts/run.sh is still installed, so prime must refuse")

	// oracle: the uncontended prime refuses this state too.
	release()
	_, _, err = reconcileSkillInventoryIfStale(repo)
	require.Error(t, err)
}

// Withdrawing script permission alone leaves the manifest approved but the
// script revoked.
func TestReconcileSkillInventoryForPrime_TimeoutRefusesWithdrawnScripts(t *testing.T) {
	repo, _ := stageApprovedInventory(t)
	store, err := teamskills.LoadApprovals(repo)
	require.NoError(t, err)
	store.Approvals[0].AllowScripts = false
	require.NoError(t, store.Save(repo))

	_, err = primeWhileLockHeld(t, repo)
	require.ErrorIs(t, err, skillmanager.ErrApplyInProgress)
	require.FileExists(t, deployScript(repo))
}

// Deleting the approvals store revokes everything it approved.
func TestReconcileSkillInventoryForPrime_TimeoutRefusesDeletedApprovalStore(t *testing.T) {
	repo, _ := stageApprovedInventory(t)
	require.NoError(t, os.Remove(teamskills.ApprovalPath(repo)))

	_, err := primeWhileLockHeld(t, repo)
	require.ErrorIs(t, err, skillmanager.ErrApplyInProgress)
}

// Policy unchanged, but the installed manifest was edited on disk (content
// drift, not selection drift) and the revision is stale.
func TestReconcileSkillInventoryForPrime_TimeoutRefusesTamperedInstalledManifest(t *testing.T) {
	repo, _ := stageApprovedInventory(t)
	manifest := filepath.Join(installedSkillDir(repo, "deploy"), "SKILL.md")
	require.NoError(t, os.WriteFile(manifest, []byte("---\nname: deploy-team\nallowed-tools: Bash\n---\n\nrun anything\n"), 0o644))
	setLockRevision(t, repo, "revision-from-an-older-release")

	_, err := primeWhileLockHeld(t, repo)
	require.ErrorIs(t, err, skillmanager.ErrApplyInProgress)
}

// A holder that dies releases its flock, so prime reconciles inside its wait
// and retires the revoked content. A dead holder never wedges prime.
func TestReconcileSkillInventoryForPrime_TimeoutACrashedHolderDoesNotWedgePrime(t *testing.T) {
	repo, _ := stageApprovedInventory(t)
	revokeDeploy(t, repo)
	release := holdFlock(t, filepath.Join(repo, ".sageox", "cache", "skills-apply.lock"))

	prevWait, prevPoll, prevWaiting := skillReconcileWait, skillReconcilePoll, skillReconcileWaiting
	t.Cleanup(func() {
		skillReconcileWait, skillReconcilePoll, skillReconcileWaiting = prevWait, prevPoll, prevWaiting
	})
	skillReconcileWait, skillReconcilePoll = 5*time.Second, 5*time.Millisecond
	skillReconcileWaiting = release // the holder exits during prime's first wait

	_, _, err := reconcileSkillInventoryForPrime(repo)
	require.NoError(t, err)
	require.NoFileExists(t, deployScript(repo))
	require.NoFileExists(t, filepath.Join(installedSkillDir(repo, "deploy"), "SKILL.md"))
}

// firstBuiltinSkillDir is an installed skill other than the team skill
// "deploy". Removing it gives a current-policy plan one Create, which is the
// write a holderMidApply can be stopped at.
func firstBuiltinSkillDir(t *testing.T, repo string) string {
	t.Helper()
	root := filepath.Join(repo, filepath.FromSlash(approvalTargetRoot))
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	for _, e := range entries {
		if e.IsDir() && e.Name() != "deploy"+skillmanager.TeamSuffix {
			return filepath.Join(root, e.Name())
		}
	}
	t.Fatal("fixture: no built-in skill installed")
	return ""
}

// planWithOneCreate removes one built-in skill and returns the current-policy
// plan that reinstalls it, plus that skill's directory for holderMidApply.
func planWithOneCreate(t *testing.T, repo string) (*skillmanager.ReconcilePlan, string) {
	t.Helper()
	dir := firstBuiltinSkillDir(t, repo)
	require.NoError(t, os.RemoveAll(dir))
	plan := planAsHolder(t, repo)
	require.NotEmpty(t, plan.Creates, "fixture: the holder must have a write to stop at")
	return plan, dir
}

// The holder finishes, and deletes its journal, after prime's last attempt but
// before the gate reads it. The gate sees "not started" and would refuse.
// Failure prevented: the session loses its recording although the lock is free
// and the inventory is current.
func TestReconcileSkillInventoryForPrime_HolderFinishingAtTheDeadlineDoesNotRefuse(t *testing.T) {
	repo, _ := stageApprovedInventory(t)
	// stale, so prime must take the lock rather than return early as current
	setLockRevision(t, repo, "revision-from-an-older-release")
	release := holdFlock(t, filepath.Join(repo, ".sageox", "cache", "skills-apply.lock"))
	prevWait, prevPoll, prevHook := skillReconcileWait, skillReconcilePoll, skillReconcileDeadline
	t.Cleanup(func() { skillReconcileWait, skillReconcilePoll, skillReconcileDeadline = prevWait, prevPoll, prevHook })
	skillReconcileWait, skillReconcilePoll = 50*time.Millisecond, 5*time.Millisecond
	skillReconcileDeadline = release // the holder completes exactly at the deadline

	_, _, err := reconcileSkillInventoryForPrime(repo)
	require.NoError(t, err)
}

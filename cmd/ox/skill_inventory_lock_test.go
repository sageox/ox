//go:build unix

package main

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/skillmanager"
	"github.com/sageox/ox/internal/teamskills"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// holdFlock takes an exclusive flock(2) on lockPath the way another ox process
// would and returns the function that releases it.
func holdFlock(t *testing.T, lockPath string) (release func()) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o755))
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	require.NoError(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }
}

// TestReconcileSkillInventoryForPrime_ProceedsWhenTheLockStaysHeld holds the
// apply lock for longer than prime waits, while the holder is mid-apply under
// the current policy.
// Failure prevented: a session that starts while a peer ox process is slow to
// finish reconciling is refused, so it never primes and never records, and
// every prompt before the next manual prime is lost.
func TestReconcileSkillInventoryForPrime_ProceedsWhenTheLockStaysHeld(t *testing.T) {
	repoRoot, managedFile := installSkillsForTest(t)
	removeManaged(t, managedFile)
	setLockRevision(t, repoRoot, "revision-from-an-older-release")
	holderMidApply(t, repoRoot, planAsHolder(t, repoRoot), filepath.Dir(managedFile))
	holdFlock(t, filepath.Join(repoRoot, ".sageox", "cache", "skills-apply.lock"))

	prevWait, prevPoll, prevWaiting := skillReconcileWait, skillReconcilePoll, skillReconcileWaiting
	t.Cleanup(func() {
		skillReconcileWait, skillReconcilePoll, skillReconcileWaiting = prevWait, prevPoll, prevWaiting
	})
	skillReconcileWait, skillReconcilePoll = 50*time.Millisecond, 5*time.Millisecond
	waits := 0
	skillReconcileWaiting = func() { waits++ }

	changed, withheld, err := reconcileSkillInventoryForPrime(repoRoot)
	require.NoError(t, err, "a peer holding the reconcile lock must not refuse the prime")
	assert.Zero(t, changed)
	assert.Empty(t, withheld)
	assert.Positive(t, waits, "prime must wait before it proceeds")
	assert.False(t, managedExists(t, managedFile), "prime wrote managed files while another process held the lock")
}

// TestReconcileSkillInventoryIfStale_FailsWhenAnotherProcessHoldsTheLock covers
// the interleaving that this feature newly makes likely: reconcile moved onto the
// session hot path, so two agent sessions starting together in one repository —
// or a session starting while the daemon's autofix tick runs — now race on the
// same managed files.
//
// The required behavior is fail closed without waiting: another holder is not
// proof that revoked content has been removed, so prime must stop and retry.
//
// The lock is taken here the same way the implementation takes it — flock(2) on
// .sageox/cache/skills-apply.lock — because flock is per-open-file-description,
// so a second descriptor in this same process contends exactly as another process
// would.
func TestReconcileSkillInventoryIfStale_FailsWhenAnotherProcessHoldsTheLock(t *testing.T) {
	repoRoot, managedFile := installSkillsForTest(t)
	removeManaged(t, managedFile)
	setLockRevision(t, repoRoot, "revision-from-an-older-release")

	lockPath := filepath.Join(repoRoot, ".sageox", "cache", "skills-apply.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open lock: %v", err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("hold lock: %v", err)
	}

	// Stale revision, so without contention this would definitely do work.
	if changed, _, err := reconcileSkillInventoryIfStale(repoRoot); changed != 0 || !errors.Is(err, skillmanager.ErrApplyInProgress) {
		t.Errorf("contended reconcile must fail without changes: changed=%d err=%v", changed, err)
	}
	if managedExists(t, managedFile) {
		t.Errorf("a contended reconcile still wrote managed files, which is the interleaving the lock exists to prevent")
	}

	// Releasing the lock must restore normal behavior — proving the error was
	// contention and not a permanently broken path.
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if changed, _, err := reconcileSkillInventoryIfStale(repoRoot); changed == 0 || err != nil {
		t.Errorf("reconcile did not resume after the lock was released: changed=%d err=%v", changed, err)
	}
	if !managedExists(t, managedFile) {
		t.Errorf("managed file not restored after the lock was released")
	}
}

// TestReconcileSkillInventoryIfStale_NeverWaitsOnTheReconcileLock is the
// latency contract for the session hot path.
//
// The apply lock alone was not enough: ReconcileUpdate serializes its
// read-modify-write behind fileutil.WithFileLock, which POLLS for up to ten
// seconds. With that on the prime path, a daemon tick or a concurrent `ox init`
// holding the lock would stall every agent session start in the repository for
// ten seconds — and stall silently, because the caller only logs at debug.
//
// Failure prevented: "ox made my agent take ten seconds to start, sometimes."
func TestReconcileSkillInventoryIfStale_NeverWaitsOnTheReconcileLock(t *testing.T) {
	repoRoot, managedFile := installSkillsForTest(t)
	removeManaged(t, managedFile)
	setLockRevision(t, repoRoot, "revision-from-an-older-release")

	// Hold the same sidecar lock ReconcileUpdate uses.
	lockPath := fileutil.LockPath(skillmanager.LockPath(repoRoot))
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open sidecar lock: %v", err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("hold sidecar lock: %v", err)
	}

	start := time.Now()
	changed, _, err := reconcileSkillInventoryIfStale(repoRoot)
	elapsed := time.Since(start)

	if !errors.Is(err, skillmanager.ErrApplyInProgress) {
		t.Errorf("a held reconcile lock must block prime: err=%v", err)
	}
	if changed != 0 {
		t.Errorf("reconcile proceeded while the sidecar lock was held: changed=%d", changed)
	}
	// fileutil.LockTimeout is 10s; anything near it means prime is polling.
	if elapsed > 2*time.Second {
		t.Errorf("prime waited %v on a held reconcile lock; it must fail fast, not poll", elapsed)
	}
}

// TestReconcileSkillInventoryForPrime_RefusesRevokedContentWhenTheLockStaysHeld
// pulls an approval revocation, then holds the apply lock past prime's wait.
// Failure prevented: a peer slow to reconcile lets prime start a session while
// the revoked skill's runnable SKILL.md and scripts are still on disk.
//
// The holder is mid-apply under the current policy, so only the files still on
// disk can refuse here.
func TestReconcileSkillInventoryForPrime_RefusesRevokedContentWhenTheLockStaysHeld(t *testing.T) {
	repo, _ := stageApprovedInventory(t)
	store, err := teamskills.LoadApprovals(repo)
	require.NoError(t, err)
	require.True(t, store.Revoke("deploy"))
	require.NoError(t, store.Save(repo))
	holderMidApply(t, repo, planAsHolder(t, repo), installedSkillDir(repo, "deploy"))
	holdFlock(t, filepath.Join(repo, ".sageox", "cache", "skills-apply.lock"))

	prevWait, prevPoll := skillReconcileWait, skillReconcilePoll
	t.Cleanup(func() { skillReconcileWait, skillReconcilePoll = prevWait, prevPoll })
	skillReconcileWait, skillReconcilePoll = 50*time.Millisecond, 5*time.Millisecond

	_, _, err = reconcileSkillInventoryForPrime(repo)
	require.ErrorIs(t, err, skillmanager.ErrApplyInProgress, "revoked content is still installed, so prime must refuse")
	require.FileExists(t, filepath.Join(installedSkillDir(repo, "deploy"), "SKILL.md"),
		"prime must not touch managed files while another process holds the lock")
}

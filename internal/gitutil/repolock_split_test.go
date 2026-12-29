package gitutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newLockableClone makes a directory with a real .git dir, which is what the
// repo lock keys its TMPDIR-independent sidecar on.
func newLockableClone(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	require.NoError(t, exec.Command("git", "init", "-q", repo).Run())
	return repo
}

// TestWithRepoLock_SymlinkAliasContends: the same clone reached through a
// symlink must contend with itself. The lock was keyed on the path string, so
// an alias hashed to a different sidecar and two writers ran unserialized.
func TestWithRepoLock_SymlinkAliasContends(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on windows")
	}
	repo := newLockableClone(t)
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(repo, alias))

	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = WithRepoLock(context.Background(), repo, func() error { close(held); <-release; return nil })
	}()
	<-held
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := WithRepoLock(ctx, alias, func() error { t.Error("alias entered the critical section while the clone was locked"); return nil })
	require.Error(t, err)
	assert.True(t, IsRepoLockBusy(err), "alias must report busy, got %v", err)
}

const lockHolderEnv = "OX_TEST_REPO_LOCK_HOLDER"

// TestRepoLockHolderProcess is not a test: it is the child process of
// TestWithRepoLock_DifferentTMPDIRContends. It takes the lock under its own
// TMPDIR and holds it until the parent removes the release file.
func TestRepoLockHolderProcess(t *testing.T) {
	repo := os.Getenv(lockHolderEnv)
	if repo == "" {
		t.Skip("helper process only")
	}
	ready, release := os.Getenv(lockHolderEnv+"_READY"), os.Getenv(lockHolderEnv+"_RELEASE")
	err := WithRepoLock(context.Background(), repo, func() error {
		if err := os.WriteFile(ready, []byte("held"), 0o600); err != nil {
			return err
		}
		for {
			if _, statErr := os.Stat(release); statErr == nil {
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	require.NoError(t, err)
}

// TestWithRepoLock_DifferentTMPDIRContends: a sandboxed agent shell runs ox
// with TMPDIR=/tmp/... while the daemon runs under the per-user TMPDIR. The
// sidecar used to live under os.TempDir(), so the two never met and a CLI
// commit could land mid daemon rebase.
func TestWithRepoLock_DifferentTMPDIRContends(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("os.TempDir ignores TMPDIR on windows")
	}
	repo := newLockableClone(t)
	dir := t.TempDir()
	ready, release := filepath.Join(dir, "ready"), filepath.Join(dir, "release")

	cmd := exec.Command(os.Args[0], "-test.run=^TestRepoLockHolderProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), // safe: re-execs this test binary as a lock-holder helper; it locks a temp clone and never runs ox
		"TMPDIR="+t.TempDir(),
		lockHolderEnv+"="+repo, lockHolderEnv+"_READY="+ready, lockHolderEnv+"_RELEASE="+release)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
		_ = cmd.Wait()
	})
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 10*time.Second, 20*time.Millisecond, "helper never took the lock")

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := WithRepoLock(ctx, repo, func() error {
		t.Error("entered the critical section while another process (different TMPDIR) held the clone")
		return nil
	})
	require.Error(t, err)
	assert.True(t, IsRepoLockBusy(err), "must report busy, got %v", err)
}

// TestWithRepoLock_LockFileSurvivesLockSweep: startup cleanup removes every
// *.lock under .git while holding the repo lock. If the persistent lock file
// matched, a queued writer would keep the deleted inode and the next holder
// would lock a fresh file, so both would run at once.
func TestWithRepoLock_LockFileSurvivesLockSweep(t *testing.T) {
	repo := newLockableClone(t)
	var lockFile string
	require.NoError(t, WithRepoLock(context.Background(), repo, func() error {
		var ok bool
		lockFile, ok = repoInodeLockFile(repo)
		require.True(t, ok)
		require.FileExists(t, lockFile)
		_, errs := RemoveAllLockFiles(filepath.Join(repo, ".git"))
		require.Empty(t, errs)
		return nil
	}))
	assert.FileExists(t, lockFile, "the sweeper must not remove the repo lock file")
}

// TestWithRepoLock_OneDeadlineAcrossBothLocks: the 2-minute bound covers the
// whole acquisition, not each of the two locks in turn.
func TestWithRepoLock_OneDeadlineAcrossBothLocks(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: waits out a 1s lock deadline")
	}
	repo := newLockableClone(t)
	inodeLock, ok := repoInodeLockFile(repo)
	require.True(t, ok)

	// the legacy lock stays held for the whole test; the inode lock is
	// released after 600ms, so the legacy wait begins late
	legacyHeld, releaseLegacy := make(chan struct{}), make(chan struct{})
	go func() {
		_ = fileutil.WithFileLockTimeout(context.Background(), RepoLockTarget(repo), time.Minute, func() error {
			close(legacyHeld)
			<-releaseLegacy
			return nil
		})
	}()
	<-legacyHeld
	defer close(releaseLegacy)
	inodeHeld := make(chan struct{})
	go func() {
		_ = fileutil.WithLockFileTimeout(context.Background(), inodeLock, time.Minute, func() error {
			close(inodeHeld)
			time.Sleep(600 * time.Millisecond)
			return nil
		})
	}()
	<-inodeHeld

	start := time.Now()
	err := withRepoLockTimeout(context.Background(), repo, time.Second, func() error { return nil })
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.True(t, IsRepoLockBusy(err), "got %v", err)
	assert.Less(t, elapsed, 1400*time.Millisecond, "acquisition waited %s against a 1s bound", elapsed)
}

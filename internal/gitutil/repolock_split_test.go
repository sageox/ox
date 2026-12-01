package gitutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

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
	if runtime.GOOS == "windows" {
		t.Skip("os.TempDir ignores TMPDIR on windows")
	}
	repo := newLockableClone(t)
	dir := t.TempDir()
	ready, release := filepath.Join(dir, "ready"), filepath.Join(dir, "release")

	cmd := exec.Command(os.Args[0], "-test.run=^TestRepoLockHolderProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(),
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

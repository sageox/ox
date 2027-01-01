package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// behindClone returns a clone of a bare remote that has since advanced f.md
// from v1 to v2, with the clone's FETCH_HEAD aged so the pull is not skipped as
// "recently fetched".
func behindClone(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short: git pull operations")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	bare := makeBareRepo(t, "lockpull", "f.md", "v1\n")
	clone := filepath.Join(t.TempDir(), "clone")
	out, err := runGitOut(t, t.TempDir(), "clone", bare, clone)
	require.NoError(t, err, out)
	pushExtraCommit(t, bare, "f.md", "v2\n")
	agePastFetchHead(t, clone)
	return clone
}

func readF(t *testing.T, clone string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(clone, "f.md"))
	require.NoError(t, err)
	return string(body)
}

func pullOnce(ctx context.Context, clone string) ManagedRepoPullResult {
	return newTestScheduler(clone).pullManagedRepo(ctx, ManagedRepoPullOpts{
		RepoPath: clone,
		RepoName: "ledger",
		Logger:   discardLogger(),
	})
}

// Fetch and lock waits can leave less time on the cycle than a healthy
// rebase needs, even with only one commit to replay.
func TestPullManagedRepo_RebasesShortBacklogPastCycleDeadline(t *testing.T) {
	t.Parallel()
	clone := behindClone(t)
	require.NoError(t, os.WriteFile(filepath.Join(clone, "local.md"), []byte("local\n"), 0o644))
	out, err := runGitOut(t, clone, "add", "local.md")
	require.NoError(t, err, out)
	out, err = runGitOut(t, clone, "commit", "-m", "local")
	require.NoError(t, err, out)
	agePastFetchHead(t, clone)

	// A real pre-rebase hook marks when Git starts replay. The test only
	// releases it after the cycle expires, so a passing pull must have
	// outlived that deadline.
	gitDir := filepath.Join(clone, ".git")
	hook := "#!/bin/sh\ntouch .git/test-rebase-started\n" +
		"while [ ! -e .git/test-rebase-release ]; do sleep 0.05; done\n"
	require.NoError(t, fakecli.WriteFile(filepath.Join(gitDir, "hooks", "pre-rebase"), []byte(hook), 0o755))

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	result := make(chan ManagedRepoPullResult, 1)
	go func() { result <- pullOnce(ctx, clone) }()
	release := filepath.Join(gitDir, "test-rebase-release")
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o644) })
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(gitDir, "test-rebase-started"))
		return err == nil
	}, 2900*time.Millisecond, 10*time.Millisecond, "git did not reach the rebase hook before the cycle expired")
	<-ctx.Done()
	require.NoError(t, os.WriteFile(release, nil, 0o644))
	select {
	case res := <-result:
		require.NoError(t, res.Err)
		require.True(t, res.PullRan)
		require.Equal(t, "v2\n", readF(t, clone))
		require.FileExists(t, filepath.Join(clone, "local.md"))
	case <-time.After(5 * time.Second):
		t.Fatal("git did not finish replay after the hook was released")
	}
}

// A fresh index.lock that a live git releases moments later must delay the pull,
// not skip it. Skipping on sight turned every hook commit into a missed sync
// cycle ("git lock files detected, skipping pull" 7-16 times per 30 minutes).
func TestPullManagedRepo_WaitsForForeignIndexLock(t *testing.T) {
	t.Parallel()
	clone := behindClone(t)
	lock := filepath.Join(clone, ".git", "index.lock")
	require.NoError(t, os.WriteFile(lock, []byte("live"), 0o644))
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = os.Remove(lock)
	}()

	res := pullOnce(context.Background(), clone)

	assert.False(t, res.Skipped, "a lock released within the wait budget must not skip the pull (skip=%q)", res.SkipReason)
	assert.NoError(t, res.Err)
	assert.True(t, res.PullRan)
	assert.Equal(t, "v2\n", readF(t, clone))
}

// A lock that outlives the wait yields a busy skip and leaves the repo exactly
// as found: no pull, no rebase state, and the foreign lock file untouched.
func TestPullManagedRepo_PersistentForeignLockSkipsWithoutTouchingRepo(t *testing.T) {
	t.Parallel()
	clone := behindClone(t)
	lock := filepath.Join(clone, ".git", "index.lock")
	require.NoError(t, os.WriteFile(lock, []byte("live"), 0o644))
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	res := pullOnce(ctx, clone)

	assert.True(t, res.Skipped)
	assert.Equal(t, skipReasonLockFilesPresent, res.SkipReason)
	assert.NoError(t, res.Err)
	assert.FileExists(t, lock, "a lock held by a foreign git is never removed")
	assert.NoDirExists(t, filepath.Join(clone, ".git", "rebase-merge"))
	assert.Equal(t, "v1\n", readF(t, clone))
}

// An abandoned index.lock (older than the abandonment age) is swept before the
// pull, so a crashed git cannot block sync forever.
func TestPullManagedRepo_SweepsAbandonedIndexLock(t *testing.T) {
	t.Parallel()
	clone := behindClone(t)
	lock := filepath.Join(clone, ".git", "index.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(lock, old, old))

	res := pullOnce(context.Background(), clone)

	assert.False(t, res.Skipped, "skip=%q", res.SkipReason)
	assert.NoError(t, res.Err)
	assert.NoFileExists(t, lock)
	assert.Equal(t, "v2\n", readF(t, clone))
}

// A foreign git that grabs index.lock mid-pull and keeps it yields a busy skip,
// not a conflict-ladder abort, and the lock is left for its owner.
func TestPullManagedRepo_IndexLockMidPullPersistsSkipsBusy(t *testing.T) {
	fastForeignLockWait(t)
	clone := behindClone(t)
	require.NoError(t, os.WriteFile(filepath.Join(clone, "local.md"), []byte("l\n"), 0o644))
	out, err := runGitOut(t, clone, "add", "local.md")
	require.NoError(t, err, out)
	out, err = runGitOut(t, clone, "commit", "-m", "local")
	require.NoError(t, err, out)
	agePastFetchHead(t, clone)

	hook := "#!/bin/sh\ntouch \"$PWD/.git/index.lock\"\n" +
		"echo \"fatal: Unable to create '$PWD/.git/index.lock': File exists.\" >&2\nexit 1\n"
	require.NoError(t, fakecli.WriteFile(filepath.Join(clone, ".git", "hooks", "pre-rebase"), []byte(hook), 0o755))
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	res := pullOnce(ctx, clone)

	assert.True(t, res.Skipped)
	assert.Equal(t, skipReasonLockFilesPresent, res.SkipReason)
	assert.NoError(t, res.Err)
	assert.FileExists(t, filepath.Join(clone, ".git", "index.lock"))
	assert.NoDirExists(t, filepath.Join(clone, ".git", "rebase-merge"))
}

// git reports "Unable to create '...index.lock': File exists" when a foreign git
// grabs the lock after our pre-flight. The pull must retry once, not treat it
// as a conflict and climb to `rebase --abort`.
//
// The pre-rebase hook stands in for the foreign git: its first run fails with
// git's own lock message, its second passes.
func TestPullManagedRepo_IndexLockMidPullRetriesOnce(t *testing.T) {
	t.Parallel()
	clone := behindClone(t)
	// a local commit forces a real rebase, which is what runs pre-rebase
	require.NoError(t, os.WriteFile(filepath.Join(clone, "local.md"), []byte("l\n"), 0o644))
	out, err := runGitOut(t, clone, "add", "local.md")
	require.NoError(t, err, out)
	out, err = runGitOut(t, clone, "commit", "-m", "local")
	require.NoError(t, err, out)
	agePastFetchHead(t, clone)

	counter := filepath.Join(t.TempDir(), "runs")
	hook := "#!/bin/sh\necho x >> '" + counter + "'\n" +
		"if [ \"$(wc -l < '" + counter + "')\" -le 1 ]; then\n" +
		"  echo \"fatal: Unable to create '$PWD/.git/index.lock': File exists.\" >&2\n  exit 1\nfi\nexit 0\n"
	require.NoError(t, fakecli.WriteFile(filepath.Join(clone, ".git", "hooks", "pre-rebase"), []byte(hook), 0o755))

	res := pullOnce(context.Background(), clone)

	assert.NoError(t, res.Err, "one retry after the lock clears must succeed")
	assert.True(t, res.PullRan)
	assert.Equal(t, "v2\n", readF(t, clone))
	assert.FileExists(t, filepath.Join(clone, "local.md"), "local commit replayed")
	runs, err := os.ReadFile(counter)
	require.NoError(t, err)
	assert.Equal(t, 2, len(runs)/2, "hook ran exactly twice: first pull and the single retry")
}

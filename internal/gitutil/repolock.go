package gitutil

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/sageox/ox/internal/fileutil"
)

// RepoLockTimeout bounds how long WithRepoLock waits for a peer to release a
// managed clone. A fetch or pull on a large ledger can legitimately run for
// tens of seconds; two minutes covers that with margin while still failing a
// genuinely wedged peer fast enough that the daemon's next cycle retries.
// Callers with a tighter budget (a CLI status check) bound the context
// instead — the wait honors ctx.Done().
const RepoLockTimeout = 2 * time.Minute

// WithRepoLock serializes git operations that mutate a managed clone —
// fetch, pull, rebase, checkout, commit, push — across every ox process on
// the machine: the daemon's sync scheduler, its GC / wedge probe, its doctor
// pass, and any concurrently running CLI (ox status, ox doctor --fix, ox
// sync, session upload). ADR-030 D1.
//
// Why a lock and not the existing dedup heuristics: git writes
// .git/FETCH_HEAD with no lock of its own. Two overlapping fetches interleave
// their appends and leave two merge-eligible heads, after which
// `git pull --rebase` refuses with "Cannot rebase onto multiple branches".
// MinFetchHeadAge skips a fetch that happened *recently*; it cannot stop one
// that starts *during* another. HasLockFiles detects git's own lock files;
// FETCH_HEAD has none. Reproduced 5/5 on a real ledger (COE 2026-09-02).
//
// The lock is an advisory flock on a sidecar keyed by <clone>/.git/ox-sync
// (fileutil.LockPath puts the physical file in the OS tmpdir, so nothing is
// ever left inside the clone). flock is released by the kernel when the
// holder dies, so a crashed process cannot wedge the clone and no stale-lock
// reaper exists. It is advisory: a human running raw git in the clone does
// not take it, which is the pre-existing state of the world.
//
// Not re-entrant. A caller already inside WithRepoLock must not call it
// again for the same clone (the in-process mutex would deadlock, and the
// deadline would then surface it as ErrRepoLockBusy). Keep read-only
// plumbing (status, rev-parse, log, ls-files, show) outside the lock.
func WithRepoLock(ctx context.Context, repoPath string, fn func() error) error {
	return withRepoLockTimeout(ctx, repoPath, RepoLockTimeout, fn)
}

func withRepoLockTimeout(ctx context.Context, repoPath string, timeout time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	legacy := func() error {
		// the second lock gets only what the first left of the one acquisition
		// budget; fn itself runs with no budget of its own
		remaining := max(time.Until(deadline), time.Millisecond)
		return fileutil.WithFileLockTimeout(ctx, RepoLockTarget(repoPath), remaining, fn)
	}
	inodeLock, ok := repoInodeLockFile(repoPath)
	if !ok {
		return legacy()
	}
	// Two locks, always taken in this order. The inode lock is the one that
	// holds when processes disagree on TMPDIR (a sandboxed agent shell runs
	// ox with TMPDIR=/tmp/..., the daemon with the per-user TMPDIR) or reach
	// the clone through a symlink: the path-hashed sidecar below lands in a
	// different file for each of those, so on its own it serialized nothing
	// between them. The path-keyed lock is kept because it survives a
	// blue-green swap of .git (a new inode under the same path) and still
	// excludes binaries that predate the inode lock.
	return fileutil.WithLockFileTimeout(ctx, inodeLock, timeout, legacy)
}

// repoInodeLockFile returns the lock file inside the clone's real git dir, or
// false when the clone has no git dir to hold one (not cloned yet, a gitlink
// worktree, or a read-only fs), in which case only the path-keyed lock applies.
// The file lives under .git, so it is never tracked, listed or swept into a
// commit. Its name must not end in ".lock": RemoveAllLockFiles deletes every
// such file under .git (startup cleanup does it while holding this very lock),
// and a deleted lock file splits the lock between old and new inodes.
func repoInodeLockFile(repoPath string) (string, bool) {
	gitDir := filepath.Join(repoPath, ".git")
	info, err := os.Stat(gitDir)
	if err != nil || !info.IsDir() {
		return "", false
	}
	realGitDir, err := filepath.EvalSymlinks(gitDir)
	if err != nil {
		return "", false
	}
	return filepath.Join(realGitDir, "ox-sync.flock"), true
}

// RepoLockTarget is the path the clone's advisory lock is keyed on. Exposed
// so tests can assert two callers contend on the same sidecar.
func RepoLockTarget(repoPath string) string {
	return filepath.Join(repoPath, ".git", "ox-sync")
}

// IsRepoLockBusy reports whether err means another ox process held the
// clone for longer than RepoLockTimeout (or the caller's context expired
// while waiting). Callers treat this as "skip this cycle", never as a repo
// fault — the clone is healthy, just in use.
func IsRepoLockBusy(err error) bool {
	if err == nil {
		return false
	}
	var timeout *fileutil.ErrLockTimeout
	return errors.As(err, &timeout) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// PreCloneLockTimeout bounds how long WithPreCloneLock waits for a peer
// clone of the same target to finish. A ledger clone can legitimately run
// for minutes on a large repo (711MB observed in ox-baz5.6); the timeout is
// generous with the same reasoning as RepoLockTimeout — a legitimately slow
// peer must not be mistaken for a stuck one.
const PreCloneLockTimeout = 5 * time.Minute

// WithPreCloneLock serializes every attempt to create a git clone at
// repoPath — the phase WithRepoLock cannot cover, since it keys on
// <clone>/.git/ox-sync and that file does not exist until a clone has
// already created a .git directory. ox-baz5.6: multiple independent
// triggers (a daemon background clone retry, GC self-heal, a codedb
// indexing kickoff) can each observe the target missing and race to clone
// into the same destination concurrently — the cloneSem in sync.go bounds
// TOTAL concurrent clones but does not serialize by target path, so two
// racing triggers can both pass the exists-check and both start cloning
// into repoPath. This reproduced deterministically on a large ledger whose
// clone intermittently dropped mid-transfer, corrupting the destination on
// every retry.
//
// The lock is keyed directly on repoPath via PreCloneLockTarget (hashed by
// fileutil.LockPath into an OS-tmpdir sidecar — the same mechanism
// WithRepoLock uses), not on any file inside repoPath, since nothing there
// is guaranteed to exist yet.
func WithPreCloneLock(ctx context.Context, repoPath string, fn func() error) error {
	return fileutil.WithFileLockTimeout(ctx, PreCloneLockTarget(repoPath), PreCloneLockTimeout, fn)
}

// TryWithPreCloneLock is WithPreCloneLock for a caller that would only be
// waiting out another clone of the same path. A Ledger clone holds this lock
// for as long as its download runs, which can be many minutes, so instead of
// waiting it returns acquired=false at once, without running fn, and the
// caller reports the clone as already under way. A non-nil error with
// acquired=false means the lock could not be tried at all.
func TryWithPreCloneLock(repoPath string, fn func() error) (acquired bool, err error) {
	return fileutil.TryWithFileLock(PreCloneLockTarget(repoPath), fn)
}

// PreCloneLockTarget is the path the pre-clone lock is keyed on. Suffixed
// (not the bare repoPath) so its hash never collides with a WithRepoLock
// key for the same path, even though the two are never expected to be held
// simultaneously — WithRepoLock's key only exists once repoPath/.git does.
func PreCloneLockTarget(repoPath string) string {
	return repoPath + ".preclone-lock"
}

// IsPreCloneLockBusy reports whether err means another ox process is
// already cloning this same target — the pre-clone analog of
// IsRepoLockBusy. Callers treat this as "someone else is handling it,
// retry next cycle without escalating backoff", never as a clone fault.
func IsPreCloneLockBusy(err error) bool {
	if err == nil {
		return false
	}
	var timeout *fileutil.ErrLockTimeout
	return errors.As(err, &timeout) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

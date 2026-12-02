// Package gitutil provides shared git safety primitives used by both the daemon
// (pull/fetch) and CLI (push/commit) code paths.
package gitutil

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// MinFetchHeadAge is the minimum age of FETCH_HEAD before we'll fetch again.
// Prevents redundant fetches if another process fetched recently.
const MinFetchHeadAge = 30 * time.Second

// knownLockFiles are git lock files that indicate a crashed or in-progress git process.
var knownLockFiles = []string{
	"index.lock",
	"shallow.lock",
	"config.lock",
	"HEAD.lock",
	"info/sparse-checkout.lock",
}

// SparseCheckoutLockAge is how old info/sparse-checkout.lock must be before it
// counts as abandoned. The lock has no owner PID, and a sparse-checkout on a
// very large checkout can legitimately hold it for many minutes while it rewrites
// the working tree, so the five-minute StaleLockAge would displace a live writer.
// It is still far shorter than AbandonedLockAge: the holder never waits on the
// network, so a lock this old is a crash.
const SparseCheckoutLockAge = 30 * time.Minute

// lockMinAge overrides the ownerless-lock age threshold for locks whose holder
// has a known, bounded lifetime shorter than AbandonedLockAge.
var lockMinAge = map[string]time.Duration{
	"info/sparse-checkout.lock": SparseCheckoutLockAge,
}

// knownLockGlobs are lock-file patterns whose exact name isn't predictable.
// git writes .git/next-index-<pid>.lock while rebuilding the index; a process
// killed mid-write leaves one behind, and because the pid varies it can never
// be enumerated in knownLockFiles.
//
// Deliberately NOT a broad "*.lock": that would sweep packed-refs.lock and
// ref-transaction locks, which belong to operations we must not interfere with.
var knownLockGlobs = []string{
	"next-index-*.lock",
}

// lockFilesIn returns the .git-relative names of every lock file present,
// covering both the fixed names and the pid-suffixed globs. Shared by
// HasLockFiles and RemoveStaleLockFiles so the two can never drift — a lock
// that one detects but the other cannot clear is a permanent wedge, which is
// exactly how a ledger sat blocked for three months on a stray
// next-index-13088.lock.
func lockFilesIn(gitDir string) []string {
	var found []string
	for _, lock := range knownLockFiles {
		if _, err := os.Stat(filepath.Join(gitDir, lock)); err == nil {
			found = append(found, lock)
		}
	}
	for _, pattern := range knownLockGlobs {
		matches, err := filepath.Glob(filepath.Join(gitDir, pattern))
		if err != nil {
			continue // malformed pattern — treat as no match
		}
		for _, m := range matches {
			found = append(found, filepath.Base(m))
		}
	}
	return found
}

// HasLockFiles checks .git/ for stale lock files that block git operations.
// Returns the names of lock files found (empty slice = safe to proceed).
func HasLockFiles(gitDir string) []string {
	return lockFilesIn(gitDir)
}

// WaitForLockFiles polls until gitDir holds no lock files, the budget elapses,
// or ctx ends, and returns whatever lock files remain (nil when clear). It never
// removes anything: a lock held by a live git is not ours to touch.
func WaitForLockFiles(ctx context.Context, gitDir string, budget time.Duration) []string {
	deadline := time.NewTimer(budget)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		locks := lockFilesIn(gitDir)
		if len(locks) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return locks
		case <-deadline.C:
			return lockFilesIn(gitDir)
		case <-tick.C:
		}
	}
}

// IsIndexLockContention reports whether git output says another process holds
// a lock file ("Unable to create '.../index.lock': File exists"). It marks a
// busy repo, never a conflict.
func IsIndexLockContention(output string) bool {
	return strings.Contains(output, "Unable to create") && strings.Contains(output, ".lock': File exists")
}

// lockOwnerPID extracts the owning process ID from a lock filename that encodes
// one. Today that is only git's next-index-<pid>.lock.
//
// Returns ok=false for locks that carry no owner information. git's index.lock
// is the canonical example: it IS the lock (its content is the partially-written
// index, not metadata), so there is no owner to interrogate and age is the only
// signal available. That is a property of git's on-disk format, not a shortcut.
func lockOwnerPID(lockName string) (int, bool) {
	const prefix, suffix = "next-index-", ".lock"
	if !strings.HasPrefix(lockName, prefix) || !strings.HasSuffix(lockName, suffix) {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(lockName, prefix), suffix))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// processAlive reports whether pid names a running process.
//
// Biased toward reporting "alive": a false positive merely leaves a lock in
// place (recoverable — the next sweep retries), while a false negative deletes a
// lock a live git still holds, which can corrupt the index and lose uncommitted
// work. Ambiguity therefore resolves to alive.
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false // Windows: the process does not exist
	}
	if runtime.GOOS == "windows" {
		// FindProcess succeeding is as much as we can cheaply establish here,
		// and the conservative reading is "still running".
		return true
	}
	// Unix: FindProcess always succeeds, so probe with signal 0.
	err = proc.Signal(syscall.Signal(0))
	switch {
	case err == nil:
		return true
	case errors.Is(err, os.ErrPermission):
		return true // alive, just owned by another user
	default:
		return false // ESRCH — no such process
	}
}

// StaleLockAge is how old a git lock file must be before we consider it abandoned.
// Git operations normally hold locks for milliseconds to a few seconds, but a slow
// git pull --rebase on a large repo over a poor network can hold index.lock for
// several minutes. 5 minutes is conservative enough to cover legitimate operations
// while still recovering from crashed processes.
const StaleLockAge = 5 * time.Minute

// AbandonedLockAge is how old an OWNERLESS lock (index.lock, shallow.lock,
// config.lock, HEAD.lock) must be before it is treated as abandoned.
//
// Much longer than StaleLockAge on purpose. Those files carry no PID, so there
// is no owner to probe and age is the only signal — and five minutes is not a
// safe bound: a slow `git pull --rebase` on a large repo over a bad network can
// legitimately hold the index longer than that, and deleting the lock would
// admit a second writer and risk index corruption or lost uncommitted work.
//
// No index operation stays live for an hour. A lock that old is a crash, which
// is the case worth recovering from — the real incident was a
// next-index-<pid>.lock plus an index.lock sitting untouched for three months.
const AbandonedLockAge = 1 * time.Hour

// beforeLockRemoveHook runs between inspecting a lock and re-checking its identity
// for removal. Tests use it to replace the lock the way a live writer would.
var beforeLockRemoveHook func(path string)

// RemoveStaleLockFiles removes git lock files older than StaleLockAge.
// Safe to call at daemon startup or before pull operations — only removes
// files that no running git process could still be holding.
// Returns the names of files removed and any removal errors encountered.
func RemoveStaleLockFiles(gitDir string) (removed []string, errs []error) {
	for _, lock := range lockFilesIn(gitDir) {
		path := filepath.Join(gitDir, lock)
		info, err := os.Stat(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("stat %s: %w", lock, err))
			}
			continue
		}
		age := time.Since(info.ModTime())
		if pid, ok := lockOwnerPID(lock); ok {
			// Owner is knowable: liveness decides, and it overrides age
			// entirely. A live owner means the lock is legitimately held no
			// matter how old it is — removing it could let a second writer
			// scribble over the index mid-write.
			if processAlive(pid) {
				continue
			}
			if age < StaleLockAge {
				continue // owner is gone, but give a just-exited process room
			}
		} else if minAge, ok := lockMinAge[lock]; ok {
			if age < minAge {
				continue
			}
		} else if age < AbandonedLockAge {
			// Ownerless lock. git's index.lock IS the lock — no PID to probe —
			// so age is the only available signal, and it is a weak one: a slow
			// legitimate operation CAN hold the index past StaleLockAge. Require
			// a threshold no plausible index operation reaches before assuming
			// abandonment, so a live writer is never displaced.
			continue
		}
		// A live writer may have replaced the lock since it was inspected (unlink
		// plus recreate under the same name). Re-stat and remove only the exact
		// file judged abandoned: same inode, same mtime, same size.
		if beforeLockRemoveHook != nil {
			beforeLockRemoveHook(path)
		}
		current, err := os.Stat(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("re-stat %s: %w", lock, err))
			}
			continue
		}
		if !os.SameFile(info, current) || !current.ModTime().Equal(info.ModTime()) || current.Size() != info.Size() {
			continue // replaced by a live writer; leave it alone
		}
		if err := os.Remove(path); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", lock, err))
		} else {
			removed = append(removed, lock)
		}
	}
	return removed, errs
}

// StaleTmpPackAge is how long a temporary pack file must go unwritten before
// RemoveStaleTmpPacks treats it as left behind. git writes a fetch's tmp_pack_*
// as the data arrives, so an hour without a write is a fetch that ended
// without finishing, or one stalled for that long.
const StaleTmpPackAge = time.Hour

// fetchTmpPrefixes name the temporary files git writes in objects/pack while
// it receives a pack: the pack, its index and its reverse index. git renames
// them into place only once they are complete.
var fetchTmpPrefixes = []string{"tmp_pack_", "tmp_idx_", "tmp_rev_"}

// RemoveStaleTmpPacks removes the temporary files a failed fetch leaves in
// gitDir/objects/pack, once nothing has written to them for StaleTmpPackAge,
// and returns their names and the bytes they held. A fetch that fails, as one
// does on a full disk, leaves its tmp_pack_* holding every byte written so far,
// and git removes it only in prune or gc once it is older than gc.pruneExpire,
// two weeks by default.
//
// Removing one cannot lose data: until git renames a temporary pack into
// place, its objects are still where they came from, the server for a fetch
// or the existing packs for a repack. It removes only regular files directly
// inside objects/pack, and refuses to look when .git, objects or objects/pack
// is not a real directory, so a symbolic link cannot point it outside the
// clone. It takes no lock: callers hold the clone's repo lock so that no ox
// git operation in it is writing one.
func RemoveStaleTmpPacks(gitDir string) (removed []string, freed int64, errs []error) {
	packDir := filepath.Join(gitDir, "objects", "pack")
	for _, dir := range []string{gitDir, filepath.Dir(packDir), packDir} {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, nil
		}
		if err == nil && !info.IsDir() {
			err = errors.New("not a real directory")
		}
		if err != nil {
			return nil, 0, []error{fmt.Errorf("%s: %w", dir, err)}
		}
	}
	entries, err := os.ReadDir(packDir)
	if err != nil {
		return nil, 0, []error{fmt.Errorf("read %s: %w", packDir, err)}
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !slices.ContainsFunc(fetchTmpPrefixes, func(prefix string) bool {
			return strings.HasPrefix(entry.Name(), prefix)
		}) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("stat %s: %w", entry.Name(), err))
			}
			continue
		}
		if time.Since(info.ModTime()) < StaleTmpPackAge {
			continue
		}
		if err := os.Remove(filepath.Join(packDir, entry.Name())); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("remove %s: %w", entry.Name(), err))
			}
			continue
		}
		removed = append(removed, entry.Name())
		freed += info.Size()
	}
	return removed, freed, errs
}

// RemoveAllLockFiles removes every *.lock file under gitDir, whatever its age
// or the PID it names, including the ref and packed-refs locks
// RemoveStaleLockFiles never touches. Call it only when no git process can
// hold one: the locks were left by a machine that has gone away, and no ox
// process on this machine runs git in the clone yet.
func RemoveAllLockFiles(gitDir string) (removed []string, errs []error) {
	root, err := os.OpenRoot(gitDir)
	if err != nil {
		return nil, []error{err}
	}
	defer root.Close()
	// The callback never returns an error, so WalkDir's own result is nil.
	_ = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".lock") {
			return nil
		}
		if err := root.Remove(filepath.FromSlash(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove %s: %w", path, err))
		} else if err == nil {
			removed = append(removed, path)
		}
		return nil
	})
	return removed, errs
}

// IsRebaseInProgress checks whether the repo is stuck in a broken rebase state.
// Returns true if .git/rebase-merge or .git/rebase-apply exists.
func IsRebaseInProgress(repoPath string) bool {
	gitDir := filepath.Join(repoPath, ".git")
	for _, dir := range []string{"rebase-merge", "rebase-apply"} {
		if _, err := os.Stat(filepath.Join(gitDir, dir)); err == nil {
			return true
		}
	}
	return false
}

// RebaseAge returns how long a rebase has been in progress, based on the
// mtime of the .git/rebase-merge or .git/rebase-apply directory. The bool is
// false if no rebase is in progress (age is then meaningless).
//
// Used to distinguish a transient, in-flight rebase (seconds old — leave it
// alone) from a genuinely wedged one abandoned by a prior crash or a rebase
// that stopped at an "edit"/conflict and was never continued (minutes/days
// old — safe to auto-recover). A fresh rebase that the daemon's own pull just
// started must NOT be aborted out from under itself.
func RebaseAge(repoPath string) (time.Duration, bool) {
	gitDir := filepath.Join(repoPath, ".git")
	for _, dir := range []string{"rebase-merge", "rebase-apply"} {
		p := filepath.Join(gitDir, dir)
		info, err := os.Stat(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // this backend's dir is absent; check the other
			}
			// A genuine stat failure (permission, I/O) is NOT proof the repo is
			// clean. Treat it conservatively as an in-progress rebase so the
			// caller skips rather than pulling on a possibly-wedged repo, and
			// report it as fresh (age 0) so we never auto-abort on a guess.
			return 0, true
		}
		// Use the OLDEST mtime among the dir and its entries. The rebase
		// metadata files are written once at rebase start and not rewritten
		// while it sits stuck, but a partial/failed `rebase --abort` can bump
		// the directory's own mtime to "now". Keying off the oldest entry keeps
		// a wedge stuck after a failed abort reading as stale on the next cycle,
		// instead of masking it as "fresh" for another staleRebaseThreshold.
		oldest := info.ModTime()
		if entries, derr := os.ReadDir(p); derr == nil {
			for _, e := range entries {
				if fi, ferr := e.Info(); ferr == nil && fi.ModTime().Before(oldest) {
					oldest = fi.ModTime()
				}
			}
		}
		return time.Since(oldest), true
	}
	return 0, false
}

// IsSafeForGitOps checks lock files and unfinished Git operations before
// automatic writes. Returns nil if safe to proceed, or why the repo is blocked.
func IsSafeForGitOps(repoPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), inspectTimeout)
	defer cancel()
	gitDir := filepath.Join(repoPath, ".git")
	if info, err := os.Stat(gitDir); err == nil && !info.IsDir() {
		// Explicitly configured checkouts can be linked worktrees. All state
		// checks must use their Git directory, not the .git pointer file.
		gitDir, err = RunGit(ctx, repoPath, "rev-parse", "--absolute-git-dir")
		if err != nil {
			return fmt.Errorf("resolve git directory: %w", err)
		}
	}

	// Sweep abandoned locks before reporting them as blocking. Without this the
	// push path is asymmetric with the pull path (which already sweeps before
	// every pull), so a lock left by a crashed git blocks every future push
	// forever with no self-heal. Gated on StaleLockAge, so a lock held by a
	// live git process is never touched.
	if removed, errs := RemoveStaleLockFiles(gitDir); len(removed) > 0 || len(errs) > 0 {
		slog.Info("git lock sweep", "repo", repoPath, "removed", strings.Join(removed, ","), "errors", len(errs))
	}

	if locks := HasLockFiles(gitDir); len(locks) > 0 {
		return fmt.Errorf("git lock files detected: %s (remove stale locks or wait for in-progress operation)", strings.Join(locks, ", "))
	}

	// A resolved index can still belong to an unfinished operation. Unlike
	// git commit, commit-tree would leave its markers blocking later writes.
	for _, op := range []struct{ marker, name string }{
		{"rebase-merge", "rebase"},
		{"rebase-apply", "rebase"},
		{"MERGE_HEAD", "merge"},
		{"CHERRY_PICK_HEAD", "cherry-pick"},
		{"REVERT_HEAD", "revert"},
		{"sequencer", "cherry-pick or revert"},
	} {
		_, err := os.Stat(filepath.Join(gitDir, op.marker))
		present := err == nil
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect git state: %w", err)
		}
		if !present && (op.marker == "CHERRY_PICK_HEAD" || op.marker == "REVERT_HEAD") {
			// These refs can live in reftable instead of individual files.
			tip, err := branchTip(ctx, repoPath, op.marker)
			if err != nil {
				return fmt.Errorf("inspect git operation: %w", err)
			}
			present = tip != ""
		}
		if present {
			if op.name == "rebase" {
				return fmt.Errorf("repo in broken rebase state (run 'git rebase --abort' in %s)", repoPath)
			}
			if op.marker == "sequencer" {
				return fmt.Errorf("repo has a %s in progress in %s; finish or abort it", op.name, repoPath)
			}
			return fmt.Errorf("repo has a %s in progress in %s; finish or abort it, or run 'ox doctor --fix'", op.name, repoPath)
		}
	}

	return nil
}

// StripLFSConfig removes lfs.repositoryformatversion from local git config.
// This config is set by git-lfs when filter.lfs.required=true is global, but
// it causes HTTP 403 on push to GitLab when the server-side ALB doesn't
// expect LFS-aware clients. Safe to call on any repo — no-op if not set.
func StripLFSConfig(repoPath string) {
	configPath := filepath.Join(repoPath, ".git", "config")
	if _, err := os.Stat(configPath); err != nil {
		return
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		return
	}

	content := string(data)
	if !strings.Contains(content, "[lfs]") {
		return
	}

	// remove the [lfs] section and its contents
	var lines []string
	inLFS := false
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "[lfs]" {
			inLFS = true
			continue
		}
		if inLFS {
			if strings.HasPrefix(trimmed, "[") {
				inLFS = false
			} else {
				continue
			}
		}
		lines = append(lines, line)
	}

	cleaned := strings.Join(lines, "\n")
	if cleaned != content {
		_ = os.WriteFile(configPath, []byte(cleaned), 0644)
	}
}

// FetchHeadAge returns how long ago a SUCCESSFUL fetch last wrote FETCH_HEAD.
// Returns (0, false) if FETCH_HEAD doesn't exist, can't be read, or is empty.
//
// The empty case is not a corner case, it is the failure case: git truncates
// FETCH_HEAD before contacting the remote, so a fetch that fails — DNS down,
// remote gone — leaves a zero-byte file with a fresh mtime. Callers use this
// age to skip a "recent" fetch, so counting that file made a failed fetch
// suppress the retry that would have recovered, and the resulting skip is
// reported to the caller as a successful sync.
//
// A successful fetch always writes at least one ref line, including when the
// repo is already up to date, so non-empty is a sound success signal. Treating
// empty as "no fetch" errs toward fetching again, which is the safe direction:
// a redundant fetch costs one round trip, a false skip costs correctness.
func FetchHeadAge(repoPath string) (time.Duration, bool) {
	fetchHead := filepath.Join(repoPath, ".git", "FETCH_HEAD")
	info, err := os.Stat(fetchHead)
	if err != nil {
		return 0, false
	}
	if info.Size() == 0 {
		return 0, false
	}
	return time.Since(info.ModTime()), true
}

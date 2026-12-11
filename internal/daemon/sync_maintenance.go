package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/paths"
)

const (
	managedPackThreshold = 50
	repackCooldown       = time.Hour
	repackTimeout        = 45 * time.Second
	maxRepackBytes       = 2 << 30
	repackMarker         = "ox-last-repack-attempt"
)

// scheduleManagedRepack is called only after a successful managed pull has
// released its repo lock. Reuse the scheduler's GC slot, shutdown drain and
// inherited background priority. There is no queue of deferred repacks.
func (s *SyncScheduler) scheduleManagedRepack(repo string) {
	if s.ctx == nil || s.ctx.Err() != nil || !managedRepackPath(repo) ||
		!enoughPacks(repo, managedPackThreshold) || !atomic.CompareAndSwapInt32(&s.gcInProgress, 0, 1) {
		return
	}
	if !s.addClone() {
		atomic.StoreInt32(&s.gcInProgress, 0)
		return
	}
	go func() {
		defer s.cloneWg.Done()
		defer atomic.StoreInt32(&s.gcInProgress, 0)
		ctx, cancel := context.WithTimeout(s.ctx, repackTimeout)
		defer cancel()
		start := time.Now()
		ran, err := repackManaged(ctx, repo, managedPackThreshold)
		if err != nil {
			s.logger.Warn("managed repack deferred", "path", repo, "elapsed", time.Since(start), "error", err)
		} else if ran {
			s.logger.Info("managed repack completed", "path", repo, "elapsed", time.Since(start))
		}
	}()
}

// Limit writes to physical endpoint/{ledgers,teams}/id directories. Reject
// redirected object stores, worktree links and symlinks under the data root.
func managedRepackPath(repo string) bool {
	if !filepath.IsAbs(repo) || filepath.Clean(repo) != repo || isGCStagingPath(repo) {
		return false
	}
	root := paths.DataDir()
	rel, err := filepath.Rel(root, repo)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 3 || (parts[1] != "ledgers" && parts[1] != "teams") {
		return false
	}
	for _, name := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_CONFIG", "GIT_QUARANTINE_PATH"} {
		if _, set := os.LookupEnv(name); set {
			return false
		}
	}
	dir := root
	for _, part := range append(parts, ".git", "objects", "pack") {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

func enoughPacks(repo string, threshold int) bool {
	entries, err := os.ReadDir(filepath.Join(repo, ".git", "objects", "pack"))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".pack") && entry.Type().IsRegular() {
			threshold--
			if threshold == 0 {
				return true
			}
		}
	}
	return false
}

// repackManaged never steals a stale lock, expires objects, or runs on
// the pull's critical path. The deadline includes time waiting for peers.
func repackManaged(ctx context.Context, repo string, threshold int) (bool, error) {
	if ctx.Err() != nil || !managedRepackPath(repo) {
		return false, nil
	}
	lockPath := filepath.Clean(repo) + ".gc-lock"
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer releaseGCLock(lock, lockPath)

	ran := false
	err = gitutil.WithRepoLock(ctx, repo, func() error {
		gitDir := filepath.Join(repo, ".git")
		if ctx.Err() != nil || !managedRepackPath(repo) || gitutil.IsRebaseInProgress(repo) || len(gitutil.HasLockFiles(gitDir)) > 0 {
			return nil
		}
		for _, file := range []string{"gc.pid", "objects/maintenance.lock", "objects/info/alternates", "commondir"} {
			if _, err := os.Lstat(filepath.Join(gitDir, file)); !errors.Is(err, os.ErrNotExist) {
				return nil
			}
		}
		// git repack does not use gc.log.lock. Respect a recent writer but
		// leave an abandoned auto-GC log lock in place and work around it.
		if logLock, err := os.Lstat(filepath.Join(gitDir, "gc.log.lock")); err == nil {
			if !logLock.Mode().IsRegular() || time.Since(logLock.ModTime()) < gitutil.AbandonedLockAge {
				return nil
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		marker := filepath.Join(gitDir, repackMarker)
		info, markerErr := os.Lstat(marker)
		if markerErr == nil {
			if !info.Mode().IsRegular() || time.Since(info.ModTime()) < repackCooldown {
				return nil
			}
		} else if !errors.Is(markerErr, os.ErrNotExist) {
			return markerErr
		}

		if !enoughPacks(repo, threshold) {
			return nil
		}
		// A global opt-out alone does not opt a clone in. The managed-clone
		// policy must be installed locally and be effective in this process.
		// Read config directly. A managed-command wrapper can inject
		// -c maintenance.auto=false and mask an effective override (#2120).
		// git config --get only reads configuration, with no child jobs.
		for _, args := range [][]string{
			{"--git-dir=.git", "config", "--local", "--bool", "--get", "maintenance.auto"},
			{"--git-dir=.git", "config", "--bool", "--get", "maintenance.auto"},
		} {
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir = repo
			if value, err := cmd.Output(); err != nil || strings.TrimSpace(string(value)) != "false" {
				return nil
			}
		}
		// Record attempts before counting objects so even oversized clones
		// avoid repeated scans. Never follow an existing link.
		if markerErr == nil {
			if err := os.Remove(marker); err != nil {
				return err
			}
		}
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		counts, err := gitutil.RunGit(ctx, repo, "--git-dir=.git", "count-objects", "-v")
		if err != nil {
			return err
		}
		if !repackFits(counts, repackFreeBytes(gitDir)) {
			return nil
		}

		ran = true
		return gitutil.RepackLocal(ctx, repo)
	})
	return ran, err
}

// count-objects -v reports KiB. Reserve room for two copies and 512 MiB
// of other activity. Oversized clones need the separate recovery path.
func repackFits(counts string, free uint64) bool {
	var seen int
	var total uint64
	for line := range strings.SplitSeq(counts, "\n") {
		key, value, _ := strings.Cut(line, ": ")
		if key != "size" && key != "size-pack" {
			continue
		}
		n, err := strconv.ParseUint(value, 10, 64)
		if err != nil || n > maxRepackBytes/1024 {
			return false
		}
		total += n * 1024
		seen++
	}
	return seen == 2 && total <= maxRepackBytes && free >= 2*total+(512<<20)
}

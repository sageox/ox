package gitutil

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sageox/ox/internal/fileutil"
)

// parkedAutostashFile, under .git, names the one stash entry still to be put
// back. It is on disk so that a daemon killed in between still finishes the job.
const parkedAutostashFile = "ox-parked-autostash"

// WatchAutostash must be called right before a pull or rebase with --autostash,
// and the returned function right after it.
//
// When git cannot re-apply the autostash at all (another git process holds
// index.lock, or a file is in the way), it stores the entry in the stash list
// and still exits 0. Every local change is then gone from the clone, with no
// conflict to see: staged session files and murmurs stayed there for weeks. The
// returned function notices that and puts the changes back; if it cannot yet,
// RepairClone tries again on the next pull or push.
func WatchAutostash(ctx context.Context, repoPath string, logger *slog.Logger) (putBack func()) {
	// the pull may use up ctx, and this has to run most of all then
	ctx = context.WithoutCancel(ctx)
	before, err := ListStashes(ctx, repoPath)
	if err != nil {
		// an old entry would look like this pull's, and must not be applied
		logger.Warn("cannot watch for parked local changes during this pull", "repo", repoPath, "error", err)
		return func() {}
	}
	return func() {
		entries, err := ListStashes(ctx, repoPath)
		if err != nil {
			logger.Warn("could not check for parked local changes after the pull", "repo", repoPath, "error", err)
			return
		}
		// Only git's own entry: one a person stashed meanwhile is not the pull's,
		// and putting it back could publish work they set aside.
		known := map[string]bool{}
		for _, e := range before {
			known[e.SHA] = true
		}
		i := slices.IndexFunc(entries, func(e StashEntry) bool { return e.Subject == "autostash" && !known[e.SHA] })
		if i < 0 {
			return
		}
		after := entries[i].SHA
		if conflicted, err := HasUnmergedEntries(ctx, repoPath); err == nil && conflicted {
			return // applied, with conflicts: ResolveAutostashConflicts owns those
		}
		pending := filepath.Join(repoPath, ".git", parkedAutostashFile)
		if err := fileutil.AtomicWriteBytes(pending, []byte(after+"\n"), 0o600); err != nil {
			logger.Error("local changes are parked in the stash and could not be recorded for recovery", "repo", repoPath, "stash", after, "error", err)
		}
		if _, err := restoreParkedAutostash(ctx, repoPath, after, logger); err != nil {
			logger.Warn("local changes are parked in the stash; the next sync retries", "repo", repoPath, "stash", after, "error", err)
		}
	}
}

// stashTip returns the newest stash entry, or "" if there is none.
func stashTip(ctx context.Context, repoPath string) (string, error) {
	out, err := RunGit(ctx, repoPath, "rev-parse", "-q", "--verify", "refs/stash")
	if err != nil && !gitSaysNo(err) {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// restorePendingAutostash finishes what WatchAutostash could not.
func restorePendingAutostash(ctx context.Context, repoPath, gitDir string, logger *slog.Logger) (bool, error) {
	data, err := os.ReadFile(filepath.Join(gitDir, parkedAutostashFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return restoreParkedAutostash(ctx, repoPath, strings.TrimSpace(string(data)), logger)
}

func restoreParkedAutostash(ctx context.Context, repoPath, sha string, logger *slog.Logger) (bool, error) {
	pending := filepath.Join(repoPath, ".git", parkedAutostashFile)
	if _, err := RunGit(ctx, repoPath, "rev-parse", "-q", "--verify", sha+"^{commit}"); err != nil {
		if !gitSaysNo(err) {
			return false, err
		}
		return false, os.Remove(pending) // dropped by hand: nothing left to restore
	}
	if IsRebaseInProgress(repoPath) {
		return false, nil // the tree is not the one these changes belong on yet
	}
	// fail before touching a file, rather than halfway, when the index is busy
	if _, err := os.Stat(filepath.Join(repoPath, ".git", "index.lock")); err == nil {
		return false, errors.New("another git process holds index.lock")
	}
	// --index puts back what was staged as well as the worktree. Where that is
	// impossible the worktree alone comes back and the entry, now the only copy
	// of the staged version, stays in the stash list.
	_, applyErr := RunGit(ctx, repoPath, "stash", "apply", "--index", "--quiet", sha)
	both := applyErr == nil
	if !both {
		_, applyErr = RunGit(ctx, repoPath, "stash", "apply", "--quiet", sha)
	}
	if applyErr == nil {
		if tip, err := stashTip(ctx, repoPath); both && err == nil && tip == sha { // never drop somebody else's entry
			if _, err := RunGit(ctx, repoPath, "stash", "drop", "--quiet"); err != nil {
				logger.Debug("could not drop the restored autostash", "repo", repoPath, "error", err)
			}
		}
		logger.Warn("put back local changes that git had parked in the stash", "repo", repoPath, "stash", sha)
		return true, os.Remove(pending)
	}
	conflicted, err := HasUnmergedEntries(ctx, repoPath)
	if err != nil {
		return false, err
	}
	var left []string
	if !conflicted {
		// A newer copy of one file blocks the whole entry. Put back every file
		// that can be; the entry itself stays in the stash list.
		if left, err = restoreUnblocked(ctx, repoPath, sha); err != nil {
			return false, errors.Join(applyErr, err)
		}
	}
	// No retry for what is left: it would bring back files deleted since. The
	// doctor check for stranded stashes keeps pointing at the entry.
	if len(left) > 0 {
		logger.Warn("some parked local changes could not be put back and remain only in the stash list", "repo", repoPath, "stash", sha, "files", strings.Join(left, ","))
	} else {
		logger.Warn("put back parked local changes; the original stays in the stash list", "repo", repoPath, "stash", sha, "conflicted", conflicted)
	}
	return true, os.Remove(pending)
}

// restoreUnblocked writes the files sha added that the worktree lacks, and the
// edits of tracked files that nothing has touched since. It returns the paths it
// had to leave.
func restoreUnblocked(ctx context.Context, repoPath, sha string) (left []string, err error) {
	out, err := cleanGitOutput(ctx, repoPath, "diff", "--name-status", "--no-renames", "-z", sha+"^1", sha)
	if err != nil {
		return nil, fmt.Errorf("list parked files: %w", err)
	}
	fields := splitNUL(out)
	for i := 0; i+1 < len(fields); i += 2 {
		status, path := fields[i], fields[i+1]
		full := filepath.Join(repoPath, filepath.FromSlash(path))
		var free bool
		switch status {
		case "A":
			_, statErr := os.Lstat(full)
			free = errors.Is(statErr, os.ErrNotExist)
		case "M":
			// HEAD still holds what the edit was made to, and neither the index
			// nor the worktree differs from HEAD: a deliberate revert to the old
			// content is an edit too
			if free, err = allUnchanged(ctx, repoPath, path, []string{sha + "^1", "HEAD"}, []string{"--cached", "HEAD"}, []string{"HEAD"}); err != nil {
				return nil, err
			}
		}
		mode, err := parkedFileMode(ctx, repoPath, sha, path, status)
		if err != nil {
			return nil, err
		}
		if !free || mode == 0 {
			left = append(left, path)
			continue
		}
		if err := refuseSymlinks(repoPath, full); err != nil {
			return nil, err
		}
		data, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", sha+":"+path)
		if err != nil {
			return nil, fmt.Errorf("read parked %s: %w", path, err)
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return nil, err
		}
		if err := fileutil.AtomicWriteBytes(full, data, mode); err != nil {
			return nil, err
		}
		if status == "A" {
			if _, err := RunGit(ctx, repoPath, "--literal-pathspecs", "add", "--sparse", "--force", "--", path); err != nil {
				return nil, err
			}
		}
	}
	return left, nil
}

// allUnchanged reports whether path is the same in every one of comparisons,
// each the arguments of one `git diff`.
func allUnchanged(ctx context.Context, repoPath, path string, comparisons ...[]string) (bool, error) {
	for _, c := range comparisons {
		args := append([]string{"--literal-pathspecs", "diff", "--quiet"}, c...)
		if _, err := RunGit(ctx, repoPath, append(args, "--", path)...); err != nil {
			if gitSaysNo(err) {
				return false, nil
			}
			return false, err
		}
	}
	return true, nil
}

// parkedFileMode returns the permissions path has in sha, or 0 if it is not a
// regular file there.
func parkedFileMode(ctx context.Context, repoPath, sha, path, status string) (os.FileMode, error) {
	if status == "D" {
		return 0, nil
	}
	out, err := cleanGitOutput(ctx, repoPath, "--literal-pathspecs", "ls-tree", "-z", sha, "--", path)
	if err != nil {
		return 0, fmt.Errorf("read the mode of parked %s: %w", path, err)
	}
	// not --format, which git 2.34 (Ubuntu 22.04) lacks
	mode, _, _ := strings.Cut(string(out), " ")
	switch mode {
	case "100644":
		return 0o644, nil
	case "100755":
		return 0o755, nil
	}
	return 0, nil
}

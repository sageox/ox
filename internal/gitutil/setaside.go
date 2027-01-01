package gitutil

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sageox/ox/internal/fileutil"
)

// SetAsideDir, relative to a managed clone's root, holds local file versions ox
// could not merge with the team's. It sits under .sageox/cache because that
// directory is never committed and survives a re-clone.
//
// This is what lets recovery always finish. A conflict nobody can merge used to
// stop the whole clone until a person ran git in it, and every session recorded
// meanwhile stayed on that machine. Keeping one file's local version here and
// letting the clone carry on loses nothing and costs one review.
const SetAsideDir = ".sageox/cache/set-aside"

// refuseSymlinks returns an error if any part of path below root is a symlink.
// Parts that do not exist yet are fine.
func refuseSymlinks(root, path string) error {
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("%s is not inside %s", path, root)
	}
	if rel == "." {
		return nil // the clone itself may be a symlink: a person may have moved it
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		root = filepath.Join(root, part)
		info, err := os.Lstat(root)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through the symlink %s", root)
		}
	}
	return nil
}

// setAsideFile is one local version to keep. Exactly one of data and moveFrom
// is used: moveFrom renames a file or directory out of the worktree.
type setAsideFile struct {
	path     string // repo-relative, slash-separated
	data     []byte
	moveFrom string
}

// setAside stores files under a dated folder in SetAsideDir and returns that
// folder. The name depends only on the content, so a repair that is retried
// after failing half way reuses its folder instead of piling up copies.
func setAside(repoPath, reason string, files []setAsideFile) (string, error) {
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	sum := sha256.New()
	for _, f := range files {
		fmt.Fprintf(sum, "%s\x00%d\x00", f.path, len(f.data))
		sum.Write(f.data)
		if f.moveFrom != "" {
			// moved content is not read, so its identity is its modification time
			if info, err := os.Lstat(f.moveFrom); err == nil {
				fmt.Fprintf(sum, "%d\x00%d\x00", info.ModTime().UnixNano(), info.Size())
			}
		}
	}
	root := filepath.Join(repoPath, filepath.FromSlash(SetAsideDir))
	dir := filepath.Join(root, time.Now().UTC().Format("2006-01-02")+"-"+reason+"-"+hex.EncodeToString(sum.Sum(nil))[:12])
	// A legacy clone can hold live symlinks a teammate committed, and this runs
	// before the daemon neutralizes them.
	if err := refuseSymlinks(repoPath, filepath.Join(root, ".gitignore")); err != nil {
		return "", fmt.Errorf("set-aside folder: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create set-aside folder: %w", err)
	}
	// An older clone's .gitignore may not cover .sageox/cache.
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*\n"), 0o600); err != nil {
		return "", fmt.Errorf("protect set-aside folder: %w", err)
	}
	for _, f := range files {
		rel := filepath.FromSlash(f.path)
		if !filepath.IsLocal(rel) {
			return "", fmt.Errorf("refusing to set aside %q: not inside the clone", f.path)
		}
		dst := filepath.Join(dir, rel)
		if err := refuseSymlinks(repoPath, dst); err != nil {
			return "", fmt.Errorf("set aside %s: %w", f.path, err)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return "", fmt.Errorf("set aside %s: %w", f.path, err)
		}
		var err error
		if f.moveFrom != "" {
			err = os.Rename(f.moveFrom, dst)
		} else {
			err = os.WriteFile(dst, f.data, 0o600)
		}
		if err != nil {
			return "", fmt.Errorf("set aside %s: %w", f.path, err)
		}
	}
	return dir, nil
}

// ListSetAside returns the set-aside folders in a clone, oldest first.
func ListSetAside(repoPath string) ([]string, error) {
	root := filepath.Join(repoPath, filepath.FromSlash(SetAsideDir))
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, filepath.Join(root, e.Name()))
		}
	}
	return dirs, nil
}

// SetAsideUntrackedInTheWay moves local untracked files that stand where
// upstream adds one. git refuses the whole pull over a single such file
// ("untracked working tree files would be overwritten"), on every later pull
// too. A session's metadata is merged back into the incoming copy by the
// returned restore function, which the caller runs once the pull has landed;
// everything else stays in the set-aside folder.
// The caller must hold WithRepoLock.
func SetAsideUntrackedInTheWay(ctx context.Context, repoPath, upstream string, logger *slog.Logger) (restore func(), err error) {
	restore = func() {}
	out, err := cleanGitOutput(ctx, repoPath, "diff", "--name-only", "--no-renames", "--diff-filter=A", "-z", "HEAD..."+upstream)
	if err != nil {
		return restore, fmt.Errorf("list files upstream adds: %w", err)
	}
	blocking := map[string]struct{}{}
	for _, path := range splitNUL(out) {
		if p := occupiedPath(repoPath, path); p != "" {
			blocking[p] = struct{}{}
		}
	}
	if len(blocking) == 0 {
		return restore, nil
	}
	var files []setAsideFile
	metas := map[string][]byte{}
	for path := range blocking {
		// a tracked file is autostash's to carry, not ours
		tracked, err := cleanGitOutput(ctx, repoPath, "--literal-pathspecs", "ls-files", "-z", "--", path)
		if err != nil {
			return restore, err
		}
		if len(tracked) > 0 {
			continue
		}
		full := filepath.Join(repoPath, filepath.FromSlash(path))
		if isSessionMetaPath(path) {
			if data, readErr := os.ReadFile(full); readErr == nil {
				metas[path] = data
			}
		}
		files = append(files, setAsideFile{path: path, moveFrom: full})
	}
	if len(files) == 0 {
		return restore, nil
	}
	dir, err := setAside(repoPath, "untracked", files)
	if err != nil {
		return restore, err
	}
	logger.Warn("untracked files were blocking sync, set aside", "repo", repoPath, "files", len(files), "kept_in", dir)
	return func() {
		for path, local := range metas {
			full := filepath.Join(repoPath, filepath.FromSlash(path))
			// the lock every other writer of meta.json takes; the repo lock does
			// not keep a title update out
			if err := fileutil.WithFileLock(context.WithoutCancel(ctx), full, func() error { return restoreSessionMeta(full, local) }); err != nil {
				logger.Warn("could not put session metadata back", "path", path, "kept_in", dir, "error", err)
			}
		}
	}, nil
}

// restoreSessionMeta merges local, set aside before a pull, into what the pull
// wrote at full. If the pull wrote nothing, local goes back as it was.
func restoreSessionMeta(full string, local []byte) error {
	incoming, err := os.ReadFile(full)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		return os.WriteFile(full, local, 0o644)
	}
	if err != nil {
		return err
	}
	if mine, theirs := sessionIDOf(local), sessionIDOf(incoming); mine != "" && theirs != "" && mine != theirs {
		return nil // another session under the same name; this one uploads under its own
	}
	merged, _, err := mergeSessionMeta([]byte("{}"), incoming, local)
	if err != nil || bytes.Equal(merged, incoming) {
		return err
	}
	return os.WriteFile(full, merged, 0o644)
}

// occupiedPath returns the repo-relative path of whatever already stands where
// path has to be created: path itself, or a parent that is not a directory.
func occupiedPath(repoPath, path string) string {
	parts := strings.Split(path, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		info, err := os.Lstat(filepath.Join(repoPath, filepath.FromSlash(prefix)))
		if err != nil {
			return ""
		}
		if i == len(parts)-1 || !info.IsDir() {
			return prefix
		}
	}
	return ""
}

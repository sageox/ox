package gitutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/sageox/ox/internal/fileutil"
)

// strandedMurmurAge is the murmur window (ledger.MaxMurmurWindowHours, which this
// package cannot import). It is read from the note, not the file: every pull
// --autostash rewrites staged files and resets their modification time.
const strandedMurmurAge = 24 * time.Hour

// setAsideStrandedMurmurs moves murmurs that were never committed and are past
// the murmur window out of the clone. A note is written, staged and committed in
// one go, so one that stopped half way has no writer left to finish it, and
// autostash carried such notes through every pull for months.
//
// They are not published: the daemon drops queued notes of this age too, so that
// old work in progress never resurfaces as news.
func setAsideStrandedMurmurs(ctx context.Context, repoPath, _ string, logger *slog.Logger) (bool, error) {
	if IsSafeForGitOps(repoPath) != nil {
		return false, nil
	}
	const pathspec = ":(top,literal)data/murmurs"
	staged, err := cleanGitOutput(ctx, repoPath, "diff", "--cached", "--name-only", "--no-renames", "--diff-filter=A", "-z", "--", pathspec)
	if err != nil {
		return false, fmt.Errorf("list staged murmurs: %w", err)
	}
	untracked, err := cleanGitOutput(ctx, repoPath, "ls-files", "--others", "--exclude-standard", "-z", "--", pathspec)
	if err != nil {
		return false, fmt.Errorf("list untracked murmurs: %w", err)
	}
	var notes []string
	var keep []setAsideFile
	for _, note := range append(splitNUL(staged), splitNUL(untracked)...) {
		if data, ok := readStrandedMurmur(repoPath, note); ok {
			notes = append(notes, note)
			keep = append(keep, setAsideFile{path: note, data: data})
		}
	}
	if len(notes) == 0 {
		return false, nil
	}
	dir, err := setAside(repoPath, "murmur", keep)
	if err != nil {
		return false, err
	}
	// The files go last. Until then an interrupted run still finds every note and
	// finishes; a staged note without its file would be skipped, and the next
	// session commit could publish it.
	args := append([]string{"--literal-pathspecs", "rm", "--cached", "--sparse", "--quiet", "--ignore-unmatch", "--"}, notes...)
	if _, err := RunGit(ctx, repoPath, args...); err != nil {
		return false, fmt.Errorf("unstage stranded murmurs: %w", err)
	}
	for _, note := range notes {
		if err := os.Remove(filepath.Join(repoPath, filepath.FromSlash(note))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("remove stranded murmur: %w", err)
		}
	}
	logger.Warn("set aside old murmurs an interrupted write had left behind", "repo", repoPath, "notes", len(notes), "kept_in", dir)
	return true, nil
}

// readStrandedMurmur returns the file at note if it is a complete murmur past the
// murmur window.
func readStrandedMurmur(repoPath, note string) ([]byte, bool) {
	full := filepath.Join(repoPath, filepath.FromSlash(note))
	if info, err := os.Lstat(full); err != nil || !info.Mode().IsRegular() || refuseSymlinks(repoPath, full) != nil {
		return nil, false // deleted since it was staged, or not something ox wrote
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, false
	}
	var murmur struct {
		ID        string    `json:"id"`
		Timestamp time.Time `json:"timestamp"`
		Content   string    `json:"content"`
	}
	if json.Unmarshal(data, &murmur) != nil || murmur.Content == "" || murmur.Timestamp.IsZero() {
		return nil, false
	}
	return data, path.Base(note) == murmur.ID+".json" && time.Since(murmur.Timestamp) >= strandedMurmurAge
}

// restoreMarkedSessionMeta puts back the committed meta.json of a session whose
// staged copy is a conflict nobody resolved. `git add` on a conflicted file
// stages the markers and drops the record of the conflict, so
// ResolveAutostashConflicts has nothing to find, and ox can no longer read that
// session. The staged copy goes to SetAsideDir.
//
// A file somebody is fixing differs from what is staged and is left alone.
func restoreMarkedSessionMeta(ctx context.Context, repoPath, _ string, logger *slog.Logger) (bool, error) {
	if IsSafeForGitOps(repoPath) != nil {
		return false, nil
	}
	staged, err := cleanGitOutput(ctx, repoPath, "diff", "--cached", "--name-only", "--no-renames", "--diff-filter=M", "-z", "--", ":(top,glob)sessions/*/meta.json")
	if err != nil {
		return false, fmt.Errorf("list staged session metadata: %w", err)
	}
	restored := false
	for _, meta := range splitNUL(staged) {
		changed, err := restoreMarkedMeta(ctx, repoPath, meta, logger)
		if err != nil {
			return restored, fmt.Errorf("restore %s: %w", meta, err)
		}
		restored = restored || changed
	}
	return restored, nil
}

func restoreMarkedMeta(ctx context.Context, repoPath, meta string, logger *slog.Logger) (bool, error) {
	marked, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", ":"+meta)
	if err != nil || !HasConflictMarkersBytes(marked) || json.Valid(marked) {
		return false, err
	}
	committed, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", "HEAD:"+meta)
	if err != nil || !json.Valid(committed) {
		return false, err
	}
	full := filepath.Join(repoPath, filepath.FromSlash(meta))
	if info, err := os.Lstat(full); err != nil || !info.Mode().IsRegular() || refuseSymlinks(repoPath, full) != nil {
		return false, nil
	}
	// before keeping a copy: a file being fixed would get a new one every day
	if onDisk, err := os.ReadFile(full); err != nil || !bytes.Equal(onDisk, marked) && !bytes.Equal(onDisk, committed) {
		return false, err
	}
	dir, err := setAside(repoPath, "conflict", []setAsideFile{{path: meta, data: marked}})
	if err != nil {
		return false, err
	}
	// The lock every other writer of meta.json takes: a save made since the file
	// was staged must not be overwritten. The index goes last, so that a run
	// interrupted in between finds the markers there and finishes.
	replaced := false
	err = fileutil.WithFileLock(ctx, full, func() error {
		onDisk, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		if bytes.Equal(onDisk, marked) {
			if err := fileutil.AtomicWriteBytes(full, committed, 0o644); err != nil {
				return err
			}
			onDisk = committed
		}
		replaced = bytes.Equal(onDisk, committed)
		return nil
	})
	if err != nil || !replaced {
		return false, err
	}
	if _, err := RunGit(ctx, repoPath, "--literal-pathspecs", "restore", "--source=HEAD", "--staged", "--", meta); err != nil {
		return false, err
	}
	logger.Warn("session metadata was staged with conflict markers, restored the committed copy", "repo", repoPath, "file", meta, "kept_in", dir)
	return true, nil
}

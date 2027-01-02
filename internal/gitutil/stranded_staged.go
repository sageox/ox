package gitutil

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// strandedMurmurAge is how old a note must be before ox decides the process
// that was going to commit it is gone. It is read from the note, not the file:
// every pull --autostash rewrites staged files and resets their modification
// time.
const strandedMurmurAge = time.Hour

// publishStrandedMurmurs commits murmurs that are in the clone but not in any
// commit. A note is written, staged and committed in one go, so one that stopped
// half way has no writer left to finish it: autostash carried such notes through
// every pull for months without a teammate ever seeing them.
//
// A note that was committed before and is gone from HEAD was deleted, so it goes
// to SetAsideDir rather than being published again.
func publishStrandedMurmurs(ctx context.Context, repoPath, _ string, logger *slog.Logger) (bool, error) {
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
	var found []string
	for _, note := range append(splitNUL(staged), splitNUL(untracked)...) {
		if isStrandedMurmur(repoPath, note) {
			found = append(found, note)
		}
	}
	if len(found) == 0 {
		return false, nil
	}
	// One walk for all of them: on a large Ledger it takes seconds.
	history, err := cleanGitOutput(ctx, repoPath, append([]string{"--literal-pathspecs", "log", "--format=", "--name-only", "--no-renames", "-z", "HEAD", "--"}, found...)...)
	if err != nil {
		return false, fmt.Errorf("look for earlier commits of stranded murmurs: %w", err)
	}
	earlier := map[string]bool{}
	for _, note := range splitNUL(history) {
		earlier[note] = true
	}
	var notes, deleted []string
	for _, note := range found {
		if earlier[note] {
			deleted = append(deleted, note)
		} else {
			notes = append(notes, note)
		}
	}
	if len(deleted) > 0 {
		// left in place, they would cost that walk again on every sync
		if err := setAsideDeletedMurmurs(ctx, repoPath, deleted, logger); err != nil {
			return false, err
		}
	}
	if len(notes) == 0 {
		return true, nil
	}
	if _, err := RunGit(ctx, repoPath, append([]string{"--literal-pathspecs", "add", "--sparse", "--"}, notes...)...); err != nil {
		return false, fmt.Errorf("stage stranded murmurs: %w", err)
	}
	pathspecs := make([]string, len(notes))
	for i, note := range notes {
		pathspecs[i] = ":(top,literal)" + note
	}
	// the "murmur: " subject is what lets the next sync push the commit
	committed, err := CommitLedgerSnapshot(ctx, repoPath, fmt.Sprintf("murmur: %d recovered", len(notes)), pathspecs...)
	if err != nil {
		return false, fmt.Errorf("commit stranded murmurs: %w", err)
	}
	if committed {
		logger.Warn("committed murmurs an interrupted write had left behind", "repo", repoPath, "notes", len(notes))
	}
	return committed || len(deleted) > 0, nil
}

func setAsideDeletedMurmurs(ctx context.Context, repoPath string, notes []string, logger *slog.Logger) error {
	keep := make([]setAsideFile, len(notes))
	for i, note := range notes {
		keep[i] = setAsideFile{path: note, moveFrom: filepath.Join(repoPath, filepath.FromSlash(note))}
	}
	dir, err := setAside(repoPath, "deleted", keep)
	if err != nil {
		return err
	}
	logger.Warn("local copies of deleted murmurs were set aside", "repo", repoPath, "notes", len(notes), "kept_in", dir)
	args := append([]string{"--literal-pathspecs", "rm", "--cached", "--sparse", "--quiet", "--ignore-unmatch", "--"}, notes...)
	if _, err := RunGit(ctx, repoPath, args...); err != nil {
		return fmt.Errorf("unstage deleted murmurs: %w", err)
	}
	return nil
}

// isStrandedMurmur reports whether the file at note is a complete murmur that
// nobody can still be writing.
func isStrandedMurmur(repoPath, note string) bool {
	full := filepath.Join(repoPath, filepath.FromSlash(note))
	if info, err := os.Lstat(full); err != nil || !info.Mode().IsRegular() || refuseSymlinks(repoPath, full) != nil {
		return false // deleted since it was staged, or not something ox wrote
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return false
	}
	var murmur struct {
		ID        string    `json:"id"`
		Timestamp time.Time `json:"timestamp"`
		Content   string    `json:"content"`
	}
	if json.Unmarshal(data, &murmur) != nil || murmur.Content == "" || murmur.Timestamp.IsZero() {
		return false
	}
	return path.Base(note) == murmur.ID+".json" && time.Since(murmur.Timestamp) >= strandedMurmurAge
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
	var marked []string
	var keep []setAsideFile
	for _, meta := range splitNUL(staged) {
		full := filepath.Join(repoPath, filepath.FromSlash(meta))
		if info, err := os.Lstat(full); err != nil || !info.Mode().IsRegular() || refuseSymlinks(repoPath, full) != nil {
			continue
		}
		onDisk, err := os.ReadFile(full)
		if err != nil || !HasConflictMarkersBytes(onDisk) || json.Valid(onDisk) {
			continue
		}
		inIndex, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", ":"+meta)
		if err != nil {
			return false, fmt.Errorf("read staged %s: %w", meta, err)
		}
		committed, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", "HEAD:"+meta)
		if err != nil {
			return false, fmt.Errorf("read committed %s: %w", meta, err)
		}
		if !bytes.Equal(onDisk, inIndex) || !json.Valid(committed) {
			continue
		}
		marked = append(marked, meta)
		keep = append(keep, setAsideFile{path: meta, data: onDisk})
	}
	if len(marked) == 0 {
		return false, nil
	}
	dir, err := setAside(repoPath, "conflict", keep)
	if err != nil {
		return false, err
	}
	args := append([]string{"--literal-pathspecs", "restore", "--source=HEAD", "--staged", "--worktree", "--"}, marked...)
	if _, err := RunGit(ctx, repoPath, args...); err != nil {
		return false, fmt.Errorf("restore session metadata: %w", err)
	}
	logger.Warn("session metadata was staged with conflict markers, restored the committed copy", "repo", repoPath, "files", strings.Join(marked, ","), "kept_in", dir)
	return true, nil
}

package gitutil

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// RepairClone brings a managed clone back to a state the next pull, commit and
// push can work from: a readable index, resolvable refs, HEAD on the default
// branch with an upstream, no abandoned lock and no operation nobody will
// finish. A crash, a full disk, a killed git or a person's half-done command
// each leave one of these, and git then refuses every later command with the
// same error. Without this the clone stays that way until somebody runs git in
// it by hand.
//
// It is for clones ox manages only: it moves HEAD back to the default branch,
// which would be wrong in a repository somebody works in.
//
// A healthy clone costs a few local reads and is not changed. Local commits,
// edits and staged content always survive: on a branch, in the worktree, or in
// SetAsideDir. Anything young enough to belong to a live process is left alone
// (AbandonedLockAge). It returns the names of the repairs made; on error the
// clone is no worse than before and the next cycle tries again.
// The caller must hold WithRepoLock.
func RepairClone(ctx context.Context, repoPath string, logger *slog.Logger) (repaired []string, err error) {
	gitDir := filepath.Join(repoPath, ".git")
	if info, statErr := os.Stat(gitDir); statErr != nil || !info.IsDir() {
		return nil, nil // not a managed clone: a linked worktree, or not cloned yet
	}
	steps := []struct {
		name string
		run  func(context.Context, string, string, *slog.Logger) (bool, error)
	}{
		// order matters: each step needs what the ones above it restore
		{"abandoned_locks", sweepAbandonedLocks},
		{"empty_refs", repairEmptyRefs},
		{"unreadable_index", rebuildUnreadableIndex},
		{"abandoned_operation", clearAbandonedOperation},
		{"upstream_config", restoreUpstreamConfig},
		{"head_off_branch", reattachHead},
		{"mixed_sessions", finishPendingSeparation},
		{"parked_changes", restorePendingAutostash},
		// after parked changes, which can bring either of these back
		{"marked_session_meta", restoreMarkedSessionMeta},
		{"stranded_murmurs", setAsideStrandedMurmurs},
	}
	// the clone works without these; their files wait for the next cycle
	optional := map[string]bool{"parked_changes": true, "marked_session_meta": true, "stranded_murmurs": true}
	for _, step := range steps {
		changed, stepErr := step.run(ctx, repoPath, gitDir, logger)
		if stepErr != nil && optional[step.name] {
			logger.Warn("could not finish a clone repair yet", "repo", repoPath, "repair", step.name, "error", stepErr)
			continue
		}
		if stepErr != nil {
			return repaired, fmt.Errorf("repair %s: %w", step.name, stepErr)
		}
		if changed {
			repaired = append(repaired, step.name)
		}
	}
	if len(repaired) > 0 {
		logger.Warn("repaired a broken clone", "repo", repoPath, "repairs", strings.Join(repaired, ","))
	}
	return repaired, nil
}

// sweepAbandonedLocks removes the lock files RemoveStaleLockFiles does not look
// at: packed-refs.lock, gc.log.lock, and the lock of any single ref. They block
// only the commands that need them, so they are not reasons to hold a pull
// (HasLockFiles), but one left by a dead git blocks those commands forever.
// git holds each for milliseconds; an hour-old one has no owner.
func sweepAbandonedLocks(_ context.Context, _, gitDir string, logger *slog.Logger) (bool, error) {
	var locks []string
	if top, err := filepath.Glob(filepath.Join(gitDir, "*.lock")); err == nil {
		locks = append(locks, top...)
	}
	_ = filepath.WalkDir(filepath.Join(gitDir, "refs"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.HasSuffix(path, ".lock") {
			locks = append(locks, path)
		}
		return nil // an unreadable directory hides its locks; git will say so itself
	})
	removed := false
	for _, lock := range locks {
		info, err := os.Lstat(lock)
		if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) < AbandonedLockAge {
			continue
		}
		if _, hasOwner := lockOwnerPID(filepath.Base(lock)); hasOwner {
			continue // RemoveStaleLockFiles asks whether the owner is alive
		}
		if err := os.Remove(lock); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		logger.Info("removed an abandoned git lock", "lock", lock, "age", time.Since(info.ModTime()).Round(time.Minute))
		removed = true
	}
	return removed, nil
}

var objectID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// repairEmptyRefs fixes refs whose file lost its content. A power cut or a full
// disk can leave the file with zero bytes or only NULs, and then every fetch
// fails with "bad object refs/...". The reflog still names the commit, so the
// ref is restored from there. Without a usable reflog entry the file is removed:
// it holds nothing, and git falls back to packed-refs or the next fetch.
func repairEmptyRefs(ctx context.Context, repoPath, gitDir string, logger *slog.Logger) (bool, error) {
	var refs []string
	_ = filepath.WalkDir(filepath.Join(gitDir, "refs"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && !strings.HasSuffix(path, ".lock") {
			refs = append(refs, path)
		}
		return nil // an unreadable directory hides its refs; git will say so itself
	})
	repaired := false
	for _, path := range refs {
		data, err := os.ReadFile(path)
		if err != nil || len(bytes.Trim(data, "\x00 \t\r\n")) > 0 {
			continue
		}
		rel, err := filepath.Rel(gitDir, path)
		if err != nil {
			return repaired, err
		}
		oid, err := lastReflogCommit(ctx, repoPath, filepath.Join(gitDir, "logs", rel))
		if err != nil {
			return repaired, err
		}
		if oid == "" {
			err = os.Remove(path)
		} else {
			err = os.WriteFile(path, []byte(oid+"\n"), 0o644)
		}
		if err != nil {
			return repaired, err
		}
		logger.Warn("git ref had lost its content", "repo", repoPath, "ref", filepath.ToSlash(rel), "restored_to", oid)
		repaired = true
	}
	return repaired, nil
}

// lastReflogCommit returns the newest commit in a reflog file that still exists,
// or "" if there is none. The file is read directly because git cannot resolve
// the ref the log belongs to. Only git saying a commit is gone may move on to an
// older one: after any other failure that would silently drop the newest commits.
func lastReflogCommit(ctx context.Context, repoPath, logPath string) (string, error) {
	data, err := os.ReadFile(logPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.Trim(string(data), "\x00\n"), "\n")
	// the last line can be lost in the same crash; a handful back is plenty
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-5; i-- {
		fields := strings.Fields(lines[i])
		if len(fields) < 2 || !objectID.MatchString(fields[1]) || strings.Trim(fields[1], "0") == "" {
			continue
		}
		_, err := RunGit(ctx, repoPath, "cat-file", "-e", fields[1])
		if err == nil {
			return fields[1], nil
		}
		if !gitSaysNo(err) && !damagedObject.MatchString(err.Error()) {
			return "", err
		}
	}
	return "", nil
}

// damagedObject matches git's messages for an object lost in the same crash.
var damagedObject = regexp.MustCompile(`object file .* is empty|loose object .* is corrupt|unable to unpack`)

// gitSaysNo reports whether a probe ran and answered "there is no such thing"
// (exit 1), as opposed to failing to find out (killed, locked, out of disk).
func gitSaysNo(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 1
}

// unreadableIndex matches git's messages for an index file whose bytes are
// damaged, as opposed to one it could not open or a git that was killed. Only
// the first kind is fixed by rebuilding.
var unreadableIndex = regexp.MustCompile(`index file (smaller than expected|corrupt)|bad index file|bad signature 0x|index uses .* extension, which we do not understand|unordered stage entries|unknown index entry format`)

// rebuildUnreadableIndex replaces a damaged .git/index with one read from HEAD.
// Nothing in the worktree is touched, so local edits show up as edits again and
// a file that was only staged shows up as untracked. The damaged file is kept
// beside it.
//
// An index that lost every entry (indexWasEmptied) gets the same treatment, and
// the files the checkout never wrote are written too.
func rebuildUnreadableIndex(ctx context.Context, repoPath, gitDir string, logger *slog.Logger) (bool, error) {
	index := filepath.Join(gitDir, "index")
	emptied := indexWasEmptied(ctx, repoPath, index)
	_, probeErr := HasUnmergedEntries(ctx, repoPath)
	if !emptied && (probeErr == nil || ctx.Err() != nil || !unreadableIndex.MatchString(probeErr.Error())) {
		return false, nil // readable, or a failure the caller's own probe classifies
	}
	damaged := filepath.Join(gitDir, "index.damaged")
	if err := os.Rename(index, damaged); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	_, err := RunGit(ctx, repoPath, "read-tree", "HEAD")
	if sparse, _ := RunGit(ctx, repoPath, "config", "--type=bool", "core.sparseCheckout"); err == nil && strings.TrimSpace(sparse) == "true" {
		// read-tree alone lists files outside the sparse checkout as deleted,
		// and the next commit would delete them for the whole team.
		_, err = RunGit(ctx, repoPath, "sparse-checkout", "reapply")
	}
	if err == nil && emptied {
		err = checkOutMissing(ctx, repoPath, gitDir)
	}
	if err != nil {
		putBack := os.Rename(damaged, index)
		if errors.Is(putBack, os.ErrNotExist) { // there was no index to begin with
			putBack = os.Remove(index)
		}
		return false, errors.Join(err, putBack)
	}
	_, _ = RunGit(ctx, repoPath, "update-index", "-q", "--refresh") // exit 1 only means there are edits
	logger.Warn("rebuilt a damaged git index from HEAD", "repo", repoPath, "emptied", emptied, "error", probeErr)
	return true, nil
}

// indexWasEmptied reports an index with no entries although HEAD has files: a
// checkout that died between emptying the index and filling it (#1121). Git
// then shows every file as deleted and staged, and the next commit would delete
// them for the whole team.
func indexWasEmptied(ctx context.Context, repoPath, index string) bool {
	f, err := os.Open(index)
	if err == nil {
		defer f.Close()
		// the header is "DIRC", a version, and the number of entries
		header := make([]byte, 12)
		if _, err := io.ReadFull(f, header); err != nil || string(header[:4]) != "DIRC" || binary.BigEndian.Uint32(header[8:]) != 0 {
			return false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	entries, err := RunGit(ctx, repoPath, "ls-files")
	if err != nil || strings.TrimSpace(entries) != "" {
		return false
	}
	files, err := RunGit(ctx, repoPath, "ls-tree", "--name-only", "HEAD")
	return err == nil && strings.TrimSpace(files) != ""
}

// checkOutMissing writes the tracked files the worktree lacks and leaves every
// file that is there alone. One git command for all of them, because in a
// partial clone each command fetches the contents it needs.
func checkOutMissing(ctx context.Context, repoPath, gitDir string) error {
	missing, err := cleanGitOutput(ctx, repoPath, "ls-files", "--deleted", "-z")
	if err != nil || len(missing) == 0 {
		return err
	}
	list := filepath.Join(gitDir, "ox-missing-files")
	if err := os.WriteFile(list, missing, 0o600); err != nil {
		return err
	}
	defer os.Remove(list)
	_, err = RunGit(ctx, repoPath, "--literal-pathspecs", "restore", "--worktree", "--pathspec-from-file="+list, "--pathspec-file-nul")
	return err
}

// clearAbandonedOperation ends a merge, cherry-pick or revert that has sat
// unfinished for AbandonedLockAge. ox starts none of these in a managed clone,
// so this is a person's half-done command, and git refuses to pull or commit
// until it ends. HEAD's commits are untouched. Whatever was resolved by hand so
// far is set aside first.
func clearAbandonedOperation(ctx context.Context, repoPath, gitDir string, logger *slog.Logger) (bool, error) {
	if IsRebaseInProgress(repoPath) {
		return false, nil // has its own recovery (AbortOrClearRebase)
	}
	marker, age := "", time.Duration(0)
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "sequencer"} {
		if info, err := os.Stat(filepath.Join(gitDir, name)); err == nil {
			marker, age = name, time.Since(info.ModTime())
			break
		}
	}
	if marker == "" {
		return false, nil
	}
	// Staging a resolution rewrites the index, so a recent index means somebody
	// is still working on it.
	index := filepath.Join(gitDir, "index")
	indexInfo, indexErr := os.Stat(index)
	if indexErr == nil {
		age = min(age, time.Since(indexInfo.ModTime()))
	}
	if age < AbandonedLockAge {
		return false, nil
	}
	other := marker
	if marker == "sequencer" {
		other = "HEAD" // between two picks: nothing half-applied
	}
	edited, err := editedDuringOperation(ctx, repoPath, other)
	if indexErr == nil {
		// git diff may rewrite the index just to refresh it. Keep its age, or a
		// repair that fails below would look like a person at work to the next one.
		_ = os.Chtimes(index, indexInfo.ModTime(), indexInfo.ModTime())
	}
	if err != nil {
		return false, err
	}
	kept := ""
	if len(edited) > 0 {
		if kept, err = setAside(repoPath, strings.ToLower(strings.TrimSuffix(marker, "_HEAD")), edited); err != nil {
			return false, err
		}
	}
	if marker == "MERGE_HEAD" {
		_, err = RunGit(ctx, repoPath, "merge", "--abort")
	} else {
		// Reset first: --quit removes the marker this step looks for, so if the
		// reset failed after it, no later run would clear the conflict.
		if marker != "sequencer" {
			_, err = RunGit(ctx, repoPath, "reset", "--merge")
		}
		if err == nil {
			// --quit, not --abort: aborting also rewinds commits the sequence made
			_, err = RunGit(ctx, repoPath, "cherry-pick", "--quit")
		}
	}
	if err != nil {
		return false, err
	}
	logger.Warn("ended a git operation nobody finished", "repo", repoPath, "operation", marker,
		"age", age.Round(time.Minute), "files_kept", len(edited), "kept_in", kept)
	return true, nil
}

// editedDuringOperation returns the worktree files that match neither side of
// the operation: conflicted files and hand edits. The rest is either in HEAD or
// in the commit being merged, so ending the operation loses nothing.
func editedDuringOperation(ctx context.Context, repoPath, other string) ([]setAsideFile, error) {
	differs := func(rev string) (map[string]bool, error) {
		out, err := cleanGitOutput(ctx, repoPath, "diff", "--name-only", "--no-renames", "-z", rev)
		if err != nil {
			return nil, err
		}
		paths := map[string]bool{}
		for _, p := range splitNUL(out) {
			paths[p] = true
		}
		return paths, nil
	}
	fromHead, err := differs("HEAD")
	if err != nil {
		return nil, err
	}
	fromOther, err := differs(other)
	if err != nil {
		return nil, err
	}
	var files []setAsideFile
	for path := range fromHead {
		if !fromOther[path] {
			continue
		}
		full := filepath.Join(repoPath, filepath.FromSlash(path))
		info, err := os.Lstat(full)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return nil, err
		}
		files = append(files, setAsideFile{path: path, data: data})
	}
	return files, nil
}

// defaultBranch is the branch a managed clone belongs on: what origin calls its
// default, or main. Read from the file, not through git, because this runs on
// every cycle of every clone.
func defaultBranch(gitDir string) string {
	data, err := os.ReadFile(filepath.Join(gitDir, "refs", "remotes", "origin", "HEAD"))
	if err == nil {
		if name, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "ref: refs/remotes/origin/"); ok && name != "" {
			return name
		}
	}
	return "main"
}

// restoreUpstreamConfig puts back the default branch's upstream. Without it
// both pull and push stop with "no tracking information" / "no upstream branch".
func restoreUpstreamConfig(ctx context.Context, repoPath, gitDir string, logger *slog.Logger) (bool, error) {
	branch := defaultBranch(gitDir)
	out, err := RunGit(ctx, repoPath, "config", "--local", "--get-regexp", `^(branch\..*\.(remote|merge)|remote\.origin\.url)$`)
	if err != nil || !strings.Contains("\n"+out, "\nremote.origin.url ") {
		return false, nil // never had a remote, or a config git will complain about itself
	}
	var missing [][2]string
	for _, kv := range [][2]string{{"remote", "origin"}, {"merge", "refs/heads/" + branch}} {
		if !strings.Contains("\n"+out, "\nbranch."+branch+"."+kv[0]+" ") {
			missing = append(missing, kv)
		}
	}
	if len(missing) == 0 {
		return false, nil
	}
	if tip, err := branchTip(ctx, repoPath, "refs/heads/"+branch); err != nil || tip == "" {
		return false, err // nothing to track yet
	}
	for _, kv := range missing {
		if _, err := RunGit(ctx, repoPath, "config", "--local", "branch."+branch+"."+kv[0], kv[1]); err != nil {
			return false, err
		}
	}
	logger.Warn("restored the upstream of the default branch", "repo", repoPath, "branch", branch)
	return true, nil
}

// reattachHead puts HEAD back on the default branch after something left it
// detached or on a branch with no upstream (an aborted recovery, a person
// looking at a rescue branch). Every session recorded in that state is committed
// where no push looks. Those commits are carried over to the default branch.
func reattachHead(ctx context.Context, repoPath, gitDir string, logger *slog.Logger) (bool, error) {
	if IsRebaseInProgress(repoPath) {
		return false, nil // a rebase detaches HEAD on purpose
	}
	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "sequencer", "BISECT_LOG"} {
		if _, err := os.Stat(filepath.Join(gitDir, marker)); err == nil {
			return false, nil
		}
	}
	branch := defaultBranch(gitDir)
	headFile, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return false, err
	}
	current, attached := strings.CutPrefix(strings.TrimSpace(string(headFile)), "ref: refs/heads/")
	switch {
	case attached && (current == branch || current == ".invalid"): // .invalid: refs live in a reftable
		return false, nil
	case attached:
		if _, err := RunGit(ctx, repoPath, "rev-parse", "--abbrev-ref", "@{u}"); err == nil {
			return false, nil // a branch that syncs somewhere is there on purpose
		}
	default:
		current = ""
	}
	if tip, err := branchTip(ctx, repoPath, "refs/heads/"+branch); err != nil || tip == "" {
		return false, err // no default branch to return to
	}
	head, err := resolveRef(ctx, repoPath, "HEAD")
	if err != nil {
		return false, err
	}
	ref := "refs/heads/" + branch
	tip, err := resolveRef(ctx, repoPath, ref)
	if err != nil {
		return false, err
	}
	isAncestor := func(a, b string) bool {
		_, err := RunGit(ctx, repoPath, "merge-base", "--is-ancestor", a, b)
		return err == nil
	}
	switch {
	case isAncestor(tip, head):
		// The branch only has to catch up, so neither index nor files change.
		if _, err := RunGit(ctx, repoPath, "update-ref", "-m", "ox: carry commits made off the branch", ref, head, tip); err != nil {
			return false, err
		}
		if _, err := RunGit(ctx, repoPath, "symbolic-ref", "-m", "ox: return to the default branch", "HEAD", ref); err != nil {
			return false, err
		}
	case isAncestor(head, tip):
		if _, err := RunGit(ctx, repoPath, "checkout", "--quiet", branch); err != nil {
			return false, err
		}
	default:
		// Both sides have commits. Name ours before leaving them: until the
		// merge below succeeds nothing else may point at them.
		// The commit in the name lets a retry reuse the branch.
		rescue := rescueBranchPrefix + time.Now().UTC().Format("20060102") + "-" + head[:12]
		if current == "" {
			if _, err := RunGit(ctx, repoPath, "branch", "--force", rescue, head); err != nil {
				return false, err
			}
		}
		if _, err := RunGit(ctx, repoPath, "checkout", "--quiet", branch); err != nil {
			return false, err
		}
		// The next pull's rebase flattens this merge into ordinary commits.
		if _, err := RunGit(ctx, repoPath, "merge", "--quiet", "--no-edit", "-m", "ox: carry commits made off the branch", head); err != nil {
			conflicted, probeErr := HasUnmergedEntries(ctx, repoPath)
			if probeErr != nil || !conflicted {
				// it never got to merging; go back, so the next cycle tries again
				back := current
				if back == "" {
					back = head
				}
				_, backErr := RunGit(ctx, repoPath, "checkout", "--quiet", back)
				return false, errors.Join(err, probeErr, backErr)
			}
			logger.Error("commits made off the default branch conflict with it and stay on their own branch",
				"repo", repoPath, "branch", current+rescue, "commit", head, "error", err)
			_, abortErr := RunGit(ctx, repoPath, "merge", "--abort")
			return abortErr == nil, abortErr
		}
		if current == "" {
			_, _ = RunGit(ctx, repoPath, "branch", "--quiet", "-d", rescue)
		}
	}
	logger.Warn("returned the clone to its default branch", "repo", repoPath, "was_on", current, "branch", branch, "head", head)
	return true, nil
}

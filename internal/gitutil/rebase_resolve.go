package gitutil

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ResolveRebaseAcceptTheirs attempts to resolve a rebase conflict by accepting
// the incoming version of all conflicted files, but ONLY if every conflicted
// file is under one of the given safe prefixes and NOT under any deny prefix.
//
// This is safe for data directories (like data/) where the content is derived
// from an external source and the next sync cycle will re-fetch the latest
// version anyway. Last-write-wins is the correct strategy.
//
// The denyPrefixes parameter is optional — pass nil for no exclusions.
// Deny prefixes carve out exceptions from the safe set: e.g., safePrefixes
// ["data/"] with denyPrefixes ["data/proprietary/"] means data/github/prs.json
// is safe but data/proprietary/keys.json is not.
//
// Handles rename/rename and rename/delete conflicts by using git ls-files
// --unmerged to detect index stages, then resolving via git rm + git add
// instead of git checkout --theirs (which fails for rename conflicts).
//
// Returns nil if the rebase was successfully continued after resolution.
// Returns an error if any conflicted file fails the safety check (the
// rebase is NOT aborted — caller should abort if needed). Returns
// ErrRebaseBranchMoved, also without aborting, when another writer moved the
// rebase's branch: no resolution can finish that rebase.
// A rebase replays commits one at a time, so `rebase --continue` stops at EVERY
// conflicting commit in the range. maxResolvePasses bounds the resulting loop.
// A ledger that has been wedged for weeks can carry hundreds of conflicting
// commits (the production incident had 344 replayed commits, 281 conflicts), so
// this must be generous — but still finite, because a pass that resolves nothing
// would otherwise spin forever.
const maxResolvePasses = 5000

func ResolveRebaseAcceptTheirs(ctx context.Context, repoPath string, safePrefixes []string, denyPrefixes ...[]string) error {
	var denies []string
	if len(denyPrefixes) > 0 {
		denies = denyPrefixes[0]
	}
	return resolveRebase(ctx, repoPath, safePrefixes, denies, nil)
}

// ResolveRebaseSettingAside finishes a rebase whose conflicts nothing else could
// resolve. Paths under safePrefixes resolve as in ResolveRebaseAcceptTheirs. Any
// other path takes upstream's version, and the local commit's version is kept in
// SetAsideDir; the commit itself also stays under refs/ox-backup/.
//
// It is the last resort, for a conflict that already outlived the ordinary
// retries. Without it the same commit conflicts on every pull, so the clone
// neither receives nor sends anything again. It returns ErrConflictTooFresh, and
// the caller aborts, when a commit it would have to overrule is younger than
// minAge: its author may still be working on it.
func ResolveRebaseSettingAside(ctx context.Context, repoPath string, safePrefixes, denyPrefixes []string, minAge time.Duration) error {
	if err := stoppedCommitOldEnough(ctx, repoPath, minAge); err != nil {
		return err
	}
	backup := fmt.Sprintf("refs/ox-backup/pre-settle-%d", time.Now().UnixNano())
	if _, err := RunGit(ctx, repoPath, "update-ref", backup, RebaseOrigHead(repoPath)); err != nil {
		return fmt.Errorf("keep the local commits: %w", err)
	}
	err := resolveRebase(ctx, repoPath, safePrefixes, denyPrefixes, &minAge)
	if err != nil && errors.Is(err, ErrConflictTooFresh) {
		// the abort puts the branch back on these commits; a ref per retry piles up
		_, _ = RunGit(ctx, repoPath, "update-ref", "-d", backup)
	}
	return err
}

// ErrConflictTooFresh reports a conflict with a commit made too recently to
// overrule.
var ErrConflictTooFresh = errors.New("the conflicting local commit is recent")

// stoppedCommitOldEnough checks the commit the rebase is stopped on, not the
// whole branch: an old commit that replayed cleanly says nothing about this one.
func stoppedCommitOldEnough(ctx context.Context, repoPath string, minAge time.Duration) error {
	out, err := RunGit(ctx, repoPath, "log", "-1", "--format=%ct", "REBASE_HEAD")
	if err != nil {
		return fmt.Errorf("read the conflicting commit: %w", err)
	}
	made, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return fmt.Errorf("read the conflicting commit: %w", err)
	}
	if time.Since(time.Unix(made, 0)) < minAge {
		return ErrConflictTooFresh
	}
	return nil
}

// RebaseOrigHead returns the commit the branch was at when the rebase in
// progress started, or "" if none is. Read from the rebase's own state:
// ORIG_HEAD is rewritten by any reset in between.
func RebaseOrigHead(repoPath string) string {
	return rebaseStateFile(repoPath, "orig-head")
}

func rebaseStateFile(repoPath, name string) string {
	dir, ok := rebaseStateDir(repoPath)
	if !ok {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// resolveRebase loops over the steps. A non-nil settle sets aside what nothing
// else resolves, if the commit is at least that old; nil refuses it.
func resolveRebase(ctx context.Context, repoPath string, safePrefixes, denyPrefixes []string, settle *time.Duration) error {
	// the pull's own watch ended when it stopped on the conflict, and git applies
	// the autostash only when the rebase finishes
	defer WatchAutostash(ctx, repoPath, slog.Default())()
	// git deletes its rebase state when the last step finishes
	local, onto := RebaseOrigHead(repoPath), rebaseStateFile(repoPath, "onto")
	// Resolve every conflicting commit in the replay range, not just the first.
	//
	// `git rebase --continue` exits NON-ZERO when it commits the current step and
	// then halts on the next conflicting commit. That is progress, not failure —
	// but treating it as an error made the caller abort the rebase, restoring the
	// pre-rebase state and re-wedging the ledger on every single attempt. It only
	// reproduces with multiple SEQUENTIALLY conflicting commits, which is why a
	// single-commit fixture never caught it.
	for pass := 0; ; pass++ {
		if pass >= maxResolvePasses {
			return fmt.Errorf("rebase did not converge after %d resolve passes", maxResolvePasses)
		}
		// An explicit cancellation of the caller ends the loop between steps; the
		// caller's DEADLINE does not. A 700-commit replay cannot fit a 60-second
		// operation budget, and the daemon runs in macOS's background band where
		// one `git ls-files` can take seconds under load, so each step gets its
		// own budget (resolveStepTimeout) instead of whatever is left of the
		// caller's. 2026-10-07: every retry died with "git ls-files --unmerged:
		// context deadline exceeded" after a few steps, aborted the rebase, and
		// minted another rescue branch — 22 in one morning, for conflicts the
		// rules below resolve without help.
		if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		// A rebase whose branch moved can never finish, and on a step with
		// nothing to resolve the advance below would --skip it. Hand it back
		// for a re-anchored abort instead.
		if RebaseBranchMoved(ctx, repoPath) {
			return ErrRebaseBranchMoved
		}
		stepCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolveStepTimeout)
		// an explicit cancellation (daemon shutdown) still reaches the active
		// step's git commands; only the caller's deadline is ignored
		stopForward := context.AfterFunc(ctx, func() {
			if errors.Is(ctx.Err(), context.Canceled) {
				cancel()
			}
		})
		done, err := resolveOneRebaseStep(stepCtx, repoPath, safePrefixes, denyPrefixes, settle)
		if err == nil && done {
			err = finishSeparatedSessions(stepCtx, repoPath, local, onto)
		}
		stopForward()
		cancel()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

// resolveStepTimeout bounds ONE rebase step: the unmerged-index probe, that
// step's checkouts and adds, and `rebase --continue`. Generous on purpose: the
// daemon runs in the background band (efficiency cores, throttled I/O), the
// Ledger index has 130k+ entries, and one replayed commit can touch hundreds of
// files. Per step, so a whole replay is bounded by steps x this, never by the
// caller's single operation budget. Measured 2026-10-07: with rename detection
// off a step is seconds; ten minutes is headroom for a starved daemon, not a plan.
var resolveStepTimeout = 10 * time.Minute // var: tests shorten it

// probeRetries is how many times listUnmergedEntries re-runs a probe that hit
// its deadline before giving up. A slow probe is load, not a broken index; the
// old behavior turned one slow `git ls-files` into an aborted rebase.
const (
	probeRetries    = 3
	probeRetryDelay = 2 * time.Second
)

// resolveOneRebaseStep resolves the conflicts of the current rebase step and
// continues. Returns done=true when the whole rebase has finished.
func resolveOneRebaseStep(ctx context.Context, repoPath string, safePrefixes, denies []string, settle *time.Duration) (done bool, err error) {
	// list all unmerged files from the index (handles content, rename, and delete conflicts)
	entries, err := listUnmergedEntries(ctx, repoPath)
	if err != nil {
		// Unwrapped for the same reason as ResolveAutostashConflicts: the
		// ErrConflictProbeFailed tag must survive to the caller, and the
		// wrapped message already names the command that failed.
		return false, err
	}
	if len(entries) == 0 {
		// No conflicts. If a rebase is still running, it halted for some reason
		// OTHER than a conflict — most commonly a replayed commit that became
		// empty because its changes are already upstream (git stops here when
		// rebase.empty=stop, and older git versions stop by default).
		//
		// Returning an error here would be wrong: the caller aborts on error,
		// which restores the pre-rebase state and re-wedges the ledger. There is
		// nothing to resolve, so advance the rebase instead.
		if IsRebaseInProgress(repoPath) {
			return advanceNonConflictRebaseStep(ctx, repoPath)
		}
		return false, fmt.Errorf("no conflicted files found")
	}

	// collect all unique file paths across all stages
	allPaths := make(map[string]bool)
	for _, e := range entries {
		allPaths[e.path] = true
	}

	// verify all conflicted files are under safe prefixes and not denied
	var unsafe []string
	for path := range allPaths {
		if !matchesSafePrefix(path, safePrefixes, denies) {
			if settle != nil {
				unsafe = append(unsafe, path)
				continue
			}
			return false, fmt.Errorf("conflicted file %q is not under safe auto-resolve prefixes %v", path, safePrefixes)
		}
	}

	// group entries by path to understand conflict type
	fileStages := groupByPath(entries)
	separated, err := separateSameNamedSessions(ctx, repoPath, fileStages)
	if err != nil {
		return false, err
	}
	inSeparated := func(path string) bool {
		parts := strings.SplitN(path, "/", 3)
		return len(parts) == 3 && separated[parts[0]+"/"+parts[1]]
	}
	unsafe = slices.DeleteFunc(unsafe, inSeparated)
	maps.DeleteFunc(fileStages, func(path string, _ map[int]bool) bool { return inSeparated(path) })
	if len(unsafe) > 0 {
		if err := stoppedCommitOldEnough(ctx, repoPath, *settle); err != nil {
			return false, err
		}
	}
	if err := settleRebaseConflicts(ctx, repoPath, unsafe, fileStages); err != nil {
		return false, err
	}
	for _, path := range unsafe {
		delete(fileStages, path)
	}

	// resolve each conflicted file based on its conflict type
	var toCheckoutTheirs []string // content conflicts: use checkout --theirs
	var toCheckoutOurs []string   // content conflicts where the pointer side must win
	var toAdd []string            // rename conflicts: stage the file as-is
	var toRemove []string         // base-only: file deleted in both branches

	for path, stages := range fileStages {
		hasBase := stages[1]   // stage 1: common ancestor
		hasTheirs := stages[2] // stage 2: version on branch we're rebasing onto
		hasOurs := stages[3]   // stage 3: version from commit being replayed

		switch {
		case hasTheirs && hasOurs:
			// Both sides have content at this path. Two shapes land here:
			//   - content conflict (base present): both modified the same file
			//   - add/add conflict (no base): both CREATED the same file
			//
			// add/add used to fall through to the rename branch below, which
			// stages the working-tree file as-is — conflict markers and all.
			// That committed literal "<<<<<<< HEAD" into session artifacts, and
			// it is the common shape when the cloud summarizer and the local CLI
			// both write a brand-new session.md for the same session.
			//
			// Pointer-wins takes precedence over the positional rule. When one
			// side is an LFS pointer and the other is hydrated bytes, this is
			// not a content disagreement at all — it is a hydration-state
			// disagreement, and the pointer is the only correct committed form
			// (.claude/rules/cache-only-design.md). Committing the hydrated side
			// permanently breaks pushes with "LFS objects are missing".
			//
			// Pointer-wins is also commutative and idempotent, so unlike the
			// positional rule it converges regardless of which replica resolves
			// first — that property is what stops a resolution from re-diverging.
			if pointerWinsStage(ctx, repoPath, path) == 2 {
				toCheckoutOurs = append(toCheckoutOurs, path)
				continue
			}
			// Otherwise the positional rule: checkout --theirs picks stage 3,
			// which during a rebase is the commit being replayed (the LOCAL side).
			toCheckoutTheirs = append(toCheckoutTheirs, path)
		case hasOurs && !hasBase:
			// rename conflict: ours exists but no base at this path.
			// this is the new name from our rename — just stage it
			toAdd = append(toAdd, path)
		case hasOurs:
			// rename/rename variant: ours exists with base — stage it
			toAdd = append(toAdd, path)
		case hasTheirs && !hasOurs:
			// rename/delete: theirs exists but ours was deleted/renamed away.
			// accept theirs (the version on the target branch)
			toAdd = append(toAdd, path)
		case hasBase && !hasTheirs && !hasOurs:
			// base-only: file was deleted in both branches (common in rename scenarios
			// where the original file no longer exists in either branch)
			toRemove = append(toRemove, path)
		}
	}

	// resolve content conflicts by checking out the "theirs" version
	if len(toCheckoutTheirs) > 0 {
		checkoutArgs := append([]string{"checkout", "--theirs", "--"}, toCheckoutTheirs...)
		if _, err := RunGit(ctx, repoPath, checkoutArgs...); err != nil {
			return false, fmt.Errorf("checkout --theirs: %w", err)
		}
		addArgs := append([]string{"add", "--"}, toCheckoutTheirs...)
		if _, err := RunGit(ctx, repoPath, addArgs...); err != nil {
			return false, fmt.Errorf("git add after checkout --theirs: %w", err)
		}
	}

	// resolve pointer-wins conflicts by taking stage 2 (the branch being rebased
	// onto). Safe here because these are content conflicts, so all three stages
	// exist and --ours cannot hit the modify/delete case where it errors out.
	if len(toCheckoutOurs) > 0 {
		checkoutArgs := append([]string{"checkout", "--ours", "--"}, toCheckoutOurs...)
		if _, err := RunGit(ctx, repoPath, checkoutArgs...); err != nil {
			return false, fmt.Errorf("checkout --ours (pointer wins): %w", err)
		}
		addArgs := append([]string{"add", "--"}, toCheckoutOurs...)
		if _, err := RunGit(ctx, repoPath, addArgs...); err != nil {
			return false, fmt.Errorf("git add after checkout --ours: %w", err)
		}
	}

	// remove files that exist only in base (deleted in both branches)
	if len(toRemove) > 0 {
		rmArgs := append([]string{"rm", "--cached", "--quiet", "--"}, toRemove...)
		if _, err := RunGit(ctx, repoPath, rmArgs...); err != nil {
			return false, fmt.Errorf("git rm --cached: %w", err)
		}
	}

	// stage rename-conflict files that should be kept
	if len(toAdd) > 0 {
		addArgs := append([]string{"add", "--"}, toAdd...)
		if _, err := RunGit(ctx, repoPath, addArgs...); err != nil {
			return false, fmt.Errorf("git add resolved files: %w", err)
		}
	}

	// continue the rebase
	_, contErr := runRebaseStep(ctx, repoPath, "--continue")

	// A non-zero exit here does NOT imply failure. git returns non-zero when it
	// commits this step and then halts on the NEXT conflicting commit. The only
	// reliable signal is the repo state: if the rebase is over, we are done; if
	// it is still running, there is another step to resolve.
	if !IsRebaseInProgress(repoPath) {
		return true, nil
	}
	if contErr == nil {
		return false, nil // advanced cleanly to the next step
	}
	// Still mid-rebase AND continue errored: fresh conflicts mean real progress.
	next, listErr := listUnmergedEntries(ctx, repoPath)
	if listErr == nil && len(next) > 0 {
		return false, nil
	}
	// Halted with nothing to resolve (e.g. the step became empty) — let the
	// non-conflict advancer decide between --continue and --skip rather than
	// erroring out, which would make the caller abort and re-wedge the ledger.
	return advanceNonConflictRebaseStep(ctx, repoPath)
}

// settleRebaseConflicts takes upstream's version of paths and keeps the replayed
// commit's version in SetAsideDir. The worktree files are normally git's own
// conflict output, which holds nothing else; one edited since is kept as well,
// in a folder of its own so the two versions cannot share a name.
func settleRebaseConflicts(ctx context.Context, repoPath string, paths []string, stages map[string]map[int]bool) error {
	var keep, edited []setAsideFile
	var repairs []conflictRepair
	for _, path := range paths {
		r := conflictRepair{path: path, mode: 0o644}
		for _, stage := range []int{2, 3} {
			if !stages[path][stage] {
				continue
			}
			data, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", fmt.Sprintf(":%d:%s", stage, path))
			if err != nil {
				return fmt.Errorf("read conflict stage for %s: %w", path, err)
			}
			data = append([]byte{}, data...) // non-nil even when empty: nil means deleted
			if stage == 2 {
				r.result = data
			} else {
				keep = append(keep, setAsideFile{path: path, data: data})
			}
		}
		full := filepath.Join(repoPath, filepath.FromSlash(path))
		info, err := os.Lstat(full)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil || !info.Mode().IsRegular():
			return fmt.Errorf("conflicted file is not a regular file: %s", path)
		default:
			r.mode = info.Mode().Perm()
			if r.found, err = os.ReadFile(full); err != nil {
				return err
			}
			if editedSinceRebaseStopped(repoPath, info.ModTime()) {
				edited = append(edited, setAsideFile{path: path, data: r.found})
			}
		}
		repairs = append(repairs, r)
	}
	if len(keep) > 0 {
		dir, err := setAside(repoPath, "conflict", keep)
		if err != nil {
			return err
		}
		slog.WarnContext(ctx, "a local commit conflicted with the team's changes and was set aside", "repo", repoPath, "files", len(keep), "kept_in", dir)
	}
	if len(edited) > 0 {
		dir, err := setAside(repoPath, "edited", edited)
		if err != nil {
			return err
		}
		slog.WarnContext(ctx, "a file edited during a sync conflict was set aside", "repo", repoPath, "files", len(edited), "kept_in", dir)
	}
	for _, r := range repairs {
		if err := r.apply(ctx, repoPath); err != nil {
			return fmt.Errorf("settle %s: %w", r.path, err)
		}
	}
	return nil
}

// editedSinceRebaseStopped reports whether modified is later than the moment git
// stopped: it writes the conflicted files first and stopped-sha after them.
// Without that file it cannot tell, and says yes: a spare copy costs nothing.
func editedSinceRebaseStopped(repoPath string, modified time.Time) bool {
	dir, _ := rebaseStateDir(repoPath)
	info, err := os.Stat(filepath.Join(dir, "stopped-sha"))
	return err != nil || modified.After(info.ModTime())
}

// advanceNonConflictRebaseStep moves a rebase past a step that halted with
// nothing to resolve — normally a replayed commit whose changes are already
// upstream, so replaying it would produce an empty commit.
//
// It tries `--continue` first and only escalates to `--skip` when git itself
// says the step is empty. It deliberately never skips blindly: `--skip` DROPS
// the current commit, so guessing here would silently discard a real session.
func advanceNonConflictRebaseStep(ctx context.Context, repoPath string) (done bool, err error) {
	// a branch moved during this pass's --continue reads as an empty step, and
	// --skip cannot finish it either
	if RebaseBranchMoved(ctx, repoPath) {
		return false, ErrRebaseBranchMoved
	}
	contOut, contErr := runRebaseStep(ctx, repoPath, "--continue")
	if !IsRebaseInProgress(repoPath) {
		return true, nil
	}
	if contErr == nil {
		return false, nil // advanced to the next step
	}

	// Decide "is this step empty?" STRUCTURALLY, not by reading git's prose.
	// Message matching would break the moment git is running under a non-English
	// locale (or rewords a hint), and the failure mode is silent: we would report
	// "nothing to resolve", the caller would abort, and the ledger would re-wedge.
	// runRebaseStep pins LC_ALL=C so the text is stable, but the structural check
	// is what we actually trust; the text is only a fallback for odd git builds.
	//
	// A replayed commit is empty exactly when nothing is staged and nothing is
	// conflicted: git has already applied the changes and found no delta.
	//
	// This is the ONLY signal. An earlier revision also accepted git's prose as a
	// fallback, which was strictly unsafe: a pre-commit hook that rejects
	// --continue while real changes are still staged can easily emit "--skip" or
	// "nothing to commit" in its own output, and that would have overridden the
	// structural check and silently dropped a genuine commit. `--skip` DISCARDS
	// work, so the only tolerable error direction here is refusing to skip.
	if errors.Is(contErr, context.DeadlineExceeded) || errors.Is(contErr, context.Canceled) {
		return false, fmt.Errorf("rebase --continue did not finish within the step budget: %w", contErr)
	}
	if !rebaseStepIsEmpty(ctx, repoPath) {
		return false, fmt.Errorf("rebase halted with nothing to resolve: %s",
			SanitizeOutput(strings.TrimSpace(contOut)))
	}
	// the branch can also move during the --continue above
	if RebaseBranchMoved(ctx, repoPath) {
		return false, ErrRebaseBranchMoved
	}

	skipOut, skipErr := runRebaseStep(ctx, repoPath, "--skip")
	if !IsRebaseInProgress(repoPath) {
		return true, nil
	}
	if skipErr != nil {
		return false, fmt.Errorf("rebase --skip: %s: %w",
			SanitizeOutput(strings.TrimSpace(skipOut)), skipErr)
	}
	return false, nil
}

// rebaseStepIsEmpty reports whether the halted rebase step would produce an
// empty commit: nothing staged AND nothing conflicted. Language-independent.
func rebaseStepIsEmpty(ctx context.Context, repoPath string) bool {
	if unmerged, err := listUnmergedEntries(ctx, repoPath); err != nil || len(unmerged) > 0 {
		return false
	}
	// `diff --cached --quiet` exits 0 when the index matches HEAD (nothing to
	// commit) and 1 when there are staged changes.
	_, err := RunGit(ctx, repoPath, "diff", "--cached", "--quiet")
	return err == nil
}

// runRebaseStep runs a `git rebase <arg>` with the editor disabled so git never
// blocks waiting for a commit message, and with the C locale pinned so any
// diagnostic we do read is stable regardless of the user's language settings.
//
// commit.gpgsign=false / tag.gpgsign=false mirror RunGit's hardening (run.go).
// `--continue` COMMITS, so a repo whose config enables passphrase-protected
// signing makes it hang or die on a TTY-less daemon. The rebase is then left
// halted with a clean, conflict-free index — indistinguishable from the
// upstream-equivalent-commit halt that advanceNonConflictRebaseStep skips, and
// skipping it would discard a resolution that was staged but never recorded.
// Matters more now that this runs in a loop that can fire hundreds of times.
func runRebaseStep(ctx context.Context, repoPath, arg string) (string, error) {
	args := []string{"-C", repoPath, "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}
	args = append(args, RenameDetectionFlags(ctx)...)
	args = append(args, "rebase", arg)
	cmd := commandContext(ctx, "git", args...)
	cmd.Dir = repoPath
	cmd.Env = append(cmd.Environ(), "GIT_EDITOR=true", "LC_ALL=C", "LANG=C")
	out, err := cmd.CombinedOutput()
	if err != nil && ctx.Err() != nil {
		// a killed git prints nothing; say what actually happened instead of
		// letting the caller read an empty output as "halted with nothing to resolve"
		return string(out), fmt.Errorf("git rebase %s: %w", arg, ctx.Err())
	}
	return string(out), err
}

// lfsPointerPrefix is the first line of every Git LFS pointer file.
//
// Duplicated from internal/lfs rather than imported: internal/lfs depends on
// gitutil, so importing it back would create a cycle. The value is fixed by the
// LFS spec (https://github.com/git-lfs/git-lfs/blob/main/docs/spec.md), so it
// cannot drift.
const lfsPointerPrefix = "version https://git-lfs.github.com/spec/v1"

// maxLFSPointerSize bounds how many bytes we read to classify a blob. Real
// pointers are ~130 bytes; anything larger is content by definition.
const maxLFSPointerSize = 200

// isLFSPointerBlob reports whether the given blob content is a COMPLETE, valid
// LFS pointer.
//
// The full shape is required, not just the version prefix. A truncated pointer
// — or a short artifact that merely starts with the spec line — must not win a
// conflict against valid content: downstream LFS parsing would reject it, so
// "winning" would mean committing an unusable blob over a good one. Mirrors the
// validation in lfs.ParsePointer, which gitutil cannot import (lfs depends on
// gitutil, so the import would cycle).
func isLFSPointerBlob(content string) bool {
	if len(content) > maxLFSPointerSize || !strings.HasPrefix(content, lfsPointerPrefix) {
		return false
	}
	var haveOID, haveSize bool
	for _, line := range strings.Split(strings.TrimSpace(content), "\n") {
		switch {
		case strings.HasPrefix(line, "oid "):
			// require a non-empty, hex-shaped digest with its algorithm prefix
			oid := strings.TrimPrefix(line, "oid ")
			if !strings.HasPrefix(oid, "sha256:") {
				return false
			}
			digest := strings.TrimPrefix(oid, "sha256:")
			if digest == "" || strings.ContainsAny(digest, " \t") {
				return false
			}
			haveOID = true
		case strings.HasPrefix(line, "size "):
			size, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "size ")), 10, 64)
			if err != nil || size <= 0 {
				return false
			}
			haveSize = true
		}
	}
	return haveOID && haveSize
}

// pointerWinsStage decides a content conflict where the two sides disagree
// about HYDRATION STATE rather than content: one side is an LFS pointer, the
// other is the hydrated bytes.
//
// Returns the index stage to keep (2 = branch being rebased onto, 3 = commit
// being replayed), or 0 when both sides are the same kind and the caller should
// fall back to its normal rule.
//
// Why the pointer always wins: a hydrated file committed in place breaks the
// LFS linkage, and every subsequent push is rejected with "LFS objects are
// missing" — a permanent, repo-wide wedge (see .claude/rules/cache-only-design.md
// and the 2026-04-25 incident). The pointer side loses nothing, because the
// bytes it references are already in the LFS store.
//
// The rule is a semilattice join — commutative, associative, idempotent — so
// two replicas resolving the same conflict independently reach the same answer.
// The positional rule (always take the replaying side) has no such property and
// therefore has no fixed point.
func pointerWinsStage(ctx context.Context, repoPath, path string) int {
	onto, err := readIndexStage(ctx, repoPath, 2, path)
	if err != nil {
		return 0
	}
	replayed, err := readIndexStage(ctx, repoPath, 3, path)
	if err != nil {
		return 0
	}

	ontoIsPointer := isLFSPointerBlob(onto)
	replayedIsPointer := isLFSPointerBlob(replayed)
	switch {
	case ontoIsPointer && !replayedIsPointer:
		return 2
	case replayedIsPointer && !ontoIsPointer:
		return 3
	default:
		return 0 // same kind on both sides — no opinion
	}
}

// readIndexStage returns the blob content for one stage of a conflicted path.
func readIndexStage(ctx context.Context, repoPath string, stage int, path string) (string, error) {
	return RunGit(ctx, repoPath, "cat-file", "blob", fmt.Sprintf(":%d:%s", stage, path))
}

// unmergedEntry represents one stage of an unmerged file in the git index.
type unmergedEntry struct {
	stage int // 1=base, 2=theirs (target branch), 3=ours (commit being replayed)
	path  string
}

// HasUnmergedEntries reports whether repoPath's index currently holds unmerged
// (conflicted) entries. An error means the probe could not run and is tagged
// with ErrConflictProbeFailed — it is NOT a report that the index is clean.
func HasUnmergedEntries(ctx context.Context, repoPath string) (bool, error) {
	entries, err := listUnmergedEntries(ctx, repoPath)
	if err != nil {
		return false, err
	}
	return len(entries) > 0, nil
}

// listUnmergedEntries returns all unmerged entries from the git index.
// Uses git ls-files --unmerged which correctly reports rename/rename,
// rename/delete, and content conflicts — unlike git diff --diff-filter=U
// which can miss files in rename conflict scenarios.
func listUnmergedEntries(ctx context.Context, repoPath string) ([]unmergedEntry, error) {
	var out string
	var err error
	for attempt := 1; attempt <= probeRetries; attempt++ {
		out, err = RunGit(ctx, repoPath, "ls-files", "--unmerged")
		if err == nil || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) || attempt == probeRetries {
			break // success, a canceled caller, a real git failure, or out of retries
		}
		// a probe that merely ran out of time under load is retried, not reported
		select {
		case <-time.After(probeRetryDelay):
		case <-ctx.Done():
		}
	}
	if err != nil {
		// Tag every probe FAILURE so callers can tell it from a probe RESULT.
		// The most likely error here is context cancellation (laptop sleep, VPN
		// flap, daemon shutdown), which kills git before it writes a byte of
		// stderr — an error that proves nothing about the index. Note that such
		// an error does not necessarily NAME cancellation: exec.CommandContext
		// only returns the context error when the context was already dead
		// before Start, and otherwise reports "signal: killed". See
		// ErrConflictProbeFailed in conflict.go.
		return nil, fmt.Errorf("%w: git ls-files --unmerged: %w", ErrConflictProbeFailed, err)
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return nil, nil
	}

	var entries []unmergedEntry
	for _, line := range strings.Split(out, "\n") {
		// format: <mode> <hash> <stage>\t<path>
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		path := parts[1]

		// parse stage from the metadata portion: "<mode> <hash> <stage>"
		meta := strings.Fields(parts[0])
		if len(meta) < 3 {
			continue
		}
		stage := 0
		switch meta[2] {
		case "1":
			stage = 1
		case "2":
			stage = 2
		case "3":
			stage = 3
		default:
			continue
		}

		entries = append(entries, unmergedEntry{stage: stage, path: path})
	}

	return entries, nil
}

// groupByPath groups unmerged entries by file path, returning a map of
// path -> stages present (indexed by stage number).
func groupByPath(entries []unmergedEntry) map[string]map[int]bool {
	result := make(map[string]map[int]bool)
	for _, e := range entries {
		if result[e.path] == nil {
			result[e.path] = make(map[int]bool)
		}
		result[e.path][e.stage] = true
	}
	return result
}

// listConflictedFiles returns the list of files with unresolved merge conflicts.
// Kept for backward compatibility but prefer listUnmergedEntries for rename-aware resolution.
func listConflictedFiles(ctx context.Context, repoPath string) ([]string, error) {
	out, err := RunGit(ctx, repoPath, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// matchesSafePrefix checks if a file path is safe to auto-resolve.
// Uses most-specific-prefix-wins semantics: the longest matching prefix
// determines the outcome. This mirrors manifest.ResolveModeFor — e.g.,
// allow "data/", deny "data/proprietary/", allow "data/proprietary/public/"
// correctly resolves data/proprietary/public/readme.md as safe.
func matchesSafePrefix(path string, prefixes []string, denyPrefixes []string) bool {
	bestLen := 0
	safe := false
	for _, prefix := range prefixes {
		if strings.HasPrefix(path, prefix) && len(prefix) > bestLen {
			bestLen = len(prefix)
			safe = true
		}
	}
	for _, deny := range denyPrefixes {
		if strings.HasPrefix(path, deny) && len(deny) >= bestLen {
			bestLen = len(deny)
			safe = false
		}
	}
	return safe
}

// immutablePathsKey marks a context whose repository never renames paths.
type immutablePathsKey struct{}

// WithImmutablePaths marks ctx as operating on a repository whose paths never
// move: a Ledger, where session and plan directories are append-only. Rebase
// steps under such a context skip git's rename detection, which otherwise runs
// over every tracked path on every replayed commit (47k-65k paths per step on
// 2026-10-07, minutes per step in the background band). Team context pulls are
// marked too: rare real renames there cost less than the false rename/delete
// conflicts its look-alike discussion files produce (see pullTeamContext). A
// project checkout must not be marked; there a rename can legitimately race an
// edit under the old name, so the detection stays on.
func WithImmutablePaths(ctx context.Context) context.Context {
	return context.WithValue(ctx, immutablePathsKey{}, true)
}

// HasImmutablePaths reports whether ctx was marked with WithImmutablePaths.
func HasImmutablePaths(ctx context.Context) bool {
	v, _ := ctx.Value(immutablePathsKey{}).(bool)
	return v
}

// RenameDetectionFlags returns the git -c flags that disable rename detection
// when ctx carries WithImmutablePaths, and nothing otherwise.
func RenameDetectionFlags(ctx context.Context) []string {
	if !HasImmutablePaths(ctx) {
		return nil
	}
	return []string{"-c", "merge.renames=false", "-c", "diff.renames=false"}
}

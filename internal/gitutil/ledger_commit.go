package gitutil

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sageox/ox/internal/lfs/pointer"
	"github.com/sageox/ox/internal/sacred"
)

// CommitLedgerSnapshot commits the ledger index as an IMMUTABLE, pre-validated
// tree, closing the validation↔commit TOCTOU that a `git add` + validate +
// `git commit` pair leaves open (PR #811 review, Greptile P1; PR #910 review,
// CodeRabbit).
//
// Two porcelain shapes both re-read mutable state at commit time:
//
//   - a bare `git commit` re-reads the whole INDEX, so a concurrent daemon
//     `pull --rebase --autostash` can stage an unchecked blob (a stash-pop
//     conflict's markers) between the check and the commit;
//   - `git commit -- <pathspec>` re-reads the WORKTREE at those paths, so any
//     writer that does not take the advisory repo lock — raw human git, an
//     editor, the session recorder — can swap validated bytes for unvalidated
//     ones after validation ran.
//
// This commits exactly the tree it validated:
//
//  1. `git write-tree` on the repository index fails closed on unmerged
//     (UU/UD) entries, so a live conflict never reaches step 2.
//  2. With pathspecs, a temporary index is built from HEAD plus the
//     repository index's entries under those paths (deletions included) and
//     snapshotted with write-tree; that tree is what `git commit -- <pathspec>`
//     would have produced had it read the index instead of the worktree.
//     Without pathspecs the whole-index tree from step 1 is used.
//  3. Only the blobs the tree changes vs its parent are validated: index mode
//     (ValidateLedgerEntryMode) and content (ValidateLedgerBlob). LFS artifact
//     names require pointers unless the same immutable tree registers storage=git. An
//     unchanged blob was vetted when first committed; scanning the whole tree
//     would cost O(repo) and risk flagging historical content.
//  4. ADR-024 backstop: the same immutable delta is refused if it would delete
//     a mass of sacred files.
//  5. `git commit-tree` commits that exact tree and `git update-ref` advances
//     the branch with a compare-and-swap on the old tip — a concurrent writer
//     is neither swept into THIS commit nor able to silently clobber the ref.
//
// This is what `git commit` does internally (write-tree → commit-tree →
// update-ref); the only differences are the validation in the middle, the
// immutability of the committed tree, and that hooks never run (callers
// previously passed --no-verify, so nothing is lost).
//
// The caller MUST hold WithRepoLock from before its first git add through
// this call: the lock is what keeps other ox processes from replacing index
// entries mid-transaction; the immutable tree is what keeps everyone else out.
//
// Returns committed=false with nil error when the snapshot equals the parent's
// tree — the "nothing to commit" idempotency callers rely on.
func CommitLedgerSnapshot(ctx context.Context, repoPath, message string, pathspecs ...string) (committed bool, err error) {
	return commitLedgerSnapshot(ctx, repoPath, message, nil, nil, pathspecs...)
}

// CommitLedgerSessionDeletion commits a snapshot after the caller has confirmed
// and staged removal of the named sessions. Only those sessions are exempt from
// the mass-deletion limit; all other staged content is validated as usual.
// If the commit fails, restore those sessions from current HEAD so their staged
// deletions cannot block later automatic snapshots.
// The caller must hold WithRepoLock from before staging through this call.
func CommitLedgerSessionDeletion(ctx context.Context, repoPath, message string, sessionNames []string, pathspecs ...string) (bool, error) {
	if len(sessionNames) == 0 {
		return false, errors.New("session deletion requires explicit session names")
	}
	for _, name := range sessionNames {
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
			return false, fmt.Errorf("invalid session name %q", name)
		}
	}
	committed, err := commitLedgerSnapshot(ctx, repoPath, message, nil, sessionNames, pathspecs...)
	if err != nil {
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		args := []string{"ls-tree", "-z", "--name-only", "HEAD", "--"}
		for _, name := range sessionNames {
			args = append(args, ":(top,literal)sessions/"+name)
		}
		// A selected session may have only been staged, never committed. Passing
		// that missing path to restore would prevent restoration of the others.
		tracked, restoreErr := cleanGitOutput(restoreCtx, repoPath, args...)
		if restoreErr == nil && len(tracked) > 0 {
			args = []string{"restore", "--source=HEAD", "--staged", "--worktree", "--"}
			for _, path := range splitNUL(tracked) {
				args = append(args, ":(top,literal)"+path)
			}
			_, restoreErr = RunGit(restoreCtx, repoPath, args...)
		}
		if restoreErr != nil {
			return false, errors.Join(err, fmt.Errorf("restore deleted sessions: %w", restoreErr))
		}
	}
	return committed, err
}

// AmendLedgerSnapshot replaces HEAD with its tree plus only the staged paths
// named by the caller. It preserves every parent, the message and the original
// author, and leaves unrelated index entries alone. The caller must hold
// WithRepoLock from before staging. This is for the redaction gate's scoped
// repairs; it never converts an amendment into a new child commit.
func AmendLedgerSnapshot(ctx context.Context, repoPath string, pathspecs ...string) (bool, error) {
	if len(pathspecs) == 0 {
		return false, errors.New("amending Ledger requires explicit paths")
	}
	if err := IsSafeForGitOps(repoPath); err != nil {
		return false, err
	}
	if _, err := writeIndexTree(ctx, repoPath, nil); err != nil {
		return false, err
	}
	tip, err := currentBranchTip(ctx, repoPath)
	if err != nil {
		return false, err
	}
	if tip == "" {
		return false, errors.New("cannot amend an unborn Ledger branch")
	}
	tree, err := writeScopedIndexTree(ctx, repoPath, tip, pathspecs)
	if err != nil {
		return false, err
	}
	oldTree, err := cleanGitOutput(ctx, repoPath, "rev-parse", tip+"^{tree}")
	if err != nil {
		return false, err
	}
	if tree == strings.TrimSpace(string(oldTree)) {
		return false, nil
	}
	metadata, err := cleanGitOutput(ctx, repoPath, "show", "-s", "--format=%P%x00%an%x00%ae%x00%aI%x00%B", tip)
	if err != nil {
		return false, err
	}
	fields := strings.SplitN(string(metadata), "\x00", 5)
	if len(fields) != 5 {
		return false, errors.New("invalid Ledger commit metadata")
	}
	parents := strings.Fields(fields[0])
	parent := ""
	if len(parents) > 0 {
		parent = parents[0]
	}
	if err := validateLedgerTree(ctx, repoPath, tip, tree); err != nil {
		return false, err
	}
	// Check only the repaired paths against the original parent. Newly
	// quarantined files are not historical deletions, and an unrelated
	// confirmed session deletion in HEAD must not block the repair.
	if err := assertNoSacredMassDeletion(ctx, repoPath, parent, tree, nil, nil, pathspecs...); err != nil {
		return false, err
	}
	authorEnv := []string{"GIT_AUTHOR_NAME=" + fields[1], "GIT_AUTHOR_EMAIL=" + fields[2], "GIT_AUTHOR_DATE=" + fields[3]}
	if err := commitTreeToBranch(ctx, repoPath, tree, parents, tip, strings.TrimSuffix(fields[4], "\n"), authorEnv); err != nil {
		return false, err
	}
	return true, nil
}

// CommitLedgerSnapshotPreserving is CommitLedgerSnapshot for a caller that
// deletes tracked sacred paths after preserving their full bytes in
// .sageox/cache. preserved lists those ledger-relative paths. Each one is
// exempt from the mass-deletion count only if the sha256 of its cache file
// equals the sha256 of the blob the parent commit holds; a missing, short, or
// different cache file leaves the path counted. Beyond the patch rejects and
// summary requests the guard never counts (assertNoSacredMassDeletion), no
// other path is exempt, and there is no switch that disables the guard.
func CommitLedgerSnapshotPreserving(ctx context.Context, repoPath, message string, preserved []string, pathspecs ...string) (committed bool, err error) {
	return commitLedgerSnapshot(ctx, repoPath, message, preserved, nil, pathspecs...)
}

func commitLedgerSnapshot(ctx context.Context, repoPath, message string, preserved, deletedSessions []string, pathspecs ...string) (bool, error) {
	// Never mutate the ledger mid-rebase: moving the branch ref under a rebase
	// consumes the replay step (see .claude/rules/cache-only-design.md).
	if err := IsSafeForGitOps(repoPath); err != nil {
		return false, fmt.Errorf("unsafe Ledger commit: %w", err)
	}

	// Global fail-closed check on the real index, even for a path-scoped
	// commit: git refuses every commit while any stage is unresolved, and the
	// temporary index below would otherwise hide the conflict from write-tree.
	tree, err := writeIndexTree(ctx, repoPath, nil)
	if err != nil {
		return false, err
	}
	parent, err := currentBranchTip(ctx, repoPath)
	if err != nil {
		return false, err
	}

	if len(pathspecs) > 0 {
		tree, err = writeScopedIndexTree(ctx, repoPath, parent, pathspecs)
		if err != nil {
			return false, err
		}
	}

	if parent != "" {
		parentTree, err := cleanGitOutput(ctx, repoPath, "rev-parse", "--verify", parent+"^{tree}")
		if err != nil {
			return false, fmt.Errorf("resolve parent tree: %w", err)
		}
		if strings.TrimSpace(string(parentTree)) == tree {
			return false, nil
		}
	}

	// A scoped tree differs from parent only under pathspecs, so its whole
	// delta is what this commit publishes. Filtering by pathspecs again would
	// break an exclude pathspec on an unborn branch: validation lists that
	// tree with ls-tree, which refuses exclude magic.
	if err := commitLedgerTree(ctx, repoPath, tree, parent, parent, message, preserved, deletedSessions...); err != nil {
		return false, err
	}
	return true, nil
}

// commitLedgerTree validates tree's delta from parent, refuses it if it deletes
// a mass of sacred files, and commits tree onto parent, moving the branch only
// while it still points at tip: parent for a snapshot, the replaced commit for
// a squash.
func commitLedgerTree(ctx context.Context, repoPath, tree, parent, tip, message string, preserved []string, deletedSessions ...string) error {
	if err := validateLedgerTree(ctx, repoPath, parent, tree); err != nil {
		return err
	}
	if err := assertNoSacredMassDeletion(ctx, repoPath, parent, tree, preserved, deletedSessions); err != nil {
		return err
	}
	var parents []string
	if parent != "" {
		parents = []string{parent}
	}
	return commitTreeToBranch(ctx, repoPath, tree, parents, tip, message, nil)
}

// StageLedgerBlob writes data as a blob and stages it at path (slash-separated,
// relative to the repository root, mode 100644), returning the blob id. The
// worktree is never read, so a commit of path through CommitLedgerSnapshot
// carries exactly data whatever happens to the file on disk. The caller must
// hold WithRepoLock.
func StageLedgerBlob(ctx context.Context, repoPath, path string, data []byte) (string, error) {
	out, err := runPlumbing(ctx, repoPath, data, nil, "hash-object", "-w", "--stdin")
	if err != nil {
		return "", fmt.Errorf("store blob for %s: %w", path, err)
	}
	oid := strings.TrimSpace(string(out))
	if _, err := runPlumbing(ctx, repoPath, nil, nil, "update-index", "--add", "--cacheinfo", "100644,"+oid+","+path); err != nil {
		return "", fmt.Errorf("stage %s: %w", path, err)
	}
	return oid, nil
}

// writeScopedIndexTree builds a temporary index holding parent's tree with the
// repository index's entries under pathspecs layered on top — additions,
// modifications, and deletions alike — and returns the tree it snapshots to.
// The worktree is never consulted; only index entries the caller already staged
// can reach the commit.
//
// The temporary index lives in the OS temp dir and is removed on return, so an
// interrupted run leaves nothing inside the clone.
func writeScopedIndexTree(ctx context.Context, repoPath, parent string, pathspecs []string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "ox-ledger-index-")
	if err != nil {
		return "", fmt.Errorf("create temporary index: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	scopedEnv := []string{"GIT_INDEX_FILE=" + filepath.Join(tmpDir, "index")}

	if parent == "" {
		if _, err := runPlumbing(ctx, repoPath, nil, scopedEnv, "read-tree", "--empty"); err != nil {
			return "", fmt.Errorf("initialize temporary index: %w", err)
		}
	} else if _, err := runPlumbing(ctx, repoPath, nil, scopedEnv, "read-tree", parent); err != nil {
		return "", fmt.Errorf("read parent tree into temporary index: %w", err)
	}

	// update-index --index-info consumes "<mode> SP <oid> SP <stage> TAB <path>"
	// records; mode 0 removes the path. Emit removals first so a deletion in
	// the repository index also deletes from the snapshot, then the live
	// entries exactly as ls-files --stage prints them. Both read the
	// repository's own index (no GIT_INDEX_FILE).
	var indexInfo []byte
	if parent != "" {
		args := append([]string{"diff-index", "--cached", "--name-only", "--diff-filter=D", "--no-renames", "-z", parent, "--"}, pathspecs...)
		deleted, err := cleanGitOutput(ctx, repoPath, args...)
		if err != nil {
			return "", fmt.Errorf("list staged Ledger deletions: %w", err)
		}
		for _, path := range splitNUL(deleted) {
			indexInfo = append(indexInfo, "0 0000000000000000000000000000000000000000 0\t"+path+"\x00"...)
		}
	}
	args := append([]string{"ls-files", "--stage", "-z", "--"}, pathspecs...)
	staged, err := cleanGitOutput(ctx, repoPath, args...)
	if err != nil {
		return "", fmt.Errorf("list staged Ledger entries: %w", err)
	}
	indexInfo = append(indexInfo, staged...)

	if len(indexInfo) > 0 {
		if _, err := runPlumbing(ctx, repoPath, indexInfo, scopedEnv, "update-index", "-z", "--index-info"); err != nil {
			return "", fmt.Errorf("stage Ledger paths into temporary index: %w", err)
		}
	}
	return writeIndexTree(ctx, repoPath, scopedEnv)
}

// assertNoSacredMassDeletion fails a ledger commit whose snapshot (parent→tree)
// would delete more than sacred.MassDeleteThreshold files under a sacred
// prefix. It runs AFTER snapshotting and BEFORE writing the commit, so the
// check binds exactly the tree being committed.
//
// Patch rejects (*.rej) and summary requests (*.needs-summary) do not count:
// they are not session or plan content, and gitserver.EnsureGitignoreBeforeCommit
// untracks them all before commits such as the session upload's (#1443).
//
// Fail-closed, matching validateLedgerTree: an unborn branch (parent=="") has
// no deletions and passes; if the diff itself cannot be computed the caller
// must NOT commit, so the error propagates rather than defaulting to "safe".
func assertNoSacredMassDeletion(ctx context.Context, repoPath, parent, tree string, preserved, deletedSessions []string, pathspecs ...string) error {
	if parent == "" {
		return nil // first commit: nothing pre-existing to delete
	}
	args := append([]string{"diff-tree", "--no-commit-id", "--name-only", "-r", "--diff-filter=D", parent, tree, "--"}, pathspecs...)
	out, err := cleanGitOutput(ctx, repoPath, args...)
	if err != nil {
		return fmt.Errorf("sacred mass-delete guard: git diff-tree %s..%s: %w",
			shortOID(parent), shortOID(tree), err)
	}
	deleted := sacred.Filter(strings.Split(string(out), "\n"))
	deleted = slices.DeleteFunc(deleted, func(path string) bool {
		for _, name := range deletedSessions {
			if strings.HasPrefix(path, "sessions/"+name+"/") {
				return true
			}
		}
		if strings.HasSuffix(path, ".rej") || strings.HasSuffix(path, ".needs-summary") {
			return true
		}
		return slices.Contains(preserved, path) && cacheHoldsBlob(ctx, repoPath, parent, path)
	})
	if len(deleted) <= sacred.MassDeleteThreshold {
		return nil
	}
	// Loud alert: this is a data-loss event caught at the last line of defense.
	slog.ErrorContext(ctx, "REFUSING ledger commit: sacred mass-deletion detected",
		"repo", repoPath,
		"sacred_deletions", len(deleted),
		"threshold", sacred.MassDeleteThreshold,
		"sample", sampleStrings(deleted, 5))
	return fmt.Errorf("refusing commit: would delete %d files under sacred paths (%s) in one commit, "+
		"exceeds guard threshold %d — likely a sparse/GC-reconcile wipe (see ADR-024); "+
		"there is no override",
		len(deleted), strings.Join(sacred.Prefixes, ", "), sacred.MassDeleteThreshold)
}

// ReadBlob returns the exact bytes rev tracks at path (for example "HEAD"
// and "sessions/<name>/meta.json"). Unlike RunGit, it does not sanitize the
// output: credential patterns can span JSON fields, so sanitizing would
// corrupt content that holds no credential.
func ReadBlob(ctx context.Context, repoPath, rev, path string) ([]byte, error) {
	return cleanGitOutput(ctx, repoPath, "cat-file", "blob", rev+":"+path)
}

// cacheHoldsBlob reports whether .sageox/cache/<path> holds exactly the bytes
// of the blob parent tracks at path (sha256 equal), i.e. deleting the tracked
// path loses nothing. Any read failure answers false so the path stays counted.
func cacheHoldsBlob(ctx context.Context, repoPath, parent, path string) bool {
	cached, err := os.ReadFile(filepath.Join(repoPath, ".sageox", "cache", filepath.FromSlash(path)))
	if err != nil {
		return false
	}
	blob, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", parent+":"+path)
	if err != nil {
		return false
	}
	return sha256.Sum256(cached) == sha256.Sum256(blob)
}

// commitTreeToBranch commits an already-validated tree onto parent and advances
// the current branch ref with a compare-and-swap on tip, the value the ref
// must still hold, so a concurrent commit fails this update rather than being
// silently overwritten.
func commitTreeToBranch(ctx context.Context, repoPath, tree string, parents []string, tip, message string, authorEnv []string) error {
	args := []string{"commit-tree", tree, "-m", message}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	out, err := runPlumbing(ctx, repoPath, nil, authorEnv, args...)
	if err != nil {
		return fmt.Errorf("git commit-tree: %w", err)
	}
	commit := strings.TrimSpace(string(out))
	if commit == "" {
		return errors.New("git commit-tree returned an empty commit id")
	}

	refBytes, err := cleanGitOutput(ctx, repoPath, "symbolic-ref", "HEAD")
	if err != nil {
		return fmt.Errorf("resolve HEAD ref: %w", err)
	}
	branchRef := strings.TrimSpace(string(refBytes))

	// CAS: only advance if the ref still points at tip. On an unborn branch the
	// empty old value tells git the ref must still not exist, so a concurrent
	// first commit fails this update instead of being silently overwritten.
	upd := []string{"update-ref", "-m", "ox: " + message, branchRef, commit, tip}
	if _, err := cleanGitOutput(ctx, repoPath, upd...); err != nil {
		return fmt.Errorf("advance %s (concurrent ledger commit?): %w", branchRef, err)
	}
	return nil
}

// sampleStrings returns at most n elements of s, for bounded log output.
func sampleStrings(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// shortOID abbreviates a git object id for log/error readability.
func shortOID(oid string) string {
	if len(oid) > 8 {
		return oid[:8]
	}
	return oid
}

// LedgerPointer is one LFS pointer a Ledger commit would introduce.
type LedgerPointer struct {
	Path string
	OID  string
	Size int64
}

// PointerVerifier decides which pointers ox may commit. It returns, keyed by
// pointer Path, a reason for every pointer it cannot vouch for as uploaded;
// pointers absent from the map are proven. A non-nil error means it could not
// decide at all, and every unit that carries a pointer is then held, because a
// commit ox makes must always be pushable. It lives behind a function type
// because internal/lfs imports this package.
type PointerVerifier func(ctx context.Context, repoPath string, pointers []LedgerPointer) (unproven map[string]string, err error)

// HeldLedgerUnit is a session directory (or, outside sessions/, one file) the
// automatic commit left staged and uncommitted.
type HeldLedgerUnit struct {
	Unit   string // "sessions/<name>" or the file path
	Reason string
	Files  int // changed files in the unit
}

// LedgerCommitReport accounts for every unit the automatic commit was offered:
// Offered == Included + len(Held). Units are whole session directories or
// single non-session files; deletions ride along and are not counted.
type LedgerCommitReport struct {
	Committed bool // a commit was created
	Offered   int
	Included  int // units in the commit
	Held      []HeldLedgerUnit
}

// UnitPolicy decides whether a changed unit ("sessions/<name>" or a file path)
// must be held back from an automatic Ledger commit (for example, a session
// whose publication was refused by the secret guard or held on this machine).
// Returning a non-empty reason holds the unit back without blocking other units.
type UnitPolicy func(ctx context.Context, repoPath, unit string) (holdReason string)

// CommitLedgerSnapshotHolding is the automatic-writer form of
// CommitLedgerSnapshot: one unit that cannot be committed never blocks the
// rest. Every changed unit is validated from the immutable tree; a unit with a
// refused file, or a session LFS pointer the verifier cannot vouch for, is
// reverted to its parent state inside the committed tree (the whole session
// directory, never half a session) and stays staged in the index. The remainder
// is committed through the same validate, mass-deletion and compare-and-swap
// path as CommitLedgerSnapshot, so every existing guarantee holds. Operational
// failures (a git error, a mid-rebase repo, an unresolved conflict) still fail
// the call. verify == nil holds every unit that carries a pointer.
func CommitLedgerSnapshotHolding(ctx context.Context, repoPath, message string, verify PointerVerifier, pathspecs ...string) (*LedgerCommitReport, error) {
	return CommitLedgerSnapshotHoldingWithPolicy(ctx, repoPath, message, verify, nil, pathspecs...)
}

// CommitLedgerSnapshotHoldingWithPolicy is CommitLedgerSnapshotHolding with an
// additional per-unit policy checked immediately before committing the tree.
func CommitLedgerSnapshotHoldingWithPolicy(ctx context.Context, repoPath, message string, verify PointerVerifier, policy UnitPolicy, pathspecs ...string) (*LedgerCommitReport, error) {
	report := &LedgerCommitReport{}
	if err := IsSafeForGitOps(repoPath); err != nil {
		return report, fmt.Errorf("unsafe Ledger commit: %w", err)
	}
	tree, err := writeIndexTree(ctx, repoPath, nil)
	if err != nil {
		return report, err
	}
	parent, err := currentBranchTip(ctx, repoPath)
	if err != nil {
		return report, err
	}
	if len(pathspecs) > 0 {
		if tree, err = writeScopedIndexTree(ctx, repoPath, parent, pathspecs); err != nil {
			return report, err
		}
	}
	if same, err := sameTreeAsParent(ctx, repoPath, parent, tree); err != nil || same {
		return report, err
	}

	entries, err := changedTreeEntries(ctx, repoPath, parent, tree)
	if err != nil {
		return report, err
	}
	units := map[string][]treeEntry{}
	unitFiles := map[string]int{}
	var order []string
	for _, entry := range entries {
		unit := ledgerUnit(entry.path)
		if _, ok := unitFiles[unit]; !ok {
			order = append(order, unit)
		}
		units[unit] = append(units[unit], entry)
		unitFiles[unit]++
	}
	if policy != nil && parent != "" {
		deleted, err := deletedTreePaths(ctx, repoPath, parent, tree)
		if err != nil {
			return report, err
		}
		for _, p := range deleted {
			unit := ledgerUnit(p)
			if _, ok := unitFiles[unit]; !ok {
				order = append(order, unit)
			}
			unitFiles[unit]++
		}
	}
	report.Offered = len(order)

	held := map[string]string{}
	pointers := map[string][]LedgerPointer{}
	for _, unit := range order {
		if policy != nil {
			if reason := policy(ctx, repoPath, unit); reason != "" {
				held[unit] = reason
				continue
			}
		}
		for _, entry := range units[unit] {
			refusal, err := validateLedgerEntry(ctx, repoPath, tree, entry)
			if err != nil {
				return report, err
			}
			if refusal != nil {
				held[unit] = refusal.Error()
				break
			}
			if !isSessionContentPath(entry.path) {
				continue
			}
			blob, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", entry.oid)
			if err != nil {
				return report, fmt.Errorf("inspect staged Ledger blob %s: %w", entry.path, err)
			}
			// a non-pointer here is a storage=git file (validated above)
			if oid, size, perr := pointer.Parse(string(blob)); perr == nil {
				pointers[unit] = append(pointers[unit], LedgerPointer{Path: entry.path, OID: oid, Size: size})
			}
		}
	}

	var toVerify []LedgerPointer
	for _, unit := range order {
		if _, bad := held[unit]; !bad {
			toVerify = append(toVerify, pointers[unit]...)
		}
	}
	if len(toVerify) > 0 {
		var unproven map[string]string
		var verifyErr error
		if verify == nil {
			verifyErr = errors.New("no LFS upload verifier")
		} else {
			unproven, verifyErr = verify(ctx, repoPath, toVerify)
		}
		for _, unit := range order {
			if _, bad := held[unit]; bad {
				continue
			}
			for _, ptr := range pointers[unit] {
				if verifyErr != nil {
					held[unit] = fmt.Sprintf("%s: LFS upload could not be verified: %v", ptr.Path, verifyErr)
					break
				}
				if reason, ok := unproven[ptr.Path]; ok {
					held[unit] = fmt.Sprintf("%s: LFS object not known to be uploaded: %s", ptr.Path, reason)
					break
				}
			}
		}
	}

	var heldPrefixes []string
	for _, unit := range order {
		reason, bad := held[unit]
		if !bad {
			continue
		}
		report.Held = append(report.Held, HeldLedgerUnit{Unit: unit, Reason: reason, Files: unitFiles[unit]})
		heldPrefixes = append(heldPrefixes, unit)
		slog.WarnContext(ctx, "ledger.commit.held", "unit", unit, "files", unitFiles[unit], "reason", reason)
	}
	report.Included = report.Offered - len(report.Held)

	if len(heldPrefixes) > 0 {
		if tree, err = revertUnitsInTree(ctx, repoPath, tree, parent, heldPrefixes); err != nil {
			return report, err
		}
		if same, err := sameTreeAsParent(ctx, repoPath, parent, tree); err != nil || same {
			return report, err
		}
	}
	if err := commitLedgerTree(ctx, repoPath, tree, parent, parent, message, nil); err != nil {
		return report, err
	}
	report.Committed = true
	return report, nil
}

func sameTreeAsParent(ctx context.Context, repoPath, parent, tree string) (bool, error) {
	if parent == "" {
		return false, nil
	}
	parentTree, err := cleanGitOutput(ctx, repoPath, "rev-parse", "--verify", parent+"^{tree}")
	if err != nil {
		return false, fmt.Errorf("resolve parent tree: %w", err)
	}
	return strings.TrimSpace(string(parentTree)) == tree, nil
}

// ledgerUnit names the unit of exclusion for path: the whole session
// directory for session content, the file itself otherwise.
func ledgerUnit(path string) string {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(path)), "/")
	if len(parts) >= 3 && parts[0] == "sessions" && parts[1] != "" {
		return "sessions/" + parts[1]
	}
	return strings.Join(parts, "/")
}

// revertUnitsInTree returns tree with every path under the given units put
// back to parent's state (absent when parent lacks it). Units are a session
// directory or a single file path, matched literally.
func revertUnitsInTree(ctx context.Context, repoPath, tree, parent string, units []string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "ox-ledger-hold-")
	if err != nil {
		return "", fmt.Errorf("create temporary index: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmpDir, "index")}
	if _, err := runPlumbing(ctx, repoPath, nil, env, "read-tree", tree); err != nil {
		return "", fmt.Errorf("read tree into temporary index: %w", err)
	}
	var info []byte
	for _, unit := range units {
		spec := ":(top,literal)" + unit
		current, err := runPlumbing(ctx, repoPath, nil, env, "ls-files", "-z", "--", spec, ":(top,literal)"+unit+"/")
		if err != nil {
			return "", fmt.Errorf("list held unit %s: %w", unit, err)
		}
		for _, path := range splitNUL(current) {
			info = append(info, "0 0000000000000000000000000000000000000000 0\t"+path+"\x00"...)
		}
		if parent == "" {
			continue
		}
		prior, err := cleanGitOutput(ctx, repoPath, "ls-tree", "-r", "-z", parent, "--", spec, ":(top,literal)"+unit+"/")
		if err != nil {
			return "", fmt.Errorf("read held unit %s from parent: %w", unit, err)
		}
		// ls-tree: "<mode> SP <type> SP <oid> TAB <path>"; index-info wants "<mode> SP <oid> SP <stage> TAB <path>"
		for _, rec := range splitNUL(prior) {
			tab := strings.IndexByte(rec, '\t')
			fields := strings.Fields(rec[:max(tab, 0)])
			if tab < 0 || len(fields) < 3 {
				return "", fmt.Errorf("unexpected ls-tree record %q", rec)
			}
			info = append(info, fields[0]+" "+fields[2]+" 0\t"+rec[tab+1:]+"\x00"...)
		}
	}
	if len(info) > 0 {
		if _, err := runPlumbing(ctx, repoPath, info, env, "update-index", "-z", "--index-info"); err != nil {
			return "", fmt.Errorf("revert held units: %w", err)
		}
	}
	return writeIndexTree(ctx, repoPath, env)
}

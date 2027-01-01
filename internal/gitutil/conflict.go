package gitutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/lfs/pointer"
	"github.com/sageox/ox/internal/secretguard"
	"github.com/sageox/ox/internal/session/pipeline"
)

// ConflictMarkerStart is git's textual conflict marker. We look for it as a
// line prefix (not merely a substring) so legitimate content that happens to
// contain the literal characters mid-line — a quoted diff in a session
// transcript, for instance — doesn't false-positive.
const ConflictMarkerStart = "<<<<<<<"

// conflictMarkerSeparator and conflictMarkerEnd finish a conflict hunk. Either
// line can appear alone in real content, so the scan only trusts them in order.
const (
	conflictMarkerSeparator = "======="
	conflictMarkerEnd       = ">>>>>>>"
)

// ErrConflictProbeFailed marks an error as "we could not determine whether the
// index holds conflicts", which is a different fact from "the index holds
// conflicts". The distinction is load-bearing: a context deadline or a canceled
// daemon kills `git ls-files --unmerged` before it produces any output, so the
// resulting error carries ZERO information about index state. Reporting such an
// error as a conflict suspended sync on provably clean clones and minted a
// RequiresConfirm issue nothing could clear (#962).
//
// It exists to keep the MESSAGE honest — the wrapper must not assert a
// conclusion the probe never reached. It is NOT a reliable transient/durable
// discriminator, and callers must not use it as one: an unreadable .git/index
// carries it too and fails identically forever. A caller that has to know the
// index state must re-read it (HasUnmergedEntries) rather than classify this
// error, because the error text cannot distinguish the two.
var ErrConflictProbeFailed = errors.New("could not determine index state")

// HasConflictMarkers reports whether the file at path contains an unresolved
// git conflict marker.
//
// This exists because `git add` does not refuse a conflicted path — it takes
// the file's current working-tree content, markers included, and stages it
// as "resolved." A caller that adds a conflicted path alongside genuinely
// clean changes and then commits bakes the markers permanently into history.
// Callers that stage files for an unattended/automatic commit MUST check
// this first and exclude (or refuse on) any match; git will not do it for
// them.
func HasConflictMarkers(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	return HasConflictMarkersBytes(data), nil
}

// HasConflictMarkersBytes is the scan behind HasConflictMarkers, taking raw
// content directly. Use this when the content under inspection isn't (or
// might not be) the working-tree file — e.g. a staged git blob read via
// `git show :<path>`, which can differ from what's currently on disk.
//
// It also catches an orphaned tail whose opening marker is gone: a ">>>>>>>"
// line anywhere below a line that is exactly "=======".
func HasConflictMarkersBytes(data []byte) bool {
	sawSeparator := false
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case strings.HasPrefix(line, ConflictMarkerStart):
			return true
		case strings.TrimSuffix(line, "\r") == conflictMarkerSeparator:
			sawSeparator = true
		case sawSeparator && strings.HasPrefix(line, conflictMarkerEnd):
			return true
		}
	}
	return false
}

// ValidateLedgerBlob rejects bytes that an automatic Ledger writer must never
// publish. Conflict markers are invalid in every Ledger artifact; session
// metadata additionally has a structural JSON contract that Git cannot enforce.
// Canonical LFS artifact names must contain pointers. Storage=git exceptions
// are applied only by the tree validator after reading the committed manifest.
//
// Keep this check content-only so both staged-index validators and immutable
// tree commits can enforce the same invariant without re-reading the worktree.
func ValidateLedgerBlob(path string, data []byte) error {
	return validateLedgerBlob(path, data, "")
}

// storage must come from meta.json in the immutable tree being validated.
func validateLedgerBlob(path string, data []byte, storage string) error {
	if HasConflictMarkersBytes(data) {
		return fmt.Errorf("%s contains an unresolved conflict", path)
	}
	// Inspect immutable tree bytes, including plain-Git plan artifacts, storage=git
	// imports and session metadata. Pointer-only checks cannot protect these.
	if isSessionPath(path) || IsPlanArtifactPath(path) {
		if len(data) > sessionPublicationScanLimit {
			return fmt.Errorf("%s exceeds publication scan limit (%d bytes)", path, sessionPublicationScanLimit)
		}
		if err := secretguard.ValidateContent(path, secretScanView(path, data)); err != nil {
			return fmt.Errorf("%s refused: %w", path, err)
		}
	}
	if isSessionContentPath(path) && storage != "git" {
		if _, _, err := pointer.Parse(string(data)); err != nil {
			return fmt.Errorf("%s must contain an LFS pointer (upload content before committing): %w", path, err)
		}
	}
	if isSessionMetaPath(path) {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(data, &object); err != nil || object == nil {
			return fmt.Errorf("%s contains invalid JSON object", path)
		}
	}
	return nil
}

// Git index entry modes. A tree entry is one of these four; anything else is
// corrupt.
const (
	gitModeFile       = "100644"
	gitModeExecutable = "100755"
	gitModeSymlink    = "120000"
	gitModeGitlink    = "160000"
)

// ValidateLedgerEntryMode rejects index entry types no ox writer produces
// under sessions/. Content validation alone is not enough there: Git stores a
// symbolic link's TARGET as the blob, so a link whose target text is a valid
// JSON object passes ValidateLedgerBlob and the ledger publishes
// sessions/<name>/meta.json as a symlink. A gitlink has no blob at all.
//
// Scoped to the session tree deliberately. ValidateStagedLedgerCommit also
// vets LFS reconcile's squash of hand-made unpushed history, and refusing a
// human's symlink elsewhere in the ledger would wedge push repair.
func ValidateLedgerEntryMode(path, mode string) error {
	if !isSessionPath(path) {
		return nil
	}
	switch mode {
	case gitModeFile, gitModeExecutable:
		return nil
	case gitModeSymlink:
		return fmt.Errorf("%s is a symbolic link, not a regular file", path)
	case gitModeGitlink:
		return fmt.Errorf("%s is a submodule (gitlink), not a regular file", path)
	default:
		return fmt.Errorf("%s has unsupported index mode %q", path, mode)
	}
}

// ValidateStagedLedgerCommit validates the exact blobs currently staged for an
// automatic Ledger commit. The caller MUST hold WithRepoLock from before its
// first git add through the subsequent commit; otherwise another ox process
// could replace an already-validated index entry before commit.
//
// The index is snapshotted with write-tree and the resulting tree is compared
// to HEAD, so validation reads immutable objects rather than the mutable index
// or worktree. A live unmerged index fails at write-tree before git add can
// accidentally mark a conflicted path resolved. When pathspecs are supplied,
// only blobs that the path-scoped commit can publish are scanned; the
// unmerged-index check remains global because git refuses every commit while
// any index stage is unresolved.
//
// Validation alone leaves a window: `git commit -- <pathspec>` re-reads the
// WORKTREE at commit time, not the index just validated. Callers that commit
// must use CommitLedgerSnapshot, which validates and commits one immutable
// tree, instead of pairing this function with a porcelain commit.
func ValidateStagedLedgerCommit(ctx context.Context, repoPath string, pathspecs ...string) error {
	if err := IsSafeForGitOps(repoPath); err != nil {
		return fmt.Errorf("unsafe Ledger commit: %w", err)
	}
	tree, err := writeIndexTree(ctx, repoPath, nil)
	if err != nil {
		return err
	}
	parent, err := currentBranchTip(ctx, repoPath)
	if err != nil {
		return err
	}
	return validateLedgerTree(ctx, repoPath, parent, tree, pathspecs...)
}

// validateLedgerTree validates every entry that tree adds or changes relative
// to parent (every entry, on an unborn branch where parent is ""), limited to
// pathspecs when given. Deletions have no blob and are always allowed here;
// the sacred mass-deletion guard is a separate check.
func validateLedgerTree(ctx context.Context, repoPath, parent, tree string, pathspecs ...string) error {
	entries, err := changedTreeEntries(ctx, repoPath, parent, tree, pathspecs...)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		refusal, err := validateLedgerEntry(ctx, repoPath, tree, entry)
		if err != nil {
			return err
		}
		if refusal != nil {
			return fmt.Errorf("refusing automatic Ledger commit: %w", refusal)
		}
	}
	return nil
}

// validateLedgerEntry checks one changed entry of tree. A non-nil refusal means
// the entry's content must not be committed (the caller decides whether that
// stops everything or holds back just the entry's unit); a non-nil err means
// git could not be asked, which says nothing about the content.
func validateLedgerEntry(ctx context.Context, repoPath, tree string, entry treeEntry) (refusal, err error) {
	if err := ValidateLedgerEntryMode(entry.path, entry.mode); err != nil {
		return err, nil
	}
	blob, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", entry.oid)
	if err != nil {
		return nil, fmt.Errorf("inspect staged Ledger blob %s: %w", entry.path, err)
	}
	storage := ""
	if isSessionContentPath(entry.path) {
		storage, err = ledgerContentStorage(ctx, repoPath, tree, entry.path)
		if err != nil {
			// the sibling manifest may itself be the refused file (a guard hit
			// in meta.json), which must hold this unit, not abort the batch
			return fmt.Errorf("inspect staged Ledger storage for %s: %w", entry.path, err), nil
		}
	}
	if err := validateLedgerBlob(entry.path, blob, storage); err != nil {
		return err, nil
	}
	return nil, nil
}

// ledgerContentStorage reads the sibling manifest from the exact commit tree.
// Looking at the worktree (or even the mutable index) here would let an
// uncommitted storage=git declaration bypass the content guard.
func ledgerContentStorage(ctx context.Context, repoPath, tree, contentPath string) (string, error) {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(contentPath)), "/")
	metaPath := strings.Join(parts[:2], "/") + "/meta.json"
	raw, err := cleanGitOutput(ctx, repoPath, "ls-tree", "-z", tree, "--", metaPath)
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "", nil
	}
	fields := strings.Fields(strings.SplitN(string(raw), "\t", 2)[0])
	if len(fields) != 3 {
		return "", fmt.Errorf("invalid metadata tree entry")
	}
	if err := ValidateLedgerEntryMode(metaPath, fields[0]); err != nil {
		return "", err
	}
	data, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", fields[2])
	if err != nil {
		return "", err
	}
	if err := ValidateLedgerBlob(metaPath, data); err != nil {
		return "", err
	}
	var meta struct {
		Files map[string]struct {
			Storage string `json:"storage"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return "", err
	}
	return meta.Files[strings.Join(parts[2:], "/")].Storage, nil
}

func isSessionContentPath(path string) bool {
	return isSessionPath(path) && slices.Contains(pipeline.LedgerContentFiles, filepath.Base(path))
}

// treeEntry is one non-deleted path in a tree delta: its destination mode and
// object id.
type treeEntry struct {
	path string
	mode string
	oid  string
}

// changedTreeEntries lists the entries tree adds or modifies relative to
// parent, skipping deletions. With parent == "" (unborn branch) every entry in
// tree is returned. Rename detection is off so every record is one path.
func changedTreeEntries(ctx context.Context, repoPath, parent, tree string, pathspecs ...string) ([]treeEntry, error) {
	if parent == "" {
		args := append([]string{"ls-tree", "-r", "-z", tree, "--"}, pathspecs...)
		raw, err := cleanGitOutput(ctx, repoPath, args...)
		if err != nil {
			return nil, fmt.Errorf("list Ledger tree: %w", err)
		}
		var entries []treeEntry
		// ls-tree -z: "<mode> SP <type> SP <oid> TAB <path>" per record.
		for _, rec := range splitNUL(raw) {
			tab := strings.IndexByte(rec, '\t')
			if tab < 0 {
				continue
			}
			fields := strings.Fields(rec[:tab])
			if len(fields) < 3 {
				return nil, fmt.Errorf("unexpected ls-tree record %q", rec)
			}
			entries = append(entries, treeEntry{path: rec[tab+1:], mode: fields[0], oid: fields[2]})
		}
		return entries, nil
	}
	args := append([]string{"diff-tree", "-r", "-z", "--no-renames", parent, tree, "--"}, pathspecs...)
	raw, err := cleanGitOutput(ctx, repoPath, args...)
	if err != nil {
		return nil, fmt.Errorf("diff Ledger trees: %w", err)
	}
	// diff-tree -r -z: ":<srcmode> <dstmode> <srcoid> <dstoid> <status>" NUL
	// "<path>" NUL per record.
	toks := splitNUL(raw)
	var entries []treeEntry
	for i := 0; i+1 < len(toks); i += 2 {
		fields := strings.Fields(strings.TrimPrefix(toks[i], ":"))
		if len(fields) < 5 {
			return nil, fmt.Errorf("unexpected diff-tree record %q", toks[i])
		}
		if strings.HasPrefix(fields[4], "D") {
			continue
		}
		entries = append(entries, treeEntry{path: toks[i+1], mode: fields[1], oid: fields[3]})
	}
	return entries, nil
}

// deletedTreePaths lists paths removed in tree relative to parent.
func deletedTreePaths(ctx context.Context, repoPath, parent, tree string) ([]string, error) {
	if parent == "" {
		return nil, nil
	}
	raw, err := cleanGitOutput(ctx, repoPath, "diff-tree", "-r", "-z", "--no-renames", "--diff-filter=D", "--name-only", parent, tree)
	if err != nil {
		return nil, fmt.Errorf("diff deleted Ledger paths: %w", err)
	}
	return splitNUL(raw), nil
}

// writeIndexTree snapshots an index into an immutable tree and returns its
// id. extraEnv selects an alternate index (GIT_INDEX_FILE); nil means the
// repository's own. write-tree refuses unmerged entries, so a live conflict
// fails closed here.
func writeIndexTree(ctx context.Context, repoPath string, extraEnv []string) (string, error) {
	out, err := runPlumbing(ctx, repoPath, nil, extraEnv, "write-tree")
	if err != nil {
		return "", fmt.Errorf("snapshot Ledger index (unresolved conflict in index?): %w", err)
	}
	tree := strings.TrimSpace(string(out))
	if tree == "" {
		return "", errors.New("git write-tree returned an empty tree id")
	}
	return tree, nil
}

// currentBranchTip returns the commit HEAD resolves to, or "" on an unborn
// branch. Managed Ledgers normally have a HEAD; supporting an unborn clone
// keeps the guard fail-closed without making initial bootstrap a special case.
func currentBranchTip(ctx context.Context, repoPath string) (string, error) {
	out, err := cleanGitOutput(ctx, repoPath, "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		if _, headErr := cleanGitOutput(ctx, repoPath, "symbolic-ref", "--quiet", "HEAD"); headErr == nil {
			return "", nil // a branch name with no commit yet
		}
		return "", fmt.Errorf("resolve HEAD: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

const producedCommitsKey = "produced_commits"

// gitObjectID is a full SHA-1 or SHA-256 object name exactly as git prints it.
var gitObjectID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// secretScanView returns the bytes the secret guard scans for path. Session
// metadata records the commits a recording produced as bare object IDs, and a
// bare 40-hex string is also the legacy Sourcegraph token shape, so the full
// catalog refused every recording that committed. Only exact object IDs inside
// that one array are removed, and every other byte is kept as-is, so the view
// never hides a value the original would expose to the guard. Any other shape,
// a duplicated key or invalid JSON scans the original bytes. Publication always
// sends the original bytes.
func secretScanView(path string, data []byte) []byte {
	if !isSessionMetaPath(path) {
		return data
	}
	start, end, ok := producedCommitsSpan(data)
	if !ok {
		return data
	}
	var commits []string
	if json.Unmarshal(data[start:end], &commits) != nil {
		return data
	}
	kept := make([]string, 0, len(commits))
	for _, sha := range commits {
		if !gitObjectID.MatchString(sha) {
			kept = append(kept, sha)
		}
	}
	array, err := json.Marshal(kept)
	if err != nil {
		return data
	}
	view := make([]byte, 0, len(data))
	view = append(view, data[:start]...)
	view = append(view, array...)
	return append(view, data[end:]...)
}

// producedCommitsSpan returns the byte range of the value of the one top-level
// produced_commits key. Keys are compared decoded, so an escaped spelling still
// counts. ok is false for a duplicated key or anything but one JSON object.
func producedCommitsSpan(data []byte) (start, end int, ok bool) {
	d := json.NewDecoder(bytes.NewReader(data))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return 0, 0, false
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return 0, 0, false
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return 0, 0, false
		}
		if key != producedCommitsKey {
			continue
		}
		if ok {
			return 0, 0, false
		}
		end = int(d.InputOffset())
		start = end - len(value)
		if start < 0 || !bytes.Equal(data[start:end], value) {
			return 0, 0, false
		}
		ok = true
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') {
		return 0, 0, false
	}
	if _, err := d.Token(); err != io.EOF {
		return 0, 0, false
	}
	return start, end, ok
}

func isSessionMetaPath(path string) bool {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(path)), "/")
	return len(parts) == 3 && parts[0] == "sessions" && parts[1] != "" && parts[2] == "meta.json"
}

// isSessionPath reports whether path lives inside a session directory — the
// tree ox writers own exclusively and always populate with regular files.
func isSessionPath(path string) bool {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(path)), "/")
	return len(parts) >= 3 && parts[0] == "sessions" && parts[1] != ""
}

// IsPlanArtifactPath includes every plan artifact, including companions and
// their preserved relative-link copies. Keep in sync with planArtifactPathspec.
func IsPlanArtifactPath(path string) bool {
	path = filepath.ToSlash(filepath.Clean(path))
	return strings.HasPrefix(path, "data/plans/")
}

func splitNUL(data []byte) []string {
	trimmed := bytes.TrimRight(data, "\x00")
	if len(trimmed) == 0 {
		return nil
	}
	parts := bytes.Split(trimmed, []byte{0})
	paths := make([]string, 0, len(parts))
	for _, part := range parts {
		paths = append(paths, string(part))
	}
	return paths
}

// cleanGitOutput runs local Git plumbing without RunGit's output sanitization;
// staged JSON bytes and object ids must round-trip byte-for-byte.
func cleanGitOutput(ctx context.Context, repoPath string, args ...string) ([]byte, error) {
	return runPlumbing(ctx, repoPath, nil, nil, args...)
}

// runPlumbing is cleanGitOutput with optional stdin and extra environment, for
// commands such as update-index --index-info against an alternate index.
// Signing is disabled explicitly: commit-tree honors commit.gpgsign and an
// unattended daemon can never satisfy a passphrase prompt. The filter.lfs.*
// overrides are RunGit's: checkout-index smudges too, and the .lfsconfig it
// would obey is written by anyone who can push.
func runPlumbing(ctx context.Context, repoPath string, stdin []byte, extraEnv []string, args ...string) ([]byte, error) {
	full := []string{"-C", repoPath, "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "log.showSignature=false",
		"-c", "filter.lfs.smudge=cat", "-c", "filter.lfs.clean=cat",
		"-c", "filter.lfs.process=", "-c", "filter.lfs.required=false"}
	full = append(full, args...)
	cmd := commandContext(ctx, "git", full...)
	cmd.Dir = repoPath
	cmd.Env = append(gitCommandEnv(ctx, repoPath, args), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "LANG=C")
	cmd.Env = append(cmd.Env, extraEnv...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// unresolvedEditAge is how long a conflicted file that somebody started to edit
// is left for them. A file still holding exactly what git wrote has nobody
// working on it and is settled at once.
const unresolvedEditAge = time.Hour

// ResolveAutostashConflicts clears the conflicts pull --autostash can leave
// behind while exiting successfully with an unmerged index.
//
//   - sessions/<name>/meta.json is merged field by field (mergeSessionMeta).
//   - A file `ox plan save` writes (isPlanSaveFile) keeps the stash's local
//     copy, as a rebase of data/ keeps the local commit.
//   - Any other path, and anything above that cannot be merged, takes
//     upstream's version, and the local one is kept in SetAsideDir.
//
// The last rule is why this returns a usable clone for every conflict. Refusing
// used to be the answer there, and since nothing else ever resolved it, one
// file stopped every later pull and push of the clone for good.
//
// It still refuses, for a later cycle to retry, while another git operation is
// in flight, while somebody is editing the conflicted file (unresolvedEditAge),
// and when a version cannot be read and so could not be kept.
// The caller must hold WithRepoLock. No commits are made or stashes removed.
func ResolveAutostashConflicts(ctx context.Context, repoPath string, safePrefixes, denyPrefixes []string) (bool, error) {
	// A pull killed after "Created autostash" strands the change under
	// MERGE_AUTOSTASH and blocks every later autostash pull; put it back
	// first, so any conflict it raises is handled below like the others.
	if _, err := RestoreLeftoverAutostash(ctx, repoPath); err != nil {
		return false, fmt.Errorf("restore leftover autostash: %w", err)
	}
	entries, err := listUnmergedEntries(ctx, repoPath)
	if err != nil {
		// Deliberately unwrapped: listUnmergedEntries already tags this with
		// ErrConflictProbeFailed and names the command, and any prefix added
		// here would re-assert the conclusion the probe never reached.
		return false, err
	}
	if len(entries) == 0 {
		return false, nil
	}
	for _, marker := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		if _, err := os.Stat(filepath.Join(repoPath, ".git", marker)); !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("cannot recover autostash while %s is present or unreadable", marker)
		}
	}
	var repairs []conflictRepair
	var keep []setAsideFile
	for path, stages := range groupByPath(entries) {
		r, kept, err := planConflictRepair(ctx, repoPath, path, stages, matchesSafePrefix(path, safePrefixes, denyPrefixes))
		if err != nil {
			return false, err
		}
		repairs = append(repairs, r)
		keep = append(keep, kept...)
	}
	// Every version is validated, and the local ones are on disk, before the
	// index or worktree is touched.
	if len(keep) > 0 {
		dir, err := setAside(repoPath, "conflict", keep)
		if err != nil {
			return false, err
		}
		slog.WarnContext(ctx, "local changes conflicted with the team's and were set aside", "repo", repoPath, "files", len(keep), "kept_in", dir)
	}
	for _, r := range repairs {
		if err := r.apply(ctx, repoPath); err != nil {
			return false, fmt.Errorf("resolve %s: %w", r.path, err)
		}
	}
	return true, nil
}

// conflictRepair is the decided outcome for one conflicted path.
type conflictRepair struct {
	path string
	// found is the worktree file when the repair was planned; nil if missing.
	found []byte
	// result is the content to write and stage; nil deletes the path.
	result []byte
	mode   os.FileMode
}

// planConflictRepair decides one path's outcome without changing anything, and
// returns the local versions that outcome leaves out.
func planConflictRepair(ctx context.Context, repoPath, path string, stages map[int]bool, mergeable bool) (conflictRepair, []setAsideFile, error) {
	var raw [4][]byte
	for stage := 1; stage <= 3; stage++ {
		if !stages[stage] {
			continue
		}
		// Read raw blobs: RunGit sanitizes output and must not rewrite metadata.
		data, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", fmt.Sprintf(":%d:%s", stage, path))
		if err != nil {
			return conflictRepair{}, nil, fmt.Errorf("read conflict stage for %s: %w", path, err)
		}
		raw[stage] = append([]byte{}, data...) // non-nil even when empty: nil means "no such version"
	}

	// Stage 2 is upstream. Stage 3 is the stash: the local, uncommitted copy.
	r := conflictRepair{path: path, result: raw[2], mode: 0o644}
	keepLocal := stages[3]
	switch {
	case !mergeable || !stages[2] || !stages[3]:
	case isPlanSaveFile(path) && stages[1]:
		r.result, keepLocal = raw[3], false
	case isSessionMetaPath(path):
		base := raw[1]
		if base == nil {
			base = []byte("{}")
		}
		if merged, clean, err := mergeSessionMeta(base, raw[2], raw[3]); err == nil {
			r.result, keepLocal = merged, !clean
		} else if !json.Valid(raw[2]) && json.Valid(raw[3]) {
			r.result, keepLocal = raw[3], false
		}
	}
	var keep []setAsideFile
	if keepLocal {
		keep = append(keep, setAsideFile{path: path, data: raw[3]})
	}

	fullPath := filepath.Join(repoPath, filepath.FromSlash(path))
	info, err := os.Lstat(fullPath)
	touched := time.Time{}
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Somebody removed the file; the index records when the conflict arose.
		if stages[2] && stages[3] {
			if idx, statErr := os.Stat(filepath.Join(repoPath, ".git", "index")); statErr == nil {
				touched = idx.ModTime()
			}
		}
	case err != nil || !info.Mode().IsRegular():
		return conflictRepair{}, nil, fmt.Errorf("conflicted file is missing or not a regular file: %s", path)
	default:
		r.mode = info.Mode().Perm()
		if r.found, err = os.ReadFile(fullPath); err != nil {
			return conflictRepair{}, nil, err
		}
		untouched, err := isGitConflictOutput(ctx, repoPath, raw, r.found)
		if err != nil {
			return conflictRepair{}, nil, err
		}
		// An earlier pass may have written the repair but failed to stage it.
		if !untouched && !bytes.Equal(r.found, r.result) {
			touched = info.ModTime()
			keep = append(keep, setAsideFile{path: path + ".edited", data: r.found})
		}
	}
	if !touched.IsZero() && time.Since(touched) < unresolvedEditAge {
		if r.found == nil {
			return conflictRepair{}, nil, fmt.Errorf("conflicted file is missing or not a regular file: %s", path)
		}
		return conflictRepair{}, nil, fmt.Errorf("conflict in %s requires manual resolution: it has additional edits or is not an autostash conflict", path)
	}
	return r, keep, nil
}

// isGitConflictOutput reports whether found is what git itself left in the
// worktree for this conflict, so replacing it cannot lose somebody's edits.
func isGitConflictOutput(ctx context.Context, repoPath string, raw [4][]byte, found []byte) (bool, error) {
	for stage := 2; stage <= 3; stage++ {
		// delete/modify and binary conflicts leave one side's version as it was
		if raw[stage] != nil && bytes.Equal(found, raw[stage]) {
			return true, nil
		}
	}
	if raw[2] == nil || raw[3] == nil {
		return false, nil
	}
	tmp, err := os.MkdirTemp("", "ox-autostash-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmp)
	var files [4]string
	for stage := 1; stage <= 3; stage++ {
		files[stage] = filepath.Join(tmp, strconv.Itoa(stage))
		if err := os.WriteFile(files[stage], raw[stage], 0o600); err != nil {
			return false, err
		}
	}
	// The exit status is the number of conflicts, so only the output matters.
	expected, err := commandContext(ctx, "git", "-C", repoPath, "merge-file", "-p",
		"-L", "Updated upstream", "-L", "Stash base", "-L", "Stashed changes", files[2], files[1], files[3]).Output()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return false, err
	}
	return bytes.Equal(found, expected), nil
}

// apply writes and stages the decided content, unless the file changed since.
func (r conflictRepair) apply(ctx context.Context, repoPath string) error {
	fullPath := filepath.Join(repoPath, filepath.FromSlash(r.path))
	if err := refuseSymlinks(repoPath, filepath.Dir(fullPath)); err != nil {
		return err
	}
	return fileutil.WithFileLock(ctx, fullPath, func() error {
		current, err := os.ReadFile(fullPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if (current == nil) != (r.found == nil) || !bytes.Equal(current, r.found) {
			return fmt.Errorf("conflicted file changed during recovery: %s", r.path)
		}
		if r.result == nil {
			if err := os.Remove(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			_, err := RunGit(ctx, repoPath, "--literal-pathspecs", "rm", "--cached", "--sparse", "--quiet", "--ignore-unmatch", "--", r.path)
			return err
		}
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			return err
		}
		if err := fileutil.AtomicWriteBytes(fullPath, r.result, r.mode); err != nil {
			return err
		}
		// --force: the path is tracked, whatever .gitignore says about it
		_, err = RunGit(ctx, repoPath, "--literal-pathspecs", "add", "--sparse", "--force", "--", r.path)
		return err
	})
}

// isPlanSaveFile reports whether path is a file `ox plan save` rewrites in a
// plan dir. events.jsonl is merge=union and review records are immutable, so
// they are left out: keeping one side there would drop the other's entries.
func isPlanSaveFile(path string) bool {
	parts := strings.Split(path, "/")
	if len(parts) < 4 || parts[0] != "data" || parts[1] != "plans" || parts[2] == "" {
		return false
	}
	if len(parts) == 5 {
		return parts[3] == "companions" && parts[4] != ""
	}
	switch parts[3] {
	case "plan.md", "annotations.json", "meta.json", "plan.html", "hero.svg":
		return len(parts) == 4
	}
	return false
}

// counterValue reads a counter from a conflict stage decoded with
// json.Decoder.UseNumber, so an integral value arrives as json.Number and a
// non-integral one is rejected by Int64 rather than silently truncated.
func counterValue(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	n, err := number.Int64()
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

package gitutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sageox/ox/internal/sessionid"
)

// A session deleted from the Ledger upstream stays deleted (sageox/ox#1103).
// Deleting a session is how its owner takes content off the Ledger, which may
// be public. Two paths used to put it back from another machine: a finalize
// that committed its stale local copy after the pull removed it, and a
// finalize committed before the pull, whose rebase resolved the modify/delete
// conflict in favor of the local side and replayed the session's new files
// cleanly. Neither is wrong on its own terms, so the rule is enforced where
// every pusher meets: the branch about to be pushed.
//
// "Deleted upstream" means the upstream tip has no sessions/<name>/ but an
// earlier upstream commit did. A session that never reached upstream is new,
// not deleted.

// ensureChangedPathIndex writes the commit-graph with changed-path filters,
// which let a path-limited walk of all history skip commits that cannot touch
// the path. Measured on 20,000 commits: 16s per walk without it, under 1s
// with it. The first write takes about as long as one unindexed walk; later
// writes reuse the stored filters and take a fraction of a second.
// Best-effort: without the index the walk is only slower.
func ensureChangedPathIndex(ctx context.Context, repoPath string) {
	_, _ = runPlumbing(ctx, repoPath, nil, nil, "commit-graph", "write", "--reachable", "--changed-paths")
}

// ErrAmbiguousRecording means a deleted recording has an ID but the local
// copy does not. Neither publication nor destructive cleanup is safe.
var ErrAmbiguousRecording = errors.New("cannot identify local recording in a reused session directory")

// SessionDeletedUpstream checks the recording as of the last fetch.
func SessionDeletedUpstream(ctx context.Context, repoPath, name, id string) (bool, error) {
	upstream, err := UpstreamTip(ctx, repoPath)
	if err != nil {
		return false, err
	}
	removed, err := sessionsDeletedAt(ctx, repoPath, upstream, []string{name})
	if err != nil {
		return false, err
	}
	return removed[name].matches(id)
}

// DeletedImportNames checks all native imports in one history walk. Unlike
// live recordings, their names include the full native UUID and never stand
// for drafts. An offline preview needs only trees, not deleted metadata blobs.
func DeletedImportNames(ctx context.Context, repoPath string, names []string) (map[string]bool, error) {
	if len(names) == 0 {
		return nil, nil
	}
	upstream, err := UpstreamTip(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	removed, err := removedSessionFiles(ctx, repoPath, upstream, names)
	if err != nil {
		return nil, err
	}
	deleted := make(map[string]bool)
	for _, file := range removed {
		deleted[file.name] = true
	}
	return deleted, nil
}

type removedIDs []string

func (ids removedIDs) matches(id string) (bool, error) {
	if !sessionid.IsValidSessionID(id) && slices.ContainsFunc(ids, sessionid.IsValidSessionID) {
		return false, ErrAmbiguousRecording
	}
	// For legacy upstream deletions the directory is the only identifier.
	return slices.Contains(ids, "") || slices.Contains(ids, id), nil
}

// DropSessionsDeletedUpstream removes every session the upstream branch
// deleted from each unpushed commit, so a push can never re-publish it. It
// returns the dropped session names. Commits left with no change are dropped;
// the rest keep their message and author. The dropped sessions also leave the
// index and the worktree, since a copy there is what the next commit would
// pick up again.
//
// It does nothing while the branch has diverged from its upstream: that push
// is refused as non-fast-forward, and the rebase that follows brings the
// deletion in before the next attempt. A merge commit among the unpushed
// commits cannot be rewritten here and fails closed.
//
// The caller must hold WithRepoLock, and must not push when this errors.
func DropSessionsDeletedUpstream(ctx context.Context, repoPath string) ([]string, error) {
	upstream, err := UpstreamTip(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	head, err := currentBranchTip(ctx, repoPath)
	if err != nil || head == "" {
		return nil, err
	}
	if head == upstream {
		return nil, nil
	}
	if ancestor, err := isAncestor(ctx, repoPath, upstream, head); err != nil || !ancestor {
		return nil, err
	}

	touched, err := cleanGitOutput(ctx, repoPath, "log", "--full-history", "-m", "--format=", "--name-only", "-z", "--no-renames", head, "^"+upstream, "--", "sessions/")
	if err != nil {
		return nil, fmt.Errorf("list sessions in unpushed commits: %w", err)
	}
	var names []string
	for _, path := range splitNUL(touched) {
		path = strings.TrimLeft(path, "\n")
		parts := strings.SplitN(path, "/", 3)
		if len(parts) == 3 && parts[0] == "sessions" && parts[1] != "" && !slices.Contains(names, parts[1]) {
			names = append(names, parts[1])
		}
	}
	removed, err := sessionsDeletedAt(ctx, repoPath, upstream, names)
	if err != nil || len(removed) == 0 {
		return nil, err
	}

	merges, err := cleanGitOutput(ctx, repoPath, "rev-list", "--merges", head, "^"+upstream)
	if err != nil {
		return nil, fmt.Errorf("list unpushed merges: %w", err)
	}
	if strings.TrimSpace(string(merges)) != "" {
		return nil, errors.New("unpushed merge commits touch sessions deleted from the Ledger; publication pending")
	}
	list, err := cleanGitOutput(ctx, repoPath, "rev-list", "--reverse", head, "^"+upstream)
	if err != nil {
		return nil, fmt.Errorf("list unpushed commits: %w", err)
	}

	commits := strings.Fields(string(list))
	// Check every outgoing snapshot, not just HEAD. A new recording at the
	// tip cannot make an older recording safe to publish in history.
	var deleted []string
	for name, ids := range removed {
		var stale, fresh bool
		for _, commit := range commits {
			exists, match, err := ids.matchCommit(ctx, repoPath, commit, name)
			if err != nil {
				return nil, fmt.Errorf("sessions/%s: %w", name, err)
			}
			if !exists {
				continue
			}
			if match {
				stale = true
			} else {
				fresh = true
			}
		}
		if stale && fresh {
			return nil, fmt.Errorf("multiple recordings share sessions/%s; publication pending", name)
		}
		if stale {
			deleted = append(deleted, name)
		}
	}
	if len(deleted) == 0 {
		return nil, nil
	}
	tmpDir, err := os.MkdirTemp("", "ox-ledger-index-")
	if err != nil {
		return nil, fmt.Errorf("create temporary index: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	indexEnv := []string{"GIT_INDEX_FILE=" + filepath.Join(tmpDir, "index")}
	// --force: with several unpushed commits, one commit's version of a file
	// can match neither HEAD nor the worktree, and git rm refuses it otherwise.
	// --cached keeps it an index-only removal either way.
	rmArgs := []string{"--literal-pathspecs", "rm", "-r", "-q", "--cached", "--force", "--sparse", "--ignore-unmatch", "--"}
	for _, name := range deleted {
		rmArgs = append(rmArgs, "sessions/"+name)
	}

	parent := upstream
	parentTree, err := treeOf(ctx, repoPath, upstream)
	if err != nil {
		return nil, err
	}
	for _, commit := range commits {
		if _, err := runPlumbing(ctx, repoPath, nil, indexEnv, "read-tree", commit); err != nil {
			return nil, fmt.Errorf("read unpushed commit: %w", err)
		}
		if _, err := runPlumbing(ctx, repoPath, nil, indexEnv, rmArgs...); err != nil {
			return nil, fmt.Errorf("drop deleted sessions from unpushed commit: %w", err)
		}
		tree, err := writeIndexTree(ctx, repoPath, indexEnv)
		if err != nil {
			return nil, err
		}
		if tree == parentTree {
			continue // the commit only re-added deleted sessions
		}
		metadata, err := cleanGitOutput(ctx, repoPath, "show", "-s", "--format=%an%x00%ae%x00%aI%x00%B", commit)
		if err != nil {
			return nil, err
		}
		fields := strings.SplitN(string(metadata), "\x00", 4)
		if len(fields) != 4 {
			return nil, errors.New("invalid Ledger commit metadata")
		}
		authorEnv := []string{"GIT_AUTHOR_NAME=" + fields[0], "GIT_AUTHOR_EMAIL=" + fields[1], "GIT_AUTHOR_DATE=" + fields[2]}
		out, err := runPlumbing(ctx, repoPath, nil, authorEnv, "commit-tree", tree, "-p", parent, "-m", strings.TrimSuffix(fields[3], "\n"))
		if err != nil {
			return nil, fmt.Errorf("git commit-tree: %w", err)
		}
		parent, parentTree = strings.TrimSpace(string(out)), tree
	}

	branch, err := cleanGitOutput(ctx, repoPath, "symbolic-ref", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("resolve HEAD ref: %w", err)
	}
	// Move the branch last. Until cleanup succeeds the original commits are
	// both the retry record and a recoverable copy of the clean files.
	if err := IsSafeForGitOps(repoPath); err != nil {
		return nil, err
	}
	for _, name := range deleted {
		if err := retireSession(ctx, repoPath, upstream, name); err != nil {
			return nil, err
		}
	}
	if _, err := cleanGitOutput(ctx, repoPath, "update-ref", "-m", "ox: drop sessions deleted from the Ledger", strings.TrimSpace(string(branch)), parent, head); err != nil {
		return nil, fmt.Errorf("move branch past dropped sessions (concurrent ledger commit?): %w", err)
	}
	return deleted, nil
}

// retireSession lets Git remove only clean tracked files. For a dirty session
// save the index separately: the worktree may contain a second edit to the
// same file. The Ledger cache survives reclones and isn't scanned for uploads.
func retireSession(ctx context.Context, repo, upstream, name string) error {
	path := "sessions/" + name
	spec := ":(literal)" + path
	status, err := cleanGitOutput(ctx, repo, "status", "--porcelain", "--ignored", "--untracked-files=all", "--", spec)
	if err != nil {
		return err
	}
	if len(status) == 0 {
		_, err = cleanGitOutput(ctx, repo, "rm", "-rq", "--ignore-unmatch", "--sparse", "--", spec)
		return err
	}
	base := repo
	for _, part := range []string{".sageox", "cache", "recovery"} {
		base = filepath.Join(base, part)
		if err := os.Mkdir(base, 0700); err != nil && !os.IsExist(err) {
			return err
		}
		if info, err := os.Lstat(base); err != nil || !info.IsDir() {
			return fmt.Errorf("unsafe session recovery directory: %s", base)
		}
	}
	dir, err := os.MkdirTemp(base, "deleted-session-*")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*\n"), 0600); err != nil {
		return err
	}
	// The session is absent upstream, so this patch stands alone even after
	// a reclone discards the old local commits.
	patch, err := cleanGitOutput(ctx, repo, "diff", "--cached", "--binary", "--no-ext-diff", "--no-textconv", "--no-renames", upstream, "--", spec)
	if err != nil {
		return err
	}
	if len(patch) > 0 {
		if err := os.WriteFile(filepath.Join(dir, "index.patch"), patch, 0600); err != nil {
			return err
		}
	}
	if err := os.Rename(filepath.Join(repo, path), filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
		return err
	}
	_, err = cleanGitOutput(ctx, repo, "rm", "-rq", "--cached", "--force", "--ignore-unmatch", "--sparse", "--", spec)
	return err
}

type removedSessionFile struct {
	name     string
	metaBlob string // empty for files other than meta.json
}

// Comparing merges against each parent also covers a merge that took the
// empty side and discarded the other parent's recording.
func removedSessionFiles(ctx context.Context, repoPath, rev string, names []string) ([]removedSessionFile, error) {
	if len(names) == 0 {
		return nil, nil
	}
	args := []string{"--literal-pathspecs", "ls-tree", "--name-only", "-z", rev, "--"}
	for _, name := range names {
		args = append(args, "sessions/"+name)
	}
	out, err := cleanGitOutput(ctx, repoPath, args...)
	if err != nil {
		return nil, fmt.Errorf("list sessions at upstream: %w", err)
	}
	present := splitNUL(out)
	var absent []string
	for _, name := range names {
		if !slices.Contains(present, "sessions/"+name) {
			absent = append(absent, name)
		}
	}
	if len(absent) == 0 {
		return nil, nil
	}

	// One walk of all upstream history for every absent session. It is not
	// bounded by the time in a session's name: that comes from the recording
	// machine's clock, and a fast clock would put the name after the commits
	// that added and deleted the session, so a delete would read as new.
	ensureChangedPathIndex(ctx, repoPath)
	args = []string{"--literal-pathspecs", "log", "--full-history", "-m", "--format=", "--raw", "--no-abbrev", "--diff-filter=D", "-z", "--no-renames", rev, "--"}
	for _, name := range absent {
		args = append(args, "sessions/"+name+"/")
	}
	out, err = cleanGitOutput(ctx, repoPath, args...)
	if err != nil {
		return nil, fmt.Errorf("search upstream history for sessions: %w", err)
	}
	var files []removedSessionFile
	// Each raw deletion contains the blob ID from the parent that actually
	// lost the file. Reading commit^ would always pick the first parent.
	for pair := range slices.Chunk(splitNUL(out), 2) {
		if len(pair) != 2 {
			return nil, errors.New("incomplete session deletion record")
		}
		fields := strings.Fields(pair[0])
		parts := strings.SplitN(pair[1], "/", 3)
		if len(fields) != 5 || fields[4] != "D" || len(parts) != 3 {
			return nil, errors.New("invalid session deletion record")
		}
		file := removedSessionFile{name: parts[1]}
		if parts[2] == "meta.json" {
			file.metaBlob = fields[2]
		}
		files = append(files, file)
	}
	return files, nil
}

func sessionsDeletedAt(ctx context.Context, repoPath, rev string, names []string) (map[string]removedIDs, error) {
	files, err := removedSessionFiles(ctx, repoPath, rev, names)
	if err != nil {
		return nil, err
	}
	removed := make(map[string]removedIDs)
	content := make(map[string]bool)
	for _, file := range files {
		name := file.name
		if file.metaBlob == "" {
			content[name] = true
			continue
		}
		data, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", file.metaBlob)
		if err != nil {
			return nil, err
		}
		meta := decodeRecording(data)
		if !meta.Draft {
			removed[name] = append(removed[name], meta.ID)
		}
	}
	for name := range content {
		if len(removed[name]) == 0 {
			removed[name] = removedIDs{""}
		}
	}
	return removed, nil
}

// ADR-029: a removed meta-only draft may precede the first real upload.
type recordingIdentity struct {
	ID    string `json:"session_id"`
	Draft bool   `json:"draft"`
}

func decodeRecording(data []byte) recordingIdentity {
	var m recordingIdentity
	if json.Unmarshal(data, &m) != nil {
		return recordingIdentity{}
	}
	if !sessionid.IsValidSessionID(m.ID) {
		m.ID = ""
	}
	return m
}

func (ids removedIDs) matchCommit(ctx context.Context, repo, rev, name string) (exists, deleted bool, err error) {
	path := "sessions/" + name + "/"
	files, err := cleanGitOutput(ctx, repo, "--literal-pathspecs", "ls-tree", "-z", "--name-only", rev, "--", path)
	if err != nil || len(files) == 0 {
		return false, false, err
	}
	// A modify/delete rebase can retain just the edited summary. It is
	// derived from the deleted recording, not an unidentified new recording.
	entries := splitNUL(files)
	if !slices.ContainsFunc(entries, func(f string) bool {
		return f != path+"summary.json" && f != path+"summary.md"
	}) {
		return true, true, nil
	}
	var id string
	if slices.Contains(entries, path+"meta.json") {
		data, err := ReadBlob(ctx, repo, rev, path+"meta.json")
		if err != nil {
			return false, false, err
		}
		id = decodeRecording(data).ID
	}
	deleted, err = ids.matches(id)
	return true, deleted, err
}

// UpstreamTip matches the push retry's origin/<branch> fallback. A missing tracking ref
// is not evidence that an outgoing session has never been published.
func UpstreamTip(ctx context.Context, repoPath string) (string, error) {
	ref, err := UpstreamTrackingRef(ctx, repoPath)
	if err != nil {
		return "", err
	}
	out, err := cleanGitOutput(ctx, repoPath, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve Ledger upstream: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func isAncestor(ctx context.Context, repoPath, ancestor, descendant string) (bool, error) {
	_, err := cleanGitOutput(ctx, repoPath, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("compare with upstream: %w", err)
}

func treeOf(ctx context.Context, repoPath, rev string) (string, error) {
	out, err := cleanGitOutput(ctx, repoPath, "rev-parse", "--verify", rev+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("resolve tree of %s: %w", rev, err)
	}
	return strings.TrimSpace(string(out)), nil
}

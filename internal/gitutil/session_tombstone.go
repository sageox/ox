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

// SessionDeletedUpstream reports whether the session named name was deleted
// from the upstream branch, as of the last fetch. With no upstream nothing
// was ever deleted there.
func SessionDeletedUpstream(ctx context.Context, repoPath, name string) (bool, error) {
	upstream, ok, err := upstreamTip(ctx, repoPath)
	if err != nil || !ok {
		return false, err
	}
	deleted, err := sessionsDeletedAt(ctx, repoPath, upstream, []string{name})
	return len(deleted) > 0, err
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
	upstream, ok, err := upstreamTip(ctx, repoPath)
	if err != nil || !ok {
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

	touched, err := cleanGitOutput(ctx, repoPath, "log", "--format=", "--name-only", "-z", "--no-renames", head, "^"+upstream, "--", "sessions/")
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
	deleted, err := sessionsDeletedAt(ctx, repoPath, upstream, names)
	if err != nil || len(deleted) == 0 {
		return nil, err
	}

	merges, err := cleanGitOutput(ctx, repoPath, "rev-list", "--merges", head, "^"+upstream)
	if err != nil {
		return nil, fmt.Errorf("list unpushed merges: %w", err)
	}
	if strings.TrimSpace(string(merges)) != "" {
		return nil, fmt.Errorf("unpushed merge commits re-add sessions deleted from the Ledger (%s); publication pending", strings.Join(deleted, ", "))
	}
	list, err := cleanGitOutput(ctx, repoPath, "rev-list", "--reverse", head, "^"+upstream)
	if err != nil {
		return nil, fmt.Errorf("list unpushed commits: %w", err)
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
	rmArgs := []string{"rm", "-r", "-q", "--cached", "--force", "--sparse", "--ignore-unmatch", "--"}
	for _, name := range deleted {
		rmArgs = append(rmArgs, "sessions/"+name)
	}

	parent := upstream
	parentTree, err := treeOf(ctx, repoPath, upstream)
	if err != nil {
		return nil, err
	}
	for _, commit := range strings.Fields(string(list)) {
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
	if _, err := cleanGitOutput(ctx, repoPath, "update-ref", "-m", "ox: drop sessions deleted from the Ledger", strings.TrimSpace(string(branch)), parent, head); err != nil {
		return nil, fmt.Errorf("move branch past dropped sessions (concurrent ledger commit?): %w", err)
	}
	// The branch no longer has these sessions. Match the index to it, and
	// remove the worktree copy so no later commit stages it again.
	if _, err := runPlumbing(ctx, repoPath, nil, nil, rmArgs...); err != nil {
		return deleted, fmt.Errorf("unstage dropped sessions: %w", err)
	}
	for _, name := range deleted {
		if err := os.RemoveAll(filepath.Join(repoPath, "sessions", name)); err != nil {
			return deleted, fmt.Errorf("remove dropped session %s: %w", name, err)
		}
	}
	return deleted, nil
}

// sessionsDeletedAt returns the names, in order, that rev lacks under sessions/
// but an earlier commit reachable from rev had.
func sessionsDeletedAt(ctx context.Context, repoPath, rev string, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	args := []string{"ls-tree", "--name-only", "-z", rev, "--"}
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
	args = []string{"log", "--format=", "--name-only", "-z", "--no-renames", rev, "--"}
	for _, name := range absent {
		args = append(args, "sessions/"+name+"/")
	}
	out, err = cleanGitOutput(ctx, repoPath, args...)
	if err != nil {
		return nil, fmt.Errorf("search upstream history for sessions: %w", err)
	}
	seen := map[string]bool{}
	for _, path := range splitNUL(out) {
		if parts := strings.SplitN(strings.TrimLeft(path, "\n"), "/", 3); len(parts) == 3 {
			seen[parts[1]] = true
		}
	}
	var deleted []string
	for _, name := range absent {
		if !seen[name] {
			continue // never upstream: a new session
		}
		draft, err := removedDraft(ctx, repoPath, rev, name)
		if err != nil {
			return nil, err
		}
		if !draft {
			deleted = append(deleted, name)
		}
	}
	return deleted, nil
}

// removedDraft reports whether the last version of a session that rev removed
// was a draft placeholder (ADR-029). A draft is removed when the recording it
// stands in for is published, retracted, or discarded, and may be pushed
// before the published session is: that is not a delete of the session. A
// draft carries no transcript, so exempting it cannot republish content.
// Read per the consumer contract: the JSON draft field, absent meaning false.
func removedDraft(ctx context.Context, repoPath, rev, name string) (bool, error) {
	out, err := cleanGitOutput(ctx, repoPath, "rev-list", "-1", rev, "--", "sessions/"+name+"/")
	if err != nil {
		return false, fmt.Errorf("find removal of session %s: %w", name, err)
	}
	metaPath := "sessions/" + name + "/meta.json"
	before := strings.TrimSpace(string(out)) + "^"
	if out, err = cleanGitOutput(ctx, repoPath, "ls-tree", "--name-only", before, "--", metaPath); err != nil {
		return false, fmt.Errorf("read removed session %s: %w", name, err)
	}
	if strings.TrimSpace(string(out)) == "" {
		return false, nil // no meta.json: not a draft
	}
	meta, err := cleanGitOutput(ctx, repoPath, "cat-file", "-p", before+":"+metaPath)
	if err != nil {
		return false, fmt.Errorf("read removed session %s: %w", name, err)
	}
	var head struct {
		Draft bool `json:"draft"`
	}
	return json.Unmarshal(meta, &head) == nil && head.Draft, nil
}

// upstreamTip resolves the branch's upstream tracking ref. ok is false when the
// branch has none.
func upstreamTip(ctx context.Context, repoPath string) (string, bool, error) {
	if exec.CommandContext(ctx, "git", "-C", repoPath, "rev-parse", "--verify", "--quiet", "@{upstream}").Run() != nil {
		return "", false, ctx.Err()
	}
	out, err := cleanGitOutput(ctx, repoPath, "rev-parse", "--verify", "@{upstream}")
	if err != nil {
		return "", false, fmt.Errorf("resolve upstream: %w", err)
	}
	return strings.TrimSpace(string(out)), true, nil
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

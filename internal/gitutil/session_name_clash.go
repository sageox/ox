package gitutil

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/internal/sessionid"
)

// separateSameNamedSessions handles a replayed commit that adds a session under
// a folder name a different session already has upstream. Session folder names
// carry only the minute. File by file, the conflict rules would mix the two or
// keep just one, so the local session moves whole to a folder named with its ID
// and upstream's folder stays as it is. It returns the folders it settled.
func separateSameNamedSessions(ctx context.Context, repoPath string, conflicted map[string]map[int]bool) (map[string]bool, error) {
	settled := map[string]bool{}
	for path, stages := range conflicted {
		if !isSessionMetaPath(path) || !stages[2] || !stages[1] && !stages[3] {
			continue
		}
		upstream, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", ":2:"+path)
		if err != nil {
			return nil, err
		}
		upstreamID := sessionIDOf(upstream)
		// A commit that deletes the session, as an abort does, has no stage 3. Its
		// base names the session an earlier step of this rebase moved.
		localStage := ":3:"
		if !stages[3] {
			localStage = ":1:"
		}
		local, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", localStage+path)
		if err != nil {
			return nil, err
		}
		localID := sessionIDOf(local)
		if upstreamID == "" || localID == "" || upstreamID == localID {
			continue
		}
		dir := strings.TrimSuffix(path, "/meta.json")
		unique := sessionid.UniqueFolderName(strings.TrimPrefix(dir, "sessions/"), localID)
		if unique == "" {
			continue
		}
		if err := moveReplayedSession(ctx, repoPath, dir, "sessions/"+unique); err != nil {
			return nil, fmt.Errorf("separate sessions named %s: %w", dir, err)
		}
		slog.WarnContext(ctx, "two sessions had one folder name; the local one has its own folder now",
			"repo", repoPath, "session", dir, "session_id", localID, "moved_to", unique)
		settled[dir] = true
	}
	return settled, nil
}

// moveReplayedSession stages the replayed commit's files of from under to, and
// puts from back to upstream's version in the index and the worktree.
func moveReplayedSession(ctx context.Context, repoPath, from, to string) error {
	local, err := treeFiles(ctx, repoPath, "REBASE_HEAD", from)
	if err != nil {
		return err
	}
	upstream, err := treeFiles(ctx, repoPath, "HEAD", from)
	if err != nil {
		return err
	}

	if err := setAsideUncommitted(ctx, repoPath, to); err != nil {
		return err
	}

	var index, added, gone strings.Builder
	for path, e := range local {
		moved := to + strings.TrimPrefix(path, from)
		if strings.HasSuffix(path, "/meta.json") {
			if e.oid, err = renamedSessionMeta(ctx, repoPath, e.oid, filepath.Base(to)); err != nil {
				return err
			}
		}
		fmt.Fprintf(&index, "%s %s\t%s\x00", e.mode, e.oid, moved)
		added.WriteString(moved + "\x00")
		if _, ok := upstream[path]; !ok {
			fmt.Fprintf(&index, "0 %040d\t%s\x00", 0, path)
			gone.WriteString(path + "\x00")
		}
	}
	if _, err := runPlumbing(ctx, repoPath, []byte(index.String()), nil, "update-index", "-z", "--index-info"); err != nil {
		return err
	}
	if _, err := RunGit(ctx, repoPath, "checkout", "HEAD", "--", from); err != nil {
		return err
	}
	if len(local) == 0 { // deleted: the moved copy goes too
		if _, err := RunGit(ctx, repoPath, "rm", "-r", "-q", "-f", "--ignore-unmatch", "--sparse", "--", to); err != nil {
			return err
		}
	}
	// without this the new folder would read as deleted in the worktree
	if _, err := runPlumbing(ctx, repoPath, []byte(added.String()), nil, "checkout-index", "-f", "-z", "--stdin"); err != nil {
		return err
	}
	for _, path := range splitNUL([]byte(gone.String())) {
		if err := os.Remove(filepath.Join(repoPath, filepath.FromSlash(path))); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

type treeFile struct{ mode, oid string }

// treeFiles lists the files commit holds under dir, by path.
func treeFiles(ctx context.Context, repoPath, commit, dir string) (map[string]treeFile, error) {
	out, err := cleanGitOutput(ctx, repoPath, "ls-tree", "-r", "-z", commit, "--", dir+"/")
	if err != nil {
		return nil, err
	}
	files := map[string]treeFile{}
	for _, line := range splitNUL(out) {
		head, path, ok := strings.Cut(line, "\t")
		fields := strings.Fields(head) // mode, type, object
		if !ok || len(fields) != 3 {
			return nil, fmt.Errorf("unexpected ls-tree entry %q", line)
		}
		files[path] = treeFile{fields[0], fields[2]}
	}
	return files, nil
}

// setAsideUncommitted keeps a copy of anything in dir that git has no copy of,
// before the move writes over it.
func setAsideUncommitted(ctx context.Context, repoPath, dir string) error {
	out, err := cleanGitOutput(ctx, repoPath, "ls-files", "-z", "--others", "--modified", "--", dir+"/")
	if err != nil {
		return err
	}
	var files []setAsideFile
	for _, path := range splitNUL(out) {
		full := filepath.Join(repoPath, filepath.FromSlash(path))
		if _, err := os.Lstat(full); err == nil {
			files = append(files, setAsideFile{path: path, moveFrom: full})
		}
	}
	if len(files) == 0 {
		return nil
	}
	kept, err := setAside(repoPath, "session", files)
	if err != nil {
		return err
	}
	slog.WarnContext(ctx, "set aside uncommitted files in the way of a moved session", "repo", repoPath, "session", dir, "files", len(files), "kept_in", kept)
	return nil
}

// finishSeparatedSessions corrects what separateSameNamedSessions cannot see. It
// runs only on a commit that conflicts; a later one that adds a page to the
// moved session applies cleanly, into the folder that is now the other
// session's. So when the rebase is done, upstream's folder goes back to what
// upstream has and the moved one gets what the local branch had. local and onto
// are the tips the rebase started from.
func finishSeparatedSessions(ctx context.Context, repoPath, local, onto string) error {
	if local == "" || onto == "" {
		return nil
	}
	base, err := cleanGitOutput(ctx, repoPath, "merge-base", local, onto)
	if err != nil {
		return nil //nolint:nilerr // unrelated histories: nothing to compare with
	}
	changed := func(tip string) ([]string, error) {
		out, err := cleanGitOutput(ctx, repoPath, "diff", "--name-only", "--no-renames", "-z", strings.TrimSpace(string(base)), tip, "--", "sessions/")
		return splitNUL(out), err
	}
	mine, err := changed(local)
	if err != nil {
		return err
	}
	theirs, err := changed(onto)
	if err != nil {
		return err
	}
	both := map[string]bool{}
	for _, path := range theirs {
		both[path] = isSessionMetaPath(path)
	}
	var index strings.Builder
	var dirs []string
	for _, path := range mine {
		if !both[path] {
			continue
		}
		// no blob means that side deleted the session
		localMeta, _ := cleanGitOutput(ctx, repoPath, "cat-file", "blob", local+":"+path)
		upstreamMeta, _ := cleanGitOutput(ctx, repoPath, "cat-file", "blob", onto+":"+path)
		localID, upstreamID := sessionIDOf(localMeta), sessionIDOf(upstreamMeta)
		if localID == "" || upstreamID == "" || localID == upstreamID {
			continue
		}
		dir := strings.TrimSuffix(path, "/meta.json")
		unique := sessionid.UniqueFolderName(strings.TrimPrefix(dir, "sessions/"), localID)
		if unique == "" {
			continue
		}
		if err := indexSeparated(ctx, repoPath, &index, local, onto, dir, "sessions/"+unique); err != nil {
			return fmt.Errorf("finish separating sessions named %s: %w", dir, err)
		}
		dirs = append(dirs, dir, "sessions/"+unique)
	}
	if index.Len() == 0 {
		return nil
	}
	return commitIndexEdits(ctx, repoPath, index.String(), dirs, "separate sessions that had one folder name")
}

// indexSeparated writes the update-index records that give from upstream's files
// and to the local branch's.
func indexSeparated(ctx context.Context, repoPath string, index *strings.Builder, local, onto, from, to string) error {
	want := map[string]treeFile{}
	upstream, err := treeFiles(ctx, repoPath, onto, from)
	if err != nil {
		return err
	}
	maps.Copy(want, upstream)
	// a teammate's clone may have published the moved folder already
	if upstream, err = treeFiles(ctx, repoPath, onto, to); err != nil {
		return err
	}
	maps.Copy(want, upstream)
	mine, err := treeFiles(ctx, repoPath, local, from)
	if err != nil {
		return err
	}
	for path, f := range mine {
		if strings.HasSuffix(path, "/meta.json") {
			if f.oid, err = renamedSessionMeta(ctx, repoPath, f.oid, filepath.Base(to)); err != nil {
				return err
			}
		}
		want[to+strings.TrimPrefix(path, from)] = f
	}
	for _, dir := range []string{from, to} {
		have, err := treeFiles(ctx, repoPath, "HEAD", dir)
		if err != nil {
			return err
		}
		for path := range have {
			if _, ok := want[path]; !ok {
				fmt.Fprintf(index, "0 %040d\t%s\x00", 0, path)
			}
		}
	}
	for path, f := range want {
		fmt.Fprintf(index, "%s %s\t%s\x00", f.mode, f.oid, path)
	}
	return nil
}

// commitIndexEdits commits HEAD plus the given update-index records, if they
// change anything. Uncommitted edits in dirs, such as ones the rebase's
// autostash just put back, are set aside: they would block the update, and a
// later push, with nothing left to rebase, would publish HEAD uncorrected.
func commitIndexEdits(ctx context.Context, repoPath, records string, dirs []string, message string) error {
	tmp, err := os.MkdirTemp("", "ox-index-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := runPlumbing(ctx, repoPath, nil, env, "read-tree", "HEAD"); err != nil {
		return err
	}
	if _, err := runPlumbing(ctx, repoPath, []byte(records), env, "update-index", "-z", "--index-info"); err != nil {
		return err
	}
	out, err := runPlumbing(ctx, repoPath, nil, env, "write-tree")
	if err != nil {
		return err
	}
	tree := strings.TrimSpace(string(out))
	if out, err = cleanGitOutput(ctx, repoPath, "rev-parse", "HEAD^{tree}"); err != nil || strings.TrimSpace(string(out)) == tree {
		return err
	}
	if out, err = cleanGitOutput(ctx, repoPath, "commit-tree", tree, "-p", "HEAD", "-m", message); err != nil {
		return err
	}
	// unstage first, so that the files show up as modified or untracked
	if _, err := RunGit(ctx, repoPath, append([]string{"reset", "-q", "HEAD", "--"}, dirs...)...); err != nil {
		return err
	}
	for _, dir := range dirs {
		if err := setAsideUncommitted(ctx, repoPath, dir); err != nil {
			return err
		}
	}
	_, err = RunGit(ctx, repoPath, "merge", "--ff-only", "-q", strings.TrimSpace(string(out)))
	return err
}

// renamedSessionMeta stores the meta.json in oid with its session_name changed
// and returns the new object. Fields this version does not know are kept.
func renamedSessionMeta(ctx context.Context, repoPath, oid, name string) (string, error) {
	data, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", oid)
	if err != nil {
		return "", err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return "", fmt.Errorf("read session metadata: %w", err)
	}
	if fields["session_name"], err = json.Marshal(name); err != nil {
		return "", err
	}
	if data, err = json.MarshalIndent(fields, "", "  "); err != nil {
		return "", err
	}
	out, err := runPlumbing(ctx, repoPath, append(data, '\n'), nil, "hash-object", "-w", "--stdin")
	return strings.TrimSpace(string(out)), err
}

// sessionIDOf returns the valid session ID in a meta.json, or "". It names a
// folder, and a teammate wrote the file.
func sessionIDOf(meta []byte) string {
	var m struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(meta, &m) != nil || !sessionid.IsValidSessionID(m.SessionID) {
		return ""
	}
	return m.SessionID
}

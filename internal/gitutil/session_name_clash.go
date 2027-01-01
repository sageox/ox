package gitutil

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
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
		if !isSessionMetaPath(path) || !stages[2] || !stages[3] {
			continue
		}
		upstream, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", ":2:"+path)
		if err != nil {
			return nil, err
		}
		upstreamID := sessionIDOf(upstream)
		local, err := cleanGitOutput(ctx, repoPath, "cat-file", "blob", ":3:"+path)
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
	type entry struct{ mode, oid string }
	tree := func(commit string) (map[string]entry, error) {
		out, err := cleanGitOutput(ctx, repoPath, "ls-tree", "-r", "-z", commit, "--", from+"/")
		if err != nil {
			return nil, err
		}
		files := map[string]entry{}
		for _, line := range splitNUL(out) {
			head, path, ok := strings.Cut(line, "\t")
			fields := strings.Fields(head) // mode, type, object
			if !ok || len(fields) != 3 {
				return nil, fmt.Errorf("unexpected ls-tree entry %q", line)
			}
			files[path] = entry{fields[0], fields[2]}
		}
		return files, nil
	}
	local, err := tree("REBASE_HEAD")
	if err != nil {
		return err
	}
	upstream, err := tree("HEAD")
	if err != nil {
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

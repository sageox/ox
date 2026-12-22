package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/claudesource/claudesourcetest"
)

func TestFindSessionFile_ResumedSessionInOldBucket(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := filepath.Join(home, "work", "monorepo")
	if err := os.MkdirAll(filepath.Join(repo, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	otherDir := filepath.Join(home, ".claude", "projects", claudeProjectHash(filepath.Dir(repo)))
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(otherDir, id+".jsonl")
	write := func(cwds ...string) {
		t.Helper()
		var data []byte
		for _, cwd := range cwds {
			data = append(data, []byte(fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, cwd))...)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(repo, filepath.Join(repo, "subdir"))
	got, _, err := findSessionFile(repo, "", "", id, time.Time{})
	if err != nil || got != path {
		t.Fatalf("resumed session: got %q, %v; want %q", got, err, path)
	}
	// Two valid buckets cannot be disambiguated by recency or directory name.
	duplicateDir := filepath.Join(home, ".claude", "projects", claudeProjectHash(home))
	if err := os.MkdirAll(duplicateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	duplicate := filepath.Join(duplicateDir, id+".jsonl")
	if err := os.WriteFile(duplicate, []byte(fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, repo)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _, err := findSessionFile(repo, "", "", id, time.Time{}); err == nil {
		t.Fatalf("ambiguous native session returned %q", got)
	}
	if err := os.Remove(duplicate); err != nil {
		t.Fatal(err)
	}
	// A session that began in the repo and then cd'd to its parent is still
	// the repo's: where it began decides, and the later cd is its own turn.
	write(repo, filepath.Dir(repo))
	if got, _, err := findSessionFile(repo, "", "", id, time.Time{}); err != nil || got != path {
		t.Fatalf("a session that cd'd to the parent: got %q, %v; want %q", got, err, path)
	}
	// One that began in the parent is not the child repo's, even when its
	// filename matches the exact session ID.
	write(filepath.Dir(repo), repo)
	if got, _, err := findSessionFile(repo, "", "", id, time.Time{}); err == nil {
		t.Fatalf("a session begun in the parent returned %q", got)
	}
	write(filepath.Join(home, "work", "monorepo-other"))
	if got, _, err := findSessionFile(repo, "", "", id, time.Time{}); err == nil {
		t.Fatalf("sibling repo session returned %q", got)
	}
}

func TestFindSessionFile_OwnBucketRejectsForeignAndMissingMetadata(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := filepath.Join(home, "repo-a")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	repo, _ = filepath.EvalSymlinks(repo)
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	ownDir := filepath.Join(home, ".claude", "projects", claudeProjectHash(repo))
	if err := os.MkdirAll(ownDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(ownDir, id+".jsonl")
	for _, records := range []string{
		fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Join(home, "repo-b")),
		fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q}\n", id),
		fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", "different-id", repo),
	} {
		if err := os.WriteFile(path, []byte(records), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, _, err := findSessionFile(repo, "", "", id, time.Time{}); err == nil {
			t.Fatalf("own-bucket direct lookup accepted invalid metadata: %q", got)
		}
		// The timestamp fallback must enforce the same boundary.
		if got, _, err := findSessionFile(repo, "", "", "", time.Time{}); err == nil {
			t.Fatalf("own-bucket time lookup accepted invalid metadata: %q", got)
		}
	}
}

func TestFindSessionFile_TimestampFallbackSkipsForeignNewest(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := filepath.Join(home, "repo-a")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	repo, _ = filepath.EvalSymlinks(repo)
	ownDir := filepath.Join(home, ".claude", "projects", claudeProjectHash(repo))
	if err := os.MkdirAll(ownDir, 0o755); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(ownDir, "good.jsonl")
	bad := filepath.Join(ownDir, "bad.jsonl")
	if err := os.WriteFile(good, []byte(fmt.Sprintf("{\"type\":\"user\",\"sessionId\":\"good\",\"cwd\":%q}\n", repo)), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(good, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte(fmt.Sprintf("{\"type\":\"user\",\"sessionId\":\"bad\",\"cwd\":%q}\n", filepath.Join(home, "repo-b"))), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _, err := findSessionFile(repo, "", "", "", time.Time{})
	if err != nil || got != good {
		t.Fatalf("time lookup chose %q, %v; want %q", got, err, good)
	}
}

func TestReadFromOffset_PartialLineIsRetried(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	complete := `{"type":"user","timestamp":"2026-09-24T12:00:00Z","message":{"role":"user","content":"first"}}` + "\n"
	partial := `{"type":"user","timestamp":"2026-09-24T12:01:00Z","message":{"role":"user","content":"second"}`
	if err := os.WriteFile(path, []byte(complete+partial), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, offset, err := readFromOffset(path, 0)
	if err != nil || len(entries) != 1 || offset != int64(len(complete)) {
		t.Fatalf("partial read got %d entries, offset %d, error %v", len(entries), offset, err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("}\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	entries, offset, err = readFromOffset(path, offset)
	if err != nil || len(entries) != 1 || entries[0].Content != "second" || offset != int64(len(complete+partial+"}\n")) {
		t.Fatalf("completed read got %+v, offset %d, error %v", entries, offset, err)
	}
}

func TestFindSessionFile_ExactIDDoesNotFallBackToNewest(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := existingClaudeTestRepo(t)
	ownDir := filepath.Join(home, ".claude", "projects", claudeProjectHash(repo))
	if err := os.MkdirAll(ownDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// An owned, valid session with a different ID. Ownership validation would
	// accept it, so only the exact-ID rule can refuse it: a lookup that fell back
	// to the newest file would return it.
	other := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":\"other\",\"cwd\":%q,\"message\":{\"role\":\"user\",\"content\":\"hi\"}}\n", repo)
	if err := os.WriteFile(filepath.Join(ownDir, "other.jsonl"), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _, err := findSessionFile(repo, "", "", "", time.Time{}); err != nil || filepath.Base(got) != "other.jsonl" {
		t.Fatalf("precondition: the unscoped lookup must accept the fixture, got %q, error %v", got, err)
	}
	if got, _, err := findSessionFile(repo, "", "", "missing", time.Time{}); err == nil {
		t.Fatalf("different session returned %q", got)
	}
}

func TestFindSessionFile_AgentScopedLookupKeepsTheRecordingBoundary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := filepath.Join(home, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	bucket := filepath.Join(home, ".claude", "projects", claudeProjectHash(repo))
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	before := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q,\"message\":{\"role\":\"user\",\"content\":\"older turn\"}}\n", id, repo, since.Add(-time.Minute).Format(time.RFC3339))
	after := fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q,\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"Agent OxSelected is working\"}]}}\n", id, repo, since.Add(10*time.Second).Format(time.RFC3339))
	owned := filepath.Join(bucket, id+".jsonl")
	if err := os.WriteFile(owned, []byte(before+after), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(bucket, "other.jsonl")
	if err := os.WriteFile(other, []byte(fmt.Sprintf("{\"type\":\"user\",\"sessionId\":\"other\",\"cwd\":%q,\"message\":{\"role\":\"user\",\"content\":\"Agent OxOther\"}}\n", repo)), 0o600); err != nil {
		t.Fatal(err)
	}
	got, offset, err := findSessionFile(repo, "OxSelected", since.Format(time.RFC3339), "", time.Time{})
	if err != nil || got != owned || offset != int64(len(before)) {
		t.Fatalf("agent-scoped lookup: got %q at %d, error %v; want %q at %d", got, offset, err, owned, len(before))
	}
	// the offset must land where the recording's own turn can actually be read
	entries, _, readErr := readFromOffset(got, offset)
	if readErr != nil || len(entries) != 1 || entries[0].Content != "Agent OxSelected is working" {
		t.Fatalf("turn at the selected offset: entries=%+v, error=%v", entries, readErr)
	}
}

func TestReadSessionFile_MetadataDoesNotConsumePartialTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owned.jsonl")
	complete := `{"type":"assistant","version":"2.1","message":{"role":"assistant","model":"claude-test","content":[{"type":"text","text":"captured"}]}}` + "\n"
	if err := os.WriteFile(path, []byte(complete+`{"type":"user","message":`), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, metadata, err := readSessionFile(path)
	if err != nil || len(entries) != 1 || entries[0].Content != "captured" || metadata.AgentVersion != "2.1" || metadata.Model != "claude-test" {
		t.Fatalf("complete prefix should retain metadata and turn: entries=%+v, metadata=%+v, err=%v", entries, metadata, err)
	}
}

func TestFindSessionFile_AbsentProjectDirectoryDoesNotGuess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := filepath.Join(home, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"} {
		got, _, err := findSessionFile(repo, "", "", id, time.Time{})
		if err == nil || got != "" {
			t.Fatalf("missing Claude project directory returned %q for native ID %q: %v", got, id, err)
		}
	}
}

// Claude Code desktop runs a session in a linked worktree inside the repo
// (.claude/worktrees/<name>) and files its transcript in the worktree's own
// project bucket, while ox records the main checkout as the repo root. Failure
// prevented: `ox agent session stop` finds no session file for any worktree
// session and uploads nothing.
func TestFindSessionFile_SessionInALinkedWorktreeOfTheRepo(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	repo := filepath.Join(home, "work", "repo")
	other := filepath.Join(home, "work", "other")
	for _, dir := range []string{repo, other} {
		// an Ox project commits .sageox/config.json, so every worktree checks it out
		if err := os.MkdirAll(filepath.Join(dir, ".sageox"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".sageox", "config.json"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q")
		git(dir, "add", ".sageox")
		git(dir, "commit", "-q", "-m", "init")
	}
	wt := filepath.Join(repo, ".claude", "worktrees", "wt")
	git(repo, "worktree", "add", "-q", "-b", "wt", wt)

	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	bucket := filepath.Join(home, ".claude", "projects", claudeProjectHash(wt))
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bucket, id+".jsonl")
	writeTurns := func() {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(wt, "internal"), 0o755); err != nil {
			t.Fatal(err)
		}
		turns := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, wt) +
			fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Join(wt, "internal"))
		if err := os.WriteFile(path, []byte(turns), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeTurns()
	got, _, err := findSessionFile(repo, "", "", id, time.Time{})
	if err != nil || got != path {
		t.Fatalf("worktree session: got %q, %v; want %q", got, err, path)
	}

	// the same path checked out as a worktree of another repository is not ours
	git(repo, "worktree", "remove", "--force", wt)
	git(other, "worktree", "add", "-q", "-b", "wt", wt)
	writeTurns()
	if got, _, err := findSessionFile(repo, "", "", id, time.Time{}); err == nil {
		t.Fatalf("another repository's worktree inside this one returned %q", got)
	}
}

// Issue #1890: a Claude Code worktree beside the main checkout. Its sessions
// land in the worktree's project bucket and record its cwd, which is outside
// the main checkout's tree, so stop found nothing and uploaded nothing.
func TestFindSessionFile_SessionInAWorktreeOutsideTheRepo(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	repo := filepath.Join(home, "work", "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".sageox"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".sageox", "config.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(repo, "init", "-q")
	git(repo, "add", ".sageox")
	git(repo, "commit", "-q", "-m", "init")
	wt := filepath.Join(home, "work", "repo-feature")
	git(repo, "worktree", "add", "-q", "-b", "feature", wt)

	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	bucket := filepath.Join(home, ".claude", "projects", claudeProjectHash(wt))
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bucket, id+".jsonl")
	turns := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, wt)
	if err := os.WriteFile(path, []byte(turns), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{repo, wt} {
		got, _, err := findSessionFile(root, "", "", id, time.Time{})
		if err != nil || got != path {
			t.Fatalf("from %s: got %q, %v; want %q", root, got, err, path)
		}
	}

	// a transcript that exists but is another repository's says why it was
	// refused, instead of reading as "not found"
	other := filepath.Join(home, "work", "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	git(other, "init", "-q")
	turns = fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, other)
	if err := os.WriteFile(path, []byte(turns), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = findSessionFile(repo, "", "", id, time.Time{})
	if err == nil || !strings.Contains(err.Error(), "not accepted") || !strings.Contains(err.Error(), path) {
		t.Fatalf("a refused transcript must be named with the reason, got %v", err)
	}
}

// A transcript line holding a screenshot passes 1 MiB; the readers that pick
// the recording's start and attribute the session must read past it.
func TestSessionReadersHandleLinesOverOneMiB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	since := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	big := fmt.Sprintf("{\"timestamp\":%q,\"image\":%q}\n", since.Add(-time.Hour).Format(time.RFC3339), strings.Repeat("A", 2<<20))
	late := fmt.Sprintf("{\"timestamp\":%q,\"text\":\"agent Oxab12\"}\n", since.Add(time.Hour).Format(time.RFC3339))
	if err := os.WriteFile(path, []byte(big+late), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := findStartOffset(path, since); got != int64(len(big)) {
		t.Fatalf("start offset = %d, want %d", got, len(big))
	}
	if found, err := sessionContainsAgentID(path, "Oxab12"); err != nil || !found {
		t.Fatalf("agent ID after a large line was not found: %v", err)
	}
	if found, err := sessionContainsAgentID(path, "Oxzz99"); err != nil || found {
		t.Fatalf("an agent ID absent from the transcript was reported present: %v", err)
	}
	// an unterminated tail is still being written: start no later than it
	partial := filepath.Join(t.TempDir(), "partial.jsonl")
	if err := os.WriteFile(partial, []byte(big+strings.TrimSuffix(late, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := findStartOffset(partial, since.Add(2*time.Hour)); got != int64(len(big)) {
		t.Fatalf("start offset with an unterminated tail = %d, want %d", got, len(big))
	}
}

// Issue #2041: the Claude desktop app shares a notes folder outside the repo
// with a session it starts, and one cd into it put that folder in every later
// record. It is no project, so stop run from the main checkout must still find
// the worktree's session; so must a later step into another project, since the
// session began in the worktree.
func TestFindSessionFile_WorktreeSessionThatVisitsANotesFolder(t *testing.T) {
	notes := claudesourcetest.SharedNotesFolder(t)
	home := os.Getenv("HOME")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	repo := filepath.Join(home, "work", "repo")
	other := filepath.Join(home, "work", "other")
	for _, dir := range []string{repo, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q")
		git(dir, "commit", "-q", "--allow-empty", "-m", "init")
	}
	wt := filepath.Join(repo, ".claude", "worktrees", "wt")
	git(repo, "worktree", "add", "-q", "-b", "wt", wt)

	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	bucket := filepath.Join(home, ".claude", "projects", claudeProjectHash(wt))
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bucket, id+".jsonl")
	writeTurns := func(visit string) {
		t.Helper()
		turns := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, wt) +
			fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", id, wt) +
			fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, visit) +
			fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", id, visit)
		if err := os.WriteFile(path, []byte(turns), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeTurns(notes)
	for _, root := range []string{repo, wt} {
		if got, _, err := findSessionFile(root, "", "", id, time.Time{}); err != nil || got != path {
			t.Fatalf("from %s: got %q, %v; want %q", root, got, err, path)
		}
	}

	writeTurns(other)
	for _, root := range []string{repo, wt} {
		if got, _, err := findSessionFile(root, "", "", id, time.Time{}); err != nil || got != path {
			t.Fatalf("a later step into another repository, from %s: got %q, %v; want %q", root, got, err, path)
		}
	}
}

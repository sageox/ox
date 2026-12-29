package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// A resumed Claude session lives in a new <id>.jsonl in the repo's own project
// bucket, opening with a copy of the conversation it continues under that
// conversation's ID. Failure prevented: discovery refused the file, so every
// hook of a resumed or compacted session reported session-file-not-found and
// the recording reached the Ledger empty (#1398).
func TestFindSessionFile_ResumedSessionOpensWithItsParentsTurns(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := filepath.Join(home, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	repo, _ = filepath.EvalSymlinks(repo)
	const (
		own    = "230457d4-c384-4e38-90b5-3289ff44be62"
		parent = "a1969243-7a0d-4f80-bc97-b71beefcb3e6"
	)
	resumedAt := time.Now().UTC().Truncate(time.Second)
	turn := func(id string, at time.Time) string {
		return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q,\"message\":{\"role\":\"user\",\"content\":\"hi\"}}\n",
			id, repo, at.Format(time.RFC3339Nano))
	}
	inherited := turn(parent, resumedAt.Add(-48*time.Hour)) + turn(parent, resumedAt.Add(-time.Hour))
	bucket := filepath.Join(home, ".claude", "projects", claudeProjectHash(repo))
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bucket, own+".jsonl")
	if err := os.WriteFile(path, []byte(inherited+turn(own, resumedAt.Add(time.Second))), 0o600); err != nil {
		t.Fatal(err)
	}

	got, offset, err := findSessionFile(repo, "", resumedAt.Format(time.RFC3339), own, time.Time{})
	if err != nil || got != path {
		t.Fatalf("resumed session: got %q, %v; want %q", got, err, path)
	}
	if offset != int64(len(inherited)) {
		t.Fatalf("the recording must start after the inherited turns: offset %d, want %d", offset, len(inherited))
	}

	// The same file is still refused once another session's turn follows its own.
	if err := os.WriteFile(path, []byte(inherited+turn(own, resumedAt.Add(time.Second))+turn(parent, resumedAt.Add(2*time.Second))), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _, err := findSessionFile(repo, "", resumedAt.Format(time.RFC3339), own, time.Time{}); err == nil {
		t.Fatalf("a file mixing sessions after its own turns was returned: %q", got)
	}
}

// A conversation begun in another folder and resumed in the repo holds that
// folder's turns before the recording began. Each way of finding a transcript
// judges it from where the recording began, given that time, and returns that
// start; with no time it judges the whole transcript, as import does. A turn
// outside the repo after the start is the same session's cd and is accepted.
// Failure prevented: every lookup refused the transcript as "cwd outside
// repo", or a later cd stopped its capture.
func TestFindSessionFile_JudgesATranscriptFromWhereTheRecordingBegan(t *testing.T) {
	const id, agentID = "5e1f2a3b-4c5d-4e6f-8a9b-0c1d2e3f4a5b", "Oxab12"
	startedAt := time.Now().UTC().Truncate(time.Second)
	since := startedAt.Add(-5 * time.Minute).Format(time.RFC3339)
	for _, tc := range []struct {
		name    string
		inRepo  bool // the transcript sits in the repo's bucket, not the other folder's
		session string
		agentID string
	}{
		{name: "by session ID, in the repo's bucket", inRepo: true, session: id},
		{name: "by session ID, in the bucket the conversation began in", session: id},
		{name: "by agent ID", inRepo: true, agentID: agentID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			repo, elsewhere := filepath.Join(home, "repo"), filepath.Join(home, "conv")
			for _, dir := range []string{repo, elsewhere} {
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			repo, _ = filepath.EvalSymlinks(repo)
			elsewhere, _ = filepath.EvalSymlinks(elsewhere)
			turn := func(cwd string, at time.Time) string {
				return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q,\"message\":{\"role\":\"user\",\"content\":\"agent %s\"}}\n",
					id, cwd, at.Format(time.RFC3339Nano), agentID)
			}
			earlier := turn(elsewhere, startedAt.Add(-time.Minute))
			bucket := filepath.Join(home, ".claude", "projects", claudeProjectHash(elsewhere))
			if tc.inRepo {
				bucket = filepath.Join(home, ".claude", "projects", claudeProjectHash(repo))
			}
			if err := os.MkdirAll(bucket, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(bucket, id+".jsonl")
			write := func(body string) {
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write(earlier + turn(repo, startedAt.Add(time.Second)))

			got, offset, err := findSessionFile(repo, tc.agentID, since, tc.session, startedAt)
			if err != nil || got != path || offset != int64(len(earlier)) {
				t.Fatalf("got %q at %d, %v; want %q at %d", got, offset, err, path, len(earlier))
			}
			if got, _, err := findSessionFile(repo, tc.agentID, since, tc.session, time.Time{}); err == nil {
				t.Fatalf("with no start time the whole transcript is judged; it was accepted: %q", got)
			}
			write(earlier + turn(repo, startedAt.Add(time.Second)) + turn(elsewhere, startedAt.Add(2*time.Second)))
			if got, offset, err := findSessionFile(repo, tc.agentID, since, tc.session, startedAt); err != nil || got != path || offset != int64(len(earlier)) {
				t.Fatalf("a cd out of the repo after the start: got %q at %d, %v; want %q at %d", got, offset, err, path, len(earlier))
			}
		})
	}
}

// Import and capture-prior have no recording start: they bring in a whole
// conversation, so they judge the whole transcript. A conversation begun in
// another folder is refused there, while one that stayed in the repo imports.
// Failure prevented: the recording's narrower check leaking into import, which
// would publish another folder's turns.
func TestImportAndCapturePriorJudgeTheWholeTranscript(t *testing.T) {
	const id = "5e1f2a3b-4c5d-4e6f-8a9b-0c1d2e3f4a5b"
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo, elsewhere := filepath.Join(home, "repo"), filepath.Join(home, "conv")
	for _, dir := range []string{repo, elsewhere} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	repo, _ = filepath.EvalSymlinks(repo)
	elsewhere, _ = filepath.EvalSymlinks(elsewhere)
	turn := func(cwd string, at time.Time) string {
		return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q,\"message\":{\"role\":\"user\",\"content\":\"hi\"}}\n",
			id, cwd, at.Format(time.RFC3339Nano))
	}
	bucket := filepath.Join(home, ".claude", "projects", claudeProjectHash(repo))
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bucket, id+".jsonl")
	at := time.Now().UTC().Add(-time.Hour)
	for name, tc := range map[string]struct {
		body     string
		accepted bool
	}{
		"it stayed in the repo":      {body: turn(repo, at) + turn(repo, at.Add(time.Minute)), accepted: true},
		"it began in another folder": {body: turn(elsewhere, at) + turn(repo, at.Add(time.Minute))},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, importErr := handleImportSession(adapterprotocol.ImportSessionParams{RepoRoot: repo, SessionID: id})
			_, priorErr := handleCapturePrior(adapterprotocol.CapturePriorParams{RepoRoot: repo, SessionID: id})
			if (importErr == nil) != tc.accepted || (priorErr == nil) != tc.accepted {
				t.Fatalf("accepted = %v; import: %v; capture-prior: %v", tc.accepted, importErr, priorErr)
			}
		})
	}
}

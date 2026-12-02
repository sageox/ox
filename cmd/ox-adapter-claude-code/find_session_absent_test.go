package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// isolateClaudeHome points the user's home at a fresh directory and proves it
// took: Windows reads USERPROFILE, not HOME, so setting one alone would let
// the lookup search the real ~/.claude while the fixture sits elsewhere.
func isolateClaudeHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if got, err := os.UserHomeDir(); err != nil || got != home {
		t.Fatalf("home not isolated: os.UserHomeDir() = %q, %v; want %q", got, err, home)
	}
	return home
}

func writeClaudeTranscript(t *testing.T, path, sessionID, cwd string) {
	t.Helper()
	line := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", sessionID, cwd)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

// find-session answers "no transcript yet" with an empty result and keeps an
// error for a lookup it could not complete or a transcript it refused: across
// the process boundary an error is only text, so ox could not tell a session
// that has not written its transcript from a lookup that failed.
func TestHandleFindSessionTellsNoTranscriptFromALookupThatFailed(t *testing.T) {
	const id = "5a6f0cd0-f4e9-4fbb-8d6b-6c60ccea1613"
	home := isolateClaudeHome(t)
	repo := existingClaudeTestRepo(t)
	find := func(agentSessionID string) (*adapterprotocol.FindSessionResult, error) {
		return handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: agentSessionID})
	}

	for name, agentSessionID := range map[string]string{"by its id": id, "by recency": ""} {
		got, err := find(agentSessionID)
		if err != nil || got == nil || got.SessionFile != "" {
			t.Fatalf("no Claude projects at all, %s: got %+v, %v; want an empty result", name, got, err)
		}
	}

	projectDir := filepath.Join(home, ".claude", "projects", claudeProjectHash(repo))
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := find(id); err != nil || got.SessionFile != "" {
		t.Fatalf("project without this transcript: got %+v, %v; want an empty result", got, err)
	}

	foreign := filepath.Join(projectDir, id+".jsonl")
	writeClaudeTranscript(t, foreign, id, filepath.Join(home, "elsewhere"))
	if got, err := find(id); err == nil {
		t.Fatalf("a transcript from another repository: got %+v; want an error, not no transcript", got)
	}

	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	t.Run("an unreadable project", func(t *testing.T) {
		// Windows maps chmod to the read-only bit alone and root reads any
		// directory: neither can make a project unreadable
		if runtime.GOOS == "windows" {
			t.Skip("chmod cannot remove directory read access on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root reads a directory whatever its mode")
		}
		if err := os.Chmod(projectDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(projectDir, 0o755) })
		if got, err := find(""); err == nil {
			t.Fatalf("an unreadable project: got %+v; want an error, not no transcript", got)
		}
	})
}

// Absence is an answer only a complete search can give. A location the lookup
// could not examine, or a candidate it could not read or had to refuse, may be
// the session asked for: reporting "none" there would let a stop finalize the
// recording without the transcript it could not read.
func TestFindSessionReportsAnIncompleteSearchAsAFailure(t *testing.T) {
	const id = "5a6f0cd0-f4e9-4fbb-8d6b-6c60ccea1613"
	type fixture struct{ home, repo, own, projects string }
	setup := func(t *testing.T) fixture {
		home := isolateClaudeHome(t)
		repo := existingClaudeTestRepo(t)
		projects := filepath.Join(home, ".claude", "projects")
		return fixture{home: home, repo: repo, own: filepath.Join(projects, claudeProjectHash(repo)), projects: projects}
	}
	find := func(t *testing.T, f fixture, agentID, agentSessionID string) (*adapterprotocol.FindSessionResult, error) {
		t.Helper()
		return handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: f.repo, AgentID: agentID, AgentSessionID: agentSessionID})
	}
	wantFailure := func(t *testing.T, got *adapterprotocol.FindSessionResult, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("got %+v, nil; want an error, not no transcript", got)
		}
		if errors.Is(err, errNoTranscript) {
			t.Fatalf("error %v carries the absence sentinel", err)
		}
	}

	t.Run("by id: own bucket cannot be traversed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod cannot remove directory access on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root traverses a directory whatever its mode")
		}
		f := setup(t)
		// the session exists, in the bucket the lookup cannot enter
		writeClaudeTranscript(t, filepath.Join(f.own, id+".jsonl"), id, f.repo)
		if err := os.Chmod(f.own, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.own, 0o755) })
		got, err := find(t, f, "", id)
		wantFailure(t, got, err)
	})

	t.Run("by id: own bucket is not a directory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows reports a path through a file as not found, not ENOTDIR")
		}
		f := setup(t)
		if err := os.MkdirAll(f.projects, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.own, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := find(t, f, "", id)
		wantFailure(t, got, err)
	})

	t.Run("by id: own candidate is not a regular file", func(t *testing.T) {
		f := setup(t)
		if err := os.MkdirAll(filepath.Join(f.own, id+".jsonl"), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := find(t, f, "", id)
		wantFailure(t, got, err)
	})

	t.Run("by id: another bucket cannot be searched", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod cannot remove directory access on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root traverses a directory whatever its mode")
		}
		f := setup(t)
		// a resumed session stays in the bucket it started in
		other := filepath.Join(f.projects, "-elsewhere")
		writeClaudeTranscript(t, filepath.Join(other, id+".jsonl"), id, f.repo)
		if err := os.Chmod(other, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(other, 0o755) })
		got, err := find(t, f, "", id)
		wantFailure(t, got, err)
	})

	t.Run("by id: another bucket's candidate is not a regular file", func(t *testing.T) {
		f := setup(t)
		if err := os.MkdirAll(filepath.Join(f.projects, "-elsewhere", id+".jsonl"), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := find(t, f, "", id)
		wantFailure(t, got, err)
	})

	t.Run("by recency: the only candidate is refused", func(t *testing.T) {
		f := setup(t)
		writeClaudeTranscript(t, filepath.Join(f.own, "foreign.jsonl"), "foreign", filepath.Join(f.home, "elsewhere"))
		got, err := find(t, f, "", "")
		wantFailure(t, got, err)
	})

	t.Run("by recency: the candidate naming the agent is refused", func(t *testing.T) {
		f := setup(t)
		path := filepath.Join(f.own, "foreign.jsonl")
		line := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":\"foreign\",\"cwd\":%q,\"message\":{\"role\":\"user\",\"content\":\"agent OxA1\"}}\n", filepath.Join(f.home, "elsewhere"))
		if err := os.MkdirAll(f.own, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := find(t, f, "OxA1", "")
		wantFailure(t, got, err)
	})

	t.Run("by recency: a candidate cannot be opened to look for the agent", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("creating a symlink needs a privilege Windows test runners lack")
		}
		f := setup(t)
		if err := os.MkdirAll(f.own, 0o755); err != nil {
			t.Fatal(err)
		}
		// a link to itself lists like a file and fails every open (ELOOP),
		// even for root
		loop := filepath.Join(f.own, "loop.jsonl")
		if err := os.Symlink(loop, loop); err != nil {
			t.Fatal(err)
		}
		got, err := find(t, f, "OxA1", "")
		wantFailure(t, got, err)
	})

	t.Run("by recency: a candidate cannot be inspected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod cannot remove directory access on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root inspects a directory's entries whatever its mode")
		}
		f := setup(t)
		writeClaudeTranscript(t, filepath.Join(f.own, "a.jsonl"), "a", f.repo)
		// readable but not searchable: the listing works, inspecting an entry
		// (entry.Info, an lstat) does not
		if err := os.Chmod(f.own, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.own, 0o755) })
		got, err := find(t, f, "", "")
		wantFailure(t, got, err)
	})

	t.Run("by recency: a candidate cannot be read to look for the agent", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("creating a symlink needs a privilege Windows test runners lack")
		}
		f := setup(t)
		if err := os.MkdirAll(f.own, 0o755); err != nil {
			t.Fatal(err)
		}
		// a link to a directory lists like a file and opens, but every read
		// fails (EISDIR)
		if err := os.Symlink(t.TempDir(), filepath.Join(f.own, "dir.jsonl")); err != nil {
			t.Fatal(err)
		}
		got, err := find(t, f, "OxA1", "")
		wantFailure(t, got, err)
	})

	// controls: a readable session that is simply someone else's is not a
	// refusal, a link to nothing holds no one's session, and a usable match is
	// returned whatever else could not be read
	t.Run("by recency: a dangling link is no one's session", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("creating a symlink needs a privilege Windows test runners lack")
		}
		f := setup(t)
		if err := os.MkdirAll(f.own, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(f.home, "gone.jsonl"), filepath.Join(f.own, "gone.jsonl")); err != nil {
			t.Fatal(err)
		}
		got, err := find(t, f, "OxA1", "")
		if err != nil || got == nil || got.SessionFile != "" {
			t.Fatalf("got %+v, %v; want an empty result", got, err)
		}
	})

	t.Run("by recency: another session's transcript is absence, not a refusal", func(t *testing.T) {
		f := setup(t)
		writeClaudeTranscript(t, filepath.Join(f.own, "other.jsonl"), "other", f.repo)
		got, err := find(t, f, "OxA1", "")
		if err != nil || got == nil || got.SessionFile != "" {
			t.Fatalf("got %+v, %v; want an empty result", got, err)
		}
	})

	t.Run("by id: a match in another bucket wins over one that cannot be read", func(t *testing.T) {
		f := setup(t)
		writeClaudeTranscript(t, filepath.Join(f.projects, "-resumed", id+".jsonl"), id, f.repo)
		if err := os.MkdirAll(filepath.Join(f.own, id+".jsonl"), 0o755); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(f.projects, "-resumed", id+".jsonl")
		got, err := find(t, f, "", id)
		if err != nil || got == nil || got.SessionFile != want {
			t.Fatalf("got %+v, %v; want %q", got, err, want)
		}
	})
}

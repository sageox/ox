package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// find-session answers "no transcript yet" with an empty result and keeps an
// error for a lookup it could not complete or a transcript it refused: across
// the process boundary an error is only text, so ox could not tell a session
// that has not written its transcript from a lookup that failed.
func TestHandleFindSessionTellsNoTranscriptFromALookupThatFailed(t *testing.T) {
	const id = "5a6f0cd0-f4e9-4fbb-8d6b-6c60ccea1613"
	home := t.TempDir()
	t.Setenv("HOME", home)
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
	line := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Join(home, "elsewhere"))
	if err := os.WriteFile(foreign, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := find(id); err == nil {
		t.Fatalf("a transcript from another repository: got %+v; want an error, not no transcript", got)
	}

	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	// root reads any directory, and Windows maps chmod to the read-only bit
	// alone: neither can show an unreadable project
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		return
	}
	if err := os.Chmod(projectDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(projectDir, 0o755) })
	if got, err := find(""); err == nil {
		t.Fatalf("an unreadable project: got %+v; want an error, not no transcript", got)
	}
}

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// A conversation that stood in the repo, cd'd into another project and came
// back is one session, so capture-prior accepts it; but the other project's
// turns, and a title revised while the session stood there, never come back
// with this repo's history. Failure prevented: `session capture-prior` merging
// another project's prompts and tool output into this repo's Ledger, past the
// fence live capture applies record by record.
func TestCapturePriorPassesOverAnotherProjectsTurns(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	const id = "6a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo, other := filepath.Join(home, "repo"), filepath.Join(home, "other-project")
	for _, dir := range []string{repo, other} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	repo, _ = filepath.EvalSymlinks(repo)
	other, _ = filepath.EvalSymlinks(other)
	if out, err := exec.Command("git", "init", "-q", other).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}

	at := time.Now().UTC().Add(-time.Hour)
	turn := func(cwd, text string, minute int) string {
		return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q,\"message\":{\"role\":\"user\",\"content\":%q}}\n",
			id, cwd, at.Add(time.Duration(minute)*time.Minute).Format(time.RFC3339Nano), text)
	}
	title := func(text string) string {
		return fmt.Sprintf("{\"type\":\"ai-title\",\"sessionId\":%q,\"aiTitle\":%q}\n", id, text)
	}
	body := turn(repo, "repo turn before the cd", 0) +
		title("repo title") +
		turn(other, "other project turn", 1) +
		title("other project title") +
		turn(repo, "repo turn after coming back", 2)

	bucket := filepath.Join(home, ".claude", "projects", claudeProjectHash(repo))
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bucket, id+".jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := handleCapturePrior(adapterprotocol.CapturePriorParams{RepoRoot: repo, SessionID: id})
	if err != nil {
		t.Fatalf("capture-prior refused a session that stood in the repo: %v", err)
	}
	var got []string
	for _, e := range result.Entries {
		got = append(got, e.Content)
		if strings.Contains(e.Content, "other project") {
			t.Errorf("capture-prior returned another project's %s entry %q", e.Role, e.Content)
		}
	}
	for _, want := range []string{"repo turn before the cd", "repo title", "repo turn after coming back"} {
		found := false
		for _, content := range got {
			found = found || content == want
		}
		if !found {
			t.Errorf("capture-prior dropped this repo's entry %q; got %q", want, got)
		}
	}
}

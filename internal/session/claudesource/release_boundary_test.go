package claudesource_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/claudesource"
)

// Customer promise: a person's explicit release of a held-back recording
// ('ox agent <id> session recover --release-quarantine') publishes only this
// repo's turns. Capture skips another project's turns record by record; a
// release gets no such allowance, so any turn outside the repo refuses it, and
// another Ox project's work never reaches this repo's Ledger that way either.
// The one documented exception (sageox/ox#2083): a plain git clone nested in
// the repo, with no Ox project of its own, counts as the repo's under a
// release, because the person chose to publish its work here.
//
// Failure prevented: the cd-out fix (#2386) let a turn outside the repo ride
// along once the session had stood in it, and the release check shares that
// scan. A release of a session that visited another project would then have
// published that project's turns.
func TestReleaseNeverPublishesATurnOutsideTheRepo(t *testing.T) {
	t.Parallel()
	const id = "3c9e1d2a-7b4f-4a8e-9c1d-0e2f3a4b5c6d" // synthetic
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := mkdirAll(t, filepath.Join(outer, "repo"))
	git(t, repo, "init", "-q")

	otherOx := mkdirAll(t, filepath.Join(repo, "tools", "ox-project"))
	writeConfig(t, otherOx)
	oxClone := mkdirAll(t, filepath.Join(repo, ".context", "tmp", "ox-clone"))
	git(t, oxClone, "init", "-q")
	writeConfig(t, oxClone)
	plainClone := mkdirAll(t, filepath.Join(repo, ".context", "tmp", "plain-clone"))
	git(t, plainClone, "init", "-q")
	otherWorktree := mkdirAll(t, filepath.Join(repo, ".context", "tmp", "other-worktree"))
	// its git dir exists, so the case is refused by the ownership check itself,
	// not by a gitlink to nowhere
	otherGitdir := mkdirAll(t, filepath.Join(outer, "other", ".git", "worktrees", "wt"))
	writeFile(t, filepath.Join(otherWorktree, ".git"), "gitdir: "+otherGitdir+"\n")
	checkoutBeside := mkdirAll(t, filepath.Join(outer, "other-checkout"))
	git(t, checkoutBeside, "init", "-q")

	tests := []struct {
		name     string
		visit    string
		released bool // the release publishes the transcript
	}{
		{"a subfolder of the repo", mkdirAll(t, filepath.Join(repo, "src")), true},
		{"a plain clone nested in the repo (#2083)", mkdirAll(t, filepath.Join(plainClone, "pkg")), true},
		{"an Ox project nested in the repo", otherOx, false},
		{"a nested clone that is an Ox project", oxClone, false},
		{"another repository's worktree nested in the repo", otherWorktree, false},
		{"a checkout beside the repo", checkoutBeside, false},
		{"a folder outside any project", mkdirAll(t, filepath.Join(outer, "elsewhere")), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), id+".jsonl")
			at := time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC)
			var body strings.Builder
			for i, cwd := range []string{repo, tt.visit, repo} {
				fmt.Fprintf(&body, "{\"type\":%q,\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q}\n",
					[...]string{"user", "assistant"}[i%2], id, cwd, at.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
			}
			writeFile(t, path, body.String())
			snapshot, err := claudesource.Snapshot(path)
			if err != nil {
				t.Fatal(err)
			}

			err = claudesource.ValidateRecordedForRelease(path, repo, id, 0, snapshot)
			switch {
			case tt.released && err != nil:
				t.Fatalf("a release of a session that only stood in %s must publish it: %v", tt.name, err)
			case !tt.released && !errors.Is(err, claudesource.ErrUntrustedSource):
				t.Fatalf("a release of a session that stood in %s must be refused as untrusted, got %v", tt.name, err)
			}
		})
	}
}

func mkdirAll(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeConfig(t *testing.T, dir string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, ".sageox", "config.json"), `{"config_version":"2","repo_id":"repo_other_project"}`)
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1") // safe: git in a test repo with user and system config disabled
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

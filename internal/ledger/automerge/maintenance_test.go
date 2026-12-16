package automerge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/gitutil"
)

// Finishing a rebase starts `git maintenance run --auto`, and on Git 2.54 that
// detaches out of reach of the daemon (#2057). continueRebase runs git
// directly rather than through gitutil, so it needs the override itself.
// Failure prevented: resolving a push conflict on a Ledger that does not yet
// carry maintenance.auto=false in its own config leaves a detached repack
// running.
func TestContinueRebase_StartsNoMaintenance(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git rebase")
	}
	for _, name := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	repo := makeRebaseConflict(t, "notes/log.md", "ours\n", "theirs\n")
	// The Ledger's own config asks for maintenance, as one made before ox
	// wrote maintenance.auto=false would. autoDetach off keeps a run that does
	// start in the foreground, where the trace sees it.
	mustGit(t, repo, "config", "maintenance.auto", "true")
	mustGit(t, repo, "config", "maintenance.autoDetach", "false")
	writeFile(t, repo, "notes/log.md", "ours\ntheirs\n")
	mustGit(t, repo, "add", "notes/log.md")

	trace := filepath.Join(t.TempDir(), "trace2.jsonl")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	done, err := New(Options{}).continueRebase(context.Background(), repo)
	if err := os.Unsetenv("GIT_TRACE2_EVENT"); err != nil {
		t.Fatal(err)
	}
	if err != nil || !done {
		t.Fatalf("continueRebase = (%v, %v), want the rebase finished", done, err)
	}

	raw, err := os.ReadFile(trace)
	if err != nil {
		t.Fatalf("git wrote no trace: %v", err)
	}
	var carried bool
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var event struct {
			Event string   `json:"event"`
			Argv  []string `json:"argv"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		if event.Event == "start" && slices.Contains(event.Argv, "rebase") && slices.Contains(event.Argv, gitutil.NoAutoMaintenance) {
			carried = true
		}
		if event.Event == "child_start" && len(event.Argv) > 1 && (event.Argv[1] == "maintenance" || event.Argv[1] == "gc") {
			t.Errorf("rebase --continue started %q", strings.Join(event.Argv, " "))
		}
	}
	if !carried {
		t.Errorf("rebase --continue ran without -c %s", gitutil.NoAutoMaintenance)
	}
}

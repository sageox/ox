package claudesource

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// place is a directory a session can stand in, relative to the repository.
type place struct {
	name  string
	owned bool // inside the repository and none of another project's
}

// cwdChangeFixture lays out a repository and the places around it a session
// can move to: an ordinary subdirectory, a git worktree of another repository
// nested in the workspace (as under .context/tmp), an Ox project nested in it,
// and a folder outside it.
func cwdChangeFixture(t *testing.T) (root string, dirs map[string]string, places []place) {
	t.Helper()
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(outer, "repo")
	dirs = map[string]string{
		"repo":            root,
		"subdir":          filepath.Join(root, "src", "pkg"),
		"nested-worktree": filepath.Join(root, ".context", "tmp", "other-repo"),
		"nested-ox":       filepath.Join(root, "tools", "ox-project"),
		"outside":         filepath.Join(outer, "elsewhere"),
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// a linked worktree of another repository: its gitdir is not this repo's
	writeFile(t, filepath.Join(dirs["nested-worktree"], ".git"), "gitdir: "+filepath.Join(outer, "other", ".git", "worktrees", "other-repo")+"\n")
	writeFile(t, filepath.Join(dirs["nested-ox"], ".sageox", "config.json"), "{}")
	places = []place{
		{name: "repo", owned: true},
		{name: "subdir", owned: true},
		{name: "nested-worktree"},
		{name: "nested-ox"},
		{name: "outside"},
	}
	return root, dirs, places
}

// sequences returns every sequence of places of length 1 through n.
func sequences(places []place, n int) [][]place {
	var out [][]place
	frontier := [][]place{nil}
	for length := 1; length <= n; length++ {
		var next [][]place
		for _, prefix := range frontier {
			for _, p := range places {
				seq := append(append([]place(nil), prefix...), p)
				next = append(next, seq)
				out = append(out, seq)
			}
		}
		frontier = next
	}
	return out
}

// Failure prevented (ox 0.4.1, seen 2026-12-20): a Claude Code session began
// in the repository, and seven minutes later a turn stood in a git worktree of
// another repository nested under the workspace. From that turn on every check
// refused the whole transcript as "cwd outside repo", the recording was held
// back, and nothing more was captured: a 226 MB conversation was published as
// a few dozen entries, with no warning to the person.
//
// The property, over every sequence of directories a session can stand in:
// ownership is decided where the conversation began. A check that starts at
// record k (the whole file, a recording's start, an incremental read from a
// cursor) refuses the source exactly when record k comes before the session
// ever stood in the repository. A later move anywhere never stops capture,
// and a session that began outside the repository is still refused.
func TestCwdChangesNeverStopCaptureOnceTheSessionStoodInTheRepo(t *testing.T) {
	root, dirs, places := cwdChangeFixture(t)
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	base := time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC)

	for i, seq := range sequences(places, 4) {
		names := make([]string, len(seq))
		for j, p := range seq {
			names[j] = p.name
		}
		t.Run(strings.Join(names, ">"), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), id+".jsonl")
			var data strings.Builder
			offsets := make([]int64, len(seq))
			firstOwned, outsideAfterStart := len(seq), 0
			for j, p := range seq {
				offsets[j] = int64(data.Len())
				role := "user"
				if j%2 == 1 {
					role = "assistant"
				}
				at := base.Add(time.Duration(i*10+j) * time.Second).Format(time.RFC3339Nano)
				fmt.Fprintf(&data, "{\"type\":%q,\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q}\n", role, id, dirs[p.name], at)
				if p.owned && firstOwned == len(seq) {
					firstOwned = j
				}
				if !p.owned && firstOwned < j {
					outsideAfterStart++
				}
			}
			writeFile(t, path, data.String())
			snapshot, err := Snapshot(path)
			if err != nil {
				t.Fatal(err)
			}

			// the oracle: refused exactly when the check starts before the
			// session first stood in the repository
			check := func(what string, k int, err error) {
				t.Helper()
				refused := k < firstOwned
				switch {
				case refused && !errors.Is(err, ErrUntrustedSource):
					t.Errorf("%s from record %d: a session that had not yet stood in the repo must be refused, got %v", what, k, err)
				case !refused && err != nil:
					t.Errorf("%s from record %d: capture stopped after the session began in the repo: %v", what, k, err)
				}
			}
			check("Validate", 0, Validate(path, root, id))
			for k, offset := range offsets {
				check("ValidateFrom", k, ValidateFrom(path, root, id, offset))
				check("ValidateRecorded", k, ValidateRecorded(path, root, id, offset, snapshot))
				check("ValidateRead", k, ValidateRead(path, root, id, offset, offset == 0, snapshot))
			}

			// every turn outside the repo that capture keeps is counted
			if firstOwned == 0 {
				report, err := ValidateReadReport(path, root, id, 0, true, snapshot)
				if err != nil {
					t.Fatalf("whole-file read: %v", err)
				}
				if report.OutsideRepo != outsideAfterStart {
					t.Errorf("reported %d turns outside the repo, want %d", report.OutsideRepo, outsideAfterStart)
				}
				if (report.FirstOutside == "") != (outsideAfterStart == 0) {
					t.Errorf("first turn outside the repo named %q with %d such turns", report.FirstOutside, outsideAfterStart)
				}
			}
		})
	}
}

// A check that starts past the session's first turns looks back over only the
// complete records before its offset, and finds where the session began from
// the first turn that stood in the repo. Failure prevented: a check from a
// cursor deep in the transcript refusing a session whose turns since the
// cursor all stand outside the repo, because it could not see where it began.
func TestStoodInRepoBeforeLooksOnlyBeforeTheCheck(t *testing.T) {
	root, dirs, _ := cwdChangeFixture(t)
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	first := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, dirs["repo"])
	later := strings.Repeat(fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", id, dirs["nested-worktree"]), 64)
	writeFile(t, path, first+later)
	began, err := stoodInRepoBefore(path, root, id, int64(len(first)+len(later)), captureRule, map[string]cwdVerdict{})
	if err != nil || !began {
		t.Fatalf("the session's first turn stood in the repo: began=%v err=%v", began, err)
	}
	began, err = stoodInRepoBefore(path, root, id, int64(len(first))-1, captureRule, map[string]cwdVerdict{})
	if err != nil || began {
		t.Fatalf("a record cut by the offset is not complete and shows nothing: began=%v err=%v", began, err)
	}
	if err := ValidateFrom(path, root, id, int64(len(first)+len(later)/2)); err != nil {
		t.Fatalf("a check from deep in the session's turns outside the repo: %v", err)
	}
}

package claudesource

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// place is a directory a session can stand in, relative to the repository.
type place struct {
	name    string
	owned   bool // inside the repository and none of another project's
	project bool // inside another project: another checkout, another Ox project
}

// cwdChangeFixture lays out a repository and the places around it a session
// can move to: an ordinary subdirectory, a git worktree of another repository
// nested in the workspace (as under .context/tmp), an Ox project nested in it,
// a folder outside it that is no project, and, beside it, another git checkout
// and another Ox project.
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
		"other-checkout":  filepath.Join(outer, "other-checkout", "src"),
		"other-ox":        filepath.Join(outer, "other-ox", "docs"),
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
	if err := os.MkdirAll(filepath.Join(outer, "other-checkout", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(outer, "other-ox", ".sageox", "config.json"), "{}")
	places = []place{
		{name: "repo", owned: true},
		{name: "subdir", owned: true},
		{name: "nested-worktree", project: true},
		{name: "nested-ox", project: true},
		{name: "outside"},
		{name: "other-checkout", project: true},
		{name: "other-ox", project: true},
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
// ownership is decided where the recording began. A check from the recording's
// start at record k (the whole file, ValidateFrom, ValidateRecorded) refuses
// the source exactly when record k is outside the repository; an incremental
// read from a cursor in a recording that began at the top refuses it exactly
// when the session had not yet stood in the repository. A later move anywhere
// never stops capture. Of the later turns outside the repository, those inside
// another project are reported and passed over record by record
// (OtherProjectRecords), and the rest are captured. Failure prevented, besides
// the hold-back: another repository's or Ox project's turns reaching this
// repo's Ledger (sageox/ox#1065).
func TestCwdChangesNeverStopCaptureOnceTheSessionStoodInTheRepo(t *testing.T) {
	root, dirs, places := cwdChangeFixture(t)
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	base := time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC)

	// The fast tier walks every sequence of up to three places; the full tier adds
	// the 2,401 of four, whose millions of file checks cost it about 20 seconds.
	longest := 4
	if testing.Short() {
		longest = 3
	}
	transcripts := t.TempDir()
	for i, seq := range sequences(places, longest) {
		names := make([]string, len(seq))
		for j, p := range seq {
			names[j] = p.name
		}
		t.Run(strings.Join(names, ">"), func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(transcripts, strconv.Itoa(i), id+".jsonl")
			var data strings.Builder
			offsets := make([]int64, len(seq))
			firstOwned, outsideAfterStart, projectAfterStart := len(seq), 0, 0
			wantSkipped := map[int64]bool{}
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
				switch {
				case p.project && firstOwned < j:
					projectAfterStart++
				case !p.owned && firstOwned < j:
					outsideAfterStart++
				}
				if p.project {
					wantSkipped[offsets[j]] = true
				}
			}
			writeFile(t, path, data.String())
			snapshot, err := Snapshot(path)
			if err != nil {
				t.Fatal(err)
			}

			// the oracle: refused exactly when nothing the check may look at
			// shows the session stood in the repository before record k
			check := func(what string, k int, refused bool, err error) {
				t.Helper()
				switch {
				case refused && !errors.Is(err, ErrUntrustedSource):
					t.Errorf("%s from record %d: a session that had not yet stood in the repo must be refused, got %v", what, k, err)
				case !refused && err != nil:
					t.Errorf("%s from record %d: capture stopped after the session began in the repo: %v", what, k, err)
				}
			}
			check("Validate", 0, firstOwned > 0, Validate(path, root, id))
			for k, offset := range offsets {
				// the recording began at record k: only its own records vouch
				check("ValidateFrom", k, !seq[k].owned, ValidateFrom(path, root, id, offset))
				check("ValidateRecorded", k, !seq[k].owned, ValidateRecorded(path, root, id, Recording{Start: offset}, snapshot))
				// the recording began at the top; a hook reads on from record k
				check("ValidateRead", k, k < firstOwned, ValidateRead(path, root, id, Recording{}, offset, offset == 0, snapshot))
			}

			// another project's records are exactly the ones capture passes over
			skipped, err := OtherProjectRecords(path, root, 0, int64(data.Len()), false)
			if err != nil {
				t.Fatalf("OtherProjectRecords: %v", err)
			}
			if len(skipped) != len(wantSkipped) {
				t.Errorf("passed over the records at %v, want those at %v", skipped, wantSkipped)
			}
			for at := range wantSkipped {
				if !skipped[at] {
					t.Errorf("the record at %d stands in another project and was not passed over", at)
				}
			}

			// every turn outside the repo that capture keeps is counted
			if firstOwned == 0 {
				report, err := ValidateReadReport(path, root, id, Recording{}, 0, true, snapshot)
				if err != nil {
					t.Fatalf("whole-file read: %v", err)
				}
				if report.OutsideRepo != outsideAfterStart || report.InOtherProject != projectAfterStart {
					t.Errorf("reported %d turns outside the repo and %d in another project, want %d and %d",
						report.OutsideRepo, report.InOtherProject, outsideAfterStart, projectAfterStart)
				}
				if (report.FirstOutside == "") != (outsideAfterStart == 0) {
					t.Errorf("first turn outside the repo named %q with %d such turns", report.FirstOutside, outsideAfterStart)
				}
			}
		})
	}
}

// A check from a cursor looks back over only the complete records of its own
// recording, from where the recording began to the cursor, and finds where the
// session began from the first turn that stood in the repo. Failure
// prevented: a recording begun outside the repo, in a transcript an earlier
// recording had captured in the repo, borrowing that earlier turn to publish
// its own turns outside the repo; or a check from a cursor deep in a session
// refusing it because it could not see where the session began.
func TestStoodInRepoBeforeLooksOnlyAtTheRecordingsOwnTurns(t *testing.T) {
	root, dirs, _ := cwdChangeFixture(t)
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	first := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, dirs["repo"])
	later := strings.Repeat(fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", id, dirs["outside"]), 64)
	writeFile(t, path, first+later)
	end, cursor := int64(len(first)+len(later)), int64(len(first)+len(later)/2)
	began, err := stoodInRepoBefore(path, root, id, 0, end, captureRule, map[string]cwdVerdict{})
	if err != nil || !began {
		t.Fatalf("the session's first turn stood in the repo: began=%v err=%v", began, err)
	}
	began, err = stoodInRepoBefore(path, root, id, 0, int64(len(first))-1, captureRule, map[string]cwdVerdict{})
	if err != nil || began {
		t.Fatalf("a record cut by the offset is not complete and shows nothing: began=%v err=%v", began, err)
	}
	snapshot, err := Snapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateRead(path, root, id, Recording{}, cursor, false, snapshot); err != nil {
		t.Fatalf("a read from deep in a recording that began in the repo: %v", err)
	}
	// a later recording of the same conversation began outside the repo: the
	// earlier recording's turn in the repo vouches for nothing it reads
	start := int64(len(first))
	if err := ValidateRead(path, root, id, Recording{Start: start}, cursor, false, snapshot); !errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("a recording begun outside the repo borrowed an earlier recording's turn: %v", err)
	}
	if err := ValidateFrom(path, root, id, cursor); !errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("a check from a recording's start looked before it: %v", err)
	}
}

// A person's release counts nothing more than capture does: a turn outside
// the repo after the session stood in it still refuses the release. Failure
// prevented: the allowance for a later cd widening an explicit release, which
// keeps Ox projects separate (releaseRule).
func TestReleaseHasNoAllowanceForALaterCd(t *testing.T) {
	root, dirs, _ := cwdChangeFixture(t)
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	for _, where := range []string{"outside", "nested-ox"} {
		writeFile(t, path, fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, dirs["repo"], id, dirs[where]))
		snapshot, err := Snapshot(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidateRecordedForRelease(path, root, id, 0, snapshot); !errors.Is(err, ErrUntrustedSource) {
			t.Errorf("a release of a session that cd'd to %s: got %v, want it refused", where, err)
		}
		if err := ValidateRecorded(path, root, id, Recording{}, snapshot); err != nil {
			t.Errorf("capture of a session that cd'd to %s: %v", where, err)
		}
	}
}

package claudesource

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Failure prevented: Claude Code revises the session's title (an ai-title
// record, which carries no cwd) while the session stands in another project.
// The title names that project's work, and a record with no cwd was kept, so
// the title reached this repo's Ledger although the turns around it did not.
// A record with no cwd stands where the session last stood, also when the read
// opens on it (the place is read from before the read) and when nothing before
// it says (the next record does).
func TestARecordWithNoCwdStandsWhereTheSessionLastStood(t *testing.T) {
	t.Parallel()
	root, dirs, _ := cwdChangeFixture(t)
	turn := func(place string) string {
		return fmt.Sprintf(`{"type":"user","sessionId":"s1","cwd":%q,"message":{"role":"user","content":"turn"}}`+"\n", dirs[place])
	}
	// a screenshot turn long enough that the look back has to read past its
	// first step to find where it stood
	screenshot := func(place string) string {
		return fmt.Sprintf(`{"type":"user","sessionId":"s1","cwd":%q,"message":{"content":[{"type":"image","source":{"data":%q}}]}}`+"\n",
			dirs[place], strings.Repeat("A", 300<<10))
	}
	title := titleRecord("a title")
	tests := []struct {
		name    string
		records []string
		from    int    // the record the read opens on
		skipped []bool // per record from on: passed over as another project's
	}{
		{"a title after a turn in another project", []string{turn("repo"), turn("other-ox"), title, turn("repo"), title}, 0,
			[]bool{false, true, true, false, false}},
		{"a title after a turn in a folder of no project", []string{turn("repo"), turn("outside"), title}, 0,
			[]bool{false, false, false}},
		{"a read that opens on a title after another project's turn", []string{turn("repo"), turn("nested-worktree"), title, turn("repo")}, 2,
			[]bool{true, false}},
		{"a read that opens on a title after a long turn in another project", []string{turn("repo"), screenshot("other-checkout"), title, turn("repo")}, 2,
			[]bool{true, false}},
		{"a read that opens on a title after a turn in the repo", []string{turn("other-ox"), turn("subdir"), title, turn("other-ox")}, 2,
			[]bool{false, true}},
		{"a title with nothing before it takes the next turn's place", []string{title, turn("other-ox"), turn("repo")}, 0,
			[]bool{true, true, false}},
		{"a title with nothing before it, before a turn in the repo", []string{title, turn("repo")}, 0,
			[]bool{false, false}},
		{"a title with no turn anywhere is passed over", []string{title}, 0,
			[]bool{true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "s1.jsonl")
			body := strings.Join(tt.records, "")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			from := int64(len(strings.Join(tt.records[:tt.from], "")))
			var want []int64
			at := from
			for i, record := range tt.records[tt.from:] {
				if tt.skipped[i] {
					want = append(want, at)
				}
				at += int64(len(record))
			}
			got, err := OtherProjectRecords(path, root, from, int64(len(body)), false)
			if err != nil {
				t.Fatal(err)
			}
			if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, want) {
				t.Fatalf("records passed over: got %v, want %v", keys, want)
			}
		})
	}
}

// Failure prevented: a session stood in the repo, its transcript was then
// truncated, and its next turn was in /tmp. No byte left showed where the
// session began, so the turn held the whole recording back. The recording
// keeps that proof (Recording.StoodInRepo): a later turn outside the repo is
// captured, one in another project is still counted as that project's, and
// the check reports the proof so capture keeps committing it.
func TestARecordingThatStoodInTheRepoKeepsItAfterItsTranscriptIsTruncated(t *testing.T) {
	t.Parallel()
	root, dirs, _ := cwdChangeFixture(t)
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	turn := func(place string) string {
		return fmt.Sprintf(`{"type":"user","sessionId":"s1","cwd":%q,"message":{"role":"user","content":"turn"}}`+"\n", dirs[place])
	}
	// what the truncated transcript holds: nothing from the repo before the cd
	body := turn("outside") + turn("other-ox") + turn("repo")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := Snapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateReadReport(path, root, "s1", Recording{}, 0, false, snapshot); !errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("with no proof the session stood in the repo, a first turn outside it must hold the read back: %v", err)
	}
	report, err := ValidateReadReport(path, root, "s1", Recording{StoodInRepo: true}, 0, false, snapshot)
	if err != nil {
		t.Fatalf("a recording that stood in the repo was held back after its transcript was truncated: %v", err)
	}
	if report.OutsideRepo != 1 || report.InOtherProject != 1 || !report.StoodInRepo {
		t.Fatalf("report = %+v, want one turn outside the repo, one in another project, and the proof kept", report)
	}
	for _, full := range []bool{false, true} {
		if _, err := ValidateReadReport(path, root, "s1", Recording{StoodInRepo: true}, 0, full, snapshot); err != nil {
			t.Fatalf("full=%v: %v", full, err)
		}
	}
}

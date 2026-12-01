package plan

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/codedb"
)

// TestSelfNames_RecognizesOneCoworkerUnderEveryName verifies the names a
// coworker's work is filed under (murmur principal slug, git author name, email
// local part) match each other, and that no empty or placeholder name matches.
// Failure prevented: the author's murmurs ("sam-solo") and commits ("Sam Solo")
// are different strings, so filtering by one spelling leaves the other as badges.
func TestSelfNames_RecognizesOneCoworkerUnderEveryName(t *testing.T) {
	self := selfNames{}
	for _, n := range []string{"Sam Solo", "sam.solo@test.sageox.ai", "sam.solo", "sam-solo", "anonymous", ""} {
		self.add(n)
	}
	tests := []struct {
		name string
		want bool
	}{
		{"sam-solo", true},       // murmur principal id
		{"Sam Solo", true},       // git author name
		{"SAM.SOLO", true},       // email local part, other case
		{"alice", false},         // a teammate
		{"Sam", false},           // a first name is not a match
		{"samsolo2", false},      // no prefix matching
		{"a teammate", false},    // the placeholder murmurAuthor falls back to
		{"anonymous", false},     // never added: would make every unattributed author the coworker
		{"", false},              // nobody
		{"github:583231", false}, // outside news
	}
	for _, tt := range tests {
		if got := self.has(tt.name); got != tt.want {
			t.Errorf("has(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestWithoutSelf_KeepsEveryoneElse verifies only the coworker's own
// annotations go, and an annotation that names nobody stays.
// Failure prevented: a filter that drops contention badges (no Expert) or a
// teammate's badge along with the author's.
func TestWithoutSelf_KeepsEveryoneElse(t *testing.T) {
	self := selfNames{}
	self.add("sam-solo")
	anns := []Annotation{
		{Type: BadgeCollision, Why: "own", Expert: "sam-solo"},
		{Type: BadgeCollision, Why: "teammate", Expert: "alice"},
		{Type: BadgeCollision, Why: "contention"}, // no Expert
	}
	got := withoutSelf(anns, self)
	if len(got) != 2 || got[0].Why != "teammate" || got[1].Why != "contention" {
		t.Fatalf("withoutSelf = %+v, want the teammate and contention badges", got)
	}
	if got := withoutSelf(anns, nil); len(got) != 3 {
		t.Errorf("with no known identity nothing may be dropped, got %d of 3", len(got))
	}
}

// TestExpertRouting_NeverRoutesToTheAuthor verifies routes are ranked over
// every author and the coworker's own are dropped afterwards.
// Failure prevented: on a team of one, every file routes to the author; and with
// a teammate who has committed twice, ranking without the author would crown
// that teammate the "owner" of a file the author wrote nine commits of.
func TestExpertRouting_NeverRoutesToTheAuthor(t *testing.T) {
	may := mustTime(t, "2026-05-10")
	self := selfNames{}
	self.add("Sam Solo")

	tests := []struct {
		name  string
		stats []authorStat
		want  []string // experts left
	}{
		{
			name: "team of one",
			stats: []authorStat{
				{Author: "Sam Solo", Path: "internal/a.go", Commits: 9, LastTouched: may},
				{Author: "Sam Solo", Path: "internal/b.go", Commits: 4, LastTouched: may},
			},
			want: nil,
		},
		{
			name: "author dominates a file a teammate touched twice",
			stats: []authorStat{
				{Author: "Sam Solo", Path: "internal/a.go", Commits: 9, LastTouched: may},
				{Author: "alice", Path: "internal/a.go", Commits: 2, LastTouched: may},
			},
			want: nil,
		},
		{
			name: "teammate owns another file",
			stats: []authorStat{
				{Author: "Sam Solo", Path: "internal/a.go", Commits: 9, LastTouched: may},
				{Author: "alice", Path: "internal/b.go", Commits: 6, LastTouched: may},
			},
			want: []string{"alice"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, a := range withoutSelf(rankExperts(tt.stats), self) {
				got = append(got, a.Expert)
			}
			if !equalStrings(got, tt.want) {
				t.Errorf("experts = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestExcludeSelfPlan_ExplicitSlugIsIdentity verifies a plan saved under an
// explicit slug is recognized by that slug when the source file differs.
// Failure prevented: re-saving a page under --slug from another file (or a page
// that declares its own slug) returns the plan's first save as "prior art".
func TestExcludeSelfPlan_ExplicitSlugIsIdentity(t *testing.T) {
	ledger := t.TempDir()
	own := writeLedgerPlan(t, ledger, "2026-07-30-widget-plan", filepath.Join(t.TempDir(), "first.md"))
	other := writeLedgerPlan(t, ledger, "2026-07-12-other-plan", filepath.Join(t.TempDir(), "other.md"))
	// a plan whose meta slug differs from its folder's slug segment
	renamed := writeLedgerPlan(t, ledger, "2026-07-20-old-name", filepath.Join(t.TempDir(), "renamed.md"))
	rewriteSlug(t, ledger, renamed, "widget-plan")

	hits := func() []priorArtHit {
		return []priorArtHit{
			{Score: 0.9, DocType: "plan", SourceID: own},
			{Score: 0.8, DocType: "plan", SourceID: other},
			{Score: 0.7, DocType: "plan", SourceID: renamed},
			{Score: 0.85, DocType: "session-transcript", SourceID: "2026-07-05T20-12-galexy-OxduHB"},
		}
	}
	survivors := func(in Input) map[string]bool {
		got := map[string]bool{}
		for _, h := range excludeSelfPlan(hits(), ledger, in) {
			got[h.SourceID] = true
		}
		return got
	}

	t.Run("slug names the plan", func(t *testing.T) {
		got := survivors(Input{Path: filepath.Join(t.TempDir(), "second.md"), Slug: "widget-plan"})
		if got[own] || got[renamed] {
			t.Errorf("a save of the plan survived as prior art: %v", got)
		}
		if !got[other] || !got["2026-07-05T20-12-galexy-OxduHB"] {
			t.Errorf("unrelated prior art was dropped: %v", got)
		}
	})
	t.Run("full dated directory name names the plan", func(t *testing.T) {
		if got := survivors(Input{Slug: own}); got[own] || len(got) != 3 {
			t.Errorf("dir-name slug: %v", got)
		}
	})
	t.Run("a closed plan under the same slug is prior art, not the plan being revised", func(t *testing.T) {
		// a save under an explicit slug never reopens a superseded, abandoned or
		// realized plan: it starts a new plan, so the closed one is a different
		// plan an author wants to see
		for _, status := range []PlanStatus{PlanStatusAbandoned, PlanStatusSuperseded, PlanStatusRealized} {
			closed := writeLedgerPlan(t, ledger, "2026-06-01-"+string(status)+"-widget", filepath.Join(t.TempDir(), "old.md"))
			rewriteSlug(t, ledger, closed, "closed-widget")
			setStatus(t, ledger, closed, status)

			in := Input{Path: filepath.Join(t.TempDir(), "new.md"), Slug: "closed-widget"}
			got := excludeSelfPlan([]priorArtHit{{Score: 0.9, DocType: "plan", SourceID: closed}}, ledger, in)
			if len(got) != 1 {
				t.Errorf("a %s plan was hidden from prior art by a slug it no longer answers to", status)
			}
			byDir := excludeSelfPlan([]priorArtHit{{Score: 0.9, DocType: "plan", SourceID: closed}}, ledger, Input{Slug: closed})
			if len(byDir) != 1 {
				t.Errorf("a %s plan was hidden from prior art by its dated directory name", status)
			}
		}
	})
	t.Run("a slug no plan has drops nothing", func(t *testing.T) {
		if got := survivors(Input{Slug: "unrelated-slug"}); len(got) != 4 {
			t.Errorf("dropped plans for a slug none carries: %v", got)
		}
	})
	t.Run("a derived slug is not passed, so a shared title drops nothing", func(t *testing.T) {
		if got := survivors(Input{}); len(got) != 4 {
			t.Errorf("no identity must drop nothing: %v", got)
		}
	})
}

// setStatus sets the lifecycle status recorded in a saved plan's meta.json.
func setStatus(t *testing.T, ledger, dirName string, status PlanStatus) {
	t.Helper()
	dir := filepath.Join(ledger, "data", "plans", dirName)
	meta, err := readMeta(dir)
	if err != nil {
		t.Fatalf("readMeta: %v", err)
	}
	meta.Status = status
	if err := writeMetaForTest(dir, meta); err != nil {
		t.Fatalf("write meta: %v", err)
	}
	if got := CurrentStatus(dir); got != status {
		t.Fatalf("CurrentStatus = %q, want %q (the fixture is not reaching the lifecycle)", got, status)
	}
}

// rewriteSlug sets the slug recorded in a saved plan's meta.json.
func rewriteSlug(t *testing.T, ledger, dirName, slug string) {
	t.Helper()
	dir := filepath.Join(ledger, "data", "plans", dirName)
	meta, err := readMeta(dir)
	if err != nil {
		t.Fatalf("readMeta: %v", err)
	}
	meta.Slug = slug
	if err := writeMetaForTest(dir, meta); err != nil {
		t.Fatalf("write meta: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "meta.json")); err != nil {
		t.Fatalf("meta.json: %v", err)
	}
}

// TestRouteExperts_FromTheIndexLeavesOutTheAuthor reads authorship from a real
// code index for a plan citing a file the author owns and one a teammate owns.
// Failure prevented: Detect wires the filter in front of the ranking or not at
// all, and the plan gets an expert-routing badge naming the author.
func TestRouteExperts_FromTheIndexLeavesOutTheAuthor(t *testing.T) {
	db, err := codedb.OpenSQLOnly(t.TempDir())
	if err != nil {
		t.Fatalf("OpenSQLOnly: %v", err)
	}
	defer func() { _ = db.Close() }()
	s := db.Store()

	now := time.Now().Unix()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.Exec(q, args...); err != nil {
			t.Fatalf("seed: %v\nquery: %s", err, q)
		}
	}
	exec(`INSERT INTO repos(id, name, path) VALUES (1,'ws','/tmp/ws')`)
	// the author's git name on four commits to a.go; alice on three to b.go
	for i, c := range []struct{ author, path string }{
		{"Sam Solo", "internal/a.go"}, {"Sam Solo", "internal/a.go"}, {"Sam Solo", "internal/a.go"}, {"Sam Solo", "internal/a.go"},
		{"alice", "internal/b.go"}, {"alice", "internal/b.go"}, {"alice", "internal/b.go"},
	} {
		id := i + 1
		exec(`INSERT INTO commits(id, repo_id, hash, author, message, timestamp) VALUES (?,1,?,?,'work',?)`,
			id, "hash"+string(rune('a'+i)), c.author, now)
		exec(`INSERT INTO diffs(id, commit_id, path) VALUES (?,?,?)`, id, id, c.path)
	}

	files := []string{"internal/a.go", "internal/b.go"}
	var all []string
	for _, a := range routeExperts(context.Background(), s, files, nil) {
		all = append(all, a.Expert)
	}
	if !equalStrings(all, []string{"Sam Solo", "alice"}) {
		t.Fatalf("without a known author the index routes %v, want both owners (the fixture is not reaching the ranking)", all)
	}

	self := selfNames{}
	self.add("Sam Solo")
	var got []string
	for _, a := range routeExperts(context.Background(), s, files, self) {
		got = append(got, a.Expert)
	}
	if !equalStrings(got, []string{"alice"}) {
		t.Errorf("experts = %v, want only alice", got)
	}
}

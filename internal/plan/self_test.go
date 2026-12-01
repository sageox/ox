package plan

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/codedb"
	"github.com/sageox/ox/internal/codedb/store"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/paths"
)

// TestSelfNames_MatchEachNameOnlyAgainstItsOwnKind verifies a murmur principal
// is matched as an account name and a commit author as a git name, and that no
// empty or placeholder name matches either.
// Failure prevented: folding "john-doe" and "johndoe" into one person drops a
// teammate's collision as the author's own; and matching an email's local part
// ("sam") against commit authors drops every route to a different "Sam".
func TestSelfNames_MatchEachNameOnlyAgainstItsOwnKind(t *testing.T) {
	var self selfNames
	for _, id := range []string{"john-doe", "Sam", "anonymous", ""} {
		self.addPrincipal(id)
	}
	for _, name := range []string{"Samuel Smith", "anonymous", ""} {
		self.addAuthor(name)
	}

	principals := []struct {
		id   string
		want bool
	}{
		{"john-doe", true},       // the author's own id
		{"JOHN-DOE", true},       // case is not identity
		{" john-doe ", true},     // nor is padding
		{"johndoe", false},       // a different account: the separator is part of the id
		{"john.doe", false},      // likewise
		{"john", false},          // no prefix matching
		{"sam", true},            // principals match exactly, whatever case they were added in
		{"alice", false},         // a teammate
		{"a teammate", false},    // the placeholder murmurAuthor falls back to
		{"anonymous", false},     // never added: would make every unattributed murmur the author's
		{"", false},              // nobody
		{"github:583231", false}, // outside news
	}
	for _, tt := range principals {
		if got := self.ownsMurmur(ledger.MurmurFile{PrincipalID: tt.id}); got != tt.want {
			t.Errorf("ownsMurmur(principal %q) = %v, want %v", tt.id, got, tt.want)
		}
	}

	authors := []struct {
		name string
		want bool
	}{
		{"Samuel Smith", true},  // the git author name
		{"samuel  smith", true}, // case and the width of the space are not identity
		{"Sam", false},          // the email local part of "sam@..." is not an author name
		{"Samuel", false},       // a first name is not a match
		{"Samuel-Smith", false}, // a different separator is a different name
		{"john-doe", false},     // principals do not leak into authors
		{"anonymous", false},    // never added
		{"", false},             // nobody
	}
	for _, tt := range authors {
		if got := self.isAuthor(tt.name); got != tt.want {
			t.Errorf("isAuthor(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestOwnsMurmur_AHumanAndAnAICoworkerWithOneNameAreTwoPrincipals verifies a
// murmur is the coworker's only when its principal has the coworker's id AND
// type.
// Failure prevented: an AI coworker named "sam" runs the plan, a teammate
// signed in as sam@example.com murmurs about a cited file, and the teammate's
// collision is dropped as the AI coworker's own (and the reverse).
func TestOwnsMurmur_AHumanAndAnAICoworkerWithOneNameAreTwoPrincipals(t *testing.T) {
	murmur := func(id, kind string) ledger.MurmurFile {
		return ledger.MurmurFile{PrincipalID: id, PrincipalType: kind}
	}
	var person, bot selfNames
	person.addPrincipal("sam")
	bot.addAIPrincipal("sam")

	tests := []struct {
		name string
		self selfNames
		m    ledger.MurmurFile
		want bool
	}{
		{"a person's untyped murmur is theirs", person, murmur("sam", ""), true},
		{"a person's typed murmur is theirs", person, murmur("sam", "human"), true},
		{"the AI coworker's murmur is not a person's", person, murmur("sam", "ai"), false},
		{"the AI coworker's murmur is its own", bot, murmur("sam", "ai"), true},
		{"a person's murmur is not the AI coworker's", bot, murmur("sam", "human"), false},
		{"an untyped murmur is not the AI coworker's", bot, murmur("sam", ""), false},
		{"outside news is nobody's", person, murmur("sam", ledger.PrincipalTypeExternal), false},
		{"an unknown type is nobody's", person, murmur("sam", "robot"), false},
		{"a murmur with no principal is nobody's", person, murmur("", ""), false},
	}
	for _, tt := range tests {
		if got := tt.self.ownsMurmur(tt.m); got != tt.want {
			t.Errorf("%s: ownsMurmur = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestWithoutOwnMurmurs_KeepsEveryoneElse verifies only the coworker's own
// murmurs go.
// Failure prevented: a filter that drops a teammate's murmur along with the
// author's, or drops everything when no identity is known.
func TestWithoutOwnMurmurs_KeepsEveryoneElse(t *testing.T) {
	var self selfNames
	self.addPrincipal("john-doe")
	ms := []ledger.MurmurFile{
		{ID: "own", PrincipalID: "john-doe"},
		{ID: "teammate", PrincipalID: "alice"},
		{ID: "near-name", PrincipalID: "johndoe"},
		{ID: "agent-only", AgentID: "Ox1ABC"},
	}
	var got []string
	for _, m := range withoutOwnMurmurs(ms, self) {
		got = append(got, m.ID)
	}
	if !equalStrings(got, []string{"teammate", "near-name", "agent-only"}) {
		t.Errorf("kept %v, want the teammate, the near name and the agent-only murmur", got)
	}
	if got := withoutOwnMurmurs(ms, selfNames{}); len(got) != 4 {
		t.Errorf("an empty identity must drop nothing, got %d of 4", len(got))
	}
}

// TestWithoutSelf_KeepsEveryoneElse verifies only the coworker's own routes go,
// and an annotation that names nobody stays.
// Failure prevented: a filter that drops contention badges (no Expert) or a
// teammate's badge along with the author's.
func TestWithoutSelf_KeepsEveryoneElse(t *testing.T) {
	var self selfNames
	self.addAuthor("John Doe")
	anns := []Annotation{
		{Type: BadgeExpertRoute, Why: "own", Expert: "John Doe"},
		{Type: BadgeExpertRoute, Why: "teammate", Expert: "alice"},
		{Type: BadgeExpertRoute, Why: "teammate, near name", Expert: "John-Doe"},
		{Type: BadgeCollision, Why: "contention"}, // no Expert
	}
	got := withoutSelf(anns, self.isAuthor)
	if len(got) != 3 || got[0].Why != "teammate" || got[1].Why != "teammate, near name" || got[2].Why != "contention" {
		t.Fatalf("withoutSelf = %+v, want the two teammates and the contention badge", got)
	}
	if got := withoutSelf(anns, nil); len(got) != 4 {
		t.Errorf("with no known identity nothing may be dropped, got %d of 4", len(got))
	}
	if got := withoutSelf(anns, selfNames{}.isAuthor); len(got) != 4 {
		t.Errorf("an empty identity must drop nothing, got %d of 4", len(got))
	}
}

// TestExpertRouting_NeverRoutesToTheAuthor verifies routes are ranked over
// every author and the coworker's own are dropped afterwards.
// Failure prevented: on a team of one, every file routes to the author; and with
// a teammate who has committed twice, ranking without the author would crown
// that teammate the "owner" of a file the author wrote nine commits of.
func TestExpertRouting_NeverRoutesToTheAuthor(t *testing.T) {
	may := mustTime(t, "2026-05-10")
	var self selfNames
	self.addAuthor("Sam Solo")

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
			for _, a := range withoutSelf(rankExperts(tt.stats), self.isAuthor) {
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

// seedAuthorshipIndex fills an empty code index with the author's git name on
// four commits to internal/a.go and alice on three to internal/b.go.
func seedAuthorshipIndex(t *testing.T, s *store.Store) {
	t.Helper()
	now := time.Now().Unix()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.Exec(q, args...); err != nil {
			t.Fatalf("seed: %v\nquery: %s", err, q)
		}
	}
	exec(`INSERT INTO repos(id, name, path) VALUES (1,'ws','/tmp/ws')`)
	for i, c := range []struct{ author, path string }{
		{"Sam Solo", "internal/a.go"}, {"Sam Solo", "internal/a.go"}, {"Sam Solo", "internal/a.go"}, {"Sam Solo", "internal/a.go"},
		{"alice", "internal/b.go"}, {"alice", "internal/b.go"}, {"alice", "internal/b.go"},
	} {
		id := i + 1
		exec(`INSERT INTO commits(id, repo_id, hash, author, message, timestamp) VALUES (?,1,?,?,'work',?)`,
			id, "hash"+string(rune('a'+i)), c.author, now)
		exec(`INSERT INTO diffs(id, commit_id, path) VALUES (?,?,?)`, id, id, c.path)
	}
}

// TestRouteExperts_FromTheIndexLeavesOutTheAuthor reads authorship from a real
// code index for a plan citing a file the author owns and one a teammate owns.
// Failure prevented: the filter runs in front of the ranking, and the plan gets
// an expert-routing badge naming the author.
func TestRouteExperts_FromTheIndexLeavesOutTheAuthor(t *testing.T) {
	db, err := codedb.OpenSQLOnly(t.TempDir())
	if err != nil {
		t.Fatalf("OpenSQLOnly: %v", err)
	}
	defer func() { _ = db.Close() }()
	s := db.Store()
	seedAuthorshipIndex(t, s)

	files := []string{"internal/a.go", "internal/b.go"}
	var all []string
	for _, a := range routeExperts(context.Background(), s, files, selfNames{}) {
		all = append(all, a.Expert)
	}
	if !equalStrings(all, []string{"Sam Solo", "alice"}) {
		t.Fatalf("without a known author the index routes %v, want both owners (the fixture is not reaching the ranking)", all)
	}

	var self selfNames
	self.addAuthor("Sam Solo")
	var got []string
	for _, a := range routeExperts(context.Background(), s, files, self) {
		got = append(got, a.Expert)
	}
	if !equalStrings(got, []string{"alice"}) {
		t.Errorf("experts = %v, want only alice", got)
	}
}

// TestExpertDetect_RoutesAroundTheResolvedAuthor drives the registered detector
// against an on-disk index, with the coworker named through selfResolver.
// Failure prevented: Detect stops handing the resolved identity to the routing
// (or hands it nothing), every unit test of the pieces still passes, and plans
// on a team of one get expert-routing badges naming their author.
func TestExpertDetect_RoutesAroundTheResolvedAuthor(t *testing.T) {
	root := t.TempDir()
	db, err := codedb.OpenSQLOnly(paths.CodeDBDataDir(root))
	if err != nil {
		t.Fatalf("OpenSQLOnly: %v", err)
	}
	seedAuthorshipIndex(t, db.Store())
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	prev := selfResolver
	t.Cleanup(func() { selfResolver = prev })
	experts := func(self selfNames) []string {
		selfResolver = func(string) selfNames { return self }
		in := Input{Sections: []Section{{Files: []string{"internal/a.go", "internal/b.go"}}}}
		anns, err := (&expertDetector{}).Detect(context.Background(), in, root)
		if err != nil {
			t.Fatalf("Detect: %v", err)
		}
		var got []string
		for _, a := range anns {
			got = append(got, a.Expert)
		}
		return got
	}

	if got := experts(selfNames{}); !equalStrings(got, []string{"Sam Solo", "alice"}) {
		t.Fatalf("with nobody named Detect routes %v, want both owners (the fixture is not reaching Detect)", got)
	}
	var self selfNames
	self.addAuthor("Sam Solo")
	if got := experts(self); !equalStrings(got, []string{"alice"}) {
		t.Errorf("experts = %v, want only alice", got)
	}
}

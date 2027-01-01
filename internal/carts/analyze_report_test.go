package carts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeLedgerFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

var (
	windowStart = time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	windowEnd   = time.Date(2027, 1, 1, 11, 30, 0, 0, time.UTC)
)

// Failure prevented: `ox cart analyze` reporting wrong completion numbers,
// joining another cart's session or murmurs, hiding blockers, or listing next
// steps for work that is already done.
func TestAnalyzeJoinsCartsWithLedgerEvidence(t *testing.T) {
	t.Parallel()
	ledger := t.TempDir()

	writeLedgerFile(t, ledger, "sessions/2027-01-01T09-00-ann-Ox1001/summary.json", `{
		"summary": "Built the limiter",
		"outcome": "partial",
		"quality_score": 0.8,
		"key_actions": ["added limiter"],
		"aha_moments": [
			{"type": "insight", "highlight": "limit per token", "why": "shared IPs"},
			{"type": "question", "highlight": "not a learning", "why": "x"}
		],
		"agent_summary": {
			"action_items": [{"task": "tune limits", "assignee": "Person B", "priority": "high"}],
			"decisions": [{"what": "token bucket"}]
		}
	}`)
	writeLedgerFile(t, ledger, "sessions/2027-01-01T09-10-bo-Ox2002/summary.json", `{
		"summary": "Shipped docs",
		"outcome": "success",
		"agent_summary": {"action_items": [{"task": "already finished"}]}
	}`)
	murmur := func(id string) string {
		return `{"id":"` + id + `","content":"note ` + id + `","topic":"wip","importance":"high"}`
	}
	writeLedgerFile(t, ledger, "data/murmurs/2027-01-01/09/Mx1001.json", murmur("first"))
	writeLedgerFile(t, ledger, "data/murmurs/2027-01-01/11/Mx1001.json", murmur("last-hour"))
	writeLedgerFile(t, ledger, "data/murmurs/2027-01-01/12/Mx1001.json", murmur("after-window"))
	writeLedgerFile(t, ledger, "data/murmurs/2027-01-01/08/Mx1001.json", murmur("before-window"))
	writeLedgerFile(t, ledger, "data/murmurs/2027-01-01/10/Mx1001.json", `{broken`)
	writeLedgerFile(t, ledger, "data/murmurs/2027-01-01/09/Mx9999.json", murmur("unrelated"))

	carts := []*Issue{
		{ID: "cart-Ox1001", Title: "Rate limit auth", Status: StatusInProgress, IssueType: TypeFeature, Assignee: "Person A", Priority: 1},
		{ID: "cart-Ox2002", Title: "Write docs", Status: StatusClosed, IssueType: TypeTask, Assignee: "Person B", Priority: 3},
		{ID: "cart-Ox3003", Title: "Load test", Status: StatusOpen, IssueType: TypeTask, Priority: 2},
	}
	out, err := Analyze(AnalyzeInput{
		Carts: carts,
		Dependencies: map[string][]*Dependency{
			"cart-Ox3003": {
				{DependsOnID: "cart-Ox1001", Type: DepBlocks},
				{DependsOnID: "cart-Ox2002", Type: DepRelated},
			},
			// a closed cart is never reported as blocked
			"cart-Ox2002": {{DependsOnID: "cart-Ox1001", Type: DepBlocks}},
		},
		LedgerPath: ledger,
		Since:      windowStart.Add(15 * time.Minute),
		Until:      windowEnd,
	})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}

	p := out.Progress
	if p.TotalCarts != 3 || p.SessionCount != 2 || p.MurmurCount != 2 || p.CompletionRate != 1.0/3.0 {
		t.Errorf("progress = %+v", p)
	}
	if want := map[string]int{"task": 2, "feature": 1}; !reflect.DeepEqual(p.ByType, want) {
		t.Errorf("by_type = %v, want %v", p.ByType, want)
	}
	if want := "1/3 carts completed, 1 in progress, 1 open, 2 coworkers, 1 blocked."; out.Headline != want {
		t.Errorf("headline = %q, want %q", out.Headline, want)
	}

	first := out.WorkItems[0]
	if first.Session == nil || first.Session.Summary != "Built the limiter" ||
		len(first.Session.Decisions) != 1 || first.Session.Decisions[0].What != "token bucket" {
		t.Errorf("session evidence for cart-Ox1001 = %+v", first.Session)
	}
	var murmurIDs []string
	for _, m := range first.Murmurs {
		murmurIDs = append(murmurIDs, m.ID)
	}
	if want := []string{"first", "last-hour"}; !reflect.DeepEqual(murmurIDs, want) {
		t.Errorf("murmurs = %v, want %v", murmurIDs, want)
	}
	if out.WorkItems[2].Session != nil || out.WorkItems[2].Murmurs != nil {
		t.Errorf("cart without evidence got some: %+v", out.WorkItems[2])
	}

	wantBlockers := []BlockerInfo{{CartID: "cart-Ox3003", CartTitle: "Load test", BlockedBy: []string{"cart-Ox1001"}}}
	if !reflect.DeepEqual(out.Blockers, wantBlockers) {
		t.Errorf("blockers = %+v, want %+v", out.Blockers, wantBlockers)
	}
	wantSteps := []NextStep{{Task: "tune limits", Assignee: "Person B", Priority: "high", FromCart: "cart-Ox1001"}}
	if !reflect.DeepEqual(out.NextSteps, wantSteps) {
		t.Errorf("next steps = %+v, want only those of unfinished carts", out.NextSteps)
	}
	wantLearnings := []Learning{{Highlight: "limit per token", Why: "shared IPs", Source: "cart-Ox1001", Who: "Person A"}}
	if !reflect.DeepEqual(out.Learnings, wantLearnings) {
		t.Errorf("learnings = %+v", out.Learnings)
	}
	inProgress := out.CartsByStatus["in_progress"]
	if len(inProgress) != 1 || inProgress[0].ID != "cart-Ox1001" ||
		inProgress[0].Pyramid.L8 != "Rate limit auth, in_progress, Person A, P1, partial" {
		t.Errorf("in_progress group = %+v", inProgress)
	}
	if want := "1 blocked, 1 done"; out.Pyramid.Overall.L4 != want {
		t.Errorf("overall l4 = %q, want %q", out.Pyramid.Overall.L4, want)
	}
	if !strings.Contains(out.Guidance, "33% complete") || !strings.Contains(out.Guidance, "1 carts are blocked") {
		t.Errorf("guidance = %q", out.Guidance)
	}
}

// Failure prevented: the one-line status telling the reader the wrong state of
// the work (for example "all done" while carts are still open).
func TestAnalyzeOverallStatus(t *testing.T) {
	t.Parallel()
	cart := func(id string, s Status) *Issue { return &Issue{ID: id, Title: id, Status: s, IssueType: TypeTask} }
	tests := []struct {
		name         string
		carts        []*Issue
		l2, l4, head string
	}{
		{"empty", nil, "no carts", "no carts this period", "No carts found in this time window."},
		{"finished", []*Issue{cart("a", StatusClosed)}, "all done", "1 carts completed", "1/1 carts completed."},
		{
			"only active",
			[]*Issue{cart("a", StatusClosed), cart("b", StatusInProgress)},
			"work active", "1 active, 1 done", "1/2 carts completed, 1 in progress.",
		},
		{
			"still open",
			[]*Issue{cart("a", StatusClosed), cart("b", StatusOpen)},
			"in progress", "1/2 done, 1 open", "1/2 carts completed, 1 open.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, err := Analyze(AnalyzeInput{Carts: tt.carts, LedgerPath: t.TempDir(), Since: windowStart, Until: windowStart})
			if err != nil {
				t.Fatalf("Analyze: %v", err)
			}
			got := out.Pyramid.Overall
			if got.L2 != tt.l2 || got.L4 != tt.l4 || out.Headline != tt.head {
				t.Fatalf("l2=%q l4=%q headline=%q", got.L2, got.L4, out.Headline)
			}
		})
	}
}

// Failure prevented: carts exported to disk losing fields on reload, or a
// corrupt cart file being silently dropped from the report.
func TestLoadCartsFromDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLedgerFile(t, dir, "a.json", `{"id":"cart-a","title":"A","status":"closed","priority":1,"issue_type":"bug",
		"assignee":"Person A","created_at":"2027-01-01T09:00:00Z","closed_at":"2027-01-01T10:00:00Z"}`)
	writeLedgerFile(t, dir, "notes.txt", "not a cart")

	got, err := LoadCartsFromDir(dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("loaded %d carts, want 1", len(got))
	}
	c := got[0]
	if c.ID != "cart-a" || c.Status != StatusClosed || c.Priority != 1 || c.IssueType != TypeBug ||
		c.Assignee != "Person A" || !c.CreatedAt.Equal(windowStart) ||
		c.ClosedAt == nil || !c.ClosedAt.Equal(windowStart.Add(time.Hour)) {
		t.Fatalf("cart = %+v", c)
	}

	if none, err := LoadCartsFromDir(filepath.Join(dir, "absent")); err != nil || none != nil {
		t.Fatalf("absent dir = %v, %v; want no carts and no error", none, err)
	}

	writeLedgerFile(t, dir, "z.json", `{broken`)
	if _, err := LoadCartsFromDir(dir); err == nil || !strings.Contains(err.Error(), "z.json") {
		t.Fatalf("corrupt cart error = %v, want one naming z.json", err)
	}
}

// Failure prevented: `ox cart show` and `--json` output dropping what the cart
// holds, or an empty list encoding as null and breaking agent parsers.
func TestIssueFormatting(t *testing.T) {
	t.Parallel()
	closed := windowStart.Add(time.Hour)
	issue := &Issue{
		ID: "cart-abc", Title: "Fix login", Description: "Steps to repro", Status: StatusClosed,
		Priority: 1, IssueType: TypeBug, Assignee: "Person A", Creator: "Person B",
		CreatedAt: windowStart, UpdatedAt: closed, ClosedAt: &closed,
	}

	if got, want := strings.Fields(FormatIssueRow(issue)), strings.Fields("cart-abc P1 closed bug Fix login @Person A"); !reflect.DeepEqual(got, want) {
		t.Errorf("row = %v", got)
	}
	detail := FormatIssueDetail(issue)
	for _, line := range []string{
		"ID:       cart-abc", "Priority: P1", "Assignee: Person A", "Creator:  Person B",
		"Closed:   2027-01-01T10:00:00Z", "Description:\nSteps to repro",
	} {
		if !strings.Contains(detail, line) {
			t.Errorf("detail lacks %q:\n%s", line, detail)
		}
	}

	data, err := FormatIssueJSON(issue)
	if err != nil {
		t.Fatalf("json: %v", err)
	}
	var back Issue
	if err := json.Unmarshal(data, &back); err != nil || !reflect.DeepEqual(&back, issue) {
		t.Errorf("round trip = %+v, %v", back, err)
	}

	list, err := FormatIssueListJSON(nil)
	if err != nil || string(list) != "[]" {
		t.Errorf("empty list = %q, %v; want []", list, err)
	}
}

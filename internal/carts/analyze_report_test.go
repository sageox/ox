package carts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeLedgerFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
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
	require.NoError(t, err)

	p := out.Progress
	assert.Equal(t, 3, p.TotalCarts)
	assert.Equal(t, 2, p.SessionCount)
	assert.Equal(t, 2, p.MurmurCount)
	assert.InDelta(t, 1.0/3.0, p.CompletionRate, 1e-9)
	assert.Equal(t, map[string]int{"task": 2, "feature": 1}, p.ByType)
	assert.Equal(t, "1/3 carts completed, 1 in progress, 1 open, 2 coworkers, 1 blocked.", out.Headline)

	first := out.WorkItems[0]
	require.NotNil(t, first.Session)
	assert.Equal(t, "Built the limiter", first.Session.Summary)
	require.Len(t, first.Session.Decisions, 1)
	assert.Equal(t, "token bucket", first.Session.Decisions[0].What)
	var murmurIDs []string
	for _, m := range first.Murmurs {
		murmurIDs = append(murmurIDs, m.ID)
	}
	assert.Equal(t, []string{"first", "last-hour"}, murmurIDs)
	assert.Nil(t, out.WorkItems[2].Session, "this cart has no evidence")
	assert.Nil(t, out.WorkItems[2].Murmurs, "this cart has no evidence")

	wantBlockers := []BlockerInfo{{CartID: "cart-Ox3003", CartTitle: "Load test", BlockedBy: []string{"cart-Ox1001"}}}
	assert.Equal(t, wantBlockers, out.Blockers)
	wantSteps := []NextStep{{Task: "tune limits", Assignee: "Person B", Priority: "high", FromCart: "cart-Ox1001"}}
	assert.Equal(t, wantSteps, out.NextSteps, "only unfinished carts have next steps")
	wantLearnings := []Learning{{Highlight: "limit per token", Why: "shared IPs", Source: "cart-Ox1001", Who: "Person A"}}
	assert.Equal(t, wantLearnings, out.Learnings)
	inProgress := out.CartsByStatus["in_progress"]
	require.Len(t, inProgress, 1)
	assert.Equal(t, "cart-Ox1001", inProgress[0].ID)
	assert.Equal(t, "Rate limit auth, in_progress, Person A, P1, partial", inProgress[0].Pyramid.L8)
	assert.Equal(t, "1 blocked, 1 done", out.Pyramid.Overall.L4)
	assert.Contains(t, out.Guidance, "33% complete")
	assert.Contains(t, out.Guidance, "1 carts are blocked")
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
			require.NoError(t, err)
			got := out.Pyramid.Overall
			assert.Equal(t, tt.l2, got.L2)
			assert.Equal(t, tt.l4, got.L4)
			assert.Equal(t, tt.head, out.Headline)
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
	require.NoError(t, err)
	closed := windowStart.Add(time.Hour)
	assert.Equal(t, []*Issue{{
		ID: "cart-a", Title: "A", Status: StatusClosed, Priority: 1, IssueType: TypeBug,
		Assignee: "Person A", CreatedAt: windowStart, ClosedAt: &closed,
		UpdatedAt: windowStart, // not in the file: falls back to the creation time
	}}, got)

	none, err := LoadCartsFromDir(filepath.Join(dir, "absent"))
	require.NoError(t, err)
	assert.Nil(t, none)

	writeLedgerFile(t, dir, "z.json", `{broken`)
	_, err = LoadCartsFromDir(dir)
	assert.ErrorContains(t, err, "z.json")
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

	assert.Equal(t, "cart-abc P1 closed bug Fix login @Person A", strings.Join(strings.Fields(FormatIssueRow(issue)), " "))
	detail := FormatIssueDetail(issue)
	for _, line := range []string{
		"ID:       cart-abc", "Priority: P1", "Assignee: Person A", "Creator:  Person B",
		"Closed:   2027-01-01T10:00:00Z", "Description:\nSteps to repro",
	} {
		assert.Contains(t, detail, line)
	}

	data, err := FormatIssueJSON(issue)
	require.NoError(t, err)
	var back Issue
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, *issue, back)

	list, err := FormatIssueListJSON(nil)
	require.NoError(t, err)
	assert.Equal(t, "[]", string(list))
}

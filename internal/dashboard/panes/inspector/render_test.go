package inspector

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/dashboard/domain"
	"github.com/sageox/ox/internal/dashboard/state"
	"github.com/sageox/ox/internal/session"
)

// text strips styling and collapses runs of spaces, so assertions are about what
// a reader sees and not about label column padding.
func text(s string) string {
	lines := strings.Split(ansi.Strip(s), "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	return strings.Join(lines, "\n")
}

// flat ignores line breaks: long labels currently wrap inside the label column.
func flat(s string) string { return strings.Join(strings.Fields(ansi.Strip(s)), " ") }

// Failure prevented: selecting an item opens the wrong detail panel.
func TestViewShowsTheDetailForTheSelectedKind(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		target domain.InspectorTarget
		want   string
	}{
		{"session", domain.InspectorTarget{Kind: domain.TargetSession, Session: &session.SessionInfo{Username: "person-a"}}, "User person-a"},
		{"workspace", domain.InspectorTarget{Kind: domain.TargetWorkspace, Workspace: &daemon.WorkspaceSyncStatus{TeamName: "Team Blue"}}, "Team Blue"},
		{"issue", domain.InspectorTarget{Kind: domain.TargetIssue, Issue: &daemon.DaemonIssue{Type: "merge_conflict"}}, "Type merge_conflict"},
		{"murmur", domain.InspectorTarget{Kind: domain.TargetMurmur, Murmur: &domain.MurmurEntry{Topic: "wip"}}, "Topic wip"},
		{"discussion", domain.InspectorTarget{Kind: domain.TargetTeamDiscussion, Discussion: &domain.TeamDiscussion{Title: "Roadmap sync"}}, "Roadmap sync"},
		{"auth", domain.InspectorTarget{Kind: domain.TargetAuth}, "auth status unavailable"},
		{"codedb", domain.InspectorTarget{Kind: domain.TargetCodeDB}, "code index not available"},
		{"sync health", domain.InspectorTarget{Kind: domain.TargetSyncHealth}, "sync status unavailable"},
		{"soul", domain.InspectorTarget{Kind: domain.TargetSOUL}, "SOUL.md not found"},
		{"instance", domain.InspectorTarget{Kind: domain.TargetInstance, Instance: &daemon.InstanceInfo{AgentID: "Ox1111"}}, "Agent ID Ox1111"},
		{"daemon errors", domain.InspectorTarget{Kind: domain.TargetDaemonErrors}, "no unviewed errors"},
		{"agent work", domain.InspectorTarget{Kind: domain.TargetAgentWork}, "agent work not available"},
		{"callers", domain.InspectorTarget{Kind: domain.TargetCallers}, "no connected clones"},
		{"team context", domain.InspectorTarget{Kind: domain.TargetTeamContext, TeamContext: &domain.TeamContextEntry{TeamSlug: "blue"}}, "Slug blue"},
		{"whisper", domain.InspectorTarget{Kind: domain.TargetWhisperHistory}, "no whisper data"},
		{"nothing selected", domain.InspectorTarget{Kind: domain.TargetNone}, "ox dashboard"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &state.Store{Selected: &tc.target}
			got := text(New().View(store, 60, 40, 0))
			assert.Contains(t, got, "Inspector")
			assert.Contains(t, got, tc.want)
		})
	}
}

// Failure prevented: the panel grows past its rows, or scroll keys do nothing.
func TestViewScrollsAndKeepsItsHeight(t *testing.T) {
	t.Parallel()
	target := domain.InspectorTarget{Kind: domain.TargetDaemonErrors}
	for i := range 20 {
		target.StoredErrors = append(target.StoredErrors, daemon.StoredError{Severity: "error", Message: fmt.Sprintf("failure-%02d", i)})
	}
	store := &state.Store{Selected: &target}
	render := func(scroll int) string { return text(New().View(store, 60, 10, scroll)) }

	top, scrolled, past := render(0), render(20), render(500)
	assert.Len(t, strings.Split(top, "\n"), 10)
	assert.Len(t, strings.Split(scrolled, "\n"), 10)
	for _, out := range []string{top, scrolled, past} {
		assert.Contains(t, out, "Inspector", "title stays pinned while scrolling")
	}
	assert.Contains(t, top, "failure-00")
	assert.NotContains(t, top, "failure-10")
	assert.NotContains(t, scrolled, "failure-00")
	assert.Contains(t, scrolled, "failure-07")
	assert.NotContains(t, past, "failure-")

	assert.Empty(t, New().View(store, 3, 10, 0), "too narrow to draw")
	assert.Empty(t, New().View(store, 60, 1, 0), "too short to draw")
}

// Failure prevented: long prose is cut off or runs past the panel edge.
func TestViewWrapsProseToItsWidth(t *testing.T) {
	t.Parallel()
	prose := strings.Repeat("alpha bravo charlie delta ", 10) + "final-word"
	targets := map[string]domain.InspectorTarget{
		"murmur":       {Kind: domain.TargetMurmur, Murmur: &domain.MurmurEntry{Content: prose}},
		"session":      {Kind: domain.TargetSession, Session: &session.SessionInfo{Summary: prose}},
		"discussion":   {Kind: domain.TargetTeamDiscussion, Discussion: &domain.TeamDiscussion{Preview: prose}},
		"whisper":      {Kind: domain.TargetWhisperHistory, WhisperHistory: []domain.WhisperHistoryEntry{{Content: prose}}},
		"team context": {Kind: domain.TargetTeamContext, TeamContext: &domain.TeamContextEntry{SOULPreview: prose}},
		"issue":        {Kind: domain.TargetIssue, Issue: &daemon.DaemonIssue{Summary: prose}},
	}
	for name, target := range targets {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out := New().View(&state.Store{Selected: &target}, 40, 60, 0)
			assert.Contains(t, text(out), "final-word", "prose must not be truncated")
			for _, line := range strings.Split(out, "\n") {
				assert.LessOrEqual(t, ansi.StringWidth(line), 40, "line %q", ansi.Strip(line))
			}
		})
	}
}

// Failure prevented: a healthy dashboard looks offline, or an offline one looks healthy.
func TestDefaultPanelReportsDaemonAuthAndIssues(t *testing.T) {
	t.Parallel()
	offline := text(RenderDefault(nil, 0, 60))
	assert.Contains(t, offline, "daemon offline")
	assert.Contains(t, offline, "ox daemon start")
	assert.NotContains(t, offline, "daemon running")

	anonymous := text(RenderDefault(&daemon.StatusData{Running: true}, 0, 60))
	assert.Contains(t, anonymous, "daemon running")
	assert.Contains(t, anonymous, "not authenticated")
	assert.NotContains(t, anonymous, "Active AI coworkers")
	assert.NotContains(t, anonymous, "Issues")

	status := &daemon.StatusData{
		Running:           true,
		Version:           "9.8.7",
		AuthenticatedUser: &daemon.AuthenticatedUser{Email: "person@test.sageox.ai"},
		Issues: []daemon.DaemonIssue{
			{Severity: "critical", Type: "first_issue"},
			{Severity: "warning", Type: "second_issue"},
			{Severity: "info", Type: "third_issue"},
			{Severity: "error", Type: "fourth_issue"},
		},
	}
	rendered := RenderDefault(status, 2, 60)
	healthy := text(rendered)
	assert.Contains(t, healthy, "daemon running v9.8.7")
	assert.Contains(t, healthy, "person@test.sageox.ai")
	assert.Contains(t, flat(rendered), "Active AI coworkers 2")
	assert.Contains(t, healthy, "[CRITICAL] first_issue")
	assert.Contains(t, healthy, "[WARNING] second_issue")
	assert.Contains(t, healthy, "[INFO] third_issue")
	assert.NotContains(t, healthy, "fourth_issue", "only the top three issues are listed")
}

// Failure prevented: a stale or broken code index reads as current.
func TestCodeDBPanelReportsFreshnessCountsAndStorage(t *testing.T) {
	t.Parallel()
	ages := []struct {
		name string
		age  time.Duration
		want string
	}{
		{"fresh", 2*time.Hour + time.Minute, "Indexed 2h ago\n"},
		{"aging", 8*time.Hour + time.Minute, "Indexed 8h ago (aging)"},
		{"stale", 49 * time.Hour, "Indexed 2d ago (stale)"},
	}
	for _, tc := range ages {
		got := text(RenderCodeDB(domain.InspectorTarget{CodeDB: &daemon.CodeDBStats{LastIndexed: time.Now().Add(-tc.age)}}, 60))
		assert.Contains(t, got, tc.want, tc.name)
		assert.NotContains(t, got, "indexing", tc.name)
		assert.NotContains(t, got, "Error", tc.name)
		assert.NotContains(t, got, "Storage", tc.name)
	}

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "metadata.db"), make([]byte, 3<<20), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "bleve", "code", "nested"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bleve", "code", "a"), make([]byte, 2048), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bleve", "code", "nested", "b"), make([]byte, 1024), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "bleve", "diff"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bleve", "diff", "c"), make([]byte, 12), 0o600))

	got := text(RenderCodeDB(domain.InspectorTarget{CodeDB: &daemon.CodeDBStats{
		IndexingNow: true, LastError: "disk full",
		Commits: 11, Blobs: 22, Symbols: 33, Comments: 44, PRs: 55, Issues: 66,
		DataDir: dir,
		Repos: []daemon.RepoStats{
			{Name: "ox", Commits: 7, Blobs: 8},
			{Path: "/work/unnamed-repo", Commits: 9, Blobs: 10},
		},
	}}, 80))
	for _, want := range []string{
		"indexing…", "Error disk full",
		"Commits 11", "Blobs 22", "Symbols 33", "Comments 44", "PRs 55", "Issues 66",
		"ox commits:7 blobs:8", "/work/unnamed-repo commits:9 blobs:10",
		"SQLite 3.0 MB", "Bleve/code 3 KB", "Bleve/diff 12 B",
	} {
		assert.Contains(t, got, want)
	}
	assert.NotContains(t, got, "Bleve/comment", "absent indexes are not listed")
	assert.NotContains(t, got, "Indexed", "no age is claimed when the index was never built")
}

// Failure prevented: a failing or never-synced workspace looks fine.
func TestSyncHealthPanelShowsPerWorkspaceState(t *testing.T) {
	t.Parallel()
	offline := text(RenderSyncHealth(domain.InspectorTarget{SyncHealth: &daemon.StatusData{TotalSyncs: 5}}, 60))
	assert.Contains(t, offline, "daemon offline")
	assert.NotContains(t, offline, "Total syncs")

	got := text(RenderSyncHealth(domain.InspectorTarget{SyncHealth: &daemon.StatusData{
		Running: true, TotalSyncs: 41, SyncsLastHour: 6, AvgSyncTime: 1234*time.Millisecond + 400*time.Microsecond,
		Workspaces: map[string][]daemon.WorkspaceSyncStatus{"team-context": {
			{TeamName: "Fresh Team", LastSync: time.Now().Add(-3*time.Minute - time.Second), LastGCTime: time.Now().Add(-2*time.Hour - time.Minute)},
			{ID: "never-ws", LastErr: "auth rejected", Syncing: true},
			{TeamName: "Custom GC", LastSync: time.Now().Add(-26 * time.Hour), LastGCTime: time.Now().Add(-time.Hour - time.Minute), GCIntervalDays: 3},
		}},
	}}, 60))
	blocks := strings.Split(got, "\n\n")
	block := func(title string) string {
		for _, b := range blocks {
			if strings.HasPrefix(b, title) {
				return b
			}
		}
		t.Fatalf("no block %q in:\n%s", title, got)
		return ""
	}
	assert.Contains(t, got, "Total syncs 41\nLast hour 6\nAvg sync 1.234s")

	fresh := block("Fresh Team (team-context)")
	assert.Contains(t, fresh, "Last sync 3m ago")
	assert.Contains(t, fresh, "Last GC 2h ago")
	assert.Contains(t, fresh, "every 7 days", "unset cadence falls back to the default")
	assert.NotContains(t, fresh, "Error")

	broken := block("never-ws (team-context)")
	assert.Contains(t, broken, "Last sync never")
	assert.Contains(t, broken, "syncing now")
	assert.Contains(t, broken, "Error auth rejected")
	assert.NotContains(t, broken, "Last GC")

	custom := block("Custom GC (team-context)")
	assert.Contains(t, custom, "Last sync 1d ago")
	assert.Contains(t, custom, "every 3 days")
}

// Failure prevented: the session detail drops facts or claims a finished session is recording.
func TestSessionPanelShowsSessionFacts(t *testing.T) {
	t.Parallel()
	created := time.Date(2025, 3, 4, 10, 0, 0, 0, time.UTC)
	live := text(RenderSession(domain.InspectorTarget{Session: &session.SessionInfo{
		Username: "person-a", AgentID: "Ox2222", CreatedAt: created, ModTime: created.Add(90 * time.Second),
		EntryCount: 17, Recording: true,
	}}, 60))
	for _, want := range []string{"User person-a", "Agent Ox2222", "Created Mar 4", "Duration 1m30s", "Entries 17", "● recording"} {
		assert.Contains(t, live, want)
	}
	assert.NotContains(t, live, "Ended")
	assert.NotContains(t, live, "Summary")

	done := text(RenderSession(domain.InspectorTarget{Session: &session.SessionInfo{StopReason: "stopped by user"}}, 60))
	assert.Contains(t, done, "Ended stopped by user")
	assert.Contains(t, done, "Created —")
	for _, absent := range []string{"recording", "Duration", "Entries", "User", "Agent"} {
		assert.NotContains(t, done, absent)
	}
}

// Failure prevented: the written summary on disk is ignored in favor of the one-line field.
func TestSessionPanelPrefersSummaryMarkdown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := &session.SessionInfo{FilePath: filepath.Join(dir, "raw.jsonl"), Summary: "short-fallback-summary"}
	render := func() string { return text(RenderSession(domain.InspectorTarget{Session: sess}, 80)) }

	assert.Contains(t, render(), "short-fallback-summary")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.md"), []byte("# Outcome\n\nRewired-the-uploader.\n"), 0o600))
	got := render()
	assert.Contains(t, got, "Rewired-the-uploader.")
	assert.NotContains(t, got, "short-fallback-summary")
}

// Failure prevented: the agent work queue misreports what is running or failed.
func TestAgentWorkPanelListsQueueActiveAndRecent(t *testing.T) {
	t.Parallel()
	idle := flat(RenderAgentWork(domain.InspectorTarget{AgentWork: &agentwork.AgentWorkStatus{}}, 80))
	assert.Contains(t, idle, "Enabled no")
	assert.Contains(t, idle, "Agent available no")
	assert.Contains(t, idle, "Queue depth 0")
	assert.NotContains(t, idle, "Active")
	assert.NotContains(t, idle, "Recent")

	aw := &agentwork.AgentWorkStatus{
		Enabled: true, AgentAvail: true, AgentType: "claude-code", QueueDepth: 4,
		Stats:  agentwork.AgentWorkStats{TotalInvocations: 12, Successes: 9, Failures: 3},
		Active: []agentwork.AgentProcess{{WorkType: "summarize", Target: "session-alpha", StartedAt: time.Now().Add(-90 * time.Second)}},
		Recent: []agentwork.AgentProcess{{WorkType: "job-0", Status: "failed", Duration: 2 * time.Second, Error: "timed out"}},
	}
	for i := 1; i < 8; i++ {
		aw.Recent = append(aw.Recent, agentwork.AgentProcess{WorkType: fmt.Sprintf("job-%d", i), Status: "ok", Duration: time.Second})
	}
	got := flat(RenderAgentWork(domain.InspectorTarget{AgentWork: aw}, 80))
	for _, want := range []string{
		"Enabled yes", "Agent type claude-code", "Agent available yes", "Queue depth 4",
		"Total invocations 12", "Successes 9", "Failures 3",
		"summarize · session-alpha · 1m30s", "job-0 · failed · 2s · timed out", "job-4 · ok · 1s",
	} {
		assert.Contains(t, got, want)
	}
	assert.NotContains(t, got, "job-5", "only the five most recent are listed")
}

// Failure prevented: an undelivered whisper reads as delivered, or grouped whispers vanish.
func TestWhisperPanelShowsDeliveryAndRelated(t *testing.T) {
	t.Parallel()
	pending := text(RenderWhisperHistory(domain.InspectorTarget{WhisperHistory: []domain.WhisperHistoryEntry{
		{AgentID: "agent-0123456789abcdef", Topic: "blocked", Source: "murmur-nudge", Content: "check the migration"},
	}}, 60))
	for _, want := range []string{"Agent …456789abcdef", "Topic blocked", "Source murmur-nudge", "Status pending", "check the migration"} {
		assert.Contains(t, pending, want)
	}
	assert.NotContains(t, pending, "delivered")
	assert.NotContains(t, pending, "Related")

	grouped := text(RenderWhisperHistory(domain.InspectorTarget{WhisperHistory: []domain.WhisperHistoryEntry{
		{AgentID: "Ox3333", Delivered: true},
		{Content: strings.Repeat("x", 80)},
		{Content: "second related"},
	}}, 60))
	assert.Contains(t, grouped, "Agent Ox3333")
	assert.Contains(t, grouped, "Status delivered")
	assert.Contains(t, grouped, "Related (2 more)")
	assert.Contains(t, grouped, strings.Repeat("x", 59)+"…")
	assert.NotContains(t, grouped, strings.Repeat("x", 60))
	assert.Contains(t, grouped, "second related")
}

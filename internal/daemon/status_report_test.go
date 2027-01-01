package daemon

import (
	"bytes"
	"encoding/json"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fullStatusData() *StatusData {
	recent := time.Now().Add(-3 * time.Minute)
	return &StatusData{
		Running: true, Pid: 4242, Version: "0.9.1+abc123", Uptime: 2*time.Hour + 5*time.Minute,
		SyncIntervalRead: 5 * time.Minute, TotalSyncs: 12, AvgSyncTime: 2 * time.Second,
		RecentErrorCount: 1, LastError: "dial tcp: connection refused",
		LastSync: recent, ProjectTeamID: "team_a",
		Workspaces: map[string][]WorkspaceSyncStatus{
			"ledger": {{ID: "ledger", Path: "/data/ledger", Exists: true, LastSync: recent}},
			"team-context": {
				{TeamID: "team_b", Path: "/data/b", Exists: false},
				{TeamID: "team_a", TeamName: "Alpha", Path: "/data/a", Exists: true, LastSync: recent, LastGCTime: recent},
				{TeamID: "team_c", TeamName: "Gamma", Path: "/data/c", Exists: true, LastErr: "merge conflict"},
			},
			"kb": {{ID: "kb_1", Slug: "runbooks", KBType: "team", Path: "/data/kb", Exists: true, Syncing: true}},
		},
		CodeDB:            &CodeDBStats{IndexExists: true, LastIndexed: recent, Commits: 70, Blobs: 300, PRs: 4, Issues: 2},
		Issues:            []DaemonIssue{{Type: "diverged", Severity: "error", Repo: "ledger", Summary: "branch diverged"}},
		InactivityTimeout: time.Hour, TimeSinceActivity: 2 * time.Hour,
		GlobalSyncEndpoint: "test.sageox.ai",
	}
}

// Failure prevented: `ox daemon status --json` putting another team's context
// under the project, losing a workspace's state, or reporting wrong health.
func TestBuildStatusJSON(t *testing.T) {
	t.Parallel()
	status := fullStatusData()
	data, err := json.Marshal(BuildStatusJSON(status, "0.9.1"))
	require.NoError(t, err)
	var got StatusJSON
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // strict-reader-ok: test asserting ox-generated output
	require.NoError(t, dec.Decode(&got))

	assert.Equal(t, "warning", got.Health)
	assert.Equal(t, "0.9.1", got.Version)
	assert.Equal(t, "2h 5m", got.Uptime)
	assert.Equal(t, statusSyncJSON{Repos: 5, Interval: "5m", TotalSyncs: 12, AvgTime: "2s", Errors: 1, LastError: status.LastError}, got.Sync)

	require.NotNil(t, got.Project.Ledger)
	assert.Equal(t, "ok", got.Project.Ledger.Status)
	assert.Equal(t, "/data/ledger", got.LedgerPath)
	require.NotNil(t, got.LastSync)
	assert.True(t, got.LastSync.Equal(status.LastSync))

	require.NotNil(t, got.Project.TeamContext)
	assert.Equal(t, "Alpha", got.Project.TeamContext.TeamName)
	assert.Regexp(t, `^in 6d|^in 167h`, got.Project.TeamContext.GCStatus)

	require.Len(t, got.OtherTeams, 2)
	assert.Equal(t, "team_b", got.OtherTeams[0].TeamName, "unnamed team falls back to its ID")
	assert.Equal(t, "not_cloned", got.OtherTeams[0].Status)
	assert.Equal(t, "due", got.OtherTeams[0].GCStatus)
	assert.Nil(t, got.OtherTeams[0].LastSync)
	assert.Equal(t, "error", got.OtherTeams[1].Status)

	require.Len(t, got.Bubbles, 1)
	assert.Equal(t, statusBubbleJSON{KBID: "kb_1", Slug: "runbooks", KBType: "team", Status: "syncing", Path: "/data/kb"}, got.Bubbles[0])
	assert.Equal(t, []statusIssueJSON{{Type: "diverged", Severity: "error", Summary: "branch diverged", Repo: "ledger"}}, got.Issues)
	require.NotNil(t, got.Project.CodeIndex)
	assert.Equal(t, "ok", got.Project.CodeIndex.Status)
	assert.Equal(t, 70, got.Project.CodeIndex.Commits)
	assert.Equal(t, "<1s", got.AutoExitIn, "an overdue auto-exit must not go negative")
	assert.False(t, got.GlobalSyncOwner)
	assert.Equal(t, "test.sageox.ai", got.GlobalSyncEndpoint)
}

// Failure prevented: a CLI talking to an older daemon (no workspaces map) losing
// the ledger path, and a never-synced workspace being called "ok".
func TestBuildStatusJSON_Degraded(t *testing.T) {
	t.Parallel()
	last := time.Now()
	got := BuildStatusJSON(&StatusData{LedgerPath: "/data/old", LastSync: last, SyncIntervalRead: time.Hour}, "")
	assert.Nil(t, got.Project.Ledger)
	assert.Equal(t, "/data/old", got.LedgerPath)
	require.NotNil(t, got.LastSync)
	assert.True(t, got.LastSync.Equal(last))
	assert.Empty(t, got.AutoExitIn)

	got = BuildStatusJSON(&StatusData{RecentErrorCount: 5, Workspaces: map[string][]WorkspaceSyncStatus{
		"ledger": {{Exists: true}},
	}}, "")
	assert.Equal(t, "critical", got.Health)
	require.NotNil(t, got.Project.Ledger)
	assert.Equal(t, "not_synced", got.Project.Ledger.Status)
}

// Failure prevented: a broken, unbuilt or still-building code index being
// reported to agents as usable, or the reverse.
func TestBuildCodeIndexJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stats CodeDBStats
		want  statusCodeIndexJSON
	}{
		{"indexing", CodeDBStats{IndexingNow: true, IndexExists: true}, statusCodeIndexJSON{Status: "indexing"}},
		{"no index", CodeDBStats{}, statusCodeIndexJSON{Status: "pending"}},
		{"failed before any commit", CodeDBStats{IndexExists: true, LastError: "boom"}, statusCodeIndexJSON{Status: "pending"}},
		{"failed after indexing", CodeDBStats{IndexExists: true, Commits: 3, LastError: "boom"}, statusCodeIndexJSON{Status: "error", Error: "boom"}},
		{"never timestamped", CodeDBStats{IndexExists: true}, statusCodeIndexJSON{Status: "ready"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := BuildStatusJSON(&StatusData{CodeDB: &tt.stats}, "")
			require.NotNil(t, got.Project.CodeIndex)
			assert.Equal(t, tt.want, *got.Project.CodeIndex)
		})
	}
}

// Failure prevented: the human status tree filing another team under "This
// Project", or hiding a workspace's error or not-cloned state.
func TestFormatWorkspaceGroups(t *testing.T) {
	t.Parallel()
	out := stripANSI(formatWorkspaceGroups(fullStatusData(), false))
	project, others, ok := bytes.Cut([]byte(out), []byte("Other Team Contexts (2)"))
	require.True(t, ok, out)

	assert.Regexp(t, `├── Ledger +● 3m ago`, string(project))
	assert.Regexp(t, `├── Alpha \(team context\) +● 3m ago · gc in`, string(project))
	assert.Regexp(t, `└── Code index +● 3m ago +70 commits, 300 blobs, 4 PRs, 2 issues`, string(project))
	assert.NotContains(t, string(project), "Gamma")
	assert.Regexp(t, `├── team_b +○ not cloned · gc due`, string(others))
	assert.Regexp(t, `└── Gamma +○ merge conflict`, string(others))
	assert.Regexp(t, `└── runbooks \(team\) +◐ syncing`, string(others))

	// the status column lines up despite the styled, different-length labels
	var columns []int
	for _, line := range regexp.MustCompile(`(?m)^ +[├└]── (Ledger|Alpha|Code index).*$`).FindAllString(string(project), -1) {
		columns = append(columns, len([]rune(line[:bytes.IndexRune([]byte(line), '●')])))
	}
	require.Len(t, columns, 3)
	assert.Equal(t, columns[0], columns[1])
	assert.Equal(t, columns[0], columns[2])

	assert.Empty(t, formatWorkspaceGroups(&StatusData{}, false))
}

// Failure prevented: `ox daemon status` (plain and verbose) dropping errors,
// issues, version mismatch, activity or sync history the user needs to act on.
func TestFormatStatusVerbose(t *testing.T) {
	t.Parallel()
	status := fullStatusData()
	status.Activity = &ActivitySummary{Agents: []ActivityEntry{{Key: "a1"}, {Key: "a2", Last: time.Now().Add(-2 * time.Minute)}}}
	status.AuthenticatedUser = &AuthenticatedUser{Email: "person@test.sageox.ai"}
	status.OpenFDs, status.OpenFDLimit = 64, 256
	status.StartupDurationMs, status.ThrottleDurationMs = 900, 200
	status.Callers = []CallerInfo{{Path: "/data/clone", AgentID: "Ox1234"}}
	var history []SyncEvent
	for i := range 12 {
		history = append(history, SyncEvent{Time: time.Date(2027, 1, 1, 10, i, 0, 0, time.Local), Type: "pull", Duration: time.Second, FilesChanged: i})
	}

	plain := stripANSI(FormatStatus(status, "0.9.2"))
	for _, want := range []string{
		"◐ Warning — 2h 5m uptime, v0.9.1", "(mismatch: daemon v0.9.1)",
		"Syncing 5 repos every 5m, 12 syncs, 2s avg, 1 errors",
		"Last error: Server unreachable (connection refused)", "Hint: Will retry automatically",
		"Issues (1)", "ledger: branch diverged", "Auto-exit in <1s",
	} {
		assert.Contains(t, plain, want)
	}
	assert.NotContains(t, plain, "Internals")

	verbose := stripANSI(FormatStatusVerbose(status, history, "0.9.1"))
	for _, want := range []string{"(matching)", "Activity (4h)", "Recent Syncs"} {
		assert.Contains(t, verbose, want)
	}
	assert.Regexp(t, `PID: +4242`, verbose)
	assert.Regexp(t, `Clone: +/data/clone \(Ox1234\)`, verbose)
	assert.Regexp(t, `User: +person@test\.sageox\.ai`, verbose)
	assert.Regexp(t, `FDs open: +64 / 256 \(25%\)`, verbose)
	assert.Regexp(t, `Startup: +900ms \(throttled 200ms\)`, verbose)
	assert.Regexp(t, `Agents: +2 \(last 2m ago\)`, verbose)
	assert.Regexp(t, `10:02:00 +pull +1s +2\n`, verbose)
	assert.Regexp(t, `10:11:00 +pull +1s +11\n`, verbose)
	assert.NotContains(t, verbose, "10:01:00", "history is capped at the last 10")
}

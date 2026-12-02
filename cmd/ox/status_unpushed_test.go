package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/status"
)

// cloneWithUnpushedCommits returns a clone of a bare remote that is `ahead`
// commits ahead of its upstream.
func cloneWithUnpushedCommits(t *testing.T, ahead int) string {
	t.Helper()

	seed := t.TempDir()
	runGitOrFail(t, seed, "init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(seed, "seed.txt"), []byte("v"), 0o644))
	runGitOrFail(t, seed, "add", ".")
	runGitOrFail(t, seed, "commit", "-q", "-m", "seed")

	remote := filepath.Join(t.TempDir(), "remote.git")
	cloneBareRemote(t, seed, remote)

	clone := filepath.Join(t.TempDir(), "clone")
	out, err := exec.Command("git", "clone", "-q", remote, clone).CombinedOutput()
	require.NoError(t, err, "%s", out)

	for i := 0; i < ahead; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(clone, fmt.Sprintf("local%d.txt", i)), []byte("v"), 0o644))
		runGitOrFail(t, clone, "add", ".")
		runGitOrFail(t, clone, "commit", "-q", "-m", fmt.Sprintf("local %d", i))
	}
	return clone
}

// TestStatus_UnpushedCommitsAreNotReportedAsSynced drives the real git state of
// a Ledger and a Team Context through `ox status`, in both its JSON and text
// forms.
//
// Failure prevented: a Team Context held 3 commits that never reached the
// remote while `ox status` reported "synced". `ox skills publish` committed to
// Team Context and nothing pushed it (#1477); the user's AI coworkers read
// "synced" and trusted that teammates could see the work.
func TestStatus_UnpushedCommitsAreNotReportedAsSynced(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git clone operations")
	}

	tests := []struct {
		name       string
		ahead      int
		wantSynced bool
		wantStatus string
	}{
		{"no unpushed commits is synced (negative control)", 0, true, "synced"},
		{"one unpushed commit", 1, false, "1 unpushed commit"},
		{"three unpushed commits", 3, false, "3 unpushed commits"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := cloneWithUnpushedCommits(t, tt.ahead)

			repoStatus := getGitRepoStatus(repo, time.Time{}, false)
			assert.Equal(t, tt.ahead, repoStatus.AheadCount)
			assert.Equal(t, tt.wantSynced, repoStatus.IsSynced)

			text, _ := status.FormatGitRepoStatus(repoStatus)
			assert.Equal(t, tt.wantStatus, text, "text form")

			localCfg := &config.LocalConfig{
				Ledger:       &config.LedgerConfig{Path: repo},
				TeamContexts: []config.TeamContext{{TeamID: "team_1", Path: repo}},
			}
			output := buildStatusJSON(
				false, nil, nil, "test.sageox.ai", "/tmp/auth.json", false,
				"/tmp/config", "/tmp/cwd", "/tmp/cwd/.sageox", false,
				localCfg, "", nil, nil,
				nil, nil,
				statusBubblesSummary{},
			)

			require.NotNil(t, output.Ledger)
			assert.Equal(t, tt.wantStatus, output.Ledger.Status, "ledger json")
			assert.Equal(t, tt.ahead, output.Ledger.UnpushedCommits)
			require.Len(t, output.TeamContexts, 1)
			assert.Equal(t, tt.wantStatus, output.TeamContexts[0].Status, "team context json")
			assert.Equal(t, tt.ahead, output.TeamContexts[0].UnpushedCommits)
		})
	}
}

// TestTeamContextViews_ShowUnpushedCommits drives the two text views of a Team
// Context that the JSON path already covered: the compact table cell and the
// detail card.
//
// Failure prevented: the default "Other Team Contexts" table and the detail
// card read only the uncommitted count, so a clean checkout holding three
// commits the remote never saw still said "synced" in the views a reader sees
// first, while `ox status --json` reported the commits.
func TestTeamContextViews_ShowUnpushedCommits(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git clone operations")
	}

	tests := []struct {
		name      string
		ahead     int
		wantCell  string
		wantCard  string
		omitsSync bool
		dirty     bool // also leave one tracked file edited
	}{
		{"clean checkout stays synced (negative control)", 0, "✓ synced", "synced", false, false},
		{"one unpushed commit", 1, "1 unpushed", "1 unpushed commit", true, false},
		{"three unpushed commits warn", 3, "⚠ 3 unpushed", "3 unpushed commits", true, false},
		{"edits alone keep the uncommitted wording", 0, "1 uncommitted", "1 uncommitted", true, true},
		{"edits and one unpushed commit show both", 1, "1 dirty, 1 ahead", "1 uncommitted, 1 unpushed commit", true, true},
		{"edits and three unpushed commits warn", 3, "⚠ 1 dirty, 3 ahead", "1 uncommitted, 3 unpushed commits", true, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := cloneWithUnpushedCommits(t, tt.ahead)
			if tt.dirty {
				require.NoError(t, os.WriteFile(filepath.Join(repo, "seed.txt"), []byte("edited"), 0o644))
			}

			cell := teamContextSyncCell(repo, nil)
			assert.Equal(t, tt.wantCell, cell)
			assert.LessOrEqual(t, len([]rune(cell)), tcSyncColumn, "cell must fit its table column")

			card := stripANSIBubbles(renderRepoStatusValue(getGitRepoStatus(repo, time.Time{}, false)))
			assert.Contains(t, card, tt.wantCard)
			if tt.omitsSync {
				assert.NotContains(t, cell, "synced")
				assert.NotContains(t, card, "synced")
			}
		})
	}
}

// TestBuildStatusJSON_DaemonThatDoesNotAnswerIsStillRunning pins what
// `ox status --json` says about a daemon whose process is alive but whose
// status request got no answer in time.
//
// Failure prevented: the JSON said daemon.running=false while the text view
// and `ox doctor` said the daemon was running, so an AI coworker reading JSON
// ran `ox daemon start` against a daemon that was only busy.
func TestBuildStatusJSON_DaemonThatDoesNotAnswerIsStillRunning(t *testing.T) {
	tests := []struct {
		name             string
		state            daemon.DaemonState
		status           *daemon.StatusData
		wantRunning      bool
		wantUnresponsive bool
	}{
		{"answered", daemon.DaemonStateRunning, &daemon.StatusData{Running: true, Pid: 42}, true, false},
		{"alive but silent", daemon.DaemonStateRunning, nil, true, true},
		{"alive but not accepting connections", daemon.DaemonStateStuck, nil, true, true},
		{"still starting", daemon.DaemonStateStarting, nil, false, false},
		{"not running", daemon.DaemonStateStopped, nil, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prev := daemonGetState
			daemonGetState = func() daemon.DaemonState { return tt.state }
			t.Cleanup(func() { daemonGetState = prev })

			output := buildStatusJSON(
				false, nil, nil, "test.sageox.ai", "/tmp/auth.json", false,
				"/tmp/config", "/tmp/cwd", "/tmp/cwd/.sageox", false,
				nil, "/tmp/cwd", nil, nil,
				tt.status, nil,
				statusBubblesSummary{},
			)

			require.NotNil(t, output.Daemon)
			assert.Equal(t, tt.wantRunning, output.Daemon.Running)
			assert.Equal(t, tt.wantUnresponsive, output.Daemon.Unresponsive)
		})
	}
}

// TestTeamContextSyncCell_StaleDoesNotHideUnpushedCommits pins that a stale
// sync time and unpushed work both reach the table cell.
//
// Failure prevented: the stale branch returned before the repository was read,
// so a Team Context that had not synced in days AND held commits the remote
// never saw showed only "⚠ stale 3 days ago". The reader could not tell that
// work was at risk of staying local.
func TestTeamContextSyncCell_StaleDoesNotHideUnpushedCommits(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git clone operations")
	}

	tests := []struct {
		name     string
		ahead    int
		dirty    bool
		wantCell string
	}{
		{"stale and clean keeps the age (negative control)", 0, false, "⚠ stale 3 days ago"},
		{"stale with unpushed commits shows them", 3, false, "⚠ stale, 3 ahead"},
		{"stale with edits shows them", 0, true, "⚠ stale, 1 dirty"},
		{"stale with both leads with the unpushed commits", 2, true, "⚠ stale, 2 ahead"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := cloneWithUnpushedCommits(t, tt.ahead)
			if tt.dirty {
				require.NoError(t, os.WriteFile(filepath.Join(repo, "seed.txt"), []byte("edited"), 0o644))
			}
			require.NoError(t, daemon.SaveSyncState(repo, &daemon.SyncState{LastSync: time.Now().Add(-72 * time.Hour)}))

			cell := teamContextSyncCell(repo, nil)

			assert.Equal(t, tt.wantCell, cell)
			assert.LessOrEqual(t, len([]rune(cell)), tcSyncColumn, "cell must fit its table column")
		})
	}
}

// TestPendingWorkCell_FitsTheColumnAtAnyCount pins that the combined cell
// keeps the unpushed count whole however large the counts get.
//
// Failure prevented: "⚠ 10 dirty, 10 ahead" is 20 columns, so the table cut
// it to "⚠ 10 dirty, 10 ah", and larger counts lost the word and then digits.
// The reader saw edits but could not tell how many commits were at risk.
func TestPendingWorkCell_FitsTheColumnAtAnyCount(t *testing.T) {
	tests := []struct {
		dirty, ahead int
		want         string
	}{
		{1, 1, "1 dirty, 1 ahead"},
		{10, 1, "10 dirty, 1 ahead"},
		{1, 3, "⚠ 1 dirty, 3 ahead"},
		{10, 10, "⚠ 10 ahead, dirty"},
		{123, 456, "⚠ 456 ahead, dirty"},
		{999, 999, "⚠ 999 ahead, dirty"},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%d dirty %d ahead", tt.dirty, tt.ahead), func(t *testing.T) {
			cell := pendingWorkCell(tt.dirty, tt.ahead)

			assert.Equal(t, tt.want, cell)
			assert.LessOrEqual(t, len([]rune(cell)), tcSyncColumn, "cell must fit its table column")
			assert.Contains(t, cell, fmt.Sprintf("%d ahead", tt.ahead), "the unpushed count must stay whole")

			row := renderTeamContextTable([][4]string{{"Team", "private", "member", cell}})
			assert.Contains(t, row, cell, "the table must print the cell untruncated")
		})
	}
}

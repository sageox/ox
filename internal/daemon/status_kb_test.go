package daemon

// Tests for kbWorkspaceStatus — the on-disk scanner that feeds the Knowledge
// Bubbles section of `ox daemon status`. The scanner must work in ANY daemon
// (owner or follower), so these tests exercise it without a global-sync lease
// and assert only on what's physically on disk.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/paths"
	"github.com/stretchr/testify/require"
)

// writeBubbleOnDisk materializes a bubble dir under the canonical kb root with
// an optional .git marker and meta.json, matching what reconcileBubble writes.
func writeBubbleOnDisk(t *testing.T, kbID string, hasGit bool, meta *kbMeta) {
	t.Helper()
	dir := paths.KBDir(endpoint.Get(), kbID)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".sageox"), 0o755))
	if hasGit {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	}
	if meta != nil {
		data, err := json.MarshalIndent(meta, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".sageox", "meta.json"), data, 0o644))
	}
}

// TestKBWorkspaceStatus_ReportsClonedBubbles verifies synced bubbles surface
// with their slug/type/last-sync read from meta.json.
// Failure prevented: `ox daemon status` shows no knowledge bubbles even though
// the daemon is actively syncing them to disk.
func TestKBWorkspaceStatus_ReportsClonedBubbles(t *testing.T) {
	kbTestEnv(t)
	s, _ := kbTestScheduler(t)

	synced := time.Now().UTC().Truncate(time.Second)
	writeBubbleOnDisk(t, "kb_personal_1", true, &kbMeta{
		Type:     api.KBTypePersonal,
		Slug:     "my-notes",
		LastSync: synced,
	})
	writeBubbleOnDisk(t, "kb_team_2", true, &kbMeta{
		Type:      api.KBTypeTeam,
		Slug:      "frontend",
		Name:      "Frontend Bubble",
		ScopeType: api.KBScopeTypeTeam,
		ScopeID:   "team_frontend",
		LastSync:  synced,
	})

	rows := s.kbWorkspaceStatus()
	require.Len(t, rows, 2)

	byID := map[string]WorkspaceSyncStatus{}
	for _, r := range rows {
		require.Equal(t, "kb", r.Type)
		byID[r.ID] = r
	}

	personal := byID["kb_personal_1"]
	require.True(t, personal.Exists)
	require.Equal(t, "my-notes", personal.Slug)
	require.Equal(t, string(api.KBTypePersonal), personal.KBType)
	require.Equal(t, synced, personal.LastSync.UTC())

	team := byID["kb_team_2"]
	require.Equal(t, "frontend", team.Slug)
	require.Equal(t, string(api.KBTypeTeam), team.KBType)
	require.Equal(t, "Frontend Bubble", team.Name)
	require.Equal(t, "team_frontend", team.TeamID)
}

// TestKBWorkspaceStatus_MissingMetaStillListed verifies a clone whose meta.json
// hasn't been written yet (initial-clone pending) still appears, with a zero
// LastSync rather than being dropped.
// Failure prevented: a freshly-cloned bubble silently vanishes from status
// during the window before the daemon writes its first meta.json.
func TestKBWorkspaceStatus_MissingMetaStillListed(t *testing.T) {
	kbTestEnv(t)
	s, _ := kbTestScheduler(t)

	writeBubbleOnDisk(t, "kb_pending_1", true, nil) // .git but no meta.json

	rows := s.kbWorkspaceStatus()
	require.Len(t, rows, 1)
	require.Equal(t, "kb_pending_1", rows[0].ID)
	require.True(t, rows[0].Exists)
	require.True(t, rows[0].LastSync.IsZero())
	require.Empty(t, rows[0].Slug)
}

// TestKBWorkspaceStatus_SkipsDotDirsAndNonClones verifies the scanner ignores
// the .trash/ sibling and reports a partial clone (no .git) as Exists=false.
// Failure prevented: GC's .trash/ holding area is mistaken for a real bubble,
// or a half-cloned dir is reported as a healthy checkout.
func TestKBWorkspaceStatus_SkipsDotDirsAndNonClones(t *testing.T) {
	kbTestEnv(t)
	s, _ := kbTestScheduler(t)

	// .trash/ must be skipped
	require.NoError(t, os.MkdirAll(filepath.Join(paths.KBDir(endpoint.Get(), ""), ".trash", "kb_old"), 0o755))
	// a dir with no .git is a partial clone — listed but Exists=false
	writeBubbleOnDisk(t, "kb_partial_1", false, &kbMeta{Type: api.KBTypeRepo, Slug: "half"})

	rows := s.kbWorkspaceStatus()
	require.Len(t, rows, 1)
	require.Equal(t, "kb_partial_1", rows[0].ID)
	require.False(t, rows[0].Exists)
}

// TestKBWorkspaceStatus_EmptyStoreReturnsNil verifies a daemon with no kb store
// yet (fresh install) returns no rows rather than erroring.
// Failure prevented: status crashes or logs noise on machines that never
// synced a bubble.
func TestKBWorkspaceStatus_EmptyStoreReturnsNil(t *testing.T) {
	kbTestEnv(t)
	s, _ := kbTestScheduler(t)

	require.Empty(t, s.kbWorkspaceStatus())
}

// Failure prevented: status called a bubble "synced by another daemon" while
// nothing synced it, and labeled every team's bubble "team".
func TestFormatKBGroup_NamesBubblesAndSaysWhenNotSyncing(t *testing.T) {
	row := func(name, teamID string, age time.Duration) string {
		return stripANSI(formatKBGroup(&StatusData{
			ProjectTeamID: "team_here",
			Workspaces: map[string][]WorkspaceSyncStatus{"kb": {{
				ID: "kb_1", Type: "kb", Slug: "team", Name: name, KBType: "team",
				TeamID: teamID, Exists: true, LastSync: time.Now().Add(-age),
			}}},
		}, false))
	}

	fresh := row("Our Bubble", "team_here", time.Minute)
	require.Contains(t, fresh, "Our Bubble (team)")
	require.NotContains(t, fresh, "sync")
	require.NotContains(t, row("Their Bubble", "team_other", time.Minute), "sync")
	require.Contains(t, row("Our Bubble", "team_here", 2*time.Hour), "not syncing")
	require.Contains(t, row("Their Bubble", "team_other", 2*time.Hour), "syncs from its own project")
	// a daemon from before names were recorded
	require.Contains(t, row("", "", time.Minute), "team (team)")

	longest := row(strings.Repeat("知識 Bubble ", 10), "team_other", 59*24*time.Hour)
	for line := range strings.Lines(longest) {
		require.LessOrEqual(t, ansi.StringWidth(strings.TrimRight(line, "\n")), 80)
	}

	require.Empty(t, formatKBGroup(&StatusData{}, false))
}

// Failure prevented: anyone who can rename a shared bubble writes to a teammate's
// clipboard or redraws their terminal through `ox daemon status`.
func TestFormatKBGroup_DropsTerminalControlsFromNames(t *testing.T) {
	out := formatKBGroup(&StatusData{Workspaces: map[string][]WorkspaceSyncStatus{"kb": {{
		ID: "kb_1", Name: "Our\x1b]52;c;cGF5bG9hZA==\x07\x1b[2J\r\nBub\u202eble", KBType: "te\x1b[2Jam",
		Exists: true, LastSync: time.Now(),
	}}}}, false)
	require.Contains(t, stripANSI(out), "OurBubble (team)")
	for _, unwanted := range []string{"\x1b]", "\x1b[2J", "\x07", "\r", "\u202e", "cGF5"} {
		require.NotContains(t, out, unwanted)
	}
}

// Failure prevented: JSON status says "ok" for a bubble the terminal calls stale.
func TestKBStatusString(t *testing.T) {
	bubble := func(teamID string, age time.Duration) WorkspaceSyncStatus {
		return WorkspaceSyncStatus{TeamID: teamID, Exists: true, LastSync: time.Now().Add(-age)}
	}
	status := &StatusData{ProjectTeamID: "team_here", Workspaces: map[string][]WorkspaceSyncStatus{"kb": {
		bubble("team_here", time.Minute), bubble("team_here", 2*time.Hour), bubble("team_other", 2*time.Hour), {},
	}}}
	var got []string
	for _, b := range BuildStatusJSON(status, "").Bubbles {
		got = append(got, b.Status)
	}
	require.Equal(t, []string{"ok", "stale", "stale", "not_cloned"}, got)
}

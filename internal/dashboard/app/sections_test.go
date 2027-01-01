package app

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/dashboard/domain"
	"github.com/sageox/ox/internal/dashboard/effects"
	"github.com/sageox/ox/internal/dashboard/state"
	"github.com/sageox/ox/internal/session"
)

// screenText strips styling and collapses space runs so assertions ignore column padding.
func screenText(s string) string {
	lines := strings.Split(ansi.Strip(s), "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	return strings.Join(lines, "\n")
}

func section(s Section, store *state.Store, width, height, cursor int) (string, int) {
	out, n := RenderSection(s, store, width, height, cursor)
	return screenText(out), n
}

// Failure prevented: session list shows the wrong recording state, duration, or title.
func TestSessionsSectionListsSessionsAndCoworkers(t *testing.T) {
	t.Parallel()
	empty, n := section(SectionSessions, &state.Store{}, 80, 24, 0)
	assert.Zero(t, n)
	assert.Contains(t, empty, "SESSIONS (0)")
	assert.Contains(t, empty, "No sessions recorded.")
	assert.NotContains(t, empty, "AI COWORKERS")

	at := time.Date(2025, 3, 4, 10, 5, 0, 0, time.UTC)
	got, n := section(SectionSessions, &state.Store{
		Sessions: []session.SessionInfo{
			{Recording: true, CreatedAt: at, ModTime: at.Add(102 * time.Second), Summary: "Summary wins", SessionName: "unused-name"},
			{CreatedAt: at, ModTime: at.Add(-time.Minute), SessionName: "name-fallback"},
			{CreatedAt: at, ModTime: at, Filename: "file-fallback.jsonl"},
			{CreatedAt: at, ModTime: at, Summary: strings.Repeat("y", 100)},
		},
		Instances: []daemon.InstanceInfo{{AgentID: "Ox4444", AgentType: "codex"}},
	}, 60, 30, -1)
	assert.Equal(t, 4, n)
	assert.Contains(t, got, "● 10:05 1:42 Summary wins")
	assert.NotContains(t, got, "unused-name")
	assert.Contains(t, got, "○ 10:05 0:00 name-fallback", "a backwards clock never shows a negative duration")
	assert.Contains(t, got, "file-fallback.jsonl")
	assert.Contains(t, got, strings.Repeat("y", 39)+"~")
	assert.NotContains(t, got, strings.Repeat("y", 40))
	assert.Contains(t, got, "AI COWORKERS (1)")
	assert.Contains(t, got, "● Ox4444 codex")
}

// Failure prevented: j/k moves the selection off screen or past the end of the list.
func TestSessionsSectionScrollsWithTheCursorKeys(t *testing.T) {
	t.Parallel()
	m := NewModel(nil, nil, nil)
	step := func(msg tea.Msg) {
		next, _ := m.Update(msg)
		m = next.(Model)
	}
	var sessions []session.SessionInfo
	for i := range 40 {
		sessions = append(sessions, session.SessionInfo{Summary: fmt.Sprintf("session-%02d", i)})
	}
	step(tea.WindowSizeMsg{Width: 80, Height: 16})
	step(effects.SessionsLoadedMsg{Gen: m.effectGen, Sessions: sessions})
	press := func(key string) { step(tea.KeyPressMsg(tea.Key{Text: key, Code: []rune(key)[0]})) }
	selected := func() []string {
		var rows []string
		for _, line := range strings.Split(m.View().Content, "\n") {
			plain := ansi.Strip(line)
			if strings.Contains(plain, "session-") && strings.Contains(line, "38;2;26;29;28") {
				rows = append(rows, strings.Fields(plain)[len(strings.Fields(plain))-1])
			}
		}
		return rows
	}

	press("4")
	require.Equal(t, []string{"session-00"}, selected())
	for range 60 {
		press("j")
	}
	assert.Equal(t, []string{"session-39"}, selected())
	assert.NotContains(t, ansi.Strip(m.View().Content), "session-00")
	press("k")
	assert.Equal(t, []string{"session-38"}, selected())
}

// Failure prevented: a failing workspace is reported as synced, or rows reorder between frames.
func TestSyncSectionReportsEachWorkspace(t *testing.T) {
	t.Parallel()
	for _, store := range []*state.Store{{}, {DaemonStatus: &daemon.StatusData{Running: true}}} {
		got, n := section(SectionSync, store, 80, 24, 0)
		assert.Zero(t, n)
		assert.Contains(t, got, "No workspaces syncing.")
	}

	store := &state.Store{DaemonStatus: &daemon.StatusData{Workspaces: map[string][]daemon.WorkspaceSyncStatus{
		"team-context": {
			{Type: "team-context", TeamName: "Team Blue", Syncing: true},
			{Type: "team-context", TeamName: "Team Red", LastErr: "auth rejected", LastSync: time.Now().Add(-3*time.Hour - time.Minute)},
		},
		"ledger":     {{Type: "ledger", LastSync: time.Now().Add(-5*time.Minute - time.Second)}},
		"zz-untyped": {{}},
	}}}
	got, n := section(SectionSync, store, 100, 24, -1)
	require.Equal(t, 4, n)
	lines := strings.Split(strings.TrimSpace(got), "\n")[1:]
	assert.Equal(t, []string{
		"● ledger synced last sync 5m ago",
		"◐ Team Blue syncing last sync never",
		"✕ Team Red error last sync 3h ago auth rejected",
		"● zz-untyped synced last sync never",
	}, lines)

	scrolled, n := section(SectionSync, store, 100, 4, 3)
	assert.Equal(t, 4, n, "list length counts rows that are scrolled out of view")
	assert.Contains(t, scrolled, "zz-untyped")
	assert.NotContains(t, scrolled, "ledger")
}

// Failure prevented: the code tab says ready when the index errored, is building, or is absent.
func TestCodeSectionReportsIndexState(t *testing.T) {
	t.Parallel()
	absent, _ := section(SectionCode, &state.Store{}, 80, 24, 0)
	assert.Contains(t, absent, "No code index available.")
	assert.NotContains(t, absent, "Symbols")

	tests := []struct {
		name  string
		stats daemon.CodeDBStats
		want  string
	}{
		{"ready", daemon.CodeDBStats{}, "Status ● ready"},
		{"building", daemon.CodeDBStats{IndexingNow: true}, "Status ◐ indexing..."},
		{"error beats building", daemon.CodeDBStats{IndexingNow: true, LastError: "disk full"}, "Status ✕ disk full"},
	}
	for _, tc := range tests {
		got, _ := section(SectionCode, &state.Store{CodeIndexStats: &tc.stats}, 80, 24, 0)
		assert.Contains(t, got, tc.want, tc.name)
		assert.Equal(t, 1, strings.Count(got, "Status"), tc.name)
		assert.NotContains(t, got, "Last Built", tc.name)
		assert.NotContains(t, got, "REPOSITORIES", tc.name)
	}

	got, _ := section(SectionCode, &state.Store{CodeIndexStats: &daemon.CodeDBStats{
		Symbols: 33, Commits: 11, Blobs: 22, Comments: 44, PRs: 55, Issues: 66,
		LastIndexed: time.Now().Add(-3*24*time.Hour - time.Hour),
		Repos:       []daemon.RepoStats{{Name: "ox", Commits: 7, Blobs: 8}},
	}}, 80, 24, 0)
	for _, want := range []string{"Symbols 33", "Commits 11", "Blobs 22", "Comments 44", "PRs 55", "Issues 66", "Last Built 3d ago", "REPOSITORIES", "ox 7 commits 8 blobs"} {
		assert.Contains(t, got, want)
	}
}

// Failure prevented: the feed is out of order, mislabels delivery, or breaks multibyte text.
func TestFeedSectionMergesSourcesNewestFirst(t *testing.T) {
	t.Parallel()
	empty, n := section(SectionFeed, &state.Store{}, 80, 24, 0)
	assert.Zero(t, n)
	assert.Contains(t, empty, "FEED (0)")
	assert.Contains(t, empty, "No activity yet.")
	assert.NotContains(t, empty, "coworkers")

	ago := func(d time.Duration) time.Time { return time.Now().Add(-d) }
	store := &state.Store{
		Murmurs: []domain.MurmurEntry{
			{AgentID: "a1", Topic: "blocked", Content: "older murmur", Timestamp: ago(2*time.Hour + time.Minute)},
			{AgentID: "a2", Topic: "custom-topic", Content: strings.Repeat("界", 100), Timestamp: ago(time.Second)},
		},
		Discussions: []domain.TeamDiscussion{{Title: "Planning notes", ModTime: ago(time.Hour + time.Minute)}},
		WhisperHistory: []domain.WhisperHistoryEntry{
			{AgentID: "Ox5555", Content: "unread hint", CreatedAt: ago(30*time.Minute + time.Second)},
			{AgentID: "Ox6666", Content: "read hint", Delivered: true, CreatedAt: ago(40*time.Minute + time.Second)},
		},
	}
	got, n := section(SectionFeed, store, 80, 24, -1)
	assert.Equal(t, 5, n)
	assert.Contains(t, got, "FEED (5) 1 coworkers", "only murmurs from the last 30 minutes count")
	lines := strings.Split(strings.TrimSpace(got), "\n")[1:]
	require.Len(t, lines, 5)
	assert.Equal(t, "● just now custom-topic "+strings.Repeat("界", 49)+"~", lines[0])
	assert.Equal(t, "○ 30m ago whisper Ox5555 unread hint", lines[1])
	assert.Equal(t, "● 40m ago whisper Ox6666 read hint", lines[2])
	assert.Equal(t, "◇ 1h ago discussion Planning notes", lines[3])
	assert.Equal(t, "● 2h ago blocked older murmur", lines[4])

	scrolled, n := section(SectionFeed, store, 80, 4, 4)
	assert.Equal(t, 5, n)
	assert.Contains(t, scrolled, "older murmur")
	assert.NotContains(t, scrolled, "unread hint")
}

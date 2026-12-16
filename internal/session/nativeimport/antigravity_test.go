package nativeimport

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sageox/ox/internal/session/antigravitypaths"
	"github.com/sageox/ox/internal/session/claudesource/claudesourcetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiscoverAndInspectAntigravity(t *testing.T) {
	appDir := t.TempDir()
	repo := "/Users/alice/src/ox"
	mainID := "7d6839f2-51fc-40e4-b601-2eeb61a65364"
	subID := "149482d2-91bd-46e1-871d-d38e8b321652"

	mainPath, err := antigravitypaths.TranscriptPath(appDir, mainID)
	require.NoError(t, err)
	subPath, err := antigravitypaths.TranscriptPath(appDir, subID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(mainPath), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(subPath), 0o755))

	transcript := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T16:15:14Z","content":"hello"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-08T16:15:15Z","content":"<session-context agent_id=\"OxCHT1\" url=\"https://sageox.ai/c/ses_01a25827-b67b-7bc7-955f-f2e23dcdc543\">"}` + "\n" +
		`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T16:15:20Z","model":"gemini-4-neon-xhigh","content":"done"}` + "\n"
	require.NoError(t, os.WriteFile(mainPath, []byte(transcript), 0o600))
	require.NoError(t, os.WriteFile(subPath, []byte(transcript), 0o600))

	db, err := sql.Open("sqlite", antigravitypaths.SummaryDBPath(appDir))
	require.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id text PRIMARY KEY,
			title text NOT NULL DEFAULT "",
			workspace_uris text NOT NULL,
			status text NOT NULL DEFAULT "",
			parent_conversation_id text NOT NULL DEFAULT "",
			nesting_depth integer NOT NULL DEFAULT 0,
			last_modified_time datetime NOT NULL
		);
		INSERT INTO conversation_summaries VALUES
			('7d6839f2-51fc-40e4-b601-2eeb61a65364', 'Main', '["file:///Users/alice/src/ox"]', 'CASCADE_RUN_STATUS_IDLE', '', 0, '2026-12-08 16:15:20+00:00'),
			('149482d2-91bd-46e1-871d-d38e8b321652', 'Sub', '["file:///Users/alice/src/ox"]', 'CASCADE_RUN_STATUS_IDLE', '7d6839f2-51fc-40e4-b601-2eeb61a65364', 1, '2026-12-08 16:15:20+00:00');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	disc, err := DiscoverAntigravity([]string{appDir})
	require.NoError(t, err)
	assert.Equal(t, []string{mainPath}, disc.Paths)
	assert.Equal(t, 1, disc.Subagents)

	s, err := InspectAntigravity(mainPath)
	require.NoError(t, err)
	assert.Equal(t, AgentAntigravity, s.Agent)
	assert.Equal(t, mainID, s.NativeID)
	assert.Equal(t, []string{repo}, s.CWDs)
	assert.Equal(t, 1, s.Prompts)
	assert.Equal(t, 1, s.Replies)
	assert.True(t, s.HasConversation())
	assert.False(t, s.InFlight)
	assert.False(t, s.Internal)
	require.Len(t, s.Markers, 1)
	assert.Equal(t, "OxCHT1", s.Markers[0].AgentID)
	assert.Equal(t, "ses_01a25827-b67b-7bc7-955f-f2e23dcdc543", s.Markers[0].SessionID())
}

func TestInspectAntigravity_ErrorsOnCorruptSummaryDB(t *testing.T) {
	appDir := t.TempDir()
	convID := "7d6839f2-51fc-40e4-b601-2eeb61a65364"
	tPath, err := antigravitypaths.TranscriptPath(appDir, convID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(tPath), 0o755))
	require.NoError(t, os.WriteFile(tPath, []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T16:15:14Z","content":"hello"}`+"\n"), 0o600))

	// Corrupt SQLite database must return an error so import reports Unreadable, not OtherFolders.
	require.NoError(t, os.WriteFile(antigravitypaths.SummaryDBPath(appDir), []byte("not a sqlite database"), 0o600))
	_, err = InspectAntigravity(tPath)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "summary")
}

func TestInspectAntigravity_RejectsInvalidWorkspaceURI(t *testing.T) {
	appDir := t.TempDir()
	convID := "7d6839f2-51fc-40e4-b601-2eeb61a65364"
	tPath, err := antigravitypaths.TranscriptPath(appDir, convID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(tPath), 0o755))
	require.NoError(t, os.WriteFile(tPath, []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T16:15:14Z","content":"hello"}`+"\n"), 0o600))

	db, err := sql.Open("sqlite", antigravitypaths.SummaryDBPath(appDir))
	require.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id text PRIMARY KEY,
			title text NOT NULL DEFAULT "",
			workspace_uris text NOT NULL,
			status text NOT NULL DEFAULT "",
			parent_conversation_id text NOT NULL DEFAULT "",
			nesting_depth integer NOT NULL DEFAULT 0,
			last_modified_time datetime NOT NULL
		);
		INSERT INTO conversation_summaries VALUES
			('7d6839f2-51fc-40e4-b601-2eeb61a65364', 'Mixed', '["file:///Users/alice/src/ox","file://remote-host/secret"]', 'CASCADE_RUN_STATUS_IDLE', '', 0, '2026-12-08 16:15:20+00:00');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, err = InspectAntigravity(tPath)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "workspace")
}

func TestScopeClassifyStrict_RejectsClaudeSharedNotesFolder(t *testing.T) {
	repo := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = repo
	require.NoError(t, cmd.Run())

	notesDir := claudesourcetest.SharedNotesFolder(t)

	scope, err := NewScope(repo)
	require.NoError(t, err)

	// Claude sessions treat Claude Desktop's shared notes folder as neutral,
	// whereas Antigravity requires every listed workspace to belong to this repo.
	assert.Equal(t, ThisRepo, scope.Classify([]string{repo, notesDir}))
	assert.Equal(t, MixedRepos, scope.ClassifyStrict([]string{repo, notesDir}))
	assert.Equal(t, ThisRepo, scope.ClassifyStrict([]string{repo}))

	// Vanished subdirectory inside a surviving nested checkout must NOT fall
	// back to the enclosing checkout's prefix, while a vanished subdirectory of
	// this repo itself stays eligible.
	nestedRepo := filepath.Join(repo, "vendor", "nested")
	require.NoError(t, os.MkdirAll(nestedRepo, 0o755))
	nestedInit := exec.Command("git", "init", "-q")
	nestedInit.Dir = nestedRepo
	require.NoError(t, nestedInit.Run())
	assert.Equal(t, OtherRepo, scope.ClassifyStrict([]string{filepath.Join(nestedRepo, "deleted-pkg")}))
	assert.Equal(t, ThisRepo, scope.ClassifyStrict([]string{filepath.Join(repo, "deleted-pkg")}))

	// A deleted registered linked worktree that lived inside an unrelated
	// checkout must remain eligible for its own repository (the surviving
	// ancestor sits above the missing worktree root).
	commitCmd := exec.Command("git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init", "-q")
	commitCmd.Dir = repo
	require.NoError(t, commitCmd.Run())
	otherCheckout := t.TempDir()
	otherInit := exec.Command("git", "init", "-q")
	otherInit.Dir = otherCheckout
	require.NoError(t, otherInit.Run())
	wtPath := filepath.Join(otherCheckout, "linked-wt")
	wtAdd := exec.Command("git", "worktree", "add", "-q", "-b", "wt-branch", wtPath)
	wtAdd.Dir = repo
	require.NoError(t, wtAdd.Run())
	require.NoError(t, os.RemoveAll(wtPath))
	scopeWithDeletedWT, err := NewScope(repo)
	require.NoError(t, err)
	assert.Equal(t, ThisRepo, scopeWithDeletedWT.ClassifyStrict([]string{filepath.Join(wtPath, "sub")}))

	// Unreadable nested checkout (.git inspection returns EACCES) must fail
	// closed instead of climbing to the enclosing repo's .git.
	t.Run("unreadable nested checkout fails closed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod 000 does not deny directory search on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 000")
		}
		locked := filepath.Join(repo, "vendor", "locked")
		require.NoError(t, os.MkdirAll(filepath.Join(locked, ".git"), 0o755))
		require.NoError(t, os.Chmod(locked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		_, statErr := os.Stat(filepath.Join(locked, ".git"))
		if !errors.Is(statErr, fs.ErrPermission) {
			t.Skipf("chmod 000 did not deny .git inspection in this environment: %v", statErr)
		}
		assert.Equal(t, OtherRepo, scope.ClassifyStrict([]string{locked}))
	})
}

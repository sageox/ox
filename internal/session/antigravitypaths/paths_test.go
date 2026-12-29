package antigravitypaths

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateConversationID(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		wantErr bool
	}{
		{"valid lowercase uuid", "7d6839f2-51fc-40e4-b601-2eeb61a65364", false},
		{"uppercase rejected", "7D6839F2-51FC-40E4-B601-2EEB61A65364", true},
		{"traversal rejected", "../etc/passwd", true},
		{"empty rejected", "", true},
		{"short hex rejected", "7d6839f2", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateConversationID(tt.id)
			if tt.wantErr {
				assert.ErrorIs(t, err, ErrInvalidConversationID)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestAppDataDirs_EnvOverrideAndDefaults(t *testing.T) {
	home := t.TempDir()
	custom := filepath.Join(t.TempDir(), "custom-agy")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", custom)

	dirs := AppDataDirs(home)
	require.Equal(t, []string{custom}, dirs)

	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")
	dirs = AppDataDirs(home)
	require.Equal(t, []string{
		filepath.Join(home, ".gemini", "antigravity-cli"),
		filepath.Join(home, ".gemini", "antigravity"),
		filepath.Join(home, ".gemini", "antigravity-ide"),
	}, dirs)
}

// TestCLISettingsPath_EnvOverrideAndDefault prevents ox from writing agy's
// status line into a settings file agy never reads, or escaping a test's
// isolated store into the real ~/.gemini.
func TestCLISettingsPath_EnvOverrideAndDefault(t *testing.T) {
	home := t.TempDir()
	custom := filepath.Join(t.TempDir(), "custom-agy")

	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", custom)
	require.Equal(t, filepath.Join(custom, "settings.json"), CLISettingsPath(home))
	require.Equal(t, custom, CLIAppDataDir(home))

	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "~/agy-store")
	require.Equal(t, filepath.Join(home, "agy-store", "settings.json"), CLISettingsPath(home))

	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "relative/dir")
	require.Equal(t, filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), CLISettingsPath(home),
		"a relative override is ignored, as in AppDataDirs")

	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")
	require.Equal(t, filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), CLISettingsPath(home))
	require.Equal(t, "", CLISettingsPath(""))
}

func TestTranscriptPathRoundTrip(t *testing.T) {
	appDir := "/Users/someone/.gemini/antigravity-cli"
	convID := "7d6839f2-51fc-40e4-b601-2eeb61a65364"

	path, err := TranscriptPath(appDir, convID)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(appDir, "brain", convID, ".system_generated", "logs", "transcript.jsonl"), path)

	gotID, ok := ConversationIDFromTranscriptPath(path)
	assert.True(t, ok)
	assert.Equal(t, convID, gotID)

	gotAppDir, ok := AppDataDirFromTranscriptPath(path)
	assert.True(t, ok)
	assert.Equal(t, appDir, gotAppDir)

	_, ok = ConversationIDFromTranscriptPath("/tmp/not-a-transcript.jsonl")
	assert.False(t, ok)
}

func TestValidateTranscriptNoSymlink(t *testing.T) {
	appDir := t.TempDir()
	convID := "7d6839f2-51fc-40e4-b601-2eeb61a65364"
	logsDir := filepath.Join(appDir, "brain", convID, ".system_generated", "logs")
	require.NoError(t, os.MkdirAll(logsDir, 0o755))

	transcript := filepath.Join(logsDir, "transcript.jsonl")
	// Pending (missing leaf) is permitted.
	assert.NoError(t, ValidateTranscriptNoSymlink(appDir, transcript))

	// Regular file is permitted.
	require.NoError(t, os.WriteFile(transcript, []byte("{}\n"), 0o600))
	assert.NoError(t, ValidateTranscriptNoSymlink(appDir, transcript))

	// Symlink leaf is rejected.
	secret := filepath.Join(t.TempDir(), "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("top-secret"), 0o600))
	require.NoError(t, os.Remove(transcript))
	require.NoError(t, os.Symlink(secret, transcript))
	assert.ErrorIs(t, ValidateTranscriptNoSymlink(appDir, transcript), ErrInvalidSource)

	// Path outside brain is rejected.
	assert.ErrorIs(t, ValidateTranscriptNoSymlink(appDir, secret), ErrInvalidSource)

	// Symlinked brain/ directory itself is rejected.
	altAppDir := t.TempDir()
	realOutside := t.TempDir()
	require.NoError(t, os.Symlink(realOutside, filepath.Join(altAppDir, "brain")))
	escaped := filepath.Join(altAppDir, "brain", convID, ".system_generated", "logs", "transcript.jsonl")
	assert.ErrorIs(t, ValidateTranscriptNoSymlink(altAppDir, escaped), ErrInvalidSource)
}

func TestDecodeWorkspaceURI(t *testing.T) {
	tests := []struct {
		raw    string
		want   string
		wantOK bool
	}{
		{"file:///Users/alice/src/ox", "/Users/alice/src/ox", true},
		{"file:///Users/alice/my%20project", "/Users/alice/my project", true},
		{"file://localhost/Users/alice/src/ox", "/Users/alice/src/ox", true},
		{"file://remote-host/Users/alice/src/ox", "", false},
		{"file:///work/link/%2e%2e/city", "", false},
		{"/work/link/../city", "", false},
		{"/Users/alice/src/ox", "/Users/alice/src/ox", true},
		{"relative/path", "", false},
		{"https://example.com/repo", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		got, ok := decodeWorkspaceURI(tt.raw)
		assert.Equal(t, tt.wantOK, ok, tt.raw)
		assert.Equal(t, tt.want, got, tt.raw)
	}
}

func TestWorkspacesMatchRepo(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	sub := filepath.Join(repo, "sub")
	other := filepath.Join(base, "other")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	require.NoError(t, os.MkdirAll(other, 0o755))

	assert.True(t, WorkspacesMatchRepo([]string{repo}, repo))
	assert.True(t, WorkspacesMatchRepo([]string{sub}, repo))
	assert.True(t, WorkspacesMatchRepo([]string{repo, sub}, repo))

	// Cross-repo or parent directory must fail closed.
	assert.False(t, WorkspacesMatchRepo([]string{base}, repo))
	assert.False(t, WorkspacesMatchRepo([]string{other}, repo))
	assert.False(t, WorkspacesMatchRepo([]string{repo, other}, repo))
	assert.False(t, WorkspacesMatchRepo(nil, repo))
	assert.False(t, WorkspacesMatchRepo([]string{repo}, ""))

	// Nested Git repository or submodule under repo MUST fail closed.
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	nestedRepo := filepath.Join(repo, "vendor", "private-clone")
	require.NoError(t, os.MkdirAll(filepath.Join(nestedRepo, ".git"), 0o755))
	nestedSub := filepath.Join(nestedRepo, "pkg")
	require.NoError(t, os.MkdirAll(nestedSub, 0o755))

	assert.True(t, WorkspacesMatchRepo([]string{repo, sub}, repo))
	assert.False(t, WorkspacesMatchRepo([]string{nestedRepo}, repo))
	assert.False(t, WorkspacesMatchRepo([]string{nestedSub}, repo))
	assert.False(t, WorkspacesMatchRepo([]string{repo, nestedRepo}, repo))

	// Submodule using a .git gitdir pointer file must also fail closed.
	submodGitDir := filepath.Join(repo, ".git", "modules", "submod")
	require.NoError(t, os.MkdirAll(submodGitDir, 0o755))
	submodDir := filepath.Join(repo, "submod")
	require.NoError(t, os.MkdirAll(submodDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(submodDir, ".git"), []byte("gitdir: "+submodGitDir+"\n"), 0o600))
	assert.False(t, WorkspacesMatchRepo([]string{repo, submodDir}, repo))

	// If a nested directory loses search permission (EACCES), ownership checks
	// must fail closed rather than climbing past it to the enclosing repo's .git.
	t.Run("unreadable nested directory fails closed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod 000 does not deny directory search on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 000")
		}
		lockedNested := filepath.Join(repo, "locked-nested")
		require.NoError(t, os.MkdirAll(filepath.Join(lockedNested, ".git"), 0o755))
		require.NoError(t, os.Chmod(lockedNested, 0o000))
		t.Cleanup(func() { _ = os.Chmod(lockedNested, 0o755) })
		_, statErr := os.Stat(filepath.Join(lockedNested, ".git"))
		if !errors.Is(statErr, fs.ErrPermission) {
			t.Skipf("chmod 000 did not deny .git inspection in this environment: %v", statErr)
		}
		assert.False(t, WorkspacesMatchRepo([]string{lockedNested}, repo))
		assert.True(t, HasGitBoundary(lockedNested), "uninspectable directory must fail closed as a boundary")
	})

	// A dangling .git symlink in a nested directory must still be treated as a
	// Git boundary (Lstat sees the entry) and fail ownership checks closed.
	t.Run("dangling .git symlink fails closed", func(t *testing.T) {
		danglingGitDir := filepath.Join(repo, "dangling-nested")
		require.NoError(t, os.MkdirAll(danglingGitDir, 0o755))
		if err := os.Symlink(filepath.Join(t.TempDir(), "missing-gitdir"), filepath.Join(danglingGitDir, ".git")); err != nil {
			if errors.Is(err, fs.ErrPermission) || errors.Is(err, errors.ErrUnsupported) || runtime.GOOS == "windows" {
				t.Skipf("symlinks unavailable in this environment: %v", err)
			}
			require.NoError(t, err)
		}
		assert.True(t, HasGitBoundary(danglingGitDir))
		assert.False(t, WorkspacesMatchRepo([]string{danglingGitDir}, repo))
	})
}

func TestParseWorkspaceURIs_RejectsAnyInvalidEntry(t *testing.T) {
	paths, invalid := parseWorkspaceURIs(`["file:///Users/alice/src/ox","file://remote-host/secret"]`)
	assert.True(t, invalid, "mixed valid + invalid URI list must be rejected wholesale")
	assert.Nil(t, paths)

	paths, invalid = parseWorkspaceURIs(`not-json`)
	assert.True(t, invalid)
	assert.Nil(t, paths)

	paths, invalid = parseWorkspaceURIs(`["file:///Users/alice/src/ox"]`)
	assert.False(t, invalid)
	assert.Equal(t, []string{"/Users/alice/src/ox"}, paths)
}

func TestLookupAndListSummaries(t *testing.T) {
	appDir := t.TempDir()
	dbPath := SummaryDBPath(appDir)

	// Missing DB returns not found without error.
	s, found, err := LookupSummary(appDir, "7d6839f2-51fc-40e4-b601-2eeb61a65364")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Nil(t, s)

	list, err := ListSummaries(appDir)
	require.NoError(t, err)
	assert.Empty(t, list)

	db, err := sql.Open("sqlite", dbPath)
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
		)
	`)
	require.NoError(t, err)

	_, err = db.Exec(`
		INSERT INTO conversation_summaries
		(conversation_id, title, workspace_uris, status, parent_conversation_id, nesting_depth, last_modified_time)
		VALUES
		('7d6839f2-51fc-40e4-b601-2eeb61a65364', 'Main Chat', '["file:///Users/alice/src/ox"]', 'CASCADE_RUN_STATUS_IDLE', '', 0, '2026-12-09 00:16:25.279428+00:00'),
		('149482d2-91bd-46e1-871d-d38e8b321652', 'Child Subagent', '["file:///Users/alice/src/ox"]', 'CASCADE_RUN_STATUS_IDLE', '7d6839f2-51fc-40e4-b601-2eeb61a65364', 1, '0001-01-01 00:00:00+00:00')
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	got, found, err := LookupSummary(appDir, "7d6839f2-51fc-40e4-b601-2eeb61a65364")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "Main Chat", got.Title)
	assert.Equal(t, []string{"/Users/alice/src/ox"}, got.WorkspacePaths)
	assert.Equal(t, "CASCADE_RUN_STATUS_IDLE", got.Status)
	assert.False(t, got.IsSubagent())
	assert.Equal(t, time.Date(2026, 12, 9, 0, 16, 25, 279428000, time.UTC), got.LastModified)

	child, found, err := LookupSummary(appDir, "149482d2-91bd-46e1-871d-d38e8b321652")
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, child.IsSubagent())
	assert.True(t, child.LastModified.IsZero(), "0001-01-01 placeholder must parse as zero time")

	all, err := ListSummaries(appDir)
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, "7d6839f2-51fc-40e4-b601-2eeb61a65364", all[0].ConversationID)

	// Corrupt row type (non-integer nesting_depth) must return a scan error, not silently omit rows.
	badAppDir := t.TempDir()
	badDB, err := sql.Open("sqlite", SummaryDBPath(badAppDir))
	require.NoError(t, err)
	_, err = badDB.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id text PRIMARY KEY,
			title text NOT NULL DEFAULT "",
			workspace_uris text NOT NULL,
			status text NOT NULL DEFAULT "",
			parent_conversation_id text NOT NULL DEFAULT "",
			nesting_depth text NOT NULL DEFAULT "",
			last_modified_time datetime NOT NULL
		);
		INSERT INTO conversation_summaries VALUES
			('7d6839f2-51fc-40e4-b601-2eeb61a65364', 'Bad', '["file:///Users/alice/src/ox"]', '', '', 'not-an-int', '2026-12-09 00:16:25+00:00');
	`)
	require.NoError(t, err)
	require.NoError(t, badDB.Close())

	_, err = ListSummaries(badAppDir)
	require.Error(t, err)
}

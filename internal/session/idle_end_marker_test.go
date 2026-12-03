package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/paths"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIdleEnded_TrustsOnlyOxOwnedMarkers(t *testing.T) {
	projectRoot, sessionsBase := setupRecordingTestWithSessionsBase(t, t.TempDir())

	require.NoError(t, MarkIdleEnded(projectRoot, "OxIdle1", IdleEnd{SessionID: "ses_idle"}))
	assert.FileExists(t, filepath.Join(sessionsBase, idleEndedMarker+".OxIdle1"))
	end, ok := IdleEnded(projectRoot, "OxIdle1")
	assert.True(t, ok)
	assert.Equal(t, "ses_idle", end.SessionID)
	ClearIdleEnded(projectRoot, "OxIdle1")
	_, ok = IdleEnded(projectRoot, "OxIdle1")
	assert.False(t, ok)

	legacy := filepath.Join(projectRoot, "sessions")
	require.NoError(t, os.MkdirAll(legacy, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, idleEndedMarker+".OxIdle2"), []byte(`{"session_id":"ses_planted"}`), 0o600))
	_, ok = IdleEnded(projectRoot, "OxIdle2")
	assert.False(t, ok, "a marker committed to the repo never restarts capture")

	for _, id := range []string{"", ".", "..", "../../escape", "a/b"} {
		assert.Error(t, MarkIdleEnded(projectRoot, id, IdleEnd{}), id)
		_, ok := IdleEnded(projectRoot, id)
		assert.False(t, ok, id)
	}
	assert.NoFileExists(t, filepath.Join(filepath.Dir(filepath.Dir(sessionsBase)), "escape"))
}

// An ended recording that saved nothing keeps its marker, so later turns are
// recorded, but the continuation links to no session.
func TestIdleEnded_NothingSavedLinksToNothing(t *testing.T) {
	projectRoot, _ := setupRecordingTestWithSessionsBase(t, t.TempDir())

	require.NoError(t, MarkIdleEnded(projectRoot, "OxIdle3", IdleEnd{SessionID: "ses_empty", NothingSaved: true}))
	end, ok := IdleEnded(projectRoot, "OxIdle3")
	require.True(t, ok)
	assert.Equal(t, "ses_empty", end.SessionID)
	assert.Empty(t, end.ContinuesFrom())
	assert.Equal(t, "ses_saved", IdleEnd{SessionID: "ses_saved"}.ContinuesFrom())
}

// A marker path a Ledger contributor turned into a link never redirects the
// write to the link's target, and a linked marker is never read.
func TestIdleEnded_NeverFollowsAPlantedLink(t *testing.T) {
	projectRoot, sessionsBase := setupRecordingTestWithSessionsBase(t, t.TempDir())
	require.NoError(t, os.MkdirAll(sessionsBase, 0o755))
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o600))
	marker := filepath.Join(sessionsBase, idleEndedMarker+".OxLink1")
	require.NoError(t, os.Symlink(victim, marker))

	assert.Error(t, MarkIdleEnded(projectRoot, "OxLink1", IdleEnd{SessionID: "ses_idle"}))
	data, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(data))

	require.NoError(t, os.WriteFile(victim, []byte(`{"session_id":"ses_forged"}`), 0o600))
	_, ok := IdleEnded(projectRoot, "OxLink1")
	assert.False(t, ok)
}

// A Ledger contributor can put files in the Ledger checkout's session cache,
// so a marker there never names the session a continuation links to; ox
// writes its own markers only to this machine's cache.
func TestIdleEnded_NeverTrustsTheLedgerCache(t *testing.T) {
	projectRoot, sessionsBase := setupRecordingTestWithSessionsBase(t, t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	cfg := `{"config_version":"2","repo_id":"test-repo-id","endpoint":"https://test.sageox.ai"}`
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, ".sageox", "config.json"), []byte(cfg), 0o644))
	ledgerBase := resolveSessionsWritePath(projectRoot)
	require.NotEmpty(t, ledgerBase)
	require.NotEqual(t, sessionsBase, ledgerBase, "the test needs a Ledger session cache")

	require.NoError(t, os.MkdirAll(ledgerBase, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ledgerBase, idleEndedMarker+".OxLedger1"), []byte(`{"session_id":"ses_forged"}`), 0o600))
	_, ok := IdleEnded(projectRoot, "OxLedger1")
	assert.False(t, ok, "a marker in the Ledger cache never restarts capture")

	require.NoError(t, MarkIdleEnded(projectRoot, "OxLedger2", IdleEnd{SessionID: "ses_idle"}))
	assert.FileExists(t, filepath.Join(sessionsBase, idleEndedMarker+".OxLedger2"))
	assert.NoFileExists(t, filepath.Join(ledgerBase, idleEndedMarker+".OxLedger2"))
	end, ok := IdleEnded(projectRoot, "OxLedger2")
	require.True(t, ok)
	assert.Equal(t, "ses_idle", end.SessionID)
}

// Failure prevented: a daemon with its own XDG_CACHE_HOME ends an idle
// recording, and the next prompt's hook, resolving the default cache, never
// finds the marker, so later turns go unrecorded.
func TestIdleEnded_FoundAcrossCacheRoots(t *testing.T) {
	projectRoot, sessionsBase := setupRecordingTestWithSessionsBase(t, t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	repoID := getRepoIDFromProject(projectRoot)
	defaultDir := filepath.Join(paths.DefaultSessionCacheDir(repoID), "sessions")
	require.NotEqual(t, canonicalPath(sessionsBase), canonicalPath(defaultDir), "the test needs a custom cache root")
	t.Cleanup(func() { _ = os.RemoveAll(paths.DefaultSessionCacheDir(repoID)) })

	require.NoError(t, MarkIdleEnded(projectRoot, "OxRoots1", IdleEnd{SessionID: "ses_idle"}))
	assert.FileExists(t, filepath.Join(sessionsBase, idleEndedMarker+".OxRoots1"))
	assert.FileExists(t, filepath.Join(defaultDir, idleEndedMarker+".OxRoots1"))

	t.Setenv("XDG_CACHE_HOME", t.TempDir()) // the hook resolves another cache root
	end, ok := IdleEnded(projectRoot, "OxRoots1")
	require.True(t, ok, "the hook finds the marker in the default cache")
	assert.Equal(t, "ses_idle", end.SessionID)

	ClearIdleEnded(projectRoot, "OxRoots1")
	assert.NoFileExists(t, filepath.Join(defaultDir, idleEndedMarker+".OxRoots1"))
}

// Failure prevented: the default-cache copy failed to update and still named
// a predecessor the primary copy no longer linked to; a hook on the default
// cache would read the stale copy.
func TestMarkIdleEnded_EveryCopyMustHold(t *testing.T) {
	projectRoot, _ := setupRecordingTestWithSessionsBase(t, t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	repoID := getRepoIDFromProject(projectRoot)
	t.Cleanup(func() { _ = os.RemoveAll(paths.DefaultSessionCacheDir(repoID)) })
	blocked := filepath.Join(paths.DefaultSessionCacheDir(repoID), "sessions", idleEndedMarker+".OxCopies1")
	require.NoError(t, os.MkdirAll(filepath.Join(blocked, "x"), 0o700))
	assert.Error(t, MarkIdleEnded(projectRoot, "OxCopies1", IdleEnd{SessionID: "ses_idle"}))
}

// Failure prevented: a default cache this process cannot write holds no copy
// to go stale, yet it failed the marker and so blocked every idle save.
func TestMarkIdleEnded_UnwritableDefaultCacheHoldsNoCopy(t *testing.T) {
	projectRoot, sessionsBase := setupRecordingTestWithSessionsBase(t, t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	repoID := getRepoIDFromProject(projectRoot)
	base := paths.DefaultSessionCacheDir(repoID)
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	require.NoError(t, os.MkdirAll(filepath.Dir(base), 0o700))
	require.NoError(t, os.WriteFile(base, nil, 0o600))
	require.NoError(t, MarkIdleEnded(projectRoot, "OxCopies2", IdleEnd{SessionID: "ses_idle"}))
	assert.FileExists(t, filepath.Join(sessionsBase, idleEndedMarker+".OxCopies2"))
}

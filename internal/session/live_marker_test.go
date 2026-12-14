package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/paths"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a recording started under a custom XDG_CACHE_HOME left
// its live note only there; the next prompt's hook, resolving the default
// cache, never found it, so a silent stop went unannounced (sageox/ox#1066).
func TestRecordingLive_FoundAcrossCacheRoots(t *testing.T) {
	projectRoot, sessionsBase := setupRecordingTestWithSessionsBase(t, t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	repoID := getRepoIDFromProject(projectRoot)
	defaultDir := filepath.Join(paths.DefaultSessionCacheDir(repoID), "sessions")
	require.NotEqual(t, canonicalPath(sessionsBase), canonicalPath(defaultDir), "the test needs a custom cache root")
	t.Cleanup(func() { _ = os.RemoveAll(paths.DefaultSessionCacheDir(repoID)) })

	require.NoError(t, MarkRecordingLive(projectRoot, "OxLive1", "ses_live"))
	assert.FileExists(t, filepath.Join(sessionsBase, liveMarker+".OxLive1"))
	assert.FileExists(t, filepath.Join(defaultDir, liveMarker+".OxLive1"))

	t.Setenv("XDG_CACHE_HOME", t.TempDir()) // the hook resolves another cache root
	id, ok := RecordingLive(projectRoot, "OxLive1")
	require.True(t, ok, "the hook finds the note in the default cache")
	assert.Equal(t, "ses_live", id)

	ClearRecordingLive(projectRoot, "OxLive1")
	_, ok = RecordingLive(projectRoot, "OxLive1")
	assert.False(t, ok, "a clear from either root removes every copy it can read")
}

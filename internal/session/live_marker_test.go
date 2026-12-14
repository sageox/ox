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

// Failure prevented: discarding an older recording by name found its note in
// a custom cache and then removed every copy, the default cache's note for the
// newer recording included, so that recording's silent stop went unannounced.
func TestClearRecordingLiveFor_KeepsANewerRecordingsNoteInAnotherCache(t *testing.T) {
	projectRoot, sessionsBase := setupRecordingTestWithSessionsBase(t, t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	repoID := getRepoIDFromProject(projectRoot)
	defaultDir := filepath.Join(paths.DefaultSessionCacheDir(repoID), "sessions")
	require.NotEqual(t, canonicalPath(sessionsBase), canonicalPath(defaultDir), "the test needs a custom cache root")
	t.Cleanup(func() { _ = os.RemoveAll(paths.DefaultSessionCacheDir(repoID)) })
	const agentID = "OxLive2"
	require.NoError(t, MarkRecordingLive(projectRoot, agentID, "ses_old"))
	// the newer recording started under the default cache only
	require.NoError(t, os.WriteFile(filepath.Join(defaultDir, liveMarker+"."+agentID), []byte("ses_new"), 0o600))

	ClearRecordingLiveFor(projectRoot, agentID, "ses_old")

	assert.NoFileExists(t, filepath.Join(sessionsBase, liveMarker+"."+agentID), "the discarded recording's note is removed")
	data, err := os.ReadFile(filepath.Join(defaultDir, liveMarker+"."+agentID))
	require.NoError(t, err, "the newer recording's note must survive")
	assert.Equal(t, "ses_new", string(data))
}

// Failure prevented: a call without a project, agent or session ID wrote a
// note no hook can match, or cleared the note of a recording that is still
// live, so its later silent stop went unannounced.
func TestRecordingLive_IncompleteInputsNeverWriteOrClear(t *testing.T) {
	projectRoot, _ := setupRecordingTestWithSessionsBase(t, t.TempDir())
	const agentID = "OxLive3"
	require.NoError(t, MarkRecordingLive(projectRoot, agentID, "ses_live"))

	assert.Error(t, MarkRecordingLive("", agentID, "ses_other"))
	assert.Error(t, MarkRecordingLive(projectRoot, agentID, ""))
	_, ok := RecordingLive("", agentID)
	assert.False(t, ok, "a note was read without a project")
	ClearRecordingLive("", agentID)
	ClearRecordingLiveFor(projectRoot, agentID, "")
	ClearRecordingLiveFor("", agentID, "ses_live")

	id, ok := RecordingLive(projectRoot, agentID)
	require.True(t, ok, "an incomplete clear removed the live note")
	assert.Equal(t, "ses_live", id)
}

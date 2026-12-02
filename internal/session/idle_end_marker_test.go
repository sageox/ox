package session

import (
	"os"
	"path/filepath"
	"testing"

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

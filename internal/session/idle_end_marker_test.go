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

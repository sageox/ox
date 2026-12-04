package agentwork

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a hook already told the agent why the recording is held
// back; the watcher then finds a different reason and stores it still marked
// as told, so the agent never hears the new one.
func TestRejectWatcherSource_ANewReasonIsToldAgain(t *testing.T) {
	dir := t.TempDir()
	first := fmt.Errorf("%w: first reason", claudesource.ErrUntrustedSource)
	data, err := json.Marshal(session.RecordingState{
		AgentID: "OxWatch", SessionID: "ses_w", SessionPath: dir, SourceRejected: true,
		SourceRejectedReason: first.Error(), SourceRejectedNoticed: true,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, recordingMarker), data, 0o600))
	m := newTestWatcherManager(t)
	aw := &activeWatcher{cachePath: dir, sessionName: "watch"}

	// the same reason again changes nothing
	m.rejectWatcherSource(aw, first)
	state, err := session.ReadRecordingStateFile(dir)
	require.NoError(t, err)
	assert.True(t, state.SourceRejectedNoticed, "negative control: an unchanged reason stays told")

	m.rejectWatcherSource(aw, fmt.Errorf("%w: a different reason", claudesource.ErrUntrustedSource))
	state, err = session.ReadRecordingStateFile(dir)
	require.NoError(t, err)
	assert.Contains(t, state.SourceRejectedReason, "a different reason")
	assert.False(t, state.SourceRejectedNoticed, "a new reason is announced")
}

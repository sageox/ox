package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a session that stays on this machine lists as plain
// "recording" or "local only", with no word on why (sageox/ox#2083, #2084).
// The listing carries the reason for each way a session is left local, and
// says nothing for a session that is not.
func TestStore_ListSessions_SaysWhyASessionStaysLocal(t *testing.T) {
	store, err := NewStore(t.TempDir())
	require.NoError(t, err)
	mk := func(name string, state *RecordingState) string {
		dir := filepath.Join(store.basePath, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "raw.jsonl"), []byte(`{"type":"header"}`+"\n"), 0o644))
		if state != nil {
			data, err := json.Marshal(state)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, recordingFile), data, 0o644))
		}
		return dir
	}
	started := time.Now().Add(-time.Hour)
	const (
		rejected    = "2026-01-05T10-00-user-OxRejec"
		rejectedOld = "2026-01-05T10-01-user-OxOldRj"
		heldManual  = "2026-01-05T10-02-user-OxHeldM"
		healthy     = "2026-01-05T10-03-user-OxFine1"
	)
	mk(rejected, &RecordingState{AgentID: "OxRejec", StartedAt: started, SourceRejected: true,
		SourceRejectedReason: `claude source has untrusted ownership: cwd outside repo: "/repo/.runtime/site/.sites-checkout"`})
	// a quarantine written before the reason was kept still says it is held back
	mk(rejectedOld, &RecordingState{AgentID: "OxOldRj", StartedAt: started, SourceRejected: true})
	heldDir := mk(heldManual, nil)
	require.NoError(t, WriteHoldMarker(heldDir, HoldManualPublishing, "test"))
	mk(healthy, &RecordingState{AgentID: "OxFine1", StartedAt: started})

	sessions, err := store.ListAllSessions()
	require.NoError(t, err)
	byName := map[string]SessionInfo{}
	for _, s := range sessions {
		byName[s.SessionName] = s
	}

	assert.Contains(t, byName[rejected].LocalReason, `cwd outside repo: "/repo/.runtime/site/.sites-checkout"`)
	assert.NotContains(t, byName[rejected].LocalReason, "untrusted ownership:", "the internal error prefix is not part of the reason")
	assert.Contains(t, byName[rejectedOld].LocalReason, "ownership review")
	assert.Contains(t, byName[heldManual].LocalReason, "session_publishing")
	assert.Empty(t, byName[healthy].LocalReason, "negative control: a session that is not held back has no reason")
}

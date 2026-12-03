package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
	assert.Contains(t, byName[heldManual].LocalReason, "ox session upload "+heldManual, "the hint is a command that runs: it names the session")
	assert.Empty(t, byName[healthy].LocalReason, "negative control: a session that is not held back has no reason")
}

// Failure prevented: a Ledger writer plants a marker whose reason carries
// terminal escapes, and every coworker's `ox session list` renders them.
func TestQuarantineReasonText_IsOneCleanBoundedLine(t *testing.T) {
	got := QuarantineReasonText("claude source has untrusted ownership: cwd outside repo: \"/x\x1b]0;pwned\x07\"\n\u202eforged")
	assert.NotContains(t, got, "\x1b")
	assert.NotContains(t, got, "\a")
	assert.NotContains(t, got, "\n")
	assert.NotContains(t, got, "\u202e")
	assert.Contains(t, got, "cwd outside repo")
	assert.LessOrEqual(t, len([]rune(QuarantineReasonText(strings.Repeat("x", 1000)))), 303)
	assert.Contains(t, QuarantineReasonText(""), "ownership review", "no stored reason still says why")
}

// Failure prevented: a session held for a reason other than manual publishing,
// or whose hold marker cannot be read, lists with no reason at all, so the
// coworker cannot tell why it never reached the Ledger.
func TestLocalReasonFor_NamesEveryKindOfHold(t *testing.T) {
	hold := func(t *testing.T, marker string) string {
		t.Helper()
		dir := t.TempDir()
		if marker != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, HeldMarkerFile), []byte(marker), 0o600))
		}
		return dir
	}
	assert.Contains(t, localReasonFor(hold(t, `{"reason":"deleted_on_server"}`), "", true), "deleted on SageOx")
	assert.Equal(t, "held on this machine", localReasonFor(hold(t, `{"reason":"a_reason_a_newer_ox_wrote"}`), "", true),
		"a reason this ox does not know still says the session is held")
	assert.Equal(t, "held on this machine", localReasonFor(hold(t, "not json"), "", true),
		"an unreadable hold marker still says the session is held")
	assert.Equal(t, "the quarantine", localReasonFor(hold(t, `{"reason":"manual_publishing"}`), "the quarantine", true),
		"a quarantine reason comes first")
	assert.Empty(t, localReasonFor(hold(t, ""), "", false), "negative control: a session not held has no reason")
}

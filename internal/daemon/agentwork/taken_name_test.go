package agentwork

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/sessionid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a recording whose folder name another session had already
// published was refused on every pass, so it was never uploaded.
func TestDetect_RecordingWithATakenNameIsPickedUpUnderItsOwn(t *testing.T) {
	t.Parallel()
	const name = "2026-09-01T03-00-testuser-OxAgain"
	const mine, theirs = "ses_019d0000-0000-7000-8000-000000000007", "ses_019d0000-0000-7000-8000-0000000000ff"
	ledger := t.TempDir()
	cache := filepath.Join(ledger, ".sageox", "cache", "sessions", name)
	require.NoError(t, os.MkdirAll(cache, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cache, artifactRaw), []byte(`{"type":"header","metadata":{"agent_id":"OxAgain","session_id":"`+mine+`"}}
{"type":"user","content":"the second session of this minute"}
{"type":"assistant","content":"recorded"}
{"type":"footer","entry_count":2}
`), 0o600))
	require.NoError(t, session.WriteUploadRetryPending(cache, mine))
	published := filepath.Join(ledger, "sessions", name)
	require.NoError(t, os.MkdirAll(published, 0o755))
	require.NoError(t, lfs.WriteSessionMetaOnly(published,
		lfs.NewSessionMeta(name, "testuser", "OxAgain", "claude-code", time.Unix(0, 0)).SessionID(theirs).Build()))

	items, err := NewSessionFinalizeHandlerForTest(nil).Detect(ledger)

	require.NoError(t, err)
	require.Len(t, items, 1)
	payload, ok := items[0].Payload.(*SessionFinalizePayload)
	require.True(t, ok)
	assert.Equal(t, sessionid.UniqueFolderName(name, mine), filepath.Base(payload.SessionDir))
}

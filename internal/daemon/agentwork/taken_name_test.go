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

	// a leftover folder in the way of the new name: the recording waits where it is
	leftover := filepath.Join(filepath.Dir(cache), sessionid.UniqueFolderName(name, mine))
	require.NoError(t, os.Mkdir(leftover, 0o755))
	_, err := NewSessionFinalizeHandlerForTest(nil).Detect(ledger)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(cache, artifactRaw))
	require.NoError(t, os.Remove(leftover))

	items, err := NewSessionFinalizeHandlerForTest(nil).Detect(ledger)

	require.NoError(t, err)
	require.Len(t, items, 1)
	payload, ok := items[0].Payload.(*SessionFinalizePayload)
	require.True(t, ok)
	assert.Equal(t, sessionid.UniqueFolderName(name, mine), filepath.Base(payload.SessionDir))
}

// Failure prevented: the push moved this session to its own folder, and the
// daemon announced whatever the old folder held: the other session.
func TestGitCommitAndPush_FollowsASessionThePushMoved(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git remote")
	}
	t.Parallel()
	const name = "2026-09-01T03-00-testuser-OxAgain"
	const mine, theirs = "ses_019d0000-0000-7000-8000-000000000007", "ses_019d0000-0000-7000-8000-0000000000ff"
	write := func(ledger, id string) (*SessionFinalizePayload, map[string]lfs.FileRef) {
		payload, refs := ledgerSession(t, ledger, name)
		require.NoError(t, lfs.WriteSessionMetaOnly(payload.SessionDir,
			lfs.NewSessionMeta(name, "testuser", "OxAgain", "claude-code", time.Unix(0, 0)).SessionID(id).Build()))
		return payload, refs
	}
	bare, ledger := setupBareAndCloneLedger(t)
	other := filepath.Join(t.TempDir(), "other")
	runGitCmd(t, filepath.Dir(other), "clone", "-q", bare, other)
	runGitCmd(t, other, "config", "user.email", "other@test.sageox.ai")
	runGitCmd(t, other, "config", "user.name", "other")
	runGitCmd(t, other, "config", "commit.gpgsign", "false")
	otherPayload, _ := write(other, theirs)
	require.NoError(t, os.Remove(otherPayload.RawPath))
	runGitCmd(t, other, "add", "--sparse", "sessions")
	runGitCmd(t, other, "commit", "-qm", "the first session")
	runGitCmd(t, other, "push", "-q", "origin", "HEAD")

	payload, refs := write(ledger, mine)
	pushed, err := newGitBackedHandler().gitCommitAndPush(payload, refs, nil)

	require.NoError(t, err)
	require.True(t, pushed)
	assert.Equal(t, sessionid.UniqueFolderName(name, mine), filepath.Base(payload.SessionDir))
	require.NotNil(t, payload.pushedMeta)
	assert.Equal(t, mine, payload.pushedMeta.SessionID)
}

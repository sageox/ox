package session

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/sessionid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: an agent that stops and starts again within a minute
// recorded into the first session's folder, over a transcript that may not be
// uploaded yet.
func TestStartRecording_RestartWithinTheMinuteGetsItsOwnFolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		project := setupRecordingTest(t, t.TempDir())
		opts := StartRecordingOptions{AgentID: "OxAgain", AdapterName: "claude-code", Username: "testuser"}
		first, err := StartRecording(project, opts)
		require.NoError(t, err)
		raw := filepath.Join(first.SessionPath, rawFilename)
		require.NoError(t, os.WriteFile(raw, []byte("first\n"), 0o600))
		require.NoError(t, ClearRecordingStateForAgent(project, opts.AgentID))

		second, err := StartRecording(project, opts)
		require.NoError(t, err)

		assert.NotEqual(t, first.SessionPath, second.SessionPath)
		assert.Equal(t, sessionid.UniqueFolderName(GetSessionName(first.SessionPath), second.SessionID), GetSessionName(second.SessionPath),
			"start and recovery must agree on the name")
		got, err := os.ReadFile(raw)
		require.NoError(t, err)
		assert.Equal(t, "first\n", string(got))
	})
}

func TestNameTaken_SeesTheLedgerTheCacheBelongsTo(t *testing.T) {
	t.Parallel()
	ledger := t.TempDir()
	const name = "2026-09-01T03-00-testuser-OxAgain"
	path := filepath.Join(ledger, ".sageox", "cache", "sessions", name)
	assert.False(t, nameTaken(path))
	published := filepath.Join(ledger, "sessions", name)
	require.NoError(t, os.MkdirAll(published, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(published, "meta.json"), []byte("{}"), 0o644))
	assert.True(t, nameTaken(path), "uploaded and pruned from the cache, but the page has the name")
}

func TestLeaveTakenName(t *testing.T) {
	t.Parallel()
	const name = "2026-09-01T03-00-testuser-OxAgain"
	const mine, theirs = "ses_019d0000-0000-7000-8000-000000000007", "ses_019d0000-0000-7000-8000-0000000000ff"
	const raw = `{"type":"header","metadata":{"session_id":"` + mine + `"}}` + "\n"
	for _, tc := range []struct {
		name      string
		published string
		owed      bool
		arrange   func(t *testing.T, cache string)
		moves     bool
		marker    bool // a .needs-summary marker must name the new folder
		fails     bool
	}{
		{name: "owed, and another session has the name", published: theirs, owed: true, moves: true},
		{name: "its own page", published: mine, owed: true},
		{name: "already uploaded: its page may carry another ID", published: theirs},
		{name: "already pushed into the folder named with its ID", published: theirs, moves: true, arrange: func(t *testing.T, cache string) {
			unique := sessionid.UniqueFolderName(name, mine)
			dir := filepath.Join(filepath.Dir(cache), "../../../sessions", unique)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, lfs.WriteSessionMetaOnly(dir, lfs.NewSessionMeta(unique, "testuser", "OxAgain", "claude-code", time.Unix(0, 0)).SessionID(mine).Build()))
		}},
		{name: "its summary marker follows", published: theirs, owed: true, moves: true, marker: true, arrange: func(t *testing.T, cache string) {
			require.NoError(t, WriteNeedsSummaryMarker(cache, filepath.Join(cache, rawFilename), "old"))
		}},
		{name: "held by the user", published: theirs, owed: true, arrange: func(t *testing.T, cache string) {
			require.NoError(t, WriteHoldMarker(cache, HoldManualPublishing, "session_stop"))
		}},
		{name: "still recording", published: theirs, owed: true, arrange: func(t *testing.T, cache string) {
			require.NoError(t, os.WriteFile(recordingStatePath(cache), []byte("{}"), 0o600))
		}},
		{name: "the new name exists too", published: theirs, owed: true, fails: true, arrange: func(t *testing.T, cache string) {
			require.NoError(t, os.Mkdir(filepath.Join(filepath.Dir(cache), sessionid.UniqueFolderName(name, mine)), 0o755))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := t.TempDir()
			cache := filepath.Join(ledger, ".sageox", "cache", "sessions", name)
			require.NoError(t, os.MkdirAll(cache, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(cache, rawFilename), []byte(raw), 0o600))
			if tc.owed {
				require.NoError(t, WriteUploadRetryPending(cache, mine))
			}
			meta := lfs.NewSessionMeta(name, "testuser", "OxAgain", "claude-code", time.Unix(0, 0)).SessionID(tc.published).Build()
			published := filepath.Join(ledger, "sessions", name)
			require.NoError(t, os.MkdirAll(published, 0o755))
			require.NoError(t, lfs.WriteSessionMetaOnly(published, meta))
			if tc.arrange != nil {
				tc.arrange(t, cache)
			}

			got, err := LeaveTakenName(cache, ledger)

			assert.Equal(t, tc.fails, err != nil, "%v", err)
			want := cache
			if tc.moves {
				want = filepath.Join(filepath.Dir(cache), sessionid.UniqueFolderName(name, mine))
				if tc.owed {
					assert.Equal(t, mine, PendingUploadID(got), "the upload stays owed under the new name")
				}
				if tc.marker {
					data, err := os.ReadFile(filepath.Join(got, needsSummaryMarker))
					require.NoError(t, err)
					assert.NotContains(t, string(data), `"old"`)
					assert.Contains(t, string(data), filepath.Base(got))
				}
			}
			assert.Equal(t, want, got)
			transcript, err := os.ReadFile(filepath.Join(got, rawFilename))
			require.NoError(t, err)
			assert.Equal(t, raw, string(transcript))
		})
	}
}

// Failure prevented: a teammate could free a held session by publishing another
// one under its name: the copy without the marker moved out from under the hold.
func TestLeaveTakenName_HonorsAHoldOnAnotherCopy(t *testing.T) {
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const name = "2026-09-01T03-00-testuser-OxAgain"
	const mine, theirs = "ses_019d0000-0000-7000-8000-000000000007", "ses_019d0000-0000-7000-8000-0000000000ff"
	ledger := filepath.Join(t.TempDir(), "repo_test")
	dirs := HeldSessionDirs(ledger)
	require.Greater(t, len(dirs), 1)
	cache, held := filepath.Join(dirs[0], name), filepath.Join(dirs[1], name)
	published := filepath.Join(ledger, "sessions", name)
	for _, dir := range []string{cache, held, published} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(cache, rawFilename), []byte("mine\n"), 0o600))
	require.NoError(t, WriteUploadRetryPending(cache, mine))
	require.NoError(t, WriteHoldMarker(held, HoldManualPublishing, "session_stop"))
	require.NoError(t, lfs.WriteSessionMetaOnly(published,
		lfs.NewSessionMeta(name, "testuser", "OxAgain", "claude-code", time.Unix(0, 0)).SessionID(theirs).Build()))

	got, err := LeaveTakenName(cache, ledger)

	require.NoError(t, err)
	assert.Equal(t, cache, got)
}

// Failure prevented: a recording with nothing to move away from, or already in
// the folder named with its ID, was renamed anyway and lost track of its page.
func TestLeaveTakenName_StaysWhenThereIsNothingToDo(t *testing.T) {
	t.Parallel()
	const mine, theirs = "ses_019d0000-0000-7000-8000-000000000007", "ses_019d0000-0000-7000-8000-0000000000ff"
	const name = "2026-09-01T03-00-testuser-OxAgain"
	for _, tc := range []struct {
		name, folder string
		published    bool
	}{
		{"nobody has the name", name, false},
		{"already named with its ID", sessionid.UniqueFolderName(name, mine), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := t.TempDir()
			cache := filepath.Join(ledger, ".sageox", "cache", "sessions", tc.folder)
			require.NoError(t, os.MkdirAll(cache, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(cache, rawFilename), []byte("mine\n"), 0o600))
			require.NoError(t, WriteUploadRetryPending(cache, mine))
			if tc.published {
				page := filepath.Join(ledger, "sessions", tc.folder)
				require.NoError(t, os.MkdirAll(page, 0o755))
				require.NoError(t, lfs.WriteSessionMetaOnly(page,
					lfs.NewSessionMeta(tc.folder, "testuser", "OxAgain", "claude-code", time.Unix(0, 0)).SessionID(theirs).Build()))
			}

			got, err := LeaveTakenName(cache, ledger)

			require.NoError(t, err)
			assert.Equal(t, cache, got)
			assert.Equal(t, mine, PendingUploadID(cache), "the upload stays owed")
		})
	}
}

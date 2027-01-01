package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/sessionid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const otherSessionID = "ses_019d0000-0000-7000-8000-0000000000ff"

// publishedIDs maps every session ID on the remote to its folder name.
func publishedIDs(t *testing.T, bare string) map[string]string {
	t.Helper()
	ids := map[string]string{}
	for _, path := range strings.Split(runGit(t, bare, "ls-tree", "-r", "--name-only", "HEAD"), "\n") {
		if !strings.HasPrefix(path, "sessions/") || filepath.Base(path) != "meta.json" {
			continue
		}
		var meta lfs.SessionMeta
		require.NoError(t, json.Unmarshal([]byte(runGit(t, bare, "show", "HEAD:"+path)), &meta))
		ids[meta.SessionID] = filepath.Base(filepath.Dir(path))
	}
	return ids
}

// publishOther puts a finished session with this recording's name, but another
// ID, into the clone at dir and pushes it.
func (e *wedgeEnv) publishOther(t *testing.T, dir string, draft bool) {
	t.Helper()
	sessionDir := filepath.Join(dir, "sessions", e.sessionName)
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	meta := lfs.NewSessionMeta(e.sessionName, "testuser", e.state.AgentID, e.state.AdapterName, e.state.StartedAt).
		SessionID(otherSessionID).Title("The first session").Build()
	meta.Draft = draft // a live recording's placeholder
	require.NoError(t, lfs.WriteSessionMetaOnly(sessionDir, meta))
	runGit(t, dir, "add", "--sparse", "sessions/"+e.sessionName+"/meta.json")
	runGit(t, dir, "commit", "-m", "session: first")
	runGit(t, dir, "push", "origin", "HEAD")
}

// Failure prevented: folder names carry the minute, so an agent that stops and
// starts again within it reuses one. The second session was then refused, or
// replaced the first one's page, and nothing ever uploaded it.
func TestSessionUpload_SameNameAsAnotherSessionPublishesBoth(t *testing.T) {
	for _, tc := range []struct {
		name string
		take func(t *testing.T, e *wedgeEnv)
	}{
		{"already in this clone", func(t *testing.T, e *wedgeEnv) { e.publishOther(t, e.ledgerPath, false) }},
		{"only on the remote", func(t *testing.T, e *wedgeEnv) {
			other := filepath.Join(t.TempDir(), "other")
			runGit(t, filepath.Dir(other), "clone", e.bare, other)
			isolatePushEnv(t, other)
			e.publishOther(t, other, false)
		}},
		{"only on the remote, still recording", func(t *testing.T, e *wedgeEnv) {
			other := filepath.Join(t.TempDir(), "other")
			runGit(t, filepath.Dir(other), "clone", e.bare, other)
			isolatePushEnv(t, other)
			e.publishOther(t, other, true)
		}},
		{"pushed while this one was uploading", func(t *testing.T, e *wedgeEnv) {
			other := filepath.Join(t.TempDir(), "other")
			runGit(t, filepath.Dir(other), "clone", e.bare, other)
			isolatePushEnv(t, other)
			e.atCommit = func() { e.publishOther(t, other, false) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWedgeEnv(t)
			tc.take(t, e)

			effects := e.effects()
			committed, plansClosed := false, false
			commit := effects.commitInitial
			effects.commitInitial = func(ledger, name string) error {
				err := commit(ledger, name)
				committed = err == nil
				return err
			}
			effects.reconcilePlans = func(string, []string, string) { plansClosed = true }
			err := uploadSessionToLedgerWithEffects(e.projectRoot, e.result, e.state, e.ledgerPath, e.sessionName, effects)
			assert.Equal(t, committed, plansClosed, "once pushed, its plans are marked done: no retry does it")
			require.Error(t, err, "the upload is not finished until the recording has its own name")
			e.result.SummaryPrompt = "write the summary to " + e.sessionName
			dropSummaryPromptIfNameTaken(e.result, err)
			assert.Empty(t, e.result.SummaryPrompt, "its summary must not be written into the other session's folder")
			for range 2 {
				_, errs := e.doctorCycle(t)
				for _, err := range errs {
					t.Logf("doctor: %v", err)
				}
			}

			ids := publishedIDs(t, e.bare)
			assert.Equal(t, e.sessionName, ids[otherSessionID], "the first session keeps its page")
			mine, ok := ids[e.state.SessionID]
			require.True(t, ok, "the second session must be published too: %v", ids)
			raw := runGit(t, e.bare, "show", "HEAD:sessions/"+mine+"/raw.jsonl")
			oid, _, err := lfs.ParsePointer(raw + "\n")
			require.NoError(t, err)
			assert.Equal(t, e.rawContent, e.store.blobs[strings.TrimPrefix(oid, "sha256:")])
			assert.Contains(t, mine, "--"+e.state.SessionID+"-", "a name of its own, with the agent ID still last")
			var meta lfs.SessionMeta
			require.NoError(t, json.Unmarshal([]byte(runGit(t, e.bare, "show", "HEAD:sessions/"+mine+"/meta.json")), &meta))
			assert.Equal(t, mine, meta.SessionName)
			assert.Equal(t, "sessions/"+e.sessionName+"/meta.json", runGit(t, e.bare, "ls-tree", "-r", "--name-only", "HEAD", "--", "sessions/"+e.sessionName),
				"none of the second session's files may stay in the first one's folder")
			assert.Empty(t, runGit(t, e.ledgerPath, "status", "--porcelain", "--untracked-files=no"))
			pending, errs := e.doctorCycle(t)
			assert.Zero(t, pending, "nothing is left owed")
			assert.Empty(t, errs)
		})
	}
}

// Failure prevented: a leftover folder in the way of the new name lost the
// recording, or stopped its upload for good.
func TestSessionUpload_TakenNameWaitsForALeftoverFolder(t *testing.T) {
	e := newWedgeEnv(t)
	e.publishOther(t, e.ledgerPath, false)
	require.Error(t, uploadSessionToLedgerWithEffects(e.projectRoot, e.result, e.state, e.ledgerPath, e.sessionName, e.effects()))
	leftover := filepath.Join(filepath.Dir(e.state.SessionPath), sessionid.UniqueFolderName(e.sessionName, e.state.SessionID))
	require.NoError(t, os.Mkdir(leftover, 0o755))

	e.doctorCycle(t)

	kept, err := os.ReadFile(e.result.RawPath)
	require.NoError(t, err)
	assert.Equal(t, e.rawContent, kept)
	assert.NotContains(t, publishedIDs(t, e.bare), e.state.SessionID)

	require.NoError(t, os.Remove(leftover))
	for range 2 {
		e.doctorCycle(t)
	}

	ids := publishedIDs(t, e.bare)
	assert.Equal(t, e.sessionName, ids[otherSessionID])
	assert.Equal(t, filepath.Base(leftover), ids[e.state.SessionID])
}

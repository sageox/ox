package agentwork

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/livesession"
	"github.com/sageox/ox/internal/livesession/livesessiontest"
	"github.com/sageox/ox/internal/sessionid"
	"github.com/sageox/ox/pkg/sessionsummary"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	verdictShareOutput = `{"title":"Quick fix","summary":"Minor daemon config change","key_actions":["updated config"],"outcome":"success","topics_found":["config"],"quality_category":"share","score_reason":"Routine config update"}`
	verdictSkipOutput  = `{"quality_category":"skip","score_reason":"Persona setup and status checks, no work."}`
	lowScoreOutput     = `{"title":"Routine rebasing","summary":"Just a simple rebase with no meaningful changes to report","key_actions":["rebased branch"],"outcome":"success","topics_found":[],"quality_score":0.05,"score_reason":"Trivial maintenance"}`
	highScoreOutput    = `{"title":"Feature implementation","summary":"Implemented quality scoring","key_actions":["added scoring","updated config"],"outcome":"success","topics_found":["architecture"],"quality_score":0.8,"score_reason":"New feature with design decisions"}`
)

// verdictFixture is a recording in the Ledger's session cache with its live
// stream beside raw.jsonl, as the hooks leave it, and a finalize handler that
// records its verdict on that stream against a fake live server.
type verdictFixture struct {
	cacheFixture
	srv       *livesessiontest.Server
	cfg       livesession.Config
	sessionID string
	h         *SessionFinalizeHandler
}

// newVerdictFixture records turns (raw.jsonl lines after the header) and
// prepares the stream; awaitVerdict makes it an AI teammate's.
func newVerdictFixture(t *testing.T, turns string, awaitVerdict bool) verdictFixture {
	t.Helper()
	ledgerPath := t.TempDir()
	name := "2026-12-04T23-30-rip-OxRiP1"
	f := verdictFixture{
		cacheFixture: cacheFixture{ledgerPath: ledgerPath, name: name, cacheDir: filepath.Join(ledgerPath, ".sageox", "cache", "sessions", name)},
		srv:          livesessiontest.New(t),
		sessionID:    sessionid.GenerateSessionID(),
	}
	f.cfg = f.srv.Config(t)
	f.write(t, "raw.jsonl", `{"_meta":{"schema_version":"1","agent_type":"claude-code","session_id":"`+f.sessionID+`"}}`+"\n"+turns)
	_, err := livesession.Prepare(t.Context(), f.cfg, f.cacheDir, livesession.OpenParams{
		SessionID: f.sessionID, SessionName: name, RepoID: "repo_test", Agent: "claude-code", StartedAt: time.Now(), AwaitVerdict: awaitVerdict,
	})
	require.NoError(t, err)
	_, err = livesession.Spool(t.Context(), f.cacheDir, []byte(`{"type":"user","content":"a question"}`+"\n"), livesession.SpoolOptions{})
	require.NoError(t, err)
	f.h = NewSessionFinalizeHandlerForTest(slog.New(slog.DiscardHandler))
	f.h.SetLiveVerdict(func(dir, sessionID, category string) error {
		return livesession.RecordVerdict(context.Background(), f.cfg, dir, sessionID, category, 5*time.Second)
	})
	return f
}

// finalize runs the daemon's finalize over the recording: detect, the prompt
// (where the prefilter decides), then the result, with output as the LLM's
// answer when the LLM runs.
func (f verdictFixture) finalize(t *testing.T, output string) {
	t.Helper()
	items := detectCacheOnly(t, f.h, f.ledgerPath)
	require.Len(t, items, 1, "precondition: the recording is queued")
	req, err := f.h.BuildPrompt(items[0])
	require.NoError(t, err)
	require.Equal(t, output == "", req.SkipLLM, "precondition: the LLM runs exactly when the case gives its answer")
	require.NoError(t, f.h.ProcessResult(items[0], &RunResult{Output: output}))
}

// substantiveTurns clear the prefilter, so the LLM judges the session.
const substantiveTurns = `{"type":"user","content":"Walk me through how the daemon's session-finalize loop interacts with the manager's queue and ProcessResult callback","seq":1}
{"type":"assistant","content":"Sure — the daemon polls for orphaned sessions, BuildPrompt constructs a RunRequest, the manager runs it through claude, and ProcessResult parses the output and writes artifacts.","seq":2}
{"type":"assistant","content":"Want me to walk through the queue invariants too, or just the happy path?","seq":3}
`

// Failure prevented: an AI teammate's session reached SageOx whatever ox's
// quality check said, or one judged worth sharing never did. Finalize's
// verdict, by any of its routes, decides the stream: share asks for the open
// and close, and every skip route ends it on this machine and prunes it,
// with nothing ever sent. So does a summary that fails validation, has a
// category other than share and skip, or passes on a score alone, which the
// Ledger still keeps: only the model's share sends.
func TestFinalize_VerdictDecidesTheTeammatesStream(t *testing.T) {
	cases := []struct {
		name   string
		turns  string
		output string // the LLM's answer; "" when the prefilter skips the LLM
		share  bool
	}{
		{"judged share", substantiveTurns, verdictShareOutput, true},
		{"judged skip", substantiveTurns, verdictSkipOutput, false},
		{"prefilter skip", `{"type":"user","content":"hi","seq":1}` + "\n", "", false},
		{"below the discard threshold", substantiveTurns, lowScoreOutput, false},
		{"a summary that fails validation", substantiveTurns, "I could not read the session.", false},
		{"a category other than share and skip", substantiveTurns, strings.Replace(verdictShareOutput, `"share"`, `"local_only"`, 1), false},
		{"a passing score with no category", substantiveTurns, highScoreOutput, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerdictFixture(t, tc.turns, true)

			f.finalize(t, tc.output)

			assert.Empty(t, f.srv.Calls(), "finalize itself sends nothing for a teammate's stream")
			if !tc.share {
				assert.NoDirExists(t, f.cacheDir, "a skipped teammate's stream is pruned with its session")
				return
			}
			st, err := livesession.ReadState(f.cacheDir)
			require.NoError(t, err, "the live files stay for the daemon's open")
			assert.Equal(t, sessionsummary.QualityCategoryShare, st.QualityCategory)
			assert.True(t, st.CloseRequested, "the daemon's next step opens, sends and closes it")
			assert.Equal(t, livesession.StatusPending, st.Status)
		})
	}
}

// Failure prevented: a person's trivial session showed in teammates' feeds,
// because ox never sent the server its verdict: the live stream had already
// closed when finalize judged the session, and the discard then removed the
// spool a repeated close needs.
func TestFinalize_PersonsClosedStreamGetsItsVerdictBeforeThePrune(t *testing.T) {
	f := newVerdictFixture(t, substantiveTurns, false)
	// what streaming did while the session ran: open, send, close
	_, err := livesession.Open(t.Context(), f.cfg, f.cacheDir, livesession.OpenParams{SessionID: f.sessionID})
	require.NoError(t, err)
	res, err := livesession.Close(t.Context(), f.cfg, f.cacheDir, "", 5*time.Second)
	require.NoError(t, err)
	require.Equal(t, livesession.StatusClosed, res.Status)
	st, err := livesession.ReadState(f.cacheDir)
	require.NoError(t, err)
	require.Empty(t, f.srv.Verdict(st.ConversationID), "precondition: the close carried no verdict")

	f.finalize(t, verdictSkipOutput)

	assert.Equal(t, sessionsummary.QualityCategorySkip, f.srv.Verdict(st.ConversationID), "the repeated close carries the verdict")
	assert.NoDirExists(t, f.cacheDir, "then the discard prunes the session")
}

// Failure prevented: a verdict the live server could not take (offline, a
// refusal) failed the finalize or kept the discarded session on this machine.
// The verdict is best effort: the discard goes on without it.
func TestFinalize_AVerdictTheServerCannotTakeStillDiscards(t *testing.T) {
	f := newVerdictFixture(t, substantiveTurns, false)
	_, err := livesession.Open(t.Context(), f.cfg, f.cacheDir, livesession.OpenParams{SessionID: f.sessionID})
	require.NoError(t, err)
	_, err = livesession.Close(t.Context(), f.cfg, f.cacheDir, "", 5*time.Second)
	require.NoError(t, err)
	st, err := livesession.ReadState(f.cacheDir)
	require.NoError(t, err)
	f.srv.SetDown(true)

	f.finalize(t, verdictSkipOutput)

	assert.Empty(t, f.srv.Verdict(st.ConversationID), "precondition: the verdict never reached the server")
	assert.NoDirExists(t, f.cacheDir, "the discard still prunes the session")
}

// Failure prevented: a session someone deleted on SageOx after its live close
// was published to the Ledger anyway. The verdict's repeated close hears the
// delete, and finalize then keeps the session on this machine, unpublished.
func TestFinalize_ADeleteHeardByTheVerdictKeepsTheSessionLocal(t *testing.T) {
	f := newVerdictFixture(t, substantiveTurns, false)
	_, err := livesession.Open(t.Context(), f.cfg, f.cacheDir, livesession.OpenParams{SessionID: f.sessionID})
	require.NoError(t, err)
	_, err = livesession.Close(t.Context(), f.cfg, f.cacheDir, "", 5*time.Second)
	require.NoError(t, err)
	st, err := livesession.ReadState(f.cacheDir)
	require.NoError(t, err)
	f.srv.DeleteSession(st.ConversationID) // the owner deletes it on SageOx

	f.finalize(t, verdictShareOutput)

	assert.NoDirExists(t, filepath.Join(f.ledgerPath, "sessions", f.name), "a session deleted on SageOx is never published")
	assert.FileExists(t, filepath.Join(f.cacheDir, "raw.jsonl"), "it stays on this machine")
	assert.True(t, livesession.WasDeletedOnServer(f.cacheDir), "and is recorded as deleted there")
}

// Failure prevented: a recording that took the folder while the model judged
// the one before it was sent on that verdict, never judged itself. The verdict
// goes to the recording whose transcript finalize read.
func TestFinalize_VerdictIsForTheRecordingItJudged(t *testing.T) {
	f := newVerdictFixture(t, substantiveTurns, true)
	items := detectCacheOnly(t, f.h, f.ledgerPath)
	require.Len(t, items, 1)
	_, err := f.h.BuildPrompt(items[0]) // the model reads this recording
	require.NoError(t, err)
	// meanwhile another recording takes the folder: its header and its own stream
	next := sessionid.GenerateSessionID()
	f.write(t, "raw.jsonl", `{"_meta":{"schema_version":"1","agent_type":"claude-code","session_id":"`+next+`"}}`+"\n"+substantiveTurns)
	require.NoError(t, os.Remove(filepath.Join(f.cacheDir, "stream-state.json")))
	_, err = livesession.Prepare(t.Context(), f.cfg, f.cacheDir, livesession.OpenParams{SessionID: next, AwaitVerdict: true})
	require.NoError(t, err)

	require.NoError(t, f.h.ProcessResult(items[0], &RunResult{Output: verdictShareOutput}))

	st, err := livesession.ReadState(f.cacheDir)
	require.NoError(t, err)
	assert.True(t, st.AwaitingVerdict(), "the recording that took the folder still waits for its own verdict")
}

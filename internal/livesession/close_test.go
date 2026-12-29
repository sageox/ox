package livesession_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sageox/ox/internal/livesession"
	"github.com/sageox/ox/internal/livesession/livesessiontest"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/sessionid"
	"github.com/sageox/ox/internal/sessionstream"
	"github.com/sageox/ox/pkg/sessionsummary"
)

func TestCloseSendsWholeStreamHashOnlyAfterFullAck(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.spool(lines(0, 700)) // several requests before the close
	res, err := livesession.Close(t.Context(), e.cfg, e.dir, "short summary", testBudget)
	if err != nil || res.Status != livesession.StatusClosed || !res.Done {
		t.Fatalf("close: %+v %v", res, err)
	}

	spool := e.spoolBytes()
	got, ok := e.srv.ClosedWith(e.st.ConversationID)
	if !ok {
		t.Fatal("server never saw a close")
	}
	if got.StreamSHA256 != sessionstream.BytesSHA256(spool) || got.StoredThrough != int64(len(spool)) {
		t.Fatalf("close = %+v, want sha256 of the whole %d-byte spool", got.CloseRequest, len(spool))
	}
	if got.StoredAtClose != int64(len(spool)) {
		t.Fatalf("close arrived with %d bytes stored, want all %d acked first", got.StoredAtClose, len(spool))
	}
	if got.Summary != "short summary" {
		t.Fatalf("summary = %q", got.Summary)
	}
}

func TestCloseWithServerDownLeavesClosingWithinBudgetAndLaterFinishes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.spool(lines(0, 20))
	e.srv.Hang(true)

	start := time.Now()
	res, err := livesession.Close(t.Context(), e.cfg, e.dir, "", 300*time.Millisecond)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("close blocked %s past a 300ms budget", elapsed)
	}
	if err == nil || res.Done || res.Status != livesession.StatusClosing {
		t.Fatalf("res=%+v err=%v, want closing and not done", res, err)
	}
	if n := e.srv.CallsTo("POST", "/close"); n != 0 {
		t.Fatalf("close was sent %d times before the spool was acked", n)
	}
	if st := e.state(); st.Status != livesession.StatusClosing {
		t.Fatalf("persisted status = %s, want closing", st.Status)
	}

	e.srv.Hang(false) // the daemon's later tick
	res, err = livesession.Close(t.Context(), e.cfg, e.dir, "", testBudget)
	if err != nil || res.Status != livesession.StatusClosed {
		t.Fatalf("retry close: %+v %v", res, err)
	}
	if _, ok := e.srv.ClosedWith(e.st.ConversationID); !ok {
		t.Fatal("server never saw the retried close")
	}
}

func TestAbortOfflineQueuesPendingDeleteAndRetryDrainsIt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.spool(lines(0, 3))
	e.srv.SetDown(true)

	res, err := livesession.Abort(t.Context(), e.cfg, e.dir, testBudget)
	if err != nil || !res.Queued || res.Deleted {
		t.Fatalf("abort offline: %+v %v", res, err)
	}
	queue := filepath.Join(e.cfg.DataDir, "live-pending-deletes.json")
	info, err := os.Stat(queue)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("queue file: %v mode=%v", err, info)
	}
	var pending []livesession.PendingDelete
	raw, _ := os.ReadFile(queue)
	if json.Unmarshal(raw, &pending) != nil || len(pending) != 1 || pending[0].ConversationID != e.st.ConversationID {
		t.Fatalf("queue = %s", raw)
	}
	if st := e.state(); st.Status != livesession.StatusDeleted {
		t.Fatalf("local status = %s, want deleted", st.Status)
	}

	if n, err := livesession.RetryPendingDeletes(t.Context(), e.cfg); err == nil || n != 0 {
		t.Fatalf("retry while down: n=%d err=%v, want failure and an intact queue", n, err)
	}
	e.srv.SetDown(false)
	n, err := livesession.RetryPendingDeletes(t.Context(), e.cfg)
	if err != nil || n != 1 || !e.srv.IsDeleted(e.st.ConversationID) {
		t.Fatalf("retry: n=%d err=%v deleted=%v", n, err, e.srv.IsDeleted(e.st.ConversationID))
	}
	raw, _ = os.ReadFile(queue)
	if json.Unmarshal(raw, &pending) != nil || len(pending) != 0 {
		t.Fatalf("queue after retry = %s, want empty", raw)
	}
}

func TestAbortOnlineDeletesOnServerWithoutQueueing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.spool(lines(0, 3))
	res, err := livesession.Abort(t.Context(), e.cfg, e.dir, testBudget)
	if err != nil || !res.Deleted || res.Queued || !e.srv.IsDeleted(e.st.ConversationID) {
		t.Fatalf("abort online: %+v %v", res, err)
	}
	// the request is recorded before it is sent (C2), then dropped once confirmed
	if q := pendingDeletes(t, e.cfg); len(q) != 0 {
		t.Fatalf("a confirmed delete stayed queued: %+v", q)
	}
}

// pendingDeletes reads the abort queue; a missing file is an empty queue.
func pendingDeletes(t *testing.T, cfg livesession.Config) []livesession.PendingDelete {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(cfg.DataDir, "live-pending-deletes.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var q []livesession.PendingDelete
	if err != nil || json.Unmarshal(raw, &q) != nil {
		t.Fatalf("read pending deletes: %v %s", err, raw)
	}
	return q
}

func TestAbortWithoutLiveStateDoesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	res, err := livesession.Abort(t.Context(), e.cfg, t.TempDir(), testBudget)
	if err != nil || res != (livesession.AbortResult{}) || e.srv.CallsTo("DELETE", e.st.ConversationID) != 0 {
		t.Fatalf("abort of a never-streamed session: %+v %v", res, err)
	}
}

// TestCloseThatCannotTakeTheSessionStillRecordsTheRequest: stop's close gave
// up waiting for a drain that held the session (a slow link, a short budget)
// and nothing remembered that stop had happened, so the stream stayed open on
// the server for good. The request must survive the lost lock.
func TestCloseThatCannotTakeTheSessionStillRecordsTheRequest(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("holds a drain open for 1.5s")
	}
	e := newEnv(t)
	e.spool(lines(0, 4))
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseDrain := func() {
		releaseOnce.Do(func() {
			e.srv.Hold(nil)
			close(release)
		})
	}
	defer releaseDrain()
	e.srv.Hold(release)

	drained := make(chan error, 1)
	go func() { _, err := e.drain(); drained <- err }()
	deadline := time.Now().Add(10 * time.Second)
	for e.srv.InFlight() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the drain never reached the server")
		}
		time.Sleep(time.Millisecond)
	}
	if res, err := livesession.Close(t.Context(), e.cfg, e.dir, "", 60*time.Millisecond); err == nil || res.Done {
		t.Fatalf("close finished while a drain held the session: %+v %v", res, err)
	}
	releaseDrain()
	if err := <-drained; err != nil {
		t.Fatalf("drain: %v", err)
	}

	if st := e.state(); !st.CloseRequested || st.Status != livesession.StatusStreaming {
		t.Fatalf("after the lost close: status=%s close_requested=%v, want the request kept for the daemon", st.Status, st.CloseRequested)
	}
	// the daemon's next step, which closes whatever stop asked to close
	res, err := livesession.Close(t.Context(), e.cfg, e.dir, "", testBudget)
	if err != nil || res.Status != livesession.StatusClosed {
		t.Fatalf("daemon close: %+v %v", res, err)
	}
	if _, ok := e.srv.ClosedWith(e.st.ConversationID); !ok {
		t.Fatal("the server never saw the close")
	}
	if _, err := os.Stat(filepath.Join(e.dir, "close-requested")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the close request outlived the close: %v", err)
	}
}

// TestDrainAgainstALinkThatNeverAnswersStaysWithinBudget pins the hypothesis
// the outage BDD first raised: a server (or proxy) that accepts the connection
// and never answers must not hold a drain past its budget, or the session's
// one drain slot would be gone for good.
func TestDrainAgainstALinkThatNeverAnswersStaysWithinBudget(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("waits out a hung request (~1s)")
	}
	e := newEnv(t)
	e.spool(lines(0, 2))
	e.srv.Hang(true)
	start := time.Now()
	res, err := livesession.Drain(t.Context(), e.cfg, e.dir, 300*time.Millisecond)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("drain blocked %s past a 300ms budget", elapsed)
	}
	if err == nil || res.Done || res.Acked != 0 {
		t.Fatalf("res=%+v err=%v, want a retryable error with nothing acked", res, err)
	}
	e.srv.Hang(false)
	if res := e.mustDrain(); !res.Done {
		t.Fatalf("drain after the link answered again: %+v", res)
	}
}

// TestCloseThatCannotGetALoginStillRecordsTheRequest: stop's close failed on
// the login (a token refresh that did not answer within the end-hook budget)
// before it ever took the session. The stream must still be remembered as
// asked to close, or the daemon only drains it and never closes it.
func TestCloseThatCannotGetALoginStillRecordsTheRequest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.spool(lines(0, 3))
	noLogin := e.cfg
	noLogin.Token = func(context.Context, string) (string, error) { return "", errors.New("token refresh failed") }

	if res, err := livesession.Close(t.Context(), noLogin, e.dir, "", testBudget); err == nil || res.Done {
		t.Fatalf("close without a login: %+v %v, want a deferred close", res, err)
	}
	if st := e.state(); !st.CloseRequested || st.Status != livesession.StatusStreaming {
		t.Fatalf("after the failed close: status=%s close_requested=%v, want the request kept for the daemon", st.Status, st.CloseRequested)
	}
	res, err := livesession.Close(t.Context(), e.cfg, e.dir, "", testBudget) // the daemon, logged in again
	if err != nil || res.Status != livesession.StatusClosed {
		t.Fatalf("daemon close: %+v %v", res, err)
	}
}

// Failure prevented: a person's session that finalize judged while its stream
// was still open reached SageOx with no verdict, so a trivial one showed in
// teammates' feeds. The verdict waits on this machine for the close, sending
// nothing early.
func TestRecordVerdictOnAnOpenStreamIsCarriedByItsClose(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.spool(lines(0, 3))
	calls := len(e.srv.Calls())

	if err := livesession.RecordVerdict(t.Context(), e.cfg, e.dir, e.st.SessionID, sessionsummary.QualityCategorySkip, testBudget); err != nil {
		t.Fatal(err)
	}
	if n := len(e.srv.Calls()); n != calls {
		t.Fatalf("recording the verdict sent %d requests; the close carries it", n-calls)
	}
	if _, err := livesession.Close(t.Context(), e.cfg, e.dir, "", testBudget); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.srv.ClosedWith(e.st.ConversationID); got.QualityCategory != sessionsummary.QualityCategorySkip {
		t.Fatalf("close carried quality_category %q, want skip", got.QualityCategory)
	}
}

// Failure prevented: a verdict changed a stream it was not for: another
// recording's stream in a reused folder, or one already judged, whose next
// open would carry a different verdict than the one it opened with. Those, a
// person's closed stream finalize could not judge, one held since its close
// (nothing automatic leaves a held session), a folder with no stream and a
// stream that ended unsent are left as they were, with nothing sent.
func TestRecordVerdictLeavesOtherStreamsAlone(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		category string
		setup    func(e *env) (sessionID string)
	}{
		{"no verdict for a person's closed stream", "", func(e *env) string {
			e.spool(lines(0, 1))
			if _, err := livesession.Close(e.t.Context(), e.cfg, e.dir, "", testBudget); err != nil {
				e.t.Fatal(err)
			}
			return e.st.SessionID
		}},
		{"a folder with no stream", sessionsummary.QualityCategorySkip, func(e *env) string {
			e.dir = e.t.TempDir()
			return e.st.SessionID
		}},
		{"another recording's stream", sessionsummary.QualityCategorySkip, func(e *env) string { return sessionid.GenerateSessionID() }},
		{"a closed stream held since", sessionsummary.QualityCategorySkip, func(e *env) string {
			e.spool(lines(0, 1))
			if _, err := livesession.Close(e.t.Context(), e.cfg, e.dir, "", testBudget); err != nil {
				e.t.Fatal(err)
			}
			if err := session.WriteHoldMarker(e.dir, session.HoldManualPublishing, "test"); err != nil {
				e.t.Fatal(err)
			}
			return e.st.SessionID
		}},
		{"a stream already judged", sessionsummary.QualityCategorySkip, func(e *env) string {
			if err := livesession.RecordVerdict(e.t.Context(), e.cfg, e.dir, e.st.SessionID, sessionsummary.QualityCategoryShare, testBudget); err != nil {
				e.t.Fatal(err)
			}
			return e.st.SessionID
		}},
		{"a stream that ended unsent", sessionsummary.QualityCategorySkip, func(e *env) string {
			e.dir = e.t.TempDir()
			id := sessionid.GenerateSessionID()
			if _, err := livesession.Prepare(e.t.Context(), e.cfg, e.dir, livesession.OpenParams{SessionID: id}); err != nil {
				e.t.Fatal(err)
			}
			if res, err := livesession.Close(e.t.Context(), e.cfg, e.dir, "", testBudget); err != nil || res.Status != livesession.StatusEmpty {
				e.t.Fatalf("close of a promptless stream: %+v %v", res, err)
			}
			return id
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			id := tc.setup(e)
			before, _ := livesession.ReadState(e.dir)
			calls := len(e.srv.Calls())

			if err := livesession.RecordVerdict(t.Context(), e.cfg, e.dir, id, tc.category, testBudget); err != nil {
				t.Fatal(err)
			}

			if n := len(e.srv.Calls()); n != calls {
				t.Fatalf("sent %d requests", n-calls)
			}
			if after, _ := livesession.ReadState(e.dir); after != before {
				t.Fatalf("stream changed from %+v to %+v", before, after)
			}
		})
	}
}

// Failure prevented: a brief follow-up in a resumed conversation, judged skip
// on its own, hid the whole conversation from teammates, the earlier part they
// already saw included; or, its reopen refused (a conversation of its own
// again), lost the skip that was its own. A resumed stream's skip is not sent,
// so the earlier verdict stands; its share is sent.
func TestRecordVerdictOfAResumedConversation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name             string
		first, resumed   string
		refused          bool // the server refuses the reopen
		wantEarlier      string
		wantOwnOnRefusal string
	}{
		{"skip", sessionsummary.QualityCategoryShare, sessionsummary.QualityCategorySkip, false, sessionsummary.QualityCategoryShare, ""},
		{"share", "", sessionsummary.QualityCategoryShare, false, sessionsummary.QualityCategoryShare, ""},
		{"skip, reopen refused", sessionsummary.QualityCategoryShare, sessionsummary.QualityCategorySkip, true, sessionsummary.QualityCategoryShare, sessionsummary.QualityCategorySkip},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStopped(t)
			if tc.first != "" {
				if err := livesession.RecordVerdict(t.Context(), s.cfg, s.dir, s.st.SessionID, tc.first, testBudget); err != nil {
					t.Fatal(err)
				}
			}
			s.stop(t)
			dir2 := filepath.Join(s.sessions, "second")
			if err := os.Mkdir(dir2, 0o755); err != nil {
				t.Fatal(err)
			}
			// the recording's own header, which a refused reopen restores
			if err := os.WriteFile(filepath.Join(dir2, "raw.jsonl"), []byte(`{"type":"header","metadata":{"session_id":"second"}}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			second := sessionid.GenerateSessionID()
			if _, err := livesession.PrepareReopen(t.Context(), s.cfg, dir2, livesession.OpenParams{SessionID: second}, s.source(t, s.st.SessionID)); err != nil {
				t.Fatal(err)
			}
			if _, err := livesession.Spool(t.Context(), dir2, withPrompt(lines(10, 11)), livesession.SpoolOptions{}); err != nil {
				t.Fatal(err)
			}
			if tc.refused {
				s.srv.RefuseNextReopen(http.StatusConflict, sessionstream.ReasonInvalidRequest, sessionstream.ActionStop)
			}

			if err := livesession.RecordVerdict(t.Context(), s.cfg, dir2, second, tc.resumed, testBudget); err != nil {
				t.Fatal(err)
			}
			if res, err := livesession.Close(t.Context(), s.cfg, dir2, "", testBudget); err != nil || res.Status != livesession.StatusClosed {
				t.Fatalf("close of the resumed stream: %+v %v", res, err)
			}

			if got := s.srv.Verdict(s.st.ConversationID); got != tc.wantEarlier {
				t.Fatalf("the earlier conversation's verdict on SageOx is %q, want %q", got, tc.wantEarlier)
			}
			if tc.refused {
				own, _ := livesession.ConversationID(second)
				if got := s.srv.Verdict(own); got != tc.wantOwnOnRefusal {
					t.Fatalf("the refused reopen's own conversation's verdict is %q, want %q", got, tc.wantOwnOnRefusal)
				}
			}
		})
	}
}

// Failure prevented: a follow-up still waiting to reopen the conversation it
// continues (its predecessor's close in flight) carried its own skip onto the
// conversation it adopted, hiding the part teammates had already seen; or,
// falling back to a conversation of its own, lost the skip that was its own.
func TestRecordVerdictOfAFollowUpWaitingToReopen(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		adopts       bool // the predecessor's close finishes before the follow-up's
		wantEarlier  string
		wantFollowUp string
	}{
		{"it adopts the earlier conversation", true, sessionsummary.QualityCategoryShare, sessionsummary.QualityCategoryShare},
		{"it falls back to its own", false, sessionsummary.QualityCategoryShare, sessionsummary.QualityCategorySkip},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStopped(t)
			if err := livesession.RecordVerdict(t.Context(), s.cfg, s.dir, s.st.SessionID, sessionsummary.QualityCategoryShare, testBudget); err != nil {
				t.Fatal(err)
			}
			s.closing(t)
			c := s.continueWaiting(t, s.closingSource(t))
			if _, err := livesession.Spool(t.Context(), c.dir, withPrompt(lines(10, 11)), livesession.SpoolOptions{}); err != nil {
				t.Fatal(err)
			}

			if err := livesession.RecordVerdict(t.Context(), s.cfg, c.dir, c.id, sessionsummary.QualityCategorySkip, testBudget); err != nil {
				t.Fatal(err)
			}
			if tc.adopts {
				if _, err := livesession.Close(t.Context(), s.cfg, s.dir, "", testBudget); err != nil {
					t.Fatal(err)
				}
			}
			if res, err := livesession.Close(t.Context(), s.cfg, c.dir, "", testBudget); err != nil || res.Status != livesession.StatusClosed {
				t.Fatalf("close of the follow-up: %+v %v", res, err)
			}
			if !tc.adopts {
				if _, err := livesession.Close(t.Context(), s.cfg, s.dir, "", testBudget); err != nil {
					t.Fatal(err)
				}
			}

			st, _ := livesession.ReadState(c.dir)
			if adopted := st.ConversationID == s.st.ConversationID; adopted != tc.adopts {
				t.Fatalf("precondition: the follow-up adopted the earlier conversation: %t, want %t", adopted, tc.adopts)
			}
			if got := s.srv.Verdict(s.st.ConversationID); got != tc.wantEarlier {
				t.Fatalf("the earlier conversation's verdict on SageOx is %q, want %q", got, tc.wantEarlier)
			}
			if got := s.srv.Verdict(st.ConversationID); got != tc.wantFollowUp {
				t.Fatalf("the follow-up's conversation's verdict on SageOx is %q, want %q", got, tc.wantFollowUp)
			}
		})
	}
}

// Failure prevented: a teammate's stream, judged share, was opened on SageOx
// although the session was held after the daemon last checked: the open that
// a close makes for a stream that never opened ran before the close's own
// hold check. Nothing is sent; the daemon's held-session stop ends it.
func TestCloseOpensNoStreamHeldSinceItWasJudged(t *testing.T) {
	t.Parallel()
	srv := livesessiontest.New(t)
	cfg, dir, id := srv.Config(t), t.TempDir(), sessionid.GenerateSessionID()
	if _, err := livesession.Prepare(t.Context(), cfg, dir, livesession.OpenParams{SessionID: id, AwaitVerdict: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := livesession.Spool(t.Context(), dir, withPrompt(lines(0, 2)), livesession.SpoolOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := livesession.RecordVerdict(t.Context(), cfg, dir, id, sessionsummary.QualityCategoryShare, testBudget); err != nil {
		t.Fatal(err)
	}
	if err := session.WriteHoldMarker(dir, session.HoldManualPublishing, "test"); err != nil {
		t.Fatal(err)
	}

	if _, err := livesession.Close(t.Context(), cfg, dir, "", testBudget); err != nil {
		t.Fatal(err)
	}

	if calls := srv.Calls(); len(calls) != 0 {
		t.Fatalf("a held session sent %d requests: %+v", len(calls), calls)
	}
}

// Failure prevented: the verdict on a person's session that finalize judged
// after its stream closed never reached SageOx, or reached it on every retry,
// or a delete the repeated close heard was ignored and the session published
// later. A closed stream gets the verdict on one repeated close; one deleted
// on SageOx since is held here instead.
func TestRecordVerdictOnAClosedStream(t *testing.T) {
	t.Parallel()
	t.Run("the verdict reaches SageOx once", func(t *testing.T) {
		e := newEnv(t)
		e.spool(lines(0, 2))
		if _, err := livesession.Close(t.Context(), e.cfg, e.dir, "", testBudget); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := livesession.RecordVerdict(t.Context(), e.cfg, e.dir, e.st.SessionID, sessionsummary.QualityCategorySkip, testBudget); err != nil {
				t.Fatal(err)
			}
		}
		if got := e.srv.Verdict(e.st.ConversationID); got != sessionsummary.QualityCategorySkip {
			t.Fatalf("verdict on SageOx %q, want skip", got)
		}
		if n := e.srv.CallsTo("POST", "/close"); n != 2 {
			t.Fatalf("%d closes, want the close and one repeated close", n)
		}
	})
	t.Run("a delete since the close holds the session", func(t *testing.T) {
		e := newEnv(t)
		e.spool(lines(0, 2))
		if _, err := livesession.Close(t.Context(), e.cfg, e.dir, "", testBudget); err != nil {
			t.Fatal(err)
		}
		e.srv.DeleteSession(e.st.ConversationID)
		if err := livesession.RecordVerdict(t.Context(), e.cfg, e.dir, e.st.SessionID, sessionsummary.QualityCategoryShare, testBudget); err != nil {
			t.Fatal(err)
		}
		if !livesession.WasDeletedOnServer(e.dir) || !session.IsHeld(e.dir) {
			t.Fatalf("deleted on server %t, held %t; want both", livesession.WasDeletedOnServer(e.dir), session.IsHeld(e.dir))
		}
	})
}

// Failure prevented: a teammate's session judged skip stayed pending forever,
// kept by every cache prune, or reached SageOx through a later open, close or
// abort. It ends unsent, and stays that way.
func TestRecordVerdictSkipEndsATeammatesStreamUnsent(t *testing.T) {
	t.Parallel()
	srv := livesessiontest.New(t)
	cfg, dir, id := srv.Config(t), t.TempDir(), sessionid.GenerateSessionID()
	if _, err := livesession.Prepare(t.Context(), cfg, dir, livesession.OpenParams{SessionID: id, AwaitVerdict: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := livesession.Spool(t.Context(), dir, withPrompt(lines(0, 2)), livesession.SpoolOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := livesession.RecordVerdict(t.Context(), cfg, dir, id, sessionsummary.QualityCategorySkip, testBudget); err != nil {
		t.Fatal(err)
	}
	if st, err := livesession.ReadState(dir); err != nil || st.Status != livesession.StatusSkipped {
		t.Fatalf("stream %+v %v, want it ended as skipped, so the cache prune removes it", st.Status, err)
	}
	_, _ = livesession.Open(t.Context(), cfg, dir, livesession.OpenParams{SessionID: id})
	_, _ = livesession.Close(t.Context(), cfg, dir, "", testBudget)
	_, _ = livesession.Abort(t.Context(), cfg, dir, testBudget)

	if calls := srv.Calls(); len(calls) != 0 {
		t.Fatalf("a session judged skip sent %d requests: %+v", len(calls), calls)
	}
}

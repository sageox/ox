package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/livesession"
	"github.com/sageox/ox/internal/sessionid"
	"github.com/sageox/ox/pkg/sessionsummary"
)

// newTeammateEnv is newLiveEnv for an AI teammate's recording: its stream waits
// for finalize's verdict, the server admits only an open judged share (as
// api-go does for a teammate), and the session ended, so its close is requested.
func newTeammateEnv(t *testing.T) *liveEnv {
	t.Helper()
	e := newLiveEnv(t)
	if err := os.RemoveAll(e.dir); err != nil { // newLiveEnv's person stream
		t.Fatal(err)
	}
	e.dir = filepath.Join(e.sessionsDir, "2026-03-04T13-41-rip-Oxrip1")
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// hours before any open: the open must carry when the session started
	e.params = livesession.OpenParams{
		SessionID: sessionid.GenerateSessionID(), SessionName: filepath.Base(e.dir), RepoID: "repo_test", Agent: "claude-code",
		StartedAt: time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second), AwaitVerdict: true,
	}
	if _, err := livesession.Prepare(t.Context(), e.cfg, e.dir, e.params); err != nil {
		t.Fatal(err)
	}
	e.srv.AdmitOnlyShared(true)
	e.spool(`{"type":"header","metadata":{"agent_id":"Oxrip1"}}` + "\n" + lineN(1) + lineN(2) + lineN(3))
	if err := livesession.RequestClose(e.dir); err != nil {
		t.Fatal(err)
	}
	return e
}

// Failure prevented: an AI teammate's idle check-in reached SageOx as it
// happened, before ox's quality check could keep it out. Nothing may leave
// this machine before the verdict: no key registration, open, append or
// close, and no summary model run, whether the tick, a drain request or a
// restarted daemon (a crash before finalize) looks at it.
func TestLiveTeammateStreamSendsNothingBeforeItsVerdict(t *testing.T) {
	e := newTeammateEnv(t)
	summarized := 0
	e.live.summarize = func(context.Context, string, livesession.State) string { summarized++; return "# summary" }

	e.live.Tick(t.Context())
	e.live.Drain(t.Context(), e.dir)
	e.live.Wait()
	restarted := NewLiveSessions(slog.New(slog.NewTextHandler(testLogWriter{t}, nil)), e.sessionsDir, e.srv.URL)
	restarted.config = e.live.config
	restarted.summarize = e.live.summarize
	restarted.Tick(t.Context())
	restarted.Wait()

	if calls := e.srv.Calls(); len(calls) != 0 {
		t.Fatalf("a session not yet judged sent %d requests: %+v", len(calls), calls)
	}
	if summarized != 0 {
		t.Fatalf("the summary model ran %d times for a session not yet judged", summarized)
	}
	if st := e.state(); st.Status != livesession.StatusPending || !st.CloseRequested {
		t.Fatalf("status %s, close requested %t; want pending with its close kept for after the verdict", st.Status, st.CloseRequested)
	}
	e.live.mu.Lock()
	_, backingOff := e.live.backoff[canonicalDir(e.dir)]
	e.live.mu.Unlock()
	if backingOff {
		t.Fatal("waiting for the verdict put the session in backoff")
	}
}

// Failure prevented: a teammate's session judged worth sharing never reached
// SageOx, reached it twice, or showed the time it was uploaded as its start.
func TestLiveTeammateStreamJudgedShareUploadsOnce(t *testing.T) {
	e := newTeammateEnv(t)
	e.live.summarize = func(context.Context, string, livesession.State) string { return "# Checked the deploy" }

	if err := e.live.RecordVerdict(t.Context(), e.dir, e.params.SessionID, sessionsummary.QualityCategoryShare); err != nil {
		t.Fatal(err)
	}
	e.live.Tick(t.Context())
	e.live.Wait()
	e.live.Tick(t.Context()) // a later tick finds nothing left to send
	e.live.Wait()

	st := e.state()
	if st.Status != livesession.StatusClosed {
		t.Fatalf("status %s, want closed", st.Status)
	}
	if got, want := e.stored(), e.spooled(); got != want {
		t.Fatalf("server holds %q, want the whole spool %q", got, want)
	}
	if n := len(e.srv.Layers(st.ConversationID)); n != 1 {
		t.Fatalf("%d layers, want the session sent once on one layer", n)
	}
	for i, body := range e.srv.OpenBodies() {
		var open struct {
			QualityCategory string    `json:"quality_category"`
			StartedAt       time.Time `json:"started_at"`
		}
		if err := json.Unmarshal(body, &open); err != nil {
			t.Fatal(err)
		}
		if open.QualityCategory != sessionsummary.QualityCategoryShare || !open.StartedAt.Equal(e.params.StartedAt) {
			t.Fatalf("open %d carried quality_category %q, started_at %s; want share and %s", i, open.QualityCategory, open.StartedAt, e.params.StartedAt)
		}
	}
	closed, ok := e.srv.ClosedWith(st.ConversationID)
	if !ok || closed.QualityCategory != sessionsummary.QualityCategoryShare || closed.Summary != "# Checked the deploy" {
		t.Fatalf("close %+v (seen %t); want one carrying share and the summary", closed, ok)
	}
	if n := e.srv.CallsTo("POST", "/close"); n != 1 {
		t.Fatalf("%d closes, want 1", n)
	}
}

// Failure prevented: a teammate's session judged skip still reached SageOx,
// or every skip left a false alarm: finalize prunes the skipped stream's
// folder with its session, and the tick reported that as a stream gone
// missing (WARN live_session_dir_missing).
func TestLiveTeammateStreamJudgedSkipEndsUnsentAndUnreported(t *testing.T) {
	e := newTeammateEnv(t)
	logs := e.captureLogs()
	e.live.Tick(t.Context())
	e.live.Wait()

	if err := e.live.RecordVerdict(t.Context(), e.dir, e.params.SessionID, sessionsummary.QualityCategorySkip); err != nil {
		t.Fatal(err)
	}
	if st := e.state(); st.Status != livesession.StatusSkipped {
		t.Fatalf("status %s, want skipped", st.Status)
	}
	if agentwork.PruneSessionCache(e.live.logger, e.dir) {
		t.Fatal("the prune kept a skipped stream's files")
	}
	for range 2 {
		e.clock = e.clock.Add(liveTickInterval)
		e.live.Tick(t.Context())
		e.live.Wait()
	}

	if calls := e.srv.Calls(); len(calls) != 0 {
		t.Fatalf("a session judged skip sent %d requests: %+v", len(calls), calls)
	}
	if missing := logs.records(t, "live_session_dir_missing"); len(missing) != 0 {
		t.Fatalf("a pruned skipped stream was reported missing: %v", missing)
	}
}

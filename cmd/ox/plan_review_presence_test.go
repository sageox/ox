package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/plan"
)

const (
	presenceTestPlan     = "pln_0199e7c6-1f2a-7b3c-8d4e-5f6a7b8c9d0e"
	presenceTestRevision = "sha256:95eb8bed00000000000000000000000000000000000000000000000000000000"
)

// fakePresence is a presence service for one plan as
// docs/specs/plan-review-presence.md describes it: it names each connection
// from the token it joined with, relays every join and move to the room, and
// says leave when a stream ends. Like a plain pub/sub it also tells each
// connection about itself, which a client must ignore. Browser tests reach it
// with the token in ?access_token=, since an EventSource sends no headers.
type fakePresence struct {
	plan   string
	people map[string]fakePerson // by token
	mux    *http.ServeMux

	mu         sync.Mutex
	refuse     int       // answer every join with this status, when set
	refuseSel  bool      // refuse every move carrying sel, as a service from before selections does
	throttle   int       // answer this many next moves with 429, as a service over its move rate does
	retryAfter string    // Retry-After header on a throttled answer, when set
	requests   int       // move requests received, answered or not
	refused    int       // moves refused for carrying sel
	refusedAt  time.Time // when the last of them came
	conns      map[string]*fakeConn
	seq        int
	joins      int
	moves      []fakeMove

	// refuseStamp refuses every pointer carrying t or trail, as a service
	// from before stamps that refuses fields it does not know does
	refuseStamp    bool
	refusedStamped int // moves refused for a stamp
}

type fakePerson struct{ name, user string }

type fakeConn struct {
	id, token, revision string
	who                 fakePerson
	at, sel             json.RawMessage // sel is nil while nothing is selected
	out                 chan string
	kill                chan struct{}
}

type fakeMove struct {
	conn string
	at   string
	sel  string // "" when the move carried no sel
	when time.Time
}

// newFakePresence serves a fakePresence for plan and returns it with its base URL.
func newFakePresence(t *testing.T, plan string, people map[string]fakePerson) (*fakePresence, string) {
	t.Helper()
	f := fakePresenceFor(plan, people)
	srv := httptest.NewServer(f.mux)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

// fakePresenceFor is a fakePresence for plan, for a test to serve.
func fakePresenceFor(plan string, people map[string]fakePerson) *fakePresence {
	f := &fakePresence{plan: plan, people: people, conns: map[string]*fakeConn{}, mux: http.NewServeMux()}
	f.mux.HandleFunc("GET /api/v1/plans/{plan}/presence", f.join)
	f.mux.HandleFunc("POST /api/v1/plans/{plan}/presence/{conn}", f.move)
	return f
}

func fakeBearer(r *http.Request) string {
	if t := r.URL.Query().Get("access_token"); t != "" {
		return t
	}
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func (c *fakeConn) peer() map[string]any {
	p := map[string]any{"id": c.id, "name": c.who.name, "user": c.who.user, "revision": c.revision, "at": c.at}
	if c.sel != nil {
		p["sel"] = c.sel
	}
	return p
}

// broadcast queues an event for every connection; f.mu is held.
func (f *fakePresence) broadcast(name string, v any) {
	b, _ := json.Marshal(v)
	for _, c := range f.conns {
		select {
		case c.out <- "event: " + name + "\ndata: " + string(b) + "\n\n":
		default:
		}
	}
}

func (f *fakePresence) join(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.joins++
	refuse := f.refuse
	who, ok := f.people[fakeBearer(r)]
	f.mu.Unlock()
	switch {
	case refuse != 0:
		http.Error(w, "refused", refuse)
		return
	case !ok:
		http.Error(w, "who are you", http.StatusUnauthorized)
		return
	case r.PathValue("plan") != f.plan:
		http.NotFound(w, r)
		return
	case !presenceRevisionRE.MatchString(r.URL.Query().Get("revision")):
		http.Error(w, "revision", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	f.mu.Lock()
	f.seq++
	c := &fakeConn{id: fmt.Sprintf("conn-%d", f.seq), token: fakeBearer(r), revision: r.URL.Query().Get("revision"), who: who,
		at: json.RawMessage("null"), out: make(chan string, 64), kill: make(chan struct{})}
	f.conns[c.id] = c
	peers := []map[string]any{}
	for _, o := range f.conns {
		peers = append(peers, o.peer())
	}
	welcome, _ := json.Marshal(map[string]any{"self": c.id, "peers": peers})
	f.broadcast("peer", c.peer())
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.conns, c.id)
		f.broadcast("leave", map[string]string{"id": c.id})
		f.mu.Unlock()
	}()
	fmt.Fprint(w, "event: welcome\ndata: "+string(welcome)+"\n\n")
	w.(http.Flusher).Flush()
	for {
		select {
		case s := <-c.out:
			fmt.Fprint(w, s)
			w.(http.Flusher).Flush()
		case <-c.kill:
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (f *fakePresence) move(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	c := f.conns[r.PathValue("conn")]
	if c == nil {
		http.NotFound(w, r)
		return
	}
	if fakeBearer(r) != c.token {
		http.Error(w, "not yours", http.StatusForbidden)
		return
	}
	var body struct {
		At  json.RawMessage `json:"at"`
		Sel json.RawMessage `json:"sel"`
	}
	if json.NewDecoder(r.Body).Decode(&body) != nil || body.At == nil {
		http.Error(w, "at", http.StatusBadRequest)
		return
	}
	var stamp struct {
		T     json.RawMessage `json:"t"`
		Trail json.RawMessage `json:"trail"`
	}
	if f.refuseStamp && json.Unmarshal(body.At, &stamp) == nil && (stamp.T != nil || stamp.Trail != nil) {
		f.refusedStamped++
		http.Error(w, `invalid request body: json: unknown field "t"`, http.StatusBadRequest)
		return
	}
	if f.throttle > 0 {
		f.throttle--
		if f.retryAfter != "" {
			w.Header().Set("Retry-After", f.retryAfter)
		}
		http.Error(w, "rate limit", http.StatusTooManyRequests)
		return
	}
	if f.refuseSel && body.Sel != nil {
		f.refused++
		f.refusedAt = time.Now()
		http.Error(w, `invalid request body: json: unknown field "sel"`, http.StatusBadRequest)
		return
	}
	// a move is the connection's whole state: one without sel clears it
	c.at, c.sel = body.At, body.Sel
	if string(c.sel) == "null" {
		c.sel = nil
	}
	f.moves = append(f.moves, fakeMove{c.id, string(body.At), string(body.Sel), time.Now()})
	f.broadcast("peer", c.peer())
	w.WriteHeader(http.StatusNoContent)
}

// drop ends conn's stream as a dropped connection would.
func (f *fakePresence) drop(conn string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.conns[conn]; c != nil {
		close(c.kill)
	}
}

func (f *fakePresence) count() (joins int, moves []fakeMove) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.joins, append([]fakeMove(nil), f.moves...)
}

type sseEvent struct {
	name string
	data map[string]any
	raw  string
}

// sseStream reads the event stream at url into a channel until the test ends
// or stop is called.
func sseStream(t *testing.T, url, token string) (events <-chan sseEvent, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	ch := make(chan sseEvent, 64)
	go func() {
		defer resp.Body.Close()
		_ = readSSE(resp.Body, func(name string, data []byte) {
			var m map[string]any
			_ = json.Unmarshal(data, &m)
			ch <- sseEvent{name, m, string(data)}
		})
		close(ch)
	}()
	return ch, cancel
}

// nextEvent returns the first event on ch that want accepts, failing the test
// after a few seconds.
func nextEvent(t *testing.T, ch <-chan sseEvent, what string, want func(sseEvent) bool) sseEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				t.Fatalf("stream ended before %s", what)
			}
			if want(e) {
				return e
			}
		case <-deadline:
			t.Fatalf("no %s within 5s", what)
		}
	}
}

// presenceOf picks the page's presence events of one type.
func presenceOf(typ string) func(sseEvent) bool {
	return func(e sseEvent) bool { return e.name == "presence" && e.data["type"] == typ }
}

// presenceReview serves the live review handler with a bridge that joins the
// room at base as the holder of token, and returns its live-reload broadcaster.
func presenceReview(t *testing.T, base, token string) (*httptest.Server, *broadcaster) {
	t.Helper()
	b := &presenceBridge{base: base, planID: presenceTestPlan, tabs: map[string]*presenceTab{},
		token: func(context.Context, bool) (string, error) { return token, nil }}
	bc := newBroadcaster()
	h := liveReviewHandlerWithActivity("", "p", t.TempDir(), "http://x", "secret", bc, make(chan int, 8), make(chan struct{}, 1), nil, b)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, bc
}

func pageEvents(t *testing.T, review, key string) (<-chan sseEvent, func()) {
	t.Helper()
	return sseStream(t, review+"/events?t=secret&rev="+presenceTestRevision+"&k="+key, "")
}

func pointerPOST(t *testing.T, review, key, at string) int {
	t.Helper()
	return reviewPOST(t, review+"/presence", "secret", `{"key":"`+key+`","at":`+at+`}`)
}

func roomURL(base string) string {
	return base + "/api/v1/plans/" + presenceTestPlan + "/presence"
}

// --- A. The room, both ways ---

// TestReviewLoop_PresenceRelaysTheRoomBothWays joins a local review page and
// a hosted viewer to one plan's room. Each hears the other join, move, select
// words and leave, a second tab of the viewer's is a connection of its own,
// the page's moves reach the room under the name the service stamped from the
// user's login, and live reloads still reach the page on the stream it shares.
// Failure prevented: a local reviewer and a hosted one never see each other
// or each other's selections, a page can name itself whatever it likes, a
// move with nothing selected carries a sel a service from before selections
// refuses, closing one tab drops another's cursor or a closed tab leaves a
// ghost, or presence breaks live reload.
func TestReviewLoop_PresenceRelaysTheRoomBothWays(t *testing.T) {
	fake, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-devon": {"Devon", "u-devon"}, "tok-avery": {"Avery", "u-avery"}})
	review, bc := presenceReview(t, base, "tok-devon")
	from := func(name string) func(sseEvent) bool {
		return func(e sseEvent) bool { return e.name == "peer" && e.data["name"] == name }
	}

	avery, _ := sseStream(t, roomURL(base)+"?revision="+presenceTestRevision, "tok-avery")
	nextEvent(t, avery, "Avery's welcome", func(e sseEvent) bool { return e.name == "welcome" })

	page, closePage := pageEvents(t, review.URL, "page-devon-1")
	w := nextEvent(t, page, "the page's welcome", presenceOf("welcome"))
	self, _ := w.data["self"].(string)
	if !strings.Contains(fmt.Sprint(w.data["peers"]), "name:Avery") {
		t.Fatalf("the page must be told who is already here: %v", w.data)
	}
	joined := nextEvent(t, avery, "Devon joining", from("Devon"))
	if joined.data["id"] != self || joined.data["at"] != nil {
		t.Fatalf("the room must hear the page join as the signed-in user, pointing nowhere yet: %v", joined.data)
	}

	sel := `{"start":{"anchor":"h1234abcd","text":3},"end":{"anchor":"h5678abcd","nth":0,"of":2,"text":9}}`
	if code := reviewPOST(t, review.URL+"/presence", "secret", `{"key":"page-devon-1","at":{"anchor":"h1234abcd","path":[1],"x":0.5,"y":0.25,"text":7},"sel":`+sel+`}`); code != http.StatusNoContent {
		t.Fatalf("a well-formed pointer and selection: HTTP %d", code)
	}
	moved := nextEvent(t, avery, "Devon's pointer", func(e sseEvent) bool { return from("Devon")(e) && e.data["at"] != nil })
	if at := moved.data["at"].(map[string]any); at["anchor"] != "h1234abcd" || at["text"] != float64(7) {
		t.Fatalf("the room must get the page's pointer under the service's name: %v", moved.data)
	}
	if got, _ := json.Marshal(moved.data["sel"]); !jsonEqual(t, string(got), sel) {
		t.Fatalf("the room must get the page's selection with its pointer: %v", moved.data)
	}
	// letting go of the words: a pointer-only move, byte for byte as before selections
	if code := pointerPOST(t, review.URL, "page-devon-1", `{"anchor":"h1234abcd","x":0.5,"y":0.5}`); code != http.StatusNoContent {
		t.Fatalf("a pointer with nothing selected: HTTP %d", code)
	}
	cleared := nextEvent(t, avery, "Devon letting go of the words", func(e sseEvent) bool { return from("Devon")(e) && e.data["sel"] == nil })
	if _, moves := fake.count(); moves[len(moves)-1].sel != "" {
		t.Fatalf("a move with nothing selected must carry no sel: %+v", moves[len(moves)-1])
	} else if cleared.data["at"] == nil {
		t.Fatalf("letting go of the words keeps the pointer: %v", cleared.data)
	}

	averySel := `{"start":{"anchor":"hfeedbeef","text":0},"end":{"anchor":"hfeedbeef","text":4}}`
	req, _ := http.NewRequest(http.MethodPost, roomURL(base)+"/"+peerID(t, fake, "Avery"), strings.NewReader(`{"at":{"anchor":"hfeedbeef","x":0.1,"y":0.9},"sel":`+averySel+`}`))
	req.Header.Set("Authorization", "Bearer tok-avery")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("Avery's move: %v %v", resp, err)
	}
	seen := nextEvent(t, page, "Avery's pointer", func(e sseEvent) bool {
		p, _ := e.data["peer"].(map[string]any)
		return presenceOf("peer")(e) && p["name"] == "Avery" && p["at"] != nil
	})
	p := seen.data["peer"].(map[string]any)
	if p["at"].(map[string]any)["anchor"] != "hfeedbeef" {
		t.Fatalf("the page must hear the hosted viewer's pointer: %v", seen.data)
	}
	if got, _ := json.Marshal(p["sel"]); !jsonEqual(t, string(got), averySel) {
		t.Fatalf("the page must hear the hosted viewer's selection: %v", seen.data)
	}

	bc.broadcast()
	nextEvent(t, page, "a live reload on the stream presence shares", func(e sseEvent) bool { return e.name == "" && e.raw == "reload" })

	avery2, closeAvery2 := sseStream(t, roomURL(base)+"?revision="+presenceTestRevision, "tok-avery")
	second, _ := nextEvent(t, avery2, "Avery's second welcome", func(e sseEvent) bool { return e.name == "welcome" }).data["self"].(string)
	nextEvent(t, page, "Avery's second tab joining", func(e sseEvent) bool {
		p, _ := e.data["peer"].(map[string]any)
		return presenceOf("peer")(e) && p["id"] == second
	})
	closeAvery2()
	if gone := nextEvent(t, page, "Avery's second tab leaving", presenceOf("leave")); gone.data["id"] != second {
		t.Fatalf("closing one tab must leave only its own connection: %v", gone.data)
	}

	closePage()
	nextEvent(t, avery, "closing the page leaving the room", func(e sseEvent) bool { return e.name == "leave" && e.data["id"] == self })
}

// stamped is a pointer over h1234abcd carrying the stamp fields given, as
// JSON members without braces.
func stamped(fields string) string {
	return `{"anchor":"h1234abcd","x":0.5,"y":0.5,` + fields + `}`
}

// trailOf is a well-formed trail of n samples.
func trailOf(n int) string {
	samples := make([]string, n)
	for i := range samples {
		samples[i] = fmt.Sprintf("[0.1,0.5,%d]", (n-i)*20)
	}
	return "[" + strings.Join(samples, ",") + "]"
}

// TestReviewLoop_PresenceRelaysStamps sends a stamped pointer each way
// between a local review page and a hosted viewer: the page's to the room,
// and the viewer's to the page, once well formed and once not.
// Failure prevented: the review server refuses, reshapes or drops a stamp
// (t and trail inside at), so pointers between a local reviewer and a hosted
// one hop between sends instead of playing back; or a service that relays a
// malformed stamp costs the page a peer's cursor instead of its playback.
func TestReviewLoop_PresenceRelaysStamps(t *testing.T) {
	fake, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-devon": {"Devon", "u-devon"}, "tok-avery": {"Avery", "u-avery"}})
	review, _ := presenceReview(t, base, "tok-devon")
	avery, _ := sseStream(t, roomURL(base)+"?revision="+presenceTestRevision, "tok-avery")
	nextEvent(t, avery, "Avery's welcome", func(e sseEvent) bool { return e.name == "welcome" })
	page, _ := pageEvents(t, review.URL, "page-devon-1")
	nextEvent(t, page, "the page's welcome", presenceOf("welcome"))

	// x and y of a sample are not range-checked: they are fractions of the
	// element under the pointer, as at's own are, and the receiver decides
	mine := stamped(`"t":1734300000123.4,"trail":[[0.1,0.5,60],[-0.25,1.5,40],[0.4,0.5,20]]`)
	if code := pointerPOST(t, review.URL, "page-devon-1", mine); code != http.StatusNoContent {
		t.Fatalf("a stamped pointer: HTTP %d", code)
	}
	waitFor(t, "the stamped pointer to reach the room", func() bool { _, m := fake.count(); return len(m) == 1 })
	if _, moves := fake.count(); !jsonEqual(t, moves[0].at, mine) {
		t.Fatalf("the room must get the page's stamp as it was sent:\n got %s\nwant %s", moves[0].at, mine)
	}
	// and with the stamp gone, the next move carries none
	if code := pointerPOST(t, review.URL, "page-devon-1", stamped(`"text":3`)); code != http.StatusNoContent {
		t.Fatalf("an unstamped pointer: HTTP %d", code)
	}
	waitFor(t, "the unstamped pointer to reach the room", func() bool {
		_, m := fake.count()
		return len(m) == 2 && !strings.Contains(m[1].at, `"t"`) && !strings.Contains(m[1].at, "trail")
	})

	averyMoves := func(at string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, roomURL(base)+"/"+peerID(t, fake, "Avery"), strings.NewReader(`{"at":`+at+`}`))
		req.Header.Set("Authorization", "Bearer tok-avery")
		if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
			t.Fatalf("Avery's move: %v %v", resp, err)
		}
		seen := nextEvent(t, page, "Avery's pointer", func(e sseEvent) bool {
			p, _ := e.data["peer"].(map[string]any)
			return presenceOf("peer")(e) && p["name"] == "Avery" && p["at"] != nil
		})
		return seen.data["peer"].(map[string]any)["at"].(map[string]any)
	}
	theirs := stamped(`"t":88.5,"trail":[[0.2,0.5,30]]`)
	if got, _ := json.Marshal(averyMoves(theirs)); !jsonEqual(t, string(got), theirs) {
		t.Fatalf("the page must hear the hosted viewer's stamp as it was sent:\n got %s\nwant %s", got, theirs)
	}
	at := averyMoves(stamped(`"t":90,"trail":[[0.2,0.5,0]]`))
	if _, ok := at["t"]; ok || at["trail"] != nil || at["anchor"] != "h1234abcd" {
		t.Fatalf("a malformed stamp must cost the peer its playback, not its pointer: %v", at)
	}
}

// jsonEqual reports whether two JSON documents hold the same value.
func jsonEqual(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		t.Fatalf("not JSON: %s / %s", a, b)
	}
	return reflect.DeepEqual(x, y)
}

// peerID is the fake's connection id for the named person.
func peerID(t *testing.T, f *fakePresence, name string) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, c := range f.conns {
		if c.who.name == name {
			return id
		}
	}
	t.Fatalf("%s is not in the room", name)
	return ""
}

// --- B. What a page may send ---

// TestReviewLoop_PresenceMovesAreCheckedAndScoped sends /presence everything
// but a well-formed pointer and selection for a connected page.
// Failure prevented: the review server forwards whatever the page posts to
// the user's account upstream (a name, a note, the selected words, an
// unbounded blob), or a caller without the review token moves the user's
// pointer.
func TestReviewLoop_PresenceMovesAreCheckedAndScoped(t *testing.T) {
	if testing.Short() {
		t.Skip("short: closing the oversized request's connection waits net/http's 500 ms")
	}
	fake, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-devon": {"Devon", "u-devon"}})
	review, _ := presenceReview(t, base, "tok-devon")
	page, _ := pageEvents(t, review.URL, "page-devon-1")
	nextEvent(t, page, "the page's welcome", presenceOf("welcome"))

	good := `{"anchor":"h1234abcd","x":0.5,"y":0.5}`
	for name, c := range map[string]struct {
		token, body string
		want        int
	}{
		"no review token":   {"", `{"key":"page-devon-1","at":` + good + `}`, http.StatusForbidden},
		"a name of its own": {"secret", `{"key":"page-devon-1","at":` + good + `,"name":"Mallory"}`, http.StatusBadRequest},
		"a field in at":     {"secret", `{"key":"page-devon-1","at":{"anchor":"h1234abcd","x":0.5,"y":0.5,"note":"hi"}}`, http.StatusBadRequest},
		"off the element":   {"secret", `{"key":"page-devon-1","at":{"anchor":"h1234abcd","x":2,"y":0.5}}`, http.StatusBadRequest},
		"a trail with no t": {"secret", `{"key":"page-devon-1","at":` + stamped(`"trail":[[0.1,0.5,40]]`) + `}`, http.StatusBadRequest},
		"a t of words":      {"secret", `{"key":"page-devon-1","at":` + stamped(`"t":"soon"`) + `}`, http.StatusBadRequest},
		"a null t":          {"secret", `{"key":"page-devon-1","at":` + stamped(`"t":null,"trail":[]`) + `}`, http.StatusBadRequest},
		"a trail of words":  {"secret", `{"key":"page-devon-1","at":` + stamped(`"t":1,"trail":"left"`) + `}`, http.StatusBadRequest},
		"a short sample":    {"secret", `{"key":"page-devon-1","at":` + stamped(`"t":1,"trail":[[0.1,0.5]]`) + `}`, http.StatusBadRequest},
		"a long sample":     {"secret", `{"key":"page-devon-1","at":` + stamped(`"t":1,"trail":[[0.1,0.5,40,7]]`) + `}`, http.StatusBadRequest},
		"a hole in one":     {"secret", `{"key":"page-devon-1","at":` + stamped(`"t":1,"trail":[[0.1,null,40]]`) + `}`, http.StatusBadRequest},
		"a sample now":      {"secret", `{"key":"page-devon-1","at":` + stamped(`"t":1,"trail":[[0.1,0.5,0]]`) + `}`, http.StatusBadRequest},
		"a sample too old":  {"secret", `{"key":"page-devon-1","at":` + stamped(`"t":1,"trail":[[0.1,0.5,1000.5]]`) + `}`, http.StatusBadRequest},
		"too long a trail":  {"secret", `{"key":"page-devon-1","at":` + stamped(`"t":1,"trail":`+trailOf(presenceTrailMax+1)) + `}`, http.StatusBadRequest},
		"words in sel":      {"secret", `{"key":"page-devon-1","at":null,"sel":{"start":{"anchor":"h1234abcd","text":0},"end":{"anchor":"h1234abcd","text":4},"quote":"retry"}}`, http.StatusBadRequest},
		"half a selection":  {"secret", `{"key":"page-devon-1","at":null,"sel":{"start":{"anchor":"h1234abcd","text":0}}}`, http.StatusBadRequest},
		"no open stream":    {"secret", `{"key":"page-avery-9","at":` + good + `}`, http.StatusNotFound},
		"too large":         {"secret", `{"key":"` + strings.Repeat("x", 5000) + `","at":` + good + `}`, http.StatusBadRequest},
	} {
		if got := reviewPOST(t, review.URL+"/presence", c.token, c.body); got != c.want {
			t.Errorf("%s: HTTP %d, want %d", name, got, c.want)
		}
	}
	if resp, err := http.Get(review.URL + "/presence"); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET /presence must be refused: %v %v", resp, err)
	}
	if got := pointerPOST(t, review.URL, "page-devon-1", "null"); got != http.StatusNoContent {
		t.Fatalf("the pointer leaving the plan: HTTP %d", got)
	}
	waitFor(t, "the pointer leaving the plan to reach the room", func() bool { _, m := fake.count(); return len(m) == 1 && m[0].at == "null" })
	if _, moves := fake.count(); len(moves) != 1 {
		t.Fatalf("only the well-formed pointer may reach the room: %v", moves)
	}

	// a review server with no bridge (no login) has no presence to move
	bare := httptest.NewServer(liveReviewHandler("", "p", t.TempDir(), "http://x", "secret", newBroadcaster(), make(chan int, 1), make(chan struct{}, 1)))
	t.Cleanup(bare.Close)
	if got := pointerPOST(t, bare.URL, "page-devon-1", good); got != http.StatusNotFound {
		t.Fatalf("no presence: HTTP %d", got)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func setPresenceTimings(t *testing.T, first, refused, silence time.Duration) {
	t.Helper()
	prev := [4]time.Duration{presenceRetryFirst, presenceRetryRefused, presenceSilence, presenceMoveEvery}
	presenceRetryFirst, presenceRetryRefused, presenceSilence, presenceMoveEvery = first, refused, silence, 10*time.Millisecond
	t.Cleanup(func() {
		presenceRetryFirst, presenceRetryRefused, presenceSilence, presenceMoveEvery = prev[0], prev[1], prev[2], prev[3]
	})
}

// --- C. Lifecycle ---

// TestPresenceBridge_RejoinSendsOnlyTheCurrentPointer drops the page's
// connection, keeps the service down while the pointer moves three times,
// and brings it back.
// Failure prevented: a reconnect replays a queued cursor trail into the
// room, a dropped connection is never rejoined, or the page is not told its
// peers are gone while it is disconnected.
func TestPresenceBridge_RejoinSendsOnlyTheCurrentPointer(t *testing.T) {
	setPresenceTimings(t, 20*time.Millisecond, time.Hour, time.Hour)
	fake, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-devon": {"Devon", "u-devon"}})
	review, _ := presenceReview(t, base, "tok-devon")
	page, _ := pageEvents(t, review.URL, "page-devon-1")
	first := nextEvent(t, page, "the page's welcome", presenceOf("welcome")).data["self"].(string)

	fake.mu.Lock()
	fake.refuse = http.StatusServiceUnavailable
	fake.mu.Unlock()
	fake.drop(first)
	nextEvent(t, page, "the page told it lost the room", presenceOf("lost"))
	for i := 1; i <= 3; i++ {
		if got := pointerPOST(t, review.URL, "page-devon-1", fmt.Sprintf(`{"anchor":"h1234abcd","x":0.%d,"y":0.5}`, i)); got != http.StatusNoContent {
			t.Fatalf("move %d while disconnected: HTTP %d", i, got)
		}
	}
	fake.mu.Lock()
	fake.refuse = 0
	fake.mu.Unlock()
	again := nextEvent(t, page, "the page's second welcome", presenceOf("welcome")).data["self"].(string)
	if again == first {
		t.Fatalf("a rejoin is a new connection: %s", again)
	}
	time.Sleep(50 * time.Millisecond) // several send intervals: any queued trail would be out by now
	if _, moves := fake.count(); len(moves) != 0 {
		t.Fatalf("nothing moved while disconnected may reach the room on rejoin: %v", moves)
	}
	// the page says where its pointer is now, as it does on every welcome
	current := `{"anchor":"h1234abcd","x":0.3,"y":0.5}`
	pointerPOST(t, review.URL, "page-devon-1", current)
	waitFor(t, "the current pointer", func() bool { _, m := fake.count(); return len(m) == 1 })
	if _, moves := fake.count(); moves[0].conn != again || moves[0].at != current {
		t.Fatalf("the rejoined connection must get the current pointer, once: %v", moves)
	}
}

// pausedBridge joins a page to a fake service that answers the next move with
// 429 and the given Retry-After ("" for none). Waits are not slept: each one is
// reported on waits and held until the test sends on release.
func pausedBridge(t *testing.T, retryAfter string) (fake *fakePresence, reviewURL string, waits chan time.Duration, release chan struct{}) {
	t.Helper()
	setPresenceTimings(t, 20*time.Millisecond, time.Hour, time.Hour)
	waits, release = make(chan time.Duration, 8), make(chan struct{}, 8)
	prevWait, prevJitter := presenceWait, presenceJitter
	presenceJitter = func() float64 { return 0 }
	presenceWait = func(ctx context.Context, d time.Duration) bool {
		waits <- d
		select {
		case <-ctx.Done():
			return false
		case <-release:
			return true
		}
	}
	t.Cleanup(func() { presenceWait, presenceJitter = prevWait, prevJitter })
	fake, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-devon": {"Devon", "u-devon"}})
	fake.mu.Lock()
	fake.throttle, fake.retryAfter = 1, retryAfter
	fake.mu.Unlock()
	review, _ := presenceReview(t, base, "tok-devon")
	page, _ := pageEvents(t, review.URL, "page-devon-1")
	nextEvent(t, page, "the page's welcome", presenceOf("welcome"))
	return fake, review.URL, waits, release
}

func nextWait(t *testing.T, waits chan time.Duration) time.Duration {
	t.Helper()
	select {
	case d := <-waits:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the pause to begin")
		return 0
	}
}

// TestPresenceBridge_ThrottledMovePausesThenSendsOnlyTheLatestPlace moves the
// pointer, is told 429 with Retry-After 2, and moves it twice more.
// Failure prevented: a refused move is resent on the next tick, and the edge,
// which counts blocked requests too, keeps a whole office locked out.
func TestPresenceBridge_ThrottledMovePausesThenSendsOnlyTheLatestPlace(t *testing.T) {
	fake, review, waits, release := pausedBridge(t, "2")
	pointerPOST(t, review, "page-devon-1", `{"anchor":"h1234abcd","x":0.1,"y":0.5}`)
	if got := nextWait(t, waits); got != 2*time.Second {
		t.Fatalf("pause = %v, want 2s", got)
	}
	pointerPOST(t, review, "page-devon-1", `{"anchor":"h1234abcd","x":0.2,"y":0.5}`)
	last := `{"anchor":"h1234abcd","x":0.3,"y":0.5}`
	pointerPOST(t, review, "page-devon-1", last)
	time.Sleep(10 * presenceMoveEvery) // many send intervals: nothing may go out in the pause
	fake.mu.Lock()
	requests := fake.requests
	fake.mu.Unlock()
	if requests != 1 {
		t.Fatalf("no move request may be sent during the pause: %d requests", requests)
	}
	release <- struct{}{}
	waitFor(t, "the latest place after the pause", func() bool {
		_, m := fake.count()
		return len(m) == 1 && m[0].at == last
	})
	time.Sleep(5 * presenceMoveEvery)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.requests != 2 {
		t.Fatalf("one throttled move and one latest place: %d requests", fake.requests)
	}
}

// TestPresenceBridge_ThrottleWithoutRetryAfterPausesTenSeconds checks the
// default wait, and that a withdrawal made in the pause is what is sent after.
func TestPresenceBridge_ThrottleWithoutRetryAfterPausesTenSeconds(t *testing.T) {
	fake, review, waits, release := pausedBridge(t, "")
	pointerPOST(t, review, "page-devon-1", `{"anchor":"h1234abcd","x":0.1,"y":0.5}`)
	if got := nextWait(t, waits); got != 10*time.Second {
		t.Fatalf("pause = %v, want 10s", got)
	}
	pointerPOST(t, review, "page-devon-1", `null`)
	release <- struct{}{}
	waitFor(t, "the withdrawal after the pause", func() bool {
		_, m := fake.count()
		return len(m) == 1 && m[0].at == "null"
	})
}

// TestPresenceBridge_ClosedReviewEndsThePause: a pause must not outlive the page.
func TestPresenceBridge_ClosedReviewEndsThePause(t *testing.T) {
	_, review, waits, _ := pausedBridge(t, "60")
	pointerPOST(t, review, "page-devon-1", `{"anchor":"h1234abcd","x":0.1,"y":0.5}`)
	nextWait(t, waits)
	// the review server is closed by t.Cleanup; a pause that ignored ctx would
	// hang the bridge's shutdown and fail the test run by timeout
}

// The real pause, which the bridge tests replace: it waits out its duration,
// and gives up as soon as the review ends.
func TestPresenceWait(t *testing.T) {
	const pause = 50 * time.Millisecond
	start := time.Now()
	if !presenceWait(context.Background(), pause) {
		t.Fatal("a pause that ran its course reported the review ended")
	}
	// a pause that ends early resends into the service's wait and keeps the office over budget
	if waited := time.Since(start); waited < pause {
		t.Fatalf("a %s pause returned after %s", pause, waited)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	if presenceWait(ctx, time.Minute) {
		t.Fatal("a pause in an ended review reported it ran its course")
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("a pause in an ended review waited %s", waited)
	}
}

func TestPresenceThrottleIsTheThrottledError(t *testing.T) {
	err := error(&presenceThrottle{retryAfter: time.Second})
	if !errors.Is(err, errPresenceMoveThrottled) || err.Error() != errPresenceMoveThrottled.Error() {
		t.Fatalf("throttle error = %q, want it to be %q", err, errPresenceMoveThrottled)
	}
}

func TestThrottleWait(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name, header string
		jitter       float64
		want         time.Duration
	}{
		{"seconds", "2", 0, 2 * time.Second},
		{"absent", "", 0, 10 * time.Second},
		{"garbage", "soon", 0, 10 * time.Second},
		{"huge clamps to 120s", "99999", 0, 120 * time.Second},
		{"past 32 bits clamps to 120s", "4294967296", 0, 120 * time.Second},
		{"past 64 bits clamps to 120s", "99999999999999999999999", 0, 120 * time.Second},
		{"zero clamps to 1s", "0", 0, time.Second},
		{"http date", now.Add(30 * time.Second).UTC().Format(http.TimeFormat), 0, 30 * time.Second},
		{"past http date clamps to 1s", now.Add(-time.Hour).UTC().Format(http.TimeFormat), 0, time.Second},
		{"jitter adds up to 20%", "10", 0.5, 11 * time.Second},
		{"jitter on the clamp", "99999", 0.99999, 144 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prev := presenceJitter
			presenceJitter = func() float64 { return tt.jitter }
			t.Cleanup(func() { presenceJitter = prev })
			got := throttleWait(parseRetryAfter(tt.header, now))
			if diff := got - tt.want; diff < -time.Millisecond || diff > time.Millisecond {
				t.Fatalf("wait = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestPresenceBridge_SelectionsFallBackOnAnOlderService selects words on a
// page whose room is served by a service that refuses every move carrying
// sel, as one from before selections does.
// Failure prevented: a newer ox against an older service loses the reviewer's
// pointer for as long as words are selected, or resends it faster than the
// service's move rate allows.
func TestPresenceBridge_SelectionsFallBackOnAnOlderService(t *testing.T) {
	setPresenceTimings(t, 20*time.Millisecond, time.Hour, time.Hour)
	fake, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-devon": {"Devon", "u-devon"}})
	fake.mu.Lock()
	fake.refuseSel = true
	fake.mu.Unlock()
	review, _ := presenceReview(t, base, "tok-devon")
	page, _ := pageEvents(t, review.URL, "page-devon-1")
	nextEvent(t, page, "the page's welcome", presenceOf("welcome"))

	sel := `{"start":{"anchor":"h1234abcd","text":0},"end":{"anchor":"h1234abcd","text":4}}`
	for i := 1; i <= 2; i++ {
		at := fmt.Sprintf(`{"anchor":"h1234abcd","x":0.%d,"y":0.5}`, i)
		if code := reviewPOST(t, review.URL+"/presence", "secret", `{"key":"page-devon-1","at":`+at+`,"sel":`+sel+`}`); code != http.StatusNoContent {
			t.Fatalf("move %d with words selected: HTTP %d", i, code)
		}
		waitFor(t, fmt.Sprintf("pointer %d in the room with words selected", i), func() bool {
			_, m := fake.count()
			return len(m) == i && m[i-1].at == at && m[i-1].sel == ""
		})
	}
	_, moves := fake.count()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.refused != 1 {
		t.Fatalf("an older service must be offered a selection once per connection, then sent pointers alone: %d refused", fake.refused)
	}
	if gap := moves[0].when.Sub(fake.refusedAt); gap < presenceMoveEvery {
		t.Fatalf("the pointer resent %v after the refused move; moves are at least %v apart", gap, presenceMoveEvery)
	}
}

// TestPresenceBridge_StampsFallBackOnAnOlderService moves a stamped pointer,
// then a stamped pointer with words selected, against a service from before
// stamps, and one from before both stamps and selections.
// Failure prevented: every stamped move is refused by a service that decodes
// pointers strictly, so a local reviewer's cursor never reaches the room; or
// the fallback drops the selection a service accepts along with the stamp it
// refuses.
func TestPresenceBridge_StampsFallBackOnAnOlderService(t *testing.T) {
	sel := `{"start":{"anchor":"h1234abcd","text":0},"end":{"anchor":"h1234abcd","text":4}}`
	for name, c := range map[string]struct {
		refuseSel bool
		wantSel   string
	}{
		"before stamps":                {false, sel},
		"before stamps and selections": {true, ""},
	} {
		t.Run(name, func(t *testing.T) {
			setPresenceTimings(t, 20*time.Millisecond, time.Hour, time.Hour)
			fake, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-devon": {"Devon", "u-devon"}})
			fake.mu.Lock()
			fake.refuseStamp, fake.refuseSel = true, c.refuseSel
			fake.mu.Unlock()
			review, _ := presenceReview(t, base, "tok-devon")
			page, _ := pageEvents(t, review.URL, "page-devon-1")
			nextEvent(t, page, "the page's welcome", presenceOf("welcome"))

			for i := 1; i <= 2; i++ {
				bare := fmt.Sprintf(`{"anchor":"h1234abcd","x":0.%d,"y":0.5}`, i)
				at := fmt.Sprintf(`{"anchor":"h1234abcd","x":0.%d,"y":0.5,"t":%d,"trail":[[0.1,0.5,20]]}`, i, 1000*i)
				if code := reviewPOST(t, review.URL+"/presence", "secret", `{"key":"page-devon-1","at":`+at+`,"sel":`+sel+`}`); code != http.StatusNoContent {
					t.Fatalf("stamped move %d: HTTP %d", i, code)
				}
				waitFor(t, fmt.Sprintf("stamped move %d in the room, without its stamp", i), func() bool {
					_, m := fake.count()
					return len(m) == i && m[i-1].at == bare && m[i-1].sel == c.wantSel
				})
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if fake.refusedStamped != 1 {
				t.Fatalf("an older service must be offered a stamp once per connection, then sent pointers without one: %d refused", fake.refusedStamped)
			}
			if want := map[bool]int{false: 0, true: 1}[c.refuseSel]; fake.refused != want {
				t.Fatalf("the selection must be dropped only when the service refuses it too: %d refused, want %d", fake.refused, want)
			}
		})
	}
}

// TestPresenceBridge_ReconnectingPageReplacesItsConnection opens a page's
// event stream twice under one key, as a browser does when it reconnects
// before the server has noticed the old stream is gone.
// Failure prevented: the old stream's room connection lingers beside the new
// one, and teammates see the reviewer twice.
func TestPresenceBridge_ReconnectingPageReplacesItsConnection(t *testing.T) {
	fake, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-devon": {"Devon", "u-devon"}})
	review, _ := presenceReview(t, base, "tok-devon")
	first, _ := pageEvents(t, review.URL, "page-devon-1")
	nextEvent(t, first, "the first welcome", presenceOf("welcome"))
	second, _ := pageEvents(t, review.URL, "page-devon-1")
	nextEvent(t, second, "the reconnected welcome", presenceOf("welcome"))
	waitFor(t, "the page's old connection to leave", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.conns) == 1
	})
}

// TestPresenceBridge_RetriesOnlyWhatMayRecover covers the ways a join goes
// nowhere: the service declines it, fails for now, or its stream goes silent
// without closing.
// Failure prevented: every open review page re-asks a service that declined
// it (signed out, no access, presence not offered) as fast as a transient
// error; or a half-open connection leaves the page believing in a room that
// is gone, with ghosts it will never hear leave.
func TestPresenceBridge_RetriesOnlyWhatMayRecover(t *testing.T) {
	if testing.Short() {
		t.Skip("short: waits on retry backoff and a silent stream")
	}
	setPresenceTimings(t, 10*time.Millisecond, time.Hour, 100*time.Millisecond)
	t.Run("statuses", func(t *testing.T) {
		for _, c := range []struct {
			status    int
			atMostOne bool
		}{{http.StatusNotFound, true}, {http.StatusUnauthorized, true}, {http.StatusForbidden, true}, {http.StatusBadGateway, false}} {
			t.Run(fmt.Sprintf("HTTP_%d", c.status), func(t *testing.T) {
				t.Parallel()
				fake, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-devon": {"Devon", "u-devon"}})
				fake.refuse = c.status
				review, _ := presenceReview(t, base, "tok-devon")
				_, stop := pageEvents(t, review.URL, "page-devon-1")
				if c.atMostOne {
					time.Sleep(300 * time.Millisecond)
					stop()
					joins, _ := fake.count()
					if joins != 1 {
						t.Errorf("HTTP %d: a declined join was asked again %d times", c.status, joins-1)
					}
				} else {
					deadline := time.Now().Add(2 * time.Second)
					joins, _ := fake.count()
					for joins < 3 && time.Now().Before(deadline) {
						time.Sleep(10 * time.Millisecond)
						joins, _ = fake.count()
					}
					stop()
					if joins < 3 {
						t.Errorf("HTTP %d: a transient failure must be retried; joined %d times", c.status, joins)
					}
				}
			})
		}
	})

	// the fake sends no keepalives: after its welcome the stream is silent
	_, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-devon": {"Devon", "u-devon"}})
	review, _ := presenceReview(t, base, "tok-devon")
	page, _ := pageEvents(t, review.URL, "page-devon-1")
	nextEvent(t, page, "the page's welcome", presenceOf("welcome"))
	nextEvent(t, page, "a silent stream ended", presenceOf("lost"))
	nextEvent(t, page, "the room joined again", presenceOf("welcome"))
}

// TestNewPresenceBridge_OnlyForASavedPlanAndASignedInUser builds the bridge
// `ox plan review` uses from what is on disk.
// Failure prevented: a reviewer who is not signed in, or a plan that has no
// saved id, makes requests to SageOx on every open page, or a signed-in
// reviewer of a saved plan never joins its room.
func TestNewPresenceBridge_OnlyForASavedPlanAndASignedInUser(t *testing.T) {
	fake, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-devon": {"Devon", "u-devon"}})
	t.Setenv("SAGEOX_TOKEN", "")
	t.Setenv("SAGEOX_ENDPOINT", base)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	gitRoot := t.TempDir()

	unsaved := t.TempDir()
	saved := t.TempDir()
	if err := plan.AppendEvent(context.Background(), saved, plan.Event{Kind: plan.EventCreated, PlanID: presenceTestPlan, Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if b := newPresenceBridge(gitRoot, saved); b != nil {
		t.Fatal("no one is signed in: no bridge")
	}
	if err := auth.SaveTokenForEndpoint(base, &auth.StoredToken{AccessToken: "tok-devon", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if b := newPresenceBridge(gitRoot, unsaved); b != nil {
		t.Fatal("a plan with no pln_ id: no bridge")
	}
	b := newPresenceBridge(gitRoot, saved)
	if b == nil || b.planID != presenceTestPlan {
		t.Fatalf("a signed-in reviewer of a saved plan joins its room: %+v", b)
	}
	if tok, err := b.token(context.Background(), true); err != nil || tok != "tok-devon" {
		t.Fatalf("the bridge joins with the user's own login: %q %v", tok, err)
	}
	// an expired login: a refresh lost on the network is retried soon, one the
	// auth server rejects (a revoked login) waits like a declined join
	if err := auth.SaveTokenForEndpoint(base, &auth.StoredToken{AccessToken: "tok-old", RefreshToken: "rt-old", ExpiresAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var reject atomic.Bool
	fake.mux.HandleFunc("/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		if reject.Load() {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		conn, _, _ := w.(http.Hijacker).Hijack() // the network drops the connection
		_ = conn.Close()
	})
	expired := newPresenceBridge(gitRoot, saved)
	if _, err := expired.token(context.Background(), true); err == nil || errors.Is(err, errPresenceRefused) {
		t.Fatalf("a refresh lost on the network must be retried soon, not declined: %v", err)
	}
	reject.Store(true)
	if _, err := expired.token(context.Background(), true); !errors.Is(err, errPresenceRefused) {
		t.Fatalf("a login the auth server rejects is declined, not retried as an outage: %v", err)
	}

	// the no-login server answers its pages exactly as before: no request
	bare := httptest.NewServer(liveReviewHandlerWithActivity("", "p", unsaved, "http://x", "secret", newBroadcaster(), make(chan int, 1), make(chan struct{}, 1), nil, nil))
	t.Cleanup(bare.Close)
	page, stop := pageEvents(t, bare.URL, "page-devon-1")
	time.Sleep(100 * time.Millisecond)
	stop()
	for e := range page {
		if e.name == "presence" {
			t.Fatalf("no bridge, no presence events: %v", e)
		}
	}
	if joins, _ := fake.count(); joins != 0 {
		t.Fatalf("no bridge, no request to the service: %d joins", joins)
	}
}

// TestPresenceBridge_JoinsWithTheCurrentLogin signs the user in anew, which
// revokes the old token, while a page is in the room, then drops the page's
// connection.
// Failure prevented: the bridge keeps rejoining with the login it started
// with, which the service now refuses, so a reviewer who signed in again stays
// out of the room for hours.
func TestPresenceBridge_JoinsWithTheCurrentLogin(t *testing.T) {
	setPresenceTimings(t, 20*time.Millisecond, 20*time.Millisecond, time.Hour)
	fake, base := newFakePresence(t, presenceTestPlan, map[string]fakePerson{"tok-old": {"Devon", "u-devon"}})
	t.Setenv("SAGEOX_TOKEN", "")
	t.Setenv("SAGEOX_ENDPOINT", base)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	saved := t.TempDir()
	if err := plan.AppendEvent(context.Background(), saved, plan.Event{Kind: plan.EventCreated, PlanID: presenceTestPlan, Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	login := func(tok string) {
		if err := auth.SaveTokenForEndpoint(base, &auth.StoredToken{AccessToken: tok, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	login("tok-old")
	review := httptest.NewServer(liveReviewHandlerWithActivity("", "p", saved, "http://x", "secret", newBroadcaster(),
		make(chan int, 1), make(chan struct{}, 1), nil, newPresenceBridge(t.TempDir(), saved)))
	t.Cleanup(review.Close)
	page, _ := pageEvents(t, review.URL, "page-devon-1")
	first := nextEvent(t, page, "the first welcome", presenceOf("welcome")).data["self"].(string)

	fake.mu.Lock()
	fake.people = map[string]fakePerson{"tok-new": {"Devon", "u-devon"}}
	fake.mu.Unlock()
	login("tok-new")
	fake.drop(first)
	nextEvent(t, page, "the page told it lost the room", presenceOf("lost"))
	nextEvent(t, page, "a welcome with the new login", presenceOf("welcome"))
}

// --- D. The wire ---

// TestPresence_SharedCases runs the pointer and selection cases every reader
// shares.
// Failure prevented: the review server forwards a pointer or selection the
// package and the service refuse, or refuses one they accept.
func TestPresence_SharedCases(t *testing.T) {
	decode := func(b []byte, v any) bool {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		return dec.Decode(v) == nil
	}
	for file, parse := range map[string]func([]byte) (any, bool){
		"pointers.json":   func(b []byte) (any, bool) { var a presenceAt; return &a, decode(b, &a) && a.valid() },
		"selections.json": func(b []byte) (any, bool) { var s presenceSel; return &s, decode(b, &s) && s.valid() },
	} {
		t.Run(file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(packageDir, "..", "..", "pkg", "planreview", "testdata", "presence", file))
			if err != nil {
				t.Fatal(err)
			}
			var cases struct {
				Valid   []json.RawMessage          `json:"valid"`
				Invalid map[string]json.RawMessage `json:"invalid"`
			}
			if err := json.Unmarshal(raw, &cases); err != nil {
				t.Fatal(err)
			}
			for _, v := range cases.Valid {
				parsed, ok := parse(v)
				if !ok {
					t.Errorf("refused a valid case: %s", v)
					continue
				}
				if out, _ := json.Marshal(parsed); !jsonEqual(t, string(out), string(v)) {
					t.Errorf("a valid case must pass through unchanged: %s became %s", v, out)
				}
			}
			for name, v := range cases.Invalid {
				if _, ok := parse(v); ok {
					t.Errorf("accepted %s: %s", name, v)
				}
			}
		})
	}
}

// TestPresence_AvatarCases runs the avatar cases every reader shares, through
// the peer a service names.
// Failure prevented: the review server hands the page a picture address the
// package refuses (plain http, an inline image, one with credentials), or a
// bad address costs a peer its cursor.
func TestPresence_AvatarCases(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(packageDir, "..", "..", "pkg", "planreview", "testdata", "presence", "avatars.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Valid   []string                   `json:"valid"`
		Invalid map[string]json.RawMessage `json:"invalid"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.Valid) == 0 || len(cases.Invalid) == 0 {
		t.Fatal("no cases")
	}
	peer := func(avatar json.RawMessage) []byte {
		return []byte(`{"id":"c1","name":"Dana","user":"u1","revision":"r1","at":null,"avatar":` + string(avatar) + `}`)
	}
	for _, v := range cases.Valid {
		quoted, _ := json.Marshal(v)
		p, ok := parsePresencePeer(peer(quoted))
		if !ok || string(p.Avatar) != v {
			t.Errorf("valid avatar %q: kept=%v avatar=%q", v, ok, p.Avatar)
		}
	}
	for name, v := range cases.Invalid {
		// text it will not load, or no text at all: the avatar goes and the peer stays
		p, ok := parsePresencePeer(peer(v))
		if !ok {
			t.Errorf("%s: a bad avatar cost the peer its place", name)
		}
		if p.Avatar != "" {
			t.Errorf("%s: kept avatar %q", name, p.Avatar)
		}
		if out, _ := json.Marshal(p); bytes.Contains(out, []byte("avatar")) {
			t.Errorf("%s: relayed an avatar field: %s", name, out)
		}
	}
}

// TestReadSSE_FramesEvents reads the event stream shapes a service can send.
// Failure prevented: a keepalive, a CRLF line ending or a multi-line data
// field is read as an event, or splits or drops one.
func TestReadSSE_FramesEvents(t *testing.T) {
	stream := ": keepalive\n\nevent: peer\r\ndata: {\"a\":\r\ndata: 1}\r\n\r\nevent: leave\nid: 7\ndata:{\"id\":\"c1\"}\n\nevent: welcome\n\ndata: unterminated"
	var got []string
	if err := readSSE(strings.NewReader(stream), func(name string, data []byte) { got = append(got, name+"="+string(data)) }); err != nil {
		t.Fatal(err)
	}
	want := []string{"peer={\"a\":\n1}", `leave={"id":"c1"}`}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events: %q, want %q", got, want)
	}
	if err := readSSE(strings.NewReader("data: "+strings.Repeat("x", presenceMaxEvent+1)+"\n\n"), func(string, []byte) {}); err == nil {
		t.Fatal("an event past the limit must end the stream")
	}
}

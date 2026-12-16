package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/plan"
	"github.com/sageox/ox/pkg/planreview"
	"github.com/spf13/cobra"
)

// planReviewDefaultTimeout is the idle window before a review session closes.
// Shared with `ox plan render --open <slug>`, which launches this same loop.
const planReviewDefaultTimeout = 30 * time.Minute

// plan_review.go implements `ox plan review <slug>` — the human↔agent review
// LOOP. It serves the plan on an ephemeral localhost server (this process owns
// the port — no shared-daemon ambiguity) and stays up across rounds: the human
// marks up in the browser and Submits; the agent (a separate process) addresses
// items with `ox plan feedback resolve` and re-renders with `ox plan render`;
// the server watches the ledger dir and pushes a live reload to the browser so
// the human sees the addressed state without re-running anything. The human
// closes the loop with per-item Accept/Reopen and a top-level Approve. Falls
// back to a static file + clipboard export when there is no browser
// (--no-serve / headless).
var planReviewCmd = &cobra.Command{
	Use:   "review <slug|plan-id>",
	Short: "Open a live review loop for a saved plan (serve, collect, auto-reload, approve)",
	Long: `Open a live review loop for a saved plan.

Name the plan by its slug (see 'ox plan list') or by the pln_ id in its web link.

Serves the plan on a short-lived localhost server (this process owns the port),
opens your browser, and stays up across rounds. Toggle Review, mark up sections /
risks / decisions, and Submit — each round is written to the ledger and a digest
is printed here for the agent. As the agent addresses items and re-renders, the
page auto-reloads so you see the updated state. Accept or Reopen individual items
inline, and click Approve to close the loop (stamps the plan approved).

With --no-serve (or in a headless shell) it writes a static HTML file and prints
the clipboard-export instructions instead.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		noServe, _ := cmd.Flags().GetBool("no-serve")
		timeout, _ := cmd.Flags().GetDuration("timeout")
		slug := ""
		if len(args) == 1 {
			slug = args[0]
		} else {
			// no slug → review an unsaved draft from --file (save it first).
			file, _ := cmd.Flags().GetString("file")
			if file == "" {
				return fmt.Errorf("pass a <slug> or --file <draft.md> to review")
			}
			s, err := reviewSaveDraft(cmd, file)
			if err != nil {
				return err
			}
			slug = s
		}
		return runPlanReview(cmd, slug, noServe, timeout)
	},
}

// reviewSaveDraft enriches + saves an unsaved plan draft to the ledger so the
// review loop has a slug + dir to work with, then returns its slug.
func reviewSaveDraft(cmd *cobra.Command, file string) (string, error) {
	in, err := plan.Resolve(file, nil)
	if err != nil {
		return "", err
	}
	if len(in.Raw) == 0 {
		return "", fmt.Errorf("draft %q is empty", file)
	}
	gitRoot := findGitRoot()
	if gitRoot == "" || !config.PlanSave(gitRoot) {
		return "", fmt.Errorf("review --file needs a ledger with plan capture enabled (run `ox init`)")
	}
	in, authored := splitAuthoredHTML(in)
	result := plan.Enrich(context.Background(), in, gitRoot)
	var report planSaveReport
	dir := saveEnrichedPlan(gitRoot, in, result, authored, withReport(&report), withCompanions(gatherCompanions(cmd, in)))
	if dir == "" {
		if report.Err != nil {
			return "", fmt.Errorf("could not save draft to the ledger: %w", report.Err)
		}
		return "", fmt.Errorf("could not save draft to the ledger")
	}
	// Save owns the final slug: an authored page's ox-plan-slug, or the slug
	// of an earlier save of this same file, can differ from the topic's.
	return planSavedSlug(dir, "", planTopic(in)), nil
}

func runPlanReview(cmd *cobra.Command, slug string, noServe bool, idleTimeout time.Duration) error {
	gitRoot := findGitRoot()
	planMD, res, info, err := plan.Load(gitRoot, slug)
	if err != nil {
		return fmt.Errorf("load plan %q: %w", slug, err)
	}

	if noServe || cli.IsHeadless() {
		return reviewStaticFallback(cmd, gitRoot, slug, info.Dir, plan.Parse(planMD), res, plan.ReadReview(info.Dir))
	}

	// Bind a STABLE address for this plan (persisted last port, then the
	// deterministic per-plan port). Stability is a durability feature, not a
	// nicety: the page's unsent marks live in origin-scoped localStorage, so a
	// restarted server on a fresh ephemeral port would strand them and leave the
	// old tab unable to ever reconnect. If a live server for this same plan is
	// already up, reuse it instead of racing it for the port.
	dirName := filepath.Base(info.Dir)
	state, _ := plan.LoadReviewServerState(gitRoot, dirName)
	var ln net.Listener
	for _, p := range reviewPortCandidates(state.Port, dirName) {
		l, lerr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if lerr == nil {
			ln = l
			break
		}
		if probeReviewServer(p, dirName) {
			url := fmt.Sprintf("http://127.0.0.1:%d/", p)
			fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", cli.StyleBold.Render("Review loop already open:"), url)
			cli.PrintHint("Reusing the running server — feedback keeps flowing to the same session.")
			if oerr := cli.OpenInBrowser(url); oerr != nil {
				cli.PrintHint("open this URL to review: " + url)
			}
			cliCtx.SetOutcome("review_outcome", "reused")
			return nil
		}
	}
	if ln == nil {
		l, lerr := net.Listen("tcp", "127.0.0.1:0")
		if lerr != nil {
			cli.PrintHint("could not start review server, falling back to file export: " + lerr.Error())
			return reviewStaticFallback(cmd, gitRoot, slug, info.Dir, plan.Parse(planMD), res, plan.ReadReview(info.Dir))
		}
		ln = l
		cli.PrintHint("Stable review ports are busy — serving on an ephemeral port; a previously open tab won't auto-reconnect to this one.")
	}
	addr := ln.Addr().String()
	// Reuse the persisted token so a tab that outlived the last server
	// authenticates against this one without a reload (same trust domain: the
	// token only gates loopback callers and the state file is 0600).
	token := state.Token
	if token == "" {
		t, terr := randomToken()
		if terr != nil {
			_ = ln.Close()
			return fmt.Errorf("review server: %w", terr)
		}
		token = t
	}
	if tcp, ok := ln.Addr().(*net.TCPAddr); ok {
		if serr := plan.SaveReviewServerState(gitRoot, dirName, plan.ReviewServerState{Port: tcp.Port, Token: token}); serr != nil {
			slog.Debug("plan review: could not persist server state", "error", serr)
		}
	}
	base := "http://" + addr

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	bc := newBroadcaster()
	rounds := make(chan int, 16)
	approved := make(chan struct{}, 1)
	activity := make(chan struct{}, 1)

	start := time.Now()
	presence := newPresenceBridge(gitRoot, info.Dir)
	// Shutdown waits for every open request, and a page's /events stream stays
	// open until its tab closes: end the streams first, which also takes the
	// pages out of the presence room. Review writes run without their request's
	// cancellation, so ending a request never cuts one short.
	streams, endStreams := context.WithCancel(context.Background())
	srv := &http.Server{
		Handler:     liveReviewHandlerWithActivity(gitRoot, slug, info.Dir, base, token, bc, rounds, approved, activity, presence),
		BaseContext: func(net.Listener) context.Context { return streams },
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		endStreams()
		_ = srv.Shutdown(context.Background())
	}()

	// Watch the ledger plan dir so an agent's external `ox plan render` /
	// `feedback resolve` writes push a live reload to the browser.
	go watchPlanDir(ctx, info.Dir, bc)

	out := cmd.OutOrStdout()
	url := base + "/"
	fmt.Fprintf(out, "%s %s\n", cli.StyleBold.Render("Review loop open in your browser:"), url)
	cli.PrintHint("Toggle Review, mark up, Submit. The page auto-reloads as the agent addresses items. Click Approve (or Ctrl-C) to finish.")
	if err := cli.OpenInBrowser(url); err != nil {
		cli.PrintHint("open this URL to review: " + url)
	}

	idle := time.NewTimer(idleTimeout)
	defer idle.Stop()
	for {
		select {
		case n := <-rounds:
			fmt.Fprintf(out, "\n%s %d item(s).\n", cli.StyleBold.Render("Review round —"), n)
			printPlanReviewDigest(cmd, info.Dir)
			idle.Reset(idleTimeout) // idle, not total: a live session can run long
		case <-activity:
			// any accepted POST (an accept too, not just rounds) is a
			// reviewer at work — never close the loop under them
			idle.Reset(idleTimeout)
		case <-approved:
			fmt.Fprintln(out, "\n"+cli.StyleSuccess.Render("✓")+" Plan approved by reviewer.")
			reportReviewSession(info.Dir, start, "approved")
			return nil
		case <-idle.C:
			fmt.Fprintln(out, "\nReview session idle — closing.")
			cli.PrintHint("Everything submitted is saved in the ledger. The open page flips to disconnected mode; " +
				"unsent marks stay in the browser. Re-open anytime: `ox plan review " + slug + "` (same address — the page reconnects and restores them).")
			reportReviewSession(info.Dir, start, "idle")
			return nil
		case <-ctx.Done():
			fmt.Fprintln(out, "\nReview session closed.")
			cli.PrintHint("Everything submitted is saved in the ledger. The open page flips to disconnected mode; " +
				"unsent marks stay in the browser. Re-open anytime: `ox plan review " + slug + "` (same address — the page reconnects and restores them).")
			reportReviewSession(info.Dir, start, "closed")
			return nil
		}
	}
}

// reportReviewSession records, for this command's usage event, how the review
// session ended and what reviewers submitted during it: the command exits 0
// whether the plan was approved or the page was abandoned. Rounds are counted
// from the ledger, where each is saved with its time; when the review cannot
// be fully read the counts are left out rather than reported short.
func reportReviewSession(planDir string, since time.Time, ending string) {
	cliCtx.SetOutcome("review_outcome", ending)
	rev := plan.ReadReview(planDir)
	if !rev.Complete() {
		return
	}
	rounds, items, highlights := 0, 0, 0
	for _, set := range rev.Rounds {
		if set.CreatedAt.Before(since) {
			continue
		}
		rounds++
		items += len(set.Items)
		for _, it := range set.Items {
			if it.Quote != "" {
				highlights++
			}
		}
	}
	cliCtx.SetOutcome("rounds", rounds)
	cliCtx.SetOutcome("items", items)
	cliCtx.SetOutcome("highlights", highlights)
}

// liveReviewHandler serves the plan (re-rendered live from the ledger on every
// GET, so reloads show the latest state) and the round/accept/approve
// endpoints, plus an SSE stream that pushes reloads.
func liveReviewHandler(gitRoot, slug, planDir, base, token string, bc *broadcaster, rounds chan<- int, approved chan<- struct{}) http.Handler {
	return liveReviewHandlerWithActivity(gitRoot, slug, planDir, base, token, bc, rounds, approved, nil, nil)
}

// reviewBodyLimit caps a POST body. A round is a few KB of marks and notes;
// 1 MiB is far beyond any real round while still bounding a hostile local
// caller. Over-limit bodies are REJECTED (413) rather than truncated — a
// truncated round would fail to parse and surface as a misleading 400.
const reviewBodyLimit = 1 << 20

// notifyReviewFeedback is the agent-notification leg of /feedback, a
// variable so tests can count notifications without a real task queue.
var notifyReviewFeedback = enqueuePlanFeedbackTask

// liveReviewHandlerWithActivity is liveReviewHandler plus an activity signal:
// every successfully handled review POST does a non-blocking send on activity
// (when non-nil) so the review loop resets its idle timer. presence, when
// non-nil, joins each page to the plan's live presence room.
func liveReviewHandlerWithActivity(gitRoot, slug, planDir, base, token string, bc *broadcaster, rounds chan<- int, approved chan<- struct{}, activity chan<- struct{}, presence *presenceBridge) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		html, err := renderLive(gitRoot, slug, base, token)
		if err != nil {
			http.Error(w, "render: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// no-store: offline serving is the service worker's job — the HTTP cache
		// must never mask a dead server with a stale page that still looks live.
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(html)
	})

	// /companions/<name>: bundled companion HTML artifacts, served from the plan
	// dir's companions/ subdir so the page's relative links work in the live
	// loop. Allowlisted against meta.json's Companions (never a raw directory
	// listing) and basename-only (no traversal).
	mux.HandleFunc("/companions/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/companions/")
		// "." and ".." survive the Base() identity check (filepath.Base("..")
		// == ".."); reject them explicitly so the handler stays self-defending
		// even if ServeMux's path-cleaning is ever bypassed by a wrapper.
		if name == "" || name == "." || name == ".." || name != filepath.Base(name) {
			http.NotFound(w, r)
			return
		}
		meta, err := plan.LoadMeta(planDir)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		for _, n := range meta.Companions {
			if n == name {
				w.Header().Set("Cache-Control", "no-store")
				f, err := os.Open(filepath.Join(planDir, plan.CompanionsDir, n))
				if err != nil {
					http.NotFound(w, r)
					return
				}
				defer f.Close()
				info, err := f.Stat()
				if err != nil || info.IsDir() {
					http.NotFound(w, r)
					return
				}
				http.ServeContent(w, r, n, info.ModTime(), f)
				return
			}
		}
		http.NotFound(w, r)
	})

	// /healthz: unauthenticated identity probe (loopback only). A second
	// `ox plan review` uses it to detect this server and reuse it; the page's
	// offline probe uses it to notice the server is back. Exposes nothing but
	// which plan is being served.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(reviewHealth{App: "ox-plan-review", Slug: slug, Dir: filepath.Base(planDir)})
	})

	// /sw.js: the offline shell (assets/sw.js) — keeps the plan readable on a
	// reload after this process exits; review.js registers it.
	mux.HandleFunc("/sw.js", func(w http.ResponseWriter, r *http.Request) {
		js, err := plan.ReviewServiceWorkerJS()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(js)
	})

	// SSE: EventSource can't set headers, so the token rides as a query param.
	// A page that names its revision (rev) and itself (k) is also joined to
	// the plan's presence room for as long as this stream is open; the room's
	// events ride it as `presence` events, so a tab holds one connection here.
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("t") != token {
			http.Error(w, "bad token", http.StatusForbidden)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "stream unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		ch := bc.subscribe()
		defer bc.unsubscribe(ch)
		var mu sync.Mutex // reloads and presence events write from different goroutines
		write := func(s string) {
			mu.Lock()
			defer mu.Unlock()
			fmt.Fprint(w, s)
			flusher.Flush()
		}
		write("retry: 2000\n\n")
		if tab := presence.open(r.Context(), q.Get("k"), q.Get("rev"), func(ev []byte) { write("event: presence\ndata: " + string(ev) + "\n\n") }); tab != nil {
			defer tab.close()
		}
		for {
			select {
			case <-ch:
				write("data: reload\n\n")
			case <-r.Context().Done():
				return
			}
		}
	})

	// /presence: where the page's pointer rests now and what it has selected,
	// for the connection its event stream opened under the same key. Unlike the review POSTs it
	// writes nothing, reloads nothing, and does not hold the loop open.
	mux.HandleFunc("/presence", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("X-Review-Token") != token {
			http.Error(w, "bad token", http.StatusForbidden)
			return
		}
		var q struct {
			Key string       `json:"key"`
			At  *presenceAt  `json:"at"`
			Sel *presenceSel `json:"sel"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields() // strict-reader-ok: the page and this server ship in one binary
		if err := dec.Decode(&q); err != nil || (q.At != nil && (!q.At.valid() || !q.At.stampValid())) || (q.Sel != nil && !q.Sel.valid()) {
			http.Error(w, "not a pointer location", http.StatusBadRequest)
			return
		}
		at, _ := json.Marshal(q.At)   // "null": the pointer left the plan
		sel, _ := json.Marshal(q.Sel) // "null": nothing is selected
		if presence == nil || !presence.move(q.Key, at, sel) {
			http.Error(w, "no presence connection", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	post := func(path string, fn func(ctx context.Context, body []byte) (map[string]any, int, error)) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "POST only", http.StatusMethodNotAllowed)
				return
			}
			if r.Header.Get("X-Review-Token") != token {
				http.Error(w, "bad token", http.StatusForbidden)
				return
			}
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, reviewBodyLimit))
			if err != nil {
				var tooBig *http.MaxBytesError
				if errors.As(err, &tooBig) {
					http.Error(w, fmt.Sprintf("request body exceeds %d bytes", tooBig.Limit), http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, "read error", http.StatusBadRequest)
				return
			}
			// WithoutCancel: a reviewer closing the tab mid-request must not
			// kill a git add/commit/pull-rebase halfway through — the write is
			// already on disk and its commit should finish either way.
			extra, code, err := fn(context.WithoutCancel(r.Context()), body)
			if err != nil {
				http.Error(w, err.Error(), code)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			resp := map[string]any{"ok": true}
			for k, v := range extra {
				resp[k] = v
			}
			_ = json.NewEncoder(w).Encode(resp)
			if activity != nil {
				select {
				case activity <- struct{}{}:
				default:
				}
			}
			// Broadcast the reload AFTER the response is written: the submitter's
			// own tab reloads on this same SSE push, and a reload racing ahead of
			// the fetch callback could wipe a notified:false toast before it ever
			// shows.
			bc.broadcast()
		})
	}

	// /feedback response: {"saved","round_id","duplicate","committed","pushed","notified"}.
	// The body is the frozen request: its bytes, digest and id are what a retry
	// is matched on. A duplicate is a client retry of a round already stored
	// (same id, same marks): still a success (saved=true) that still commits
	// and publishes — the first attempt's commit or push may be what failed —
	// but it never re-notifies the agent or re-signals a round, so
	// notified=false there by construction and clients must read duplicate
	// before notified. The same id with different marks is a 409 and nothing
	// is saved.
	post("/feedback", func(ctx context.Context, body []byte) (map[string]any, int, error) {
		q, err := planreview.ParseRoundRequest(body)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		if q.ID == "" {
			if q.ID, err = randomToken(); err != nil {
				return nil, http.StatusInternalServerError, err
			}
		}
		rec, err := q.Record(slug, q.Reviewer, time.Now())
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		st, receipt, err := publishReviewRecord(ctx, gitRoot, planDir, rec)
		if err != nil {
			return nil, reviewWriteErrorCode(err), err
		}
		duplicate := receipt.State == planreview.ReceiptAlreadyPublished
		resp := planCommitFields(st)
		resp["round_id"] = q.ID
		resp["duplicate"] = duplicate
		resp["notified"] = false
		if duplicate {
			return resp, 0, nil
		}
		resp["notified"] = notifyReviewFeedback(gitRoot, planDir, slug, len(q.Items)) == nil
		select {
		case rounds <- len(q.Items):
		default:
		}
		return resp, 0, nil
	})

	// /accept: the reviewer verifies an item the author addressed. The body is
	// the frozen resolution request the page's outbox minted its id for, so a
	// retry is the same operation; a reviewer may only verify, never mark an
	// item addressed or won't-fix. A reopen is a round, sent to /feedback.
	// Response: {"saved","resolution_id","duplicate","committed","pushed"}.
	post("/accept", func(ctx context.Context, body []byte) (map[string]any, int, error) {
		q, err := planreview.ParseResolutionRequest(body)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		if q.State != planreview.StateVerified {
			return nil, http.StatusBadRequest, fmt.Errorf("a reviewer can only verify an item, not mark it %q", q.State)
		}
		rec, err := q.Record(q.Reviewer, time.Now())
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		st, receipt, err := publishReviewRecord(ctx, gitRoot, planDir, rec)
		if err != nil {
			return nil, reviewWriteErrorCode(err), err
		}
		resp := planCommitFields(st)
		resp["resolution_id"] = q.ID
		resp["duplicate"] = receipt.State == planreview.ReceiptAlreadyPublished
		return resp, 0, nil
	})

	post("/approve", func(ctx context.Context, body []byte) (map[string]any, int, error) {
		// Same engine `ox plan approve` uses (sharePlanEvent) — a browser
		// Approve click and the CLI verb are one mechanism, never two.
		// changed is only used to gate the best-effort activity notify below;
		// the response here always reports success regardless of its value —
		// an already-approved plan re-approving via a stale/duplicate click
		// must still report success.
		changed, st, err := sharePlanEvent(ctx, gitRoot, planDir, plan.EventApproved, planEventFieldsFromProvenance(gitRoot))
		if errors.Is(err, errLedgerNotSafe) {
			return nil, http.StatusServiceUnavailable, err
		}
		if err != nil {
			return nil, http.StatusInternalServerError, err
		}
		if changed {
			// Async: this handler serves a browser request, and the review
			// server stays up for the whole review session, so the goroutine
			// reliably completes — never hold the response open on a slow or
			// unreachable activity-index endpoint.
			go postPlanActivityBestEffort(gitRoot, planDir, plan.EventApproved)
		}
		resp := planCommitFields(planCommitStatus{Committed: st.Committed, Pushed: st.Pushed})
		select {
		case approved <- struct{}{}:
		default:
		}
		return resp, 0, nil
	})

	return mux
}

// renderLive re-renders the plan from the current ledger state, wiring the live
// endpoint + token so the page can submit, accept/reopen, approve, and subscribe
// to reloads.
func renderLive(gitRoot, slug, base, token string) ([]byte, error) {
	planMD, res, info, err := plan.Load(gitRoot, slug)
	if err != nil {
		return nil, err
	}
	return renderSavedReviewPage(gitRoot, slug, info.Dir, plan.Parse(planMD), res, plan.ReadReview(info.Dir), plan.RenderOptions{
		ReviewEndpoint: base, ReviewToken: token,
	})
}

// renderSavedReviewPage is the one artifact-selection path for live and static
// review. It preserves legacy authored HTML that old --plan + --html saves did
// not mark primary, while continuing to regenerate known markdown projections.
func renderSavedReviewPage(gitRoot, slug, planDir string, in plan.Input, res plan.Result, rev plan.Review, opts plan.RenderOptions) ([]byte, error) {
	opts.Slug = slug
	opts.ReviewPlan = filepath.Base(planDir)
	opts.Review = rev.Items
	opts.ReviewProblems = rev.Problems()
	opts.PriorArtURL = priorArtURLResolver(gitRoot)
	// every drawing made on the page names the bytes it was rendered from:
	// the plan's markdown, or the authored page served instead below
	opts.ReviewRevision = planRevision([]byte(in.Raw))
	meta, metaErr := plan.LoadMeta(planDir)
	if metaErr == nil {
		if meta.Provenance != nil && meta.Provenance.SessionID != "" {
			cfg, _ := config.LoadProjectConfig(gitRoot)
			opts.SessionURL = buildConversationURL(cfg, meta.Provenance.SessionID)
		}
		authored, ok, readErr := readStoredAuthoredPlanHTML(planDir, meta)
		if readErr == nil && ok {
			opts.ReviewRevision = planRevision(authored)
			return plan.InjectChrome(authored, plan.BuildChromeData(res, opts)), nil
		}
		if meta.Primary == plan.PrimaryHTML {
			cli.PrintHint("authored plan.html unavailable (LFS pointer or unreadable) — serving the generated render of the derived markdown")
		}
		opts.Companions = plan.CompanionRefs(meta.Companions)
	}
	return plan.RenderHTMLOpts(in, res, opts)
}

// planRevision is the revision a drawing names: "sha256:" and the hex SHA-256
// of the stored bytes a page was rendered from, with CRLF read as LF so that a
// Windows checkout (core.autocrlf) of the same commit names the same revision.
func planRevision(stored []byte) string {
	sum := sha256.Sum256(bytes.ReplaceAll(stored, []byte("\r\n"), []byte("\n")))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// reviewWriteErrorCode is the status for a review write that saved nothing: a
// conflicting operation is the client's to resolve (409), anything else ours.
func reviewWriteErrorCode(err error) int {
	if errors.Is(err, errReviewConflict) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

// planCommitFields is the durability half of every review POST response.
func planCommitFields(st planCommitStatus) map[string]any {
	return map[string]any{"saved": true, "committed": st.Committed, "pushed": st.Pushed}
}

// addPlanReviewWatches registers every directory a review change can land in.
// fsnotify is not recursive, and resolutions are one file per entry under
// feedback/resolutions/, so that subdir is created up front and watched
// explicitly — otherwise only the first resolve (which creates it) would fire.
// A registration failure is returned, never swallowed: a watcher missing a dir
// leaves the live page stale and `await` waiting until its timeout.
func addPlanReviewWatches(w *fsnotify.Watcher, planDir string) error {
	resDir := filepath.Join(planDir, "feedback", "resolutions")
	if err := os.MkdirAll(resDir, 0o755); err != nil {
		return fmt.Errorf("create resolutions dir: %w", err)
	}
	for _, dir := range []string{planDir, filepath.Join(planDir, "feedback"), resDir} {
		if err := w.Add(dir); err != nil {
			return fmt.Errorf("watch %s: %w", dir, err)
		}
	}
	return nil
}

// watchPlanDir broadcasts a reload whenever the plan dir (or its feedback/
// subdir) changes — so an agent's external render/resolve updates the live page.
func watchPlanDir(ctx context.Context, planDir string, bc *broadcaster) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return
	}
	defer w.Close()
	if err := addPlanReviewWatches(w, planDir); err != nil {
		// Serving continues: the page still works and a manual reload shows
		// new state; only the automatic reload is degraded.
		slog.WarnContext(ctx, "plan review: live reload degraded, feedback changes will not auto-refresh the page",
			"dir", planDir, "error", err)
	}
	var debounce *time.Timer
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-w.Events:
			if !ok {
				return
			}
			// coalesce bursts (a render writes several files) into one reload
			if debounce != nil {
				debounce.Stop()
			}
			debounce = time.AfterFunc(250*time.Millisecond, bc.broadcast)
		case _, ok := <-w.Errors:
			if !ok {
				return
			}
		}
	}
}

// broadcaster fans a reload signal out to all connected SSE clients.
type broadcaster struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
}

func newBroadcaster() *broadcaster { return &broadcaster{subs: map[chan struct{}]struct{}{}} }

func (b *broadcaster) subscribe() chan struct{} {
	ch := make(chan struct{}, 1)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

func (b *broadcaster) unsubscribe(ch chan struct{}) {
	b.mu.Lock()
	delete(b.subs, ch)
	b.mu.Unlock()
}

func (b *broadcaster) broadcast() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- struct{}{}:
		default: // a pending reload is already queued for this client
		}
	}
}

// reviewStaticFallback renders to a file and prints the clipboard-export path for
// environments with no browser/server.
func reviewStaticFallback(cmd *cobra.Command, gitRoot, slug, planDir string, in plan.Input, res plan.Result, rev plan.Review) error {
	cliCtx.SetOutcome("review_outcome", "static")
	companions := savedCompanionFiles(planDir)
	html, err := renderSavedReviewPage(gitRoot, slug, planDir, in, res, rev, plan.RenderOptions{})
	if err != nil {
		return fmt.Errorf("render plan: %w", err)
	}
	// sanitize: slug can come from a CLI arg; never let it escape TempDir.
	safeSlug := strings.NewReplacer("/", "_", `\`, "_", "..", "_").Replace(slug)
	path := filepath.Join(os.TempDir(), safeSlug+"-review.html")
	if err := os.WriteFile(path, html, 0o644); err != nil {
		return fmt.Errorf("write render: %w", err)
	}
	if len(companions) > 0 {
		if _, cerr := plan.CopyCompanionsLocal(companions, os.TempDir()); cerr != nil {
			cli.PrintHint("could not place companion(s) next to the render: " + cerr.Error())
		}
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Rendered review page: %s\n", cli.StyleFile.Render(path))
	cli.PrintHint("Open it, toggle Review, mark up, click Export, then: ox plan feedback apply " + slug + " --from <file>")
	if !cli.IsHeadless() {
		_ = cli.OpenInBrowser(path)
	}
	return nil
}

// reviewHealth is the /healthz body — enough for a second `ox plan review`
// (and the page's reconnect probe) to recognize a live server for a plan.
type reviewHealth struct {
	App  string `json:"app"`
	Slug string `json:"slug"`
	Dir  string `json:"dir"`
}

// reviewPortCandidates orders the ports to try binding: the last port this
// plan actually served on (persisted state — the origin an open tab is parked
// on), then the plan's deterministic stable port and a few slots after it for
// same-machine collisions. Deduped, order-preserving.
func reviewPortCandidates(persisted int, dirName string) []int {
	stable := plan.StableReviewPort(dirName)
	raw := []int{persisted, stable, stable + 1, stable + 2, stable + 3, stable + 4}
	seen := map[int]bool{}
	var out []int
	for _, p := range raw {
		if p <= 0 || p > 65535 || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// probeReviewServer reports whether a live ox review server for THIS plan is
// already listening on port — so a second `ox plan review` reuses it instead
// of racing it for the port or silently serving a twin.
func probeReviewServer(port int, dirName string) bool {
	c := &http.Client{Timeout: 700 * time.Millisecond}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var h reviewHealth
	if jerr := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&h); jerr != nil {
		return false
	}
	return h.App == "ox-plan-review" && h.Dir == dirName
}

// randomToken returns a fresh 128-bit hex token, or an error. It FAILS CLOSED —
// no static fallback — so the server never starts with a guessable token in the
// exact failure mode where entropy is unavailable.
func randomToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate review token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func init() {
	planReviewCmd.Flags().String("file", "", "review an unsaved draft markdown (saved to the ledger first); used when no <slug> is given")
	planReviewCmd.Flags().Bool("no-serve", false, "render a static file + clipboard export instead of serving")
	planReviewCmd.Flags().Duration("timeout", planReviewDefaultTimeout, "idle timeout — closes the session after this long with no activity")
	planCmd.AddCommand(planReviewCmd)
}

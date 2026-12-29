package observability

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var traceparentRe = regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-0[01]$`)

// refusingCollector returns the URL of a collector that rejects every batch
// with a status the exporter does not retry, so Shutdown fails to export
// without waiting out its flush timeout.
func refusingCollector(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// --- A. TraceParent without initialization ---

// TestTraceParent_NoInit ensures TraceParent returns empty before Init.
// Failure prevented: nil deref or garbage traceparent before OTel setup.
func TestTraceParent_NoInit(t *testing.T) {
	resetGlobals()
	assert.Empty(t, TraceParent())
}

// --- B. StartCommand without Init ---

// TestStartCommand_NoInit ensures StartCommand is safe before Init.
// Failure prevented: panic when tracing is disabled.
func TestStartCommand_NoInit(t *testing.T) {
	resetGlobals()
	ctx, span := StartCommand(context.Background(), "ox test")
	assert.NotNil(t, ctx)
	assert.NotNil(t, span)
	assert.Empty(t, TraceParent(), "should still be empty without Init")
}

// --- C. Enabled state ---

// TestEnabled_Default verifies Enabled returns false before Init.
func TestEnabled_Default(t *testing.T) {
	resetGlobals()
	assert.False(t, Enabled())
}

// --- D. Shutdown safety ---

// TestShutdown_NoInit ensures Shutdown is safe before Init.
// Failure prevented: nil deref on shutdown without init.
func TestShutdown_NoInit(t *testing.T) {
	resetGlobals()
	assert.NotPanics(t, func() {
		Shutdown(context.Background())
	})
}

// --- E. Init with bad endpoint ---

// TestInit_EmptyEndpoint disables tracing gracefully.
func TestInit_EmptyEndpoint(t *testing.T) {
	resetGlobals()
	err := Init(context.Background(), "test", "", nil)
	require.NoError(t, err)
	assert.False(t, Enabled())
}

// TestInit_InvalidEndpoint disables tracing gracefully.
func TestInit_InvalidEndpoint(t *testing.T) {
	resetGlobals()
	err := Init(context.Background(), "test", "://bad", nil)
	require.NoError(t, err)
	assert.False(t, Enabled())
}

// --- F. CommandName formatting ---

func TestCommandName(t *testing.T) {
	assert.Equal(t, "ox login", CommandName("login"))
	assert.Equal(t, "ox agent prime", CommandName("agent", "prime"))
	assert.Equal(t, "ox session stop", CommandName("session", "stop"))
}

// --- G. Init with valid endpoint (uses test exporter) ---

// TestInit_ValidEndpoint verifies full lifecycle: init → start → traceparent → shutdown.
// The collector refuses the batch; export fails silently (which is fine).
func TestInit_ValidEndpoint(t *testing.T) {
	resetGlobals()

	err := Init(context.Background(), "ox-cli-test", refusingCollector(t), nil)
	require.NoError(t, err)
	assert.True(t, Enabled())

	// start a command span
	ctx, span := StartCommand(context.Background(), "ox test-cmd")
	assert.NotNil(t, ctx)
	assert.NotNil(t, span)

	// traceparent should be valid W3C format
	tp := TraceParent()
	assert.Regexp(t, traceparentRe, tp, "should produce valid W3C traceparent")

	// all calls should share the same trace ID
	tp2 := TraceParent()
	assert.Equal(t, tp, tp2, "same root span = same traceparent")

	// shutdown should not panic
	Shutdown(context.Background())
	assert.Empty(t, TraceParent(), "traceparent should be empty after shutdown")
}

// TestShutdown_HungCollectorEndsWithCaller verifies Shutdown stops flushing to
// a collector that never answers once the caller's context ends.
// Failure prevented: a dead collector holding every ox command at exit.
func TestShutdown_HungCollectorEndsWithCaller(t *testing.T) {
	resetGlobals()
	t.Cleanup(resetGlobals)
	received := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		once.Do(func() { close(received) })
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) }) // runs before the server closes

	require.NoError(t, Init(context.Background(), "ox-cli-test", server.URL, nil))
	StartCommand(context.Background(), "ox test")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		Shutdown(ctx)
	}()
	select {
	case <-received:
	case <-done:
		t.Fatal("Shutdown returned without flushing to the collector")
	case <-time.After(10 * time.Second):
		t.Fatal("the flush never reached the collector")
	}

	canceled := time.Now()
	cancel()
	<-done
	require.Less(t, time.Since(canceled), 2*time.Second, "the caller's context, not the 3s flush budget, must end the flush")
}

// --- H. SetCommandStatus safety ---

func TestSetCommandStatus_NoSpan(t *testing.T) {
	resetGlobals()
	assert.NotPanics(t, func() {
		SetCommandStatus(nil)
		SetCommandStatus(assert.AnError)
	})
}

// --- I. JWT bearer attachment (regression for OTLP 401 dropouts) ---

// TestInit_BearerAttachedPerRequest verifies the exporter attaches the
// current token from tokenFunc on every export, and picks up rotated
// values without restart.
// Failure prevented: PR #1217 server-side JWT-gating silently dropping
// CLI/daemon trace batches because the exporter sent no Authorization
// header (174k 401s/30d in prod).
func TestInit_BearerAttachedPerRequest(t *testing.T) {
	resetGlobals()

	var (
		mu   sync.Mutex
		seen []http.Header
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		Shutdown(context.Background())
		resetGlobals()
	})

	var tokenMu sync.Mutex
	current := "tok-A"
	tokenFunc := func() string {
		tokenMu.Lock()
		defer tokenMu.Unlock()
		return current
	}

	require.NoError(t, Init(context.Background(), "ox-cli-test", srv.URL, tokenFunc))
	require.True(t, Enabled())

	_, span := StartCommand(context.Background(), "ox test-cmd")
	span.End()
	Shutdown(context.Background())

	resetGlobals()
	tokenMu.Lock()
	current = "tok-B"
	tokenMu.Unlock()

	headers := http.Header{"X-Sageox-Actor": {"agent"}, "X-Sageox-Agent-Type": {"codex"}}
	require.NoError(t, InitWithHeaders(context.Background(), "ox-cli-test", srv.URL, tokenFunc, headers))
	headers["X-Sageox-Actor"][0] = "changed"
	headers.Set("X-Sageox-Agent-Type", "changed")
	_, span2 := StartCommand(context.Background(), "ox test-cmd-2")
	span2.End()
	Shutdown(context.Background())

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, seen, "exporter should have made at least one request")
	bearers := make([]string, 0, len(seen))
	for _, h := range seen {
		bearer := h.Get("Authorization")
		bearers = append(bearers, bearer)
		assert.True(t, strings.HasPrefix(bearer, "Bearer "), "every export must carry Bearer header, got %q", bearer)
		if bearer == "Bearer tok-A" {
			assert.Empty(t, h.Get("X-Sageox-Actor"), "Init keeps daemon exports actor-free")
			assert.Empty(t, h.Get("X-Sageox-Agent-Type"))
		} else {
			assert.Equal(t, "agent", h.Get("X-Sageox-Actor"))
			assert.Equal(t, "codex", h.Get("X-Sageox-Agent-Type"))
		}
	}
	// At least one batch from each phase should reflect its rotated token.
	assert.Contains(t, bearers, "Bearer tok-A")
	assert.Contains(t, bearers, "Bearer tok-B")
}

// TestInit_NilTokenFuncSendsUnauthenticated verifies that passing nil
// tokenFunc is a no-op for header injection (the server will then 401,
// which matches "logged out" behavior). Documents the contract.
func TestInit_NilTokenFuncSendsUnauthenticated(t *testing.T) {
	resetGlobals()

	var (
		mu   sync.Mutex
		seen []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	require.NoError(t, Init(context.Background(), "ox-cli-test", srv.URL, nil))
	_, span := StartCommand(context.Background(), "ox test-cmd")
	span.End()
	Shutdown(context.Background())

	mu.Lock()
	defer mu.Unlock()
	for _, h := range seen {
		assert.Empty(t, h, "nil tokenFunc must not inject Authorization")
	}
}

// TestInit_EmptyTokenDropsClientSide verifies that a tokenFunc returning ""
// (e.g. user logged out / token expired) drops the OTLP batch client-side
// rather than sending it. The JWT-gated proxy would only 401 an
// unauthenticated batch, so sending it just churns the server's error
// pipeline (the ox-w9yc5 401 surge). Mirrors the browser SDK's 204 no-JWT
// drop in apps/web/src/lib/otel-browser.ts.
// Failure prevented: logged-out CLIs/daemons emitting 401s on every export.
func TestInit_EmptyTokenDropsClientSide(t *testing.T) {
	resetGlobals()

	var (
		mu   sync.Mutex
		seen []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	require.NoError(t, Init(context.Background(), "ox-cli-test", srv.URL, func() string { return "" }))
	_, span := StartCommand(context.Background(), "ox test-cmd")
	span.End()
	Shutdown(context.Background())

	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, seen, "empty token must drop the batch client-side; no request should reach the server")
}

// TestInit_TokenTransitionDropsThenSends verifies the drop is evaluated
// per-export: while logged out (token "") nothing is sent, and once a token
// becomes available (login) the next export reaches the server with the
// Bearer header — without re-Init. Guards the per-export contract for the
// long-running daemon (logout → login mid-process).
func TestInit_TokenTransitionDropsThenSends(t *testing.T) {
	resetGlobals()

	var (
		mu   sync.Mutex
		seen []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	var tokenMu sync.Mutex
	current := "" // start logged out
	tokenFunc := func() string {
		tokenMu.Lock()
		defer tokenMu.Unlock()
		return current
	}

	require.NoError(t, Init(context.Background(), "ox-cli-test", srv.URL, tokenFunc))

	// logged out: export is dropped client-side
	_, span := StartCommand(context.Background(), "ox test-cmd")
	span.End()
	Shutdown(context.Background())

	mu.Lock()
	require.Empty(t, seen, "logged-out export must not reach the server")
	mu.Unlock()

	// login: token now available, next export must be sent + authenticated
	resetGlobals()
	tokenMu.Lock()
	current = "tok-after-login"
	tokenMu.Unlock()

	require.NoError(t, Init(context.Background(), "ox-cli-test", srv.URL, tokenFunc))
	_, span2 := StartCommand(context.Background(), "ox test-cmd-2")
	span2.End()
	Shutdown(context.Background())

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, seen, "post-login export must reach the server")
	for _, h := range seen {
		assert.Equal(t, "Bearer tok-after-login", h, "post-login export must carry the bearer")
	}
}

func resetGlobals() {
	mu.Lock()
	defer mu.Unlock()
	rootCtx = nil
	rootSpan = nil
	tracer = nil
	shutFn = nil
	extraProcessors = nil
}

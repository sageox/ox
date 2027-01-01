package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/telemetry"
	"github.com/sageox/ox/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureTelemetry makes commands report to a local server, and returns a
// function that waits for the next event it receives.
func captureTelemetry(t *testing.T) (client *telemetry.Client, next func() telemetry.Event) {
	t.Helper()
	events := make(chan telemetry.Event, 16)
	server := testguard.SafeMockServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var batch telemetry.Batch
		if assert.NoError(t, json.NewDecoder(r.Body).Decode(&batch)) {
			for _, event := range batch.Events {
				events <- event
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	client = telemetry.NewClient("ses_test", telemetry.WithEnabled(true), telemetry.WithBaseURL(server.URL))
	prior := cliCtx
	cliCtx = &cli.Context{TelemetryClient: client}
	t.Cleanup(func() { cliCtx = prior })
	return client, func() telemetry.Event {
		t.Helper()
		select {
		case event := <-events:
			return event
		case <-time.After(30 * time.Second):
			t.Fatal("no telemetry event arrived")
			return telemetry.Event{}
		}
	}
}

func TestTelemetry_InstanceStart(t *testing.T) {
	client, next := captureTelemetry(t)
	trackInstanceStart(&agentinstance.Instance{
		AgentID: "OxTel1", ServerSessionID: "ses_server", AgentType: "codex", Model: "model-x", PrimeCallCount: 2,
	})
	client.Flush()
	event := next()
	assert.Equal(t, telemetry.EventSessionStart, event.Type)
	assert.Equal(t, "OxTel1", event.AgentID)
	assert.Equal(t, "ses_server", event.SessionID)
	assert.Equal(t, "codex", event.AgentType)
	assert.Equal(t, "model-x", event.Model)
	assert.Equal(t, 2, event.PrimeCallCount)
	assert.True(t, event.Success)
}

// Failure prevented: the compression event loses its outcome or its final-stage
// sizes, or names the session or its path.
func TestTelemetry_SummaryInputOptimized(t *testing.T) {
	_, next := captureTelemetry(t)
	raw := filepath.Join(t.TempDir(), "2026-04-23T00-00-private-OxTel2", "raw.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(raw), 0o755))
	require.NoError(t, os.WriteFile(raw, []byte(`{"type":"header"}`+"\n"+
		`{"type":"user","content":"hello"}`+"\n"+`{"type":"assistant","content":"hi"}`+"\n"), 0o600))
	require.NotEmpty(t, writeOptimizedJSONLForSummary(raw, t.TempDir(), "2026-04-23T00-00-private-OxTel2"))

	event := next()
	assert.Equal(t, telemetry.EventTokenoptRun, event.Type)
	assert.True(t, event.Success)
	assert.Equal(t, "ok", event.Metadata["outcome"])
	assert.Equal(t, event.Metadata["byte_reduction_pct"], event.Metadata["reduction_pct"])
	assert.NotEmpty(t, event.Metadata["final_bytes_out"])
	assert.NotEmpty(t, event.Metadata["session_hash"])
	for key, value := range event.Metadata {
		assert.NotContains(t, value, "private", key)
	}
}

func TestTelemetry_SummaryPushed(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git remote")
	}
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	bare, ledger := filepath.Join(t.TempDir(), "ledger.git"), filepath.Join(t.TempDir(), "ledger")
	initBareRemote(t, bare)
	require.NoError(t, exec.Command("git", "clone", "-q", bare, ledger).Run())
	runGit(t, ledger, "commit", "--allow-empty", "--no-verify", "-m", "initial")
	runGit(t, ledger, "push", "-u", "origin", "HEAD")
	const name = "2026-08-31T12-00-coworker-OxTel3"
	dir := filepath.Join(ledger, "sessions", name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, lfs.WriteSessionMetaOnly(dir, lfs.NewSessionMeta(name, "Coworker", "OxTel3", "claude-code", time.Now()).Build()))
	summary := filepath.Join(t.TempDir(), "summary.json")
	require.NoError(t, os.WriteFile(summary, []byte(`{"title":"A fixed bug","summary":"The coworker found the cause and shipped the fix with a test.",`+
		`"outcome":"success","key_actions":["found the cause","shipped the fix"],"quality_category":"upload","quality_score":0.9}`), 0o600))

	_, next := captureTelemetry(t)
	out := pushSummaryToLedger(summary, dir)
	require.True(t, out.Success, "%+v", out)
	event := next()
	assert.Equal(t, telemetry.EventSessionPushSummary, event.Type)
	assert.Equal(t, "0.90", event.Metadata["quality_score"])
	assert.NotEmpty(t, event.Metadata["push_ms"])
}

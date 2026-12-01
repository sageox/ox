package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// distillHarness is a repo with one pending observation, a signed-in token, and
// a fake SageOx API. It drives the real runAgentDistill, not a helper.
type distillHarness struct {
	projectRoot string
	requests    []map[string]json.RawMessage
	out         *bytes.Buffer
}

func newDistillHarness(t *testing.T, answer func(call int, w http.ResponseWriter)) *distillHarness {
	t.Helper()
	h := &distillHarness{out: &bytes.Buffer{}}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/teams/team_abc/memory/distill", r.URL.Path)
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var req map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &req))
		h.requests = append(h.requests, req)
		w.Header().Set("Content-Type", "application/json")
		answer(len(h.requests), w)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("SAGEOX_TOKEN", "")
	t.Setenv("SAGEOX_ENDPOINT", srv.URL)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	h.projectRoot = createInitializedProjectWithConfig(t, &config.ProjectConfig{
		RepoID:   "repo_distill",
		Endpoint: srv.URL,
		TeamID:   "team_abc",
	})
	t.Chdir(h.projectRoot)
	require.NoError(t, auth.SaveTokenForEndpoint(srv.URL, &auth.StoredToken{
		AccessToken: "test-access-token",
		ExpiresAt:   time.Now().Add(time.Hour),
	}))

	teamDir := filepath.Join(t.TempDir(), "team")
	dayDir := filepath.Join(teamDir, "memory", ".observations", "2026-12-01")
	require.NoError(t, os.MkdirAll(dayDir, 0o755))
	require.NoError(t, config.SaveLocalConfig(h.projectRoot, &config.LocalConfig{
		TeamContexts: []config.TeamContext{{TeamID: "team_abc", TeamName: "Acme", Path: teamDir}},
	}))
	obs := `{"schema_version":"1","recorded_at":"2026-12-01T12:00:00Z"}` + "\n" +
		`{"content":"chose the daily digest"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dayDir, "a.jsonl"), []byte(obs), 0o644))
	return h
}

func (h *distillHarness) run(summary string) error {
	cmd := &cobra.Command{}
	cmd.Flags().String("summary", "", "")
	cmd.SetOut(h.out)
	if summary != "" {
		_ = cmd.Flags().Set("summary", summary)
	}
	return runAgentDistill(nil, cmd)
}

func (h *distillHarness) stateExists() bool {
	_, err := os.Stat(filepath.Join(h.projectRoot, ".sageox", "distill-state.json"))
	return err == nil
}

// Against the new server: no summary is sent, the server builds a digest and
// answers 202, and the person is told where the summary came from.
func TestRunAgentDistill_ServerDigest(t *testing.T) {
	h := newDistillHarness(t, func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"summary_source":"server_digest","a_future_field":true}`))
	})

	require.NoError(t, h.run(""))

	require.Len(t, h.requests, 1)
	assert.NotContains(t, h.requests[0], "summary", "no client summary exists, so none is sent")
	assert.Contains(t, h.out.String(), "Distilled 1 observations")
	assert.Contains(t, h.out.String(), "server digest")
	assert.True(t, h.stateExists(), "an accepted distill advances the since marker")
}

// A summary the caller supplies goes to the server unchanged.
func TestRunAgentDistill_ClientSummaryIsSent(t *testing.T) {
	h := newDistillHarness(t, func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"summary_source":"client"}`))
	})

	require.NoError(t, h.run("We chose the daily digest."))

	require.Len(t, h.requests, 1)
	assert.JSONEq(t, `"We chose the daily digest."`, string(h.requests[0]["summary"]))
	assert.Contains(t, h.out.String(), "client")
}

// 409 means a distill for the day is already running. The CLI must say so,
// leave the since marker alone, and a retry must send the same observation.
func TestRunAgentDistill_ConflictKeepsMarkerAndRetries(t *testing.T) {
	h := newDistillHarness(t, func(call int, w http.ResponseWriter) {
		if call == 1 {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"CONFLICT","message":"distill already running, try again shortly"}}`))
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"summary_source":"server_digest"}`))
	})

	err := h.run("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already running")
	assert.Contains(t, err.Error(), "try again")
	assert.NotContains(t, err.Error(), `{"error"`)
	assert.False(t, h.stateExists(), "a 409 must not advance the since marker")

	require.NoError(t, h.run(""), "the next run retries and succeeds")
	require.Len(t, h.requests, 2)
	assert.JSONEq(t, string(h.requests[0]["observations"]), string(h.requests[1]["observations"]),
		"the retry carries the same observations")
	assert.True(t, h.stateExists())
}

// Against the server before the digest ships: 400 "summary is required". The
// person sees the server's words and a way forward, not an echoed JSON body.
func TestRunAgentDistill_SummaryRequiredPointsAtFlag(t *testing.T) {
	h := newDistillHarness(t, func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"BAD_REQUEST","message":"summary is required"}}`))
	})

	err := h.run("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "summary is required")
	assert.Contains(t, err.Error(), "--summary")
	assert.NotContains(t, err.Error(), `{"error"`)
	assert.False(t, h.stateExists())
}

// The hint hangs on the 400 status, not on the server's wording: a reworded
// message must still point at --summary, and a summary already sent must not
// be told to send one.
func TestRunAgentDistill_BadRequestHintDoesNotDependOnWording(t *testing.T) {
	answer := func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"BAD_REQUEST","message":"a digest needs text from the client"}}`))
	}

	t.Run("no summary sent", func(t *testing.T) {
		err := newDistillHarness(t, answer).run("")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "a digest needs text from the client")
		assert.Contains(t, err.Error(), "--summary")
	})
	t.Run("summary already sent", func(t *testing.T) {
		err := newDistillHarness(t, answer).run("We chose the daily digest.")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "a digest needs text from the client")
		assert.NotContains(t, err.Error(), "--summary")
	})
}

// A summary is Markdown the caller wrote. It goes to the server as given, with
// its leading indentation; only a blank one counts as no summary.
func TestRunAgentDistill_SummaryKeepsItsText(t *testing.T) {
	answer := func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) }
	indented := "    code block first\n\nthen prose"

	h := newDistillHarness(t, answer)
	require.NoError(t, h.run(indented))
	require.Len(t, h.requests, 1)
	assert.JSONEq(t, `"    code block first\n\nthen prose"`, string(h.requests[0]["summary"]))

	blank := newDistillHarness(t, answer)
	require.NoError(t, blank.run("  \n\t "))
	require.Len(t, blank.requests, 1)
	assert.NotContains(t, blank.requests[0], "summary", "a blank summary is no summary")
}

// Other failures show the server's message, not a bare failure.
func TestRunAgentDistill_ServerErrorTextIsShown(t *testing.T) {
	h := newDistillHarness(t, func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"INTERNAL","message":"digest model unavailable"}}`))
	})

	err := h.run("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "digest model unavailable")
	assert.Contains(t, err.Error(), "500")
	assert.NotContains(t, err.Error(), `{"error"`)
	assert.False(t, h.stateExists())
}

// A summary leaves the machine, so a possible credential in it is refused
// before any request, and the since marker stays where it was.
func TestRunAgentDistill_SummaryWithSecretIsRefused(t *testing.T) {
	h := newDistillHarness(t, func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) })
	// synthetic GitHub token, assembled at run time so no scanner sees a literal
	secret := "ghp_" + "x7Qm2LpR9vTkW4nZ8aYc1HdB5fJeG3sUoXiN"

	err := h.run("Rotated the deploy token " + secret + " today.")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "possible secret")
	assert.NotContains(t, err.Error(), secret, "the refusal never echoes the value")
	assert.Empty(t, h.requests, "nothing is sent")
	assert.False(t, h.stateExists(), "the since marker does not move")

	require.NoError(t, h.run("Rotated the deploy token today."), "a clean summary goes through")
}

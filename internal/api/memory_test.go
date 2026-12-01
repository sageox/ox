package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDistillMemory_Success(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Contains(t, r.URL.Path, "/api/v1/teams/team_abc/memory/distill")
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))

		// verify request body
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)

		var req DistillRequest
		require.NoError(t, json.Unmarshal(body, &req))
		assert.Len(t, req.Observations, 2)
		assert.Equal(t, "obs1", req.Observations[0].Content)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(DistillResponse{
			Summary:   "Distilled summary of observations",
			UpdatedAt: "2025-01-01T00:00:00Z",
		})
	}))
	defer srv.Close()

	client := &RepoClient{
		baseURL:    srv.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		authToken:  "test-token",
	}

	req := &DistillRequest{
		Observations: []DistillObservation{
			{Content: "obs1", RecordedAt: "2025-01-01T00:00:00Z"},
			{Content: "obs2", RecordedAt: "2025-01-02T00:00:00Z"},
		},
		DateRange: [2]string{"2025-01-01T00:00:00Z", "2025-01-02T00:00:00Z"},
	}

	resp, err := client.DistillMemory("team_abc", req)
	require.NoError(t, err)
	assert.Equal(t, "Distilled summary of observations", resp.Summary)
	assert.Equal(t, "2025-01-01T00:00:00Z", resp.UpdatedAt)
}

func TestDistillMemory_Unauthorized(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte("invalid token"))
	}))
	defer srv.Close()

	client := &RepoClient{
		baseURL:    srv.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		authToken:  "bad-token",
	}

	_, err := client.DistillMemory("team_abc", &DistillRequest{})
	assert.ErrorIs(t, err, ErrUnauthorized)
}

func TestDistillMemory_ServerError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("internal error"))
	}))
	defer srv.Close()

	client := &RepoClient{
		baseURL:    srv.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}

	_, err := client.DistillMemory("team_abc", &DistillRequest{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "500")
}

func TestDistillMemory_ServerErrorEmptyBody(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	client := &RepoClient{
		baseURL:    srv.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}

	_, err := client.DistillMemory("team_abc", &DistillRequest{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "502")
}

func TestDistillMemory_MalformedResponse(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not json"))
	}))
	defer srv.Close()

	client := &RepoClient{
		baseURL:    srv.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}

	_, err := client.DistillMemory("team_abc", &DistillRequest{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "decode response")
}

func TestDistillMemory_NetworkError(t *testing.T) {
	t.Parallel()

	client := &RepoClient{
		baseURL:    "http://127.0.0.1:1", // port that won't be listening
		httpClient: &http.Client{Timeout: 1 * time.Second},
	}

	_, err := client.DistillMemory("team_abc", &DistillRequest{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "network error")
}

func TestDistillMemory_NoAuthToken(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// verify no Authorization header sent
		assert.Empty(t, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(DistillResponse{Summary: "ok"})
	}))
	defer srv.Close()

	client := &RepoClient{
		baseURL:    srv.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		// no authToken set
	}

	resp, err := client.DistillMemory("team_abc", &DistillRequest{})
	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Summary)
}

func newDistillTestClient(t *testing.T, h http.HandlerFunc) *RepoClient {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &RepoClient{
		baseURL:    srv.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		authToken:  "test-token",
	}
}

// The server builds a digest when the request carries no summary, so an empty
// summary must be absent from the body, not sent as "".
func TestDistillMemory_SummaryOnlySentWhenSet(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		summary     string
		wantPresent bool
	}{
		{"no summary leaves the key out", "", false},
		{"client summary is sent", "Shipped the memory fix", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var raw map[string]json.RawMessage
			client := newDistillTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				require.NoError(t, json.Unmarshal(body, &raw))
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{}`))
			})

			_, err := client.DistillMemory("team_abc", &DistillRequest{Summary: tt.summary})
			require.NoError(t, err)

			got, present := raw["summary"]
			assert.Equal(t, tt.wantPresent, present)
			if tt.wantPresent {
				assert.JSONEq(t, `"`+tt.summary+`"`, string(got))
			}
		})
	}
}

// 202 is the success answer once the server builds the digest. A newer server
// may add fields; the reader keeps the ones it knows and ignores the rest.
func TestDistillMemory_AcceptedKeepsSummarySource(t *testing.T) {
	t.Parallel()

	client := newDistillTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"summary_source":"server_digest","a_future_field":{"x":1}}`))
	})

	resp, err := client.DistillMemory("team_abc", &DistillRequest{})
	require.NoError(t, err)
	assert.Equal(t, "server_digest", resp.SummarySource)
}

func TestDistillMemory_AcceptedEmptyBody(t *testing.T) {
	t.Parallel()

	client := newDistillTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})

	resp, err := client.DistillMemory("team_abc", &DistillRequest{})
	require.NoError(t, err)
	assert.Empty(t, resp.SummarySource)
}

// A rejected request must reach the caller as the server wrote it: status,
// code, and message, so the caller can branch on 409 without parsing text.
func TestDistillMemory_RejectionCarriesServerText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		status     int
		body       string
		wantCode   string
		wantMsg    string
		wantInText string
	}{
		{"nested envelope", http.StatusConflict,
			`{"error":{"code":"CONFLICT","message":"distill already running, try again shortly"}}`,
			"CONFLICT", "distill already running, try again shortly", "distill already running"},
		{"flat envelope", http.StatusBadRequest,
			`{"error":"summary is required"}`,
			"", "summary is required", "summary is required"},
		{"plain text", http.StatusBadGateway,
			`upstream down`,
			"", "upstream down", "upstream down"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := newDistillTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})

			_, err := client.DistillMemory("team_abc", &DistillRequest{})
			var statusErr *HTTPStatusError
			require.ErrorAs(t, err, &statusErr)
			assert.Equal(t, tt.status, statusErr.StatusCode)
			assert.Equal(t, tt.wantCode, statusErr.Code)
			assert.Equal(t, tt.wantMsg, statusErr.Message)
			assert.Contains(t, err.Error(), tt.wantInText)
			assert.NotContains(t, err.Error(), `{"error"`, "the envelope is parsed, not echoed")
		})
	}
}

package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func previewTestClient(url string) *RepoClient {
	return &RepoClient{
		baseURL:    url,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
		authToken:  "test-token",
	}
}

func TestSetTeamPreview(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		enrolled bool
		wantBody string
	}{
		{"on", true, `{"enrolled":true}`},
		{"off", false, `{"enrolled":false}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPut, r.Method)
				assert.Equal(t, "/api/v1/teams/team_abc/preview/attest", r.URL.Path)
				assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				body, _ := io.ReadAll(r.Body)
				assert.JSONEq(t, tt.wantBody, string(body))
				_, _ = w.Write([]byte(`{"key":"attest","team_id":"team_abc","enrolled":true,"enrollment":"on","default_enabled":false,"effective_enabled":true}`))
			}))
			defer srv.Close()

			got, err := previewTestClient(srv.URL).SetTeamPreview(context.Background(), "team_abc", "attest", tt.enrolled)
			require.NoError(t, err)
			assert.Equal(t, "attest", got.Key)
			assert.Equal(t, "team_abc", got.TeamID)
			assert.Equal(t, "on", got.Enrollment)
			assert.True(t, got.EffectiveEnabled)
		})
	}
}

func TestGetTeamPreview(t *testing.T) {
	t.Parallel()
	const list = `{"sets":[{"set":"Repositories","items":[
		{"key":"other","enrollment":"on","effective_enabled":true},
		{"key":"attest","enrollment":"inherit","default_enabled":true,"effective_enabled":true}]}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/teams/acme/preview", r.URL.Path)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(list))
	}))
	defer srv.Close()
	c := previewTestClient(srv.URL)

	got, err := c.GetTeamPreview(context.Background(), "acme", "attest")
	require.NoError(t, err)
	assert.Equal(t, "inherit", got.Enrollment)
	assert.True(t, got.DefaultEnabled)
	assert.True(t, got.EffectiveEnabled)

	_, err = c.GetTeamPreview(context.Background(), "acme", "missing")
	assert.ErrorIs(t, err, ErrTeamPreviewNotFound)
}

func TestTeamPreviewErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		status     int
		body       string
		want       error
		wantReason string
	}{
		{"unauthorized", 401, `{"error":"Unauthorized"}`, ErrUnauthorized, ""},
		{"forbidden keeps server reason", 403, `{"success":false,"error":"only a team owner or admin can change team Preview"}`, ErrTeamPreviewForbidden, "only a team owner or admin can change team Preview"},
		{"not found with json body", 404, `{"success":false,"error":"team not found"}`, ErrTeamPreviewNotFound, "team not found"},
		{"not found with nested json body", 404, `{"error":{"code":"NOT_FOUND","message":"team not found"}}`, ErrTeamPreviewNotFound, "team not found"},
		{"unrouted 404", 404, `404 page not found`, ErrTeamPreviewUnsupported, ""},
		// the live router answers an unknown path in the handler's flat JSON shape
		{"router route not registered", 404, "{\"error\":\"route not registered\"}\n", ErrTeamPreviewUnsupported, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			_, err := previewTestClient(srv.URL).SetTeamPreview(context.Background(), "team_abc", "attest", true)
			require.Error(t, err)
			assert.ErrorIs(t, err, tt.want)
			assert.Equal(t, tt.wantReason, TeamPreviewReason(err))
		})
	}
}

func TestSetTeamPreviewRejectsBadTeamRef(t *testing.T) {
	t.Parallel()
	c := previewTestClient("http://127.0.0.1:0")
	for _, ref := range []string{"", ".", ".."} {
		_, err := c.SetTeamPreview(context.Background(), ref, "attest", true)
		assert.ErrorIs(t, err, ErrInvalidTeamRef, "ref %q", ref)
	}
}

// a followed redirect would turn the PUT into a GET and report a write that never happened
func TestSetTeamPreviewDoesNotFollowRedirect(t *testing.T) {
	t.Parallel()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("redirect was followed: %s %s", r.Method, r.URL.Path)
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	_, err := previewTestClient(srv.URL).SetTeamPreview(context.Background(), "team_abc", "attest", true)
	require.Error(t, err)
}

// a 2xx that omits the state must never read as "off", or as a confirmed write
func TestTeamPreviewRejectsIncompleteReply(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		method  string
		body    string
		wantErr error
		wantOn  bool
	}{
		{"put empty object", http.MethodPut, `{}`, ErrTeamPreviewIncomplete, false},
		{"put null", http.MethodPut, `null`, ErrTeamPreviewIncomplete, false},
		{"put without effective_enabled", http.MethodPut, `{"key":"attest","enrollment":"off"}`, ErrTeamPreviewIncomplete, false},
		{"put explicit false is a real answer", http.MethodPut, `{"key":"attest","enrollment":"off","effective_enabled":false}`, nil, false},
		{"get empty object", http.MethodGet, `{}`, ErrTeamPreviewIncomplete, false},
		{"get null", http.MethodGet, `null`, ErrTeamPreviewIncomplete, false},
		{"get item without effective_enabled", http.MethodGet, `{"sets":[{"items":[{"key":"attest","enrollment":"on","default_enabled":false}]}]}`, ErrTeamPreviewIncomplete, false},
		// a read reports the team's setting and its default; neither may be invented
		{"get item with only effective_enabled", http.MethodGet, `{"sets":[{"items":[{"key":"attest","effective_enabled":false}]}]}`, ErrTeamPreviewIncomplete, false},
		{"get item without enrollment", http.MethodGet, `{"sets":[{"items":[{"key":"attest","default_enabled":false,"effective_enabled":false}]}]}`, ErrTeamPreviewIncomplete, false},
		{"get item with empty enrollment", http.MethodGet, `{"sets":[{"items":[{"key":"attest","enrollment":"","default_enabled":false,"effective_enabled":false}]}]}`, ErrTeamPreviewIncomplete, false},
		{"get item without default_enabled", http.MethodGet, `{"sets":[{"items":[{"key":"attest","enrollment":"inherit","effective_enabled":false}]}]}`, ErrTeamPreviewIncomplete, false},
		{"get empty list means not offered", http.MethodGet, `{"sets":[]}`, ErrTeamPreviewNotFound, false},
		{"get explicit false is a real answer", http.MethodGet, `{"sets":[{"items":[{"key":"attest","enrollment":"off","default_enabled":false,"effective_enabled":false}]}]}`, nil, false},
		{"get explicit true", http.MethodGet, `{"sets":[{"items":[{"key":"attest","enrollment":"on","default_enabled":false,"effective_enabled":true}]}]}`, nil, true},
		{"get ignores fields it does not know", http.MethodGet, `{"next":"x","sets":[{"items":[{"key":"attest","enrollment":"inherit","default_enabled":true,"effective_enabled":true,"rollout":{"stage":"beta"}}]}]}`, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tt.method, r.Method)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			c := previewTestClient(srv.URL)

			var (
				got *TeamPreviewState
				err error
			)
			if tt.method == http.MethodPut {
				got, err = c.SetTeamPreview(context.Background(), "team_abc", "attest", false)
			} else {
				got, err = c.GetTeamPreview(context.Background(), "team_abc", "attest")
			}
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantOn, got.EffectiveEnabled)
		})
	}
}

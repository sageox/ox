package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/errkind"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// RegisterRepo Tests
// ======

func TestRegisterRepo_HTTP500_ReturnsErrorWithStatusAndURL(t *testing.T) {
	t.Parallel()
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"success":false,"error":"internal server error"}`))
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
	}

	req := &RepoInitRequest{
		RepoID: "repo_test123",
		Type:   "git",
		InitAt: "2025-01-01T00:00:00Z",
	}

	resp, err := client.RegisterRepo(req)

	// must return error
	require.Error(t, err)

	// must return nil response
	assert.Nil(t, resp)

	// error must include HTTP status code
	assert.Contains(t, err.Error(), "500")

	// error must include the URL
	assert.Contains(t, err.Error(), mockServer.URL)

	// error must include response body
	assert.Contains(t, err.Error(), "internal server error")
}

func TestRegisterRepo_HTTP400_ReturnsErrorWithResponseBody(t *testing.T) {
	t.Parallel()
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"success":false,"error":"invalid repo_id format"}`))
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
	}

	req := &RepoInitRequest{
		RepoID: "bad-id",
		Type:   "git",
		InitAt: "2025-01-01T00:00:00Z",
	}

	resp, err := client.RegisterRepo(req)

	require.Error(t, err)
	assert.Nil(t, resp)

	// error must include the API error message
	assert.Contains(t, err.Error(), "invalid repo_id format")
}

func TestRegisterRepo_HTTP404_ReturnsNilNil(t *testing.T) {
	t.Parallel()
	// 404 means endpoint not deployed - graceful degradation
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
	}

	req := &RepoInitRequest{
		RepoID: "repo_test123",
		Type:   "git",
		InitAt: "2025-01-01T00:00:00Z",
	}

	resp, err := client.RegisterRepo(req)

	// 404 should return (nil, nil) for graceful degradation
	assert.NoError(t, err)
	assert.Nil(t, resp)
}

func TestRegisterRepo_NetworkError_ReturnsDescriptiveError(t *testing.T) {
	t.Parallel()
	client := &RepoClient{
		baseURL:    "http://localhost:99999", // invalid port
		httpClient: &http.Client{Timeout: 1 * time.Second},
		version:    "test-version",
	}

	req := &RepoInitRequest{
		RepoID: "repo_test123",
		Type:   "git",
		InitAt: "2025-01-01T00:00:00Z",
	}

	resp, err := client.RegisterRepo(req)

	require.Error(t, err)
	assert.Nil(t, resp)

	// error should indicate network issue
	assert.Contains(t, err.Error(), "network error")
}

func TestRegisterRepo_Success_ReturnsResponse(t *testing.T) {
	t.Parallel()
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// verify request
		assert.Equal(t, "POST", r.Method)
		assert.True(t, strings.HasSuffix(r.URL.Path, "/api/v1/repo/init"))

		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"repo_id":"repo_abc123","team_id":"team_xyz"}`))
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
	}

	req := &RepoInitRequest{
		RepoID: "repo_test123",
		Type:   "git",
		InitAt: "2025-01-01T00:00:00Z",
	}

	resp, err := client.RegisterRepo(req)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "repo_abc123", resp.RepoID)
	assert.Equal(t, "team_xyz", resp.TeamID)
}

func TestRegisterRepo_DuplicateDetection_ParsesExistingRepoFields(t *testing.T) {
	t.Parallel()
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{
			"repo_id":"repo_existing",
			"team_id":"team_xyz",
			"existing_repo_id":"repo_existing",
			"duplicate_warning":"This repository is already registered in this team as repo_existing. Using existing registration."
		}`))
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
	}

	req := &RepoInitRequest{
		RepoID: "repo_new_attempt",
		Type:   "git",
		InitAt: "2025-01-01T00:00:00Z",
	}

	resp, err := client.RegisterRepo(req)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "repo_existing", resp.RepoID)
	assert.Equal(t, "team_xyz", resp.TeamID)
	assert.Equal(t, "repo_existing", resp.ExistingRepoID)
	assert.Contains(t, resp.DuplicateWarning, "already registered")
}

func TestRegisterRepo_NoDuplicate_ExistingRepoFieldsEmpty(t *testing.T) {
	t.Parallel()
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"repo_id":"repo_new","team_id":"team_xyz"}`))
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
	}

	req := &RepoInitRequest{
		RepoID: "repo_new",
		Type:   "git",
		InitAt: "2025-01-01T00:00:00Z",
	}

	resp, err := client.RegisterRepo(req)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "repo_new", resp.RepoID)
	assert.Empty(t, resp.ExistingRepoID)
	assert.Empty(t, resp.DuplicateWarning)
}

// ============================================================================
// GetDoctorIssues Tests
// ======

func TestGetDoctorIssues_Success_ReturnsIssues(t *testing.T) {
	t.Parallel()
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Per ox-alh the client now probes the authed path first
		// (/api/v1/repos/{id}/doctor) and falls back to the legacy public
		// path on 404. Accept either shape so this test exercises the
		// real behavior without coupling to whichever probe is current.
		assert.Equal(t, "GET", r.Method)
		isAuthed := strings.Contains(r.URL.Path, "/api/v1/repos/") &&
			!strings.Contains(r.URL.Path, "/api/v1/public/") &&
			strings.HasSuffix(r.URL.Path, "/doctor")
		isLegacy := strings.Contains(r.URL.Path, "/api/v1/public/repos/") &&
			strings.HasSuffix(r.URL.Path, "/doctor")
		assert.True(t, isAuthed || isLegacy,
			"request path should be the authed or legacy doctor route, got %s", r.URL.Path)

		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{
			"issues": [
				{
					"type": "merge_pending",
					"severity": "warning",
					"title": "Merge pending",
					"description": "Multiple teams working on this repo"
				}
			],
			"checked_at": "2025-01-01T00:00:00Z"
		}`))
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
	}

	resp, err := client.GetDoctorIssues("repo_test123")

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Len(t, resp.Issues, 1)
	assert.Equal(t, "merge_pending", resp.Issues[0].Type)
}

// --- GetDoctorIssues failure cause ---
//
// Failure prevented: `ox doctor` printed "Could not reach SageOx cloud — this
// is normal when offline" for a 401, a 404, a 503 and a garbled body, because
// every failure collapsed into (nil, nil). A user on a working connection was
// told they were offline, and their agent went looking for a network fault.
// The error must carry the cause so the caller can name it.

func TestGetDoctorIssues_FailureCarriesCause(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		handler     http.HandlerFunc
		baseURL     string // overrides the test server when set
		wantStatus  int
		wantOffline bool
	}{
		{
			name: "HTTP 500 is a server answer, not offline",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"internal error"}`))
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "HTTP 503 is a server answer, not offline",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			},
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "HTTP 401 is a rejected token, not offline",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "HTTP 404 on both paths is a server answer, not offline",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name: "a 200 with an unreadable body is a server answer, not offline",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`not valid json`))
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "a connection that breaks mid-response is offline",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "100")
				_, _ = w.Write([]byte("partial")) // closes short of Content-Length
			},
			wantStatus:  0,
			wantOffline: true,
		},
		{
			name: "a 401 whose body breaks mid-read is still a 401",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte("partial"))
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:        "no connection is offline",
			baseURL:     "http://127.0.0.1:1", // nothing listens on port 1
			wantStatus:  0,
			wantOffline: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			baseURL := tt.baseURL
			if baseURL == "" {
				srv := httptest.NewServer(tt.handler)
				defer srv.Close()
				baseURL = srv.URL
			}
			client := &RepoClient{
				baseURL:    baseURL,
				httpClient: &http.Client{Timeout: 2 * time.Second},
				version:    "test-version",
			}

			resp, err := client.GetDoctorIssues("repo_test123")

			assert.Nil(t, resp)
			var reqErr *DoctorRequestError
			require.ErrorAs(t, err, &reqErr, "a failed call must say why it failed")
			assert.Equal(t, tt.wantStatus, reqErr.Status)
			assert.Equal(t, tt.wantOffline, reqErr.Offline())
			assert.NotEmpty(t, reqErr.Error())
		})
	}
}

// Failure prevented: an unusable SAGEOX_ENDPOINT such as "bad%zz" failed while
// the request was built, read as "no response", and doctor told the user to
// wait for the network instead of fixing the setting.
func TestGetDoctorIssues_UnbuildableRequestIsNotOffline(t *testing.T) {
	t.Parallel()
	client := &RepoClient{
		baseURL:    "https://bad%zz",
		httpClient: &http.Client{Timeout: time.Second},
		version:    "test-version",
	}

	resp, err := client.GetDoctorIssues("repo_test123")

	assert.Nil(t, resp)
	var reqErr *DoctorRequestError
	require.ErrorAs(t, err, &reqErr)
	assert.True(t, reqErr.BadRequest)
	assert.False(t, reqErr.Offline(), "a bad endpoint is not a network outage")
}

func TestGetDoctorIssues_EmptyIssues_ReturnsEmptyList(t *testing.T) {
	t.Parallel()
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"issues":[],"checked_at":"2025-01-01T00:00:00Z"}`))
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
	}

	resp, err := client.GetDoctorIssues("repo_test123")

	require.NoError(t, err)
	require.NotNil(t, resp, "want response with empty issues")
	assert.Empty(t, resp.Issues)
}

func TestGetDoctorIssues_WithAuthToken(t *testing.T) {
	t.Parallel()
	var receivedAuth string

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"issues":[],"checked_at":"2025-01-01T00:00:00Z"}`))
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
		authToken:  "test-token-123",
	}

	_, err := client.GetDoctorIssues("repo_test123")

	require.NoError(t, err)

	expectedAuth := "Bearer test-token-123"
	assert.Equal(t, expectedAuth, receivedAuth)
}

func TestNotifyUninstall_Success(t *testing.T) {
	t.Parallel()
	var receivedRepoID string
	var receivedRepoSalt string
	var receivedAuth string

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// extract repo_id from path: /api/v1/repo/{repo_id}/uninstall
		// path parts: ["", "api", "v1", "repo", "{repo_id}", "uninstall"]
		parts := strings.Split(r.URL.Path, "/")
		if len(parts) >= 5 {
			receivedRepoID = parts[4]
		}
		receivedAuth = r.Header.Get("Authorization")

		// read body
		body, _ := io.ReadAll(r.Body)
		var req RepoUninstallRequest
		json.Unmarshal(body, &req)
		receivedRepoSalt = req.RepoSalt

		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
		authToken:  "test-auth-token",
	}

	err := client.NotifyUninstall("repo_test123", "abc123hash")

	require.NoError(t, err)
	assert.Equal(t, "repo_test123", receivedRepoID)
	assert.Equal(t, "abc123hash", receivedRepoSalt)
	assert.Equal(t, "Bearer test-auth-token", receivedAuth)
}

func TestNotifyUninstall_EmptyRepoID(t *testing.T) {
	t.Parallel()

	client := &RepoClient{
		baseURL:    "https://example.com",
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
	}

	err := client.NotifyUninstall("", "abc123hash")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "repo_id is required")
}

func TestNotifyUninstall_Unauthorized(t *testing.T) {
	t.Parallel()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
	}

	err := client.NotifyUninstall("repo_test123", "abc123hash")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "authentication required")
}

func TestNotifyUninstall_Forbidden(t *testing.T) {
	t.Parallel()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
		authToken:  "valid-token",
	}

	err := client.NotifyUninstall("repo_test123", "abc123hash")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not authorized")
}

func TestNotifyUninstall_NotFound(t *testing.T) {
	t.Parallel()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
		authToken:  "valid-token",
	}

	err := client.NotifyUninstall("repo_nonexistent", "abc123hash")

	// 404 should not be an error - repo might not have been registered
	require.NoError(t, err)
}

func TestNotifyUninstall_ServerError(t *testing.T) {
	t.Parallel()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
		authToken:  "valid-token",
	}

	err := client.NotifyUninstall("repo_test123", "abc123hash")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "server error")
}

// ============================================================================
// MergeRepo Tests
// ======

func TestMergeRepo_Success(t *testing.T) {
	t.Parallel()

	var receivedMethod string
	var receivedPath string
	var receivedAuth string
	var receivedBody MergeRepoRequest

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		receivedPath = r.URL.Path
		receivedAuth = r.Header.Get("Authorization")

		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &receivedBody)

		w.Header().Set("X-SageOx-Merge", `{"repo":{"from":"repo_old","to":"repo_new"},"config":{"repo_id":"repo_new"}}`)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{
			"canonical_repo_id": "repo_new",
			"merged_repo_ids": ["repo_old"],
			"redirect": {"repo":{"from":"repo_old","to":"repo_new"}}
		}`))
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
		authToken:  "test-token",
	}

	markers := map[string]json.RawMessage{
		".repo_abc": json.RawMessage(`{"repo_id":"repo_old","repo_salt":"deadbeef"}`),
	}

	resp, redirect, err := client.MergeRepo("repo_old", markers)

	require.NoError(t, err)
	require.NotNil(t, resp)

	assert.Equal(t, "POST", receivedMethod)
	assert.True(t, strings.HasSuffix(receivedPath, "/api/v1/repo/repo_old/merge"))
	assert.Equal(t, "Bearer test-token", receivedAuth)
	assert.Contains(t, receivedBody.RepoMarkers, ".repo_abc")

	assert.Equal(t, "repo_new", resp.Canonical)
	assert.Equal(t, []string{"repo_old"}, resp.Merged)

	require.NotNil(t, redirect)
	assert.Equal(t, "repo_old", redirect.Repo.From)
	assert.Equal(t, "repo_new", redirect.Repo.To)
}

func TestMergeRepo_NotFound(t *testing.T) {
	t.Parallel()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mockServer.Close()

	client := &RepoClient{
		baseURL:    mockServer.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		version:    "test-version",
		authToken:  "valid-token",
	}

	resp, redirect, err := client.MergeRepo("repo_test123", nil)

	assert.NoError(t, err)
	assert.Nil(t, resp)
	assert.Nil(t, redirect)
}

func TestMergeRepo_NetworkError(t *testing.T) {
	t.Parallel()

	client := &RepoClient{
		baseURL:    "http://localhost:99999",
		httpClient: &http.Client{Timeout: 1 * time.Second},
		version:    "test-version",
		authToken:  "valid-token",
	}

	resp, redirect, err := client.MergeRepo("repo_test123", nil)

	require.Error(t, err)
	assert.Nil(t, resp)
	assert.Nil(t, redirect)
	assert.Contains(t, err.Error(), "network error")
}

// TestRegisterRepo_HTTPFailureKind files a rejected registration for usage
// telemetry, without the URL or response body.
// Failure prevented: `ox init` refused for its credentials counted as an
// unexplained failure instead of an auth one.
func TestRegisterRepo_HTTPFailureKind(t *testing.T) {
	t.Parallel()
	tests := []struct {
		status int
		body   string
		kind   errkind.Kind
	}{
		{http.StatusUnauthorized, "", errkind.Auth},
		{http.StatusForbidden, `{"error":"not a member"}`, errkind.Auth},
		{http.StatusInternalServerError, `{"error":"boom"}`, errkind.Other},
	}
	for _, tt := range tests {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tt.status)
			_, _ = w.Write([]byte(tt.body))
		}))
		client := &RepoClient{baseURL: server.URL, httpClient: &http.Client{Timeout: 10 * time.Second}, version: "test-version"}
		_, err := client.RegisterRepo(&RepoInitRequest{RepoID: "repo_test123", Type: "git", InitAt: "2025-01-01T00:00:00Z"})
		server.Close()
		require.Error(t, err)
		assert.Equal(t, tt.kind, errkind.Of(err), "HTTP %d", tt.status)
		assert.Equal(t, fmt.Sprintf("register repo HTTP %d", tt.status), errkind.DetailOf(err))
	}
}

// A 403 from registration means "not a member of this repository's team";
// ox init branches on errors.Is(err, ErrForbidden) to explain that sessions
// will not upload, so the sentinel must survive with or without a body while
// the server's message stays in the text.
func TestRegisterRepo_HTTP403_IsErrForbidden(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"", "you don't have access to this repository"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(body))
		}))
		client := &RepoClient{baseURL: server.URL, httpClient: &http.Client{Timeout: 10 * time.Second}, version: "test-version"}
		_, err := client.RegisterRepo(&RepoInitRequest{RepoID: "repo_test123", Type: "git", InitAt: "2025-01-01T00:00:00Z"})
		server.Close()
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrForbidden, "body %q", body)
		assert.Equal(t, errkind.Auth, errkind.Of(err))
		assert.Contains(t, err.Error(), "HTTP 403")
		assert.Contains(t, err.Error(), body)
		assert.NotContains(t, err.Error(), ErrForbidden.Error(), "the sentinel's own text must not be appended")
	}
}

// Other failures must not be mistaken for a membership refusal.
func TestRegisterRepo_NonForbiddenIsNotErrForbidden(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusUnauthorized, http.StatusBadRequest, http.StatusInternalServerError} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
		}))
		client := &RepoClient{baseURL: server.URL, httpClient: &http.Client{Timeout: 10 * time.Second}, version: "test-version"}
		_, err := client.RegisterRepo(&RepoInitRequest{RepoID: "repo_test123", Type: "git", InitAt: "2025-01-01T00:00:00Z"})
		server.Close()
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrForbidden, "HTTP %d", status)
	}
}

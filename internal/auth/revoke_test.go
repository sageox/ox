package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/sageox/ox/internal/useragent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ======
// RevokeToken Tests - Logout path
// Called by: ox logout
// ======

func TestRevokeOnServer_Success(t *testing.T) {
	t.Parallel()

	var receivedToken string
	var receivedHint string
	var receivedClientID string

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// verify POST method
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))

		// parse form data
		err := r.ParseForm()
		require.NoError(t, err)

		receivedToken = r.FormValue("token")
		receivedHint = r.FormValue("token_type_hint")
		receivedClientID = r.FormValue("client_id")

		// RFC 7009 says return 200 for successful revocation
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()

	client := &AuthClient{
		endpoint: mockServer.URL,
	}

	token := &StoredToken{
		AccessToken:  "access-token-123",
		RefreshToken: "refresh-token-456",
	}

	success := client.revokeOnServer(token)

	assert.True(t, success)
	// should prefer revoking refresh token
	assert.Equal(t, "refresh-token-456", receivedToken)
	assert.Equal(t, "refresh_token", receivedHint)
	assert.Equal(t, ClientID, receivedClientID)
}

func TestRevokeOnServer_FallsBackToAccessToken(t *testing.T) {
	t.Parallel()

	var receivedToken string
	var receivedHint string

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := r.ParseForm()
		require.NoError(t, err)

		receivedToken = r.FormValue("token")
		receivedHint = r.FormValue("token_type_hint")

		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()

	client := &AuthClient{
		endpoint: mockServer.URL,
	}

	// token with no refresh token
	token := &StoredToken{
		AccessToken: "access-token-only",
		// RefreshToken is empty
	}

	success := client.revokeOnServer(token)

	assert.True(t, success)
	assert.Equal(t, "access-token-only", receivedToken)
	assert.Equal(t, "access_token", receivedHint)
}

func TestRevokeOnServer_HTTP400_ReturnsFalse(t *testing.T) {
	t.Parallel()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid_token"}`))
	}))
	defer mockServer.Close()

	client := &AuthClient{
		endpoint: mockServer.URL,
	}

	token := &StoredToken{
		AccessToken:  "invalid-token",
		RefreshToken: "invalid-refresh",
	}

	success := client.revokeOnServer(token)

	assert.False(t, success, "400 should return false")
}

func TestRevokeOnServer_HTTP401_ReturnsFalse(t *testing.T) {
	t.Parallel()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer mockServer.Close()

	client := &AuthClient{
		endpoint: mockServer.URL,
	}

	token := &StoredToken{
		AccessToken: "some-token",
	}

	success := client.revokeOnServer(token)

	assert.False(t, success)
}

func TestRevokeOnServer_HTTP500_ReturnsFalse(t *testing.T) {
	t.Parallel()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"server error"}`))
	}))
	defer mockServer.Close()

	client := &AuthClient{
		endpoint: mockServer.URL,
	}

	token := &StoredToken{
		AccessToken:  "some-token",
		RefreshToken: "some-refresh",
	}

	success := client.revokeOnServer(token)

	assert.False(t, success)
}

func TestRevokeOnServer_NetworkError_ReturnsFalse(t *testing.T) {
	t.Parallel()

	client := &AuthClient{
		endpoint: "http://localhost:99999", // invalid port
	}

	token := &StoredToken{
		AccessToken:  "some-token",
		RefreshToken: "some-refresh",
	}

	success := client.revokeOnServer(token)

	assert.False(t, success, "network error should return false")
}

func TestRevokeOnServer_HandlesTrailingSlash(t *testing.T) {
	t.Parallel()

	var receivedPath string

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()

	// endpoint with trailing slash
	client := &AuthClient{
		endpoint: mockServer.URL + "/",
	}

	token := &StoredToken{
		AccessToken: "token",
	}

	_ = client.revokeOnServer(token)

	// should not have double slashes
	assert.Equal(t, RevokeEndpoint, receivedPath)
}

func TestRevokeToken_NoToken_ReturnsTrue(t *testing.T) {
	t.Parallel()

	// setup temp directory for token storage
	tmpDir, err := os.MkdirTemp("", "auth-revoke-test-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	client := NewAuthClientWithDir(tmpDir)

	// no token file exists
	success, err := client.RevokeToken()

	assert.NoError(t, err)
	assert.True(t, success, "no token = success")
}

func TestRevokeToken_RemovesLocalToken(t *testing.T) {
	t.Parallel()

	// setup temp directory for token storage
	tmpDir, err := os.MkdirTemp("", "auth-revoke-test-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	// create a mock server that returns success
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()

	client := NewAuthClientWithDir(tmpDir)
	client.endpoint = mockServer.URL

	// write a test token
	token := &StoredToken{
		AccessToken:  "test-token",
		RefreshToken: "test-refresh",
		ExpiresAt:    time.Now().Add(1 * time.Hour),
	}
	err = client.SaveToken(token)
	require.NoError(t, err)

	// verify token exists
	loadedToken, err := client.GetToken()
	require.NoError(t, err)
	require.NotNil(t, loadedToken, "token should exist before revoke")

	// revoke
	success, err := client.RevokeToken()

	assert.NoError(t, err)
	assert.True(t, success)

	// verify token was removed from store
	loadedToken, err = client.GetToken()
	assert.NoError(t, err)
	assert.Nil(t, loadedToken, "token should be removed after revoke")
}

func TestRevokeToken_RemovesLocalTokenEvenIfServerFails(t *testing.T) {
	t.Parallel()

	// setup temp directory for token storage
	tmpDir, err := os.MkdirTemp("", "auth-revoke-test-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	// create a mock server that fails
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer mockServer.Close()

	client := NewAuthClientWithDir(tmpDir)
	client.endpoint = mockServer.URL

	// write a test token
	token := &StoredToken{
		AccessToken: "test-token",
	}
	err = client.SaveToken(token)
	require.NoError(t, err)

	// verify token exists before revoke
	loadedToken, err := client.GetToken()
	require.NoError(t, err)
	require.NotNil(t, loadedToken, "token should exist before revoke")

	// revoke - server fails
	success, err := client.RevokeToken()

	// no error, but success=false because server failed
	assert.NoError(t, err)
	assert.False(t, success, "server revocation failed")

	// local token should still be removed from store
	loadedToken, err = client.GetToken()
	assert.NoError(t, err)
	assert.Nil(t, loadedToken, "token should be removed even if server fails")
}

func TestRevokeOnServer_SendsCorrectFormData(t *testing.T) {
	t.Parallel()

	var receivedForm url.Values

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := r.ParseForm()
		require.NoError(t, err)
		receivedForm = r.Form
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()

	client := &AuthClient{
		endpoint: mockServer.URL,
	}

	token := &StoredToken{
		AccessToken:  "access123",
		RefreshToken: "refresh456",
	}

	success := client.revokeOnServer(token)

	assert.True(t, success)

	// verify all form fields
	assert.Equal(t, "refresh456", receivedForm.Get("token"))
	assert.Equal(t, "refresh_token", receivedForm.Get("token_type_hint"))
	assert.Equal(t, ClientID, receivedForm.Get("client_id"))
}

func TestRevokeOnServer_RFC7009Compliance(t *testing.T) {
	t.Parallel()

	// RFC 7009 says the server SHOULD return 200 even for invalid tokens
	// The client should treat 200 as success regardless of body

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// return 200 even though we might say "token not found" in body
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"message":"token not found"}`))
	}))
	defer mockServer.Close()

	client := &AuthClient{
		endpoint: mockServer.URL,
	}

	token := &StoredToken{
		AccessToken: "already-revoked-token",
	}

	success := client.revokeOnServer(token)

	// 200 = success per RFC 7009
	assert.True(t, success)
}

// ======
// RevokeTokenStatus Tests - Structured revocation status
// ======

func TestRevokeTokenStatus_Success(t *testing.T) {
	t.Parallel()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()

	tmpDir, err := os.MkdirTemp("", "auth-revoke-status-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	client := NewAuthClientWithDir(tmpDir)
	client.endpoint = mockServer.URL

	err = client.SaveToken(&StoredToken{
		AccessToken:  "test",
		RefreshToken: "refresh",
		ExpiresAt:    time.Now().Add(1 * time.Hour),
	})
	require.NoError(t, err)

	status, err := client.RevokeTokenStatus()
	assert.NoError(t, err)
	assert.Equal(t, RevocationSuccess, status)
}

func TestRevokeTokenStatus_NoToken(t *testing.T) {
	t.Parallel()

	tmpDir, err := os.MkdirTemp("", "auth-revoke-status-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	client := NewAuthClientWithDir(tmpDir)
	status, err := client.RevokeTokenStatus()
	assert.NoError(t, err)
	assert.Equal(t, RevocationNoToken, status)
}

func TestRevokeTokenStatus_ServerFailed(t *testing.T) {
	t.Parallel()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer mockServer.Close()

	tmpDir, err := os.MkdirTemp("", "auth-revoke-status-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	client := NewAuthClientWithDir(tmpDir)
	client.endpoint = mockServer.URL

	err = client.SaveToken(&StoredToken{AccessToken: "test", ExpiresAt: time.Now().Add(1 * time.Hour)})
	require.NoError(t, err)

	status, err := client.RevokeTokenStatus()
	assert.NoError(t, err)
	assert.Equal(t, RevocationServerFailed, status)

	// token should still be removed locally
	tok, err := client.GetToken()
	assert.NoError(t, err)
	assert.Nil(t, tok)
}

// TestRevokeTokenStatus_LocalRemovalFailureKeepsServerAnswer verifies a failure
// to remove the local copy is told apart from a failure to revoke.
// Failure prevented: with an unreadable auth.json, a revocation the server
// confirmed came back as a bare error, so `ox logout` said "Failed to logout"
// and "server-side sessions may still be active" about a revoked token.
// The negative control: when the token cannot even be loaded, nothing reached
// the server, and the error must not claim otherwise.
func TestRevokeTokenStatus_LocalRemovalFailureKeepsServerAnswer(t *testing.T) {
	var revocations atomic.Int32
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		revocations.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()
	t.Setenv("SAGEOX_ENDPOINT", mockServer.URL)

	for _, tt := range []struct {
		name            string
		envToken        string
		wantStatus      RevocationStatus
		wantLocalOnly   bool
		wantRevocations int32
	}{
		{name: "server confirmed, local copy could not be removed", envToken: "oxp_test_4bDZfN", wantStatus: RevocationSuccess, wantLocalOnly: true, wantRevocations: 1},
		{name: "token could not be loaded, nothing was revoked", wantStatus: RevocationServerFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			revocations.Store(0)
			t.Setenv(EnvVarToken, tt.envToken)
			tmpDir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "auth.json"), []byte("not-json"), 0o600))

			client := NewAuthClientWithDir(tmpDir)
			client.endpoint = mockServer.URL

			status, err := client.RevokeTokenStatus()
			require.Error(t, err, "an unreadable auth.json must be reported")
			assert.Equal(t, tt.wantStatus, status)
			assert.Equal(t, tt.wantLocalOnly, errors.Is(err, ErrLocalTokenNotRemoved), "error: %v", err)
			assert.Equal(t, tt.wantRevocations, revocations.Load())
		})
	}
}

// TestRevokeTokenStatus_PreservesStoredLoginWhenLookupFails verifies a stored
// login that could not be read is kept, not deleted unrevoked.
// Failure prevented: the lookup of the login SAGEOX_TOKEN shadows timed out on
// the auth lock and was skipped, then RemoveToken got the lock and deleted that
// login, leaving its refresh token live on the server with nothing to retry.
func TestRevokeTokenStatus_PreservesStoredLoginWhenLookupFails(t *testing.T) {
	if testing.Short() {
		t.Skip("short: waits out the auth file lock timeout")
	}
	origTimeout, origPoll := authLockTimeout, authLockPoll
	authLockTimeout = 80 * time.Millisecond
	authLockPoll = 10 * time.Millisecond
	t.Cleanup(func() {
		authLockTimeout = origTimeout
		authLockPoll = origPoll
	})
	const envToken, storedToken = "oxp_test_4bDZfN", "stored-refresh"
	var mu sync.Mutex
	var revoked []string
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		mu.Lock()
		revoked = append(revoked, r.PostForm.Get("token"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()
	t.Setenv(EnvVarToken, envToken)
	t.Setenv("SAGEOX_ENDPOINT", mockServer.URL)

	client := NewAuthClientWithDir(t.TempDir())
	client.endpoint = mockServer.URL
	require.NoError(t, client.SaveToken(&StoredToken{
		AccessToken: "stored-access", RefreshToken: storedToken, ExpiresAt: time.Now().Add(time.Hour),
	}))

	authPath, err := client.GetAuthFilePath()
	require.NoError(t, err)
	lock := flock.New(authPath + ".lock")
	locked, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)

	unlock := make(chan error, 1)
	go func() {
		// Hold beyond authLockTimeout so the stored-token lookup fails, then
		// release before RemoveToken's next lock attempt can run.
		time.Sleep(authLockTimeout + 40*time.Millisecond)
		unlock <- lock.Unlock()
	}()

	status, revokeErr := client.RevokeTokenStatus()
	require.NoError(t, <-unlock)

	assert.Equal(t, RevocationSuccess, status)
	require.ErrorIs(t, revokeErr, ErrLocalTokenNotRemoved, "lookup failure must stop local removal")
	mu.Lock()
	assert.Equal(t, []string{envToken}, revoked, "the stored token could not be read and must not be silently discarded")
	mu.Unlock()

	t.Setenv(EnvVarToken, "")
	stored, err := client.GetToken()
	require.NoError(t, err)
	assert.Equal(t, storedToken, stored.RefreshToken, "the stored login must remain available for retry")
}

// TestRevokeTokenStatus_SharedEndpointRevokesEveryCredential verifies logout
// revokes a stored login that SAGEOX_TOKEN shadows on the same endpoint.
// Failure prevented: only the env token was revoked, then the stored login was
// deleted from disk unrevoked, so its refresh token stayed live on the server
// with no local copy left to retry, while logout reported success.
// The negative control: a single credential is revoked once, not twice.
func TestRevokeTokenStatus_SharedEndpointRevokesEveryCredential(t *testing.T) {
	const envToken, storedRefresh = "oxp_test_4bDZfN", "stored-refresh"
	var mu sync.Mutex
	var revoked []string
	rejectStored := false
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		mu.Lock()
		revoked = append(revoked, r.PostForm.Get("token"))
		reject := rejectStored && r.PostForm.Get("token") == storedRefresh
		mu.Unlock()
		if reject {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()
	t.Setenv("SAGEOX_ENDPOINT", mockServer.URL)

	for _, tt := range []struct {
		name         string
		envToken     string
		rejectStored bool
		wantRevoked  []string
		wantStatus   RevocationStatus
	}{
		{name: "env token and stored login are both revoked", envToken: envToken, wantRevoked: []string{envToken, storedRefresh}, wantStatus: RevocationSuccess},
		{name: "a stored login the server rejects is reported unconfirmed", envToken: envToken, rejectStored: true, wantRevoked: []string{envToken, storedRefresh}, wantStatus: RevocationServerFailed},
		{name: "a single credential is revoked once", wantRevoked: []string{storedRefresh}, wantStatus: RevocationSuccess},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mu.Lock()
			revoked, rejectStored = nil, tt.rejectStored
			mu.Unlock()
			t.Setenv(EnvVarToken, tt.envToken)

			client := NewAuthClientWithDir(t.TempDir())
			client.endpoint = mockServer.URL
			require.NoError(t, client.SaveToken(&StoredToken{
				AccessToken: "stored-access", RefreshToken: storedRefresh, ExpiresAt: time.Now().Add(time.Hour),
			}))

			status, err := client.RevokeTokenStatus()
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, status)
			mu.Lock()
			assert.ElementsMatch(t, tt.wantRevoked, revoked, "every distinct credential on the endpoint must reach the server once")
			mu.Unlock()

			t.Setenv(EnvVarToken, "")
			stored, err := client.GetToken()
			require.NoError(t, err)
			assert.Nil(t, stored, "the stored login must be removed after revocation")
		})
	}
}

// TestRevokeTokenStatus_KeepsLoginSavedDuringRevocation verifies logout deletes
// only the stored login it revoked.
// Failure prevented: a concurrent `ox login` or daemon token refresh saved a new
// login while logout waited on the server, then logout deleted it unrevoked, so
// its refresh token stayed live on the server with no local copy left to revoke.
// The negative controls: an unchanged login is still deleted, a login refreshed
// before the re-read is revoked too, and a login another process already
// removed is not reported as changed.
func TestRevokeTokenStatus_KeepsLoginSavedDuringRevocation(t *testing.T) {
	const envToken = "oxp_test_4bDZfN"
	login := func(name string) *StoredToken {
		return &StoredToken{AccessToken: name + "-access", RefreshToken: name + "-refresh", ExpiresAt: time.Now().Add(time.Hour)}
	}
	saveLogin := func(name string) func(*AuthClient) error {
		return func(c *AuthClient) error { return c.SaveToken(login(name)) }
	}
	removeLogin := func(c *AuthClient) error { return c.RemoveToken() }

	var mu sync.Mutex
	var revoked []string
	var client *AuthClient
	var onRevoke map[string]func(*AuthClient) error
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, r.ParseForm())
		tok := r.PostForm.Get("token")
		mu.Lock()
		revoked = append(revoked, tok)
		change, c := onRevoke[tok], client
		mu.Unlock()
		// Change auth.json while this revocation is in flight, as a concurrent
		// `ox login` or daemon token refresh would.
		if change != nil {
			assert.NoError(t, change(c))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()
	t.Setenv("SAGEOX_ENDPOINT", mockServer.URL)

	for _, tt := range []struct {
		name        string
		envToken    string
		onRevoke    map[string]func(*AuthClient) error
		wantRevoked []string
		wantKept    string // refresh token of the login left on disk; "" for none
		wantChanged bool
	}{
		{
			name: "login saved while the shadowed login is revoked is kept", envToken: envToken,
			onRevoke:    map[string]func(*AuthClient) error{"s1-refresh": saveLogin("s2")},
			wantRevoked: []string{envToken, "s1-refresh"}, wantKept: "s2-refresh", wantChanged: true,
		},
		{
			name:        "login refreshed while its refreshed copy is revoked is kept",
			onRevoke:    map[string]func(*AuthClient) error{"s1-refresh": saveLogin("s2"), "s2-refresh": saveLogin("s3")},
			wantRevoked: []string{"s1-refresh", "s2-refresh"}, wantKept: "s3-refresh", wantChanged: true,
		},
		{
			name:        "login refreshed before the re-read is revoked and deleted",
			onRevoke:    map[string]func(*AuthClient) error{"s1-refresh": saveLogin("s2")},
			wantRevoked: []string{"s1-refresh", "s2-refresh"},
		},
		{name: "unchanged login is deleted", envToken: envToken, wantRevoked: []string{envToken, "s1-refresh"}},
		{
			name: "login removed meanwhile is not a change", envToken: envToken,
			onRevoke:    map[string]func(*AuthClient) error{"s1-refresh": removeLogin},
			wantRevoked: []string{envToken, "s1-refresh"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvVarToken, tt.envToken)
			c := NewAuthClientWithDir(t.TempDir())
			c.endpoint = mockServer.URL
			require.NoError(t, c.SaveToken(login("s1")))
			mu.Lock()
			revoked, client, onRevoke = nil, c, tt.onRevoke
			mu.Unlock()

			status, err := c.RevokeTokenStatus()

			t.Setenv(EnvVarToken, "")
			stored, getErr := c.GetToken()
			require.NoError(t, getErr)
			if tt.wantKept == "" {
				assert.Nil(t, stored, "the revoked login must be removed")
			} else if assert.NotNil(t, stored, "a login saved during logout was deleted without being revoked") {
				assert.Equal(t, tt.wantKept, stored.RefreshToken, "the login saved during logout must survive")
			}
			assert.Equal(t, RevocationSuccess, status, "the server's answer must survive a kept login")
			mu.Lock()
			assert.Equal(t, tt.wantRevoked, revoked)
			mu.Unlock()
			assert.Equal(t, tt.wantChanged, errors.Is(err, ErrLoginChanged), "error: %v", err)
			assert.Equal(t, tt.wantChanged, errors.Is(err, ErrLocalTokenNotRemoved), "error: %v", err)
			if !tt.wantChanged {
				assert.NoError(t, err)
			}
		})
	}
}

func TestRevokeTokenStatus_NetworkError(t *testing.T) {
	t.Parallel()

	tmpDir, err := os.MkdirTemp("", "auth-revoke-status-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	client := NewAuthClientWithDir(tmpDir)
	client.endpoint = "http://localhost:99999"

	err = client.SaveToken(&StoredToken{AccessToken: "test", ExpiresAt: time.Now().Add(1 * time.Hour)})
	require.NoError(t, err)

	status, err := client.RevokeTokenStatus()
	assert.NoError(t, err)
	assert.Equal(t, RevocationNetworkError, status)
}

// Failure prevented: both logout revocation paths must identify agent traffic without changing form or status handling.
func TestRevokeOnServer_ActorHeadersAndForm(t *testing.T) {
	useragent.ResetForTesting()
	t.Cleanup(useragent.ResetForTesting)
	useragent.SetActor("agent", "codex")

	for _, implementation := range []struct {
		name   string
		revoke func(string, *StoredToken) RevocationStatus
	}{
		{"legacy", func(baseURL string, token *StoredToken) RevocationStatus {
			if (&AuthClient{endpoint: baseURL}).revokeOnServer(token) {
				return RevocationSuccess
			}
			return RevocationServerFailed
		}},
		{"structured", func(baseURL string, token *StoredToken) RevocationStatus {
			return revokeOnServerAt(context.Background(), baseURL, token)
		}},
	} {
		t.Run(implementation.name, func(t *testing.T) {
			for _, tc := range []struct {
				name                string
				token               StoredToken
				wantToken, wantHint string
				statusCode          int
				wantStatus          RevocationStatus
			}{
				{"refresh", StoredToken{AccessToken: "test-access", RefreshToken: "test-refresh"}, "test-refresh", "refresh_token", http.StatusOK, RevocationSuccess},
				{"access", StoredToken{AccessToken: "test-access"}, "test-access", "access_token", http.StatusOK, RevocationSuccess},
				{"rejected", StoredToken{AccessToken: "test-access"}, "test-access", "access_token", http.StatusBadRequest, RevocationServerFailed},
			} {
				t.Run(tc.name, func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						assert.Equal(t, http.MethodPost, r.Method)
						assert.Equal(t, RevokeEndpoint, r.URL.Path)
						assert.Equal(t, "agent", r.Header.Get(useragent.HeaderActor))
						assert.Equal(t, "codex", r.Header.Get(useragent.HeaderAgentType))
						assert.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
						if assert.NoError(t, r.ParseForm()) {
							assert.Equal(t, url.Values{"token": {tc.wantToken}, "token_type_hint": {tc.wantHint}, "client_id": {ClientID}}, r.PostForm)
						}
						w.WriteHeader(tc.statusCode)
					}))
					t.Cleanup(server.Close)
					assert.Equal(t, tc.wantStatus, implementation.revoke(server.URL, &tc.token))
				})
			}
		})
	}
}

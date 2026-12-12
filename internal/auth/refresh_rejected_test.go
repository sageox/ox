package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sageox/ox/internal/errkind"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRejectedRefresh_NamesTheRemedyAndFilesAsAuth covers a refresh the
// server refuses (400 or 401) in both refresh paths: the package functions
// commands use and the AuthClient copy.
// Failure prevented: a coworker whose sign-in the server dropped sees
// "re-authentication required" with no command to run, and telemetry files
// the failure only as *auth.TokenRefreshError with no status.
func TestRejectedRefresh_NamesTheRemedyAndFilesAsAuth(t *testing.T) {
	t.Parallel()

	paths := map[string]func(token *StoredToken, ep string) error{
		"package refresh": func(token *StoredToken, ep string) error {
			_, err := refreshTokenForEndpoint(token, ep)
			return err
		},
		"AuthClient refresh": func(token *StoredToken, ep string) error {
			_, err := NewAuthClientWithDir(t.TempDir()).WithEndpoint(ep).Handle401Error(token)
			return err
		},
	}

	for name, refresh := range paths {
		for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized} {
			t.Run(fmt.Sprintf("%s/HTTP %d", name, status), func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(map[string]string{
						"error":             "invalid_grant",
						"error_description": "refresh token revoked.",
					})
				}))
				defer server.Close()

				err := refresh(createTestToken(-time.Hour), server.URL)
				require.Error(t, err)

				assert.Contains(t, err.Error(), "re-authentication required: refresh token revoked. Run 'ox login' to re-authenticate.",
					"the message must keep the server's reason and name the command that fixes it")

				var refreshErr *TokenRefreshError
				assert.True(t, errors.As(err, &refreshErr), "callers branch on TokenRefreshError")

				assert.Equal(t, errkind.Auth, errkind.Of(err))
				assert.Equal(t, fmt.Sprintf("token refresh rejected: HTTP %d", status), errkind.DetailOf(err))
			})
		}
	}
}

// TestFailedRefresh_ServerErrorIsNotFiledAsAuth keeps a server fault from
// being reported as a lost sign-in.
// Failure prevented: a 500 from the token endpoint tells the coworker to log
// in again, which cannot help.
func TestFailedRefresh_ServerErrorIsNotFiledAsAuth(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	_, err := refreshTokenForEndpoint(createTestToken(-time.Hour), server.URL)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "ox login")
	assert.NotEqual(t, errkind.Auth, errkind.Of(err))
}

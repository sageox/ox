//go:build !short

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Prime tells the coworker when SageOx can no longer reach their account ---
//
// Failure prevented: a coworker's login lapsed on the server and every prime
// for days said nothing. Sessions quietly stopped streaming and syncing while
// the AI coworker reported SageOx as healthy. The warning existed, but only
// behind an opt-in env flag, and even then the default XML format never
// printed it.

// primeXMLForAuthState runs a real prime, in the XML format the SessionStart
// hook injects, against an initialized project whose stored login is in the
// given state.
func primeXMLForAuthState(t *testing.T, state string) string {
	t.Helper()
	env := initializedE2E(t)

	switch state {
	case "valid":
		// initializedE2E already stored a working login.
	case "expired":
		// The access token has lapsed and the server refuses the refresh,
		// the way it does once the login itself has expired.
		require.NoError(t, auth.SaveTokenForEndpoint(env.Server.URL, &auth.StoredToken{
			AccessToken:  "lapsed-access-token",
			RefreshToken: "lapsed-refresh-token",
			TokenType:    "Bearer",
			ExpiresAt:    time.Now().Add(-time.Hour),
		}))
		env.Handle(auth.TokenEndpoint, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
		})
	case "never":
		require.NoError(t, auth.RemoveTokenForEndpoint(env.Server.URL))
	default:
		t.Fatalf("unknown auth state %q", state)
	}

	var buf bytes.Buffer
	cmd := agentPrimeCmd
	cmd.SetOut(&buf)
	cmd.SetErr(&bytes.Buffer{})
	require.NoError(t, cmd.Flags().Set("agent", "claude-code"))
	require.NoError(t, cmd.Flags().Set("format", "xml"))
	t.Cleanup(func() {
		_ = cmd.Flags().Set("agent", "")
		_ = cmd.Flags().Set("format", "")
		cmd.SetOut(nil)
		cmd.SetErr(nil)
	})

	require.NoError(t, runAgentPrime(cmd, nil), "prime must succeed whatever the login state")
	return buf.String()
}

// userNoticesBlock returns the <user-notices> element of a prime, or "".
func userNoticesBlock(xml string) string {
	start := strings.Index(xml, "<user-notices")
	if start < 0 {
		return ""
	}
	end := strings.Index(xml[start:], "</user-notices>")
	if end < 0 {
		return xml[start:]
	}
	return xml[start : start+end]
}

func TestRunAgentPrime_WarnsTheCoworkerWhenTheirLoginIsUnusable(t *testing.T) {
	tests := []struct {
		state      string
		wantNotice string // "" means no login notice at all
	}{
		{state: "expired", wantNotice: "login for localhost has expired"},
		{state: "never", wantNotice: "Not logged in to"},
		// Negative control: a working login must not be told to sign in.
		{state: "valid", wantNotice: ""},
	}
	for _, tt := range tests {
		t.Run(tt.state, func(t *testing.T) {
			out := primeXMLForAuthState(t, tt.state)
			notices := userNoticesBlock(out)

			if tt.wantNotice == "" {
				assert.NotContains(t, out, `type="auth"`, "a working login must not raise a login notice")
				return
			}
			require.NotEmpty(t, notices, "the login notice must reach the hook's XML, in the block the coworker relays")
			assert.Contains(t, notices, `type="auth"`)
			assert.Contains(t, notices, tt.wantNotice)

			// The warning must not cost the coworker their context: prime
			// still issues an identity and the normal session block.
			assert.Contains(t, out, "<session-context agent_id=", "a signed-out prime must still deliver the session context")
			assert.NotContains(t, out, `status="degraded"`, "a signed-out prime must not fall back to the context-free degraded prime")
		})
	}
}

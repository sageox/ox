package auth

import (
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
)

// AuthClient provides authentication operations with configurable storage location.
// Use NewAuthClient() for production or NewAuthClientWithDir() for testing.
type AuthClient struct {
	configDir string // base config directory (e.g., ~/.config or test temp dir)
	endpoint  string // API endpoint URL

	// knownEndpoints tracks endpoints seen in previous loads within this
	// client's lifetime. Used to detect when another process overwrites
	// auth.json and removes credentials. Instance-scoped so parallel tests
	// with isolated AuthClients don't cross-contaminate.
	knownEndpointsMu sync.Mutex
	knownEndpoints   map[string]struct{}

	// newTicker, when set, replaces time.NewTicker during device-flow polling
	// so tests can verify requested intervals without waiting in wall-clock time.
	newTicker func(d time.Duration) pollTicker
}

type pollTicker struct {
	c     <-chan time.Time
	reset func(time.Duration)
	stop  func()
}

// NewAuthClient creates an AuthClient using the default config directory and endpoint.
func NewAuthClient() *AuthClient {
	return &AuthClient{
		configDir:      "", // empty means use default from config.GetUserConfigDir()
		endpoint:       endpoint.Get(),
		knownEndpoints: make(map[string]struct{}),
	}
}

// NewAuthClientWithDir creates an AuthClient with a custom config directory.
// Primarily used for testing to isolate each test's auth storage.
func NewAuthClientWithDir(configDir string) *AuthClient {
	return &AuthClient{
		configDir:      configDir,
		endpoint:       endpoint.Get(),
		knownEndpoints: make(map[string]struct{}),
	}
}

// WithEndpoint returns a new AuthClient using the specified API endpoint.
// Trailing slashes are stripped to prevent double slashes in URL paths.
func (c *AuthClient) WithEndpoint(ep string) *AuthClient {
	return &AuthClient{
		configDir:      c.configDir,
		endpoint:       strings.TrimSuffix(ep, "/"),
		knownEndpoints: make(map[string]struct{}),
		newTicker:      c.newTicker,
	}
}

// WithImmediatePolling returns a copy of the AuthClient whose device-flow poll
// ticker fires immediately instead of waiting on the RFC 8628 5-second floor.
// Intended for tests that exercise the full login flow against a local server.
func (c *AuthClient) WithImmediatePolling() *AuthClient {
	ticks := make(chan time.Time)
	close(ticks)
	return &AuthClient{
		configDir:      c.configDir,
		endpoint:       c.endpoint,
		knownEndpoints: make(map[string]struct{}),
		newTicker: func(time.Duration) pollTicker {
			return pollTicker{c: ticks, reset: func(time.Duration) {}, stop: func() {}}
		},
	}
}

func (c *AuthClient) newPollTicker(d time.Duration) pollTicker {
	if c.newTicker != nil {
		return c.newTicker(d)
	}
	t := time.NewTicker(d)
	return pollTicker{c: t.C, reset: t.Reset, stop: t.Stop}
}

// getConfigDir returns the effective config directory.
func (c *AuthClient) getConfigDir() string {
	if c.configDir != "" {
		return c.configDir
	}
	return config.GetUserConfigDir()
}

// Endpoint returns the configured API endpoint.
func (c *AuthClient) Endpoint() string {
	return c.endpoint
}

// checkKnownEndpoints compares the loaded store against endpoints this client
// has previously seen. Logs an ERROR if any previously-known endpoint has
// disappeared — this indicates another process may have overwritten auth.json.
func (c *AuthClient) checkKnownEndpoints(store *AuthStore) {
	c.knownEndpointsMu.Lock()
	defer c.knownEndpointsMu.Unlock()

	if c.knownEndpoints == nil {
		c.knownEndpoints = make(map[string]struct{})
	}

	for ep := range c.knownEndpoints {
		if _, ok := store.Tokens[ep]; !ok {
			slog.Error("auth: credential disappeared between loads",
				"endpoint", ep,
				"remaining_endpoints", len(store.Tokens),
				"action", "investigate — another process may have overwritten auth.json")
		}
	}

	for ep := range store.Tokens {
		c.knownEndpoints[ep] = struct{}{}
	}
}

// defaultClient is the package-level client for backward compatibility.
var defaultClient = NewAuthClient()

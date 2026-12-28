package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/logger"
	"github.com/sageox/ox/internal/useragent"
)

// authHTTPTimeout is the timeout for authentication HTTP requests.
// Set to 60 seconds to accommodate slow backend startup (e.g., devcontainer compilation).
const authHTTPTimeout = 60 * time.Second

// The two ways a device flow ends without a login that a person can fix by
// starting over. Callers match them with errors.Is to say what to do next,
// rather than reading the message.
var (
	// ErrDeviceAuthorizationDenied means the request was declined on the approval page.
	ErrDeviceAuthorizationDenied = errors.New("authorization was denied")
	// ErrDeviceCodeExpired means the code lapsed before anyone approved it.
	ErrDeviceCodeExpired = errors.New("device code expired")
)

// DeviceCodeResponse represents the response from the device code endpoint
type DeviceCodeResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// TokenResponse represents the response from the token endpoint.
// SessionToken is a Better Auth fallback — if the server returns session_token
// instead of refresh_token, we use it as the refresh token.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	SessionToken string `json:"session_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

// effectiveRefreshToken returns the refresh token, falling back to session_token
// if refresh_token is empty (Better Auth compatibility).
func (t *TokenResponse) effectiveRefreshToken() string {
	if t.RefreshToken != "" {
		return t.RefreshToken
	}
	if t.SessionToken != "" {
		slog.Warn("server returned session_token instead of refresh_token, using as fallback")
		return t.SessionToken
	}
	return ""
}

// ErrorResponse represents an error response from the API
type ErrorResponse struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// DeviceCodeRequest represents the request body for device code endpoint
type DeviceCodeRequest struct {
	ClientID string `json:"client_id"`
	Scope    string `json:"scope"`
}

// RequestDeviceCode initiates the device authorization flow
func RequestDeviceCode() (*DeviceCodeResponse, error) {
	apiURL := endpoint.Get()
	endpointURL := apiURL + DeviceCodeEndpoint

	// prepare request body as JSON
	reqBody := DeviceCodeRequest{
		ClientID: ClientID,
		Scope:    strings.Join(DefaultScopes, " "),
	}

	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body: %w", err)
	}

	req, err := useragent.NewRequest(context.Background(), "POST", endpointURL, strings.NewReader(string(jsonBody)))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	logger.LogHTTPRequest("POST", endpointURL)
	start := time.Now()

	client := &http.Client{Timeout: authHTTPTimeout}
	resp, err := client.Do(req)
	duration := time.Since(start)
	if err != nil {
		logger.LogHTTPError("POST", endpointURL, err, duration)
		return nil, fmt.Errorf("failed to request device code from %s: %w", endpointURL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	logger.LogHTTPResponse("POST", endpointURL, resp.StatusCode, duration)

	if resp.StatusCode != http.StatusOK {
		var errResp ErrorResponse
		if err := json.Unmarshal(body, &errResp); err == nil && errResp.Error != "" {
			return nil, fmt.Errorf("device code request to %s failed: %s - %s", endpointURL, errResp.Error, errResp.ErrorDescription)
		}
		return nil, fmt.Errorf("device code request to %s failed with status %d: %s", endpointURL, resp.StatusCode, redactedBody(body, resp.Header.Get("Content-Type")))
	}

	var deviceCode DeviceCodeResponse
	if err := json.Unmarshal(body, &deviceCode); err != nil {
		return nil, fmt.Errorf("failed to parse device code response: %w", err)
	}

	return &deviceCode, nil
}

// Login polls for the device authorization and completes the login process
func Login(ctx context.Context, deviceCode *DeviceCodeResponse, statusCallback func(string)) error {
	if statusCallback == nil {
		statusCallback = func(string) {} // no-op
	}

	apiURL := endpoint.Get()
	endpointURL := apiURL + DeviceTokenEndpoint

	// calculate polling parameters
	interval := time.Duration(deviceCode.Interval) * time.Second
	if interval < 5*time.Second {
		interval = 5 * time.Second // minimum 5 second interval
	}

	expiresAt := time.Now().Add(time.Duration(deviceCode.ExpiresIn) * time.Second)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	client := &http.Client{Timeout: authHTTPTimeout}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if time.Now().After(expiresAt) {
				return ErrDeviceCodeExpired
			}

			token, err := pollToken(client, endpointURL, deviceCode.DeviceCode)
			if err != nil {
				// check for specific error types
				if strings.Contains(err.Error(), "authorization_pending") {
					statusCallback("Waiting for authorization...")
					continue
				}
				if strings.Contains(err.Error(), "slow_down") {
					// increase interval as requested by server
					ticker.Reset(interval + 5*time.Second)
					statusCallback("Slowing down polling...")
					continue
				}
				if strings.Contains(err.Error(), "access_denied") {
					return ErrDeviceAuthorizationDenied
				}
				if strings.Contains(err.Error(), "expired_token") {
					return ErrDeviceCodeExpired
				}
				return err
			}

			// log token response details for troubleshooting (visible with -v)
			refreshToken := token.effectiveRefreshToken()
			slog.Debug("device flow token response",
				"has_access_token", token.AccessToken != "",
				"has_refresh_token", token.RefreshToken != "",
				"has_session_token", token.SessionToken != "",
				"using_session_token_as_refresh", token.RefreshToken == "" && token.SessionToken != "",
				"expires_in", token.ExpiresIn,
				"token_type", token.TokenType,
				"scope", token.Scope)

			// exchange opaque token for JWT
			jwtToken, err := exchangeForJWT(ctx, client, apiURL, token.AccessToken)
			if err != nil {
				return fmt.Errorf("failed to exchange token for JWT: %w", err)
			}

			// Prefer JWT as access token; fall back to the opaque session token when the
			// JWT exchange endpoint returns an empty access_token. This is a valid Better
			// Auth configuration where the server does not issue JWTs — the opaque token
			// is the credential. In this mode access_token == refresh_token is expected
			// and intentional (see StoredToken.EffectiveRefreshToken). Do NOT treat this
			// fallback as an error or broken state.
			accessToken := jwtToken.AccessToken
			if accessToken == "" {
				slog.Debug("JWT exchange returned empty access_token, using opaque session token (Better Auth mode)",
					"endpoint", apiURL+"/api/v1/cli/auth/token")
				accessToken = token.AccessToken
			}

			// if device flow omitted refresh_token, use JWT exchange refresh_token when available
			if token.RefreshToken == "" && jwtToken != nil && jwtToken.RefreshToken != "" {
				refreshToken = jwtToken.RefreshToken
			}

			// Userinfo is part of the device flow and authenticates with the opaque
			// session credential. The exchanged JWT is for SageOx API requests.
			userInfo, err := fetchUserInfo(client, apiURL, token.AccessToken)
			if err != nil {
				return fmt.Errorf("failed to fetch user info: %w", err)
			}

			// determine expiration from JWT response or original token
			expiresIn := token.ExpiresIn
			if jwtToken.ExpiresIn > 0 {
				expiresIn = jwtToken.ExpiresIn
			}

			// save JWT token
			storedToken := &StoredToken{
				AccessToken:  accessToken,
				RefreshToken: refreshToken,
				SessionToken: token.SessionToken, // preserve for refresh fallback
				ExpiresAt:    time.Now().Add(time.Duration(expiresIn) * time.Second),
				TokenType:    token.TokenType,
				Scope:        token.Scope,
				UserInfo:     *userInfo,
			}

			if err := SaveToken(storedToken); err != nil {
				return fmt.Errorf("failed to save token: %w", err)
			}

			statusCallback("Successfully authenticated")

			if storedToken.RefreshToken == "" {
				statusCallback("Warning: server did not provide a refresh token. " +
					"You will need to run 'ox login' again when this token expires.")
			}

			return nil
		}
	}
}

// TokenRequest represents the request body for device token endpoint
type TokenRequest struct {
	GrantType  string `json:"grant_type"`
	DeviceCode string `json:"device_code"`
	ClientID   string `json:"client_id"`

	// DeviceLabel identifies the machine minting this token (e.g.
	// "ryan@laptop"), so the account's CLI-sessions list shows which
	// device a session belongs to instead of a bare timestamp. See
	// deviceLabel() for the privacy rationale and the opt-out.
	//
	// omitempty is LOAD-BEARING: when the user opts out, or nothing
	// usable resolves, the key is absent and the request body is
	// byte-identical to what ox sent before this field existed. Older
	// and current backends ignore unknown fields, so this is purely
	// additive — the CLI reads nothing new off the response.
	DeviceLabel string `json:"device_label,omitempty"`
}

// pollToken attempts to exchange the device code for an access token
func pollToken(client *http.Client, endpoint, deviceCode string) (*TokenResponse, error) {
	reqBody := TokenRequest{
		GrantType:   "urn:ietf:params:oauth:grant-type:device_code",
		DeviceCode:  deviceCode,
		ClientID:    ClientID,
		DeviceLabel: deviceLabel(),
	}

	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body: %w", err)
	}

	req, err := useragent.NewRequest(context.Background(), "POST", endpoint, strings.NewReader(string(jsonBody)))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	logger.LogHTTPRequest("POST", endpoint)
	start := time.Now()

	resp, err := client.Do(req)
	duration := time.Since(start)
	if err != nil {
		logger.LogHTTPError("POST", endpoint, err, duration)
		return nil, fmt.Errorf("failed to poll token: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	logger.LogHTTPResponse("POST", endpoint, resp.StatusCode, duration)

	if resp.StatusCode != http.StatusOK {
		var errResp ErrorResponse
		if err := json.Unmarshal(body, &errResp); err == nil && errResp.Error != "" {
			return nil, fmt.Errorf("%s", errResp.Error)
		}
		return nil, fmt.Errorf("token request failed with status %d: %s", resp.StatusCode, redactedBody(body, resp.Header.Get("Content-Type")))
	}

	var token TokenResponse
	if err := json.Unmarshal(body, &token); err != nil {
		return nil, fmt.Errorf("failed to parse token response: %w", err)
	}

	return &token, nil
}

// JWTExchangeResponse represents the response from JWT exchange endpoint
type JWTExchangeResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
}

// exchangeForJWT exchanges an opaque session token for a JWT
func exchangeForJWT(ctx context.Context, client *http.Client, apiURL, opaqueToken string) (*JWTExchangeResponse, error) {
	endpoint := strings.TrimSuffix(apiURL, "/") + "/api/v1/cli/auth/token"

	req, err := useragent.NewRequest(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+opaqueToken)
	req.Header.Set("Accept", "application/json")

	logger.LogHTTPRequest("GET", endpoint)
	start := time.Now()

	resp, err := client.Do(req)
	duration := time.Since(start)
	if err != nil {
		logger.LogHTTPError("GET", endpoint, err, duration)
		return nil, fmt.Errorf("failed to exchange token: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	logger.LogHTTPResponse("GET", endpoint, resp.StatusCode, duration)

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("JWT exchange failed with status %d: %s", resp.StatusCode, redactedBody(body, resp.Header.Get("Content-Type")))
	}

	var jwtResp JWTExchangeResponse
	if err := json.Unmarshal(body, &jwtResp); err != nil {
		return nil, fmt.Errorf("failed to parse JWT response: %w", err)
	}
	// handle older server versions that wrap response in {"data": {...}} envelope
	if jwtResp.AccessToken == "" {
		var envelope struct {
			Data JWTExchangeResponse `json:"data"`
		}
		if err := json.Unmarshal(body, &envelope); err == nil && envelope.Data.AccessToken != "" {
			jwtResp = envelope.Data
		}
	}
	if jwtResp.AccessToken == "" {
		slog.Debug("JWT exchange returned empty access token", "body", redactedBody(body, resp.Header.Get("Content-Type")))
		return nil, fmt.Errorf("JWT exchange returned empty access token")
	}
	return &jwtResp, nil
}

// fetchUserInfo retrieves user information using the access token
func fetchUserInfo(client *http.Client, apiURL, accessToken string) (*UserInfo, error) {
	endpoint := apiURL + UserInfoEndpoint

	req, err := useragent.NewRequest(context.Background(), "GET", endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")

	logger.LogHTTPRequest("GET", endpoint)
	start := time.Now()

	resp, err := client.Do(req)
	duration := time.Since(start)
	if err != nil {
		logger.LogHTTPError("GET", endpoint, err, duration)
		return nil, fmt.Errorf("failed to fetch user info: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	logger.LogHTTPResponse("GET", endpoint, resp.StatusCode, duration)

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("user info request failed with status %d: %s", resp.StatusCode, redactedBody(body, resp.Header.Get("Content-Type")))
	}

	var userInfo UserInfo
	if err := json.Unmarshal(body, &userInfo); err != nil {
		return nil, fmt.Errorf("failed to parse user info response: %w", err)
	}

	return &userInfo, nil
}

// AuthClient methods for test isolation (enable t.Parallel())

// RequestDeviceCode initiates the device authorization flow.
func (c *AuthClient) RequestDeviceCode() (*DeviceCodeResponse, error) {
	apiURL := c.Endpoint()
	endpointURL := apiURL + DeviceCodeEndpoint

	// prepare request body as JSON
	reqBody := DeviceCodeRequest{
		ClientID: ClientID,
		Scope:    strings.Join(DefaultScopes, " "),
	}

	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body: %w", err)
	}

	req, err := useragent.NewRequest(context.Background(), "POST", endpointURL, strings.NewReader(string(jsonBody)))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	logger.LogHTTPRequest("POST", endpointURL)
	start := time.Now()

	client := &http.Client{Timeout: authHTTPTimeout}
	resp, err := client.Do(req)
	duration := time.Since(start)
	if err != nil {
		logger.LogHTTPError("POST", endpointURL, err, duration)
		return nil, fmt.Errorf("failed to request device code from %s: %w", endpointURL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	logger.LogHTTPResponse("POST", endpointURL, resp.StatusCode, duration)

	if resp.StatusCode != http.StatusOK {
		var errResp ErrorResponse
		if err := json.Unmarshal(body, &errResp); err == nil && errResp.Error != "" {
			return nil, fmt.Errorf("device code request to %s failed: %s - %s", endpointURL, errResp.Error, errResp.ErrorDescription)
		}
		return nil, fmt.Errorf("device code request to %s failed with status %d: %s", endpointURL, resp.StatusCode, redactedBody(body, resp.Header.Get("Content-Type")))
	}

	var deviceCode DeviceCodeResponse
	if err := json.Unmarshal(body, &deviceCode); err != nil {
		return nil, fmt.Errorf("failed to parse device code response: %w", err)
	}

	return &deviceCode, nil
}

// Login polls for the device authorization and completes the login process.
func (c *AuthClient) Login(ctx context.Context, deviceCode *DeviceCodeResponse, statusCallback func(string)) error {
	if statusCallback == nil {
		statusCallback = func(string) {} // no-op
	}

	apiURL := c.Endpoint()
	endpointURL := apiURL + DeviceTokenEndpoint

	// calculate polling parameters
	interval := time.Duration(deviceCode.Interval) * time.Second
	if interval < 5*time.Second {
		interval = 5 * time.Second // minimum 5 second interval
	}

	expiresAt := time.Now().Add(time.Duration(deviceCode.ExpiresIn) * time.Second)
	ticker := c.newPollTicker(interval)
	defer ticker.stop()

	httpClient := &http.Client{Timeout: authHTTPTimeout}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.c:
			if time.Now().After(expiresAt) {
				return ErrDeviceCodeExpired
			}

			token, err := pollToken(httpClient, endpointURL, deviceCode.DeviceCode)
			if err != nil {
				// check for specific error types
				if strings.Contains(err.Error(), "authorization_pending") {
					statusCallback("Waiting for authorization...")
					continue
				}
				if strings.Contains(err.Error(), "slow_down") {
					// increase interval as requested by server
					ticker.reset(interval + 5*time.Second)
					statusCallback("Slowing down polling...")
					continue
				}
				if strings.Contains(err.Error(), "access_denied") {
					return ErrDeviceAuthorizationDenied
				}
				if strings.Contains(err.Error(), "expired_token") {
					return ErrDeviceCodeExpired
				}
				return err
			}

			// log token response details for troubleshooting (visible with -v)
			refreshToken := token.effectiveRefreshToken()
			slog.Debug("device flow token response",
				"has_access_token", token.AccessToken != "",
				"has_refresh_token", token.RefreshToken != "",
				"has_session_token", token.SessionToken != "",
				"using_session_token_as_refresh", token.RefreshToken == "" && token.SessionToken != "",
				"expires_in", token.ExpiresIn,
				"token_type", token.TokenType,
				"scope", token.Scope)

			// exchange opaque token for JWT
			jwtToken, err := exchangeForJWT(ctx, httpClient, apiURL, token.AccessToken)
			if err != nil {
				return fmt.Errorf("failed to exchange token for JWT: %w", err)
			}

			// Prefer JWT as access token; fall back to the opaque session token when the
			// JWT exchange endpoint returns an empty access_token. This is a valid Better
			// Auth configuration where the server does not issue JWTs — the opaque token
			// is the credential. In this mode access_token == refresh_token is expected
			// and intentional (see StoredToken.EffectiveRefreshToken). Do NOT treat this
			// fallback as an error or broken state.
			accessToken := jwtToken.AccessToken
			if accessToken == "" {
				slog.Debug("JWT exchange returned empty access_token, using opaque session token (Better Auth mode)",
					"endpoint", apiURL+"/api/v1/cli/auth/token")
				accessToken = token.AccessToken
			}

			// if device flow omitted refresh_token, use JWT exchange refresh_token when available
			if token.RefreshToken == "" && jwtToken != nil && jwtToken.RefreshToken != "" {
				refreshToken = jwtToken.RefreshToken
			}

			// Userinfo is part of the device flow and authenticates with the opaque
			// session credential. The exchanged JWT is for SageOx API requests.
			userInfo, err := fetchUserInfo(httpClient, apiURL, token.AccessToken)
			if err != nil {
				return fmt.Errorf("failed to fetch user info: %w", err)
			}

			// determine expiration from JWT response or original token
			expiresIn := token.ExpiresIn
			if jwtToken.ExpiresIn > 0 {
				expiresIn = jwtToken.ExpiresIn
			}

			// save JWT token using client's storage
			storedToken := &StoredToken{
				AccessToken:  accessToken,
				RefreshToken: refreshToken,
				SessionToken: token.SessionToken, // preserve for refresh fallback
				ExpiresAt:    time.Now().Add(time.Duration(expiresIn) * time.Second),
				TokenType:    token.TokenType,
				Scope:        token.Scope,
				UserInfo:     *userInfo,
			}

			if err := c.SaveToken(storedToken); err != nil {
				return fmt.Errorf("failed to save token: %w", err)
			}

			statusCallback("Successfully authenticated")

			if storedToken.RefreshToken == "" {
				statusCallback("Warning: server did not provide a refresh token. " +
					"You will need to run 'ox login' again when this token expires.")
			}

			return nil
		}
	}
}

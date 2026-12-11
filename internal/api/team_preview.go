package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sageox/ox/internal/logger"
	"github.com/sageox/ox/internal/useragent"
)

// teamPreviewListPath lists a team's Feature Previews; teamPreviewItemPath sets one.
// The %s accepts a team_id or a slug, as for the other /teams/{team_id} routes.
const (
	teamPreviewListPath = "/api/v1/teams/%s/preview"
	teamPreviewItemPath = "/api/v1/teams/%s/preview/%s"

	// maxTeamPreviewBodyBytes caps what ox reads back: the list is a few KB and
	// a hostile or misconfigured server must not be able to balloon the CLI.
	maxTeamPreviewBodyBytes = 1 << 20

	// routeNotRegistered is the router's own 404 message for a path it does
	// not serve. It arrives in the same flat {"error": "..."} shape as a
	// handler's 404, so only the wording tells "no such route" from "no such team".
	routeNotRegistered = "route not registered"
)

// Team Feature Preview sentinels. Callers branch with errors.Is; the wrapped
// text is the server's own wording, since the server is the authority on who
// may change a Preview and that policy can change.
var (
	// ErrTeamPreviewForbidden is HTTP 403: the caller is on the team but may
	// not change its Previews (only owners and admins may).
	ErrTeamPreviewForbidden = errors.New("not permitted")

	// ErrTeamPreviewNotFound is HTTP 404 with a JSON body. The server answers
	// the same way for "no such team", "not a member of it" and "this team
	// cannot use that Preview", so existence is never probeable. Do not claim
	// which one it was.
	ErrTeamPreviewNotFound = errors.New("not found")

	// ErrTeamPreviewUnsupported is a 404 the router answered rather than the
	// handler: plain text, or {"error":"route not registered"}. The route does
	// not exist, so the server predates team Previews or has them off.
	ErrTeamPreviewUnsupported = errors.New("this SageOx server does not support team Feature Previews")

	// ErrTeamPreviewIncomplete is a 2xx reply missing a field ox needs to
	// report the state. Reading an absent effective_enabled as false would
	// print "off" for a team that is on, or confirm a write nobody confirmed.
	ErrTeamPreviewIncomplete = errors.New("the server's reply is incomplete")
)

// TeamPreviewError pairs a sentinel with the server's own explanation, kept as
// a field so callers show the server's wording without parsing err.Error().
type TeamPreviewError struct {
	Kind   error
	Reason string
}

func (e *TeamPreviewError) Error() string {
	if e.Reason == "" {
		return e.Kind.Error()
	}
	return e.Kind.Error() + ": " + e.Reason
}

func (e *TeamPreviewError) Unwrap() error { return e.Kind }

// TeamPreviewReason returns the server's explanation carried by err, or "".
func TeamPreviewReason(err error) string {
	var pe *TeamPreviewError
	if errors.As(err, &pe) {
		return pe.Reason
	}
	return ""
}

// TeamPreviewState is one team Feature Preview as the server resolves it.
//
// Enrollment is the team's own setting ("on", "off", or "inherit" when the team
// never chose); DefaultEnabled is what "inherit" resolves to; EffectiveEnabled
// is what is actually in force and is the only field that answers "is it on?".
type TeamPreviewState struct {
	Key              string `json:"key"`
	TeamID           string `json:"team_id,omitempty"`
	Enrollment       string `json:"enrollment"`
	DefaultEnabled   bool   `json:"default_enabled"`
	EffectiveEnabled bool   `json:"effective_enabled"`
}

// teamPreviewWire is TeamPreviewState as it arrives. The pointers tell a field
// the reply omitted apart from an explicit false or "".
type teamPreviewWire struct {
	Key              string  `json:"key"`
	TeamID           string  `json:"team_id"`
	Enrollment       *string `json:"enrollment"`
	DefaultEnabled   *bool   `json:"default_enabled"`
	EffectiveEnabled *bool   `json:"effective_enabled"`
}

func (w teamPreviewWire) state() (*TeamPreviewState, error) {
	if w.EffectiveEnabled == nil {
		return nil, fmt.Errorf("%w: effective_enabled is missing", ErrTeamPreviewIncomplete)
	}
	s := &TeamPreviewState{Key: w.Key, TeamID: w.TeamID, EffectiveEnabled: *w.EffectiveEnabled}
	if w.Enrollment != nil {
		s.Enrollment = *w.Enrollment
	}
	if w.DefaultEnabled != nil {
		s.DefaultEnabled = *w.DefaultEnabled
	}
	return s, nil
}

// readState is state for a read, which reports the team's own setting and what
// "inherit" resolves to. Without both, ox would print a default the server
// never stated.
func (w teamPreviewWire) readState() (*TeamPreviewState, error) {
	s, err := w.state()
	if err != nil {
		return nil, err
	}
	if w.Enrollment == nil || strings.TrimSpace(*w.Enrollment) == "" {
		return nil, fmt.Errorf("%w: enrollment is missing", ErrTeamPreviewIncomplete)
	}
	if w.DefaultEnabled == nil {
		return nil, fmt.Errorf("%w: default_enabled is missing", ErrTeamPreviewIncomplete)
	}
	return s, nil
}

// teamPreviewList is the GET reply. Sets is a pointer so a body without it
// ({} or null) is a broken reply, while an empty list stays a valid answer
// that simply does not include the Preview.
type teamPreviewList struct {
	Sets *[]struct {
		Items []teamPreviewWire `json:"items"`
	} `json:"sets"`
}

// GetTeamPreview reads one Feature Preview for a team. Any team member may
// read. A Preview the server does not list for the team (hidden by a global
// kill switch, or not a team Preview) is ErrTeamPreviewNotFound.
func (c *RepoClient) GetTeamPreview(ctx context.Context, teamRef, key string) (*TeamPreviewState, error) {
	if err := validateTeamRef(teamRef); err != nil {
		return nil, err
	}
	reqURL := strings.TrimSuffix(c.baseURL, "/") + fmt.Sprintf(teamPreviewListPath, url.PathEscape(teamRef))
	body, err := c.teamPreviewRequest(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}

	var list teamPreviewList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("decode team preview list: %w", err)
	}
	if list.Sets == nil {
		return nil, fmt.Errorf("%w: sets is missing", ErrTeamPreviewIncomplete)
	}
	for _, set := range *list.Sets {
		for _, item := range set.Items {
			if item.Key == key {
				return item.readState()
			}
		}
	}
	return nil, &TeamPreviewError{Kind: ErrTeamPreviewNotFound, Reason: fmt.Sprintf("preview %q is not available for this team", key)}
}

// SetTeamPreview turns one Feature Preview on or off for a whole team. The
// server allows only a team owner or admin. The returned state is what the
// server resolved after the write, so callers can tell a saved setting from
// one that is actually in force.
func (c *RepoClient) SetTeamPreview(ctx context.Context, teamRef, key string, enrolled bool) (*TeamPreviewState, error) {
	if err := validateTeamRef(teamRef); err != nil {
		return nil, err
	}
	if strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("preview key is required")
	}
	payload, err := json.Marshal(struct {
		Enrolled bool `json:"enrolled"`
	}{Enrolled: enrolled})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	reqURL := strings.TrimSuffix(c.baseURL, "/") + fmt.Sprintf(teamPreviewItemPath, url.PathEscape(teamRef), url.PathEscape(key))
	body, err := c.teamPreviewRequest(ctx, http.MethodPut, reqURL, payload)
	if err != nil {
		return nil, err
	}

	var wire teamPreviewWire
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, fmt.Errorf("decode team preview: %w", err)
	}
	return wire.state()
}

// teamPreviewRequest sends one authenticated request and maps non-2xx answers
// onto the sentinels above. Redirects are refused: a followed redirect would
// turn the PUT into a GET and could report a write that never happened.
func (c *RepoClient) teamPreviewRequest(ctx context.Context, method, reqURL string, body []byte) ([]byte, error) {
	logger.LogHTTPRequest(method, reqURL)
	start := time.Now()

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	httpReq, err := useragent.NewRequest(ctx, method, reqURL, reader)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if c.authToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.authToken)
	}

	resp, err := c.noRedirectClient().Do(httpReq)
	duration := time.Since(start)
	if err != nil {
		logger.LogHTTPError(method, reqURL, err, duration)
		return nil, fmt.Errorf("network error: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	logger.LogHTTPResponse(method, reqURL, resp.StatusCode, duration)

	if CheckVersionResponse(resp) {
		return nil, ErrVersionUnsupported
	}

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxTeamPreviewBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseTeamPreviewError(resp.StatusCode, respBody)
	}
	return respBody, nil
}

func parseTeamPreviewError(status int, body []byte) error {
	se := parseServerError(body)
	msg := se.message()

	switch status {
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		return &TeamPreviewError{Kind: ErrTeamPreviewForbidden, Reason: msg}
	case http.StatusNotFound:
		// the handler's 404 answers about the team; the router's 404 (plain
		// text, or its flat "route not registered") means the route is missing
		if !se.wasDecoded || (!se.nested && se.FlatMsg == routeNotRegistered) {
			return ErrTeamPreviewUnsupported
		}
		return &TeamPreviewError{Kind: ErrTeamPreviewNotFound, Reason: msg}
	}
	if msg != "" {
		return fmt.Errorf("HTTP %d: %s", status, msg)
	}
	return fmt.Errorf("HTTP %d", status)
}

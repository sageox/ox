package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
)

type fakePreviewClient struct {
	state    *api.TeamPreviewState
	err      error
	setCalls []bool
	getCalls int
}

func (f *fakePreviewClient) GetTeamPreview(_ context.Context, _, _ string) (*api.TeamPreviewState, error) {
	f.getCalls++
	return f.state, f.err
}

func (f *fakePreviewClient) SetTeamPreview(_ context.Context, _, _ string, enrolled bool) (*api.TeamPreviewState, error) {
	f.setCalls = append(f.setCalls, enrolled)
	return f.state, f.err
}

func TestParseOnOff(t *testing.T) {
	t.Parallel()
	tests := []struct {
		args        []string
		set, enable bool
		wantErr     bool
	}{
		{nil, false, false, false},
		{[]string{"on"}, true, true, false},
		{[]string{"OFF"}, true, false, false},
		{[]string{"maybe"}, false, false, true},
	}
	for _, tt := range tests {
		set, enabled, err := parseOnOff(tt.args)
		assert.Equal(t, tt.wantErr, err != nil, "args %v", tt.args)
		assert.Equal(t, tt.set, set)
		assert.Equal(t, tt.enable, enabled)
	}
}

func TestApplyAttestPreview(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		set, enabled bool
		state        *api.TeamPreviewState
		err          error
		wantSetCalls []bool
		wantText     string
		wantJSON     attestPreviewJSON
		wantErrText  string
	}{
		{
			name: "read default-on", state: &api.TeamPreviewState{Enrollment: "inherit", DefaultEnabled: true, EffectiveEnabled: true},
			wantText: "Attest is on for Acme\n  Setting  default (on)\n",
			wantJSON: attestPreviewJSON{Team: "team_1", TeamName: "Acme", Preview: "attest", Enabled: true, Setting: "default", DefaultEnabled: true},
		},
		{
			name: "read off shows how to turn on", state: &api.TeamPreviewState{Enrollment: "inherit"},
			wantText: "Attest is off for Acme\n  Setting  default (off)\n  Turn on  ox team preview attest on --team team_1\n",
			wantJSON: attestPreviewJSON{Team: "team_1", TeamName: "Acme", Preview: "attest", Setting: "default"},
		},
		{
			name: "set on", set: true, enabled: true, wantSetCalls: []bool{true},
			state:    &api.TeamPreviewState{Enrollment: "on", EffectiveEnabled: true},
			wantText: "Attest is on for Acme\n",
			wantJSON: attestPreviewJSON{Team: "team_1", TeamName: "Acme", Preview: "attest", Enabled: true, Setting: "on"},
		},
		{
			name: "set off", set: true, wantSetCalls: []bool{false},
			state:    &api.TeamPreviewState{Enrollment: "off", DefaultEnabled: true},
			wantText: "Attest is off for Acme\n",
			wantJSON: attestPreviewJSON{Team: "team_1", TeamName: "Acme", Preview: "attest", Setting: "off", DefaultEnabled: true},
		},
		{
			name: "saved but not in force is an error", set: true, enabled: true, wantSetCalls: []bool{true},
			state:       &api.TeamPreviewState{Enrollment: "on"},
			wantErrText: "saved Attest on for Acme, but it is still off there",
		},
		{
			name: "non-owner gets server reason", set: true, enabled: true, wantSetCalls: []bool{true},
			err:         &api.TeamPreviewError{Kind: api.ErrTeamPreviewForbidden, Reason: "only a team owner or admin can change team Preview"},
			wantErrText: "can't turn on Attest for Acme: only a team owner or admin can change team Preview",
		},
		{
			name: "unknown team", err: &api.TeamPreviewError{Kind: api.ErrTeamPreviewNotFound, Reason: "team not found"},
			wantErrText: "can't read Attest for Acme: no such team or you are not a member of it",
		},
		{
			name: "incomplete reply is not a confirmed write", set: true, enabled: true, wantSetCalls: []bool{true},
			err:         fmt.Errorf("%w: effective_enabled is missing", api.ErrTeamPreviewIncomplete),
			wantErrText: "can't confirm Attest is on for Acme: the server's reply is incomplete: effective_enabled is missing",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, jsonMode := range []bool{false, true} {
				fake := &fakePreviewClient{state: tt.state, err: tt.err}
				var out bytes.Buffer
				err := applyAttestPreview(context.Background(), &out, fake, "team_1", "Acme", tt.set, tt.enabled, jsonMode)
				assert.Equal(t, tt.wantSetCalls, fake.setCalls)
				if !tt.set {
					assert.Equal(t, 1, fake.getCalls)
				}
				if tt.wantErrText != "" {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tt.wantErrText)
					assert.Empty(t, out.String())
					continue
				}
				require.NoError(t, err)
				if !jsonMode {
					assert.Equal(t, tt.wantText, out.String())
					continue
				}
				var got attestPreviewJSON
				require.NoError(t, json.Unmarshal(out.Bytes(), &got))
				assert.Equal(t, tt.wantJSON, got)
			}
		})
	}
}

// attestProjectRoot makes an initialized checkout whose .sageox/config.json is
// cfg and nothing else: no Team Context checkout, no [[team_contexts]] entry,
// as in a fresh clone.
func attestProjectRoot(t *testing.T, cfg string) string {
	t.Helper()
	return attestCheckout(t, map[string]string{"config.json": cfg})
}

// attestCheckout makes a checkout whose .sageox holds exactly files.
func attestCheckout(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".sageox"), 0o755))
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, ".sageox", name), []byte(body), 0o600))
	}
	return root
}

func TestResolveAttestTarget(t *testing.T) {
	const (
		projectEndpoint  = "https://ox.project.test"
		markerEndpoint   = "https://ox.marker.test"
		envEndpoint      = "https://ox.env.test"
		signedInEndpoint = "https://ox.selfhosted.test"
		savedTeam        = `{"team_id":"team_saved","team_name":"Saved Team","endpoint":"` + projectEndpoint + `"}`
		// left behind when project config is lost, e.g. by switching away from
		// the branch that ran 'ox init'
		markerName = ".repo_0190a7d2-0000-7000-8000-000000000001"
		marker     = `{"repo_id":"repo_0190a7d2-0000-7000-8000-000000000001","type":"git","endpoint":"` + markerEndpoint + `"}`
	)
	t.Setenv(endpoint.EnvVar, "")
	oldLogins := endpoint.LoggedInEndpointsGetter
	endpoint.LoggedInEndpointsGetter = func() []string { return []string{signedInEndpoint} }
	t.Cleanup(func() { endpoint.LoggedInEndpointsGetter = oldLogins })

	tests := []struct {
		name    string
		config  string            // project config; "" with no files means outside any checkout
		files   map[string]string // other .sageox files, for a checkout without project config
		env     string            // SAGEOX_ENDPOINT
		team    string
		teamSet bool
		want    attestTarget
		wantErr string
	}{
		{
			name: "default team comes from the project config", config: savedTeam,
			want: attestTarget{endpoint: projectEndpoint, teamRef: "team_saved", label: "Saved Team"},
		},
		{
			name: "saved team without a name is labeled by its id", config: `{"team_id":"team_saved","endpoint":"` + projectEndpoint + `"}`,
			want: attestTarget{endpoint: projectEndpoint, teamRef: "team_saved", label: "team_saved"},
		},
		{
			name: "explicit team is sent as typed, not swapped for the project's", config: savedTeam, team: "  Acme-Co ", teamSet: true,
			want: attestTarget{endpoint: projectEndpoint, teamRef: "Acme-Co", label: "Acme-Co"},
		},
		{name: "empty --team", config: savedTeam, teamSet: true, wantErr: "--team requires a team ID or slug"},
		{name: "whitespace --team", config: savedTeam, team: "   ", teamSet: true, wantErr: "--team requires a team ID or slug"},
		{name: "project without a team", config: `{"endpoint":"` + projectEndpoint + `"}`, wantErr: "no team configured; run 'ox init' or pass --team"},
		{name: "outside a project without --team", wantErr: "no team configured; run 'ox init' or pass --team"},
		{
			name: "outside a project uses the sole signed-in login", team: "acme", teamSet: true,
			want: attestTarget{endpoint: signedInEndpoint, teamRef: "acme", label: "acme"},
		},
		{name: "team that would retarget the route", team: "acme/../other", teamSet: true, wantErr: "invalid team reference"},
		{
			name: "checkout without project config still uses its marker's server", files: map[string]string{markerName: marker}, team: "acme", teamSet: true,
			want: attestTarget{endpoint: markerEndpoint, teamRef: "acme", label: "acme"},
		},
		{
			name: "SAGEOX_ENDPOINT outranks a marker", files: map[string]string{markerName: marker}, env: envEndpoint, team: "acme", teamSet: true,
			want: attestTarget{endpoint: envEndpoint, teamRef: "acme", label: "acme"},
		},
		{name: "checkout without project config has no team to default to", files: map[string]string{markerName: marker}, wantErr: "no team configured; run 'ox init' or pass --team"},
		{
			name: "bare .sageox saves no server, so the sole signed-in login is used", files: map[string]string{}, team: "acme", teamSet: true,
			want: attestTarget{endpoint: signedInEndpoint, teamRef: "acme", label: "acme"},
		},
		{name: "bare .sageox is not an initialized project", files: map[string]string{}, wantErr: "no team configured; run 'ox init' or pass --team"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(endpoint.EnvVar, tt.env)
			root := ""
			switch {
			case tt.config != "":
				root = attestProjectRoot(t, tt.config)
			case tt.files != nil:
				root = attestCheckout(t, tt.files)
			}
			got, err := resolveAttestTarget(root, tt.team, tt.teamSet)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// an explicit --team must reach the server untouched, even inside a checkout
// whose own team is a different one
func TestAttestExplicitTeamReachesServerVerbatim(t *testing.T) {
	t.Setenv(endpoint.EnvVar, "")
	requests := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{"key":"attest","enrollment":"on","effective_enabled":true}`))
	}))
	defer srv.Close()
	root := attestProjectRoot(t, `{"team_id":"team_saved","team_name":"Saved Team","endpoint":"`+srv.URL+`"}`)

	target, err := resolveAttestTarget(root, " Acme-Co ", true)
	require.NoError(t, err)
	client := api.NewRepoClientWithEndpoint(target.endpoint).WithAuthToken("test-token")
	var out bytes.Buffer
	require.NoError(t, applyAttestPreview(context.Background(), &out, client, target.teamRef, target.label, true, true, false))

	require.Len(t, requests, 1)
	assert.Equal(t, "PUT /api/v1/teams/Acme-Co/preview/attest", <-requests)
	assert.Equal(t, "Attest is on for Acme-Co\n", out.String())
}

// an empty --team must fail before credentials or the network are touched;
// treating it as omitted would change a team the caller did not name
func TestRunTeamPreviewAttestRejectsEmptyTeamBeforeAnyRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	t.Setenv(endpoint.EnvVar, srv.URL)

	for _, team := range []string{"", "   "} {
		t.Run(fmt.Sprintf("team=%q", team), func(t *testing.T) {
			cmd := &cobra.Command{}
			cmd.Flags().String("team", "", "")
			cmd.Flags().Bool("json", false, "")
			require.NoError(t, cmd.Flags().Set("team", team))

			err := runTeamPreviewAttest(cmd, []string{"on"})
			require.EqualError(t, err, "--team requires a team ID or slug")
		})
	}
}

// a report that never reached the terminal is a failure, and after a write
// that landed the failure must not read as if the setting was not applied
func TestApplyAttestPreviewReportsOutputFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		set, enabled bool
		jsonMode     bool
		state        *api.TeamPreviewState
		wantErr      string
	}{
		{name: "read text", state: &api.TeamPreviewState{Enrollment: "inherit"}, wantErr: "print Attest setting: "},
		{name: "read json", jsonMode: true, state: &api.TeamPreviewState{Enrollment: "inherit"}, wantErr: "print Attest setting: "},
		{name: "set text", set: true, enabled: true, state: &api.TeamPreviewState{Enrollment: "on", EffectiveEnabled: true}, wantErr: "saved Attest on for Acme, but could not print the result: "},
		{name: "set json", set: true, jsonMode: true, state: &api.TeamPreviewState{Enrollment: "off"}, wantErr: "saved Attest off for Acme, but could not print the result: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakePreviewClient{state: tt.state}
			err := applyAttestPreview(context.Background(), failingWriter{}, fake, "team_1", "Acme", tt.set, tt.enabled, tt.jsonMode)
			require.Error(t, err)
			// the stream's own error is kept, after a message saying what was lost
			assert.Equal(t, tt.wantErr+"write failed", err.Error())
			if tt.set {
				assert.Len(t, fake.setCalls, 1, "a failed report must not retry the write")
			}
		})
	}
}

// a server's error text reaches stderr only with terminal control sequences
// stripped (an OSC 52 sequence can write the clipboard), on every path, while
// errors.Is still classifies the failure
func TestAttestPreviewServerErrorsAreTerminalSafe(t *testing.T) {
	t.Parallel()
	hostile, err := json.Marshal(map[string]string{"error": "\x1b]52;c;ZXZpbA==\x07boom\x1b[2J"})
	require.NoError(t, err)
	tests := []struct {
		name     string
		status   int
		wantText string
		wantIs   error
	}{
		{name: "bad request", status: http.StatusBadRequest, wantText: "HTTP 400: boom"},
		{name: "conflict", status: http.StatusConflict, wantText: "HTTP 409: boom"},
		{name: "server error", status: http.StatusInternalServerError, wantText: "HTTP 500: boom"},
		{name: "forbidden", status: http.StatusForbidden, wantText: "can't turn on Attest for Acme: boom"},
		{name: "unauthorized keeps its kind", status: http.StatusUnauthorized, wantText: api.ErrUnauthorized.Error(), wantIs: api.ErrUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write(hostile)
			}))
			defer srv.Close()
			client := api.NewRepoClientWithEndpoint(srv.URL).WithAuthToken("test-token")

			err := applyAttestPreview(context.Background(), io.Discard, client, "team_1", "Acme", true, true, false)
			require.Error(t, err)
			assert.True(t, strings.HasPrefix(err.Error(), tt.wantText), "got %q", err.Error())
			assert.NotContains(t, err.Error(), "\x1b")
			assert.NotContains(t, err.Error(), "\x07")
			if tt.wantIs != nil {
				assert.ErrorIs(t, err, tt.wantIs)
			}
		})
	}
	t.Run("network error stays classifiable", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		client := api.NewRepoClientWithEndpoint("http://127.0.0.1:1").WithAuthToken("test-token")
		err := applyAttestPreview(ctx, io.Discard, client, "team_1", "Acme", false, false, false)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

// isolateAttestAuth points credentials and project discovery at temp dirs: no
// real login, no live server, and cwd outside any checkout.
func isolateAttestAuth(t *testing.T) {
	t.Helper()
	isolateStatusTestAuth(t)
	t.Setenv(auth.EnvVarToken, "")
	t.Setenv(endpoint.EnvVar, "")
	t.Setenv(config.EnvProjectRoot, "")
	t.Chdir(t.TempDir())
}

// attestCommand carries exactly the flags runTeamPreviewAttest reads.
func attestCommand(t *testing.T, ctx context.Context, team string, jsonMode bool) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.Flags().String("team", "", "")
	cmd.Flags().Bool("json", false, "")
	require.NoError(t, cmd.Flags().Set("team", team))
	require.NoError(t, cmd.Flags().Set("json", strconv.FormatBool(jsonMode)))
	cmd.SetContext(ctx)
	var out bytes.Buffer
	cmd.SetOut(&out)
	return cmd, &out
}

// attestServer answers every request with status and body and counts requests.
func attestServer(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

const attestOnReply = `{"key":"attest","enrollment":"on","default_enabled":false,"effective_enabled":true}`

// --quiet silences the report but never the request or its failure: a script
// running 'ox team preview attest on -q' must still see a refused write
func TestRunTeamPreviewAttestQuiet(t *testing.T) {
	tests := []struct {
		name     string
		quiet    bool
		jsonMode bool
		status   int
		body     string
		wantOut  string
		wantJSON *attestPreviewJSON
		wantErr  string
	}{
		{name: "quiet prints nothing", quiet: true, status: http.StatusOK, body: attestOnReply},
		{
			name: "quiet still returns a refused write", quiet: true, status: http.StatusForbidden,
			body:    `{"error":"only a team owner or admin can change team Preview"}`,
			wantErr: "can't turn on Attest for acme: only a team owner or admin can change team Preview",
		},
		{
			name: "quiet does not silence an explicit --json", quiet: true, jsonMode: true, status: http.StatusOK, body: attestOnReply,
			wantJSON: &attestPreviewJSON{Team: "acme", Preview: "attest", Enabled: true, Setting: "on"},
		},
		{name: "without quiet the result prints", status: http.StatusOK, body: attestOnReply, wantOut: "Attest is on for acme\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateAttestAuth(t)
			oldCfg := cfg
			cfg = &config.Config{Quiet: tt.quiet}
			t.Cleanup(func() { cfg = oldCfg })
			srv, hits := attestServer(t, tt.status, tt.body)
			t.Setenv(endpoint.EnvVar, srv.URL)
			require.NoError(t, auth.SaveTokenForEndpoint(srv.URL, &auth.StoredToken{AccessToken: "test-token", ExpiresAt: time.Now().Add(time.Hour)}))

			cmd, out := attestCommand(t, context.Background(), "acme", tt.jsonMode)
			err := runTeamPreviewAttest(cmd, []string{"on"})

			assert.Equal(t, int32(1), hits.Load(), "quiet must not skip the request")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Empty(t, out.String())
				return
			}
			require.NoError(t, err)
			if tt.wantJSON == nil {
				assert.Equal(t, tt.wantOut, out.String())
				return
			}
			var got attestPreviewJSON
			require.NoError(t, json.Unmarshal(out.Bytes(), &got))
			assert.Equal(t, *tt.wantJSON, got)
		})
	}
}

// canceling the command, or its deadline passing, must stop a token refresh
// before it reaches the network, not only the request after it
func TestRunTeamPreviewAttestRefreshHonorsCancellation(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	tests := []struct {
		name   string
		ctx    context.Context
		wantIs error
	}{
		{name: "canceled", ctx: canceled, wantIs: context.Canceled},
		{name: "deadline passed", ctx: expired, wantIs: context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateAttestAuth(t)
			srv, hits := attestServer(t, http.StatusBadRequest, `{"error":"invalid_grant"}`)
			t.Setenv(endpoint.EnvVar, srv.URL)
			require.NoError(t, auth.SaveTokenForEndpoint(srv.URL, &auth.StoredToken{
				AccessToken: "expired-token", RefreshToken: "refresh-token", ExpiresAt: time.Now().Add(-time.Hour),
			}))

			cmd, _ := attestCommand(t, tt.ctx, "acme", false)
			err := runTeamPreviewAttest(cmd, []string{"on"})

			require.ErrorIs(t, err, tt.wantIs)
			assert.Zero(t, hits.Load(), "a stopped command still sent a refresh")
		})
	}
}

// a checkout that lost its project config but kept its .repo_ marker still
// names its server; ignoring it sent --team to production for anyone signed in
// to production and a self-hosted server
func TestRunTeamPreviewAttestUsesMarkerServer(t *testing.T) {
	isolateAttestAuth(t)
	markerSrv, markerHits := attestServer(t, http.StatusOK, attestOnReply)
	otherSrv, otherHits := attestServer(t, http.StatusOK, attestOnReply)
	for _, srv := range []*httptest.Server{markerSrv, otherSrv} {
		require.NoError(t, auth.SaveTokenForEndpoint(srv.URL, &auth.StoredToken{AccessToken: "test-token", ExpiresAt: time.Now().Add(time.Hour)}))
	}
	t.Chdir(attestCheckout(t, map[string]string{
		".repo_0190a7d2-0000-7000-8000-000000000001": `{"repo_id":"repo_0190a7d2-0000-7000-8000-000000000001","endpoint":"` + markerSrv.URL + `"}`,
	}))

	cmd, out := attestCommand(t, context.Background(), "acme", false)
	require.NoError(t, runTeamPreviewAttest(cmd, []string{"on"}))

	assert.Equal(t, int32(1), markerHits.Load())
	assert.Zero(t, otherHits.Load())
	assert.Equal(t, "Attest is on for acme\n", out.String())
}

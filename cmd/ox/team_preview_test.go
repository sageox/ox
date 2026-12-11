package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/api"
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
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".sageox", "config.json"), []byte(cfg), 0o600))
	return root
}

func TestResolveAttestTarget(t *testing.T) {
	const (
		projectEndpoint  = "https://ox.project.test"
		signedInEndpoint = "https://ox.selfhosted.test"
		savedTeam        = `{"team_id":"team_saved","team_name":"Saved Team","endpoint":"` + projectEndpoint + `"}`
	)
	t.Setenv(endpoint.EnvVar, "")
	oldLogins := endpoint.LoggedInEndpointsGetter
	endpoint.LoggedInEndpointsGetter = func() []string { return []string{signedInEndpoint} }
	t.Cleanup(func() { endpoint.LoggedInEndpointsGetter = oldLogins })

	tests := []struct {
		name    string
		config  string // "" means outside any project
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := ""
			if tt.config != "" {
				root = attestProjectRoot(t, tt.config)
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

// outside an initialized project there is no project endpoint or team; cwd
// must not stand in for a project root
func TestInitializedProjectRoot(t *testing.T) {
	t.Setenv(config.EnvProjectRoot, "")
	tests := []struct {
		name    string
		setup   func(t *testing.T, dir string)
		wantDir bool
	}{
		{name: "no .sageox", setup: func(*testing.T, string) {}},
		{name: "bare .sageox is not initialized", setup: func(t *testing.T, dir string) {
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ".sageox"), 0o755))
		}},
		{name: "initialized", wantDir: true, setup: func(t *testing.T, dir string) {
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ".sageox"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".sageox", "config.json"), []byte(`{"team_id":"team_saved"}`), 0o600))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			tt.setup(t, dir)
			t.Chdir(dir)

			want := ""
			if tt.wantDir {
				want = dir
			}
			assert.Equal(t, want, initializedProjectRoot())
		})
	}
}

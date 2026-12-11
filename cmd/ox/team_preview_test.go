package main

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/api"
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

package adapterruntime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
	"github.com/sageox/ox/pkg/ndjson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// echoConfig answers every subcommand by recording the params it was handed.
func echoConfig(got *any) adapterruntime.Config {
	return adapterruntime.Config{
		InstallHooks: func(p adapterprotocol.HookParams) (*adapterprotocol.InstallHooksResponse, error) {
			*got = p
			return &adapterprotocol.InstallHooksResponse{}, nil
		},
		CheckHooks: func(p adapterprotocol.HookParams) (*adapterprotocol.CheckHooksResponse, error) {
			*got = p
			return &adapterprotocol.CheckHooksResponse{}, nil
		},
		UninstallHooks: func(p adapterprotocol.HookParams) (*adapterprotocol.UninstallHooksResponse, error) {
			*got = p
			return &adapterprotocol.UninstallHooksResponse{}, nil
		},
		Read: func(p adapterprotocol.ReadParams) (*adapterprotocol.ReadResult, error) {
			*got = p
			return &adapterprotocol.ReadResult{}, nil
		},
		ReadMetadata: func(p adapterprotocol.ReadParams) (*adapterprotocol.ReadMetadataResult, error) {
			*got = p
			return &adapterprotocol.ReadMetadataResult{}, nil
		},
		Diagnose: func(p adapterprotocol.DiagnoseParams) (*adapterprotocol.DiagnoseResult, error) {
			*got = p
			return &adapterprotocol.DiagnoseResult{}, nil
		},
		ImportSession: func(p adapterprotocol.ImportSessionParams) (*adapterprotocol.ImportSessionResult, error) {
			*got = p
			return &adapterprotocol.ImportSessionResult{}, nil
		},
		CapturePrior: func(p adapterprotocol.CapturePriorParams) (*adapterprotocol.CapturePriorResult, error) {
			*got = p
			return &adapterprotocol.CapturePriorResult{}, nil
		},
		InstallCommands: func(p adapterprotocol.CommandsParams) (*adapterprotocol.InstallCommandsResponse, error) {
			*got = p
			return &adapterprotocol.InstallCommandsResponse{}, nil
		},
		CheckCommands: func(p adapterprotocol.CommandsParams) (*adapterprotocol.CheckCommandsResponse, error) {
			*got = p
			return &adapterprotocol.CheckCommandsResponse{}, nil
		},
		UninstallCommands: func(p adapterprotocol.CommandsParams) (*adapterprotocol.UninstallCommandsResponse, error) {
			*got = p
			return &adapterprotocol.UninstallCommandsResponse{}, nil
		},
		CheckSkills: func(p adapterprotocol.SkillsParams) (*adapterprotocol.CheckSkillsResponse, error) {
			*got = p
			return &adapterprotocol.CheckSkillsResponse{}, nil
		},
		UninstallSkills: func(p adapterprotocol.SkillsParams) (*adapterprotocol.UninstallSkillsResponse, error) {
			*got = p
			return &adapterprotocol.UninstallSkillsResponse{}, nil
		},
	}
}

// Failure prevented: a subcommand flag ox passes never reaching the adapter, so
// it works on the wrong repo, session or scope.
func TestRunWithArgsPassesFlagsToHandler(t *testing.T) {
	t.Parallel()
	hook := adapterprotocol.HookParams{RepoRoot: "/r", Scope: "user"}
	hookArgs := []string{"--repo-root", "/r", "--scope", "user"}
	read := adapterprotocol.ReadParams{SessionFile: "/s.jsonl"}
	readArgs := []string{"--session-file", "/s.jsonl"}
	commands := adapterprotocol.CommandsParams{RepoRoot: "/r", Version: "1.2"}
	versionArgs := []string{"--repo-root", "/r", "--version", "1.2"}
	skills := adapterprotocol.SkillsParams{RepoRoot: "/r", Version: "1.2", Names: []string{"a", "b"}, Bundles: []string{"core"}}
	skillArgs := []string{"--repo-root", "/r", "--version", "1.2", "--skill", "a", "--skill", "b", "--bundle", "core"}

	tests := []struct {
		cmd  string
		args []string
		want any
	}{
		{"install-hooks", hookArgs, hook},
		{"check-hooks", hookArgs, hook},
		{"uninstall-hooks", hookArgs, hook},
		{"read", readArgs, read},
		{"read-metadata", readArgs, read},
		{
			"diagnose",
			[]string{"--repo-root", "/r", "--scope", "user", "--version", "1.2"},
			adapterprotocol.DiagnoseParams{RepoRoot: "/r", Scope: "user", Version: "1.2"},
		},
		{"import-session", []string{"--session-id", "s1", "--repo-root", "/r"}, adapterprotocol.ImportSessionParams{SessionID: "s1", RepoRoot: "/r"}},
		{
			"capture-prior",
			[]string{"--session-id", "s1", "--repo-root", "/r", "--agent-id", "Ox1", "--title", "a title"},
			adapterprotocol.CapturePriorParams{SessionID: "s1", RepoRoot: "/r", AgentID: "Ox1", Title: "a title"},
		},
		{"install-commands", versionArgs, commands},
		{"check-commands", versionArgs, commands},
		{"uninstall-commands", versionArgs, commands},
		{"check-skills", skillArgs, skills},
		{"uninstall-skills", skillArgs, skills},
	}
	for _, tt := range tests {
		t.Run(tt.cmd, func(t *testing.T) {
			t.Parallel()
			var got any
			var out bytes.Buffer
			require.NoError(t, adapterruntime.RunWithArgs(echoConfig(&got), append([]string{tt.cmd}, tt.args...), nil, &out))
			assert.Equal(t, tt.want, got)
			assert.True(t, json.Valid(out.Bytes()), "stdout = %q", out.String())
		})
	}
}

// Failure prevented: an unimplemented or failing subcommand answering with
// nothing, so ox reads it as success.
func TestRunWithArgsReportsFailures(t *testing.T) {
	t.Parallel()
	errorOf := func(t *testing.T, out []byte) string {
		t.Helper()
		var body struct {
			Error string `json:"error"`
		}
		require.NoError(t, json.Unmarshal(out, &body), "stdout = %q", out)
		return body.Error
	}
	for _, cmd := range []string{
		"info", "detect", "install-hooks", "check-hooks", "uninstall-hooks", "read", "read-metadata",
		"diagnose", "read-from-offset", "import-session", "capture-prior", "install-rules", "check-rules",
		"uninstall-rules", "install-commands", "check-commands", "uninstall-commands", "install-skills",
		"check-skills", "uninstall-skills",
	} {
		var out bytes.Buffer
		err := adapterruntime.RunWithArgs(adapterruntime.Config{}, []string{cmd}, nil, &out)
		require.Error(t, err, cmd)
		assert.Equal(t, cmd+" not implemented", errorOf(t, out.Bytes()))
	}

	var out bytes.Buffer
	boom := errors.New("transcript <unreadable>")
	err := adapterruntime.RunWithArgs(adapterruntime.Config{
		Read: func(adapterprotocol.ReadParams) (*adapterprotocol.ReadResult, error) { return nil, boom },
	}, []string{"read"}, nil, &out)
	require.ErrorIs(t, err, boom)
	assert.Equal(t, boom.Error(), errorOf(t, out.Bytes()))

	require.ErrorContains(t, adapterruntime.RunWithArgs(adapterruntime.Config{}, []string{"frobnicate"}, nil, &out), "unknown subcommand: frobnicate")
	require.ErrorContains(t, adapterruntime.RunWithArgs(adapterruntime.Config{}, []string{"--serve"}, nil, &out), "serve mode not implemented")
}

// Failure prevented: end-session reporting success when the handler failed or
// never ran, so ox drops a recording that was not closed.
func TestServeEndSession(t *testing.T) {
	t.Parallel()
	const valid = `{"id":1,"method":"end_session","params":{"agent_id":"Ox1"}}`
	request := strings.Replace(valid, "end_session", adapterprotocol.MethodEndSession, 1)
	badParams := strings.Replace(request, `{"agent_id":"Ox1"}`, `"nope"`, 1)
	failing := func(context.Context, adapterprotocol.EndSessionParams) error { return errors.New("flush failed") }
	var ended string
	ok := func(_ context.Context, p adapterprotocol.EndSessionParams) error { ended = p.AgentID; return nil }

	resp := sendRawRequestViaBuffer(t, request, func(s *adapterruntime.Server) { s.OnEndSession(ok) })
	assert.Nil(t, resp.Error)
	assert.Equal(t, "Ox1", ended)

	tests := []struct {
		name, line string
		setup      func(*adapterruntime.Server)
		code       string
	}{
		{"handler fails", request, func(s *adapterruntime.Server) { s.OnEndSession(failing) }, adapterprotocol.ErrCodeInternalError},
		{"bad params", badParams, func(s *adapterruntime.Server) { s.OnEndSession(failing) }, adapterprotocol.ErrCodeInvalidParams},
		{"not registered", request, nil, adapterprotocol.ErrCodeMethodNotFound},
	}
	for _, tt := range tests {
		resp := sendRawRequestViaBuffer(t, tt.line, tt.setup)
		require.NotNil(t, resp.Error, tt.name)
		assert.Equal(t, tt.code, resp.Error.Code, tt.name)
		assert.Equal(t, 1, resp.ID, tt.name)
	}
}

// Failure prevented: a request over the 1MB line limit being truncated and
// dispatched, or hanging the serve loop.
func TestServeRefusesOversizedRequest(t *testing.T) {
	t.Parallel()
	line := `{"id":1,"method":"` + adapterprotocol.MethodEndSession + `","params":{"agent_id":"` +
		strings.Repeat("a", ndjson.MaxLineBytes) + `"}}` + "\n"
	var out bytes.Buffer
	srv := adapterruntime.NewServer(strings.NewReader(line), &out)
	called := false
	srv.OnEndSession(func(context.Context, adapterprotocol.EndSessionParams) error {
		called = true
		return nil
	})
	srv.Serve()

	assert.False(t, called)
	assert.Error(t, srv.Context().Err(), "the server context must be canceled once serving ends")
}

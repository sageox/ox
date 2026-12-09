package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleInfo(t *testing.T) {
	info, err := handleInfo()
	require.NoError(t, err)
	assert.Equal(t, adapterName, info.Name)
	assert.Equal(t, adapterDisplay, info.DisplayName)
	assert.Equal(t, adapterprotocol.TypeSession, info.Type)
	assert.Equal(t, adapterprotocol.AntigravityCapabilities, info.Capabilities)
	assert.Equal(t, []string{"antigravity", "agy"}, info.HookEnvValues)
	assert.True(t, info.ServeMode)
	require.Len(t, info.SkillTargets, 1)
	assert.Equal(t, ".agents/skills", info.SkillTargets[0].Root)
}

func TestHandleDetect(t *testing.T) {
	t.Run("ANTIGRAVITY_AGENT env", func(t *testing.T) {
		t.Setenv("ANTIGRAVITY_AGENT", "1")
		resp, err := handleDetect()
		require.NoError(t, err)
		assert.True(t, resp.Detected)
	})

	t.Run("AGENT_ENV=antigravity", func(t *testing.T) {
		t.Setenv("AGENT_ENV", "antigravity")
		t.Setenv("ANTIGRAVITY_AGENT", "")
		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
		resp, err := handleDetect()
		require.NoError(t, err)
		assert.True(t, resp.Detected)
	})

	t.Run("app data dir present", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PATH", t.TempDir())
		t.Setenv("AGENT_ENV", "")
		t.Setenv("ANTIGRAVITY_AGENT", "")
		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
		t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")

		resp, err := handleDetect()
		require.NoError(t, err)
		assert.False(t, resp.Detected)

		require.NoError(t, os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o755))
		resp, err = handleDetect()
		require.NoError(t, err)
		assert.True(t, resp.Detected)
	})
}

func TestHandleDiagnose(t *testing.T) {
	home := t.TempDir()
	appDir := filepath.Join(home, ".gemini", "antigravity-cli")
	require.NoError(t, os.MkdirAll(appDir, 0o755))
	t.Setenv("HOME", home)
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDir)
	t.Setenv("ANTIGRAVITY_AGENT", "1")

	repo := t.TempDir()
	res, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repo})
	require.NoError(t, err)
	assert.False(t, res.OK)
	require.Len(t, res.Issues, 1)
	assert.Equal(t, "antigravity:hooks-missing", res.Issues[0].Slug)

	_, err = handleInstallHooks(adapterprotocol.HookParams{RepoRoot: repo, Scope: "project"})
	require.NoError(t, err)

	res, err = handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repo})
	require.NoError(t, err)
	assert.True(t, res.OK)
	assert.Empty(t, res.Issues)
}

func TestReadFromOffset_WiredInOneShotMode(t *testing.T) {
	// Ensures read-from-offset is wired in adapterConfig (not just serve mode).
	var out bytes.Buffer
	err := adapterruntime.RunWithArgs(adapterConfig, []string{
		"read-from-offset",
		"--session-file", fixtureTranscript,
		"--offset", "0",
	}, strings.NewReader(""), &out)
	require.NoError(t, err)
	assert.Contains(t, out.String(), `"entries"`)
}

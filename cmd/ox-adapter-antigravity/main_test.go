package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/antigravitypaths"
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
	assert.Contains(t, info.RequiredEnv, "ANTIGRAVITY_APP_DATA_DIR")
	assert.Contains(t, info.RequiredEnv, "ANTIGRAVITY_CONVERSATION_ID")
	assert.Contains(t, info.RequiredEnv, "ANTIGRAVITY_AGENT")
	assert.Contains(t, info.RequiredEnv, "ANTIGRAVITY_LS_VERSION")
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

func TestExternalAdapter_CustomAppDataDirThroughSanitizedEnv(t *testing.T) {
	if testing.Short() {
		t.Skip("builds adapter binary")
	}
	bin := filepath.Join(t.TempDir(), "ox-adapter-antigravity")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build adapter binary: %s", string(out))

	customDir := t.TempDir()
	repo := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".sageox"), 0o755))
	convID := "7d6839f2-51fc-40e4-b601-2eeb61a65364"
	wantPath := writeTestTranscript(t, customDir, convID, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:00:00Z","content":"custom root"}`+"\n")
	seedSummaryDB(t, customDir, []summarySeed{
		{id: convID, workspaces: []string{"file://" + repo}, modified: "2026-12-08 10:00:00+00:00"},
	})

	// Isolate HOME away from customDir so discovery succeeds ONLY if
	// ExternalAdapter.buildEnv forwards RequiredEnv's ANTIGRAVITY_APP_DATA_DIR.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", customDir)

	ea, err := adapters.NewExternalAdapter(bin)
	require.NoError(t, err)
	got, err := ea.FindSessionFile(adapters.SessionLookup{
		RepoRoot:       repo,
		AgentID:        "OxTEST",
		AgentSessionID: convID,
	})
	require.NoError(t, err)
	expected, err := antigravitypaths.TranscriptPath(customDir, convID)
	require.NoError(t, err)
	assert.Equal(t, wantPath, got)
	assert.Equal(t, expected, got)
}

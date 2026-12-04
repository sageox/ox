package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/agentx"
	_ "github.com/sageox/agentx/setup"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Startup banner tests ---
// These verify that emitStartupBanner produces the correct systemMessage JSON
// for Claude Code sessions and stays silent for other agents.

// TestEmitStartupBanner_ClaudeCodeAutoRecording verifies banner includes
// the agent name, team context mention, and recording notice when auto-recording is on.
// Failure prevented: users don't see recording disclosure at session start.
func TestEmitStartupBanner_ClaudeCodeAutoRecording(t *testing.T) {
	projectRoot := initBannerTestProject(t, "auto")
	t.Setenv("OX_SESSION_RECORDING", "auto")

	ctx := &HookContext{
		AgentType:   "claude-code",
		ProjectRoot: projectRoot,
	}

	output := captureBannerStdout(t, func(w io.Writer) {
		emitStartupBanner(w, ctx, true)
	})

	msg := parseBannerSystemMessage(t, output)

	if !strings.Contains(msg, "Claude Code") {
		t.Errorf("expected agent display name 'Claude Code' in message, got: %s", msg)
	}
	if !strings.Contains(msg, "enhanced by team context from SageOx") {
		t.Errorf("expected 'enhanced by team context from SageOx' in message, got: %s", msg)
	}
	if !strings.Contains(msg, "recorded and shared") {
		t.Errorf("expected recording notice in message, got: %s", msg)
	}
}

// TestEmitStartupBanner_ClaudeCodeNoRecording verifies banner shows agent name
// and team context without recording notice when recording is disabled.
// Failure prevented: false recording disclosure when recording is off.
func TestEmitStartupBanner_ClaudeCodeNoRecording(t *testing.T) {
	projectRoot := initBannerTestProject(t, "disabled")
	t.Setenv("OX_SESSION_RECORDING", "disabled")

	ctx := &HookContext{
		AgentType:   "claude-code",
		ProjectRoot: projectRoot,
	}

	output := captureBannerStdout(t, func(w io.Writer) {
		emitStartupBanner(w, ctx, true)
	})

	msg := parseBannerSystemMessage(t, output)

	if !strings.Contains(msg, "Claude Code") {
		t.Errorf("expected agent display name 'Claude Code' in message, got: %s", msg)
	}
	if !strings.Contains(msg, "enhanced by team context from SageOx") {
		t.Errorf("expected 'enhanced by team context from SageOx' in message, got: %s", msg)
	}
	if strings.Contains(msg, "recorded") {
		t.Errorf("should not mention recording when disabled, got: %s", msg)
	}
}

// TestEmitStartupBanner_GeminiAgent verifies banner emits for Gemini CLI
// with the same JSON protocol as Claude Code.
// Failure prevented: Gemini sessions start without team context or recording disclosure.
func TestEmitStartupBanner_GeminiAgent(t *testing.T) {
	projectRoot := initBannerTestProject(t, "auto")
	t.Setenv("OX_SESSION_RECORDING", "auto")

	ctx := &HookContext{
		AgentType:   "gemini",
		ProjectRoot: projectRoot,
	}

	output := captureBannerStdout(t, func(w io.Writer) {
		emitStartupBanner(w, ctx, true)
	})

	msg := parseBannerSystemMessage(t, output)

	if !strings.Contains(msg, "Gemini CLI") {
		t.Errorf("expected agent display name 'Gemini CLI' in message, got: %s", msg)
	}
	if !strings.Contains(msg, "enhanced by team context from SageOx") {
		t.Errorf("expected 'enhanced by team context from SageOx' in message, got: %s", msg)
	}
	if !strings.Contains(msg, "recorded and shared") {
		t.Errorf("expected recording notice in message, got: %s", msg)
	}
}

// TestEmitStartupBanner_UnsupportedAgent verifies no output for agents that don't
// understand the systemMessage protocol.
// Failure prevented: raw JSON leaking into terminals of unsupported agents.
func TestEmitStartupBanner_UnsupportedAgent(t *testing.T) {
	projectRoot := initBannerTestProject(t, "auto")

	ctx := &HookContext{
		AgentType:   "cursor",
		ProjectRoot: projectRoot,
	}

	output := captureBannerStdout(t, func(w io.Writer) {
		emitStartupBanner(w, ctx, true)
	})

	if strings.TrimSpace(output) != "" {
		t.Errorf("expected no output for unsupported agent, got: %s", output)
	}
}

// --- Banner and prime outcome ---

// TestHandleStart_FailedPrimeSaysTheSessionIsNotRecorded runs the SessionStart
// hook with a prime that fails.
// Failure prevented: the hook tells the coworker "This session is being
// recorded" before prime has run, so a session that was never primed or
// recorded says it is.
func TestHandleStart_FailedPrimeSaysTheSessionIsNotRecorded(t *testing.T) {
	isolateSessionMarkerDir(t)
	t.Setenv("OX_SESSION_RECORDING", "auto")
	prevPrime := primeForHook
	t.Cleanup(func() { primeForHook = prevPrime })
	primeForHook = func(string, *HookContext, io.Writer) error { return errors.New("exit status 1") }

	ctx := &HookContext{
		AgentType:   "claude-code",
		ProjectRoot: initBannerTestProject(t, "auto"),
		Input:       &agentx.HookInput{SessionID: "claude-session-prime-fails", Source: "startup"},
	}
	var err error
	out := captureRealStdout(t, func() { err = handleStart(ctx) })
	require.Error(t, err, "a failed prime must still fail the hook")

	msg := parseBannerSystemMessage(t, string(out))
	assert.NotContains(t, msg, "is being recorded", "a session that did not start must not be called recorded")
	assert.NotContains(t, msg, "is being enhanced")
	assert.Contains(t, msg, "is not being recorded")
	assert.Contains(t, msg, "Run `ox agent prime` again")
}

// TestHandleStart_BannerGoesAheadOfPrimeOutput runs the hook with a prime that
// succeeds and writes its context.
// Failure prevented: holding prime's output until the banner is decided loses
// it, or puts the banner after it.
func TestHandleStart_BannerGoesAheadOfPrimeOutput(t *testing.T) {
	isolateSessionMarkerDir(t)
	t.Setenv("OX_SESSION_RECORDING", "disabled")
	prevPrime := primeForHook
	t.Cleanup(func() { primeForHook = prevPrime })
	primeForHook = func(_ string, _ *HookContext, stdout io.Writer) error {
		_, err := io.WriteString(stdout, "<ox-prime>context</ox-prime>\n")
		return err
	}

	ctx := &HookContext{
		AgentType:   "claude-code",
		ProjectRoot: initBannerTestProject(t, "disabled"),
		Input:       &agentx.HookInput{SessionID: "claude-session-prime-ok", Source: "startup"},
	}
	out := string(captureRealStdout(t, func() { require.NoError(t, handleStart(ctx)) }))

	banner, primeOut, found := strings.Cut(out, "\n")
	require.True(t, found, "expected the banner line and prime's output, got: %q", out)
	assert.Contains(t, parseBannerSystemMessage(t, banner), "enhanced by team context from SageOx")
	assert.Equal(t, "<ox-prime>context</ox-prime>\n", primeOut)
}

// TestEmitStartupBanner_FailedPrimeClaimsOnlyWhatItKnows covers the notice a
// failed prime gets in each state the hook can be in.
// Failure prevented: the notice says "not being recorded" for a session whose
// recording is still running, or for a project that does not record.
func TestEmitStartupBanner_FailedPrimeClaimsOnlyWhatItKnows(t *testing.T) {
	tests := []struct {
		name          string
		recording     string
		marker        *SessionMarker
		wantRecording bool
	}{
		{"new session in a recording project", "auto", nil, true},
		{"re-prime of a session primed earlier", "auto", &SessionMarker{AgentID: "OxAAAA"}, false},
		{"new session in a project that does not record", "disabled", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OX_SESSION_RECORDING", tt.recording)
			ctx := &HookContext{AgentType: "claude-code", ProjectRoot: initBannerTestProject(t, tt.recording), Marker: tt.marker}
			msg := parseBannerSystemMessage(t, captureBannerStdout(t, func(w io.Writer) {
				emitStartupBanner(w, ctx, false)
			}))
			assert.Contains(t, msg, "has no team context from SageOx")
			assert.Equal(t, tt.wantRecording, strings.Contains(msg, "is not being recorded"), msg)
			assert.NotContains(t, msg, "is being recorded")
		})
	}
}

// --- helpers ---

func initBannerTestProject(t *testing.T, recordingMode string) string {
	t.Helper()
	dir := t.TempDir()
	sageoxDir := filepath.Join(dir, ".sageox")
	if err := os.MkdirAll(sageoxDir, 0755); err != nil {
		t.Fatal(err)
	}
	cfgContent := `{"session_recording":"` + recordingMode + `"}`
	if err := os.WriteFile(filepath.Join(sageoxDir, "config.json"), []byte(cfgContent), 0644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// captureBannerStdout runs fn with a fresh bytes.Buffer as its writer and
// returns the captured output. Parallel-safe — no os.Stdout mutation.
func captureBannerStdout(t *testing.T, fn func(w io.Writer)) string {
	t.Helper()
	var buf bytes.Buffer
	fn(&buf)
	return buf.String()
}

func parseBannerSystemMessage(t *testing.T, output string) string {
	t.Helper()
	var resp map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &resp); err != nil {
		t.Fatalf("expected valid JSON, got: %q (err: %v)", output, err)
	}
	msg, ok := resp["systemMessage"]
	if !ok {
		t.Fatal("missing systemMessage key in response")
	}
	return msg
}

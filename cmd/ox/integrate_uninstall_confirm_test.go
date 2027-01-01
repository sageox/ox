package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedOMPIntegration gives uninstallAllIntegrations something to find, so it
// reaches the confirmation prompt instead of returning "No integrations found".
func seedOMPIntegration(t *testing.T) string {
	t.Helper()

	repoRoot := setupUninstallAllTest(t, map[string]string{
		"amp":      ".amp",
		"codex":    ".codex",
		"gemini":   ".gemini",
		"omp":      ".omp",
		"opencode": ".opencode",
	})

	marker := filepath.Join(repoRoot, ".omp", "hooks.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(marker), 0o755))
	require.NoError(t, os.WriteFile(marker, []byte("{}\n"), 0o644))
	return marker
}

// TestUninstallAllIntegrations_UnansweredPromptRemovesNothing is the gate on a
// default-YES prompt: before, an unattended run answered "yes" on the user's
// behalf and removed every integration.
func TestUninstallAllIntegrations_UnansweredPromptRemovesNothing(t *testing.T) {
	marker := seedOMPIntegration(t)

	var err error
	silenceStdout(t, func() {
		withStdin(t, "", func() {
			err = uninstallAllIntegrations(false)
		})
	})

	assert.True(t, errors.Is(err, cli.ErrConfirmationRequired),
		"an unanswered default-yes prompt must fail, not uninstall; got %v", err)
	_, statErr := os.Stat(marker)
	assert.NoError(t, statErr, "nothing may be removed when nobody answered")
}

// TestUninstallAllIntegrations_DeclineRemovesNothing pins that a real "no" is
// still an ordinary, successful cancel — not an error.
func TestUninstallAllIntegrations_DeclineRemovesNothing(t *testing.T) {
	marker := seedOMPIntegration(t)

	var err error
	silenceStdout(t, func() {
		withStdin(t, "n\n", func() {
			err = uninstallAllIntegrations(false)
		})
	})

	require.NoError(t, err)
	_, statErr := os.Stat(marker)
	assert.NoError(t, statErr, "declining must leave integrations in place")
}

// TestUninstallAllIntegrations_PipedYesProceeds proves the prompt still accepts
// a scripted answer — requiring a TTY would break every honest caller.
func TestUninstallAllIntegrations_PipedYesProceeds(t *testing.T) {
	marker := seedOMPIntegration(t)

	var err error
	silenceStdout(t, func() {
		withStdin(t, "y\n", func() {
			err = uninstallAllIntegrations(false)
		})
	})

	require.NoError(t, err)
	_, statErr := os.Stat(marker)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "a piped yes must actually uninstall")
}

// TestUninstallAllIntegrations_GlobalYesProceeds covers the --yes path through
// a command that has its own --force flag: both must work.
func TestUninstallAllIntegrations_GlobalYesProceeds(t *testing.T) {
	marker := seedOMPIntegration(t)

	cli.SetAssumeYes(true)
	t.Cleanup(func() { cli.SetAssumeYes(false) })

	var err error
	silenceStdout(t, func() {
		withStdin(t, "", func() {
			err = uninstallAllIntegrations(false)
		})
	})

	require.NoError(t, err)
	_, statErr := os.Stat(marker)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "--yes must satisfy this prompt")
}

// installFakeAntigravityHookChecker places a controlled ox-adapter-antigravity
// script in OX_ADAPTER_PATH so tests verify CheckHooks parse errors (not missing
// adapter lookup errors) and returns the path to a call-log file proving
// check-hooks was invoked.
func installFakeAntigravityHookChecker(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script adapters require unix")
	}
	adapterDir := os.Getenv("OX_ADAPTER_PATH")
	require.NotEmpty(t, adapterDir)
	callLog := filepath.Join(t.TempDir(), "agy-check-calls")
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
  info)
    echo '{"protocol_version":1,"name":"antigravity","display_name":"Antigravity","version":"0.1.0","type":"session","capabilities":["session_reader","hook_installer"]}'
    ;;
  detect)
    echo '{"detected":true,"reason":"test adapter"}'
    ;;
  check-hooks)
    echo "check-hooks" >> %q
    repo_root=""
    shift
    while [ $# -gt 0 ]; do
      case "$1" in
        --repo-root) repo_root="$2"; shift 2 ;;
        --scope) shift 2 ;;
        *) shift ;;
      esac
    done
    if [ -n "$repo_root" ] && [ -f "$repo_root/.agents/hooks.json" ]; then
      if grep -q 'malformed' "$repo_root/.agents/hooks.json"; then
        echo "invalid antigravity hooks JSON" >&2
        exit 1
      fi
    fi
    echo '{"installed":false,"has_owned_hooks":false,"scope":"project","hook_files":[]}'
    ;;
  uninstall-hooks)
    echo '{"uninstalled":true,"files_modified":[]}'
    ;;
  *)
    echo '{}'
    ;;
esac
`, callLog)
	binPath := filepath.Join(adapterDir, "ox-adapter-antigravity")
	require.NoError(t, fakecli.WriteFile(binPath, []byte(script), 0o755))
	adapters.Unregister("antigravity")
	t.Cleanup(func() { adapters.Unregister("antigravity") })
	return callLog
}

func TestUninstallAllIntegrations_AntigravityInspectionError(t *testing.T) {
	t.Run("does not block removal of unrelated integrations", func(t *testing.T) {
		marker := seedOMPIntegration(t)
		callLog := installFakeAntigravityHookChecker(t)
		repoRoot := filepath.Dir(filepath.Dir(marker))

		agyHooks := filepath.Join(repoRoot, ".agents", "hooks.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(agyHooks), 0o755))
		require.NoError(t, os.WriteFile(agyHooks, []byte("{malformed"), 0o644))

		var err error
		silenceStdout(t, func() {
			err = uninstallAllIntegrations(true)
		})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "Antigravity (project)")
		assert.Contains(t, err.Error(), "invalid antigravity hooks JSON")
		calls, readErr := os.ReadFile(callLog)
		require.NoError(t, readErr, "Antigravity check-hooks must be reached")
		assert.Contains(t, string(calls), "check-hooks")
		_, statErr := os.Stat(marker)
		assert.ErrorIs(t, statErr, os.ErrNotExist, "unrelated integrations must still be removed")
	})

	t.Run("surfaces inspection error instead of reporting no integrations", func(t *testing.T) {
		repoRoot := setupUninstallAllTest(t, map[string]string{
			"amp":      ".amp",
			"codex":    ".codex",
			"gemini":   ".gemini",
			"omp":      ".omp",
			"opencode": ".opencode",
		})
		callLog := installFakeAntigravityHookChecker(t)

		agyHooks := filepath.Join(repoRoot, ".agents", "hooks.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(agyHooks), 0o755))
		require.NoError(t, os.WriteFile(agyHooks, []byte("{malformed"), 0o644))

		var err error
		silenceStdout(t, func() {
			err = uninstallAllIntegrations(true)
		})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "Antigravity (project)")
		assert.Contains(t, err.Error(), "invalid antigravity hooks JSON")
		calls, readErr := os.ReadFile(callLog)
		require.NoError(t, readErr, "Antigravity check-hooks must be reached")
		assert.Contains(t, string(calls), "check-hooks")
	})

	t.Run("valid empty Antigravity hooks file succeeds with no error", func(t *testing.T) {
		marker := seedOMPIntegration(t)
		callLog := installFakeAntigravityHookChecker(t)
		repoRoot := filepath.Dir(filepath.Dir(marker))

		agyHooks := filepath.Join(repoRoot, ".agents", "hooks.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(agyHooks), 0o755))
		require.NoError(t, os.WriteFile(agyHooks, []byte("{}\n"), 0o644))

		var err error
		silenceStdout(t, func() {
			err = uninstallAllIntegrations(true)
		})

		require.NoError(t, err)
		calls, readErr := os.ReadFile(callLog)
		require.NoError(t, readErr, "Antigravity check-hooks must be reached")
		assert.Contains(t, string(calls), "check-hooks")
		_, statErr := os.Stat(marker)
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("prints manual Claude plugin cleanup steps even when Antigravity inspection fails", func(t *testing.T) {
		repoRoot := setupUninstallAllTest(t, map[string]string{
			"amp":      ".amp",
			"codex":    ".codex",
			"gemini":   ".gemini",
			"opencode": ".opencode",
		})
		_ = installFakeAntigravityHookChecker(t)
		env := setupPetEnv(t, false)
		_, _, err := runPet(t, "enable", petHostClaude)
		require.NoError(t, err)
		require.DirExists(t, env.dir)

		agyHooks := filepath.Join(repoRoot, ".agents", "hooks.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(agyHooks), 0o755))
		require.NoError(t, os.WriteFile(agyHooks, []byte("{malformed"), 0o644))

		var uninstallErr error
		out := captureStdoutForPlanCLI(t, func() {
			uninstallErr = uninstallAllIntegrations(true)
		})

		require.Error(t, uninstallErr)
		assert.Contains(t, uninstallErr.Error(), "Antigravity (project)")
		assert.Contains(t, uninstallErr.Error(), "invalid antigravity hooks JSON")
		assert.NoDirExists(t, env.dir)
		assert.Contains(t, out, "/plugin uninstall ox-cli-oxy@ox-cli-pets")
		assert.Contains(t, out, "/plugin marketplace remove ox-cli-pets")
		assert.NotContains(t, out, "Integrations uninstalled.")
		assert.NotContains(t, out, "All integrations uninstalled")
	})
}

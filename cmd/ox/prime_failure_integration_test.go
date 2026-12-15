//go:build integration

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/testguard"
	"github.com/stretchr/testify/require"
)

// Failure prevented: the hook receives only an exit status, or a child writes
// the telemetry report into the coworker's context instead of the private pipe.
func TestPrimeFailureCLI(t *testing.T) {
	skipIntegration(t)
	bin := testguard.BuildOxBinary(t, repoPath("..", ".."))
	dir := t.TempDir()
	initGitRepo(t, dir)
	hookEnv := append(noInputCLIEnv(t), "OX_PROJECT_ROOT="+dir)
	env := append(hookEnv, envStartedByOx+"=1")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// Exercise the normal hook entry point and its child with the same binary.
	project := filepath.Join(dir, ".sageox")
	require.NoError(t, os.MkdirAll(project, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(project, "config.json"), []byte(`{"config_version":"2","repo_id":"test-repo-id"}`), 0600))
	hook := testguard.OxCmdContext(t, ctx, bin, dir, hookEnv, "agent", "hook", "SessionStart")
	output, hookErr := hook.CombinedOutput()
	require.Error(t, hookErr)
	require.Contains(t, string(output), "hook: prime failed")

	// With no ambient coworker, prime should reject the invocation and report
	// the fixed reason while preserving the underlying process exit status.
	cmd := testguard.OxCmdContext(t, ctx, bin, dir, env, "agent", "prime")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := runPrimeChild(cmd)
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, "usage", postHogErrorKind(err, exit.ExitCode()))
	require.Equal(t, "no supported AI coworker detected", postHogErrorDetail(err))
	require.NotContains(t, stdout.String(), postHogErrorDetail(err))
	require.NotContains(t, stderr.String(), postHogErrorDetail(err))

	// Successful prime help must pass through with no failure attached.
	stdout.Reset()
	help := testguard.OxCmdContext(t, ctx, bin, dir, env, "agent", "prime", "--help")
	help.Stdout = &stdout
	require.NoError(t, runPrimeChild(help))
	require.Contains(t, stdout.String(), "ox agent prime")
}

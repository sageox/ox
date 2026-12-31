//go:build !short

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: the count is right but never sent from a release build,
// because a git hook does not start the counter or main does not recognize it.
func TestSessionCoverage_ReleaseBuildCountsFromAGitHook(t *testing.T) {
	if testing.Short() {
		t.Skip("short: builds and runs a real ox binary")
	}
	e := newPostHogE2E(t)
	repo, err := filepath.EvalSymlinks(e.workDir)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".sageox", "config.json"),
		[]byte(`{"config_version":"2","repo_id":"repo_coverage_e2e"}`), 0o600))
	initialized := time.Now().Add(-72 * time.Hour).Format(time.RFC3339)
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+initialized) // safe: runs git, not ox
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}

	const id = "11111111-1111-4111-8111-111111111111"
	at := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339Nano)
	record := func(typ, content string) string {
		return jsonLine(t, map[string]any{"type": typ, "sessionId": id, "timestamp": at, "cwd": repo,
			"message": map[string]any{"role": typ, "content": []any{map[string]any{"type": "text", "text": content}}}})
	}
	transcript := filepath.Join(e.home, ".claude", "projects", "-repo", id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(transcript), 0o755))
	require.NoError(t, os.WriteFile(transcript, []byte(record("user", "fix it")+"\n"+record("assistant", "done")+"\n"), 0o600))
	quiet := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(transcript, quiet, quiet))

	// An ephemeral machine sends no count, and ox reads one from testguard's
	// OX_NO_DAEMON, or from a HOME with no config folder to persist into.
	require.NoError(t, os.MkdirAll(filepath.Join(e.home, ".config", "sageox"), 0o700))
	env := append(e.env, "OX_NO_DAEMON=", "SAGEOX_DAEMON=false")
	output, code, _ := testguard.RunOx(t, e.bin, repo, env, "hooks", "post-commit")
	require.Zero(t, code, output)

	event := e.nextEvent(t)
	assert.Equal(t, sessionCoverageEvent, event["event"], "the git hook itself sends no command event")
	props := event["properties"].(map[string]any)
	assert.EqualValues(t, 1, props["unrecorded"])
	assert.Equal(t, "repo_coverage_e2e", props["repo_id"])

	// ox status says so itself, with telemetry off.
	output, _, _ = testguard.RunOx(t, e.bin, repo, append(env, "DO_NOT_TRACK=1"), "status")
	assert.Contains(t, output, "1 session from the last 7 days was not recorded")
}

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/constants"
	"github.com/sageox/ox/internal/ephemeral"
	oxruntime "github.com/sageox/ox/internal/runtime"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/sageox/ox/internal/telemetry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newCoverageFixture is an import fixture whose repository was set up for
// SageOx three days ago.
func newCoverageFixture(t *testing.T) *importFixture {
	t.Helper()
	f := newUncommittedCoverageFixture(t)
	runGit(t, f.projectRoot, "add", "-f", ".sageox/config.json")
	when := time.Now().Add(-72 * time.Hour).Format(time.RFC3339)
	commit := exec.Command("git", "-C", f.projectRoot, "-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-qm", "init")
	commit.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+when) // safe: runs git, not ox
	out, err := commit.CombinedOutput()
	require.NoError(t, err, string(out))
	return f
}

// newUncommittedCoverageFixture is the same repository before anyone committed
// its SageOx config.
func newUncommittedCoverageFixture(t *testing.T) *importFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("short: initializes git repositories")
	}
	f := newImportFixture(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OX_SESSION_RECORDING", "")
	// An ephemeral machine reports nothing. The probe is cached for the whole
	// process, so clear what would say so here and what another test cached.
	for _, key := range []string{"CI", "GITHUB_ACTIONS", "CODESPACES", "CLAUDE_CODE_REMOTE", "DEVIN_TASK_ID", "AMP_ORB", "OX_EPHEMERAL", "OX_NO_DAEMON", "OX_PERSIST_DISK"} {
		t.Setenv(key, "")
	}
	ephemeral.SetUserConfigPreference(nil)
	oxruntime.Reset()
	t.Cleanup(oxruntime.Reset)
	return f
}

// offPathHookOutput runs the shipped Claude Code hook with ox installed but off
// PATH, so the reader is held to what the hook really prints.
func offPathHookOutput(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the hook is POSIX shell")
	}
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".local", "bin", "ox"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	var out bytes.Buffer
	cmd := exec.Command("/bin/sh", "-c", strings.Replace(constants.OxHookCommandClaudeCodeTemplate, "%s", "SessionStart", 1))
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "SHELL=/bin/zsh"}
	cmd.Stdout = &out
	require.NoError(t, cmd.Run())
	return out.String()
}

// Failure prevented: a hook that cannot find ox records nothing and reports
// nothing, so the count is the only sign of it; and a count that includes
// sessions ox recorded, or could never have, would send us fixing nothing.
func TestCountSessionCoverage(t *testing.T) {
	f := newCoverageFixture(t)
	day := time.Now().Add(-24 * time.Hour)
	const (
		offPath  = "11111111-1111-4111-8111-111111111111"
		recorded = "22222222-2222-4222-8222-222222222222"
		silent   = "33333333-3333-4333-8333-333333333333"
		tooOld   = "44444444-4444-4444-8444-444444444444"
		running  = "55555555-5555-4555-8555-555555555555"
	)
	offFile := f.add(t, pastSession{agent: nativeimport.AgentClaude, id: offPath, start: day, prompt: "fix it", reply: "done"})
	line := jsonLine(t, map[string]any{"type": "attachment", "sessionId": offPath, "timestamp": day.UTC().Format(time.RFC3339Nano),
		"attachment": map[string]any{"type": "hook_success", "command": constants.OxHookCommandClaudeCodeTemplate, "stdout": offPathHookOutput(t)}})
	appendTo(t, offFile, line)
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: recorded, start: day, prompt: "fix it", reply: "done"})
	capture := filepath.Join(f.ledgerPath, ".sageox", "cache", "sessions", "2026-12-01T10-00-t-OxAbCd", "raw.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(capture), 0o755))
	require.NoError(t, os.WriteFile(capture, []byte(jsonLine(t, map[string]any{"type": "header",
		"metadata": map[string]any{"agent_type": "claude-code", "native_sessions": []any{map[string]any{"id": recorded}}}})+"\n"), 0o600))
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: silent, start: day, prompt: "fix it", reply: "done"})
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: tooOld, start: time.Now().Add(-96 * time.Hour), prompt: "fix it", reply: "done"})
	runningFile := f.add(t, pastSession{agent: nativeimport.AgentClaude, id: running, start: day, prompt: "fix it", reply: "done"})
	require.NoError(t, os.Chtimes(runningFile, time.Now(), time.Now()))

	got, err := countSessionCoverage(context.Background(), f.projectRoot, time.Now())

	require.NoError(t, err)
	assert.Equal(t, 3, got["sessions"], "not the one before SageOx, nor the one still running")
	assert.Equal(t, 1, got["recorded"])
	assert.Equal(t, 2, got["unrecorded"])
	assert.Equal(t, 1, got["unrecorded_ox_off_path"])
	assert.Equal(t, 1, got["unrecorded_hooks_not_installed"])
	for name, value := range got {
		if text, ok := value.(string); ok {
			assert.Contains(t, []string{"repo_id", "team_id"}, name, "only SageOx IDs leave as text: %s", text)
		}
	}
}

// appendTo adds a record to a quiet native file and leaves it quiet.
func appendTo(t *testing.T, path, line string) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = file.WriteString(line + "\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
}

// Failure prevented: reporting sessions a coworker chose not to record, or
// after they opted out of telemetry.
func TestRunSessionCoverageSendsOnlyWhenItShould(t *testing.T) {
	tests := []struct {
		name  string
		env   map[string]string
		empty bool
		want  int
	}{
		{name: "an unrecorded session", want: 1},
		{name: "recording is manual", env: map[string]string{"OX_SESSION_RECORDING": "manual"}},
		{name: "telemetry opted out", env: map[string]string{"DO_NOT_TRACK": "1"}},
		{name: "no sessions yet", empty: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCoverageFixture(t)
			t.Setenv("DO_NOT_TRACK", "")
			t.Setenv("SAGEOX_TELEMETRY", "")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if !tt.empty {
				f.add(t, pastSession{agent: nativeimport.AgentClaude, id: "11111111-1111-4111-8111-111111111111",
					start: time.Now().Add(-24 * time.Hour), prompt: "fix it", reply: "done"})
			}
			var sent []map[string]any
			old := capturePostHogUsage
			capturePostHogUsage = func(event string, props map[string]any, _ telemetry.CaptureOpts) {
				if event == sessionCoverageEvent {
					sent = append(sent, props)
				}
			}
			t.Cleanup(func() { capturePostHogUsage = old })
			stamp := sessionCoverageStamp(f.projectRoot)
			require.NoError(t, os.MkdirAll(filepath.Dir(stamp), 0o700))
			require.NoError(t, os.WriteFile(stamp, nil, 0o600))
			t.Chdir(f.projectRoot)

			runSessionCoverage()

			assert.Len(t, sent, tt.want)
			if tt.empty {
				info, err := os.Stat(stamp)
				require.NoError(t, err)
				assert.Greater(t, time.Since(info.ModTime()), sessionCoverageEvery-2*sessionCoverageRetry, "nothing found: look again within the hour, not tomorrow")
			}
		})
	}
}

// Failure prevented: every ox command rereading a week of session files, or one
// report sent per command instead of per day.
func TestStartSessionCoverageOncePerDay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in counter is a shell script")
	}
	f := newCoverageFixture(t)
	runs := filepath.Join(t.TempDir(), "runs")
	exe := filepath.Join(t.TempDir(), "counter")
	require.NoError(t, os.WriteFile(exe, []byte("#!/bin/sh\necho \"$1\" >>'"+runs+"'\n"), 0o755))
	old := sessionCoverageExecutable
	sessionCoverageExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { sessionCoverageExecutable = old })
	started := func() int {
		data, _ := os.ReadFile(runs)
		return strings.Count(string(data), sessionCoverageArg)
	}

	startSessionCoverage(f.projectRoot)
	startSessionCoverage(f.projectRoot)
	require.Eventually(t, func() bool { return started() == 1 }, 5*time.Second, 20*time.Millisecond)

	yesterday := time.Now().Add(-25 * time.Hour)
	require.NoError(t, os.Chtimes(sessionCoverageStamp(f.projectRoot), yesterday, yesterday))
	startSessionCoverage(f.projectRoot)
	require.Eventually(t, func() bool { return started() == 2 }, 5*time.Second, 20*time.Millisecond)
}

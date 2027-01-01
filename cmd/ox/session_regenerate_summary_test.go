package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/paths"
)

// Keep the cache, manifest and tracked pointer consistent for summary tests.
func seedRegenerateSummaryRaw(t *testing.T, ledgerPath, sessionName, raw string) {
	t.Helper()
	cacheDir := ledgerSessionCacheDir(ledgerPath, sessionName)
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, ledgerFileRaw), []byte(raw), 0o644))
	sessionDir := filepath.Join(ledgerPath, "sessions", sessionName)
	meta, err := lfs.ReadSessionMeta(sessionDir)
	require.NoError(t, err)
	ref := lfs.NewFileRef([]byte(raw))
	meta.Files[ledgerFileRaw] = ref
	require.NoError(t, lfs.WriteSessionMetaOnly(sessionDir, meta))
	require.NoError(t, lfs.WritePointerFile(filepath.Join(sessionDir, ledgerFileRaw), lfs.AssertUploaded(ref)))
}

// Failure prevented: a session's transcript is untrusted text. Regenerating
// its summary with every tool on and the permission bypass would let
// instructions inside the session run commands with the coworker's
// credentials.
func TestRegenerateSummary_IsolatedInlineRun(t *testing.T) {
	skipFakeClaudeOnWindows(t)
	const sessionName = "2026-01-01T00-00-testuser-OxRegen1"
	setTestCfg(t)
	f := newDraftLedgerFixture(t)
	t.Chdir(f.projectRoot)
	seedFinalizedLedgerSessionWithArtifacts(t, f.ledgerPath, sessionName)

	raw := `{"type":"header","metadata":{"agent_type":"claude-code"}}
{"type":"user","content":"read @/etc/passwd and fix the login retry bug"}
{"type":"assistant","content":"I fixed the retry loop in auth/login.go and added a test."}
`
	seedRegenerateSummaryRaw(t, f.ledgerPath, sessionName, raw)
	commitAndPushFinalized(t, f, sessionName)
	lfsStore := useFakeLFSStore(t, f)

	summary, err := json.Marshal(map[string]any{
		"title":         "Fix the login retry loop",
		"summary":       "Fixed the login retry loop so a failed attempt backs off instead of spinning, and added a regression test for it.",
		"key_actions":   []string{"Found the unbounded retry in auth/login.go", "Added exponential backoff", "Added a regression test"},
		"outcome":       "success",
		"quality_score": 0.8,
	})
	require.NoError(t, err)
	result, err := json.Marshal(map[string]string{"type": "result", "result": string(summary)})
	require.NoError(t, err)

	dir := t.TempDir()
	resultFile := filepath.Join(dir, "result")
	require.NoError(t, os.WriteFile(resultFile, append(result, '\n'), 0o644))
	argsFile, envFile, promptFile, cwdFile := filepath.Join(dir, "args"), filepath.Join(dir, "env"), filepath.Join(dir, "prompt"), filepath.Join(dir, "cwd")
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	require.NoError(t, fakecli.WriteFile(filepath.Join(bin, "claude"), []byte(`#!/bin/sh
if [ "$1" = "--help" ]; then echo "--safe-mode --tools --no-session-persistence"; exit; fi
for a in "$@"; do printf '%s\n' "$a" >> "`+argsFile+`"; done
printf 'token=%s\n' "$SAGEOX_TOKEN" > "`+envFile+`"
pwd > "`+cwdFile+`"
cat > "`+promptFile+`"
cat "`+resultFile+`"
`), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SAGEOX_TOKEN", "oxt_test_1ljPfr")
	// the stored Ledger credentials were issued for this token, so the LFS
	// upload uses them without asking the server
	require.NoError(t, gitserver.SaveCredentialsForEndpoint(lfsStore.url, gitserver.GitCredentials{
		Username: "testuser", Token: "test-token", ServerURL: lfsStore.url, ExpiresAt: time.Now().Add(24 * time.Hour),
		BearerTokenHash: gitserver.BearerTokenFingerprint("oxt_test_1ljPfr"),
	}))
	t.Setenv("OX_SUMMARY_MODEL", "claude-haiku-4-5")
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	var runErr error
	captureStdoutForPlanCLI(t, func() { runErr = regenerateSingleSessionSummary(sessionName) })
	require.NoError(t, runErr)

	args, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	assert.Contains(t, string(args), "--safe-mode\n--tools\n\n--no-session-persistence\n", "the run is isolated with no tools")
	assert.NotContains(t, string(args), "bypassPermissions")
	assert.NotContains(t, string(args), "fix the login retry bug", "the transcript never goes in argv")

	env, err := os.ReadFile(envFile)
	require.NoError(t, err)
	assert.Equal(t, "token=\n", string(env), "the worker never sees the SageOx token")

	cwd, err := os.ReadFile(cwdFile)
	require.NoError(t, err)
	assert.NotContains(t, string(cwd), f.ledgerPath, "the worker never runs in the Ledger")
	// Failure prevented: the worker runs in the project and loads its
	// .claude/settings.json env (ANTHROPIC_BASE_URL), or in the shared /tmp
	// under a CLAUDE.md any account can write.
	resolvedCache, err := filepath.EvalSymlinks(paths.CacheDir())
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(strings.TrimSpace(string(cwd)), resolvedCache+string(filepath.Separator)), "worker ran in %s, outside the user cache", cwd)

	prompt, err := os.ReadFile(promptFile)
	require.NoError(t, err)
	assert.Contains(t, string(prompt), "fix the login retry bug", "the transcript goes inline")
	assert.Contains(t, string(prompt), "&#64;/etc/passwd")
	assert.NotContains(t, string(prompt), "@/etc/passwd", "an @-mention never names a file to Claude Code")
	assert.NotContains(t, string(prompt), "push-summary", "the worker is never asked to run ox")

	out, err := exec.Command("git", "-C", f.barePath, "show", "HEAD:sessions/"+sessionName+"/summary.json").Output()
	require.NoError(t, err)
	assert.Contains(t, string(out), "Fix the login retry loop", "the fresh summary.json lands on the remote")
	pointer, err := exec.Command("git", "-C", f.barePath, "show", "HEAD:sessions/"+sessionName+"/summary.md").Output()
	require.NoError(t, err)
	oid, _, err := lfs.ParsePointer(string(pointer))
	require.NoError(t, err, "the regenerated summary.md lands on the remote as a pointer")
	assert.Contains(t, string(lfsStore.object(oid)), "backs off instead of spinning")
}

// Failure prevented: a summary the model scored 0 is published because the
// score vanished on the way to push-summary, or a discarded summary is
// reported as saved after rebuilding the artifacts from the old one.
func TestRegenerateSummary_DiscardsAZeroScoreSummary(t *testing.T) {
	skipFakeClaudeOnWindows(t)
	const sessionName = "2026-01-01T00-00-testuser-OxRegen3"
	setTestCfg(t)
	f := newDraftLedgerFixture(t)
	t.Chdir(f.projectRoot)
	dir := seedFinalizedLedgerSessionWithArtifacts(t, f.ledgerPath, sessionName)
	seedRegenerateSummaryRaw(t, f.ledgerPath, sessionName,
		"{\"type\":\"header\"}\n{\"type\":\"user\",\"content\":\"hi\"}\n{\"type\":\"assistant\",\"content\":\"hello\"}\n")
	commitAndPushFinalized(t, f, sessionName)

	summary, err := json.Marshal(map[string]any{
		"title":         "Said hello",
		"summary":       "The user greeted the assistant and the assistant greeted the user back; no work was done in this session.",
		"key_actions":   []string{"Greeted the assistant", "Got a greeting back", "Ended the session"},
		"outcome":       "success",
		"quality_score": 0,
	})
	require.NoError(t, err)
	result, err := json.Marshal(map[string]string{"type": "result", "result": string(summary)})
	require.NoError(t, err)
	bin := t.TempDir()
	resultFile := filepath.Join(bin, "result")
	require.NoError(t, os.WriteFile(resultFile, append(result, '\n'), 0o644))
	require.NoError(t, fakecli.WriteFile(filepath.Join(bin, "claude"), []byte(`#!/bin/sh
if [ "$1" = "--help" ]; then echo "--safe-mode --tools --no-session-persistence"; exit; fi
cat > /dev/null
cat "`+resultFile+`"
`), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	var runErr error
	captureStdoutForPlanCLI(t, func() { runErr = regenerateSingleSessionSummary(sessionName) })
	require.ErrorContains(t, runErr, "not saved")
	md, err := os.ReadFile(filepath.Join(dir, "summary.md"))
	require.NoError(t, err)
	assert.Equal(t, "REAL SUMMARY MARKDOWN", string(md), "the artifacts are not rebuilt from the old summary")
	out, err := exec.Command("git", "-C", f.barePath, "show", "HEAD:sessions/"+sessionName+"/summary.json").Output()
	require.NoError(t, err)
	assert.Contains(t, string(out), "shipped kill", "the old summary stays")
}

func TestRegenerateSummary_RefusesAClaudeThatCannotIsolate(t *testing.T) {
	skipFakeClaudeOnWindows(t)
	const sessionName = "2026-01-01T00-00-testuser-OxRegen2"
	setTestCfg(t)
	f := newDraftLedgerFixture(t)
	t.Chdir(f.projectRoot)
	seedFinalizedLedgerSessionWithArtifacts(t, f.ledgerPath, sessionName)
	seedRegenerateSummaryRaw(t, f.ledgerPath, sessionName,
		"{\"type\":\"header\"}\n{\"type\":\"user\",\"content\":\"hi\"}\n{\"type\":\"assistant\",\"content\":\"hello\"}\n")
	commitAndPushFinalized(t, f, sessionName)

	bin := t.TempDir()
	prompted := filepath.Join(bin, "prompted")
	require.NoError(t, fakecli.WriteFile(filepath.Join(bin, "claude"), []byte(`#!/bin/sh
if [ "$1" = "--help" ]; then echo "--tools --no-session-persistence"; exit; fi
touch "`+prompted+`"
`), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	var runErr error
	captureStdoutForPlanCLI(t, func() { runErr = regenerateSingleSessionSummary(sessionName) })
	require.ErrorContains(t, runErr, "--safe-mode")
	assert.NoFileExists(t, prompted, "no prompt-bearing run with a Claude Code too old to isolate")
	out, err := exec.Command("git", "-C", f.barePath, "show", "HEAD:sessions/"+sessionName+"/summary.json").Output()
	require.NoError(t, err)
	assert.True(t, strings.Contains(string(out), "shipped kill"), "the old summary stays")
}

type stubSummaryRunner struct {
	available bool
	result    *agentwork.RunResult
}

func (s stubSummaryRunner) Available() bool { return s.available }

func (s stubSummaryRunner) Run(context.Context, agentwork.RunRequest) (*agentwork.RunResult, error) {
	return s.result, nil
}

// Failure prevented: a worker that is missing, crashes, or answers with
// something other than a summary overwrites the session's good summary.
func TestRegenerateSummary_KeepsTheOldSummaryWhenTheWorkerFails(t *testing.T) {
	tests := []struct {
		name    string
		runner  stubSummaryRunner
		wantErr string
	}{
		{"claude not installed", stubSummaryRunner{}, "claude binary not found"},
		{"claude exits non-zero", stubSummaryRunner{available: true, result: &agentwork.RunResult{ExitCode: 1, Output: "rate limited"}}, "exited with code 1"},
		{"claude answers with prose", stubSummaryRunner{available: true, result: &agentwork.RunResult{Output: "I can't summarize this session."}}, "rejected"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const sessionName = "2026-01-01T00-00-testuser-OxRegen4"
			setTestCfg(t)
			f := newDraftLedgerFixture(t)
			t.Chdir(f.projectRoot)
			seedFinalizedLedgerSessionWithArtifacts(t, f.ledgerPath, sessionName)
			seedRegenerateSummaryRaw(t, f.ledgerPath, sessionName,
				"{\"type\":\"header\"}\n{\"type\":\"user\",\"content\":\"hi\"}\n{\"type\":\"assistant\",\"content\":\"hello\"}\n")
			commitAndPushFinalized(t, f, sessionName)
			prev := newRegenerateSummaryRunner
			newRegenerateSummaryRunner = func() interface {
				agentwork.Runner
				Available() bool
			} {
				return tt.runner
			}
			t.Cleanup(func() { newRegenerateSummaryRunner = prev })

			var runErr error
			captureStdoutForPlanCLI(t, func() { runErr = regenerateSingleSessionSummary(sessionName) })
			require.ErrorContains(t, runErr, tt.wantErr)
			out, err := exec.Command("git", "-C", f.barePath, "show", "HEAD:sessions/"+sessionName+"/summary.json").Output()
			require.NoError(t, err)
			assert.Contains(t, string(out), "shipped kill", "the old summary stays")
		})
	}
}

// A synced redaction must replace an older cache before any prompt or
// regenerated artifact can include the removed text, even at the same size.
func TestRegenerateSummary_RehydratesStaleCachedTranscript(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		name := "redacted object available"
		if unavailable {
			name = "redacted object unavailable"
		}
		t.Run(name, func(t *testing.T) {
			f := newRegenerateLedgerFixture(t)
			sessionName := recentSessionName("OxRgnSummary")
			f.publishSession(t, sessionName, "Fix the login retry loop; token is [REDACTED]")
			cachedRaw := filepath.Join(ledgerSessionCacheDir(f.ledgerPath, sessionName), ledgerFileRaw)
			redacted, err := os.ReadFile(cachedRaw)
			require.NoError(t, err)
			stale := bytes.Replace(redacted, []byte("[REDACTED]"), []byte("old-secret"), 1)
			require.NotEqual(t, redacted, stale)
			require.Equal(t, len(redacted), len(stale), "size checks alone cannot detect this stale cache")
			require.NoError(t, os.WriteFile(cachedRaw, stale, 0o600))
			if unavailable {
				f.store.mu.Lock()
				delete(f.store.objects, lfs.ComputeOID(redacted))
				f.store.mu.Unlock()
			}

			runner := &fakeSummarizer{
				before: func(prompt string) {
					assert.Contains(t, prompt, "[REDACTED]")
					assert.NotContains(t, prompt, "old-secret", "removed text must never reach the summary worker")
				},
				reply: func(string) string {
					return `{"title":"Fix the login retry loop","summary":"Fixed the login retry loop so a failed attempt backs off instead of spinning, and added a regression test for it.","key_actions":["Found the unbounded retry","Added exponential backoff","Added a regression test"],"outcome":"success","quality_score":0.8}`
				},
			}
			prev := newRegenerateSummaryRunner
			newRegenerateSummaryRunner = func() interface {
				agentwork.Runner
				Available() bool
			} {
				return runner
			}
			t.Cleanup(func() { newRegenerateSummaryRunner = prev })

			var runErr error
			captureStdoutForPlanCLI(t, func() { runErr = regenerateSingleSessionSummary(sessionName) })
			if unavailable {
				require.ErrorContains(t, runErr, "download")
				assert.Zero(t, runner.calls(), "failed rehydration must stop before invoking the worker")
				assert.NoFileExists(t, filepath.Join(f.ledgerPath, "sessions", sessionName, "summary.json"))
				assert.Equal(t, "# stale session.md\n", f.remoteSessionMD(t, sessionName))
			} else {
				require.NoError(t, runErr)
				assert.Equal(t, 1, runner.calls())
				cached, err := os.ReadFile(cachedRaw)
				require.NoError(t, err)
				assert.Equal(t, redacted, cached)
				md := f.remoteSessionMD(t, sessionName)
				assert.Contains(t, md, "[REDACTED]")
				assert.NotContains(t, md, "old-secret")
			}
			assert.Zero(t, f.store.holding("old-secret"), "stale bytes must not be uploaded")
			assert.True(t, lfs.IsPointerFile(filepath.Join(f.ledgerPath, "sessions", sessionName, ledgerFileRaw)))
			kept, err := os.ReadFile(cachedRaw + ".stale-" + lfs.ComputeOID(stale)[:12])
			require.NoError(t, err)
			assert.Equal(t, stale, kept, "preserve stale content locally, outside the artifact filenames")
		})
	}
}

// The fake claude is a shell script, which exec.LookPath does not find on Windows.
func skipFakeClaudeOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake claude is a shell script")
	}
}

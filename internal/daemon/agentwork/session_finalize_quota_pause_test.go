package agentwork

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/testutil/fakecli"
)

func TestClassifyAgentFailure(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   string
	}{
		{"weekly limit", "You've hit your weekly limit · resets Oct 12 at 7am (America/Los_Angeles)", failureReasonQuotaExhausted},
		{"plain limit", "You've hit your limit", failureReasonQuotaExhausted},
		{"usage limit", "Claude AI usage limit reached|1760000000", failureReasonQuotaExhausted},
		{"rate limit mixed case", "API Error: Rate Limit exceeded", failureReasonQuotaExhausted},
		{"not logged in", "Not logged in · Please run /login", failureReasonAuthRequired},
		{"run login only", "please run /login to continue", failureReasonAuthRequired},
		{"authentication error", "API Error: 401 authentication_error", failureReasonAuthRequired},
		{"unauthorized", "401 Unauthorized", failureReasonAuthRequired},
		{"invalid api key", "Invalid API key · Fix external API key", failureReasonAuthRequired},
		{"unrelated mention of authentication", "could not summarize the authentication refactor", failureReasonUnknown},
		{"unrelated failure", "permission denied reading transcript", failureReasonUnknown},
		{"empty", "", failureReasonUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, classifyAgentFailure(tt.output))
		})
	}
}

func TestParseQuotaReset(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	now := time.Date(2026, 10, 8, 14, 30, 0, 0, la)

	tests := []struct {
		name   string
		output string
		want   time.Time
		ok     bool
	}{
		{"date and hour", "You've hit your weekly limit · resets Oct 12 at 7am (America/Los_Angeles)",
			time.Date(2026, 10, 12, 7, 0, 0, 0, la), true},
		{"hour only later today", "You've hit your weekly limit · resets 5pm (America/Los_Angeles)",
			time.Date(2026, 10, 8, 17, 0, 0, 0, la), true},
		{"hour only already past rolls to tomorrow", "You've hit your weekly limit · resets 5am (America/Los_Angeles)",
			time.Date(2026, 10, 9, 5, 0, 0, 0, la), true},
		{"minutes", "resets 7:30pm (America/Los_Angeles)",
			time.Date(2026, 10, 8, 19, 30, 0, 0, la), true},
		{"date already past rolls to next year", "resets Jan 2 at 12am (America/Los_Angeles)",
			time.Date(2027, 1, 2, 0, 0, 0, 0, la), true},
		{"dated reset that just passed is unknown", "resets Oct 8 at 12pm (America/Los_Angeles)", time.Time{}, false},
		{"epoch suffix", "Claude AI usage limit reached|1791500000",
			time.Unix(1791500000, 0), true},
		{"twelve pm is noon", "resets Oct 9 at 12pm (America/Los_Angeles)",
			time.Date(2026, 10, 9, 12, 0, 0, 0, la), true},
		{"unknown zone", "resets 5am (Mars/Olympus)", time.Time{}, false},
		{"no reset text", "You've hit your limit", time.Time{}, false},
		{"hour out of range", "resets 13pm (America/Los_Angeles)", time.Time{}, false},
		{"bad day", "resets Feb 31 at 5am (America/Los_Angeles)", time.Time{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseQuotaReset(tt.output, now)
			require.Equal(t, tt.ok, ok)
			if tt.ok {
				assert.True(t, tt.want.Equal(got), "want %s got %s", tt.want, got)
			}
		})
	}
}

func TestQuotaPauseUntil(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		output string
		want   time.Time
	}{
		{"parsed reset", "resets 11pm (UTC)", time.Date(2026, 10, 8, 23, 0, 0, 0, time.UTC)},
		{"unparsable falls back to one hour", "You've hit your limit", now.Add(time.Hour)},
		{"just-passed dated reset falls back to one hour", "resets Oct 8 at 11am (UTC)", now.Add(time.Hour)},
		{"far reset capped at seven days", "resets Oct 30 at 7am (UTC)", now.Add(7 * 24 * time.Hour)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, tt.want.Equal(quotaPauseUntil(tt.output, now)))
		})
	}
}

// A quota exit is global: once one session hits it, every other session must
// skip the claude spawn (SkipLLM) until the pause ends, with one WARN total.
func TestQuotaExhaustionPausesSummarizationForAllSessions(t *testing.T) {
	var logs bytes.Buffer
	handler := NewSessionFinalizeHandlerForTest(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	clock := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	handler.now = func() time.Time { return clock }

	itemFor := func(name string) *WorkItem {
		ledgerPath := createTestSession(t, name, nil)
		sessionDir := filepath.Join(ledgerPath, "sessions", name)
		return &WorkItem{ID: name, Type: sessionFinalizeType, Payload: &SessionFinalizePayload{
			SessionDir: sessionDir, RawPath: filepath.Join(sessionDir, "raw.jsonl"),
			Missing: requiredArtifacts, LedgerPath: ledgerPath,
		}}
	}

	first := itemFor("2026-05-04T15-00-testuser-OxQuotaA")
	req, err := handler.BuildPrompt(first)
	require.NoError(t, err)
	require.False(t, req.SkipLLM, "no pause yet: the agent must run")

	quotaExit := &RunResult{ExitCode: 1, Output: "You've hit your weekly limit · resets 11pm (UTC)"}
	require.NoError(t, handler.ProcessResult(first, quotaExit))

	var skippedItem *WorkItem
	for _, name := range []string{"2026-05-04T15-00-testuser-OxQuotaB", "2026-05-04T15-00-testuser-OxQuotaC"} {
		second := itemFor(name)
		skippedItem = second
		req, err = handler.BuildPrompt(second)
		require.NoError(t, err)
		require.True(t, req.SkipLLM, "paused: the agent must not be spawned for %s", name)
		require.NoError(t, handler.ProcessResult(second, &RunResult{}))
		entries, err := os.ReadDir(second.Payload.(*SessionFinalizePayload).SessionDir)
		require.NoError(t, err)
		for _, e := range entries {
			assert.NotContains(t, e.Name(), "summary", "paused item must not write a summary or failure stub")
		}
	}

	// a repeat quota exit from an in-flight item must not announce a second pause
	require.NoError(t, handler.ProcessResult(itemFor("2026-05-04T15-00-testuser-OxQuotaD"), quotaExit))

	var warns, pauseWarns, skipDebug, resumed int
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var rec struct {
			Level  string `json:"level"`
			Msg    string `json:"msg"`
			Reason string `json:"reason"`
			Until  string `json:"until"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		switch {
		case rec.Msg == "summarization paused: claude quota exhausted":
			pauseWarns++
			assert.Equal(t, "WARN", rec.Level)
			assert.Contains(t, rec.Until, "2026-10-08T23:00:00")
		case rec.Msg == "summarization agent exited with error, discarding output":
			warns++
			assert.Equal(t, failureReasonQuotaExhausted, rec.Reason)
		case strings.HasPrefix(rec.Msg, "summarization paused, skipping session"):
			skipDebug++
			assert.NotEqual(t, "WARN", rec.Level)
		case rec.Msg == "summarization resumed: quota pause ended":
			resumed++
		}
	}
	assert.Equal(t, 1, pauseWarns, "pause start is announced exactly once")
	assert.Equal(t, 2, warns, "each failing exit keeps its own diagnostic WARN with a reason")
	assert.Equal(t, 2, skipDebug, "one non-WARN line per skipped session")
	assert.Zero(t, resumed)

	// pause expires: agent runs again and the end is logged once
	clock = time.Date(2026, 10, 8, 23, 0, 1, 0, time.UTC)
	for range 2 {
		req, err = handler.BuildPrompt(itemFor("2026-05-04T15-00-testuser-OxQuotaE"))
		require.NoError(t, err)
		require.False(t, req.SkipLLM, "pause over: the agent must run again")
	}
	// a session skipped during the pause is picked up again on the next cycle
	req, err = handler.BuildPrompt(skippedItem)
	require.NoError(t, err)
	require.False(t, req.SkipLLM, "a session skipped during the pause must be summarized once it ends")
	assert.Equal(t, 1, strings.Count(logs.String(), "summarization resumed: quota pause ended"))
}

// A logged-out claude CLI fails identically for every session, so the first
// failure must pause spawning for a fixed window and a failure after the window
// must pause again.
func TestAuthFailurePausesSummarizationForFixedWindow(t *testing.T) {
	var logs bytes.Buffer
	handler := NewSessionFinalizeHandlerForTest(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	clock := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	handler.now = func() time.Time { return clock }

	itemFor := func(name string) *WorkItem {
		ledgerPath := createTestSession(t, name, nil)
		sessionDir := filepath.Join(ledgerPath, "sessions", name)
		return &WorkItem{ID: name, Type: sessionFinalizeType, Payload: &SessionFinalizePayload{
			SessionDir: sessionDir, RawPath: filepath.Join(sessionDir, "raw.jsonl"),
			Missing: requiredArtifacts, LedgerPath: ledgerPath,
		}}
	}

	// attempt mimics the runner contract: BuildPrompt decides whether the agent
	// is spawned, ProcessResult records the failure when it was.
	spawns := 0
	attempt := func(name string) {
		item := itemFor(name)
		req, err := handler.BuildPrompt(item)
		require.NoError(t, err)
		if req.SkipLLM {
			require.NoError(t, handler.ProcessResult(item, &RunResult{}))
			return
		}
		spawns++
		require.NoError(t, handler.ProcessResult(item, &RunResult{ExitCode: 1, Output: "Not logged in · Please run /login"}))
	}

	attempt("2026-05-04T15-00-testuser-OxAuthA")
	require.Equal(t, 1, spawns)
	attempt("2026-05-04T15-00-testuser-OxAuthB")
	require.Equal(t, 1, spawns, "paused: the agent must not be spawned again")

	clock = clock.Add(14 * time.Minute)
	attempt("2026-05-04T15-00-testuser-OxAuthC")
	require.Equal(t, 1, spawns, "still inside the 15 minute window")

	clock = clock.Add(2 * time.Minute)
	attempt("2026-05-04T15-00-testuser-OxAuthD")
	require.Equal(t, 2, spawns, "window over: the next attempt re-probes")
	attempt("2026-05-04T15-00-testuser-OxAuthE")
	require.Equal(t, 2, spawns, "re-probe failed again: paused again")

	var pauseWarns, skipDebug, resumed int
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var rec struct {
			Level  string `json:"level"`
			Msg    string `json:"msg"`
			Reason string `json:"reason"`
			Until  string `json:"until"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		switch {
		case rec.Msg == "summarization paused: claude not logged in":
			pauseWarns++
			assert.Equal(t, "WARN", rec.Level)
			if pauseWarns == 1 {
				assert.Contains(t, rec.Until, "2026-10-08T12:15:00")
			}
		case rec.Msg == "summarization agent exited with error, discarding output":
			assert.Equal(t, failureReasonAuthRequired, rec.Reason)
		case strings.HasPrefix(rec.Msg, "summarization paused, skipping session"):
			skipDebug++
			assert.Equal(t, "DEBUG", rec.Level)
		case rec.Msg == "summarization resumed: auth pause ended":
			resumed++
			assert.Equal(t, "INFO", rec.Level)
		}
	}
	assert.Equal(t, 2, pauseWarns, "one WARN per pause start")
	assert.Equal(t, 3, skipDebug, "one DEBUG per skipped session")
	assert.Equal(t, 1, resumed, "the end of the first pause is logged once")
}

// A quota failure that outlasts an auth pause takes over its name, or the daemon
// tells people to log in for hours when the quota is what ran out.
func TestQuotaPauseReasonFollowsTheFailureThatSetsTheEnd(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	var p quotaPause
	assert.True(t, p.start(now.Add(authPauseDuration), now, failureReasonAuthRequired), "first pause is announced")
	assert.True(t, p.start(now.Add(5*time.Hour), now, failureReasonQuotaExhausted), "a new cause is announced")
	assert.False(t, p.start(now.Add(6*time.Hour), now, failureReasonQuotaExhausted), "the same cause is not")
	assert.False(t, p.start(now.Add(authPauseDuration), now, failureReasonAuthRequired), "a shorter pause changes nothing")

	reason, paused, _ := p.check(now.Add(time.Hour))
	assert.True(t, paused)
	assert.Equal(t, failureReasonQuotaExhausted, reason)
	reason, _, ended := p.check(now.Add(7 * time.Hour))
	assert.True(t, ended)
	assert.Equal(t, failureReasonQuotaExhausted, reason)
}

// Failure prevented: a logged-out claude prints plain text and exits non-zero,
// so the real runner returns an error and ProcessResult never runs. The daemon
// then retried every session while logged out.
func TestPlainTextAuthExitPausesThroughTheManager(t *testing.T) {
	dir := t.TempDir()
	spawnLog := filepath.Join(dir, "spawns")
	script := filepath.Join(dir, "claude")
	require.NoError(t, fakecli.WriteFile(script, []byte("#!/bin/sh\n"+
		"if [ \"$1\" = --help ]; then echo '"+strings.Join(claudeIsolationFlags, " ")+"'; exit 0; fi\n"+
		"echo run >> '"+spawnLog+"'\necho 'Not logged in · Please run /login'\nexit 1\n"), 0o755))
	runner := &ClaudeRunner{binaryPath: script, logger: slog.Default()}

	handler := NewSessionFinalizeHandlerForTest(slog.Default())
	m := NewManager(runner, slog.Default(), func() *config.AgentWorkerConfig { return enabledConfigWith(1, 1000) }, make(chan struct{}, 1), dir, "")
	m.RegisterHandler(handler)

	for _, name := range []string{"2026-05-04T15-00-testuser-OxPlainA", "2026-05-04T15-00-testuser-OxPlainB"} {
		ledgerPath := createTestSession(t, name, nil)
		sessionDir := filepath.Join(ledgerPath, "sessions", name)
		item := &WorkItem{ID: name, DedupKey: name, Type: sessionFinalizeType, Payload: &SessionFinalizePayload{
			SessionDir: sessionDir, RawPath: filepath.Join(sessionDir, "raw.jsonl"),
			Missing: requiredArtifacts, LedgerPath: ledgerPath,
		}}
		m.executeItem(context.Background(), item)
		assert.Zero(t, item.Attempts, "a global failure is not a strike against %s", name)
	}

	spawns, err := os.ReadFile(spawnLog)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(spawns), "run"), "the second session must not spawn claude")
	assert.Zero(t, m.Status().Stats.Failures)
}

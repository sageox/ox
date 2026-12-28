package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	oxruntime "github.com/sageox/ox/internal/runtime"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/sageox/ox/internal/status"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const coverageNativeID = "66666666-6666-4666-8666-666666666666"

// missedSession adds a session of yesterday that ox did not record.
func missedSession(t *testing.T, f *importFixture) string {
	t.Helper()
	return f.add(t, pastSession{agent: nativeimport.AgentClaude, id: coverageNativeID,
		start: time.Now().Add(-24 * time.Hour), prompt: "fix it", reply: "done"})
}

func scanCoverage(t *testing.T, f *importFixture, settle bool) []coverageSession {
	t.Helper()
	sessions, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), settle)
	require.NoError(t, err)
	return sessions
}

// Failure prevented: ox knowing a session was missed and `ox status`, the one
// place a coworker reads it, saying nothing. The note comes from this machine,
// so it shows when SageOx cannot be reached.
func TestStatusShowsTheSessionsOxDidNotRecord(t *testing.T) {
	f := newCoverageFixture(t)
	t.Chdir(f.projectRoot)
	t.Setenv("SAGEOX_TOKEN", "test-token") // the fixture's endpoint cannot be reached, so it goes nowhere
	oldJSON := statusJSONFlag
	t.Cleanup(func() { statusJSONFlag = oldJSON })
	run := func(asJSON bool) string {
		statusJSONFlag = asJSON
		var err error
		out := captureStdoutForPlanCLI(t, func() { err = statusCmd.RunE(statusCmd, nil) })
		if asJSON {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "endpoint unreachable")
		}
		return out
	}

	assert.NotContains(t, run(false), "not recorded", "nothing missed, nothing to say")

	missedSession(t, f)

	assert.Contains(t, run(false), "1 session from the last 7 days was not recorded")
	var payload struct {
		Unrecorded *status.UnrecordedSessionsJSON `json:"unrecorded_sessions"`
	}
	require.NoError(t, json.Unmarshal([]byte(run(true)), &payload))
	require.NotNil(t, payload.Unrecorded)
	assert.Equal(t, 1, payload.Unrecorded.Count)
}

// Failure prevented: another project's sessions counted as this one's, sending
// a coworker to fix a repository that has nothing wrong.
func TestScanSessionCoverageLeavesOutAnotherProjects(t *testing.T) {
	f := newCoverageFixture(t)
	other := t.TempDir()
	runGit(t, other, "init", "-q")
	day := time.Now().Add(-24 * time.Hour)
	missedSession(t, f)
	for _, theirs := range []pastSession{
		{agent: nativeimport.AgentClaude, id: "77777777-7777-4777-8777-777777777777"},
		{agent: nativeimport.AgentCodex, id: "88888888-8888-4888-8888-888888888888"},
	} {
		theirs.start, theirs.prompt, theirs.reply, theirs.cwd = day, "fix it", "done", other
		f.add(t, theirs)
	}

	got := scanCoverage(t, f, true)

	require.Len(t, got, 1)
	assert.Equal(t, coverageNativeID, got[0].native.NativeID)
}

// Failure prevented: a session uploaded afterwards reading as one ox recorded,
// which would hide every miss a coworker cleaned up with `ox session import`.
func TestCountSessionCoverageStillCountsAnImportedSessionAsMissed(t *testing.T) {
	f := newCoverageFixture(t)
	require.NoError(t, config.SaveProjectConfig(f.projectRoot, &config.ProjectConfig{RepoID: "repo_draft_test", TeamID: "team_test"}))
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: e2eClaudeA, start: time.Now().Add(-24 * time.Hour),
		prompt: loginPrompt, reply: "The callback handler drops the state cookie on Safari; SameSite=Lax fixes the loop."})
	r := f.run(t, importOptions{yes: true, jsonOut: true})
	require.NoError(t, r.err, r.out)
	require.Equal(t, "uploaded", r.session(t, e2eClaudeA).Outcome)

	got, err := countSessionCoverage(context.Background(), f.projectRoot, time.Now())

	require.NoError(t, err)
	assert.Equal(t, 1, got["unrecorded"])
	assert.Equal(t, 1, got["imported"])
	assert.Equal(t, 0, got["recorded"])
	assert.Equal(t, "team_test", got["team_id"])
	assert.Nil(t, unrecordedSessions(context.Background(), f.projectRoot, false), "uploaded since: nothing left to do")
}

// Failure prevented: the session a coworker is in right now reported as not
// recorded.
func TestScanSessionCoverageCountsTheRunningRecording(t *testing.T) {
	f := newCoverageFixture(t)
	missedSession(t, f)
	st := f.worktreeRecording(t, adapterNameFor(nativeimport.AgentClaude), coverageNativeID)
	st.EntryCount = 1 // a recording with no turns yet covers nothing
	require.NoError(t, session.SaveRecordingState(f.projectRoot, st))
	require.NoError(t, config.SaveLocalConfig(f.projectRoot, &config.LocalConfig{Ledger: &config.LedgerConfig{Path: f.ledgerPath}}))

	now := scanCoverage(t, f, false)

	require.Len(t, now, 1)
	assert.True(t, now[0].recorded)
	assert.Empty(t, scanCoverage(t, f, true), "the daily count waits until it has finished")
}

// Failure prevented: sessions a coworker aborted counted as ones ox missed,
// because the list of aborts could not be read.
func TestSessionCoverageSaysNothingWhenItCannotReadTheAborts(t *testing.T) {
	f := newCoverageFixture(t)
	missedSession(t, f)
	require.NoError(t, os.MkdirAll(abortedSessionsPath(f.ledgerPath), 0o755)) // a directory where the list belongs

	_, err := countSessionCoverage(context.Background(), f.projectRoot, time.Now())

	require.Error(t, err)
	assert.Nil(t, unrecordedSessions(context.Background(), f.projectRoot, false))
}

// Failure prevented: one tool's unreadable session store hiding every miss of
// the other.
func TestScanSessionCoverageKeepsClaudeWhenCodexCannotBeRead(t *testing.T) {
	f := newCoverageFixture(t)
	missedSession(t, f)
	notADir := filepath.Join(t.TempDir(), "codex")
	require.NoError(t, os.WriteFile(notADir, nil, 0o600))
	t.Setenv("CODEX_HOME", notADir)

	assert.Len(t, scanCoverage(t, f, true), 1)
}

// Failure prevented: a bug in a session reader taking `ox status` down, or
// hiding the miss it could not check.
func TestScanSessionCoverageListsASessionItsReaderCannotCheck(t *testing.T) {
	f := newCoverageFixture(t)
	missedSession(t, f)
	old := coverageReadNative
	coverageReadNative = func(context.Context, nativeimport.Session) ([]adapters.RawEntry, error) { panic("reader bug") }
	t.Cleanup(func() { coverageReadNative = old })

	got := scanCoverage(t, f, true)

	require.Len(t, got, 1)
	assert.False(t, got[0].short)
}

// Failure prevented: ox status starting an adapter for every long session, each
// of which it keeps whatever the adapter would say.
func TestScanSessionCoverageDoesNotReadALongSession(t *testing.T) {
	f := newCoverageFixture(t)
	path := missedSession(t, f)
	at := time.Now().Add(-23 * time.Hour).UTC().Format(time.RFC3339Nano)
	for range 30 {
		for _, role := range []string{"user", "assistant"} {
			appendTo(t, path, jsonLine(t, map[string]any{"type": role, "sessionId": coverageNativeID, "timestamp": at, "cwd": f.projectRoot,
				"message": map[string]any{"role": role, "content": []any{map[string]any{"type": "text", "text": "more"}}}}))
		}
	}
	var reads atomic.Int32
	old := coverageReadNative
	coverageReadNative = func(context.Context, nativeimport.Session) ([]adapters.RawEntry, error) {
		reads.Add(1)
		return nil, nil
	}
	t.Cleanup(func() { coverageReadNative = old })

	assert.Len(t, scanCoverage(t, f, true), 1)
	assert.Zero(t, reads.Load())
}

// Failure prevented: a counter started where there is nothing to count, or one
// per command because ox could not note that it had started one.
func TestStartSessionCoverageStartsNothingItShouldNot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in counter is a shell script")
	}
	tests := []struct {
		name  string
		setup func(t *testing.T, f *importFixture) (root string)
	}{
		{name: "not a SageOx repository", setup: func(t *testing.T, _ *importFixture) string { return t.TempDir() }},
		{name: "a machine that keeps nothing", setup: func(t *testing.T, f *importFixture) string {
			t.Setenv("OX_EPHEMERAL", "1")
			oxruntime.Reset()
			return f.projectRoot
		}},
		{name: "ox cannot name its own binary", setup: func(t *testing.T, f *importFixture) string {
			sessionCoverageExecutable = func() (string, error) { return "", errors.New("no binary") }
			return f.projectRoot
		}},
		{name: "ox cannot note that it started one", setup: func(t *testing.T, f *importFixture) string {
			dir := filepath.Dir(sessionCoverageStamp(f.projectRoot))
			require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o700))
			require.NoError(t, os.WriteFile(dir, nil, 0o600)) // a file where the folder belongs
			return f.projectRoot
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCoverageFixture(t)
			ran := filepath.Join(t.TempDir(), "ran")
			exe := filepath.Join(t.TempDir(), "counter")
			require.NoError(t, os.WriteFile(exe, []byte("#!/bin/sh\n: >'"+ran+"'\n"), 0o755))
			old := sessionCoverageExecutable
			sessionCoverageExecutable = func() (string, error) { return exe, nil }
			t.Cleanup(func() { sessionCoverageExecutable = old })
			root := tt.setup(t, f)

			startSessionCoverage(root)

			assert.Never(t, func() bool { _, err := os.Stat(ran); return err == nil }, 500*time.Millisecond, 20*time.Millisecond)
			_, err := os.Stat(sessionCoverageStamp(root))
			assert.Error(t, err, "nothing claimed: the next command tries again")
		})
	}
}

// Failure prevented: ox telling a coworker to install hooks that are there,
// because it could not read Codex's hooks file.
func TestCodexHooksStateSaysUnknownWhenItCannotRead(t *testing.T) {
	f := newCoverageFixture(t)
	useRealCodexAdapter(t, f)
	require.NoError(t, os.MkdirAll(filepath.Join(f.projectRoot, ".codex", "hooks.json"), 0o755))

	assert.Equal(t, "unknown", codexHooksState(f.projectRoot))
}

// Failure prevented: a PATH fix that names no folder when the ox running the
// command is not on PATH, which is when the fix is needed.
func TestOxDirForNoteNamesTheRunningBinaryWhenPathHasNone(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	exe, err := os.Executable()
	require.NoError(t, err)

	assert.Equal(t, usableOxDir(filepath.Dir(exe)), oxDirForNote())
}

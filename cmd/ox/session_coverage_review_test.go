package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/sageox/ox/internal/telemetry"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a PATH line that adds two folders, neither the one that
// holds ox. PATH entries are split at the colon.
func TestUsableOxDirRefusesWhatAPathLineCannotName(t *testing.T) {
	assert.Equal(t, "/opt/ox/bin", usableOxDir("/opt/ox/bin"))
	assert.Equal(t, "/opt/my ox/bin", usableOxDir("/opt/my ox/bin"), "a space is quoted by the line")
	for _, dir := range []string{"/opt/ox:stable/bin", "/opt/ox\"bin", "/opt/ox$HOME", "/opt/ox`x`", "/opt/ox\nbin", `/opt/ox\bin`} {
		assert.Equal(t, unnamedOxDir, usableOxDir(dir), dir)
	}
}

// Failure prevented: a session that is still running, with no ox recording,
// counted as recorded and left out of ox status until it stops.
func TestScanSessionCoverageNowKeepsAnActiveUnrecordedSession(t *testing.T) {
	for _, agent := range []nativeimport.Agent{nativeimport.AgentClaude, nativeimport.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			f := newCoverageFixture(t)
			id := "11111111-1111-4111-8111-111111111111"
			if agent == nativeimport.AgentCodex {
				id = "01a0ee54-4491-70e1-b771-3c5d2e8f9a10"
			}
			// Codex has a turn open: the state import calls in flight
			path := f.add(t, pastSession{agent: agent, id: id, start: time.Now().Add(-time.Minute), prompt: "fix it", reply: "done", inFlight: agent == nativeimport.AgentCodex})
			require.NoError(t, os.Chtimes(path, time.Now(), time.Now()))

			got, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)

			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.False(t, got[0].recorded, "no ox recording is running")
		})
	}
}

// Failure prevented: a repository whose config was never committed losing its
// earlier missed sessions when a later write to that file moves its time.
func TestScanSessionCoverageKeepsTheStartAfterAConfigWrite(t *testing.T) {
	f := newUncommittedCoverageFixture(t)
	config := filepath.Join(f.projectRoot, ".sageox", "config.json")
	require.NoError(t, os.WriteFile(config, []byte(`{"repo_id":"repo_draft_test"}`), 0o600))
	initialized := time.Now().Add(-72 * time.Hour)
	require.NoError(t, os.Chtimes(config, initialized, initialized))
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: "11111111-1111-4111-8111-111111111111",
		start: time.Now().Add(-24 * time.Hour), prompt: "fix it", reply: "done"})

	first, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)
	require.NoError(t, err)
	require.Len(t, first, 1, "precondition: after init, so it counts")

	require.NoError(t, os.WriteFile(config, []byte(`{"repo_id":"repo_draft_test","update_frequency_hours":24}`), 0o600))
	second, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)

	require.NoError(t, err)
	assert.Len(t, second, 1, "a later write is not when the repository was set up")
}

// Failure prevented: a session deleted from the Ledger and forgotten because
// pushing the removal failed.
func TestDeleteIsRememberedWhenThePushFails(t *testing.T) {
	f := newCoverageFixture(t)
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: droppedNative, start: time.Now().Add(-time.Hour), prompt: longPrompt, reply: "done"})
	name := "2026-12-18T00-00-user-OxAbCd"
	dir := filepath.Join(f.ledgerPath, "sessions", name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "meta.json"), []byte(jsonLine(t, map[string]any{
		"version": "1.0", "session_name": name, "agent_type": "claude-code", "native_sessions": []any{map[string]any{"id": droppedNative}}})), 0o600))
	runGit(t, f.ledgerPath, "add", "--sparse", "--", "sessions/"+name)
	runGit(t, f.ledgerPath, "commit", "-qm", "session: "+name)
	runGit(t, f.ledgerPath, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	t.Chdir(f.projectRoot)

	cmd := &cobra.Command{}
	cmd.Flags().Bool("force", true, "")
	_ = runAgentSessionDelete(&agentinstance.Instance{AgentID: "OxAbCd"}, cmd, []string{name})

	assert.NoDirExists(t, dir, "precondition: the removal was committed")
	record, err := loadAbortRecords(f.ledgerPath, getRepoIDOrDefault(f.projectRoot))
	require.NoError(t, err)
	assert.True(t, record.Sessions[droppedNative].Deleted)
}

// Failure prevented: ox status waiting out a large store of recent sessions
// well past the time limit it gives itself.
func TestScanSessionCoverageStopsAtItsDeadline(t *testing.T) {
	f := newCoverageFixture(t)
	for _, id := range []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"} {
		f.add(t, pastSession{agent: nativeimport.AgentClaude, id: id, start: time.Now().Add(-time.Hour), prompt: longPrompt, reply: "done"})
	}
	ctx, expired := context.WithCancel(context.Background())
	expired()

	_, _, err := scanSessionCoverage(ctx, f.projectRoot, time.Now(), false)

	assert.ErrorIs(t, err, context.Canceled, "the scan must notice, not read every file first")
	assert.Nil(t, unrecordedSessions(ctx, f.projectRoot, false), "and ox status then says nothing")
}

// Failure prevented: a later recorded session hiding the install step while the
// hooks it reports are still missing.
func TestUnrecordedNoteKeepsHookGuidanceWhileTheHooksAreStillMissing(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 12, 1, h, 0, 0, 0, time.UTC) }
	for _, cause := range []string{"hooks_not_installed", "hooks_untrusted", "hooks_blocked"} {
		t.Run(cause, func(t *testing.T) {
			note := unrecordedNote([]coverageSession{
				{agent: nativeimport.AgentCodex, cause: cause, started: at(1)},
				{agent: nativeimport.AgentCodex, recorded: true, started: at(2)},
			}, "/opt/ox/bin", "zsh")

			require.NotNil(t, note)
			g := note.Groups[0]
			assert.NotContains(t, g.Reason, "Later sessions were recorded")
			assert.NotEmpty(t, g.Fix+g.After, "the guidance stays")
		})
	}
}

// Failure prevented: a scan that ran out of time inside the short-session
// checks returning success, with those sessions never checked. Short ox_ran
// sessions then stayed in the count, and ox status could offer to upload them.
func TestScanSessionCoverageStopsWhenTheDeadlinePassesInsideAShortCheck(t *testing.T) {
	f := newCoverageFixture(t)
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: droppedNative, start: time.Now().Add(-time.Hour), prompt: "say done", reply: "done"})
	ctx, expire := context.WithCancel(context.Background())
	old := coverageReadNative
	coverageReadNative = func(ctx context.Context, _ nativeimport.Session) ([]adapters.RawEntry, error) {
		expire() // the deadline passes while a short check is reading
		return nil, ctx.Err()
	}
	t.Cleanup(func() { coverageReadNative = old })

	_, _, err := scanSessionCoverage(ctx, f.projectRoot, time.Now(), false)

	assert.ErrorIs(t, err, context.Canceled)
}

// Failure prevented: counts sent after the coworker turned telemetry off, while
// the count, which takes up to a minute, was still running.
func TestRunSessionCoverageSendsNothingAfterAnOptOutDuringTheCount(t *testing.T) {
	for _, optOut := range []bool{false, true} {
		t.Run(fmt.Sprintf("opted out mid-count=%t", optOut), func(t *testing.T) {
			f := newCoverageFixture(t)
			t.Setenv("DO_NOT_TRACK", "")
			t.Setenv("SAGEOX_TELEMETRY", "")
			f.add(t, pastSession{agent: nativeimport.AgentClaude, id: droppedNative,
				start: time.Now().Add(-24 * time.Hour), prompt: "say done", reply: "done"})
			counted := false
			oldRead := coverageReadNative
			coverageReadNative = func(ctx context.Context, s nativeimport.Session) ([]adapters.RawEntry, error) {
				counted = true
				if optOut { // as ox config set telemetry off does
					off := &config.UserConfig{}
					off.SetTelemetryEnabled(false)
					require.NoError(t, config.SaveUserConfig(off))
				}
				return f.readNative(ctx, s)
			}
			t.Cleanup(func() { coverageReadNative = oldRead })
			sent := 0
			oldSend := capturePostHogUsage
			capturePostHogUsage = func(event string, _ map[string]any, _ telemetry.CaptureOpts) {
				if event == sessionCoverageEvent {
					sent++
				}
			}
			t.Cleanup(func() { capturePostHogUsage = oldSend })
			t.Chdir(f.projectRoot)

			runSessionCoverage()

			require.True(t, counted, "precondition: the count ran")
			if optOut {
				assert.Zero(t, sent)
			} else {
				assert.Equal(t, 1, sent)
			}
		})
	}
}

// Failure prevented: a repository set up with config.yaml alone counting
// sessions from before it was set up.
func TestScanSessionCoverageStartsAtSetupForAYAMLOnlyProject(t *testing.T) {
	for _, committed := range []bool{true, false} {
		t.Run(fmt.Sprintf("committed=%t", committed), func(t *testing.T) {
			f := newUncommittedCoverageFixture(t)
			require.NoError(t, os.Remove(filepath.Join(f.projectRoot, ".sageox", "config.json")))
			yaml := filepath.Join(f.projectRoot, ".sageox", "config.yaml")
			require.NoError(t, os.WriteFile(yaml, []byte("repo_id: repo_draft_test\n"), 0o600))
			setUp := time.Now().Add(-24 * time.Hour)
			if committed { // the history says when; the file was rewritten since
				runGit(t, f.projectRoot, "add", "-f", ".sageox/config.yaml")
				commit := exec.Command("git", "-C", f.projectRoot, "-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-qm", "init")
				commit.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+setUp.Format(time.RFC3339)) // safe: runs git, not ox
				out, err := commit.CombinedOutput()
				require.NoError(t, err, string(out))
			} else {
				require.NoError(t, os.Chtimes(yaml, setUp, setUp))
			}
			const after = "22222222-2222-4222-8222-222222222222"
			f.add(t, pastSession{agent: nativeimport.AgentClaude, id: droppedNative, start: time.Now().Add(-48 * time.Hour), prompt: longPrompt, reply: "done"})
			f.add(t, pastSession{agent: nativeimport.AgentClaude, id: after, start: time.Now().Add(-time.Hour), prompt: longPrompt, reply: "done"})

			got, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)

			require.NoError(t, err)
			require.Len(t, got, 1, "only the session after setup")
			assert.Equal(t, after, got[0].native.NativeID)
		})
	}
}

// Failure prevented: ox status telling a coworker to run ox session import
// where it refuses: a read-only Ledger, or none on this machine. The missed
// session is still reported.
func TestUnrecordedSessionsOffersNoUploadWhereImportRefuses(t *testing.T) {
	tests := []struct {
		name     string
		readOnly bool
		noLedger bool
		want     string
	}{
		{name: "may upload", want: unrecordedUpload},
		{name: "viewer access", readOnly: true},
		{name: "no Ledger on this machine", noLedger: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCoverageFixture(t)
			readFromFixture(t, f)
			f.add(t, pastSession{agent: nativeimport.AgentClaude, id: droppedNative, start: time.Now().Add(-time.Hour), prompt: longPrompt, reply: "done"})
			if tt.noLedger {
				require.NoError(t, os.RemoveAll(filepath.Join(f.ledgerPath, ".git")))
			}

			note := unrecordedSessions(context.Background(), f.projectRoot, tt.readOnly)

			require.NotNil(t, note)
			assert.Equal(t, 1, note.Count)
			assert.Equal(t, tt.want, note.UploadCommand)
		})
	}
}

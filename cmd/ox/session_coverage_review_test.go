package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/nativeimport"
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

// Failure prevented: a session removed from the Ledger whose drop was never
// recorded because pushing the removal failed.
func TestDeleteRecordsTheDropWhenThePushFails(t *testing.T) {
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
	assert.Contains(t, session.DroppedSessions(f.ledgerPath), droppedNative)
}

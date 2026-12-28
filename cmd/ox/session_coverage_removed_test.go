package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a coworker removes a recording, and ox status then says
// its session was never recorded and offers to upload what they just removed.
// Every command that removes a recording is its own path to that.
func TestRemovedRecordingIsNotReportedAsUnrecorded(t *testing.T) {
	const name = "2099-01-01T00-00-user-OxAbCd"
	header := func(t *testing.T) string {
		return jsonLine(t, map[string]any{"type": "header", "metadata": map[string]any{
			"agent_type": "claude-code", "native_sessions": []any{map[string]any{"id": droppedNative}}}}) + "\n"
	}
	// localRecording is one not yet uploaded, in the store the commands read
	localRecording := func(t *testing.T, _ *importFixture) *session.Store {
		store, _, err := newSessionStore()
		require.NoError(t, err)
		dir := store.GetSessionPath(name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "raw.jsonl"), []byte(header(t)), 0o600))
		return store
	}
	ledgerRecording := func(t *testing.T, f *importFixture) *session.Store {
		dir := filepath.Join(f.ledgerPath, "sessions", name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "meta.json"), []byte(jsonLine(t, map[string]any{
			"version": "1.0", "session_name": name, "agent_type": "claude-code",
			"native_sessions": []any{map[string]any{"id": droppedNative}}})), 0o600))
		runGit(t, f.ledgerPath, "add", "--sparse", "--", "sessions/"+name)
		runGit(t, f.ledgerPath, "commit", "-qm", "session: "+name)
		runGit(t, f.ledgerPath, "push", "-q", "origin", "HEAD")
		store, _, err := newSessionStore()
		require.NoError(t, err)
		return store
	}

	tests := []struct {
		name   string
		record func(t *testing.T, f *importFixture) *session.Store
		remove func(t *testing.T, store *session.Store) error
	}{
		{name: "session remove --all", record: localRecording,
			remove: func(_ *testing.T, store *session.Store) error { return removeAllSessions(store, true) }},
		{name: "session remove of a local recording", record: localRecording,
			remove: func(_ *testing.T, store *session.Store) error { return removeSessionByPattern(store, name, true) }},
		{name: "session remove of a Ledger recording", record: ledgerRecording,
			remove: func(_ *testing.T, store *session.Store) error { return removeSessionByPattern(store, name, true) }},
		{name: "session prune", record: localRecording,
			remove: func(_ *testing.T, _ *session.Store) error {
				cmd := &cobra.Command{}
				cmd.Flags().Bool("all", true, "")
				cmd.Flags().Bool("dry-run", false, "")
				cmd.Flags().Bool("force", true, "")
				return runSessionPrune(cmd, nil)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCoverageFixture(t)
			readFromFixture(t, f)
			f.add(t, pastSession{agent: nativeimport.AgentClaude, id: droppedNative, start: time.Now().Add(-time.Hour), prompt: longPrompt, reply: "done"})
			t.Chdir(f.projectRoot)
			store := tt.record(t, f)
			before, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)
			require.NoError(t, err)
			require.Len(t, before, 1)
			require.True(t, before[0].recorded, "precondition: ox has the recording")

			require.NoError(t, tt.remove(t, store))

			after, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)
			require.NoError(t, err)
			assert.Empty(t, after, "removed on purpose, so not a miss")
			assert.Nil(t, unrecordedSessions(context.Background(), f.projectRoot, false))
		})
	}
}

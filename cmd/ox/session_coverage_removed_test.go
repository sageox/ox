package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a coworker removes a recording, and ox status then says
// its session was never recorded and offers to upload what they just removed.
// Every command that removes a recording is its own path to that. The coworker's
// delete holds for good; prune only until the list forgets or the conversation
// continues.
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

	both := func(t *testing.T, f *importFixture) *session.Store {
		ledgerRecording(t, f)
		return localRecording(t, f)
	}
	deleteByAICoworker := func(t *testing.T, _ *session.Store) error {
		old := cfg
		cfg = &config.Config{}
		t.Cleanup(func() { cfg = old })
		cmd := &cobra.Command{}
		cmd.Flags().Bool("force", true, "")
		return runAgentSessionDelete(&agentinstance.Instance{AgentID: "OxAbCd"}, cmd, []string{name})
	}

	tests := []struct {
		name     string
		noLedger bool // no clone when the recording is removed
		forGood  bool // still held after a month, and after the conversation continues
		byName   bool // --session alone uploads it
		record   func(t *testing.T, f *importFixture) *session.Store
		remove   func(t *testing.T, store *session.Store) error
	}{
		{name: "session remove with no Ledger clone", noLedger: true, forGood: true, byName: true, record: localRecording,
			remove: func(_ *testing.T, store *session.Store) error { return removeAllSessions(store, true) }},
		{name: "session remove --all", forGood: true, byName: true, record: localRecording,
			remove: func(_ *testing.T, store *session.Store) error { return removeAllSessions(store, true) }},
		{name: "session remove of a local recording", forGood: true, byName: true, record: localRecording,
			remove: func(_ *testing.T, store *session.Store) error { return removeSessionByPattern(store, name, true) }},
		// a removal from the Ledger is refused as an abort is: --include-aborted
		{name: "session remove of a Ledger recording", forGood: true, record: ledgerRecording,
			remove: func(_ *testing.T, store *session.Store) error { return removeSessionByPattern(store, name, true) }},
		{name: "session remove of a recording both local and in the Ledger", forGood: true, record: both,
			remove: func(_ *testing.T, store *session.Store) error { return removeSessionByPattern(store, name, true) }},
		{name: "session delete of a local recording", forGood: true, byName: true, record: localRecording, remove: deleteByAICoworker},
		{name: "session delete of a Ledger recording", forGood: true, byName: true, record: ledgerRecording, remove: deleteByAICoworker},
		{name: "session prune", byName: true, record: localRecording,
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

			parked := f.ledgerPath + ".parked"
			if tt.noLedger {
				require.NoError(t, os.Rename(f.ledgerPath, parked))
			}
			require.NoError(t, tt.remove(t, store))
			if tt.noLedger {
				after, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)
				require.NoError(t, err)
				assert.Empty(t, after, "with no clone yet")
				require.NoError(t, os.Rename(parked, f.ledgerPath))
			}

			after, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)
			require.NoError(t, err)
			assert.Empty(t, after, "removed on purpose, so not a miss")
			assert.Nil(t, unrecordedSessions(context.Background(), f.projectRoot, false))
			preview := f.run(t, importOptions{jsonOut: true})
			require.NoError(t, preview.err)
			assert.False(t, preview.session(t, droppedNative).Selected, "nor selected for upload")

			for _, age := range []time.Duration{2 * time.Hour, 40 * 24 * time.Hour} {
				// 2h: the conversation has continued since. 40 days: past the
				// list's 30.
				ageRemovals(t, f, age)
				after, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)
				require.NoError(t, err)
				preview := f.run(t, importOptions{jsonOut: true})
				require.NoError(t, preview.err)
				if tt.forGood {
					assert.Empty(t, after, "held for good, %s on", age)
					assert.False(t, preview.session(t, droppedNative).Selected, "%s on", age)
				} else {
					assert.Len(t, after, 1, "counted again, %s on", age)
					assert.True(t, preview.session(t, droppedNative).Selected, "%s on", age)
				}
			}
			named := f.run(t, importOptions{jsonOut: true, sessions: []string{droppedNative}})
			require.NoError(t, named.err)
			assert.Equal(t, tt.byName, named.session(t, droppedNative).Selected, "naming it")
		})
	}
}

// Failure prevented: ox status suggests ox session import for one missed
// session, and import selects the one the coworker removed as well.
func TestImportLeavesARemovedRecordingUnselected(t *testing.T) {
	const missed = "0b0f3a52-6a1e-4a43-9a0e-2f1d7a9c4b10"
	f := newCoverageFixture(t)
	for _, id := range []string{droppedNative, missed} {
		f.add(t, pastSession{agent: nativeimport.AgentClaude, id: id, start: time.Now().Add(-time.Hour), prompt: longPrompt, reply: "done"})
	}
	require.NoError(t, session.RecordDroppedSessions(f.ledgerPath, []lfs.NativeSession{{ID: droppedNative}}))

	preview := f.run(t, importOptions{jsonOut: true})
	require.NoError(t, preview.err)
	assert.False(t, preview.session(t, droppedNative).Selected)
	assert.True(t, preview.session(t, missed).Selected)
	agent := f.run(t, importOptions{jsonOut: true, agentCtx: true})
	require.NoError(t, agent.err)
	assert.Contains(t, agent.out, "name it with --session only when the coworker asks")

	text := f.run(t, importOptions{})
	require.NoError(t, text.err)
	assert.Contains(t, text.out, "recording removed (1)", "and says why it is left out")

	named := f.run(t, importOptions{jsonOut: true, sessions: []string{droppedNative}})
	require.NoError(t, named.err)
	assert.True(t, named.session(t, droppedNative).Selected, "naming it still uploads it")
	namedText := f.run(t, importOptions{sessions: []string{droppedNative}})
	assert.Contains(t, namedText.out, "(its recording was removed)")
}

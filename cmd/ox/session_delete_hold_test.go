package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ageRemovals rewrites every removal this machine remembers to have happened
// age ago, so a test can stand past an expiry, or before later activity.
func ageRemovals(t *testing.T, f *importFixture, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age).UTC()
	repoID := getRepoIDOrDefault(f.projectRoot)
	for _, path := range abortRecordPaths(f.ledgerPath, repoID) {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		require.NoError(t, updateAbortRecord(path, func(record *abortedSessions) {
			for _, m := range []map[string]abortedSession{record.Sessions, record.Recordings, record.Names} {
				for id, entry := range m {
					entry.AbortedAt = at
					m[id] = entry
				}
			}
		}))
	}
	for _, dir := range removedListDirs(f.ledgerPath, repoID) {
		path := filepath.Join(dir, ".sageox", "cache", "dropped-sessions.json")
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var list struct {
			Sessions map[string]time.Time `json:"sessions"`
		}
		require.NoError(t, json.Unmarshal(data, &list))
		for id := range list.Sessions {
			list.Sessions[id] = at
		}
		data, err = json.Marshal(list)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o600))
	}
}

// Failure prevented: a leftover local delete weakening an abort or a removal
// from the Ledger, so naming the session alone uploads it; or a failed
// operation taking another one's discard with it.
func TestStrongestDiscardWinsInAnyOrder(t *testing.T) {
	at := time.Now().UTC()
	abort := abortedSession{Recording: "abort", AbortedAt: at}
	removal := abortedSession{Recording: "removal", AbortedAt: at, Removed: true}
	deleted := abortedSession{Recording: "delete", AbortedAt: at, Removed: true, Deleted: true}
	orders := [][]abortedSession{
		{abort, removal, deleted}, {abort, deleted, removal}, {removal, abort, deleted},
		{removal, deleted, abort}, {deleted, abort, removal}, {deleted, removal, abort},
	}
	for _, order := range orders {
		t.Run(order[0].Recording+" "+order[1].Recording+" "+order[2].Recording, func(t *testing.T) {
			record := map[string]abortedSession{}
			var changes []abortRecordChange
			for _, entry := range order {
				putDiscard(record, "n", entry, &changes)
			}
			assert.Equal(t, "abort", record["n"].Recording)
			undo := func(entry abortedSession) {
				undoDiscard(record, []abortRecordChange{{id: "n", wrote: entry}})
			}
			undo(removal)
			assert.Equal(t, "abort", record["n"].Recording)
			undo(abort)
			assert.Equal(t, "delete", record["n"].Recording, "the delete outlives both")
			undo(deleted)
			assert.Empty(t, record)
		})
	}
}

// Failure prevented: a session aborted under its recording's link, later
// deleted under its native ID, offered for upload again.
func TestImportTakesTheStrongestMatchingDiscard(t *testing.T) {
	const sesID = "ses_00000000-0000-7000-8000-000000000001"
	idx := &importIndex{aborted: newAbortedSessions()}
	idx.aborted.Sessions["n"] = abortedSession{Recording: "delete", Removed: true, Deleted: true}
	idx.aborted.Recordings[sesID] = abortedSession{Recording: "abort"}

	got, ok := idx.abortedMatch(nativeimport.Session{NativeID: "n",
		Markers: []nativeimport.Marker{{URL: "https://sageox.ai/c/" + sesID}}})

	require.True(t, ok)
	assert.Equal(t, "abort", got.Recording)
}

// Failure prevented: a delete forgotten because the Ledger's record was
// unreadable, or a failure to remember going unreported.
func TestDeletedSessionsGoToTheRecordThatCanTakeThem(t *testing.T) {
	recording := filepath.Join(t.TempDir(), "2099-01-01T00-00-user-OxAbCd")
	require.NoError(t, os.MkdirAll(recording, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(recording, "raw.jsonl"), []byte(jsonLine(t, map[string]any{"type": "header", "metadata": map[string]any{
		"agent_type": "claude-code", "native_sessions": []any{map[string]any{"id": droppedNative}}}})+"\n"), 0o600))
	broken := filepath.Join(t.TempDir(), "aborted.json")
	require.NoError(t, os.MkdirAll(broken, 0o755))
	beside := filepath.Join(t.TempDir(), "aborted.json")

	require.NoError(t, recordDeletedSessions([]string{broken, beside}, []string{recording}, time.Now()))

	record, err := loadAbortRecordFile(beside)
	require.NoError(t, err)
	assert.True(t, record.Sessions[droppedNative].Deleted)
	assert.Error(t, recordDeletedSessions([]string{broken}, []string{recording}, time.Now()))
}

// Failure prevented: "select all ready" sweeping up a recording the coworker
// removed, or a removed one that cannot be picked at all.
func TestImportPickersLeaveARemovedRecordingToBePickedByHand(t *testing.T) {
	cands := []*importCandidate{
		{Session: nativeimport.Session{NativeID: "removed", Agent: nativeimport.AgentClaude, StartedAt: time.Now()}, State: stateReady, Removed: true},
		{Session: nativeimport.Session{NativeID: "missed", Agent: nativeimport.AgentClaude, StartedAt: time.Now()}, State: stateReady},
	}

	m := newImportReviewModel(context.Background(), importDestination{}, cands, nil)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	importTUIKey(m, 'a')
	assert.Equal(t, []string{"missed"}, m.selectedIDs())
	assert.Contains(t, m.listView(), "recording removed")
	assert.Contains(t, m.detailView(), "space includes it")
	importTUIKey(m, tea.KeySpace)
	assert.Equal(t, []string{"removed", "missed"}, m.selectedIDs())
	importTUIKey(m, 'a')
	assert.Equal(t, []string{"removed", "missed"}, m.selectedIDs(), "select all keeps one picked by hand")
	importTUIKey(m, 'x')
	assert.Empty(t, m.selectedIDs())

	b, err := newImportBrowser("127.0.0.1:4242", "secret", importDestination{}, cands,
		func(context.Context, string) (*importContentPreview, error) { return nil, io.EOF })
	require.NoError(t, err)
	assert.True(t, b.list.Sessions[0].Removed)
	assert.Contains(t, b.list.Sessions[0].Reason, "removed")
	assert.True(t, b.allowed["removed"], "and can still be ticked")
	assert.False(t, b.list.Sessions[1].Removed)
}

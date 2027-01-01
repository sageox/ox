package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Rule: A session the coworker discarded with an older ox, or removed from the Ledger, is not offered again

// appendClaudeRecords adds records to a Claude transcript the fixture wrote,
// and keeps it quiet for two hours.
func appendClaudeRecords(t *testing.T, path string, records ...map[string]any) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	for _, rec := range records {
		rec["sessionId"] = e2eClaudeA
		_, err = f.WriteString(jsonLine(t, rec) + "\n")
		require.NoError(t, err)
	}
	require.NoError(t, f.Close())
	quiet := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(path, quiet, quiet))
}

// assertDiscardedHeld checks that the preview lists the discarded session as
// aborted with the given reason, that naming it or --yes uploads nothing, and
// that the control still uploads.
func assertDiscardedHeld(t *testing.T, f *importFixture, discarded, control, reason string) {
	t.Helper()
	preview := f.run(t, importOptions{dryRun: true, jsonOut: true, agentCtx: true})
	require.NoError(t, preview.err, preview.out)
	held := preview.session(t, discarded)
	assert.Equal(t, "aborted", held.State, "a discarded session must not be offered as ready")
	assert.False(t, held.Selected)
	assert.Regexp(t, reason, held.Reason)
	assert.NotContains(t, preview.report.NextCommand, discarded)

	remoteHead := runGit(t, f.barePath, "rev-parse", "HEAD")
	calls, objects := f.summarizer.calls(), f.store.count()
	named := f.run(t, importOptions{yes: true, jsonOut: true, agentCtx: true, sessions: []string{discarded}})
	require.NoError(t, named.err, named.out)
	assert.Equal(t, "aborted", named.session(t, discarded).State)
	assert.Equal(t, calls, f.summarizer.calls(), "nothing may be summarized")
	assert.Equal(t, objects, f.store.count(), "nothing may be uploaded to LFS")
	assert.Equal(t, remoteHead, runGit(t, f.barePath, "rev-parse", "HEAD"), "nothing may be pushed")
	assert.Equal(t, remoteHead, runGit(t, f.ledgerPath, "rev-parse", "HEAD"), "nothing may be committed")

	all := f.run(t, importOptions{yes: true, jsonOut: true, agentCtx: true})
	require.NoError(t, all.err, all.out)
	assert.Empty(t, all.session(t, discarded).Outcome)
	if control != "" {
		assert.Equal(t, "uploaded", all.session(t, control).Outcome)
	}
	assert.NotContains(t, remoteSessionDirs(t, f.barePath), held.SessionName)
}

func requireNoAbortRecord(t *testing.T, f *importFixture) {
	t.Helper()
	record, err := loadAbortRecords(f.ledgerPath, e2eRepoID)
	require.NoError(t, err)
	require.Empty(t, record.Sessions, "precondition: the ox that discarded it kept no record")
	require.Empty(t, record.Recordings, "precondition: the ox that discarded it kept no record")
}

// Devon aborted a recording with an ox released before abort kept a record
// for the import. The transcript still holds ox's own abort result for its
// recording, and the import honors it.
//
// Failure prevented: sageox/ox#2260, the import lists the session as ready
// and --yes uploads the conversation Devon discarded.
func TestImportE2E_TranscriptAbortResultIsHonored(t *testing.T) {
	f, nativePath := newAbortFixture(t)
	cfg = &config.Config{}
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: e2eClaudeA, start: abortStart, prompt: abortedPrompt,
		reply: "Here is a first outline of the memo.",
		hook:  `<session-context agent_id="OxOldA" recording="true" url="https://sageox.ai/c/ses_01a0e93a-ee60-75c8-9514-c1f09debf2ed">`})
	output, err := json.MarshalIndent(sessionAbortOutput{Success: true, Type: "session_abort", AgentID: "OxOldA",
		SessionName: "2026-10-19T09-00-devon-OxOldA", Message: "session aborted and discarded"}, "", "  ")
	require.NoError(t, err)
	stamp := abortStart.Add(2 * time.Minute).Format(time.RFC3339)
	appendClaudeRecords(t, nativePath,
		map[string]any{"type": "assistant", "timestamp": stamp, "cwd": f.projectRoot, "message": map[string]any{"role": "assistant",
			"content": []any{map[string]any{"type": "tool_use", "id": "toolu_abort", "name": "Bash", "input": map[string]any{"command": "ox agent OxOldA session abort"}}}}},
		map[string]any{"type": "user", "timestamp": stamp, "cwd": f.projectRoot, "message": map[string]any{"role": "user",
			"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_abort", "content": string(output)}}}},
	)
	requireNoAbortRecord(t, f)

	assertDiscardedHeld(t, f, e2eClaudeA, e2eCodexA, `^you aborted its recording on 2026-10-19$`)
	assert.Zero(t, f.store.holding(abortedPrompt), "the discarded conversation must never reach the LFS store")
}

// Devon aborted a recording whose draft placeholder was published, with an
// ox that removed the placeholder but kept no record. The Ledger's history
// keeps the discard commit, and the import honors it.
func TestImportE2E_LedgerDraftDiscardIsHonored(t *testing.T) {
	f, _ := newAbortFixture(t)
	cfg = &config.Config{}
	name := "2026-10-19T09-00-devon-OxDraft"
	f.publish(t, name, config.DraftPublishTurn)
	f.draftLedgerFixture.push(t)
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: e2eClaudeA, start: abortStart, prompt: abortedPrompt,
		reply: "Here is a first outline of the memo.",
		hook:  `<session-context agent_id="OxDrft" recording="true" url="https://sageox.ai/c/` + draftTestSessionID + `">`})

	before := f.run(t, importOptions{dryRun: true, jsonOut: true})
	require.NoError(t, before.err, before.out)
	require.Equal(t, string(stateRecordedLive), before.session(t, e2eClaudeA).State, "precondition: the draft holds it")

	// What the older ox's abort did: remove the placeholder, record nothing.
	res, err := deleteDraftFromLedger(f.ledgerPath, name)
	require.NoError(t, err)
	require.True(t, res.Deleted)
	require.Contains(t, runGit(t, f.ledgerPath, "log", "-1", "--format=%s"), "session-draft: discard "+name)
	requireNoAbortRecord(t, f)

	assertDiscardedHeld(t, f, e2eClaudeA, e2eCodexA, `^you aborted its recording on \d{4}-\d{2}-\d{2}$`)
}

// Devon imported a session, then removed it with `ox session remove`. The
// next import does not offer it again.
//
// Failure prevented: the removal leaves nothing behind, so the session reads
// as never imported and --yes uploads it again.
func TestImportE2E_RemovedSessionIsNotOfferedAgain(t *testing.T) {
	f, _ := newAbortFixture(t)
	cfg = &config.Config{}
	first := f.run(t, importOptions{yes: true, jsonOut: true, agentCtx: true, sessions: []string{e2eClaudeA}})
	require.NoError(t, first.err, first.out)
	uploaded := first.session(t, e2eClaudeA)
	require.Equal(t, "uploaded", uploaded.Outcome)
	require.Contains(t, remoteSessionDirs(t, f.barePath), uploaded.SessionName)

	removed, err := batchDeleteSessionsFromLedger(f.ledgerPath, []string{uploaded.SessionName})
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	require.NotContains(t, remoteSessionDirs(t, f.barePath), uploaded.SessionName, "precondition: the removal reached the remote")

	assertDiscardedHeld(t, f, e2eClaudeA, e2eCodexA, `^you removed it from the Ledger on \d{4}-\d{2}-\d{2}$`)

	// An explicit --include-aborted still uploads it again.
	again := f.run(t, importOptions{yes: true, jsonOut: true, agentCtx: true, includeAborted: true, sessions: []string{e2eClaudeA}})
	require.NoError(t, again.err, again.out)
	assert.Equal(t, "uploaded", again.session(t, e2eClaudeA).Outcome)
	assert.Contains(t, remoteSessionDirs(t, f.barePath), uploaded.SessionName)

	t.Run("prime still records the conversation when it resumes", func(t *testing.T) {
		a, ok, err := abortedNativeSession(f.projectRoot, e2eClaudeA)
		require.NoError(t, err)
		assert.False(t, ok, "a removal holds the import only, not prime: %+v", a)
	})
}

// Devon's `ox session remove` fails at the commit: the session stays in the
// Ledger, so the import must not hold it as removed.
//
// Failure prevented: a removal that never happened leaves a removal entry
// behind, and the import lists the session as removed while the Ledger still
// holds it. The entry is taken back before the repo lock is released, so a
// removal that takes the lock next cannot see, skip and then lose it.
func TestImportE2E_FailedRemovalLeavesNoRemovalEntry(t *testing.T) {
	f, _ := newAbortFixture(t)
	cfg = &config.Config{}
	first := f.run(t, importOptions{yes: true, jsonOut: true, agentCtx: true, sessions: []string{e2eClaudeA}})
	require.NoError(t, first.err, first.out)
	uploaded := first.session(t, e2eClaudeA)
	require.Equal(t, "uploaded", uploaded.Outcome)

	hook := filepath.Join(f.ledgerPath, ".git", "hooks", "reference-transaction")
	require.NoError(t, os.MkdirAll(filepath.Dir(hook), 0o755))
	require.NoError(t, fakecli.WriteFile(hook, []byte("#!/bin/sh\n[ \"$1\" = prepared ] && exit 1\nexit 0\n"), 0o755))

	removed, err := batchDeleteSessionsFromLedger(f.ledgerPath, []string{uploaded.SessionName})
	require.Error(t, err)
	require.Zero(t, removed)
	require.DirExists(t, filepath.Join(f.ledgerPath, "sessions", uploaded.SessionName), "the failed removal restored the session")
	requireNoAbortRecord(t, f)
}

// Kai removed a session from the Ledger, resumed the conversation, then
// aborted the new recording. The abort outranks the removal: prime must not
// record the conversation again, while a failed abort takes back only its own
// entry and leaves the removal the import still holds.
//
// Failure prevented: the older removal entry wins, so prime records the
// conversation Kai aborted when it resumes again.
func TestAbort_AfterRemovalStopsPrime(t *testing.T) {
	f, _ := newAbortFixture(t)
	cfg = &config.Config{}
	first := f.run(t, importOptions{yes: true, jsonOut: true, agentCtx: true, sessions: []string{e2eClaudeA}})
	require.NoError(t, first.err, first.out)
	uploaded := first.session(t, e2eClaudeA)
	require.Equal(t, "uploaded", uploaded.Outcome)
	removed, err := batchDeleteSessionsFromLedger(f.ledgerPath, []string{uploaded.SessionName})
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	_, ok, err := abortedNativeSession(f.projectRoot, e2eClaudeA)
	require.NoError(t, err)
	require.False(t, ok, "precondition: a removal alone leaves prime recording")

	const resumed = "2026-10-21T09-00-kai-OxResm"
	warning, undo := rememberAbort(f.projectRoot, resumed, "", []abortedNative{{agent: "claude-code", id: e2eClaudeA}})
	require.Empty(t, warning)
	a, ok, err := abortedNativeSession(f.projectRoot, e2eClaudeA)
	require.NoError(t, err)
	assert.True(t, ok, "an abort after a removal must stop prime recording the conversation")
	assert.Equal(t, resumed, a.Recording)

	undo() // the abort failed
	_, ok, err = abortedNativeSession(f.projectRoot, e2eClaudeA)
	require.NoError(t, err)
	assert.False(t, ok, "a failed abort must take its entry back")
	record, err := loadAbortRecords(f.ledgerPath, e2eRepoID)
	require.NoError(t, err)
	assert.True(t, record.Sessions[e2eClaudeA].Removed, "taking back the abort must restore the removal it replaced")
	assert.Equal(t, uploaded.SessionName, record.Sessions[e2eClaudeA].Recording)
	assertDiscardedHeld(t, f, e2eClaudeA, e2eCodexA, `^you removed it from the Ledger on \d{4}-\d{2}-\d{2}$`)
}

// A removal never replaces an abort, and an abort in one record outranks a
// removal in the other, whichever file holds which.
func TestAbortRecord_AbortOutranksRemoval(t *testing.T) {
	at := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	removal := abortedSession{Agent: "claude-code", Recording: "removed", AbortedAt: at, Removed: true}
	abort := abortedSession{Agent: "claude-code", Recording: "aborted", AbortedAt: at.Add(time.Hour)}
	recordOf := func(a abortedSession) *abortedSessions {
		r := newAbortedSessions()
		r.Sessions["native"] = a
		return r
	}
	for _, tt := range []struct{ name, first, second string }{
		{"removal then abort", "removal", "abort"},
		{"abort then removal", "abort", "removal"},
	} {
		entries := map[string]abortedSession{"removal": removal, "abort": abort}
		t.Run("merge: "+tt.name, func(t *testing.T) {
			r := recordOf(entries[tt.first])
			r.merge(recordOf(entries[tt.second]))
			assert.Equal(t, abort, r.Sessions["native"])
		})
		t.Run("one file: "+tt.name, func(t *testing.T) {
			path := t.TempDir() + "/aborted.json"
			for _, which := range []string{tt.first, tt.second} {
				_, err := recordDiscardedSessions(path, entries[which], "", []abortedNative{{agent: "claude-code", id: "native"}})
				require.NoError(t, err)
			}
			r, err := loadAbortRecordFile(path)
			require.NoError(t, err)
			assert.True(t, abort.same(r.Sessions["native"]), "the abort must remain the primary entry")
		})
	}
}

// Riley removed a recording made by an ox released before 2026-05-01. Its
// meta.json names no native session and no ses_ ID; the only link to the
// transcript is the name in the marker that ox printed. The import must still
// hold the conversation Riley removed.
//
// Failure prevented: a removed legacy recording is offered, and uploaded,
// again.
func TestImportE2E_RemovedLegacyRecordingIsNotOfferedAgain(t *testing.T) {
	f := newImportFixture(t)
	t.Chdir(f.projectRoot)
	cfg = &config.Config{}
	recorded := "2026-04-01T10-00-riley-OxOLD2"
	dir := filepath.Join(f.ledgerPath, "sessions", recorded)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"version":"1.0","session_name":"`+recorded+
		`","agent_id":"OxOLD2","agent_type":"claude-code","username":"Riley","created_at":"2026-04-01T10:00:00Z","title":"Tune the retry backoff"}`), 0o644))
	runGit(t, f.ledgerPath, "add", "sessions/"+recorded)
	runGit(t, f.ledgerPath, "commit", "--no-verify", "-m", "session: "+recorded)
	runGit(t, f.ledgerPath, "push")

	start := time.Date(2026, 4, 1, 9, 58, 0, 0, time.UTC)
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: e2eClaudeB, start: start, prompt: pushPrompt, reply: "Tuned the backoff.",
		hook: `<session-context agent_id="OxOLD2" recording="true" url="https://sageox.ai/repo/` + e2eRepoID + `/sessions/` + recorded + `/view">`})
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: e2eClaudeA, start: start.Add(24 * time.Hour), prompt: loginPrompt, reply: "Fixed the cookie."})

	removed, err := batchDeleteSessionsFromLedger(f.ledgerPath, []string{recorded})
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	require.NotContains(t, remoteSessionDirs(t, f.barePath), recorded, "precondition: the removal reached the remote")

	assertDiscardedHeld(t, f, e2eClaudeB, e2eClaudeA, `^you removed it from the Ledger on \d{4}-\d{2}-\d{2}$`)
	assert.Zero(t, f.store.holding(pushPrompt), "the removed conversation's transcript is never uploaded")
}

// A Ledger name may hold a space, and git echoes a missing object's name
// back in its header: a meta that history no longer holds, as in a shallow
// clone, is skipped rather than failing the whole import.
func TestCatFileMetas_MissingNameWithSpace(t *testing.T) {
	ledger := t.TempDir()
	runGit(t, ledger, "init", "-q")
	dir := filepath.Join(ledger, "sessions", "2026-01-01T12-00-kept-OxAb12")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"session_name":"2026-01-01T12-00-kept-OxAb12"}`), 0o644))
	runGit(t, ledger, "add", ".")
	runGit(t, ledger, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--no-verify", "-m", "session")

	metas, err := catFileMetas(context.Background(), ledger, []string{
		"HEAD:sessions/2026-01-01T12-00-Jane Doe-OxAb12/meta.json",
		"HEAD:sessions/2026-01-01T12-00-kept-OxAb12/meta.json",
	})
	require.NoError(t, err)
	assert.NotContains(t, metas, 0, "a missing meta is skipped")
	require.Contains(t, metas, 1)
	require.NotNil(t, metas[1])
	assert.Equal(t, "2026-01-01T12-00-kept-OxAb12", metas[1].SessionName)
}

// Riley aborts, from a terminal, a local recording made by an ox released
// before 2026-05-01: no recording state, no capture header, no published
// draft. Only its name links it to the transcript, through the marker that ox
// printed, and the abort records that name.
//
// Failure prevented: the abort records nothing because the recording names no
// native session and no ses_ ID, so the import offers, and uploads, the
// conversation Riley discarded.
func TestImportE2E_NamedAbortOfLegacyLocalRecording(t *testing.T) {
	f := newImportFixture(t)
	t.Chdir(f.projectRoot)
	cfg = &config.Config{}
	recorded := "2026-04-01T10-00-riley-OxOLD3"
	dir := filepath.Join(session.GetContextPath(e2eRepoID), "sessions", recorded)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ledgerFileRaw),
		[]byte(`{"type":"user","content":"`+abortedPrompt+`","seq":1}`+"\n"), 0o600))

	start := time.Date(2026, 4, 1, 9, 58, 0, 0, time.UTC)
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: e2eClaudeB, start: start, prompt: abortedPrompt, reply: "Here is a first outline of the memo.",
		hook: `<session-context agent_id="OxOLD3" recording="true" url="https://sageox.ai/repo/` + e2eRepoID + `/sessions/` + recorded + `/view">`})
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: e2eClaudeA, start: start.Add(24 * time.Hour), prompt: loginPrompt, reply: "Fixed the cookie."})

	abortAs(t, "OxOthr", recorded)
	_, err := os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist, "precondition: the abort removed the local recording")
	record, err := loadAbortRecords(f.ledgerPath, e2eRepoID)
	require.NoError(t, err)
	assert.Contains(t, record.Names, recorded, "the abort must record the recording's name")

	assertDiscardedHeld(t, f, e2eClaudeB, e2eClaudeA, `^you aborted its recording on \d{4}-\d{2}-\d{2}$`)
	assert.Zero(t, f.store.holding(abortedPrompt), "the discarded conversation must never reach the LFS store")
}

// Kai's `ox session remove` wrote its removal entry, then Kai aborted a
// resumed recording of the same conversation, replacing the entry, and only
// then did the removal's git rm fail. Taking the removal back must keep the
// abort that replaced it.
//
// Failure prevented: the rollback deletes the abort entry, so the import
// offers the conversation Kai aborted and prime records it again.
func TestAbortRecord_RemovalRollbackKeepsConcurrentAbort(t *testing.T) {
	at := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "aborted.json")
	natives := []abortedNative{{agent: "claude-code", id: "native"}}
	removal := abortedSession{Recording: "2026-10-20T08-00-kai-OxRmvd", AbortedAt: at, Removed: true}
	removed, err := recordDiscardedSessions(path, removal, "ses_removed", natives)
	require.NoError(t, err)

	abort := abortedSession{Recording: "2026-10-20T08-00-kai-OxRmvd", AbortedAt: at.Add(time.Minute)}
	_, err = recordDiscardedSessions(path, abort, "ses_removed", natives)
	require.NoError(t, err)

	undoAbortRecord(removed) // the removal's git rm failed
	record, err := loadAbortRecordFile(path)
	require.NoError(t, err)
	want := abort
	want.Agent = "claude-code"
	assert.Equal(t, want, record.Sessions["native"], "the newer abort must survive the removal's rollback")
	assert.Equal(t, abort, record.Recordings["ses_removed"])
	assert.Equal(t, abort, record.Names[abort.Recording])

	t.Run("a rollback that still owns its entry takes it back", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "aborted.json")
		removed, err := recordDiscardedSessions(path, removal, "ses_removed", natives)
		require.NoError(t, err)
		undoAbortRecord(removed)
		record, err := loadAbortRecordFile(path)
		require.NoError(t, err)
		assert.Empty(t, record.Sessions)
		assert.Empty(t, record.Recordings)
		assert.Empty(t, record.Names)
	})
}

// A failed operation must take back its own discard without reviving another failed one.
func TestOverlappingAbortAndRemovalRollback(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		abortFirst, undoRemoval, wantRemoval bool
	}{
		{name: "failed abort restores earlier removal", wantRemoval: true},
		{name: "failed removal stays undone after abort fails", undoRemoval: true},
		{name: "failed abort restores later removal", abortFirst: true, wantRemoval: true},
		{name: "failed later removal stays undone after abort fails", abortFirst: true, undoRemoval: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := abortedSessionsPath(t.TempDir())
			natives := []abortedNative{{agent: "codex", id: "native"}}
			remove := func() abortRecordKeys {
				added, err := recordDiscardedSessions(path, abortedSession{
					Recording: "recording", AbortedAt: abortStart, Removed: true,
				}, "ses_recording", natives)
				require.NoError(t, err)
				return added
			}
			abort := func() abortRecordKeys {
				added, err := recordAbortedSessions(path, "recording", "ses_recording", natives, abortStart.Add(time.Second))
				require.NoError(t, err)
				return added
			}
			var removed, aborted abortRecordKeys
			if tc.abortFirst {
				aborted, removed = abort(), remove()
			} else {
				removed, aborted = remove(), abort()
			}
			if tc.undoRemoval {
				undoAbortRecord(removed)
			}
			undoAbortRecord(aborted)
			record, err := loadAbortRecordFile(path)
			require.NoError(t, err)
			for _, entry := range []abortedSession{record.Sessions["native"], record.Recordings["ses_recording"], record.Names["recording"]} {
				assert.Equal(t, tc.wantRemoval, entry.Removed)
				assert.Equal(t, !tc.wantRemoval, entry.AbortedAt.IsZero())
			}
		})
	}
}

// ox clones the Ledger with --filter=blob:none, so a discarded placeholder's
// old meta.json is often not on disk. When git cannot reach the remote to fetch
// it, the import must still refuse rather than offer what may have been
// discarded, and its message and guidance must point at connectivity and
// sign-in rather than ox doctor.
//
// Failure prevented: planning stops with "read Ledger metas: exit status 128"
// and advises "Run ox doctor, then retry."
func TestImportE2E_PartialCloneUnreachableRemoteRefusesWithFetchGuidance(t *testing.T) {
	f, _ := newAbortFixture(t)
	cfg = &config.Config{}
	name := "2026-10-19T09-00-devon-OxPart"
	f.publish(t, name, config.DraftPublishTurn)
	f.draftLedgerFixture.push(t)
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: e2eClaudeA, start: abortStart, prompt: abortedPrompt,
		reply: "Here is a first outline of the memo.",
		hook:  `<session-context agent_id="OxPart" recording="true" url="https://sageox.ai/c/` + draftTestSessionID + `">`})

	res, err := deleteDraftFromLedger(f.ledgerPath, name)
	require.NoError(t, err)
	require.True(t, res.Deleted)
	runGit(t, f.ledgerPath, "push")
	require.Contains(t, runGit(t, f.barePath, "log", "-1", "--format=%s"), "session-draft: discard "+name)

	// Clone the bare Ledger as a blobless partial clone so the discarded
	// placeholder's historical meta.json is not on disk.
	runGit(t, f.barePath, "config", "uploadpack.allowfilter", "true")
	partialLedger := filepath.Join(t.TempDir(), "partial-ledger")
	runGit(t, t.TempDir(), "clone", "-q", "--filter=blob:none", "file://"+f.barePath, partialLedger)
	require.Equal(t, "true", runGit(t, partialLedger, "config", "--get", "remote.origin.promisor"))

	// Make the promisor remote unreachable: git cat-file will fail trying to
	// lazy-fetch the discarded placeholder's meta.json.
	unreachable := filepath.Join(t.TempDir(), "unreachable.git")
	runGit(t, partialLedger, "remote", "set-url", "origin", "file://"+unreachable)

	remoteHead := runGit(t, f.barePath, "rev-parse", "HEAD")
	refused := f.runOn(t, partialLedger, importOptions{yes: true, jsonOut: true, agentCtx: true})
	require.Error(t, refused.err, "must refuse to continue when discarded history cannot be fetched")

	var payload struct {
		Status   string `json:"status"`
		Error    string `json:"error"`
		Message  string `json:"message"`
		Guidance string `json:"guidance"`
	}
	require.NoError(t, json.Unmarshal([]byte(refused.out), &payload), refused.out)
	assert.Equal(t, "refused", payload.Status)
	assert.Equal(t, importErrLedgerUnreadable, payload.Error)
	assert.Contains(t, payload.Message, "fetch Ledger history")
	assert.NotContains(t, payload.Message, "exit status 128")
	assert.Contains(t, payload.Guidance, "connection")
	assert.Contains(t, payload.Guidance, "sign-in")
	assert.NotContains(t, payload.Guidance, "ox doctor")
	assert.Zero(t, f.summarizer.calls(), "nothing may be summarized when refusal stops planning")
	assert.Zero(t, f.store.count(), "nothing may be uploaded when refusal stops planning")
	assert.Equal(t, remoteHead, runGit(t, f.barePath, "rev-parse", "HEAD"))

	// Once the remote is reachable again, the same partial clone fetches the
	// historical meta.json on demand and holds the discarded session back.
	runGit(t, partialLedger, "remote", "set-url", "origin", "file://"+f.barePath)
	preview := f.runOn(t, partialLedger, importOptions{dryRun: true, jsonOut: true, agentCtx: true})
	require.NoError(t, preview.err, preview.out)
	held := preview.session(t, e2eClaudeA)
	assert.Equal(t, "aborted", held.State)
	assert.Regexp(t, `^you aborted its recording on \d{4}-\d{2}-\d{2}$`, held.Reason)
	assert.Equal(t, "ready", preview.session(t, e2eCodexA).State)
}

// Riley removed an older Ledger session whose directory had no meta.json at all.
// rememberRemoval must still record the session name so the transcript carrying
// its marker is held back as removed rather than offered again.
//
// Failure prevented: removing a session without meta.json records nothing, so
// the import lists the removed conversation as ready and uploads it again.
func TestImportE2E_RemovedSessionWithoutMetaIsNotOfferedAgain(t *testing.T) {
	f := newImportFixture(t)
	t.Chdir(f.projectRoot)
	cfg = &config.Config{}
	recorded := "2026-04-01T10-00-riley-OxOLD4"
	dir := filepath.Join(f.ledgerPath, "sessions", recorded)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "raw.jsonl"), []byte("{\"type\":\"user\"}\n"), 0o644))
	runGit(t, f.ledgerPath, "add", "sessions/"+recorded)
	runGit(t, f.ledgerPath, "commit", "--no-verify", "-m", "session: "+recorded)
	runGit(t, f.ledgerPath, "push")

	start := time.Date(2026, 4, 1, 9, 58, 0, 0, time.UTC)
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: e2eClaudeB, start: start, prompt: pushPrompt, reply: "Tuned the backoff.",
		hook: `<session-context agent_id="OxOLD4" recording="true" url="https://sageox.ai/repo/` + e2eRepoID + `/sessions/` + recorded + `/view">`})
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: e2eClaudeA, start: start.Add(24 * time.Hour), prompt: loginPrompt, reply: "Fixed the cookie."})

	removed, err := batchDeleteSessionsFromLedger(f.ledgerPath, []string{recorded})
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	require.NotContains(t, remoteSessionDirs(t, f.barePath), recorded, "precondition: the removal reached the remote")

	record, err := loadAbortRecords(f.ledgerPath, e2eRepoID)
	require.NoError(t, err)
	entry, ok := record.Names[recorded]
	require.True(t, ok, "removal without meta.json must still record the session name")
	assert.True(t, entry.Removed)

	assertDiscardedHeld(t, f, e2eClaudeB, e2eClaudeA, `^you removed it from the Ledger on \d{4}-\d{2}-\d{2}$`)
	assert.Zero(t, f.store.holding(pushPrompt), "the removed conversation's transcript is never uploaded")
}

func TestLedgerReadFailure_LocalErrorKeepsDoctorGuidance(t *testing.T) {
	f := ledgerReadFailure(errors.New("read Ledger metas: fatal: loose object corrupt"))
	assert.Equal(t, importErrLedgerUnreadable, f.Code)
	assert.Contains(t, f.Message, "loose object corrupt")
	assert.Equal(t, "Run ox doctor, then retry.", f.Guidance)

	fetch := ledgerReadFailure(fmt.Errorf("%w: fatal: could not fetch abc from promisor remote", errLedgerHistoryFetch))
	assert.Equal(t, importErrLedgerUnreadable, fetch.Code)
	assert.Contains(t, fetch.Message, "fetch Ledger history")
	assert.Contains(t, fetch.Guidance, "connection")
	assert.Contains(t, fetch.Guidance, "sign-in")
	assert.NotContains(t, fetch.Guidance, "ox doctor")
}

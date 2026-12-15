package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session/nativeimport"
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

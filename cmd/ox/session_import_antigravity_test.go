package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/antigravitypaths"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportE2E_AntigravitySession(t *testing.T) {
	f := newImportFixture(t)
	agyDir := os.Getenv("ANTIGRAVITY_APP_DATA_DIR")
	require.NotEmpty(t, agyDir)

	convID := "7d6839f2-51fc-40e4-b601-2eeb61a65364"
	start := time.Date(2026, 9, 10, 14, 0, 0, 0, time.UTC)

	tPath, err := antigravitypaths.TranscriptPath(agyDir, convID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(tPath), 0o755))

	lines := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-09-10T14:00:00Z","content":"` + pushPrompt + `"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-09-10T14:01:00Z","model":"gemini-4-neon-xhigh","content":"Re-uploaded the missing LFS object."}` + "\n"
	require.NoError(t, os.WriteFile(tPath, []byte(lines), 0o600))
	require.NoError(t, os.Chtimes(tPath, start.Add(time.Minute), start.Add(time.Minute)))

	// The failed capture inherited CLAUDECODE despite an Antigravity UUID.
	st := f.worktreeRecording(t, "claude-code", convID)
	wsJSON, err := json.Marshal([]string{"file://" + st.WorkspacePath})
	require.NoError(t, err)
	db, err := sql.Open("sqlite", antigravitypaths.SummaryDBPath(agyDir))
	require.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id text PRIMARY KEY,
			title text NOT NULL DEFAULT "",
			workspace_uris text NOT NULL,
			status text NOT NULL DEFAULT "",
			parent_conversation_id text NOT NULL DEFAULT "",
			nesting_depth integer NOT NULL DEFAULT 0,
			last_modified_time datetime NOT NULL
		);
		INSERT INTO conversation_summaries VALUES (?, 'Neon Session', ?, 'CASCADE_RUN_STATUS_IDLE', '', 0, '2026-09-10 14:01:00+00:00');
	`, convID, string(wsJSON))
	require.NoError(t, err)
	require.NoError(t, db.Close())

	f.native[tPath] = []adapters.RawEntry{
		{Timestamp: start, Role: "user", Content: pushPrompt},
		{Timestamp: start.Add(time.Minute), Role: "assistant", Content: "Re-uploaded the missing LFS object."},
	}

	opts := importOptions{agent: nativeimport.AgentAntigravity, dryRun: true, jsonOut: true, sessions: []string{convID}}
	live := f.run(t, opts)
	require.NoError(t, live.err)
	require.Equal(t, string(stateReady), live.session(t, convID).State)
	runGit(t, f.projectRoot, "worktree", "remove", st.WorkspacePath)
	preview := f.run(t, opts)
	require.NoError(t, preview.err)
	require.Len(t, preview.report.Sessions, 1)
	assert.Equal(t, convID, preview.report.Sessions[0].NativeID)
	assert.Equal(t, string(stateReady), preview.report.Sessions[0].State)
	assert.Equal(t, string(nativeimport.AgentAntigravity), preview.report.Sessions[0].Agent)
	assert.Equal(t, string(nativeimport.AgentClaude), preview.report.Sessions[0].Summarizer)
	assert.Contains(t, preview.report.NextCommand, "--summarizer claude")

	result := f.run(t, importOptions{agent: nativeimport.AgentAntigravity, sessions: []string{convID}, yes: true, jsonOut: true})
	require.NoError(t, result.err)
	require.Len(t, result.report.Sessions, 1)
	assert.Equal(t, "uploaded", result.report.Sessions[0].Outcome)
}

func TestImportUploadCommand_MixedBatchDoesNotPinGlobalSummarizer(t *testing.T) {
	selected := []*importCandidate{
		{Session: nativeimport.Session{Agent: nativeimport.AgentAntigravity, NativeID: "7d6839f2-51fc-40e4-b601-2eeb61a65364"}, Summarizer: nativeimport.AgentClaude},
		{Session: nativeimport.Session{Agent: nativeimport.AgentCodex, NativeID: "01a0ee54-4491-70e1-b771-3c5d2e8f9a10"}, Summarizer: nativeimport.AgentCodex},
	}
	cmd := importUploadCommand(importOptions{}, selected)
	assert.NotContains(t, cmd, "--summarizer", "mixed Antigravity+Codex batch must not force one summarizer onto Codex")

	// Single-provider batch (Antigravity->claude only) still pins --summarizer claude.
	cmdOnlyAgy := importUploadCommand(importOptions{}, selected[:1])
	assert.Contains(t, cmdOnlyAgy, "--summarizer claude")
}

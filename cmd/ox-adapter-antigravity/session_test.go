package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/antigravitypaths"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCleanAntigravityUserContent(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "conductor envelope stripped",
			in:   "<USER_REQUEST>\n<system_instruction>\nConductor boilerplate\n</system_instruction>\n<system_instruction>\nArtifacts boilerplate\n</system_instruction>\n\nbuild it - support it\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nnow\n</ADDITIONAL_METADATA>",
			want: "build it - support it",
		},
		{
			name: "plain CLI prompt unchanged",
			in:   "Fix the failing test",
			want: "Fix the failing test",
		},
		{
			name: "literal tag mentioned mid-prompt preserved",
			in:   "Why does <USER_REQUEST>foo</USER_REQUEST> appear in the logs?",
			want: "Why does <USER_REQUEST>foo</USER_REQUEST> appear in the logs?",
		},
		{
			name: "empty",
			in:   "   \n\t ",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, cleanAntigravityUserContent(tt.in))
		})
	}
}

func TestMarshalToolArgs_DecodesJSONStrings(t *testing.T) {
	raw := map[string]any{
		"CommandLine":       `"ox agent prime"`,
		"WaitMsBeforeAsync": "5000",
		"Plain":             "not-json-string",
	}
	out := marshalToolArgs(raw)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &decoded))
	assert.Equal(t, "ox agent prime", decoded["CommandLine"])
	assert.Equal(t, float64(5000), decoded["WaitMsBeforeAsync"])
	assert.Equal(t, "not-json-string", decoded["Plain"])
}

func TestReadAntigravityFile_BothContentAndTools(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	lines := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:00:00Z","content":"hello"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:01Z","model":"gemini-4-neon-xhigh","thinking":"hidden","content":"Running a tool now.","tool_calls":[{"name":"exit_plan_mode","args":{"summary":"\"done\""}}]}` + "\n" +
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:02Z","content":"ok"}` + "\n" +
		`{"step_index":3,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-12-08T10:00:03Z","error":"API timeout"}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(lines), 0o600))

	entries, meta, err := readAntigravityFile(path)
	require.NoError(t, err)
	require.Equal(t, "gemini-4-neon-xhigh", meta.Model)

	require.Len(t, entries, 5)
	assert.Equal(t, "user", entries[0].Role)
	assert.Equal(t, "hello", entries[0].Content)

	assert.Equal(t, "assistant", entries[1].Role)
	assert.Equal(t, "Running a tool now.", entries[1].Content)
	assert.NotContains(t, entries[1].Content, "hidden")

	assert.Equal(t, "tool", entries[2].Role)
	assert.Equal(t, "exit_plan_mode", entries[2].ToolName)
	assert.Equal(t, "step-1-tool-0", entries[2].CallID)

	assert.Equal(t, "tool", entries[3].Role)
	assert.Equal(t, "exit_plan_mode", entries[3].ToolName)
	assert.Equal(t, "step-1-tool-0", entries[3].CallID)
	assert.Equal(t, "ok", entries[3].ToolOutput)
	assert.False(t, entries[3].IsError)

	assert.Equal(t, "system", entries[4].Role)
	assert.Equal(t, "API timeout", entries[4].Content)
}

func TestFindAntigravitySession_StrictWorkspaceOwnership(t *testing.T) {
	appDir := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDir)

	repoA := t.TempDir()
	repoB := t.TempDir()

	convA := "11111111-1111-4111-8111-111111111111"
	convB := "22222222-2222-4222-8222-222222222222"
	convSub := "33333333-3333-4333-8333-333333333333"

	writeTestTranscript(t, appDir, convA, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:00:00Z","content":"repo A"}`+"\n")
	writeTestTranscript(t, appDir, convB, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:05:00Z","content":"repo B"}`+"\n")
	writeTestTranscript(t, appDir, convSub, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:06:00Z","content":"subagent"}`+"\n")

	seedSummaryDB(t, appDir, []summarySeed{
		{id: convA, workspaces: []string{"file://" + repoA}, modified: "2026-12-08 10:00:00+00:00"},
		{id: convB, workspaces: []string{"file://" + repoB}, modified: "2026-12-08 10:05:00+00:00"},
		{id: convSub, workspaces: []string{"file://" + repoA}, parentID: convA, depth: 1, modified: "2026-12-08 10:06:00+00:00"},
	})

	// Scan for repoA must return convA, ignoring newer convB (wrong repo) and convSub (subagent).
	got, err := findAntigravitySession(repoA, "", "", "")
	require.NoError(t, err)
	wantA, _ := antigravitypaths.TranscriptPath(appDir, convA)
	assert.Equal(t, wantA, got)

	// Explicit session ID lookup for convA in repoA succeeds.
	got, err = findAntigravitySession(repoA, "", "", convA)
	require.NoError(t, err)
	assert.Equal(t, wantA, got)

	// Explicit session ID lookup for convB against repoA MUST fail closed (VERIA-83).
	_, err = findAntigravitySession(repoA, "", "", convB)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outside")

	// Future --since filters out older sessions.
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	_, err = findAntigravitySession(repoA, "", future, "")
	assert.ErrorIs(t, err, errNoTranscript)
}

func TestHandleImportAndCapturePrior(t *testing.T) {
	appDir := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDir)
	repo := t.TempDir()
	convID := "44444444-4444-4444-8444-444444444444"

	fixtureBytes, err := os.ReadFile(fixtureTranscript)
	require.NoError(t, err)
	writeTestTranscript(t, appDir, convID, string(fixtureBytes))
	seedSummaryDB(t, appDir, []summarySeed{
		{id: convID, workspaces: []string{"file://" + repo}, modified: "2026-12-08 16:16:00+00:00"},
	})

	imp, err := handleImportSession(adapterprotocol.ImportSessionParams{
		SessionID: convID,
		RepoRoot:  repo,
	})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(imp.Entries), 8)
	assert.Equal(t, "gemini-4-neon-xhigh", imp.Metadata.Model)

	capRes, err := handleCapturePrior(adapterprotocol.CapturePriorParams{
		RepoRoot: repo,
	})
	require.NoError(t, err)
	assert.Equal(t, adapterName, capRes.AgentType)
	assert.Equal(t, convID, capRes.SessionID)
	assert.GreaterOrEqual(t, len(capRes.Entries), 8)
}

type summarySeed struct {
	id         string
	workspaces []string
	parentID   string
	depth      int
	modified   string
}

func writeTestTranscript(t *testing.T, appDir, convID, content string) string {
	t.Helper()
	p, err := antigravitypaths.TranscriptPath(appDir, convID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func seedSummaryDB(t *testing.T, appDir string, rows []summarySeed) {
	t.Helper()
	db, err := sql.Open("sqlite", antigravitypaths.SummaryDBPath(appDir))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS conversation_summaries (
			conversation_id text PRIMARY KEY,
			title text NOT NULL DEFAULT "",
			workspace_uris text NOT NULL,
			status text NOT NULL DEFAULT "CASCADE_RUN_STATUS_IDLE",
			parent_conversation_id text NOT NULL DEFAULT "",
			nesting_depth integer NOT NULL DEFAULT 0,
			last_modified_time datetime NOT NULL
		)
	`)
	require.NoError(t, err)

	for _, r := range rows {
		wsJSON, err := json.Marshal(r.workspaces)
		require.NoError(t, err)
		_, err = db.Exec(`
			INSERT INTO conversation_summaries
			(conversation_id, workspace_uris, parent_conversation_id, nesting_depth, last_modified_time)
			VALUES (?, ?, ?, ?, ?)
		`, r.id, string(wsJSON), r.parentID, r.depth, r.modified)
		require.NoError(t, err)
	}
}

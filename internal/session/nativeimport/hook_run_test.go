package nativeimport

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeRecords(t *testing.T, name string, records ...map[string]any) string {
	t.Helper()
	var data []byte
	for _, record := range records {
		line, err := json.Marshal(record)
		require.NoError(t, err)
		data = append(append(data, line...), '\n')
	}
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

// Failure prevented: a session that only quotes ox's "not on PATH" line, as one
// working on ox itself does, counted as a hook that could not find ox.
func TestInspectReadsWhetherAHookFoundOx(t *testing.T) {
	const id = "5b1d7e3a-2c4f-4e8a-9b6d-0f1e2d3c4b5a"
	const offPath = "ox is installed at /home/a/.local/bin/ox but is not on PATH for non-interactive shells.\nAdd this line"
	const oxHook = "if command -v ox >/dev/null 2>&1; then AGENT_ENV=claude-code ox agent hook SessionStart 2>&1 || true; fi"
	claude := func(command, stdout string) map[string]any {
		return map[string]any{"type": "attachment", "sessionId": id, "timestamp": "2026-12-01T10:00:00Z",
			"attachment": map[string]any{"type": "hook_success", "command": command, "stdout": stdout}}
	}
	toolOutput := map[string]any{"type": "user", "sessionId": id, "timestamp": "2026-12-01T10:00:00Z",
		"message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": offPath}}}}
	codex := func(role, text string) map[string]any {
		return map[string]any{"type": "response_item", "timestamp": "2026-12-01T10:00:00Z",
			"payload": map[string]any{"type": "message", "role": role, "content": []any{map[string]any{"type": "input_text", "text": text}}}}
	}

	tests := []struct {
		name   string
		agent  Agent
		record map[string]any
		noOx   string
		oxRan  bool
	}{
		{name: "claude: ox off PATH", agent: AgentClaude, record: claude(oxHook, offPath+"\n"), noOx: NoOxOffPath},
		{name: "claude: ox not installed", agent: AgentClaude, record: claude(oxHook, constants.OxNotInstalledLine+" brew install x\n"), noOx: NoOxNotInstalled},
		{name: "claude: the older hook line", agent: AgentClaude, record: claude(oxHook, constants.OxNotFoundLine+"\n"), noOx: NoOxNotFound},
		{name: "claude: the hook ran ox", agent: AgentClaude, record: claude(oxHook, "<ox-prime>"), oxRan: true},
		{name: "claude: another tool's hook printing the line", agent: AgentClaude, record: claude("bd prime", offPath)},
		{name: "claude: a tool result quoting the line", agent: AgentClaude, record: toolOutput},
		{name: "codex: ox not found", agent: AgentCodex, record: codex("developer", constants.OxNotFoundLine), noOx: NoOxNotFound},
		{name: "codex: prime output", agent: AgentCodex, record: codex("developer", "<ox-prime>\n\n<instructions>\nYou are connected"), oxRan: true},
		{name: "codex: the coworker quoting the line", agent: AgentCodex, record: codex("user", constants.OxNotFoundLine)},
		{name: "codex: a message of a shape ox does not know", agent: AgentCodex, record: map[string]any{"type": "response_item", "timestamp": "2026-12-01T10:00:00Z",
			"payload": map[string]any{"type": "message", "role": "developer", "content": constants.OxNotFoundLine}}},
		{name: "codex: instructions mentioning the line", agent: AgentCodex, record: codex("developer", "never print: "+constants.OxNotFoundLine)},
		{name: "codex: instructions quoting the tag", agent: AgentCodex, record: codex("developer", "Never print <ox-prime>.")},
		{name: "codex: prime output after Codex's truncation note", agent: AgentCodex, oxRan: true,
			record: codex("developer", "Warning: truncated output (original token count: 3719)\nTotal output lines: 156\n\n<ox-prime>\n\n<instructions>\nYou are connected")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got Session
			var err error
			if tt.agent == AgentClaude {
				got, err = InspectClaude(writeRecords(t, id+".jsonl", tt.record))
			} else {
				meta := map[string]any{"type": "session_meta", "timestamp": "2026-12-01T10:00:00Z", "payload": map[string]any{"id": id, "cwd": "/w"}}
				got, err = InspectCodex(writeRecords(t, "rollout-2026-12-01T10-00-00-"+id+".jsonl", meta, tt.record))
			}
			require.NoError(t, err)
			assert.Equal(t, tt.noOx, got.NoOx)
			assert.Equal(t, tt.oxRan, got.OxRan)
		})
	}
}

// Failure prevented: a desktop app session given the terminal's fix, which does
// not reach the app.
func TestInspectClaudeReadsWhichAppRanTheSession(t *testing.T) {
	const id = "5b1d7e3a-2c4f-4e8a-9b6d-0f1e2d3c4b5a"
	record := map[string]any{"type": "user", "sessionId": id, "timestamp": "2026-12-01T10:00:00Z", "entrypoint": "claude-desktop",
		"message": map[string]any{"role": "user", "content": "hello"}}

	got, err := InspectClaude(writeRecords(t, id+".jsonl", record))

	require.NoError(t, err)
	assert.Equal(t, "claude-desktop", got.Entrypoint)
}

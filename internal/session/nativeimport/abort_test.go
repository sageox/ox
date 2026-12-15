package nativeimport

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// abortOutput is what `ox agent <id> session abort` prints: indented JSON.
func abortOutput(t *testing.T, agentID, name string, success bool) string {
	t.Helper()
	data, err := json.MarshalIndent(map[string]any{
		"success": success, "type": "session_abort", "agent_id": agentID, "session_name": name,
		"message": "session aborted and discarded", "guidance": "Session aborted and discarded. Continue with your current task.",
	}, "", "  ")
	require.NoError(t, err)
	return string(data)
}

func jsonString(t *testing.T, s string) string {
	t.Helper()
	data, err := json.Marshal(s)
	require.NoError(t, err)
	return string(data)
}

const abortedName = "2026-10-20T09-00-devon-OxAbrt"

var abortedAt = time.Date(2026, 9, 12, 14, 30, 0, 0, time.UTC)

// A transcript that holds ox's own abort result for one of its recordings
// carries the abort, so an import never offers what the coworker discarded,
// even when the ox that aborted kept no record of it.
func TestInspectClaude_AbortResult(t *testing.T) {
	marker := claudeLine("attachment", `,"attachment":{"type":"hook_success","hookEvent":"SessionStart","content":"<session-context agent_id=\"OxAbrt\" recording=\"true\" url=\"`+sesURL+`\">"}`)
	prompt := claudeLine("user", `,"message":{"content":"draft the memo, then do not record this"}`)
	reply := claudeLine("assistant", `,"message":{"content":[{"type":"text","text":"Done."}]}`)
	call := func(id, command string) string {
		return claudeLine("assistant", `,"message":{"content":[{"type":"tool_use","id":"`+id+`","input":{"command":`+jsonString(t, command)+`}}]}`)
	}
	result := func(id, output string) string {
		return `{"type":"user","sessionId":"` + claudeID + `","timestamp":"2026-09-12T14:30:00Z","cwd":"/work/repo","message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `","content":` + jsonString(t, output) + `}]}}`
	}

	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{
			name:  "its own recording aborted",
			lines: []string{marker, prompt, reply, call("toolu_a", "ox agent OxAbrt session abort --force"), result("toolu_a", abortOutput(t, "OxAbrt", abortedName, true))},
			want:  true,
		},
		{
			name: "the result as Claude Code's content parts",
			lines: []string{marker, prompt, reply, call("toolu_a", "cd /work/repo && ox agent OxAbrt session abort"),
				`{"type":"user","sessionId":"` + claudeID + `","timestamp":"2026-09-12T14:30:00Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_a","content":[{"type":"text","text":` + jsonString(t, abortOutput(t, "OxAbrt", abortedName, true)) + `}]}]}}`},
			want: true,
		},
		{
			name:  "another agent's recording aborted",
			lines: []string{marker, prompt, reply, call("toolu_a", "ox agent OxOthr session abort"), result("toolu_a", abortOutput(t, "OxOthr", abortedName, true))},
		},
		{
			name:  "a failed abort",
			lines: []string{marker, prompt, reply, call("toolu_a", "ox agent OxAbrt session abort"), result("toolu_a", abortOutput(t, "OxAbrt", abortedName, false))},
		},
		{
			name:  "an abort result only printed by another command",
			lines: []string{marker, prompt, reply, call("toolu_a", "cat abort.json"), result("toolu_a", abortOutput(t, "OxAbrt", abortedName, true))},
		},
		{
			name:  "an abort result pasted by the user",
			lines: []string{marker, claudeLine("user", `,"message":{"content":`+jsonString(t, abortOutput(t, "OxAbrt", abortedName, true))+`}`), reply},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "-work-repo", claudeID+".jsonl")
			writeLines(t, path, tt.lines...)
			s, err := InspectClaude(path)
			require.NoError(t, err)
			a, ok := s.AbortedRecording()
			require.Equal(t, tt.want, ok)
			if ok {
				assert.Equal(t, Abort{AgentID: "OxAbrt", SessionName: abortedName, At: abortedAt}, a)
			}
		})
	}

	t.Run("an abort inherited from the conversation a resume continues", func(t *testing.T) {
		inherited := func(line string) string {
			return strings.ReplaceAll(line, claudeID, "00000000-0000-4000-8000-000000000000")
		}
		path := filepath.Join(t.TempDir(), "-work-repo", claudeID+".jsonl")
		writeLines(t, path,
			inherited(marker), inherited(prompt), inherited(call("toolu_a", "ox agent OxAbrt session abort")),
			inherited(result("toolu_a", abortOutput(t, "OxAbrt", abortedName, true))),
			marker, prompt, reply)
		s, err := InspectClaude(path)
		require.NoError(t, err)
		_, ok := s.AbortedRecording()
		assert.False(t, ok, "only the session's own records count")
	})
}

func TestInspectCodex_AbortResult(t *testing.T) {
	prime := `<ox-prime><session-context agent_id=\"OxCdxA\" recording=\"true\" url=\"` + sesURL + `\"></ox-prime>`
	head := []string{
		codexHeader(codexID, `"cli"`),
		`{"type":"response_item","timestamp":"2026-09-20T10:00:03Z","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"` + prime + `"}]}}`,
		`{"type":"response_item","timestamp":"2026-09-20T10:00:04Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"draft the memo"}]}}`,
		`{"type":"response_item","timestamp":"2026-09-20T10:00:05Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done."}]}}`,
	}
	at := time.Date(2026, 9, 20, 10, 5, 0, 0, time.UTC)
	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{
			name: "function call output",
			lines: []string{
				`{"type":"response_item","timestamp":"2026-09-20T10:04:59Z","payload":{"type":"function_call","call_id":"c1","arguments":` + jsonString(t, `{"command":["bash","-lc","ox agent OxCdxA session abort"]}`) + `}}`,
				`{"type":"response_item","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"function_call_output","call_id":"c1","output":` + jsonString(t, abortOutput(t, "OxCdxA", abortedName, true)) + `}}`,
			},
			want: true,
		},
		{
			name: "completed command execution",
			lines: []string{
				`{"type":"event_msg","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"item_completed","item":{"type":"CommandExecution","command":["/bin/zsh","-lc","ox agent OxCdxA session abort"],"aggregated_output":` + jsonString(t, abortOutput(t, "OxCdxA", abortedName, true)) + `}}}`,
			},
			want: true,
		},
		{
			name: "output of a call that was not an abort",
			lines: []string{
				`{"type":"response_item","timestamp":"2026-09-20T10:04:59Z","payload":{"type":"function_call","call_id":"c1","arguments":"{\"command\":[\"cat\",\"abort.json\"]}"}}`,
				`{"type":"response_item","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"function_call_output","call_id":"c1","output":` + jsonString(t, abortOutput(t, "OxCdxA", abortedName, true)) + `}}`,
			},
		},
		{
			name: "another agent's recording aborted",
			lines: []string{
				`{"type":"event_msg","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"item_completed","item":{"type":"CommandExecution","command":["/bin/zsh","-lc","ox agent OxOthr session abort"],"aggregated_output":` + jsonString(t, abortOutput(t, "OxOthr", abortedName, true)) + `}}}`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout-2026-09-20T10-00-00-"+codexID+".jsonl")
			writeLines(t, path, append(append([]string{}, head...), tt.lines...)...)
			s, err := InspectCodex(path)
			require.NoError(t, err)
			a, ok := s.AbortedRecording()
			require.Equal(t, tt.want, ok)
			if ok {
				assert.Equal(t, Abort{AgentID: "OxCdxA", SessionName: abortedName, At: at}, a)
			}
		})
	}
}

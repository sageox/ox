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

// The shorthand `ox agent session abort`, where ox resolves the caller, aborts
// the caller's own recording just as the spelled-out form does; and an abort
// by name discards the recording it names, never the caller's, so the
// conversation that ran it stays importable.
func TestInspectClaude_AbortForms(t *testing.T) {
	const orphan = "2026-10-01T08-00-devon-OxOrph"
	legacyURL := "https://sageox.ai/repo/repo_01/sessions/" + orphan + "/view"
	ownMarker := claudeLine("attachment", `,"attachment":{"type":"hook_success","hookEvent":"SessionStart","content":"<session-context agent_id=\"OxAbrt\" recording=\"true\" url=\"`+sesURL+`\">"}`)
	orphanMarker := claudeLine("attachment", `,"attachment":{"type":"hook_success","hookEvent":"SessionStart","content":"<session-context agent_id=\"OxAbrt\" recording=\"true\" url=\"`+legacyURL+`\">"}`)
	prompt := claudeLine("user", `,"message":{"content":"clean up the orphaned recording"}`)
	reply := claudeLine("assistant", `,"message":{"content":[{"type":"text","text":"Done."}]}`)
	call := func(command string) string {
		return claudeLine("assistant", `,"message":{"content":[{"type":"tool_use","id":"toolu_a","input":{"command":`+jsonString(t, command)+`}}]}`)
	}
	result := func(output string) string {
		return `{"type":"user","sessionId":"` + claudeID + `","timestamp":"2026-09-12T14:30:00Z","cwd":"/work/repo","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_a","content":` + jsonString(t, output) + `}]}}`
	}

	tests := []struct {
		name   string
		marker string
		cmd    string
		out    string
		want   *Abort
	}{
		{
			name: "shorthand abort of its own recording", marker: ownMarker,
			cmd: "ox agent session abort --force", out: abortOutput(t, "OxAbrt", abortedName, true),
			want: &Abort{AgentID: "OxAbrt", SessionName: abortedName, At: abortedAt},
		},
		{
			name: "shorthand abort chained in the shell", marker: ownMarker,
			cmd: "cd /work/repo && ox agent session abort && echo done", out: abortOutput(t, "OxAbrt", abortedName, true),
			want: &Abort{AgentID: "OxAbrt", SessionName: abortedName, At: abortedAt},
		},
		{
			name: "shorthand abort that failed", marker: ownMarker,
			cmd: "ox agent session abort --force", out: abortOutput(t, "OxAbrt", abortedName, false),
		},
		{
			name: "named abort of another recording", marker: ownMarker,
			cmd: "ox agent OxAbrt session abort " + orphan + " --force", out: abortOutput(t, "OxAbrt", orphan, true),
		},
		{
			name: "shorthand named abort of another recording", marker: ownMarker,
			cmd: "ox agent session abort --force '" + orphan + "'", out: abortOutput(t, "OxAbrt", orphan, true),
		},
		{
			name: "named abort of a recording it links by name", marker: orphanMarker,
			cmd: "ox agent OxAbrt session abort " + orphan, out: abortOutput(t, "OxAbrt", orphan, true),
			want: &Abort{AgentID: "OxOrph", SessionName: orphan, At: abortedAt},
		},
		{
			name: "abort only named in a comment", marker: ownMarker,
			cmd: "cat /tmp/last-abort.json # ox agent session abort", out: abortOutput(t, "OxAbrt", abortedName, true),
		},
		{
			name: "abort only printed", marker: ownMarker,
			cmd: `printf '%s\n' "ox agent session abort" && cat /tmp/last-abort.json`, out: abortOutput(t, "OxAbrt", abortedName, true),
		},
		{
			name: "own abort batched after another agent's", marker: ownMarker,
			cmd:  "ox agent OxOthr session abort --force; ox agent OxAbrt session abort --force",
			out:  abortOutput(t, "OxOthr", "2026-09-12T14-00-sam-OxOthr", true) + "\n" + abortOutput(t, "OxAbrt", abortedName, true),
			want: &Abort{AgentID: "OxAbrt", SessionName: abortedName, At: abortedAt},
		},
		{
			name: "own abort inside a shell conditional", marker: ownMarker,
			cmd: "if true; then ox agent OxAbrt session abort --force; fi", out: abortOutput(t, "OxAbrt", abortedName, true),
			want: &Abort{AgentID: "OxAbrt", SessionName: abortedName, At: abortedAt},
		},
		{
			name: "own abort in a double-quoted command substitution", marker: ownMarker,
			cmd: `printf '%s\n' "$(ox agent OxAbrt session abort --force)"`, out: abortOutput(t, "OxAbrt", abortedName, true),
			want: &Abort{AgentID: "OxAbrt", SessionName: abortedName, At: abortedAt},
		},
		{
			name: "own abort in a double-quoted backtick substitution", marker: ownMarker,
			cmd: "echo \"`ox agent OxAbrt session abort --force`\"", out: abortOutput(t, "OxAbrt", abortedName, true),
			want: &Abort{AgentID: "OxAbrt", SessionName: abortedName, At: abortedAt},
		},
		{
			name: "abort only quoted as a single-quoted substitution", marker: ownMarker,
			cmd: `echo '$(ox agent OxAbrt session abort)' && cat /tmp/last-abort.json`, out: abortOutput(t, "OxAbrt", abortedName, true),
		},
		{
			name: "abort only printed in double quotes", marker: ownMarker,
			cmd: `echo "ox agent OxAbrt session abort" && cat /tmp/last-abort.json`, out: abortOutput(t, "OxAbrt", abortedName, true),
		},
		{
			name: "own abort run by a shell script", marker: ownMarker,
			cmd: `bash -c 'ox agent session abort --force' 2>&1`, out: abortOutput(t, "OxAbrt", abortedName, true),
			want: &Abort{AgentID: "OxAbrt", SessionName: abortedName, At: abortedAt},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "-work-repo", claudeID+".jsonl")
			writeLines(t, path, tt.marker, prompt, reply, call(tt.cmd), result(tt.out))
			s, err := InspectClaude(path)
			require.NoError(t, err)
			a, ok := s.AbortedRecording()
			require.Equal(t, tt.want != nil, ok, "aborts: %+v", s.Aborts)
			if tt.want != nil {
				assert.Equal(t, *tt.want, a)
			}
		})
	}
}

func TestInspectCodex_AbortForms(t *testing.T) {
	const orphan = "2026-10-01T08-00-devon-OxOrph"
	prime := `<ox-prime><session-context agent_id=\"OxCdxA\" recording=\"true\" url=\"` + sesURL + `\"></ox-prime>`
	head := []string{
		codexHeader(codexID, `"cli"`),
		`{"type":"response_item","timestamp":"2026-09-20T10:00:03Z","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"` + prime + `"}]}}`,
		`{"type":"response_item","timestamp":"2026-09-20T10:00:04Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"draft the memo"}]}}`,
		`{"type":"response_item","timestamp":"2026-09-20T10:00:05Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done."}]}}`,
	}
	functionCall := func(command, output string) []string {
		return []string{
			`{"type":"response_item","timestamp":"2026-09-20T10:04:59Z","payload":{"type":"function_call","call_id":"c1","arguments":` + jsonString(t, `{"command":["bash","-lc",`+jsonString(t, command)+`],"workdir":"/work/repo"}`) + `}}`,
			`{"type":"response_item","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"function_call_output","call_id":"c1","output":` + jsonString(t, output) + `}}`,
		}
	}
	completed := func(command, output string) []string {
		return []string{
			`{"type":"event_msg","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"item_completed","item":{"type":"CommandExecution","command":["/bin/zsh","-lc",` + jsonString(t, command) + `],"aggregated_output":` + jsonString(t, output) + `}}}`,
		}
	}
	customCall := func(input, output string) []string {
		return []string{
			`{"type":"response_item","timestamp":"2026-09-20T10:04:59Z","payload":{"type":"custom_tool_call","name":"exec","call_id":"c1","input":` + jsonString(t, input) + `}}`,
			`{"type":"response_item","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"custom_tool_call_output","call_id":"c1","output":` + jsonString(t, output) + `}}`,
		}
	}
	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{name: "code-mode exec_command", want: true,
			lines: customCall("text(await tools.exec_command({cmd: 'ox agent OxCdxA session abort --force'}));", abortOutput(t, "OxCdxA", abortedName, true))},
		{name: "code-mode exec_command with a quoted key and escapes", want: true,
			lines: customCall(`const r = await tools.exec_command({"cmd": "cd /work/repo && ox agent session abort \"--force\"", workdir: '/work/repo'});`+"\ntext(r);", abortOutput(t, "OxCdxA", abortedName, true))},
		{name: "code-mode exec_command of a template literal", want: true,
			lines: customCall("text(await tools.exec_command({cmd: `ox agent OxCdxA session abort --force`}));", abortOutput(t, "OxCdxA", abortedName, true))},
		{name: "code-mode abort only in a comment",
			lines: customCall("// ox agent OxCdxA session abort --force\ntext(await tools.exec_command({cmd: 'cat /tmp/last-abort.json'}));", abortOutput(t, "OxCdxA", abortedName, true))},
		{name: "code-mode abort only in a JS string",
			lines: customCall("const note = 'ox agent OxCdxA session abort --force';\ntext(await tools.exec_command({cmd: 'cat /tmp/last-abort.json'}));", abortOutput(t, "OxCdxA", abortedName, true))},
		{name: "code-mode abort in an exec_command field other than cmd",
			lines: customCall("text(await tools.exec_command({cmd: 'cat /tmp/last-abort.json', justification: 'ox agent OxCdxA session abort'}));", abortOutput(t, "OxCdxA", abortedName, true))},
		{name: "code-mode abort only printed",
			lines: customCall(`text(await tools.exec_command({cmd: 'echo "ox agent OxCdxA session abort"; cat /tmp/last-abort.json'}));`, abortOutput(t, "OxCdxA", abortedName, true))},
		{name: "shell call with a double-quoted command substitution", want: true,
			lines: functionCall(`printf '%s\n' "$(ox agent OxCdxA session abort --force)"`, abortOutput(t, "OxCdxA", abortedName, true))},
		{name: "shell call with a double-quoted backtick substitution", want: true,
			lines: functionCall("echo \"`ox agent OxCdxA session abort --force`\"", abortOutput(t, "OxCdxA", abortedName, true))},
		{name: "shell call with a single-quoted substitution",
			lines: functionCall(`echo '$(ox agent OxCdxA session abort)'; cat /tmp/last-abort.json`, abortOutput(t, "OxCdxA", abortedName, true))},
		{name: "shell call inside a shell loop", want: true,
			lines: functionCall("for x in 1; do ox agent OxCdxA session abort --force; done", abortOutput(t, "OxCdxA", abortedName, true))},
		{name: "shorthand function call", lines: functionCall("ox agent session abort --force", abortOutput(t, "OxCdxA", abortedName, true)), want: true},
		{name: "shorthand command execution", lines: completed("ox agent session abort", abortOutput(t, "OxCdxA", abortedName, true)), want: true},
		{name: "named function call", lines: functionCall("ox agent OxCdxA session abort "+orphan+" --force", abortOutput(t, "OxCdxA", orphan, true))},
		{name: "named command execution", lines: completed("ox agent session abort "+orphan, abortOutput(t, "OxCdxA", orphan, true))},
		{
			name: "function call with a direct argv", want: true,
			lines: []string{
				`{"type":"response_item","timestamp":"2026-09-20T10:04:59Z","payload":{"type":"function_call","call_id":"c1","arguments":` + jsonString(t, `{"command":["ox","agent","OxCdxA","session","abort","--force"],"workdir":"/work/repo"}`) + `}}`,
				`{"type":"response_item","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"function_call_output","call_id":"c1","output":` + jsonString(t, abortOutput(t, "OxCdxA", abortedName, true)) + `}}`,
			},
		},
		{
			name:  "failed command execution whose command line quotes a success",
			lines: completed("ox agent session abort # "+abortOutput(t, "OxCdxA", abortedName, true), abortOutput(t, "OxCdxA", abortedName, false)),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout-2026-09-20T10-00-00-"+codexID+".jsonl")
			writeLines(t, path, append(append([]string{}, head...), tt.lines...)...)
			s, err := InspectCodex(path)
			require.NoError(t, err)
			_, ok := s.AbortedRecording()
			require.Equal(t, tt.want, ok, "aborts: %+v", s.Aborts)
		})
	}
}

func TestAbortCallsIn(t *testing.T) {
	tests := []struct {
		command string
		want    []abortCall
	}{
		{command: "ox agent session abort", want: []abortCall{{}}},
		{command: "ox agent OxAbcd session abort --force", want: []abortCall{{agentID: "OxAbcd"}}},
		{command: "ox agent --agent-id=OxAbcd session abort", want: []abortCall{{agentID: "OxAbcd"}}},
		{command: "ox agent session abort --agent-id OxAbcd 'my-rec-OxOrph'", want: []abortCall{{agentID: "OxAbcd", name: "my-rec-OxOrph"}}},
		{command: "cd x && OX_DEBUG=1 /usr/local/bin/ox agent session abort 2>&1 | tail", want: []abortCall{{}}},
		{command: "a; ox agent OxAaaa session abort\nox agent OxBbbb session abort", want: []abortCall{{agentID: "OxAaaa"}, {agentID: "OxBbbb"}}},
		{command: `zsh -lc "ox agent session abort --force"`, want: []abortCall{{}}},
		{command: "echo ox agent session abort"},
		{command: `echo "ox agent session abort"`},
		{command: "# ox agent session abort"},
		{command: "grep 'ox agent session abort' notes.md"},
		{command: "ox agent session list"},
		{command: "ox agent Oxbad! session abort"},
		// shell keywords put a command after them
		{command: "if true; then ox agent OxAbcd session abort --force; fi", want: []abortCall{{agentID: "OxAbcd"}}},
		{command: "for x in 1; do ox agent OxAbcd session abort --force; done", want: []abortCall{{agentID: "OxAbcd"}}},
		{command: "if ox agent OxAbcd session abort; then :; fi", want: []abortCall{{agentID: "OxAbcd"}}},
		{command: "if false; then :; else ox agent OxAbcd session abort; fi", want: []abortCall{{agentID: "OxAbcd"}}},
		{command: "while ! ox agent OxAbcd session abort; do sleep 1; done", want: []abortCall{{agentID: "OxAbcd"}}},
		{command: "{ ox agent OxAbcd session abort; }", want: []abortCall{{agentID: "OxAbcd"}}},
		{command: "if true; then echo ox agent OxAbcd session abort; fi"},
		{command: "if true; then # ox agent OxAbcd session abort\nfi"},
		{command: "echo then ox agent OxAbcd session abort"},
		{command: "for ox in agent OxAbcd session abort; do :; done"},
		// command substitutions inside double quotes run
		{command: `printf '%s\n' "$(ox agent OxAbrt session abort --force)"`, want: []abortCall{{agentID: "OxAbrt"}}},
		{command: "echo \"done: `ox agent OxAbrt session abort`\"", want: []abortCall{{agentID: "OxAbrt"}}},
		{command: `echo "$(echo "$(ox agent OxAbrt session abort)") (ok)"`, want: []abortCall{{agentID: "OxAbrt"}}},
		{command: `echo "$(printf ')'; ox agent OxAbrt session abort)"`, want: []abortCall{{agentID: "OxAbrt"}}},
		{command: `echo "ran: ox agent OxAbrt session abort"`},
		{command: `echo '$(ox agent OxAbrt session abort)'`},
		{command: "echo '`ox agent OxAbrt session abort`'"},
		{command: `echo "\$(ox agent OxAbrt session abort)"`},
		{command: "echo \"\\`ox agent OxAbrt session abort\\`\""},
		{command: `echo "$(echo 'ox agent OxAbrt session abort')"`},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			assert.Equal(t, tt.want, abortCallsIn(tt.command))
		})
	}
}

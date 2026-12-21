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

const (
	abortedName    = "2026-10-20T09-00-devon-OxAbrt"
	cdxAbortedName = "2026-10-20T09-00-devon-OxCdxA"
)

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
			lines: []string{marker, prompt, reply, call("toolu_a", "ox agent OxOthr session abort"), result("toolu_a", abortOutput(t, "OxOthr", "2026-10-20T09-00-devon-OxOthr", true))},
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
				`{"type":"response_item","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"function_call_output","call_id":"c1","output":` + jsonString(t, abortOutput(t, "OxCdxA", cdxAbortedName, true)) + `}}`,
			},
			want: true,
		},
		{
			name: "completed command execution",
			lines: []string{
				`{"type":"event_msg","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"item_completed","item":{"type":"CommandExecution","command":["/bin/zsh","-lc","ox agent OxCdxA session abort"],"aggregated_output":` + jsonString(t, abortOutput(t, "OxCdxA", cdxAbortedName, true)) + `}}}`,
			},
			want: true,
		},
		{
			name: "output of a call that was not an abort",
			lines: []string{
				`{"type":"response_item","timestamp":"2026-09-20T10:04:59Z","payload":{"type":"function_call","call_id":"c1","arguments":"{\"command\":[\"cat\",\"abort.json\"]}"}}`,
				`{"type":"response_item","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"function_call_output","call_id":"c1","output":` + jsonString(t, abortOutput(t, "OxCdxA", cdxAbortedName, true)) + `}}`,
			},
		},
		{
			name: "another agent's recording aborted",
			lines: []string{
				`{"type":"event_msg","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"item_completed","item":{"type":"CommandExecution","command":["/bin/zsh","-lc","ox agent OxOthr session abort"],"aggregated_output":` + jsonString(t, abortOutput(t, "OxOthr", "2026-10-20T09-00-devon-OxOthr", true)) + `}}}`,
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
				assert.Equal(t, Abort{AgentID: "OxCdxA", SessionName: cdxAbortedName, At: at}, a)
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
	functionArgs := func(arguments, output string) []string {
		return []string{
			`{"type":"response_item","timestamp":"2026-09-20T10:04:59Z","payload":{"type":"function_call","call_id":"c1","arguments":` + jsonString(t, arguments) + `}}`,
			`{"type":"response_item","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"function_call_output","call_id":"c1","output":` + jsonString(t, output) + `}}`,
		}
	}
	functionCall := func(command, output string) []string {
		return functionArgs(`{"command":["bash","-lc",`+jsonString(t, command)+`],"workdir":"/work/repo"}`, output)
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
	// a custom tool other than code mode's exec takes shell text as its input
	shellCall := func(input, output string) []string {
		return []string{
			`{"type":"response_item","timestamp":"2026-09-20T10:04:59Z","payload":{"type":"custom_tool_call","name":"shell","call_id":"c1","input":` + jsonString(t, input) + `}}`,
			`{"type":"response_item","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"custom_tool_call_output","call_id":"c1","output":` + jsonString(t, output) + `}}`,
		}
	}
	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{name: "tab in command", want: true,
			lines: functionArgs(`{"command":`+jsonString(t, "ox agent OxCdxA session\tabort --force")+`}`, abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "line continuation in cmd", want: true,
			lines: functionArgs(`{"cmd":`+jsonString(t, "ox agent OxCdxA session \\\nabort --force")+`}`, abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "line continuation in a shell argv", want: true,
			lines: functionCall("ox agent OxCdxA session \\\nabort --force", abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "shell input whose comment mentions tools.exec_command(", want: true,
			lines: shellCall("# not tools.exec_command( code\nox agent OxCdxA session abort --force", abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "abort inside a template interpolation", want: true,
			lines: customCall("let r;\n`${r = await tools.exec_command({cmd: 'ox agent OxCdxA session abort --force'})}`;\ntext(r);", abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "abort in a double-quoted substitution with a comment parenthesis", want: true,
			lines: functionCall("printf '%s\\n' \"$( # closing ) comment\nox agent OxCdxA session abort --force\n)\"", abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "shorthand abort with no agent ID in a custom shell call", want: true,
			lines: shellCall("ox agent session abort", abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "a call that never mentions an abort",
			lines: functionCall("cat /tmp/last-abort.json", abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "code-mode exec_command", want: true,
			lines: customCall("text(await tools.exec_command({cmd: 'ox agent OxCdxA session abort --force'}));", abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "code-mode exec_command with a quoted key and escapes", want: true,
			lines: customCall(`const r = await tools.exec_command({"cmd": "cd /work/repo && ox agent session abort \"--force\"", workdir: '/work/repo'});`+"\ntext(r);", abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "code-mode exec_command of a template literal", want: true,
			lines: customCall("text(await tools.exec_command({cmd: `ox agent OxCdxA session abort --force`}));", abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "shell call with a double-quoted command substitution", want: true,
			lines: functionCall(`printf '%s\n' "$(ox agent OxCdxA session abort --force)"`, abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "shell call with a double-quoted backtick substitution", want: true,
			lines: functionCall("echo \"`ox agent OxCdxA session abort --force`\"", abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "shell call inside a shell loop", want: true,
			lines: functionCall("for x in 1; do ox agent OxCdxA session abort --force; done", abortOutput(t, "OxCdxA", cdxAbortedName, true))},
		{name: "shorthand function call", lines: functionCall("ox agent session abort --force", abortOutput(t, "OxCdxA", cdxAbortedName, true)), want: true},
		{name: "shorthand command execution", lines: completed("ox agent session abort", abortOutput(t, "OxCdxA", cdxAbortedName, true)), want: true},
		{name: "named function call", lines: functionCall("ox agent OxCdxA session abort "+orphan+" --force", abortOutput(t, "OxCdxA", orphan, true))},
		{name: "named command execution", lines: completed("ox agent session abort "+orphan, abortOutput(t, "OxCdxA", orphan, true))},
		{
			name: "function call with a direct argv", want: true,
			lines: []string{
				`{"type":"response_item","timestamp":"2026-09-20T10:04:59Z","payload":{"type":"function_call","call_id":"c1","arguments":` + jsonString(t, `{"command":["ox","agent","OxCdxA","session","abort","--force"],"workdir":"/work/repo"}`) + `}}`,
				`{"type":"response_item","timestamp":"2026-09-20T10:05:00Z","payload":{"type":"function_call_output","call_id":"c1","output":` + jsonString(t, abortOutput(t, "OxCdxA", cdxAbortedName, true)) + `}}`,
			},
		},
		{
			name:  "failed command execution whose command line quotes a success",
			lines: completed("ox agent session abort # "+abortOutput(t, "OxCdxA", cdxAbortedName, true), abortOutput(t, "OxCdxA", cdxAbortedName, false)),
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

// A call can name the abort without running it: in a comment, a quoted string
// or another field. Such a call only gets its output read, so what it printed
// decides: ox's saved result for the session's own recording means ox did
// discard it earlier, and nothing else counts.
func TestInspect_AbortNamedButNotRun(t *testing.T) {
	outputs := func(agentID, name string) map[string]struct {
		out  string
		want bool
	} {
		return map[string]struct {
			out  string
			want bool
		}{
			"no result":               {out: "ok"},
			"made-up result":          {out: `{"success":true,"type":"session_abort","agent_id":"` + agentID + `"}`},
			"made-up named result":    {out: `{"success":true,"type":"session_abort","agent_id":"` + agentID + `","session_name":"` + name + `"}`},
			"made-up message":         {out: `{"success":true,"type":"session_abort","agent_id":"` + agentID + `","session_name":"` + name + `","message":"unrelated"}`},
			"saved failure":           {out: abortOutput(t, agentID, name, false)},
			"another agent's result":  {out: abortOutput(t, "OxOthr", "2026-10-20T09-00-devon-OxOthr", true)},
			"its own saved ox result": {out: abortOutput(t, agentID, name, true), want: true},
			"its own saved ox result with a draft removed": {
				out:  strings.Replace(abortOutput(t, agentID, name, true), `discarded"`, `discarded; published draft placeholder removed from the ledger"`, 1),
				want: true,
			},
		}
	}

	marker := claudeLine("attachment", `,"attachment":{"type":"hook_success","hookEvent":"SessionStart","content":"<session-context agent_id=\"OxAbrt\" recording=\"true\" url=\"`+sesURL+`\">"}`)
	for name, command := range map[string]string{
		"shell comment":              "cat /tmp/last-abort.json # ox agent session abort",
		"printed":                    `printf '%s\n' "ox agent session abort" && cat /tmp/last-abort.json`,
		"single-quoted substitution": `echo '$(ox agent OxAbrt session abort)' && cat /tmp/last-abort.json`,
		"printed in double quotes":   `echo "ox agent OxAbrt session abort" && cat /tmp/last-abort.json`,
	} {
		for kind, o := range outputs("OxAbrt", abortedName) {
			t.Run("claude/"+name+"/"+kind, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "-work-repo", claudeID+".jsonl")
				writeLines(t, path, marker,
					claudeLine("user", `,"message":{"content":"what did the last abort print?"}`),
					claudeLine("assistant", `,"message":{"content":[{"type":"tool_use","id":"toolu_a","input":{"command":`+jsonString(t, command)+`}}]}`),
					`{"type":"user","sessionId":"`+claudeID+`","timestamp":"2026-09-12T14:30:00Z","cwd":"/work/repo","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_a","content":`+jsonString(t, o.out)+`}]}}`)
				s, err := InspectClaude(path)
				require.NoError(t, err)
				_, ok := s.AbortedRecording()
				assert.Equal(t, o.want, ok, "aborts: %+v", s.Aborts)
			})
		}
	}

	functionCall := func(command string) string {
		return `{"type":"function_call","call_id":"c1","arguments":` + jsonString(t, `{"command":["bash","-lc",`+jsonString(t, command)+`],"workdir":"/work/repo"}`) + `}`
	}
	codeMode := func(input string) string {
		return `{"type":"custom_tool_call","name":"exec","call_id":"c1","input":` + jsonString(t, input) + `}`
	}
	prime := `<ox-prime><session-context agent_id=\"OxCdxA\" recording=\"true\" url=\"` + sesURL + `\"></ox-prime>`
	for name, call := range map[string]string{
		"single-quoted substitution": functionCall(`echo '$(ox agent OxCdxA session abort)'; cat /tmp/last-abort.json`),
		"code-mode comment":          codeMode("// ox agent OxCdxA session abort --force\ntext(await tools.exec_command({cmd: 'cat /tmp/last-abort.json'}));"),
		"code-mode string":           codeMode("const note = 'ox agent OxCdxA session abort --force';\ntext(await tools.exec_command({cmd: 'cat /tmp/last-abort.json'}));"),
		"code-mode field not cmd":    codeMode("text(await tools.exec_command({cmd: 'cat /tmp/last-abort.json', justification: 'ox agent OxCdxA session abort'}));"),
		"code-mode printed":          codeMode(`text(await tools.exec_command({cmd: 'echo "ox agent OxCdxA session abort"; cat /tmp/last-abort.json'}));`),
	} {
		for kind, o := range outputs("OxCdxA", cdxAbortedName) {
			t.Run("codex/"+name+"/"+kind, func(t *testing.T) {
				output := `{"type":"function_call_output","call_id":"c1","output":` + jsonString(t, o.out) + `}`
				if strings.Contains(call, "custom_tool_call") {
					output = strings.Replace(output, "function_call_output", "custom_tool_call_output", 1)
				}
				path := filepath.Join(t.TempDir(), "rollout-2026-09-20T10-00-00-"+codexID+".jsonl")
				writeLines(t, path,
					codexHeader(codexID, `"cli"`),
					`{"type":"response_item","timestamp":"2026-09-20T10:00:03Z","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"`+prime+`"}]}}`,
					`{"type":"response_item","timestamp":"2026-09-20T10:00:04Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"draft the memo"}]}}`,
					`{"type":"response_item","timestamp":"2026-09-20T10:04:59Z","payload":`+call+`}`,
					`{"type":"response_item","timestamp":"2026-09-20T10:05:00Z","payload":`+output+`}`)
				s, err := InspectCodex(path)
				require.NoError(t, err)
				_, ok := s.AbortedRecording()
				assert.Equal(t, o.want, ok, "aborts: %+v", s.Aborts)
			})
		}
	}
}

// abortRan is only a gate on whose output to read; the proof of an abort is
// ox's own result. It must match every form a call can take, and must not
// match a call that has nothing to do with aborting.
func TestAbortRan(t *testing.T) {
	tests := []struct {
		call string
		want bool
	}{
		{"ox agent OxAbrt session abort --force", true},
		{"ox agent session abort", true},
		{"cd /work/repo && ox agent session abort && echo done", true},
		{`bash -c 'ox agent session abort --force' 2>&1`, true},
		{"ox agent OxAbrt \\\n  session abort", true},
		{`{"command":["ox","agent","OxAbrt","session","abort"]}`, true},
		{`text(await tools.exec_command({cmd: 'ox agent OxAbrt session abort'}));`, true},
		{`printf '%s\n' "$( # closing ) comment\nox agent OxAbrt session abort --force\n)"`, true},
		{"ox agent OxAbrt session list", false},
		{"cat abort.json", false},
		{"ox agent prime", false},
		{"cat extensions/skills/ox-cli-session-abort/SKILL.md", false},
	}
	for _, tt := range tests {
		t.Run(tt.call, func(t *testing.T) {
			assert.Equal(t, tt.want, abortRan.MatchString(tt.call))
		})
	}
}

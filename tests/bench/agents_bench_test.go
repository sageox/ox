//go:build unix

package bench

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// agent is how one AI coworker's sessions reach ox: the command its
// SessionStart hook runs, and the transcript it writes in its own format,
// which PostToolUse reads through that agent's adapter. Each adapter parses
// its own format, so each agent is measured on its own.
type agent struct {
	name     string   // AGENT_ENV, as the agent's installed hooks set it
	start    []string // ox arguments of the agent's SessionStart hook
	toolName string   // tool_name in its PostToolUse hook input
	// transcript is the file the agent writes the session to.
	transcript func(home, cwd, sessionID string) string
	// header is what the agent writes when the session starts; may be nil.
	header func(sessionID, cwd string) []map[string]any
	// toolCall is what the agent writes for its nth tool call, which printed output.
	toolCall func(n int, sessionID, cwd, output string) []map[string]any
}

var agents = []agent{
	{
		name:     "claude-code",
		start:    []string{"agent", "prime", "--agent", "claude-code"}, // the plugin's SessionStart hook
		toolName: "Bash",
		transcript: func(home, cwd, sessionID string) string {
			// ~/.claude/projects/<project path, / and _ as ->/<session>.jsonl
			return filepath.Join(home, ".claude", "projects", strings.NewReplacer("/", "-", "_", "-").Replace(cwd), sessionID+".jsonl")
		},
		toolCall: func(n int, sessionID, cwd, output string) []map[string]any {
			toolID := fmt.Sprintf("toolu_bench_%06d", n)
			lines := []map[string]any{
				{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "text", "text": fmt.Sprintf("Running the tests, step %d.", n)},
					map[string]any{"type": "tool_use", "id": toolID, "name": "Bash", "input": map[string]string{"command": "go test ./..."}},
				}}},
				{"type": "user", "message": map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": toolID, "content": output},
				}}},
			}
			for i, line := range lines {
				line["uuid"] = fmt.Sprintf("bench-%06d-%d", n, i)
				line["sessionId"] = sessionID
				line["cwd"] = cwd
			}
			return lines
		},
	},
	{
		// Shapes from cmd/ox-adapter-codex/testdata/session-real.jsonl.
		name:     "codex",
		start:    []string{"agent", "hook", "SessionStart"}, // ox-adapter-codex installs every hook this way
		toolName: "exec_command",
		transcript: func(home, _, sessionID string) string {
			// any .jsonl under ~/.codex/sessions whose session_meta names the session
			return filepath.Join(home, ".codex", "sessions", "rollout-bench-"+sessionID+".jsonl")
		},
		header: func(sessionID, cwd string) []map[string]any {
			return []map[string]any{{"type": "session_meta", "payload": map[string]any{
				"id": sessionID, "cwd": cwd, "originator": "codex_exec", "cli_version": "0.118.0",
				"source": "exec", "model_provider": "openai",
			}}}
		},
		toolCall: func(n int, _, cwd, output string) []map[string]any {
			callID := fmt.Sprintf("call_bench_%06d", n)
			args, _ := json.Marshal(map[string]string{"cmd": "go test ./...", "workdir": cwd})
			return []map[string]any{
				{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": []any{
					map[string]any{"type": "output_text", "text": fmt.Sprintf("Running the tests, step %d.", n)},
				}}},
				{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "exec_command", "arguments": string(args), "call_id": callID}},
				{"type": "response_item", "payload": map[string]any{"type": "function_call_output", "call_id": callID, "output": "Command: /bin/zsh -lc 'go test ./...'\nOutput:\n" + output}},
			}
		},
	},
}

// hookInput is the JSON an agent's hook reads on stdin.
func hookInput(a agent, event, sessionID, transcript, cwd string) string {
	in := map[string]string{"session_id": sessionID, "hook_event_name": event, "transcript_path": transcript, "cwd": cwd}
	if event == "SessionStart" {
		in["source"] = "startup"
	} else {
		in["tool_name"] = a.toolName
	}
	data, _ := json.Marshal(in)
	return string(data)
}

// agentSandbox is a seeded project whose hooks run as the agent's do.
func agentSandbox(tb testing.TB, a agent) (*sandbox, string, error) {
	s, err := seededSandbox(tb)
	if err != nil {
		return nil, "", err
	}
	// Without its adapter, a session falls through to the generic adapter,
	// which never parses the agent's transcript.
	adapter := filepath.Join(filepath.Dir(s.bin), "ox-adapter-"+a.name)
	if _, err := os.Stat(adapter); err != nil {
		return nil, "", fmt.Errorf("%s: %s must sit beside ox: %w", a.name, filepath.Base(adapter), err)
	}
	s.env = append(s.env, "AGENT_ENV="+a.name) // the last value of a key wins
	cwd, err := filepath.EvalSymlinks(s.dir)
	return s, cwd, err
}

// transcript is one session's transcript file, written as its agent writes it.
type transcript struct {
	path string
	next time.Time // timestamp of the next line
}

func newTranscript(a agent, home, cwd, sessionID string) (*transcript, error) {
	t := &transcript{path: a.transcript(home, cwd, sessionID), next: time.Now()}
	if err := os.MkdirAll(filepath.Dir(t.path), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(t.path, nil, 0o600); err != nil {
		return nil, err
	}
	if a.header == nil {
		return t, nil
	}
	return t, t.write(a.header(sessionID, cwd))
}

// write appends lines, each stamped a millisecond after the last.
func (t *transcript) write(lines []map[string]any) error {
	var buf bytes.Buffer
	for _, line := range lines {
		line["timestamp"] = t.next.UTC().Format(time.RFC3339Nano)
		t.next = t.next.Add(time.Millisecond)
		data, _ := json.Marshal(line)
		buf.Write(append(data, '\n'))
	}
	f, err := os.OpenFile(t.path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// BenchmarkSessionStart runs each agent's SessionStart hook for a new
// session in a project that has had one before: prime's team context and the
// start of a recording, what an AI coworker waits on before its first turn.
func BenchmarkSessionStart(b *testing.B) {
	const earlier, id = "0198fde5-0000-7000-9000-00000000be0a", "0198fde5-0000-7000-9000-00000000be0b"
	for _, a := range agents {
		b.Run("agent="+a.name, func(b *testing.B) {
			b.ResetTimer()
			var rss int64
			for range b.N {
				// Each measured start gets a freshly seeded project with one
				// earlier session. In a shared project every start leaves an
				// agent and a recording the next one reads, so later starts
				// would do more work; the first start in a project does
				// one-time setup that later ones skip.
				b.StopTimer()
				s, cwd, err := agentSandbox(b, a)
				if err != nil {
					b.Fatal(err)
				}
				for _, sessionID := range []string{earlier, id} {
					if _, err := newTranscript(a, s.home, cwd, sessionID); err != nil {
						b.Fatal(err)
					}
				}
				first := a.transcript(s.home, cwd, earlier)
				if _, err := s.call(b, hookInput(a, "SessionStart", earlier, first, cwd), a.start...); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				r := s.run(b, hookInput(a, "SessionStart", id, a.transcript(s.home, cwd, id), cwd), a.start...)
				b.StopTimer()
				// A start that delivered no context or started no recording
				// skipped work; fail instead of reporting a speedup.
				if !strings.Contains(r.stdout, "ox-prime") {
					b.Fatalf("%s SessionStart printed no ox-prime context:\n%s", a.name, r.stdout)
				}
				if _, err := recordingFor(s.home, id); err != nil {
					b.Fatalf("%s SessionStart: %v", a.name, err)
				}
				s.remove()
				rss += r.rss
				b.StartTimer()
			}
			reportPeakRSS(b, rss)
		})
	}
}

// longSessionToolCalls is how many tool calls a long session has captured
// before it is measured: about 3 MB of transcript.
const longSessionToolCalls = 1000

// longSession is a recording session that has captured a long transcript.
type longSession struct {
	*sandbox
	agent      agent
	id, cwd    string
	transcript *transcript
	raw        string // the recording's raw.jsonl
	calls      int
}

var longSessions = func() map[string]*lazy[*longSession] {
	fixtures := map[string]*lazy[*longSession]{}
	for _, a := range agents {
		fixtures[a.name] = &lazy[*longSession]{build: func(tb testing.TB) (*longSession, error) { return newLongSession(tb, a) }}
	}
	return fixtures
}()

func newLongSession(tb testing.TB, a agent) (*longSession, error) {
	s, cwd, err := agentSandbox(tb, a)
	if err != nil {
		return nil, err
	}
	ls := &longSession{sandbox: s, agent: a, id: "0198fde5-0000-7000-9000-00000000be0c", cwd: cwd}
	if ls.transcript, err = newTranscript(a, s.home, cwd, ls.id); err != nil {
		return nil, err
	}
	if _, err := s.call(tb, hookInput(a, "SessionStart", ls.id, ls.transcript.path, cwd), a.start...); err != nil {
		return nil, err
	}
	recording, err := recordingFor(s.home, ls.id)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", a.name, err)
	}
	ls.raw = filepath.Join(recording, "raw.jsonl")

	// Lines count only once they are newer than the recording's start.
	ls.transcript.next = time.Now().Add(time.Second)
	for range longSessionToolCalls {
		if err := ls.appendToolCall(); err != nil {
			return nil, err
		}
	}
	if _, err := s.call(tb, ls.hookInput(), "agent", "hook", "PostToolUse"); err != nil {
		return nil, err
	}
	if n, err := lineCount(ls.raw); err != nil || n < longSessionToolCalls {
		return nil, fmt.Errorf("%s: the recording captured %d lines of %d tool calls (%v)", a.name, n, longSessionToolCalls, err)
	}
	return ls, nil
}

func (ls *longSession) hookInput() string {
	return hookInput(ls.agent, "PostToolUse", ls.id, ls.transcript.path, ls.cwd)
}

// appendToolCall writes one tool call to the transcript as the agent does.
// Each output is distinct, as real ones are, so no scan of an earlier output
// can be reused.
func (ls *longSession) appendToolCall() error {
	ls.calls++
	var output strings.Builder
	for line := range 30 {
		fmt.Fprintf(&output, "ok   github.com/acme/upload/internal/pkg%d/file%d_%d.go  0.%ds\n", line, ls.calls, line, line%10)
	}
	return ls.transcript.write(ls.agent.toolCall(ls.calls, ls.id, ls.cwd, output.String()))
}

func lineCount(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return bytes.Count(data, []byte("\n")), nil
}

// BenchmarkHookPostToolUse_LongSession runs the hook each agent calls after
// every tool call, in a session that has already captured 1,000 tool calls.
// Each call appends one tool call to the agent's transcript and the hook
// captures it: what a long session pays per tool call.
func BenchmarkHookPostToolUse_LongSession(b *testing.B) {
	for _, a := range agents {
		b.Run("agent="+a.name, func(b *testing.B) {
			ls := longSessions[a.name].get(b)
			before, err := lineCount(ls.raw)
			if err != nil {
				b.Fatal(err)
			}
			input := ls.hookInput()
			b.ResetTimer()
			var rss int64
			for range b.N {
				b.StopTimer()
				if err := ls.appendToolCall(); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				rss += ls.run(b, input, "agent", "hook", "PostToolUse").rss
			}
			b.StopTimer()
			// A hook that stopped capturing would be fast; fail instead.
			after, err := lineCount(ls.raw)
			if err != nil {
				b.Fatal(err)
			}
			if after-before < b.N {
				b.Fatalf("captured %d lines for %d tool calls", after-before, b.N)
			}
			reportPeakRSS(b, rss)
		})
	}
}

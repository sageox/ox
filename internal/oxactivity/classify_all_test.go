package oxactivity

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Made-up conversation ids.
const (
	cnvA = "cnv_01a20000-0000-7000-8000-000000000001"
	cnvB = "cnv_01a20000-0000-7000-8000-000000000002"
)

// summarize renders activities as "command[ref]" for compact comparison.
func summarize(acts []Activity) []string {
	var out []string
	for _, a := range acts {
		s := a.Command
		if a.Ref != "" {
			s += "[" + a.Ref + "]"
		}
		out = append(out, s)
	}
	return out
}

// --- F. Every ox call in a shell line ---
// Failure prevented: a line that does anything before its ox call
// (`date; ox conversation show …`), or reads several items in a loop, counts
// nothing on the status line, so the AI coworker's reads of team context are
// invisible.
func TestClassifyCommandAll_EveryOxCallInTheLine(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		command string
		want    []string
	}{
		{"leading non-ox command, fallback skipped",
			"date; ox conversation show " + cnvA + " --json 2>&1 || ox conversation --help",
			[]string{"conversation show[" + cnvA + "]"}},
		{"several non-ox commands then a piped ox query",
			`ls -la /some/dir; echo "---"; ox query "auth plan" --json 2>&1 | head -c 4000`,
			[]string{"query"}},
		{"&& separators", "git status && ox plan view auth-plan && ox murmur list",
			[]string{"plan view[auth-plan]", "murmur list"}},
		{"newline separators", "echo hi\nox plan view plan-a\nox plan view plan-b",
			[]string{"plan view[plan-a]", "plan view[plan-b]"}},
		{"; separators", "ox plan view plan-a; ox plan view plan-b",
			[]string{"plan view[plan-a]", "plan view[plan-b]"}},
		{"|| fallback ox call skipped", "ox plan view plan-a || ox plan view plan-b",
			[]string{"plan view[plan-a]"}},
		{"|| fallback after non-ox is still a fallback", "test -f x || ox plan view plan-b", nil},
		{"|| fallback across a newline", "ox plan view plan-a ||\n  ox plan view plan-b",
			[]string{"plan view[plan-a]"}},
		{"command after the fallback runs again", "ox plan view plan-a || true; ox plan view plan-b",
			[]string{"plan view[plan-a]", "plan view[plan-b]"}},
		{"for loop with line continuations",
			"for id in \\\n  " + cnvA + " \\\n  " + cnvB + "; do\n  echo \"=== $id ===\"\n  ox conversation show \"$id\" --json 2>&1\ndone",
			[]string{"conversation show[" + cnvA + "]", "conversation show[" + cnvB + "]"}},
		{"for loop on one line, ${NAME} form", `for p in plan-a plan-b plan-c; do ox plan view "${p}"; done`,
			[]string{"plan view[plan-a]", "plan view[plan-b]", "plan view[plan-c]"}},
		{"do on its own line", "for p in plan-a plan-b\ndo\n  ox plan view $p\ndone",
			[]string{"plan view[plan-a]", "plan view[plan-b]"}},
		{"ox call in loop not naming the var runs once", "for p in a b c; do ox murmur list; done",
			[]string{"murmur list"}},
		{"var as part of a word is not expanded", "for p in a b; do ox plan view plan-$p; done",
			[]string{"plan view"}},
		{"after done the loop var is gone", "for p in a b; do echo $p; done; ox plan view $p",
			[]string{"plan view"}},
		{"non-literal loop words are not expanded", `for id in $(cat ids.txt); do ox conversation show "$id"; done`,
			[]string{"conversation show"}},
		{"unresolved variable never becomes a ref", `ox conversation show "$id"; ox plan view ${slug}`,
			[]string{"conversation show", "plan view"}},
		{"quoted ox inside echo is not a call", `echo "ox query auth"; echo ox plan view p`, nil},
		{"if condition", "if ox status; then ox plan view plan-a; fi",
			[]string{"status", "plan view[plan-a]"}},
		{"negation, time and braces", "! ox doctor; time ox murmur list; { ox plan view plan-b; }",
			[]string{"doctor", "murmur list", "plan view[plan-b]"}},
		{"else branch is an alternative, like ||", "if test -f x; then ox plan view plan-a; else ox plan view plan-b; fi",
			[]string{"plan view[plan-a]"}},
		{"elif condition and branches are alternatives", "if a; then ox plan view plan-a; elif ox status; then ox plan view plan-b; else ox plan view plan-c; fi; ox murmur list",
			[]string{"plan view[plan-a]", "murmur list"}},
		{"nested if inside else stays skipped", "if a; then :; else if b; then ox plan view plan-a; fi; ox plan view plan-b; fi; ox plan view plan-c",
			[]string{"plan view[plan-c]"}},
		{"nested if inside then", "if a; then if b; then ox plan view plan-a; else ox plan view plan-b; fi; ox plan view plan-c; fi",
			[]string{"plan view[plan-a]", "plan view[plan-c]"}},
		{"here-document body is data", "cat >README.md <<'EOF'\nox plan view plan-a\nEOF\nox plan view plan-b",
			[]string{"plan view[plan-b]"}},
		{"here-document with <<- and tab-indented delimiter", "cat <<-EOF >x\n\tox plan view plan-a\n\tEOF\nox plan view plan-b",
			[]string{"plan view[plan-b]"}},
		{"two here-documents on one line", "cat <<A <<\"B\"\nox plan view plan-a\nA\nox plan view plan-b\nB\nox plan view plan-c",
			[]string{"plan view[plan-c]"}},
		{"here-document delimiter with an adjacent redirection", "cat <<EOF>/dev/null\nox plan view plan-a\nEOF\nox plan view plan-b",
			[]string{"plan view[plan-b]"}},
		{"here-document with a quoted leading dash", "cat <<\"-EOF\"\nox plan view plan-a\n-EOF\nox plan view plan-b",
			[]string{"plan view[plan-b]"}},
		{"here-document with an empty quoted delimiter", "cat <<''\nox plan view plan-a\n\nox plan view plan-b",
			[]string{"plan view[plan-b]"}},
		{"unterminated here-document swallows the rest", "cat <<EOF\nox plan view plan-a", nil},
		{"here-string is not a here-document", "cat <<< hi\nox plan view plan-a",
			[]string{"plan view[plan-a]"}},
		{"<<EOF in a comment is not a here-document", "# Use <<EOF for a multiline example\nox plan view plan-a",
			[]string{"plan view[plan-a]"}},
		{"trailing comment is not arguments", "ox plan view plan-a # then ox plan view plan-b <<EOF\nox plan view plan-c",
			[]string{"plan view[plan-a]", "plan view[plan-c]"}},
		{"quoted or mid-word # is not a comment", "echo '#' a#b; ox plan view plan-a",
			[]string{"plan view[plan-a]"}},
		{"real here-document after a comment line", "# notes\ncat <<EOF\nox plan view plan-a\nEOF\nox plan view plan-b",
			[]string{"plan view[plan-b]"}},
		{"loop calls in iteration order", `for id in A B; do ox conversation show "$id"; ox conversation transcript "$id"; done`,
			[]string{"conversation show[A]", "conversation transcript[A]", "conversation show[B]", "conversation transcript[B]"}},
		{"loop body call without the var runs in the first iteration only", "for p in a b; do ox murmur list; ox plan view $p; done",
			[]string{"murmur list", "plan view[a]", "plan view[b]"}},
		{"an inner while's done does not close the outer for", `for p in a b; do while false; do :; done; ox plan view "$p"; done`,
			[]string{"plan view[a]", "plan view[b]"}},
		{"a nested loop's call is not expanded with the outer words", `for p in a b; do for p in c d; do ox plan view "$p"; done; done`,
			[]string{"plan view"}},
		{"unclosed loop still expands", "for p in a b; do ox plan view $p",
			[]string{"plan view[a]", "plan view[b]"}},
		{"while body", "while true; do ox murmur list; done", []string{"murmur list"}},
		{"keywords then assignments", "if OX_X=1 ox plan view plan-a; then :; fi", []string{"plan view[plan-a]"}},
		{"ox in a pipe tail stays dropped", "cat ids | ox query auth", nil},
		{"command substitution stays literal", `echo "$(ox query auth)"`, nil},
		{"plumbing is still not an activity", "date; ox agent OxAb12 heartbeat", nil},
		{"no ox at all", "ls -la && git status", nil},
		{"empty line", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, summarize(ClassifyCommandAll(tt.command)))
		})
	}
}

// TestClassifyCommandAll_Caps bounds one line's expansion.
// Failure prevented: a loop over hundreds of words (or a generated line)
// floods the status-line state and the usage trace from one tool call.
func TestClassifyCommandAll_Caps(t *testing.T) {
	t.Parallel()

	words := make([]string, 40)
	for i := range words {
		words[i] = fmt.Sprintf("plan-%02d", i)
	}
	loop := "for p in " + strings.Join(words, " ") + "; do ox plan view $p; done"
	got := ClassifyCommandAll(loop)
	require.Len(t, got, maxLoopWords)
	assert.Equal(t, "plan-00", got[0].Ref)
	assert.Equal(t, fmt.Sprintf("plan-%02d", maxLoopWords-1), got[maxLoopWords-1].Ref)

	calls := make([]string, 70)
	for i := range calls {
		calls[i] = fmt.Sprintf("ox plan view plan-%02d", i)
	}
	assert.Len(t, ClassifyCommandAll(strings.Join(calls, "; ")), maxActivitiesPerLine)

	// Two loops of 32 words each, then more: the line total still caps.
	two := loop + "; " + loop + "; ox murmur list"
	assert.Len(t, ClassifyCommandAll(two), maxActivitiesPerLine)
}

// TestClassifyCommandAll_SingleCallMatchesClassify keeps the two classifiers
// in step for the common case. Failure prevented: the status line and the
// flow/digest callers of ClassifyCommand label the same one-call line
// differently.
func TestClassifyCommandAll_SingleCallMatchesClassify(t *testing.T) {
	t.Parallel()

	for _, cmd := range []string{
		"ox agent prime",
		`cd /repo && OX_X=1 ox query "auth" 2>&1 | head`,
		"ox conversation show " + cnvA + " --json",
		"ox plan view auth-plan",
		"ox agent OxAb12 murmur list",
		`ox murmur --topic=wip "refactoring auth"`,
		"ox code search Foo",
		"ox doctor",
		"env FOO=1 ox status",
	} {
		t.Run(cmd, func(t *testing.T) {
			t.Parallel()
			want, ok := ClassifyCommand(cmd)
			require.True(t, ok)
			assert.Equal(t, []Activity{want}, ClassifyCommandAll(cmd))
		})
	}
}

// TestClassifyCommand_StillNeedsOxFirst pins Classify's contract.
// Failure prevented: the pre-tool flow start, the Codex flow notice and the
// usage build — which rely on "the first real command is ox" — start
// crediting lines where ox is not what ran first.
func TestClassifyCommand_StillNeedsOxFirst(t *testing.T) {
	t.Parallel()

	for _, cmd := range []string{
		"date; ox conversation show " + cnvA,
		"ls && ox plan view auth-plan",
		"if ox status; then :; fi",
		"for p in a b; do ox plan view $p; done",
		"true || ox plan view auth-plan",
	} {
		t.Run(cmd, func(t *testing.T) {
			t.Parallel()
			_, ok := ClassifyCommand(cmd)
			assert.False(t, ok)
			_, ok = Classify("Bash", bashInput(cmd))
			assert.False(t, ok)
		})
	}

	// The first call still wins when ox does come first.
	act, ok := ClassifyCommand("ox plan view plan-a || ox plan view plan-b")
	require.True(t, ok)
	assert.Equal(t, "plan-a", act.Ref)
}

// TestRefs_RejectUnresolvedVariables pins that a shell variable left literal
// can never be counted as an item. Failure prevented: `$id` counted as one
// discussion for every loop the classifier could not expand.
func TestRefs_RejectUnresolvedVariables(t *testing.T) {
	t.Parallel()

	for _, v := range []string{"$id", "${id}", `"$id"`, "$(cat ids)"} {
		assert.Empty(t, itemRef(v), v)
		assert.Empty(t, planRef(v), v)
	}
}

// TestClassifyAll_ToolShapes covers the tool-call entry point.
// Failure prevented: an Antigravity run_command, or a SageOx MCP tool, is
// dropped by the multi-call path that the PostToolUse hook now uses.
func TestClassifyAll_ToolShapes(t *testing.T) {
	t.Parallel()

	agyLoop, err := json.Marshal(map[string]any{
		"CommandLine":       "for id in " + cnvA + " " + cnvB + "; do ox conversation show $id; done",
		"WaitMsBeforeAsync": 500,
	})
	require.NoError(t, err)

	tests := []struct {
		name  string
		tool  string
		input string
		want  []string
	}{
		{"agy loop", "run_command", string(agyLoop),
			[]string{"conversation show[" + cnvA + "]", "conversation show[" + cnvB + "]"}},
		{"agy json literal", "run_command", `{"CommandLine":"\"date; ox plan view auth-plan\""}`,
			[]string{"plan view[auth-plan]"}},
		{"codex direct argv: ; in a word is not a separator", "local_shell", `{"command":["ox","plan","view","a;ox plan view b"]}`,
			[]string{"plan view"}},
		{"codex shell-wrapper argv is shell source", "shell", `{"command":["bash","-lc","ox plan view a # note\nox plan view b"]}`,
			[]string{"plan view[a]", "plan view[b]"}},
		{"sageox mcp", "mcp__claude_ai_sageox__GetPlan", `{"plan_id":"auth-plan"}`, []string{"mcp GetPlan[auth-plan]"}},
		{"other vendor mcp", "mcp__github__get_issue", `{}`, nil},
		{"non-shell tool", "Read", `{"command":"ox plan view auth-plan"}`, nil},
		{"malformed input", "Bash", `{"command":`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, summarize(ClassifyAll(tt.tool, json.RawMessage(tt.input))))
		})
	}
}

// TestClassifyAll_DirectArgvWordsAreLiteral pins that a direct argv word is
// one argument, never shell syntax. Failure prevented: Codex's
// {"command":["ox","query","#2340"]} is recorded with an empty query because
// the joined line read "#2340" as a comment.
func TestClassifyAll_DirectArgvWordsAreLiteral(t *testing.T) {
	t.Parallel()

	for _, q := range []string{"#2340", "a b", "it's", `say "hi"`, "x|y", "$HOME"} {
		input, err := json.Marshal(map[string]any{"command": []string{"ox", "query", q, "--json"}})
		require.NoError(t, err)
		acts := ClassifyAll("local_shell", input)
		require.Len(t, acts, 1, q)
		assert.Equal(t, q, acts[0].Query)
		act, ok := Classify("local_shell", input)
		require.True(t, ok, q)
		assert.Equal(t, q, act.Query)
	}
}

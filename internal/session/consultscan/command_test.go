package consultscan

import (
	"reflect"
	"testing"
)

// TestLexShell pins the shell-word split the `ox` call matcher relies on:
// quotes are removed but keep spaces inside one word, backslashes escape, and
// every separator is its own word. Failure prevented: an argument split or
// joined wrongly, so a re-open of a surfaced item is missed or misattributed.
func TestLexShell(t *testing.T) {
	tests := []struct {
		cmd  string
		want []string
	}{
		{`ox query "a b"`, []string{"ox", "query", "a b"}},
		{`ox query 'it''s'`, []string{"ox", "query", "its"}},
		{`ox query "say \"hi\""`, []string{"ox", "query", `say "hi"`}},
		{`ox query a\ b`, []string{"ox", "query", "a b"}},
		{`a&&b||c;d|e&f`, []string{"a", "&&", "b", "||", "c", ";", "d", "|", "e", "&", "f"}},
		{"a\nb", []string{"a", "\n", "b"}},
		{`ox query "unterminated`, []string{"ox", "query", "unterminated"}},
		{`trailing\`, []string{`trailing\`}},
		{"  \t ", nil},
	}
	for _, tt := range tests {
		t.Run(tt.cmd, func(t *testing.T) {
			var got []string
			for _, w := range lexShell(tt.cmd) {
				got = append(got, w.text)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("lexShell(%q) = %q, want %q", tt.cmd, got, tt.want)
			}
		})
	}
}

// TestFindOxCall covers the prefix matcher's boundaries directly.
func TestFindOxCall(t *testing.T) {
	tests := []struct {
		name, cmd, prefix string
		ok                bool
		args              []string
	}{
		{"plain", "ox plan view slug --json", "ox plan view", true, []string{"slug", "--json"}},
		{"cut at separator", "ox plan view slug | head", "ox plan view", true, []string{"slug"}},
		{"second call in chain", "ox status; ox plan view slug", "ox plan view", true, []string{"slug"}},
		{"agent id skipped once", "ox agent Ox1 team-ctx x", "ox agent team-ctx", true, []string{"x"}},
		{"two tokens between agent and subcommand", "ox agent Ox1 Ox2 team-ctx x", "ox agent team-ctx", false, nil},
		{"flag is not an agent id", "ox agent --json team-ctx", "ox agent team-ctx", false, nil},
		{"separator inside subcommand", "ox plan && view", "ox plan view", false, nil},
		{"command ends early", "ox plan", "ox plan view", false, nil},
		{"ox as an echo argument is not a call", "echo ox query auth", "ox query", false, nil},
		{"ox as a later argument is not a call", "printf '%s' x ox plan view slug", "ox plan view", false, nil},
		{"argument ox skipped, real call after separator found", "echo ox plan view a && ox plan view b", "ox plan view", true, []string{"b"}},
		{"after keywords and assignments", "if OX_X=1 env ox plan view slug; then :; fi", "ox plan view", true, []string{"slug"}},
		{"after a continued && line", "pwd && \\\n  ox query auth", "ox query", true, []string{"auth"}},
		{"continuation between ox and its subcommand", "ox \\\n  query auth", "ox query", true, []string{"auth"}},
		{"after a leading redirection", "</dev/null ox query auth", "ox query", true, []string{"auth"}},
		{"after a spaced leading redirection", "2> err.log ox query auth", "ox query", true, []string{"auth"}},
		{"after the command builtin", "command ox query auth", "ox query", true, []string{"auth"}},
		{"command -v does not run ox", "command -v ox query auth", "ox query", false, nil},
		{"after an fd-duplicating redirection", "2>&1 ox query auth", "ox query", true, []string{"auth"}},
		{"after a numeric filename redirection", ">1 ox query auth", "ox query", true, []string{"auth"}},
		{"here-document body is not a call", "cat <<'EOF' >example.sh\ncommand ox query auth\nEOF", "ox query", false, nil},
		{"call after a here-document", "cat <<-EOF\n\tox query a\n\tEOF\nox query b", "ox query", true, []string{"b"}},
		{"here-string is not a here-document", "cat <<<x\nox query b", "ox query", true, []string{"b"}},
		{"here-document delimiter with an adjacent redirection", "cat <<EOF>/dev/null\ntext\nEOF\nox query auth", "ox query", true, []string{"auth"}},
		{"here-document with a quoted leading dash", "cat <<\"-EOF\"\nox query a\n-EOF\nox query b", "ox query", true, []string{"b"}},
		{"here-document with an empty quoted delimiter", "cat <<''\nox query a\n\nox query b", "ox query", true, []string{"b"}},
		{"bare << then a delimiter with a redirection", "cat << EOF>/dev/null\nox query a\nEOF\nox query b", "ox query", true, []string{"b"}},
		{"after a path-qualified binary", "./bin/ox plan view slug", "ox plan view", true, []string{"slug"}},
		{"prefix not starting with ox", "git log", "git log", false, nil},
		{"empty prefix", "ox", "", false, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			call, ok := findOxCall(tt.cmd, tt.prefix)
			if ok != tt.ok {
				t.Fatalf("ok = %v, want %v", ok, tt.ok)
			}
			var got []string
			for _, a := range call.args {
				got = append(got, a.text)
			}
			if !reflect.DeepEqual(got, tt.args) {
				t.Errorf("args = %q, want %q", got, tt.args)
			}
		})
	}
}

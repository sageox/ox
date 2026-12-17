package consultscan

import (
	"path/filepath"
	"strings"
)

// This file finds an `ox` invocation inside a recorded shell command. Matching
// is by shell word, not substring, so "ox plan view" never matches inside
// "ox plan viewer", "box plan view", or an echoed string, and each match ends
// at the next command separator so "ox query auth && echo done" is a query
// for "auth" only.

// shellWord is one word of a shell command with quotes removed, and its byte
// span in the command. sep marks a command separator: &&, ||, ;, |, &, newline.
type shellWord struct {
	text       string
	start, end int
	sep        bool
}

// lexShell splits a shell command into words and separators. It understands
// single and double quotes and backslash escapes — enough to read the
// arguments of an `ox` call — and nothing more (no expansion, no subshells).
// An unterminated quote runs to the end of the command. A here-document's
// body (`<<EOF` … `EOF`) is data and yields no words.
func lexShell(cmd string) []shellWord {
	var (
		words    []shellWord
		heredocs []hereDoc // here-documents whose bodies start at the next newline
		delimArg *hereDoc  // a bare `<<` whose delimiter is the next word
	)
	for i := 0; i < len(cmd); {
		c := cmd[i]
		switch {
		case c == '\\' && i+1 < len(cmd) && cmd[i+1] == '\n': // line continuation
			i += 2
			continue
		}
		switch c {
		case ' ', '\t', '\r':
			i++
		case '\n', ';':
			words = append(words, shellWord{text: cmd[i : i+1], start: i, end: i + 1, sep: true})
			if c == '\n' && len(heredocs) > 0 {
				i = skipHereDocBodies(cmd, i, heredocs)
				heredocs = nil
			}
			i++
		case '&', '|':
			j := i + 1
			if j < len(cmd) && cmd[j] == c {
				j++
			}
			words = append(words, shellWord{text: cmd[i:j], start: i, end: j, sep: true})
			i = j
		default:
			start := i
			var b strings.Builder
			// `&` right after `>`/`<` is part of the redirection (`2>&1`).
			for i < len(cmd) && (!isWordBreak(cmd[i]) || cmd[i] == '&' && i > start && (cmd[i-1] == '>' || cmd[i-1] == '<')) {
				switch cmd[i] {
				case '"', '\'':
					q := cmd[i]
					i++
					for i < len(cmd) && cmd[i] != q {
						if q == '"' && cmd[i] == '\\' && i+1 < len(cmd) {
							i++
						}
						b.WriteByte(cmd[i])
						i++
					}
					i = min(i+1, len(cmd)) // past the closing quote
				case '\\':
					if i+1 < len(cmd) {
						i++
					}
					if cmd[i] != '\n' { // a continuation joins, it adds no byte
						b.WriteByte(cmd[i])
					}
					i++
				default:
					b.WriteByte(cmd[i])
					i++
				}
			}
			words = append(words, shellWord{text: b.String(), start: start, end: i})
			switch raw := cmd[start:i]; {
			case delimArg != nil:
				delimArg.delim = hereDocDelimiter(raw)
				heredocs = append(heredocs, *delimArg)
				delimArg = nil
			case strings.HasPrefix(raw, "<<") && !strings.HasPrefix(raw, "<<<"):
				rest := raw[2:]
				d := hereDoc{stripTabs: strings.HasPrefix(rest, "-")} // unquoted `<<-` only
				if d.stripTabs {
					rest = rest[1:]
				}
				if rest == "" { // `<< EOF`: the delimiter is the next word
					delimArg = &d
				} else {
					d.delim = hereDocDelimiter(rest)
					heredocs = append(heredocs, d)
				}
			}
		}
	}
	return words
}

// hereDoc is a pending here-document: its delimiter (quotes removed) and
// whether `<<-` lets its lines, delimiter included, be tab-indented.
type hereDoc struct {
	delim     string
	stripTabs bool
}

// hereDocDelimiter decodes a here-document delimiter word as written: quotes
// and backslashes removed, ending at an unquoted `<` or `>` that starts the
// next redirection (`<<EOF>/dev/null` is delimiter EOF). A quoted empty word
// (`<<”`) is the empty delimiter, closed by an empty line.
func hereDocDelimiter(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; c {
		case '<', '>':
			return b.String()
		case '\'', '"':
			for i++; i < len(raw) && raw[i] != c; i++ {
				b.WriteByte(raw[i])
			}
		case '\\':
			if i+1 < len(raw) {
				i++
				b.WriteByte(raw[i])
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// skipHereDocBodies skips the bodies of docs, which start after the newline
// at cmd[nl], and returns the index of the newline that ends the last
// delimiter line (or the end of input when one is never closed).
func skipHereDocBodies(cmd string, nl int, docs []hereDoc) int {
	i := nl
	for _, d := range docs {
		for i < len(cmd) {
			end := i + 1
			for end < len(cmd) && cmd[end] != '\n' {
				end++
			}
			line := strings.TrimRight(cmd[min(i+1, end):end], "\r")
			if d.stripTabs {
				line = strings.TrimLeft(line, "\t")
			}
			i = end
			if line == d.delim {
				break
			}
		}
	}
	return i
}

func isWordBreak(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' || c == '&' || c == '|'
}

// oxCall is one matched `ox` invocation: its arguments after the matched
// subcommand words, and the byte span of those arguments in the command
// (from the end of the subcommand to the next separator).
type oxCall struct {
	args       []shellWord
	start, end int
}

// findOxCall finds the first invocation of the `ox` subcommand named by
// prefix ("ox plan view") in cmd. ox must be in command position, so
// `echo ox query auth` is not a query. The binary may be named by path (./bin/ox),
// and an agent id may sit between `agent` and its subcommand
// (`ox agent Ox1a2b team-ctx` matches "ox agent team-ctx").
func findOxCall(cmd, prefix string) (oxCall, bool) {
	want := strings.Fields(prefix)
	if len(want) == 0 || want[0] != "ox" {
		return oxCall{}, false
	}
	words := lexShell(cmd)
	for i, w := range words {
		if w.sep || filepath.Base(w.text) != "ox" || !atCommandPosition(words, i) {
			continue
		}
		j, ok := matchSubcommand(words, i+1, want[1:])
		if !ok {
			continue
		}
		call := oxCall{start: words[j-1].end, end: len(cmd)}
		for _, a := range words[j:] {
			if a.sep {
				call.end = a.start
				break
			}
			call.args = append(call.args, a)
		}
		return call, true
	}
	return oxCall{}, false
}

// atCommandPosition reports whether words[i] is the command of its simple
// command: only shell keywords, `VAR=value` words, `env`, `command` and
// redirections (`</dev/null`, `2> err.log`) precede it since the last
// separator. Anything else makes it an argument (`echo ox query x`,
// `command -v ox`).
func atCommandPosition(words []shellWord, i int) bool {
	start := i
	for start > 0 && !words[start-1].sep {
		start--
	}
	operand := false // the previous word was a bare redirection operator
	for _, w := range words[start:i] {
		t := w.text
		switch {
		case operand:
			operand = false
		case commandPrefixWords[t] || isAssignmentWord(t):
		case isRedirection(t):
			operand = strings.Trim(strings.TrimLeft(t, "0123456789"), "<>&") == ""
		default:
			return false
		}
	}
	return !operand
}

// commandPrefixWords may precede a command without being it.
var commandPrefixWords = map[string]bool{
	"if": true, "then": true, "else": true, "elif": true, "do": true, "while": true,
	"until": true, "!": true, "time": true, "{": true, "(": true, "env": true,
	"command": true,
}

// isRedirection reports a redirection word: an optional fd number, then
// `<` or `>` (`<file`, `2>`, `>>log`).
func isRedirection(t string) bool {
	t = strings.TrimLeft(t, "0123456789")
	return t != "" && (t[0] == '<' || t[0] == '>')
}

// isAssignmentWord reports a `NAME=value` word.
func isAssignmentWord(t string) bool {
	eq := strings.IndexByte(t, '=')
	if eq <= 0 {
		return false
	}
	for j, c := range t[:eq] {
		if c != '_' && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (j == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// matchSubcommand matches want against words from index j, allowing one
// non-flag agent id right after an `agent` word. It returns the index just
// past the last matched word.
func matchSubcommand(words []shellWord, j int, want []string) (int, bool) {
	skippedID := false
	for k := 0; k < len(want); {
		if j >= len(words) || words[j].sep {
			return 0, false
		}
		switch {
		case words[j].text == want[k]:
			k++
		case !skippedID && k > 0 && want[k-1] == "agent" && !strings.HasPrefix(words[j].text, "-"):
			skippedID = true
		default:
			return 0, false
		}
		j++
	}
	return j, true
}

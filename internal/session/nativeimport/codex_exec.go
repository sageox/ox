package nativeimport

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// codexExecCall matches code mode's call of the shell tool from JavaScript.
var codexExecCall = regexp.MustCompile(`\btools\s*\.\s*exec_command\s*\(`)

// isCodexExec reports whether a custom tool call is code mode's JavaScript
// exec tool rather than a tool whose input is shell text.
func isCodexExec(p codexPayload) bool {
	return p.Name == "exec" || codexExecCall.MatchString(p.Input)
}

// execCommandsIn returns the cmd string of every tools.exec_command({cmd: ...})
// call in a code mode script. Comments and other strings are code, never shell
// commands, and a cmd built at run time is unknown, so neither yields one.
func execCommandsIn(script string) []string {
	toks := jsTokens(script)
	var cmds []string
	for i := 0; i+4 < len(toks); i++ {
		if !toks[i].is(jsIdent, "tools") || !toks[i+1].is(jsPunct, ".") || !toks[i+2].is(jsIdent, "exec_command") ||
			!toks[i+3].is(jsPunct, "(") || !toks[i+4].is(jsPunct, "{") {
			continue
		}
		depth := 0
		for j := i + 4; j < len(toks); j++ {
			t := toks[j]
			if t.kind == jsPunct {
				switch t.text {
				case "{", "[", "(":
					depth++
				case "}", "]", ")":
					depth--
				}
			}
			if depth == 0 {
				break
			}
			if depth == 1 && (t.kind == jsIdent || t.kind == jsString) && t.text == "cmd" &&
				(toks[j-1].is(jsPunct, "{") || toks[j-1].is(jsPunct, ",")) &&
				j+2 < len(toks) && toks[j+1].is(jsPunct, ":") && toks[j+2].kind == jsString &&
				(j+3 >= len(toks) || toks[j+3].is(jsPunct, ",") || toks[j+3].is(jsPunct, "}")) {
				cmds = append(cmds, toks[j+2].text)
			}
		}
	}
	return cmds
}

type jsKind int

const (
	jsPunct jsKind = iota
	jsIdent
	jsString   // a literal string, unescaped
	jsTemplate // a template literal with ${...}, whose value is unknown
)

type jsToken struct {
	kind jsKind
	text string
}

func (t jsToken) is(kind jsKind, text string) bool { return t.kind == kind && t.text == text }

// jsTokens splits JavaScript into identifiers, strings and punctuation,
// dropping comments and whitespace. It is enough to find literal call
// arguments, not a full lexer: a regular expression literal reads as
// punctuation.
func jsTokens(src string) []jsToken {
	var toks []jsToken
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case strings.HasPrefix(src[i:], "//"):
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case strings.HasPrefix(src[i:], "/*"):
			if end := strings.Index(src[i+2:], "*/"); end >= 0 {
				i += end + 4
			} else {
				i = len(src)
			}
		case c == '\'' || c == '"' || c == '`':
			text, n, template := readJSString(src[i:])
			kind := jsString
			if template {
				kind = jsTemplate
			}
			toks = append(toks, jsToken{kind: kind, text: text})
			i += n
		case c == '_' || c == '$' || isASCIILetter(c) || c >= utf8.RuneSelf:
			j := i + 1
			for j < len(src) && (src[j] == '_' || src[j] == '$' || isASCIILetter(src[j]) || isASCIIDigit(src[j]) || src[j] >= utf8.RuneSelf) {
				j++
			}
			toks = append(toks, jsToken{kind: jsIdent, text: src[i:j]})
			i = j
		default:
			toks = append(toks, jsToken{kind: jsPunct, text: string(c)})
			i++
		}
	}
	return toks
}

func isASCIILetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isASCIIDigit(c byte) bool  { return c >= '0' && c <= '9' }

// readJSString reads the string literal that starts src, returning its value, its
// length in src, and whether it is a template literal with a substitution.
func readJSString(src string) (value string, n int, template bool) {
	quote := src[0]
	var b strings.Builder
	i := 1
	for i < len(src) && src[i] != quote {
		c := src[i]
		switch {
		case quote == '`' && c == '$' && i+1 < len(src) && src[i+1] == '{':
			template = true
			depth := 0
			for ; i < len(src); i++ {
				if src[i] == '{' {
					depth++
				} else if src[i] == '}' {
					if depth--; depth == 0 {
						i++
						break
					}
				}
			}
		case c == '\\' && i+1 < len(src):
			i += jsEscape(src[i+1:], &b) + 1
		case c == '\n' && quote != '`':
			return b.String(), i, template // an unterminated string ends at the line
		default:
			b.WriteByte(c)
			i++
		}
	}
	if i < len(src) {
		i++ // the closing quote
	}
	return b.String(), i, template
}

// jsEscape writes the character the escape sequence at the start of src (just
// after the backslash) stands for and returns its length.
func jsEscape(src string, b *strings.Builder) int {
	switch c := src[0]; c {
	case 'n':
		b.WriteByte('\n')
	case 't':
		b.WriteByte('\t')
	case 'r':
		b.WriteByte('\r')
	case 'b':
		b.WriteByte('\b')
	case 'f':
		b.WriteByte('\f')
	case 'v':
		b.WriteByte('\v')
	case '0':
		b.WriteByte(0)
	case '\n':
		// a line continuation
	case 'x':
		if len(src) >= 3 {
			if r, err := strconv.ParseUint(src[1:3], 16, 8); err == nil {
				b.WriteRune(rune(r))
				return 3
			}
		}
		b.WriteByte(c)
	case 'u':
		if strings.HasPrefix(src, "u{") {
			if end := strings.IndexByte(src, '}'); end > 2 {
				if r, err := strconv.ParseUint(src[2:end], 16, 32); err == nil {
					b.WriteRune(rune(r))
					return end + 1
				}
			}
		} else if len(src) >= 5 {
			if r, err := strconv.ParseUint(src[1:5], 16, 16); err == nil {
				b.WriteRune(rune(r))
				return 5
			}
		}
		b.WriteByte(c)
	default:
		_, size := utf8.DecodeRuneInString(src)
		b.WriteString(src[:size])
		return size
	}
	return 1
}

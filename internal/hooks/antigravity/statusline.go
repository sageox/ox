// Package antigravity manages ox's entries in the Antigravity CLI's (agy)
// own settings file.
//
// agy reads statusLine only from its user-wide settings.json. The object is
// closed (additionalProperties: false):
//
//	{"type":"command","command":"...","padding":0,"enabled":true,"stack_with_default":false}
//
// so ox writes only keys from that schema. agy rewrites the file itself and
// keeps many other keys in it; callers read and write the whole document as a
// raw map so every key ox does not own survives.
package antigravity

import (
	"bytes"
	"encoding/json"
	"regexp"

	"github.com/sageox/ox/internal/constants"
	claude "github.com/sageox/ox/internal/hooks/claude"
)

// StatusLineKey is the top-level settings.json key for agy's status line.
const StatusLineKey = "statusLine"

// statusLineType is the only statusLine type that runs a command.
const statusLineType = "command"

// stackWithDefaultKey draws a custom status line below agy's built-in one
// instead of replacing it.
const stackWithDefaultKey = "stack_with_default"

// StatusLineState is how a settings file's statusLine relates to ox's.
type StatusLineState int

const (
	// StatusLineMissing means the file sets no statusLine (or sets null).
	StatusLineMissing StatusLineState = iota
	// StatusLineCurrent means the statusLine runs ox's command exactly as ox
	// installs it.
	StatusLineCurrent
	// StatusLineStale means the statusLine runs ox but differs from what ox
	// installs now (an older command, a different type).
	StatusLineStale
	// StatusLineForeign means the statusLine belongs to someone else, or is a
	// shape ox does not recognize (agy's deprecated boolean form). A coworker's
	// own command that calls ox next to something else is foreign too. ox never
	// replaces or removes it.
	StatusLineForeign
)

// String names the state for logs and doctor output.
func (s StatusLineState) String() string {
	switch s {
	case StatusLineMissing:
		return "missing"
	case StatusLineCurrent:
		return "current"
	case StatusLineStale:
		return "stale"
	default:
		return "foreign"
	}
}

// statusLineFields is the part of a statusLine object ox owns. padding,
// enabled and stack_with_default are the coworker's.
type statusLineFields struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

// oxStatuslineCall is one `ox statusline` call, optionally by path and with
// flags, and no other shell syntax.
const oxStatuslineCall = `(?:[\w.~+@%-]*/)*ox\s+statusline(?:\s+--?[A-Za-z][\w-]*(?:=[\w./:~+@%-]*)?)*`

var (
	// oxBareStatuslineRe is the whole command being that one call.
	oxBareStatuslineRe = regexp.MustCompile(`^\s*` + oxStatuslineCall + `\s*$`)
	// oxGuardedStatuslineRe is that call inside the `command -v ox` guard ox
	// installs (constants.OxStatuslineCommandAntigravity).
	oxGuardedStatuslineRe = regexp.MustCompile(
		`^\s*if command -v ox >/dev/null 2>&1; then\s+` + oxStatuslineCall + `\s+2>/dev/null \|\| true; fi\s*$`)
)

// isOxOnlyStatuslineCommand reports whether cmd runs ox's status line and
// nothing else.
//
// agy has one user-wide statusLine, so a coworker who wants ox's line next to
// their own writes a command of their own that calls ox, such as
// "starship prompt; ox statusline". That command is theirs: upgrading it would
// drop their half, and removing it would delete their status line. So unlike
// claude.IsOxStatuslineCommand, which finds ox anywhere in command position,
// this matches the whole command.
func isOxOnlyStatuslineCommand(cmd string) bool {
	return oxBareStatuslineRe.MatchString(cmd) || oxGuardedStatuslineRe.MatchString(cmd)
}

// ClassifyStatusLine reports the state of rawMap's statusLine. A value that is
// not an object is foreign: ox cannot tell what it is, so it leaves it alone.
func ClassifyStatusLine(rawMap map[string]json.RawMessage) StatusLineState {
	raw, ok := rawMap[StatusLineKey]
	trimmed := bytes.TrimSpace(raw)
	if !ok || len(trimmed) == 0 || string(trimmed) == "null" {
		return StatusLineMissing
	}
	if trimmed[0] != '{' {
		return StatusLineForeign
	}
	var f statusLineFields
	if err := json.Unmarshal(trimmed, &f); err != nil {
		return StatusLineForeign
	}
	if !isOxOnlyStatuslineCommand(f.Command) {
		// someone else's command, including one that also calls ox
		return StatusLineForeign
	}
	if f.Type == statusLineType && f.Command == constants.OxStatuslineCommandAntigravity {
		return StatusLineCurrent
	}
	return StatusLineStale
}

// EnsureOxStatusLine installs ox's statusLine in rawMap when it is missing or
// stale, and reports whether it changed anything. A fresh install stacks ox's
// row below agy's built-in status line; upgrading a stale ox entry keeps the
// coworker's padding, enabled and stack_with_default. A foreign statusLine is
// never touched.
func EnsureOxStatusLine(rawMap map[string]json.RawMessage) (bool, error) {
	state := ClassifyStatusLine(rawMap)
	if state == StatusLineCurrent || state == StatusLineForeign {
		return false, nil
	}
	obj := map[string]json.RawMessage{}
	if state == StatusLineStale {
		// keep fields ox does not own; the value is an object or it would be foreign
		if err := json.Unmarshal(rawMap[StatusLineKey], &obj); err != nil {
			return false, err
		}
	}
	set := func(key string, v any) error {
		b, err := marshalNoHTMLEscape(v)
		if err != nil {
			return err
		}
		obj[key] = b
		return nil
	}
	if err := set("type", statusLineType); err != nil {
		return false, err
	}
	if err := set("command", constants.OxStatuslineCommandAntigravity); err != nil {
		return false, err
	}
	if state == StatusLineMissing {
		if err := set(stackWithDefaultKey, true); err != nil {
			return false, err
		}
	}
	b, err := marshalNoHTMLEscape(obj)
	if err != nil {
		return false, err
	}
	rawMap[StatusLineKey] = b
	return true, nil
}

// RemoveOxStatusLine deletes rawMap's statusLine when it is ox's, and reports
// whether it did.
func RemoveOxStatusLine(rawMap map[string]json.RawMessage) bool {
	switch ClassifyStatusLine(rawMap) {
	case StatusLineCurrent, StatusLineStale:
		delete(rawMap, StatusLineKey)
		return true
	}
	return false
}

// ParseSettings decodes agy's settings.json into a raw map. Empty input and a
// top-level null are an empty document. Unknown keys are kept as they are.
func ParseSettings(data []byte) (map[string]json.RawMessage, error) {
	rawMap := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(data)) == 0 {
		return rawMap, nil
	}
	if err := json.Unmarshal(data, &rawMap); err != nil {
		return nil, err
	}
	if rawMap == nil {
		rawMap = map[string]json.RawMessage{}
	}
	return rawMap, nil
}

// MarshalSettings encodes rawMap as indented JSON without HTML escaping, so a
// shell command's "&&" or ">" is written as is.
func MarshalSettings(rawMap map[string]json.RawMessage) ([]byte, error) {
	return claude.MarshalSettingsRaw(rawMap)
}

func marshalNoHTMLEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

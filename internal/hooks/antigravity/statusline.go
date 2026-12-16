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
	// shape ox does not recognize (agy's deprecated boolean form). ox never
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
	if !claude.IsOxStatuslineCommand(f.Command) {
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

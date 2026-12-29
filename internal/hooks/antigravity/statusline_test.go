package antigravity

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func statusLineJSON(t *testing.T, fields map[string]any) json.RawMessage {
	t.Helper()
	b, err := marshalNoHTMLEscape(fields)
	require.NoError(t, err)
	return b
}

func decodeStatusLine(t *testing.T, rawMap map[string]json.RawMessage) map[string]any {
	t.Helper()
	var obj map[string]any
	require.NoError(t, json.Unmarshal(rawMap[StatusLineKey], &obj))
	return obj
}

// TestClassifyStatusLine prevents ox from overwriting a coworker's own agy
// status line, or from leaving a stale ox line in place.
func TestClassifyStatusLine(t *testing.T) {
	cases := []struct {
		name string
		raw  json.RawMessage
		set  bool
		want StatusLineState
	}{
		{name: "missing", want: StatusLineMissing},
		{name: "null", raw: json.RawMessage(`null`), set: true, want: StatusLineMissing},
		{name: "current", set: true, want: StatusLineCurrent, raw: statusLineJSON(t, map[string]any{
			"type": "command", "command": constants.OxStatuslineCommandAntigravity,
		})},
		{name: "current with coworker fields", set: true, want: StatusLineCurrent, raw: statusLineJSON(t, map[string]any{
			"type": "command", "command": constants.OxStatuslineCommandAntigravity, "padding": 2, "enabled": false, "stack_with_default": false,
		})},
		{name: "stale: older ox command", set: true, want: StatusLineStale, raw: statusLineJSON(t, map[string]any{
			"type": "command", "command": "ox statusline --compact",
		})},
		{name: "stale: wrong type", set: true, want: StatusLineStale, raw: statusLineJSON(t, map[string]any{
			"type": "script", "command": constants.OxStatuslineCommandAntigravity,
		})},
		{name: "foreign command", set: true, want: StatusLineForeign, raw: statusLineJSON(t, map[string]any{
			"type": "command", "command": "~/bin/my-status.sh",
		})},
		{name: "foreign: command mentions ox as argument", set: true, want: StatusLineForeign, raw: statusLineJSON(t, map[string]any{
			"type": "command", "command": "echo ox statusline",
		})},
		{name: "stale: ox by path", set: true, want: StatusLineStale, raw: statusLineJSON(t, map[string]any{
			"type": "command", "command": "/usr/local/bin/ox statusline",
		})},
		{name: "stale: guarded ox command with a flag", set: true, want: StatusLineStale, raw: statusLineJSON(t, map[string]any{
			"type": "command", "command": "if command -v ox >/dev/null 2>&1; then ox statusline --agy 2>/dev/null || true; fi",
		})},
		{name: "deprecated boolean form", raw: json.RawMessage(`true`), set: true, want: StatusLineForeign},
		{name: "string", raw: json.RawMessage(`"ox statusline"`), set: true, want: StatusLineForeign},
		// an object ox cannot decode is not ox's to replace, even when the
		// field that did decode names ox's command
		{name: "object with a field of another type", set: true, want: StatusLineForeign,
			raw: json.RawMessage(`{"type":5,"command":"ox statusline"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rawMap := map[string]json.RawMessage{"model": json.RawMessage(`"x"`)}
			if tc.set {
				rawMap[StatusLineKey] = tc.raw
			}
			assert.Equal(t, tc.want, ClassifyStatusLine(rawMap))
			assert.Equal(t, tc.want.String(), ClassifyStatusLine(rawMap).String())
		})
	}
}

// coworkerCommandsCallingOx are status line commands a coworker wrote that
// run ox next to something else. agy has one user-wide statusLine, so this is
// how a coworker keeps their own line and ox's.
var coworkerCommandsCallingOx = []string{
	"starship prompt; ox statusline",
	"ox statusline; starship prompt",
	"ox statusline && echo done",
	"ox statusline | sed 's/ox/OX/'",
	"cd /repo && ox statusline",
	"ox statusline\nstarship prompt",
	"ox statusline $(date)",
	"ox statusline > /tmp/line",
	"(ox statusline)",
	constants.OxStatuslineCommandAntigravity + "; starship prompt",
	"starship prompt; " + constants.OxStatuslineCommandAntigravity,
	"if command -v ox >/dev/null 2>&1; then ox statusline",
	"if command -v ox >/dev/null 2>&1; then ox statusline 2>/dev/null || starship prompt; fi",
	// a newline ends a shell command, so each of these runs more than ox's call
	"ox\nstatusline",
	"ox statusline\n--compact",
	"ox\r\nstatusline",
	"ox\fstatusline",
	"if command -v ox >/dev/null 2>&1; then ox\nstatusline 2>/dev/null || true; fi",
	"if command -v ox >/dev/null 2>&1; then ox statusline\n2>/dev/null || true; fi",
}

// TestStatusLine_CoworkerCommandCallingOxIsNeverTouched prevents ox from
// rewriting or deleting a status line the coworker wrote just because it calls
// ox. Failure prevented: installing ox's agy hooks drops the Starship half of
// "starship prompt; ox statusline", and `ox config set statusline off` deletes
// the coworker's whole status line.
func TestStatusLine_CoworkerCommandCallingOxIsNeverTouched(t *testing.T) {
	for _, command := range coworkerCommandsCallingOx {
		t.Run(command, func(t *testing.T) {
			raw := statusLineJSON(t, map[string]any{"type": "command", "command": command, "padding": 1})
			rawMap := map[string]json.RawMessage{StatusLineKey: raw, "model": json.RawMessage(`"x"`)}

			assert.Equal(t, StatusLineForeign, ClassifyStatusLine(rawMap))

			changed, err := EnsureOxStatusLine(rawMap)
			require.NoError(t, err)
			assert.False(t, changed, "an install must not rewrite it")
			assert.Equal(t, string(raw), string(rawMap[StatusLineKey]))

			assert.False(t, RemoveOxStatusLine(rawMap), "turning ox's line off must not delete it")
			assert.Equal(t, string(raw), string(rawMap[StatusLineKey]))
		})
	}
}

// TestEnsureOxStatusLine_FreshInstallStacksBelowBuiltIn prevents ox from
// hiding agy's own status line on a fresh install.
func TestEnsureOxStatusLine_FreshInstallStacksBelowBuiltIn(t *testing.T) {
	rawMap := map[string]json.RawMessage{}
	changed, err := EnsureOxStatusLine(rawMap)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, map[string]any{
		"type":               "command",
		"command":            constants.OxStatuslineCommandAntigravity,
		"stack_with_default": true,
	}, decodeStatusLine(t, rawMap))
	assert.NotContains(t, string(rawMap[StatusLineKey]), "\\u0026", "the shell command must not be HTML-escaped")
	assert.Contains(t, string(rawMap[StatusLineKey]), "2>&1")

	changed, err = EnsureOxStatusLine(rawMap)
	require.NoError(t, err)
	assert.False(t, changed, "ensure must be idempotent")
}

// TestEnsureOxStatusLine_StaleUpgradeKeepsCoworkerFields prevents an upgrade
// from resetting choices the coworker made in agy's settings.
func TestEnsureOxStatusLine_StaleUpgradeKeepsCoworkerFields(t *testing.T) {
	rawMap := map[string]json.RawMessage{
		StatusLineKey: statusLineJSON(t, map[string]any{
			"type": "command", "command": "ox statusline --old", "padding": 3, "enabled": false, "stack_with_default": false,
		}),
	}
	changed, err := EnsureOxStatusLine(rawMap)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, map[string]any{
		"type":               "command",
		"command":            constants.OxStatuslineCommandAntigravity,
		"padding":            float64(3),
		"enabled":            false,
		"stack_with_default": false,
	}, decodeStatusLine(t, rawMap))
	assert.Equal(t, StatusLineCurrent, ClassifyStatusLine(rawMap))
}

// TestEnsureOxStatusLine_ForeignUntouched prevents ox from replacing a status
// line someone else installed.
func TestEnsureOxStatusLine_ForeignUntouched(t *testing.T) {
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"type":"command","command":"~/bin/mine.sh"}`),
		json.RawMessage(`true`),
	} {
		rawMap := map[string]json.RawMessage{StatusLineKey: raw}
		changed, err := EnsureOxStatusLine(rawMap)
		require.NoError(t, err)
		assert.False(t, changed)
		assert.Equal(t, string(raw), string(rawMap[StatusLineKey]))
		assert.False(t, RemoveOxStatusLine(rawMap))
		assert.Equal(t, string(raw), string(rawMap[StatusLineKey]))
	}
}

// TestEnsureOxStatusLine_NeverWritesKeysOutsideSchema prevents agy from
// rejecting its settings: statusLine has additionalProperties false.
func TestEnsureOxStatusLine_NeverWritesKeysOutsideSchema(t *testing.T) {
	allowed := map[string]bool{"type": true, "command": true, "padding": true, "enabled": true, "stack_with_default": true}
	for _, start := range []map[string]json.RawMessage{
		{},
		{StatusLineKey: json.RawMessage(`null`)},
		{StatusLineKey: json.RawMessage(`{"type":"command","command":"ox statusline"}`)},
	} {
		_, err := EnsureOxStatusLine(start)
		require.NoError(t, err)
		obj := decodeStatusLine(t, start)
		for k := range obj {
			assert.True(t, allowed[k], "key %q is not in agy's statusLine schema", k)
		}
		assert.False(t, strings.Contains(string(start[StatusLineKey]), "refreshInterval"))
	}
}

// TestRemoveOxStatusLine removes only ox's own line.
func TestRemoveOxStatusLine(t *testing.T) {
	rawMap := map[string]json.RawMessage{"model": json.RawMessage(`"x"`)}
	assert.False(t, RemoveOxStatusLine(rawMap))
	_, err := EnsureOxStatusLine(rawMap)
	require.NoError(t, err)
	assert.True(t, RemoveOxStatusLine(rawMap))
	_, ok := rawMap[StatusLineKey]
	assert.False(t, ok)
	assert.Equal(t, `"x"`, string(rawMap["model"]))
}

// TestParseSettings_TolerantReader prevents a newer agy key from breaking ox.
func TestParseSettings_TolerantReader(t *testing.T) {
	doc := []byte(`{"$schema":"https://example.invalid/s.json","model":"gemini","futureKey":{"a":[1,2]}}`)
	rawMap, err := ParseSettings(doc)
	require.NoError(t, err)
	assert.JSONEq(t, `{"a":[1,2]}`, string(rawMap["futureKey"]))

	for _, empty := range []string{"", "  \n", "null"} {
		rawMap, err := ParseSettings([]byte(empty))
		require.NoError(t, err)
		assert.NotNil(t, rawMap)
		assert.Empty(t, rawMap)
	}

	_, err = ParseSettings([]byte(`{"model":`))
	assert.Error(t, err)
	_, err = ParseSettings([]byte(`[1]`))
	assert.Error(t, err)
}

// TestMarshalSettings_RoundTripsWithShellSyntaxUnescaped prevents ox from
// writing its guarded command's "&&" and ">" HTML-escaped, unreadable to a
// coworker who opens agy's settings, and from losing any of agy's own keys on
// the way back to disk.
func TestMarshalSettings_RoundTripsWithShellSyntaxUnescaped(t *testing.T) {
	rawMap, err := ParseSettings([]byte(`{"model":"gemini","futureKey":{"a":[1,"<b>"]}}`))
	require.NoError(t, err)
	changed, err := EnsureOxStatusLine(rawMap)
	require.NoError(t, err)
	require.True(t, changed)

	out, err := MarshalSettings(rawMap)
	require.NoError(t, err)
	assert.Contains(t, string(out), ">/dev/null 2>&1", "shell syntax is written as is")
	assert.NotContains(t, string(out), "\\u003e")
	assert.NotContains(t, string(out), "\\u0026")

	back, err := ParseSettings(out)
	require.NoError(t, err)
	assert.Equal(t, StatusLineCurrent, ClassifyStatusLine(back))
	assert.Equal(t, `"gemini"`, string(back["model"]))
	assert.JSONEq(t, `{"a":[1,"<b>"]}`, string(back["futureKey"]))
}

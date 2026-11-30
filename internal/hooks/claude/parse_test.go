package claude

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSettingsRaw_EmptyData(t *testing.T) {
	settings, rawMap, err := ParseSettingsRaw([]byte{})
	require.NoError(t, err)
	assert.NotNil(t, settings.Hooks)
	assert.Empty(t, settings.Hooks)
	assert.NotNil(t, rawMap)
	assert.Empty(t, rawMap)
}

func TestParseSettingsRaw_NilData(t *testing.T) {
	settings, rawMap, err := ParseSettingsRaw(nil)
	require.NoError(t, err)
	assert.NotNil(t, settings.Hooks)
	assert.Empty(t, rawMap)
}

func TestParseSettingsRaw_InvalidJSON(t *testing.T) {
	_, _, err := ParseSettingsRaw([]byte("{not json}"))
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "parse settings")
}

func TestParseSettingsRaw_NoHooksKey(t *testing.T) {
	data := []byte(`{"permissions": {"allow": ["Read"]}}`)
	settings, rawMap, err := ParseSettingsRaw(data)
	require.NoError(t, err)
	assert.NotNil(t, settings.Hooks)
	assert.Empty(t, settings.Hooks)
	assert.Contains(t, rawMap, "permissions")
}

func TestParseSettingsRaw_WithHooks(t *testing.T) {
	data := []byte(`{
		"permissions": {"allow": ["Read"]},
		"hooks": {
			"SessionStart": [{"matcher": "", "hooks": [{"command": "echo hi", "type": "command"}]}]
		},
		"custom_key": 42
	}`)
	settings, rawMap, err := ParseSettingsRaw(data)
	require.NoError(t, err)

	assert.Len(t, settings.Hooks["SessionStart"], 1)
	assert.Equal(t, "echo hi", settings.Hooks["SessionStart"][0].Hooks[0].Command)
	assert.Contains(t, rawMap, "permissions")
	assert.Contains(t, rawMap, "custom_key")
}

func TestParseSettingsRaw_InvalidHooksJSON(t *testing.T) {
	data := []byte(`{"hooks": "not-a-map"}`)
	_, _, err := ParseSettingsRaw(data)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "parse hooks")
}

// TestParseSettingsRaw_LegacyStringHooks verifies that hooks files using the
// old string-value format ("PostToolUse": "command") are parsed without error.
// Failure prevented: ox doctor reports parse errors for repos that installed
// hooks before the array format was adopted.
func TestParseSettingsRaw_LegacyStringHooks(t *testing.T) {
	data := []byte(`{
		"hooks": {
			"PostToolUse": "ox agent hook PostToolUse",
			"Stop": "ox agent hook Stop"
		}
	}`)
	settings, _, err := ParseSettingsRaw(data)
	require.NoError(t, err)
	require.Len(t, settings.Hooks["PostToolUse"], 1)
	assert.Equal(t, "ox agent hook PostToolUse", settings.Hooks["PostToolUse"][0].Hooks[0].Command)
	require.Len(t, settings.Hooks["Stop"], 1)
	assert.Equal(t, "ox agent hook Stop", settings.Hooks["Stop"][0].Hooks[0].Command)
}

// TestParseSettingsRaw_MixedHookFormats verifies that files with a mix of old
// string-format and new array-format hook events parse correctly.
// Failure prevented: mixed-format settings.json (created by upgrading hook install
// while retaining manually-added string hooks) silently breaks session recording.
func TestParseSettingsRaw_MixedHookFormats(t *testing.T) {
	data := []byte(`{
		"hooks": {
			"PostToolUse": "ox agent hook PostToolUse",
			"SessionStart": [{"matcher": "", "hooks": [{"command": "ox agent hook SessionStart", "type": "command"}]}]
		}
	}`)
	settings, _, err := ParseSettingsRaw(data)
	require.NoError(t, err)

	// legacy string entry promoted to array
	require.Len(t, settings.Hooks["PostToolUse"], 1)
	assert.Equal(t, "ox agent hook PostToolUse", settings.Hooks["PostToolUse"][0].Hooks[0].Command)
	assert.Equal(t, HookType, settings.Hooks["PostToolUse"][0].Hooks[0].Type)

	// array entry unchanged
	require.Len(t, settings.Hooks["SessionStart"], 1)
	assert.Equal(t, "ox agent hook SessionStart", settings.Hooks["SessionStart"][0].Hooks[0].Command)
}

func TestMarshalSettings_EmptyHooksRemovesKey(t *testing.T) {
	settings := &Settings{Hooks: map[string][]HookEntry{}}
	rawMap := map[string]json.RawMessage{
		"permissions": json.RawMessage(`{"allow":["Read"]}`),
		"hooks":       json.RawMessage(`{}`),
	}

	data, err := MarshalSettings(settings, rawMap)
	require.NoError(t, err)
	assert.NotContains(t, string(data), `"hooks"`)
	assert.Contains(t, string(data), `"permissions"`)
}

func TestMarshalSettings_WithHooks(t *testing.T) {
	settings := &Settings{
		Hooks: map[string][]HookEntry{
			"SessionStart": {{
				Matcher: "",
				Hooks:   []Hook{{Command: "test", Type: "command"}},
			}},
		},
	}

	data, err := MarshalSettings(settings, nil)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"hooks"`)
	assert.Contains(t, string(data), "test")
}

func TestMarshalSettings_NilRawMap(t *testing.T) {
	settings := &Settings{
		Hooks: map[string][]HookEntry{
			"SessionStart": {{Hooks: []Hook{{Command: "cmd", Type: "command"}}}},
		},
	}

	data, err := MarshalSettings(settings, nil)
	require.NoError(t, err)
	assert.Contains(t, string(data), "cmd")
}

// TestMarshalSettings_DoesNotHTMLEscapeUserContent locks in the encoder
// behavior that was broken before ox-647t: the stdlib default
// json.MarshalIndent escapes <, >, & inside any string value, which
// caused a rewrite-on-every-tick loop for users whose permission rules
// contained those bytes. The fix replaces MarshalIndent with an Encoder
// that has SetEscapeHTML(false).
//
// Failure prevented: doctor / autofix mutating user content. If this
// test fails (the encoder re-escapes), the daemon would resume churning
// settings.json on every 30-min tick.
func TestMarshalSettings_DoesNotHTMLEscapeUserContent(t *testing.T) {
	rawMap := map[string]json.RawMessage{
		"permissions": json.RawMessage(`{"allow":["Bash(grep '</script>':*)","Bash(curl 'https://x?a=1&b=2':*)"]}`),
	}
	settings := &Settings{Hooks: map[string][]HookEntry{}}

	out, err := MarshalSettings(settings, rawMap)
	require.NoError(t, err)

	s := string(out)
	assert.Contains(t, s, "</script>", "encoder must not escape literal `<` and `>` (would churn user settings.json on every doctor pass)")
	assert.Contains(t, s, "a=1&b=2", "encoder must not escape literal `&` (same churn issue)")
	// build the six-character escape sequences via concatenation so the
	// source can't accidentally collapse to the literal rune (which is
	// what we want to keep, not what we want to forbid).
	bs := string([]byte{'\\'})
	assert.NotContains(t, s, bs+"u003c", "encoder must not emit the HTML escape for `<`")
	assert.NotContains(t, s, bs+"u003e", "encoder must not emit the HTML escape for `>`")
	assert.NotContains(t, s, bs+"u0026", "encoder must not emit the HTML escape for `&`")
}

// TestMarshalSettings_HasTrailingNewline confirms json.Encoder.Encode's
// always-append-newline behavior is preserved in the output. POSIX-friendly,
// matches what most editors leave on disk, and avoids "editor adds \n →
// ox strips \n" oscillation. The semantic equality guard tolerates either
// form, but the canonical emit should be the editor-friendly one.
func TestMarshalSettings_HasTrailingNewline(t *testing.T) {
	out, err := MarshalSettings(&Settings{Hooks: map[string][]HookEntry{}}, nil)
	require.NoError(t, err)
	assert.True(t, len(out) > 0 && out[len(out)-1] == '\n', "MarshalSettings output must end with a newline; got: %q", string(out))
}

// TestIsCanonicalHooksFormat_StrictArrayShape covers the predicate the doctor
// and autofix guards rely on to decide whether a file needs migration even
// when its in-memory shape is already canonical (because parseHooksMixed
// promotes legacy strings).
func TestIsCanonicalHooksFormat_StrictArrayShape(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"empty bytes", "", true},
		{"whitespace only", "  \n\t", true},
		{"no hooks key", `{"permissions":{"allow":["Read"]}}`, true},
		{"array shape", `{"hooks":{"SessionStart":[{"matcher":"","hooks":[{"command":"x","type":"command"}]}]}}`, true},
		{"legacy string shape", `{"hooks":{"PostToolUse":"echo legacy"}}`, false},
		{"mixed legacy + array", `{"hooks":{"PostToolUse":"x","SessionStart":[{"matcher":"","hooks":[{"command":"y","type":"command"}]}]}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := IsCanonicalHooksFormat([]byte(tc.in))
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestSettingsSemanticallyEqual_IgnoresCosmetics verifies the no-op guard
// tolerates encoder-cosmetic differences that don't affect what Claude Code
// reads. These are exactly the cases that triggered perpetual rewrites
// before the fix.
func TestSettingsSemanticallyEqual_IgnoresCosmetics(t *testing.T) {
	canonical := []byte(`{
  "permissions": {"allow": ["Bash(curl 'a&b':*)"]},
  "hooks": {"SessionStart": [{"matcher": "", "hooks": [{"command": "ox", "type": "command"}]}]}
}
`)
	cases := []struct {
		name  string
		other []byte
		want  bool
	}{
		{
			name: "trailing newline absent",
			other: []byte(`{
  "permissions": {"allow": ["Bash(curl 'a&b':*)"]},
  "hooks": {"SessionStart": [{"matcher": "", "hooks": [{"command": "ox", "type": "command"}]}]}
}`),
			want: true,
		},
		{
			name: "html-escaped & in permissions",
			other: []byte(`{
  "permissions": {"allow": ["Bash(curl 'a&b':*)"]},
  "hooks": {"SessionStart": [{"matcher": "", "hooks": [{"command": "ox", "type": "command"}]}]}
}
`),
			want: true,
		},
		{
			name: "different top-level key order",
			other: []byte(`{
  "hooks": {"SessionStart": [{"matcher": "", "hooks": [{"command": "ox", "type": "command"}]}]},
  "permissions": {"allow": ["Bash(curl 'a&b':*)"]}
}
`),
			want: true,
		},
		{
			name:  "tab indentation inside permissions",
			other: []byte("{\n\t\"permissions\": {\n\t\t\"allow\": [\"Bash(curl 'a&b':*)\"]\n\t},\n\t\"hooks\": {\"SessionStart\": [{\"matcher\": \"\", \"hooks\": [{\"command\": \"ox\", \"type\": \"command\"}]}]}\n}\n"),
			want:  true,
		},
		{
			name: "different hook command",
			other: []byte(`{
  "permissions": {"allow": ["Bash(curl 'a&b':*)"]},
  "hooks": {"SessionStart": [{"matcher": "", "hooks": [{"command": "different", "type": "command"}]}]}
}
`),
			want: false,
		},
		{
			name: "extra permission rule",
			other: []byte(`{
  "permissions": {"allow": ["Bash(curl 'a&b':*)", "Bash(rm:*)"]},
  "hooks": {"SessionStart": [{"matcher": "", "hooks": [{"command": "ox", "type": "command"}]}]}
}
`),
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SettingsSemanticallyEqual(canonical, tc.other)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got, "canonical:\n%s\nother:\n%s", canonical, tc.other)
		})
	}
}

func TestParseAndMarshalRoundtrip(t *testing.T) {
	original := []byte(`{
  "permissions": {"allow": ["Read", "Write"]},
  "hooks": {
    "SessionStart": [
      {"matcher": "", "hooks": [{"command": "echo start", "type": "command"}]},
      {"matcher": "test", "hooks": [{"command": "echo test", "type": "command"}]}
    ]
  },
  "other": "value"
}`)

	settings, rawMap, err := ParseSettingsRaw(original)
	require.NoError(t, err)

	data, err := MarshalSettings(settings, rawMap)
	require.NoError(t, err)

	// re-parse and verify structural equivalence
	settings2, rawMap2, err := ParseSettingsRaw(data)
	require.NoError(t, err)
	assert.Equal(t, len(settings.Hooks), len(settings2.Hooks))
	assert.Equal(t, len(rawMap), len(rawMap2))
	assert.Contains(t, rawMap2, "other")
}

// TestMarshalSettingsRaw covers the writer used when only a non-hook key such
// as statusLine changes: hooks must come back out exactly as they went in,
// including fields Claude Code supports but the Hook struct does not model.
func TestMarshalSettingsRaw(t *testing.T) {
	const guard = `{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"node","args":["guard.js"],"timeout":30,"onFailure":"block"}]}]}`

	tests := []struct {
		name    string
		rawMap  map[string]json.RawMessage
		want    string
		wantErr bool
	}{
		{
			name:   "nil map is an empty document",
			rawMap: nil,
			want:   "{}\n",
		},
		{
			name: "hook fields the Hook struct does not model survive",
			rawMap: map[string]json.RawMessage{
				"hooks":      json.RawMessage(guard),
				"statusLine": json.RawMessage(`{"type":"command","command":"ox statusline"}`),
			},
		},
		{
			name:    "invalid raw value is an error, not a corrupt file",
			rawMap:  map[string]json.RawMessage{"hooks": json.RawMessage(`{"PreToolUse":`)},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := MarshalSettingsRaw(tt.rawMap)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tt.want != "" {
				assert.Equal(t, tt.want, string(data))
				return
			}
			var out map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &out))
			for key, raw := range tt.rawMap {
				assert.JSONEq(t, string(raw), string(out[key]), key)
			}
		})
	}
}

// TestMarshalSettings_KeepsHookFieldsOxDoesNotModel: installing ox's hooks
// rewrites the whole hooks block, and a coworker's own hook must come back out
// with every field Claude Code supports, not only type and command.
// Failure prevented: ox init, doctor and prime stripping timeout,
// statusMessage, args or onFailure from a project's existing hooks (#1454).
func TestMarshalSettings_KeepsHookFieldsOxDoesNotModel(t *testing.T) {
	input := []byte(`{"hooks":{
  "SessionStart":[{"matcher":"","hooks":[{"type":"command","command":"./scripts/bootstrap.sh","timeout":900,"statusMessage":"Bootstrapping <deps> & tools"}]}],
  "PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"node","args":["guard.js"],"onFailure":"block"}]}]
}}`)

	settings, rawMap, err := ParseSettingsRaw(input)
	require.NoError(t, err)
	settings.Hooks["SessionStart"] = MergeHookEntries(settings.Hooks["SessionStart"], []HookEntry{{
		Matcher: "",
		Hooks:   []Hook{{Command: "ox agent hook SessionStart", Type: HookType}},
	}})

	data, err := MarshalSettings(settings, rawMap)
	require.NoError(t, err)

	var got struct {
		Hooks map[string][]struct {
			Matcher string           `json:"matcher"`
			Hooks   []map[string]any `json:"hooks"`
		} `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(data, &got))

	require.Len(t, got.Hooks["SessionStart"], 1)
	start := got.Hooks["SessionStart"][0].Hooks
	require.Len(t, start, 2, "the coworker's hook and ox's hook")
	assert.Equal(t, map[string]any{
		"type":          "command",
		"command":       "./scripts/bootstrap.sh",
		"timeout":       float64(900),
		"statusMessage": "Bootstrapping <deps> & tools",
	}, start[0])
	assert.Equal(t, map[string]any{"type": "command", "command": "ox agent hook SessionStart"}, start[1],
		"ox's own hook gains no fields")

	require.Len(t, got.Hooks["PreToolUse"], 1)
	assert.Equal(t, map[string]any{
		"type":      "command",
		"command":   "node",
		"args":      []any{"guard.js"},
		"onFailure": "block",
	}, got.Hooks["PreToolUse"][0].Hooks[0])
	assert.Contains(t, string(data), "Bootstrapping <deps> & tools", "kept fields are not HTML-escaped")
}

// A coworker may tune ox's own hook, for example with a longer timeout. ox
// replaces that hook on every install, so the fields must ride along with the
// command. Failure prevented: ox doctor and prime rewriting a tracked
// settings.json on each run to strip a field the coworker added (#1454).
func TestMergeHookEntries_KeepsFieldsOnOxsOwnHook(t *testing.T) {
	input := []byte(`{"hooks":{"SessionStart":[{"matcher":"","hooks":[
  {"type":"command","command":"ox agent hook SessionStart","timeout":120},
  {"type":"command","command":"ox agent prime","statusMessage":"old"}
]}]}}`)
	settings, rawMap, err := ParseSettingsRaw(input)
	require.NoError(t, err)

	settings.Hooks["SessionStart"] = MergeHookEntries(settings.Hooks["SessionStart"], []HookEntry{{
		Matcher: "",
		Hooks:   []Hook{{Command: "ox agent hook SessionStart", Type: HookType}},
	}})
	data, err := MarshalSettings(settings, rawMap)
	require.NoError(t, err)

	var got struct {
		Hooks map[string][]struct {
			Hooks []map[string]any `json:"hooks"`
		} `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(data, &got))
	require.Len(t, got.Hooks["SessionStart"], 1)
	assert.Equal(t, []map[string]any{{
		"type": "command", "command": "ox agent hook SessionStart", "timeout": float64(120),
	}}, got.Hooks["SessionStart"][0].Hooks, "the timeout stays; the superseded ox command and its fields go")

	// with nothing to change, a second install must not look like a change
	settings.Hooks["SessionStart"] = MergeHookEntries(settings.Hooks["SessionStart"], []HookEntry{{
		Matcher: "",
		Hooks:   []Hook{{Command: "ox agent hook SessionStart", Type: HookType}},
	}})
	again, err := MarshalSettings(settings, rawMap)
	require.NoError(t, err)
	equal, err := SettingsSemanticallyEqual(data, again)
	require.NoError(t, err)
	assert.True(t, equal, "a repeat install leaves the settings file alone")
}

// A hook ox cannot read is refused, never written back as an empty one.
func TestHookJSON_RefusesWhatItCannotRead(t *testing.T) {
	for _, tt := range []struct{ name, in string }{
		{"not an object", `"ox agent prime"`},
		{"command is not a string", `{"command":5,"type":"command"}`},
		{"type is not a string", `{"command":"x","type":["command"]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var h Hook
			require.Error(t, json.Unmarshal([]byte(tt.in), &h))
		})
	}

	_, err := json.Marshal(Hook{Command: "x", Type: HookType, extra: `{"timeout":`})
	require.Error(t, err, "kept fields that are not JSON must not be written out")
}

// Hook keys were always matched without regard to case. A hook written with
// "Command" must keep its command, not come back with an empty one beside it.
func TestHookJSON_ReadsKeysWithoutRegardToCase(t *testing.T) {
	var h Hook
	require.NoError(t, json.Unmarshal([]byte(`{"Command":"./x.sh","TYPE":"command","timeout":5}`), &h))
	assert.Equal(t, "./x.sh", h.Command)
	assert.Equal(t, HookType, h.Type)

	out, err := json.Marshal(h)
	require.NoError(t, err)
	assert.JSONEq(t, `{"command":"./x.sh","type":"command","timeout":5}`, string(out))
}

// When two spellings of a key disagree, the later one in the file wins, every
// time. Failure prevented: a hook's command changing between two installs.
func TestHookJSON_LaterSpellingOfAKeyWins(t *testing.T) {
	for range 50 {
		var h Hook
		require.NoError(t, json.Unmarshal([]byte(`{"command":"./first.sh","Command":"./second.sh","Type":"prompt","type":"command"}`), &h))
		require.Equal(t, Hook{Command: "./second.sh", Type: HookType}, h)
	}
}

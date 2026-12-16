package session

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A project rule names words to hide in what was said; a key is the shape of
// the line. A rule for "content" redacts the word wherever it was said, and
// never renames the content field, at any depth. A credential used as a key
// is still redacted: that is the mandatory catalog, not a project rule.
func TestRedactionRulesRewriteValuesNotKeys(t *testing.T) {
	t.Parallel()
	const token = "ghp_1234567890abcdefghijklmnopqrstuvwxyz"
	projectRoot := writeStoragePolicy(t, `literal "content" -> [REDACTED_WORD]`)
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, projectRoot)
	require.NoError(t, err)
	turn := Entry{Type: EntryTypeUser, Timestamp: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), Content: "check the content of the file"}
	require.NoError(t, w.WriteEntry(&turn))
	require.NoError(t, w.WriteRaw(map[string]any{
		"type":    "assistant",
		"content": "no content here",
		"data":    map[string]any{"content": "nested content", token: "a credential as a key"},
	}))
	require.NoError(t, w.Close())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	require.Len(t, lines, 2)
	var first struct {
		Content string `json:"content"`
	}
	require.NoError(t, json.Unmarshal(lines[0], &first))
	require.Equal(t, "check the [REDACTED_WORD] of the file", first.Content)

	var second map[string]any
	require.NoError(t, json.Unmarshal(lines[1], &second))
	require.Equal(t, "no [REDACTED_WORD] here", second["content"])
	nested, ok := second["data"].(map[string]any)
	require.True(t, ok, "the data field keeps its name: %s", lines[1])
	require.Equal(t, "nested [REDACTED_WORD]", nested["content"])
	require.NotContains(t, string(lines[1]), token)
}

// shapeKeySpans finds the line's own field names, on the line and one level
// inside data, and every key under what ox writes (metadata, _meta, native
// sessions, trace capture), and nothing else: not a key the schema does not
// name, not one nested deeper in content or in its lists, not text inside a
// value.
func TestShapeKeySpans(t *testing.T) {
	t.Parallel()
	encoded, err := json.Marshal(map[string]any{
		"type": "tool_call", "codename": "x",
		"data":       map[string]any{"role": "user", "codename": 1, "tool_input": map[string]any{"content": true}},
		"metadata":   map[string]any{"session_id": "s", "list": []any{map[string]any{"type": 1}}},
		"tool_input": map[string]any{"content": "y"},
		"content":    `{"type":"embedded json"}`,
	})
	require.NoError(t, err)
	var keys []string
	for _, span := range shapeKeySpans(string(encoded)) {
		keys = append(keys, string(encoded[span[0]:span[1]]))
	}
	require.ElementsMatch(t, []string{
		`"type"`, `"data"`, `"role"`, `"tool_input"`, `"metadata"`, `"session_id"`, `"list"`, `"type"`, `"tool_input"`, `"content"`,
	}, keys)

	// a number too large for a float64 does not end the walk before the keys after it
	for _, number := range []string{"1", "1e400"} {
		big := `{"data":{"n":` + number + `},"type":"tool_call"}`
		var found []string
		for _, span := range shapeKeySpans(big) {
			found = append(found, big[span[0]:span[1]])
		}
		require.Equal(t, []string{`"data"`, `"type"`}, found, number)
	}
}

// Every field name the published line schema gives a line, a header, a
// footer or an import header is shape, so a new field cannot silently become
// something a redaction rule may rename.
func TestLineSchemaKeysCoverThePublishedSchema(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(schemaPath)
	require.NoError(t, err)
	var schema struct {
		Defs map[string]struct {
			Properties map[string]struct {
				Properties map[string]any `json:"properties"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))
	for _, def := range []string{"entry", "header", "footer", "importHeader", "storeMeta"} {
		props := schema.Defs[def].Properties
		require.NotEmpty(t, props, "the schema defines %s", def)
		for name, prop := range props {
			require.True(t, lineSchemaKeys[name], "%s.%s is a line field", def, name)
			if def == "importHeader" {
				for nested := range prop.Properties {
					require.True(t, lineSchemaKeys[nested], "%s.%s.%s is a line field", def, name, nested)
				}
			}
		}
	}
}

// writeRawLines writes each line through a raw writer under policy and returns
// the lines as written.
func writeRawLines(t *testing.T, policy string, lines ...map[string]any) [][]byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, writeStoragePolicy(t, policy))
	require.NoError(t, err)
	for _, line := range lines {
		require.NoError(t, w.WriteRaw(line))
	}
	require.NoError(t, w.Close())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return bytes.Split(bytes.TrimSpace(data), []byte("\n"))
}

// Only the line's own field names are shape. A codename used as a key
// anywhere else, a tool's input object above all, is what was said and is
// redacted like a value, whatever the rule's replacement.
func TestRedactionRulesRedactKeysOutsideTheLineShape(t *testing.T) {
	t.Parallel()
	lines := writeRawLines(t, `literal "ProjectFalcon" -> [REDACTED_CODENAME]
literal "Nebula" -> (hidden)
literal "session" -> [REDACTED_WORD]
regex "^id$" -> [REDACTED_ID]`,
		map[string]any{"type": "header", "metadata": map[string]any{"session_id": "ses_1"}},
		map[string]any{
			"type":          "tool_call",
			"tool_name":     "Bash",
			"tool_input":    map[string]any{"ProjectFalcon": "launch", "list": []any{map[string]any{"Nebula": 1}}},
			"ProjectFalcon": "a top-level key the line schema does not name",
			"data":          map[string]any{"ProjectFalcon": "inside data"},
		})
	require.Len(t, lines, 2)

	var header struct {
		Metadata map[string]any `json:"metadata"`
	}
	require.NoError(t, json.Unmarshal(lines[0], &header))
	require.Equal(t, "ses_1", header.Metadata["session_id"], "the header's own fields keep their names: %s", lines[0])

	require.NotContains(t, string(lines[1]), "ProjectFalcon")
	require.NotContains(t, string(lines[1]), "Nebula")
	var line map[string]any
	require.NoError(t, json.Unmarshal(lines[1], &line))
	require.Equal(t, "Bash", line["tool_name"])
	require.Equal(t, "a top-level key the line schema does not name", line["[REDACTED_CODENAME]"])
	input, ok := line["tool_input"].(map[string]any)
	require.True(t, ok, "%s", lines[1])
	require.Equal(t, "launch", input["[REDACTED_CODENAME]"])
	require.Equal(t, []any{map[string]any{"(hidden)": float64(1)}}, input["list"])
	require.Equal(t, map[string]any{"[REDACTED_CODENAME]": "inside data"}, line["data"])
}

// Two keys redacted to one name are both kept, so redaction never drops what
// was said: a key that already had the name keeps it, and redacted keys are
// numbered in the order they are written. A credential used as a key is the
// mandatory guard's, and collides the same way.
func TestRedactedKeysThatCollideAreBothKept(t *testing.T) {
	t.Parallel()
	for range 3 { // the same line, the same names, every time
		lines := writeRawLines(t, `regex "Falcon[0-9]" -> [REDACTED_CODENAME]
regex "Owl[0-9]" -> (owl)`,
			map[string]any{"type": "tool_call", "tool_input": map[string]any{
				"Falcon1": "a", "Falcon2": "b", "[REDACTED_CODENAME]": "c",
				"Owl1": "x", "Owl2": "y",
			}},
			map[string]any{"type": "tool_call", "tool_input": map[string]any{
				"ghp_1234567890abcdefghijklmnopqrstuvwxyz": "first", "ghp_abcdefghijklmnopqrstuvwxyz1234567890": "second",
			}})
		require.Len(t, lines, 2)
		input := func(line []byte) map[string]any {
			var decoded struct {
				ToolInput map[string]any `json:"tool_input"`
			}
			require.NoError(t, json.Unmarshal(line, &decoded))
			return decoded.ToolInput
		}
		require.Equal(t, map[string]any{
			"[REDACTED_CODENAME]": "c", "[REDACTED_CODENAME] (2)": "a", "[REDACTED_CODENAME] (3)": "b",
			"(owl)": "x", "(owl) (2)": "y",
		}, input(lines[0]))
		require.Equal(t, map[string]any{"[REDACTED_SECRET]": "first", "[REDACTED_SECRET] (2)": "second"}, input(lines[1]))
	}
}

// What ox writes about a recording keeps its field names at every depth, so
// its readers still find them; what it holds is redacted like any value. A rule
// for "id" renames an id in tool input, never a native session's.
func TestOxWrittenMetadataKeepsItsKeysAtEveryDepth(t *testing.T) {
	t.Parallel()
	sighting := func() []any {
		return []any{map[string]any{"id": "native-1", "source": "ProjectFalcon hook", "first_seen": "2026-12-01T10:00:00Z", "last_seen": "2026-12-01T11:00:00Z"}}
	}
	lines := writeRawLines(t, `regex "^id$" -> [REDACTED_ID]
literal "ProjectFalcon" -> [REDACTED_CODENAME]`,
		map[string]any{"type": "header", "metadata": map[string]any{"session_id": "ses_1", "native_sessions": sighting()}},
		map[string]any{"_meta": map[string]any{"session_id": "ses_1", "native": map[string]any{"id": "x"}}},
		map[string]any{"type": "footer", "native_sessions": sighting(), "trace_capture": map[string]any{"boundaries": []any{map[string]any{"action": "pause", "id": 1}}}},
		map[string]any{"type": "tool_call", "tool_input": map[string]any{"id": "kept out"}})
	require.Len(t, lines, 4)

	var header struct {
		Metadata StoreMeta `json:"metadata"`
	}
	require.NoError(t, json.Unmarshal(lines[0], &header))
	require.Len(t, header.Metadata.NativeSessions, 1, "%s", lines[0])
	require.Equal(t, "native-1", header.Metadata.NativeSessions[0].ID, "the header's sighting keeps its id field: %s", lines[0])
	require.Equal(t, "[REDACTED_CODENAME] hook", header.Metadata.NativeSessions[0].Source, "its values are still redacted")

	require.Contains(t, string(lines[1]), `"native":{"id":"x"}`)

	var footer struct {
		NativeSessions []map[string]any `json:"native_sessions"`
		TraceCapture   struct {
			Boundaries []map[string]any `json:"boundaries"`
		} `json:"trace_capture"`
	}
	require.NoError(t, json.Unmarshal(lines[2], &footer))
	require.Equal(t, "native-1", footer.NativeSessions[0]["id"], "the footer's sighting keeps its id field: %s", lines[2])
	require.Equal(t, float64(1), footer.TraceCapture.Boundaries[0]["id"])

	var call struct {
		ToolInput map[string]any `json:"tool_input"`
	}
	require.NoError(t, json.Unmarshal(lines[3], &call))
	require.Equal(t, map[string]any{"[REDACTED_ID]": "kept out"}, call.ToolInput)
}

func TestRedactSummaryMap_PreservesSchemaKeysAtAllLevels(t *testing.T) {
	t.Parallel()
	r, parseErrs := NewRedactorWithCustomRules(writeStoragePolicy(t, `literal "plan" -> [REDACTED]
literal "what" -> [REDACTED_WHAT]`))
	require.Empty(t, parseErrs)

	doc := map[string]any{
		"title":      "Session title",
		"final_plan": "Review the plan, then rotate the staging certificate.",
		"agent_summary": map[string]any{
			"decisions": []any{
				map[string]any{"what": "keep what matters", "why": "security"},
			},
			"technical_context": map[string]any{
				"architecture": []any{"plan-driven pipeline"},
			},
		},
		"custom_ext": map[string]any{
			"plan_note": "custom plan value",
			"note":      "safe",
		},
		"custom_list": []any{
			map[string]any{"plan_item": "item"},
		},
	}

	require.True(t, r.RedactSummaryMap(doc))
	require.Equal(t, "Review the [REDACTED], then rotate the staging certificate.", doc["final_plan"])

	agentSummary, ok := doc["agent_summary"].(map[string]any)
	require.True(t, ok)
	decisions, ok := agentSummary["decisions"].([]any)
	require.True(t, ok)
	decision, ok := decisions[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "keep [REDACTED_WHAT] matters", decision["what"])
	require.Equal(t, "security", decision["why"])

	techCtx, ok := agentSummary["technical_context"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{"[REDACTED]-driven pipeline"}, techCtx["architecture"])

	ext, ok := doc["custom_ext"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "safe", ext["note"])
	require.NotContains(t, ext, "plan_note")
	require.Equal(t, "custom [REDACTED] value", ext["[REDACTED]_note"])

	list, ok := doc["custom_list"].([]any)
	require.True(t, ok)
	listItem, ok := list[0].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, listItem, "plan_item")
	require.Equal(t, "item", listItem["[REDACTED]_item"])
}

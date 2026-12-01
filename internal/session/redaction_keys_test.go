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

// jsonKeySpans finds every key, at every depth, and nothing inside values.
func TestJSONKeySpans(t *testing.T) {
	t.Parallel()
	encoded, err := json.Marshal(map[string]any{
		"a": "x", "list": []any{map[string]any{"in": 1}, "s"}, "obj": map[string]any{"deep": map[string]any{"k": true}},
		"text": `{"embedded":"json"}`,
	})
	require.NoError(t, err)
	var keys []string
	for _, span := range jsonKeySpans(string(encoded)) {
		keys = append(keys, string(encoded[span[0]:span[1]]))
	}
	require.ElementsMatch(t, []string{`"a"`, `"list"`, `"in"`, `"obj"`, `"deep"`, `"k"`, `"text"`}, keys)
}

package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/secretguard"
	"github.com/stretchr/testify/require"
)

func TestJSONPropertyCredentialsCrossCaptureBoundaries(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{"sentryAuthToken", strings.Repeat("0123456789abcdef", 4)},
		{"apiKey", "q7W9e2R4t6Y8u1I3o5P0a2S4d6F8g0H2"},
	} {
		for _, escaped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/escaped=%t", tc.key, escaped), func(t *testing.T) {
				input := fmt.Sprintf(`{%q:%q,"region":"us-example-1"}`, tc.key, tc.value)
				if escaped {
					input = fmt.Sprintf(`{"\u%04x%s":"\u%04x%s","region":"us-example-1"}`, tc.key[0], tc.key[1:], tc.value[0], tc.value[1:])
				}
				check := func(text string) {
					t.Helper()
					var decoded map[string]any
					require.NoError(t, json.Unmarshal([]byte(text), &decoded))
					require.Equal(t, "[REDACTED_SECRET]", decoded[tc.key])
					require.Equal(t, "us-example-1", decoded["region"])
				}
				r := NewRedactor()
				out, found := r.RedactString(input)
				require.NotEmpty(t, found)
				check(out)
				var decoded map[string]any
				require.NoError(t, json.Unmarshal([]byte(input), &decoded))
				safe := map[string]any{"results": []any{decoded}, "content": input}
				require.True(t, r.RedactMap(safe))
				check(safe["content"].(string))
				require.Equal(t, "[REDACTED_SECRET]", safe["results"].([]any)[0].(map[string]any)[tc.key])

				path := filepath.Join(t.TempDir(), "raw.jsonl")
				w, err := NewRawWriter(path, "")
				require.NoError(t, err)
				t.Cleanup(func() { _ = w.Close() })
				// No credential-producing command is involved: ordinary content
				// and an unlisted tool must both cross the mandatory guard.
				require.NoError(t, w.WriteEntry(&Entry{Type: EntryTypeUser, Content: input}))
				require.NoError(t, w.WriteEntry(&Entry{Type: EntryTypeTool, ToolName: "custom_config_reader", ToolOutput: input}))
				require.NoError(t, json.Unmarshal([]byte(input), &decoded))
				require.NoError(t, w.WriteRaw(decoded))
				require.NoError(t, w.Close())
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				lines := strings.Split(strings.TrimSpace(string(data)), "\n")
				require.Len(t, lines, 3)
				for i, field := range []string{"content", "tool_output"} {
					var entry map[string]any
					require.NoError(t, json.Unmarshal([]byte(lines[i]), &entry))
					check(entry[field].(string))
				}
				check(lines[2])
				require.NoError(t, secretguard.ValidateContent("raw.jsonl", data))
			})
		}
	}
}

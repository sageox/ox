package nativeimport

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Failure prevented: this repository's session skipped as another project's, or
// every project's sessions read in full on each ox status.
func TestFirstCWD(t *testing.T) {
	long := strings.Repeat("x", 100<<10)
	tests := []struct {
		name    string
		records []map[string]any
		want    string
	}{
		{name: "claude, after records that name none", want: "/w",
			records: []map[string]any{{"type": "queue-operation"}, {"type": "user", "cwd": "/w"}, {"type": "user", "cwd": "/other"}}},
		{name: "codex, after long instructions", want: "/w",
			records: []map[string]any{{"type": "session_meta", "payload": map[string]any{"base_instructions": long, "cwd": "/w"}}}},
		{name: "none named", records: []map[string]any{{"type": "user"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, FirstCWD(writeRecords(t, "s.jsonl", tt.records...)))
		})
	}
	assert.Empty(t, FirstCWD("/nonexistent"))
}

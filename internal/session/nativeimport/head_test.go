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

// Failure prevented: this repository's own session skipped as another
// project's, because the copy of a conversation it continues came first.
func TestFirstCWDIgnoresTheConversationAResumedSessionContinues(t *testing.T) {
	const own = "5b1d7e3a-2c4f-4e8a-9b6d-0f1e2d3c4b5a"
	records := []map[string]any{
		{"type": "user", "sessionId": "8c2e4f6a-1b3d-4c5e-8f7a-9b0c1d2e3f4a", "cwd": "/other"},
		{"type": "user", "sessionId": own, "cwd": "/w"},
	}
	assert.Equal(t, "/w", FirstCWD(writeRecords(t, own+".jsonl", records...)))
	assert.Empty(t, FirstCWD(writeRecords(t, own+".jsonl", records[0])), "no cwd of its own in the head: read it whole")
}

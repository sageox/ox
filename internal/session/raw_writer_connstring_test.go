package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRawWriter_ConnectionStringDoesNotEraseNeighbouringFields guards against
// a portless-password-free database URL swallowing unrelated tool-output fields
// up to a later "@" on the same serialized line.
// Failure prevented: a harmless tool output loses its status/owner fields.
func TestRawWriter_ConnectionStringDoesNotEraseNeighbouringFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	toolOutput := "{\"database\":\"postgres://localhost:5432/app\",\n\"status\":\"migration failed\",\n\"owner\":\"person@test.sageox.ai (on call)\"}"
	require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeUser, Content: toolOutput}))
	// The Content field itself can contain serialized JSON. Its escaped newlines
	// must not let a credential-free URL consume later fields after the outer
	// session JSON marshals the backslashes again.
	escapedToolOutput := "{\"database\":\"postgres://localhost:5432/app\",\\n\"status\":\"escaped migration failed\",\\n\"owner\":\"escaped.person@test.sageox.ai (on call)\"}"
	require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeUser, Content: escapedToolOutput}))
	prefixedToolOutput := `Migration report: {"database":"postgres://localhost:5432/app","status":"prefixed migration failed","owner":"prefixed.person@test.sageox.ai (on call)"}`
	require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeUser, Content: prefixedToolOutput}))
	nestedEscapedToolOutput := `{"output":"Migration report: {\"database\":\"postgres://localhost:5432/app\",\"status\":\"nested migration failed\",\"owner\":\"nested.person@test.sageox.ai (on call)\"}"}`
	require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeUser, Content: nestedEscapedToolOutput}))

	secrets := []string{
		"postgres://app:secret@db.example.com/prod",
		"postgres://:secret@db.example.com/prod",
		"postgres://,:secret@db.example.com/prod",
	}
	for _, s := range secrets {
		require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeUser, Content: "conn " + s}))
	}
	require.NoError(t, w.CloseAndSync())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	out := string(data)
	assert.Contains(t, out, "migration failed", "status field erased")
	assert.Contains(t, out, "on call", "owner field erased")
	assert.Contains(t, out, "escaped migration failed", "status field after an escaped newline was erased")
	assert.Contains(t, out, "escaped.person@test.sageox.ai (on call)", "owner field after an escaped newline was erased")
	assert.Contains(t, out, "prefixed migration failed", "status field after a log prefix was erased")
	assert.Contains(t, out, "prefixed.person@test.sageox.ai (on call)", "owner field after a log prefix was erased")
	assert.Contains(t, out, "nested migration failed", "nested JSON status field was erased")
	assert.Contains(t, out, "nested.person@test.sageox.ai (on call)", "nested JSON owner field was erased")
	assert.Contains(t, out, "postgres://localhost:5432/app", "a passwordless URL was incorrectly redacted")
	for _, s := range secrets {
		assert.NotContains(t, out, s, "credential leaked")
	}
	assert.False(t, strings.Contains(out, "secret@"), "password fragment leaked")
}

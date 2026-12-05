package session

import (
	"bufio"
	"encoding/json"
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
	escapedTabToolOutput := "{\"database\":\"postgres://localhost:5432/app\",\\t\"status\":\"tab migration failed\",\\t\"owner\":\"tab.person@test.sageox.ai (on call)\"}"
	require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeUser, Content: escapedTabToolOutput}))
	escapedCarriageToolOutput := "{\"database\":\"postgres://localhost:5432/app\",\\r\"status\":\"carriage migration failed\",\\r\"owner\":\"carriage.person@test.sageox.ai (on call)\"}"
	require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeUser, Content: escapedCarriageToolOutput}))
	escapedCRLFToolOutput := "{\"database\":\"postgres://localhost:5432/app\",\\r\\n\"status\":\"crlf migration failed\",\\r\\n\"owner\":\"crlf.person@test.sageox.ai (on call)\"}"
	require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeUser, Content: escapedCRLFToolOutput}))
	escapedSlashToolOutput := `{"output":"Migration\\/report: {\"database\":\"postgres://localhost:5432/app\",\"status\":\"slash migration failed\",\"owner\":\"slash.person@test.sageox.ai (on call)\"}"}`
	require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeUser, Content: escapedSlashToolOutput}))
	neighboringFieldsToolOutput := `{"status":"migration failed","database":"postgres://localhost:5432/app","owner":"neighbor.person@test.sageox.ai (on call)"}`
	require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeUser, Content: neighboringFieldsToolOutput}))
	longNestedReport := `{"output":"Migration report database=postgres://localhost:5432 ` + strings.Repeat("row status=ok; ", 20_000) + `owner=ops@example.com"}`
	require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeUser, Content: longNestedReport}))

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
	var contents []string
	scanner := bufio.NewScanner(strings.NewReader(out))
	scanner.Buffer(make([]byte, 0, 1024*1024), 1024*1024)
	for scanner.Scan() {
		var record struct {
			Content string `json:"content"`
		}
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &record))
		contents = append(contents, record.Content)
	}
	require.NoError(t, scanner.Err())
	require.Len(t, contents, 13)
	for index, expected := range []struct{ status, owner string }{
		{"migration failed", "person@test.sageox.ai (on call)"},
		{"escaped migration failed", "escaped.person@test.sageox.ai (on call)"},
		{"prefixed migration failed", "prefixed.person@test.sageox.ai (on call)"},
		{"nested migration failed", "nested.person@test.sageox.ai (on call)"},
		{"tab migration failed", "tab.person@test.sageox.ai (on call)"},
		{"carriage migration failed", "carriage.person@test.sageox.ai (on call)"},
		{"crlf migration failed", "crlf.person@test.sageox.ai (on call)"},
		{"slash migration failed", "slash.person@test.sageox.ai (on call)"},
		{"migration failed", "neighbor.person@test.sageox.ai (on call)"},
	} {
		assert.Contains(t, contents[index], expected.status, "status field erased from entry %d", index)
		assert.Contains(t, contents[index], expected.owner, "owner field erased from entry %d", index)
		assert.Contains(t, contents[index], "postgres://localhost:5432/app", "passwordless URL redacted from entry %d", index)
	}
	for index, secret := range secrets {
		assert.NotContains(t, contents[10+index], secret, "credential leaked from entry %d", 10+index)
	}
	assert.Contains(t, contents[9], strings.Repeat("row status=ok; ", 20_000), "long report was erased")
	assert.Contains(t, contents[9], "owner=ops@example.com", "long report tail was erased")
	assert.NotContains(t, contents[9], "[REDACTED_CONNECTION_STRING]", "passwordless URL was redacted")
	assert.False(t, strings.Contains(out, "secret@"), "password fragment leaked")
}

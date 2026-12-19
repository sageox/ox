package session

import (
	"os"
	"testing"
	"time"

	"github.com/sageox/ox/internal/lfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a later drop forgetting an earlier one, the list growing
// forever, or an unreadable list breaking the discard or ox status.
func TestDroppedSessions(t *testing.T) {
	ledger := t.TempDir()
	assert.Empty(t, DroppedSessions(ledger))
	require.NoError(t, RecordDroppedSessions("", []lfs.NativeSession{{ID: "a"}}), "no Ledger, nowhere to write")

	require.NoError(t, RecordDroppedSessions(ledger, []lfs.NativeSession{{ID: "a"}, {ID: ""}}))
	require.NoError(t, RecordDroppedSessions(ledger, []lfs.NativeSession{{ID: "b"}}))
	got := DroppedSessions(ledger)
	require.Len(t, got, 2)
	assert.WithinDuration(t, time.Now(), got["a"], time.Minute)

	require.NoError(t, os.WriteFile(droppedSessionsPath(ledger), []byte(`{"sessions":{"old":"2020-01-01T00:00:00Z"},"added_later":1}`), 0o600))
	require.NoError(t, RecordDroppedSessions(ledger, []lfs.NativeSession{{ID: "c"}}))
	assert.Equal(t, []string{"c"}, keysOfDropped(DroppedSessions(ledger)), "old entries go, unknown fields are ignored")

	require.NoError(t, os.WriteFile(droppedSessionsPath(ledger), []byte("{"), 0o600))
	assert.Empty(t, DroppedSessions(ledger))
}

func keysOfDropped(m map[string]time.Time) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}

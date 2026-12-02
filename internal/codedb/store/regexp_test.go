package store

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRegexp runs SQLite's REGEXP operator, which calls the regexp() function
// this package registers. Failure prevented: SQLite ships no regexp(), so
// every regex search codedb runs in SQL failed with "no such function: REGEXP".
func TestRegexp(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	for _, tc := range []struct {
		query string
		want  any
	}{
		{`SELECT 'handle' REGEXP '^hand'`, int64(1)},
		{`SELECT 'handle' REGEXP '^find'`, int64(0)},
		{`SELECT NULL REGEXP '^hand'`, nil},
	} {
		var got any
		require.NoError(t, db.QueryRow(tc.query).Scan(&got), tc.query)
		assert.Equal(t, tc.want, got, tc.query)
	}

	var got any
	err = db.QueryRow(`SELECT 'x' REGEXP '('`).Scan(&got)
	assert.ErrorContains(t, err, "error parsing regexp")
}

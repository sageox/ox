package glance

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertAgo checks that got is "ago" before the moment it was computed.
func assertAgo(t *testing.T, before, got time.Time, ago time.Duration) {
	t.Helper()
	assert.False(t, got.Before(before.Add(-ago)), "got %v, too old for %v ago", got, ago)
	assert.False(t, got.After(time.Now().Add(-ago)), "got %v, too new for %v ago", got, ago)
}

// Failure prevented: --since and --until select the wrong window, or garbage is accepted.
func TestParseTimeFlag(t *testing.T) {
	t.Parallel()
	relative := map[string]time.Duration{
		"3d": 72 * time.Hour, " 7d ": 168 * time.Hour, "2w": 336 * time.Hour,
		"24h": 24 * time.Hour, "30m": 30 * time.Minute,
	}
	for in, ago := range relative {
		before := time.Now()
		got, err := ParseTimeFlag(in)
		require.NoError(t, err, in)
		assertAgo(t, before, got, ago)
	}

	got, err := ParseTimeFlag("2025-03-04T10:00:00+02:00")
	require.NoError(t, err)
	assert.True(t, got.Equal(time.Date(2025, 3, 4, 8, 0, 0, 0, time.UTC)))

	got, err = ParseTimeFlag("2025-03-04")
	require.NoError(t, err)
	assert.Equal(t, time.Date(2025, 3, 4, 0, 0, 0, 0, time.Local), got, "a bare date means local midnight")

	for _, bad := range []string{"", "d", "xd", "1.5w", "yesterday", "2025-13-01"} {
		_, err := ParseTimeFlag(bad)
		assert.ErrorContains(t, err, "cannot parse", bad)
	}
}

// Failure prevented: glance repeats already-read activity or skips unread activity,
// and one ledger's checkpoint leaks into another's.
func TestCheckpointsRememberEachLedger(t *testing.T) {
	config := t.TempDir()
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("XDG_CONFIG_HOME", config)
	file := filepath.Join(config, "sageox", "glance", "checkpoint.json")

	before := time.Now()
	assertAgo(t, before, GetSince("/ledger/a"), DefaultWindow)

	before = time.Now()
	require.NoError(t, MarkRead("/ledger/a"))
	first := GetSince("/ledger/a")
	assertAgo(t, before, first, 0)
	require.FileExists(t, file)

	require.NoError(t, MarkRead("/ledger/b"))
	assert.True(t, GetSince("/ledger/a").Equal(first), "marking another ledger keeps this one")

	for _, corrupt := range []string{"{not json", "{}"} {
		require.NoError(t, os.WriteFile(file, []byte(corrupt), 0o600))
		before = time.Now()
		assertAgo(t, before, GetSince("/ledger/a"), DefaultWindow)
		require.NoError(t, MarkRead("/ledger/a"), "a damaged checkpoint file heals on the next read")
		before = time.Now().Add(-time.Second)
		assertAgo(t, before, GetSince("/ledger/a"), 0)
	}
}

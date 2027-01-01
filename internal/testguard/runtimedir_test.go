package testguard

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/testutil/gobuild"
)

// Failure prevented: a socket path too long for macOS, or a directory that two
// tests share and that stays behind.
func TestShortTempDir_IsShortOwnAndRemoved(t *testing.T) {
	var first, second string
	t.Run("in use", func(t *testing.T) {
		first, second = ShortTempDir(t), ShortTempDir(t)
		assert.NotEqual(t, first, second)
		assert.DirExists(t, first)
		// what the daemon adds to it: /sageox/daemon/daemon-<8 hex>.sock
		assert.Less(t, len(filepath.Join(first, "sageox", "daemon", "daemon-01234567.sock")), 104)
		require.NoError(t, os.WriteFile(filepath.Join(first, "left"), nil, 0o600))
	})
	assert.NoDirExists(t, first)
	assert.NoDirExists(t, second)
}

// Failure prevented: every process of a pooled run links ox again.
func TestBuildOxBinary_TakesTheRunsOwnBuild(t *testing.T) {
	shared := t.TempDir()
	t.Setenv(gobuild.SharedDirEnv, shared)
	t.Setenv(TestOxBinaryEnv, "")
	built := filepath.Join(shared, "ox")
	require.NoError(t, os.WriteFile(built, []byte("built earlier"), 0o555))
	want, err := os.Stat(built)
	require.NoError(t, err)
	got, err := os.Stat(BuildOxBinary(t, ""))
	require.NoError(t, err)
	assert.Equal(t, want.Size(), got.Size())
}

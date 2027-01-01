package gobuild

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: processes of one run each link the same command again, or
// run one another's half-written file.
func TestBuild_SharedDirectoryLinksOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("short: links an adapter")
	}
	shared := t.TempDir()
	t.Setenv(SharedDirEnv, shared)
	out := t.TempDir()
	paths := []string{filepath.Join(out, "a"), filepath.Join(out, "b"), filepath.Join(out, "c")}
	var wg sync.WaitGroup
	for _, dst := range paths {
		wg.Go(func() { assert.NoError(t, Build(dst, "cmd/ox-adapter-test")) })
	}
	wg.Wait()

	first, err := os.Stat(filepath.Join(shared, "ox-adapter-test"))
	require.NoError(t, err)
	for _, dst := range paths {
		info, err := os.Stat(dst)
		require.NoError(t, err)
		assert.True(t, os.SameFile(first, info), "%s must be the one linked binary", dst)
	}
}

func TestBuild_ReportsTheCompilerError(t *testing.T) {
	t.Setenv(SharedDirEnv, t.TempDir())
	err := Build(filepath.Join(t.TempDir(), "x"), "cmd/no-such-command")
	require.ErrorContains(t, err, "no-such-command")
}

// Failure prevented: a test that needs its own build settings gets another
// test's binary, or the other way round.
func TestBuild_FlagsMakeACommandOfTheirOwn(t *testing.T) {
	if testing.Short() {
		t.Skip("short: links an adapter twice")
	}
	t.Setenv(SharedDirEnv, t.TempDir())
	out := t.TempDir()
	plain, stripped := filepath.Join(out, "plain"), filepath.Join(out, "stripped")
	require.NoError(t, Build(plain, "cmd/ox-adapter-test"))
	require.NoError(t, Build(stripped, "cmd/ox-adapter-test", "-ldflags", "-s -w"))
	a, err := os.Stat(plain)
	require.NoError(t, err)
	b, err := os.Stat(stripped)
	require.NoError(t, err)
	assert.Less(t, b.Size(), a.Size())
}

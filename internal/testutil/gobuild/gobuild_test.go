package gobuild

import (
	"debug/elf"
	"debug/macho"
	"os"
	"path/filepath"
	"runtime"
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

// Failure prevented: every run goes back to writing debug information nobody
// reads, which doubles the time to link ox.
func TestBuild_LeavesOutDebugInformation(t *testing.T) {
	if testing.Short() {
		t.Skip("short: links an adapter")
	}
	out := filepath.Join(t.TempDir(), "adapter")
	require.NoError(t, Build(out, "cmd/ox-adapter-test"))
	var sections []string
	switch runtime.GOOS {
	case "linux":
		f, err := elf.Open(out)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		for _, s := range f.Sections {
			sections = append(sections, s.Name)
		}
	case "darwin":
		f, err := macho.Open(out)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		for _, s := range f.Sections {
			sections = append(sections, s.Name)
		}
	default:
		t.Skip("reads ELF and Mach-O only")
	}
	require.NotEmpty(t, sections)
	for _, name := range sections {
		assert.NotRegexp(t, `^(\.|__)z?debug_(info|line)`, name)
	}
}

// Failure prevented: where the shared directory and the test's own are on
// different file systems, no link is possible and the test gets no binary, or
// one it cannot run.
func TestCopyFile_MakesAnExecutableCopy(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	require.NoError(t, os.WriteFile(src, []byte("binary"), 0o555))
	require.NoError(t, copyFile(src, dst))
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "binary", string(got))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(dst)
		require.NoError(t, err)
		assert.NotZero(t, info.Mode().Perm()&0o100, "the copy must be executable")
	}

	require.ErrorIs(t, copyFile(filepath.Join(dir, "missing"), dst), os.ErrNotExist)
	require.ErrorIs(t, copyFile(src, filepath.Join(dir, "missing", "dst")), os.ErrNotExist)
	require.Error(t, copyFile(dir, dst), "a directory has no bytes to copy")
}

// Failure prevented: a build that could not deliver its binary reports success,
// and the test fails later for a reason that names something else.
func TestBuild_ReportsEveryFailure(t *testing.T) {
	out := t.TempDir()
	t.Run("without a shared directory", func(t *testing.T) {
		t.Setenv(SharedDirEnv, "")
		require.ErrorContains(t, Build(filepath.Join(out, "x"), "cmd/no-such-command"), "no-such-command")
	})
	t.Run("the shared directory is gone", func(t *testing.T) {
		t.Setenv(SharedDirEnv, filepath.Join(out, "gone"))
		require.ErrorContains(t, Build(filepath.Join(out, "x"), "cmd/ox"), "lock shared cmd/ox")
	})
	t.Run("nowhere to put the binary", func(t *testing.T) {
		shared := t.TempDir()
		t.Setenv(SharedDirEnv, shared)
		require.NoError(t, os.WriteFile(filepath.Join(shared, "ox"), []byte("built earlier"), 0o555))
		require.ErrorIs(t, Build(filepath.Join(out, "gone", "ox"), "cmd/ox"), os.ErrNotExist)
	})
}

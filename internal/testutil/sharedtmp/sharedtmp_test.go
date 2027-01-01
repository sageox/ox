//go:build !windows

package sharedtmp

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivate_CreatesAndReusesAPrivateDirectory(t *testing.T) {
	want := filepath.Join(t.TempDir(), "shared")
	for range 2 {
		got, err := private(want)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	info, err := os.Stat(want)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

// Failure prevented: tests run a program that another user of the machine put
// where the shared one belongs.
func TestPrivate_RefusesWhatAnotherUserCouldControl(t *testing.T) {
	root := t.TempDir()
	mine := filepath.Join(root, "mine")
	require.NoError(t, os.Mkdir(mine, 0o700))
	for name, plant := range map[string]func(path string) error{
		"a link":                 func(path string) error { return os.Symlink(mine, path) },
		"a file":                 func(path string) error { return os.WriteFile(path, nil, 0o600) },
		"writable by the group":  func(path string) error { return makeDir(path, 0o770) },
		"writable by every user": func(path string) error { return makeDir(path, 0o777) },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "shared")
			require.NoError(t, plant(path))
			_, err := private(path)
			require.ErrorContains(t, err, "only this user can write")
		})
	}
	t.Run("another user's", func(t *testing.T) {
		info, err := os.Lstat(mine)
		require.NoError(t, err)
		require.True(t, ownedOnlyBy(info, os.Getuid()))
		require.False(t, ownedOnlyBy(info, os.Getuid()+1))
	})
}

func makeDir(path string, mode os.FileMode) error {
	if err := os.Mkdir(path, 0o700); err != nil {
		return err
	}
	return os.Chmod(path, mode) // Mkdir's mode is cut by the umask
}

// Failure prevented: two users of one machine name the same directory, and the
// second can never run the tests.
func TestDir_IsNamedForTheUserInsideTheTempDirectory(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	got, err := Dir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(temp, "ox-test-shared-"+strconv.Itoa(os.Getuid())), got)
	assert.DirExists(t, got)

	t.Setenv("TMPDIR", filepath.Join(temp, "gone"))
	_, err = Dir()
	require.ErrorIs(t, err, os.ErrNotExist)
}

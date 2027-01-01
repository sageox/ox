// Package sharedtmp names the directory where this user's test processes share
// files they will execute.
package sharedtmp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Dir returns the directory, creating it on first use. On Linux the temp
// directory is open to every user and the name is predictable, so a directory
// that is not this user's alone is refused: whatever is in it would run as them.
func Dir() (string, error) {
	return private(filepath.Join(os.TempDir(), fmt.Sprintf("ox-test-shared-%d", os.Getuid())))
}

func private(dir string) (string, error) {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(dir) // not Stat: a link could lead to another user's directory
	if err != nil {
		return "", err
	}
	if !info.IsDir() || !ownedOnlyByMe(info) {
		return "", fmt.Errorf("%s is not a directory that only this user can write (%v): remove it and run the tests again", dir, info.Mode())
	}
	return dir, nil
}

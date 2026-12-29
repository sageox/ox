package config

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
)

// openProjectConfigDir pins .sageox beneath the checkout. Match the directory
// identity after opening so a concurrent symlink swap cannot redirect I/O.
func openProjectConfigDir(gitRoot string, create bool) (*os.Root, error) {
	repo, err := os.OpenRoot(gitRoot)
	if err != nil {
		return nil, err
	}
	defer repo.Close()

	info, err := repo.Lstat(sageoxDir)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := repo.Mkdir(sageoxDir, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, err = repo.Lstat(sageoxDir)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("refusing non-directory or symlink .sageox")
	}
	dir, err := repo.OpenRoot(sageoxDir)
	if err != nil {
		return nil, err
	}
	actual, err := dir.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		_ = dir.Close()
		return nil, errors.New(".sageox directory changed while opening")
	}
	return dir, nil
}

func statProjectConfigFile(dir *os.Root, name string) (os.FileInfo, error) {
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing non-regular or symlink config file %q", name)
	}
	return info, nil
}

func readProjectConfigFile(dir *os.Root, name string) ([]byte, error) {
	info, err := statProjectConfigFile(dir, name)
	if err != nil {
		return nil, err
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return nil, fmt.Errorf("config file %q changed while opening", name)
	}
	return io.ReadAll(f)
}

// writeProjectConfigFile rejects existing links and replaces the leaf atomically.
// Unlike the general-purpose fileutil writers, config writes must not preserve
// symlinks. Every operation stays relative to the verified directory handle.
func writeProjectConfigFile(dir *os.Root, name string, data []byte) error {
	perm := os.FileMode(0600)
	info, err := statProjectConfigFile(dir, name)
	if err == nil {
		perm = info.Mode().Perm()
		if perm&0200 == 0 {
			return fmt.Errorf("refusing to replace read-only config file %q", name)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	tmpName := ".tmp-" + rand.Text()
	tmp, err := dir.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Remove(tmpName) }()
	defer tmp.Close()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Rename replaces (rather than follows) a symlink installed after Lstat.
	if err := dir.Rename(tmpName, name); err != nil {
		return err
	}
	if d, err := dir.Open("."); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

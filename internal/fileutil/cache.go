package fileutil

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// WriteCacheFile atomically writes cachePath beneath repoRoot/.sageox/cache.
// repoRoot is the trusted checkout root; every directory below it is opened
// without accepting symlink redirects. write must finish all verification
// before returning nil. A destination symlink is replaced, never followed.
func WriteCacheFile(repoRoot, cachePath string, write func(io.Writer) error) error {
	if repoRoot == "" {
		return errors.New("missing cache repository root")
	}
	rel, err := filepath.Rel(filepath.Join(repoRoot, ".sageox", "cache"), cachePath)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return fmt.Errorf("invalid cache path %q", cachePath)
	}
	parent, err := os.OpenRoot(repoRoot)
	if err != nil {
		return err
	}
	// Pin one component at a time, including .sageox and cache themselves.
	for _, part := range strings.Split(filepath.Join(".sageox", "cache", filepath.Dir(rel)), string(filepath.Separator)) {
		next, err := openCacheDir(parent, part)
		_ = parent.Close()
		if err != nil {
			return fmt.Errorf("open cache directory %q: %w", part, err)
		}
		parent = next
	}
	defer parent.Close()

	tmpName := ".tmp-" + rand.Text()
	tmp, err := parent.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create cache temp file: %w", err)
	}
	defer func() { _ = parent.Remove(tmpName) }()
	defer tmp.Close()
	if err := write(tmp); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Both names are single components relative to the pinned parent. Rename
	// replaces a final symlink itself, including one planted during the write.
	if err := parent.Rename(tmpName, filepath.Base(rel)); err != nil {
		return fmt.Errorf("publish cache file: %w", err)
	}
	if d, err := parent.Open("."); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func openCacheDir(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("not a real directory: %s", name)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	// Lstat alone is not sufficient: compare the opened handle's identity to
	// reject a directory-to-symlink swap between the check and open. All later
	// operations use this handle, never the checked pathname.
	actual, err := child.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		_ = child.Close()
		return nil, fmt.Errorf("cache directory changed while opening %q", name)
	}
	return child, nil
}

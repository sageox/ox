package fileutil

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func cacheTestWrite(data string) func(io.Writer) error {
	return func(w io.Writer) error {
		_, err := io.WriteString(w, data)
		return err
	}
}

func cacheTestContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("read %s: got %q, %v; want %q", path, got, err, want)
	}
}

func cacheTestSymlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestWriteCacheFile_OrdinaryCheckout(t *testing.T) {
	repo := t.TempDir()
	// No ox checkout marker or core.symlinks setting is required.
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo, ".sageox", "cache", "images", "frame.jpg")
	for _, content := range []string{"original", "replacement"} {
		if err := WriteCacheFile(repo, path, cacheTestWrite(content)); err != nil {
			t.Fatal(err)
		}
		cacheTestContent(t, path, content)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 || entries[0].Name() != "frame.jpg" {
		t.Fatalf("unexpected cache entries: %v, %v", entries, err)
	}
}

func TestWriteCacheFile_RejectsSymlinkParents(t *testing.T) {
	for _, component := range []string{".sageox", ".sageox/cache", ".sageox/cache/images"} {
		for _, targetKind := range []string{"outside", "inside"} {
			for _, linkKind := range []string{"absolute", "relative"} {
				t.Run(component+"/"+targetKind+"/"+linkKind, func(t *testing.T) {
					repo, target := t.TempDir(), t.TempDir()
					if targetKind == "inside" {
						target = filepath.Join(repo, "source")
						if err := os.Mkdir(target, 0o755); err != nil {
							t.Fatal(err)
						}
					}
					victim := filepath.Join(target, "frame.jpg")
					if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
						t.Fatal(err)
					}
					link := filepath.Join(repo, filepath.FromSlash(component))
					if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
						t.Fatal(err)
					}
					linkTarget := target
					if linkKind == "relative" {
						var err error
						linkTarget, err = filepath.Rel(filepath.Dir(link), target)
						if err != nil {
							t.Fatal(err)
						}
					}
					cacheTestSymlink(t, linkTarget, link)
					path := filepath.Join(repo, ".sageox", "cache", "images", "frame.jpg")
					err := WriteCacheFile(repo, path, func(io.Writer) error {
						t.Fatal("write called through a symlinked cache parent")
						return nil
					})
					if err == nil {
						t.Fatal("accepted symlinked cache parent")
					}
					cacheTestContent(t, victim, "keep")
					entries, err := os.ReadDir(target)
					if err != nil || len(entries) != 1 {
						t.Fatalf("created files outside cache: %v, %v", entries, err)
					}
				})
			}
		}
	}
}

func TestWriteCacheFile_ReplacesLeafAndIgnoresPredictableTempSymlinks(t *testing.T) {
	repo := t.TempDir()
	path := filepath.Join(repo, ".sageox", "cache", "frame.jpg")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	cacheTestSymlink(t, victim, path)
	cacheTestSymlink(t, victim, path+".tmp")
	if err := WriteCacheFile(repo, path, cacheTestWrite("download")); err != nil {
		t.Fatal(err)
	}
	cacheTestContent(t, victim, "keep")
	cacheTestContent(t, path, "download")
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("destination symlink was not replaced: %v, %v", info, err)
	}
	if _, err := os.Readlink(path + ".tmp"); err != nil {
		t.Fatalf("predictable temp symlink was touched: %v", err)
	}
}

func TestWriteCacheFile_WriteFailureCleansUp(t *testing.T) {
	repo := t.TempDir()
	path := filepath.Join(repo, ".sageox", "cache", "frame.jpg")
	if err := WriteCacheFile(repo, path, cacheTestWrite("original")); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("verification failed after streaming")
	err := WriteCacheFile(repo, path, func(w io.Writer) error {
		if _, err := io.WriteString(w, "unverified download"); err != nil {
			t.Fatal(err)
		}
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("got %v, want %v", err, failed)
	}
	cacheTestContent(t, path, "original")
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("leftover temporary files: %v, %v", entries, err)
	}
}

func TestWriteCacheFile_PinsParentDuringWrite(t *testing.T) {
	repo, outside := t.TempDir(), t.TempDir()
	parent := filepath.Join(repo, ".sageox", "cache", "images")
	path := filepath.Join(parent, "frame.jpg")
	err := WriteCacheFile(repo, path, func(w io.Writer) error {
		// Swap the pathname after the writer has opened the parent. All writes,
		// cleanup and publication must still operate on the original directory.
		if err := os.Rename(parent, parent+"-original"); err != nil {
			t.Skipf("cannot rename an open directory on this platform: %v", err)
		}
		cacheTestSymlink(t, outside, parent)
		return cacheTestWrite("download")(w)
	})
	if err != nil {
		t.Fatal(err)
	}
	cacheTestContent(t, filepath.Join(parent+"-original", "frame.jpg"), "download")
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("write escaped pinned cache parent: %v, %v", entries, err)
	}
}

func TestWriteCacheFile_RejectsPathsOutsideCache(t *testing.T) {
	repo := t.TempDir()
	for _, path := range []string{repo, filepath.Join(repo, "source"), filepath.Join(repo, ".sageox", "cache"), filepath.Join(t.TempDir(), "file")} {
		if err := WriteCacheFile(repo, path, cacheTestWrite("bad")); err == nil {
			t.Errorf("accepted path %q outside cache", path)
		}
	}
}

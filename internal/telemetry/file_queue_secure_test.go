package telemetry

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func queueTestDir(t *testing.T) string {
	t.Helper()
	// System temporary directories can have a symlink prefix (e.g. macOS /var).
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOpenQueueFile_RejectsSymlinks(t *testing.T) {
	for _, component := range []string{"file", "parent", "ancestor"} {
		t.Run(component, func(t *testing.T) {
			dir := queueTestDir(t)
			outside := queueTestDir(t)
			path := filepath.Join(dir, "queue.jsonl")
			sentinel := filepath.Join(outside, "queue.jsonl")
			data := bytes.Repeat([]byte("sentinel\n"), 150000)
			if err := os.WriteFile(sentinel, data, 0600); err != nil {
				t.Fatal(err)
			}
			link, target := path, sentinel
			if component != "file" {
				link, target = filepath.Join(dir, "link"), outside
				path = filepath.Join(link, "queue.jsonl")
				if component == "ancestor" {
					path = filepath.Join(link, "new", "queue.jsonl")
				}
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			for _, flag := range []int{os.O_WRONLY | os.O_APPEND | os.O_CREATE, os.O_RDONLY, os.O_WRONLY} {
				if f, err := openQueueFile(path, flag); err == nil {
					f.Close()
					t.Fatal("opened a symlinked queue")
				}
			}
			got, err := os.ReadFile(sentinel)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("external sentinel changed: %v", err)
			}
			if _, err := os.Stat(filepath.Join(outside, "new")); !os.IsNotExist(err) {
				t.Fatal("created a directory through an ancestor symlink")
			}
		})
	}
}

func TestOpenQueueFile_PinsValidatedHandle(t *testing.T) {
	for _, component := range []string{"file", "parent"} {
		t.Run(component, func(t *testing.T) {
			dir := filepath.Join(queueTestDir(t), "private")
			path := filepath.Join(dir, "queue.jsonl")
			f, err := openQueueFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			outside := queueTestDir(t)
			sentinel := filepath.Join(outside, "queue.jsonl")
			data := []byte("leave this file alone")
			if err := os.WriteFile(sentinel, data, 0600); err != nil {
				t.Fatal(err)
			}
			link, target := path, sentinel
			if component == "parent" {
				link, target = dir, outside
			}
			if err := os.Rename(link, link+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(0); err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write([]byte("event\n")); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(sentinel)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("handle followed substituted symlink: %v", err)
			}
		})
	}
}

func TestOpenQueueFile_RejectsNonRegularFile(t *testing.T) {
	path := filepath.Join(queueTestDir(t), "queue.jsonl")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []int{os.O_WRONLY | os.O_APPEND | os.O_CREATE, os.O_RDONLY, os.O_WRONLY} {
		if f, err := openQueueFile(path, flag); err == nil {
			f.Close()
			t.Fatal("opened a non-regular queue")
		}
	}
}

func TestOpenQueueFile_RejectsUnsafeInputsAndPermissions(t *testing.T) {
	dir := queueTestDir(t)
	privateDir := filepath.Join(dir, "private")
	if err := os.Mkdir(privateDir, 0700); err != nil {
		t.Fatal(err)
	}

	// Relative path and O_TRUNC are always rejected.
	if f, err := openQueueFile("relative/queue.jsonl", os.O_RDONLY); !errors.Is(err, errUnsafeQueue) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("relative path: got err=%v, want %v", err, errUnsafeQueue)
	}
	if f, err := openQueueFile(filepath.Join(privateDir, "queue.jsonl"), os.O_WRONLY|os.O_TRUNC); !errors.Is(err, errUnsafeQueue) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("O_TRUNC: got err=%v, want %v", err, errUnsafeQueue)
	}

	// Missing file in an existing private directory returns os.ErrNotExist.
	if f, err := openQueueFile(filepath.Join(privateDir, "missing.jsonl"), os.O_RDONLY); !errors.Is(err, os.ErrNotExist) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("missing file: got err=%v, want os.ErrNotExist", err)
	}

	// Redundant separators in directory path still open cleanly.
	subDir := privateDir + string(filepath.Separator) + string(filepath.Separator) + "sub"
	if root, err := openQueueDir(subDir, true); err != nil {
		t.Fatalf("openQueueDir with redundant separator failed: %v", err)
	} else {
		_ = root.Close()
	}

	if runtime.GOOS != "windows" {
		// Non-private file permissions (0644) must be rejected.
		worldReadable := filepath.Join(privateDir, "public.jsonl")
		if err := os.WriteFile(worldReadable, []byte("{}\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(worldReadable, 0644); err != nil {
			t.Fatal(err)
		}
		if f, err := openQueueFile(worldReadable, os.O_RDONLY); !errors.Is(err, errUnsafeQueue) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("world-readable file: got err=%v, want %v", err, errUnsafeQueue)
		}

		// Non-private directory permissions (0755) must be rejected.
		publicDir := filepath.Join(privateDir, "publicdir")
		if err := os.Mkdir(publicDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(publicDir, 0755); err != nil {
			t.Fatal(err)
		}
		if f, err := openQueueFile(filepath.Join(publicDir, "queue.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND); !errors.Is(err, errUnsafeQueue) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("public dir: got err=%v, want %v", err, errUnsafeQueue)
		}

		// Read-only parent directory propagates Mkdir / OpenFile permission errors.
		if os.Geteuid() != 0 {
			roDir := filepath.Join(privateDir, "readonly")
			if err := os.Mkdir(roDir, 0500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(roDir, 0700) })

			if f, err := openQueueFile(filepath.Join(roDir, "nested", "queue.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND); err == nil {
				f.Close()
				t.Fatal("expected Mkdir error in read-only parent dir")
			}
			if f, err := openQueueFile(filepath.Join(roDir, "queue.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND); err == nil {
				f.Close()
				t.Fatal("expected OpenFile error in read-only dir")
			}

			// Inaccessible directory (0000) passes Lstat but fails OpenRoot.
			noAccessDir := filepath.Join(privateDir, "noaccess")
			if err := os.Mkdir(noAccessDir, 0000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(noAccessDir, 0700) })

			if f, err := openQueueFile(filepath.Join(noAccessDir, "queue.jsonl"), os.O_RDONLY); err == nil {
				f.Close()
				t.Fatal("expected OpenRoot error on 0000 dir")
			}
		}
	}

	// openLegacyQueueFile rejects relative paths and missing project roots.
	if root, f, err := openLegacyQueueFile("relative/project"); !errors.Is(err, errUnsafeQueue) {
		if f != nil {
			_ = f.Close()
		}
		if root != nil {
			_ = root.Close()
		}
		t.Fatalf("relative legacy root: got err=%v, want %v", err, errUnsafeQueue)
	}
	if root, f, err := openLegacyQueueFile(filepath.Join(dir, "missing-project")); err == nil {
		_ = f.Close()
		_ = root.Close()
		t.Fatal("expected error for missing legacy project root")
	}
}

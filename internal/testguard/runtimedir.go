package testguard

import (
	"os"
	"runtime"
	"testing"
)

// ShortTempDir returns a temp directory of the test's own whose path is short
// enough to hold a Unix socket: macOS caps a socket path at 104 bytes, and
// t.TempDir there already uses most of that. Never use /tmp itself as
// XDG_RUNTIME_DIR: two test processes then serve the same daemon socket, and
// each can answer, or close, the other's connections.
func ShortTempDir(t testing.TB) string {
	t.Helper()
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = ""
	}
	dir, err := os.MkdirTemp(root, "ox-t-")
	if err != nil {
		t.Fatalf("short temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

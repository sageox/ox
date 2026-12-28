package session

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func preserveGoCacheEnv() {
	vars := []string{"GOCACHE", "GOMODCACHE", "GOPATH"}
	missing := false
	for _, k := range vars {
		if os.Getenv(k) == "" {
			missing = true
			break
		}
	}
	if !missing {
		return
	}
	out, err := exec.Command("go", append([]string{"env"}, vars...)...).Output()
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimRight(string(out), "\r\n"), "\n")
	for i, k := range vars {
		if i < len(lines) && os.Getenv(k) == "" {
			if val := strings.TrimSpace(lines[i]); val != "" {
				_ = os.Setenv(k, val)
			}
		}
	}
}

func TestMain(m *testing.M) {
	// Preserve Go's build and module caches before redirecting HOME to the
	// test sandbox so child `go build` calls reuse the host caches instead of
	// re-downloading modules and recompiling the stdlib into the temp dir.
	preserveGoCacheEnv()

	// StartRecording writes the started-recordings registry to the ox data
	// directory. A test's HOME does not move it: paths resolves the home once
	// per process, so without this every test's entry lands in the
	// developer's real registry (or wherever an exported XDG_DATA_HOME points).
	// Tests that need their own data directory still t.Setenv it.
	sandbox, err := os.MkdirTemp("", "ox-session-tests-data-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "internal/session tests: cannot create a data sandbox: %v\n", err)
		os.Exit(1)
	}
	_ = os.Setenv("XDG_DATA_HOME", sandbox)
	// paths resolves the home once too; an idle end marker is also written
	// under its default cache, which must not be the developer's.
	_ = os.Setenv("HOME", sandbox)
	code := m.Run()
	_ = os.RemoveAll(sandbox)
	os.Exit(code)
}

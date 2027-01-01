// Package gobuild compiles this module's commands for tests that run the real
// executable.
package gobuild

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/gofrs/flock"
)

// SharedDirEnv names a directory where the processes of one test run keep the
// commands they build. scripts/test_pool.py sets it: linking ox takes seconds,
// and a run has a few dozen processes that need it.
const SharedDirEnv = "OX_TEST_SHARED_BIN_DIR"

const module = "github.com/sageox/ox/"

// Build compiles the command at pkg (such as "cmd/ox") to dst, with cgo off as
// releases are.
//
// Within a pooled run the command is linked once, and every dst is a hard link
// to it: each test still has its own path. The file is read-only, so a test
// that means to change a binary must copy it.
//
// flags are extra go build flags; each set of them is a command of its own.
// Keep them the same for every process, or each one links (and compiles the
// command's main package) again.
func Build(dst, pkg string, flags ...string) error {
	shared := os.Getenv(SharedDirEnv)
	if shared == "" {
		return compile(dst, pkg, flags)
	}
	name := path.Base(pkg)
	if len(flags) > 0 {
		name += fmt.Sprintf("-%x", sha256.Sum256([]byte(strings.Join(flags, "\x00"))))
	}
	built := filepath.Join(shared, name)
	lock := flock.New(built + ".lock")
	if err := lock.Lock(); err != nil {
		return fmt.Errorf("lock shared %s: %w", pkg, err)
	}
	defer func() { _ = lock.Unlock() }()
	if _, err := os.Stat(built); err != nil {
		partial := built + ".partial"
		if err := compile(partial, pkg, flags); err != nil {
			return err
		}
		if err := os.Chmod(partial, 0o555); err != nil { //nolint:gosec // an executable
			return err
		}
		if err := os.Rename(partial, built); err != nil {
			return err
		}
	}
	if os.Link(built, dst) == nil {
		return nil
	}
	return copyFile(built, dst) // another file system
}

func compile(dst, pkg string, flags []string) error {
	// Releases carry no debug info, and writing it doubles the time to link ox.
	// Before flags, so a caller's own -ldflags wins.
	args := append([]string{"build", "-ldflags=-w", "-o", dst}, flags...)
	cmd := exec.Command("go", append(args, module+pkg)...) //nolint:gosec // test helper, packages of this module
	cmd.Dir = moduleRoot()
	cmd.Env = append(Env(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go build %s: %w\n%s", pkg, err, out)
	}
	return nil
}

// Env is the environment for a test's own go build: the run's, without the
// compiler experiment scripts/test_pool.py builds race tests with. That one
// would rebuild the standard library and give a binary unlike the shipped one.
func Env() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool { // safe: for go build only, never runs ox
		return strings.HasPrefix(kv, "GOEXPERIMENT=")
	})
}

func moduleRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

func copyFile(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // path built above
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755) //nolint:gosec // an executable
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

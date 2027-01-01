package secretguard

import (
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"testing"
)

// Failure prevented: every ox command, hook and adapter compiles the whole rule
// catalog at startup again. Compiling it makes about 86,000 allocations; the
// package's own expressions make a few thousand, on any machine.
func TestStartupDoesNotCompileTheCatalog(t *testing.T) {
	t.Parallel()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "GODEBUG=inittrace=1") // safe: runs no test, only package initialization
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	m := regexp.MustCompile(`init github\.com/sageox/ox/internal/secretguard @.* (\d+) allocs`).FindSubmatch(out)
	if m == nil {
		t.Fatalf("no startup trace for this package in: %s", out)
	}
	allocs, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("startup allocations: %d", allocs)
	if allocs > 20_000 {
		t.Fatalf("startup made %d allocations: the catalog is compiled before anything is scanned", allocs)
	}
}

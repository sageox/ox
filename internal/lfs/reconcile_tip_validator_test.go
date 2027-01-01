package lfs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/stretchr/testify/require"
)

// countingGitOnPath puts a git shim first on PATH that appends every
// invocation's subcommand to a log, so a test can count subprocesses.
func countingGitOnPath(t *testing.T) (logPath string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	shimDir := t.TempDir()
	logPath = filepath.Join(shimDir, "calls.log")
	shim := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in cat-file) echo cat-file >> %q;; esac; done\nexec %q \"$@\"\n", logPath, realGit)
	require.NoError(t, fakecli.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0o755))
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

func catFileCalls(t *testing.T, logPath string) int {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	return strings.Count(string(data), "cat-file")
}

// A long unpushed history of plain-git data files must not cost one cat-file
// per blob: only session artifacts at the tip need inspection.
func TestValidateUnpushedTip_LongHistoryOfDataFilesIsCheap(t *testing.T) {
	useBundledSessionRules(t)
	if runtime.GOOS == "windows" {
		t.Skip("sh git shim is not portable to Windows")
	}
	if testing.Short() {
		t.Skip("short: creates 300 commits")
	}
	ledger, _ := initLedgerWithRemote(t)

	const commits = 300
	branch := git(t, ledger, "symbolic-ref", "HEAD")
	var stream strings.Builder
	for i := 0; i < commits; i++ {
		rel := fmt.Sprintf("data/github/2026/09/pr-%d.json", i)
		body := fmt.Sprintf(`{"n":%d}`, i)
		msg := fmt.Sprintf("data %d", i)
		fmt.Fprintf(&stream, "commit %s\n", branch)
		fmt.Fprintf(&stream, "committer Test <test@test.local> %d +0000\n", 1700000000+i)
		fmt.Fprintf(&stream, "data %d\n%s\n", len(msg), msg)
		if i == 0 {
			fmt.Fprintf(&stream, "from %s^0\n", branch)
		}
		fmt.Fprintf(&stream, "M 100644 inline %s\n", rel)
		fmt.Fprintf(&stream, "data %d\n%s\n", len(body), body)
	}
	fastImport := exec.Command("git", "fast-import", "--quiet")
	fastImport.Dir = ledger
	fastImport.Stdin = strings.NewReader(stream.String())
	out, importErr := fastImport.CombinedOutput()
	require.NoError(t, importErr, "git fast-import: %s", string(out))
	git(t, ledger, "reset", "--hard", "-q", "HEAD")
	// raw session artifact at the tip where an LFS pointer belongs
	require.NoError(t, os.MkdirAll(filepath.Join(ledger, "sessions", "s1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ledger, "sessions", "s1", "raw.jsonl"), []byte("raw transcript, not a pointer\n"), 0o644))
	git(t, ledger, "add", "sessions/s1/raw.jsonl")
	git(t, ledger, "commit", "-q", "-m", "session", "--no-verify")

	upstream := git(t, ledger, "rev-parse", "--abbrev-ref", "@{upstream}")
	logPath := countingGitOnPath(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	err := ValidateUnpushedTip(ctx, ledger, upstream)
	elapsed := time.Since(start)

	require.Error(t, err, "raw session artifact at the tip must still be rejected")
	require.Contains(t, err.Error(), "sessions/s1/raw.jsonl")
	calls := catFileCalls(t, logPath)
	t.Logf("cat-file calls=%d elapsed=%s", calls, elapsed)
	require.LessOrEqual(t, calls, 2, "validator must inspect only session artifacts, not every unpushed data blob")
}

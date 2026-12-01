package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckLedgerStrandedAutostash(t *testing.T) {
	skipIntegration(t)
	// a space and an apostrophe: the hints must survive being pasted into a shell
	repo := filepath.Join(t.TempDir(), "it's a ledger")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	mustRunGit(t, repo, "init", "--initial-branch=main")
	mustRunGit(t, repo, "config", "user.email", "person@test.sageox.ai")
	mustRunGit(t, repo, "config", "user.name", "Person A")
	file := filepath.Join(repo, "meta.json")
	require.NoError(t, os.WriteFile(file, []byte("base\n"), 0o644))
	mustRunGit(t, repo, "add", "meta.json")
	mustRunGit(t, repo, "commit", "-m", "base")

	park := func(content, message string) {
		require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
		oid, err := runIsolatedGit(t, repo, "stash", "create")
		require.NoError(t, err)
		mustRunGit(t, repo, "stash", "store", "-m", message, strings.TrimSpace(oid))
		mustRunGit(t, repo, "checkout", "--", "meta.json")
	}

	clean := checkLedgerStrandedAutostashAt(repo)
	assert.True(t, clean.passed)
	assert.False(t, clean.warning, "no stash, no warning")

	park("someone's own work\n", "WIP on main: my own stash")
	assert.False(t, checkLedgerStrandedAutostashAt(repo).warning, "a user's own stash is not an autostash")

	park("one\n", "autostash")
	park("two\n", "autostash")
	// newest: a stranded autostash whose only content is a STAGED NEW file, which
	// lives in the stash's index snapshot (^2) and in no worktree diff of HEAD
	require.NoError(t, os.WriteFile(filepath.Join(repo, "staged-murmur.json"), []byte("{}\n"), 0o644))
	mustRunGit(t, repo, "add", "staged-murmur.json")
	oid, err := runIsolatedGit(t, repo, "stash", "create")
	require.NoError(t, err)
	mustRunGit(t, repo, "stash", "store", "-m", "autostash", strings.TrimSpace(oid))
	mustRunGit(t, repo, "rm", "-q", "--cached", "staged-murmur.json")
	require.NoError(t, os.Remove(filepath.Join(repo, "staged-murmur.json")))
	got := checkLedgerStrandedAutostashAt(repo)
	assert.True(t, got.passed, "a warning, not a failure")
	assert.True(t, got.warning)
	assert.Equal(t, CheckSlugLedgerStrandedAutostash, got.slug)
	assert.Contains(t, got.message, "3 autostash entries")
	assert.Contains(t, got.detail, "stash show --name-only stash@{0}")
	assert.Contains(t, got.detail, "git -C "+shellQuote(repo)+" ", "the ledger path must be shell-quoted")
	// a stash keeps the staged state as its second parent; a staged add lives only there
	assert.Contains(t, got.detail, "stash@{0}^2", "recovery guidance must cover the saved index")
	assert.Contains(t, got.detail, "both")

	// every hinted command must run as pasted (the path is one shell argument),
	// and the index command must surface the staged-only file
	hinted := func(prefix string) string {
		for _, line := range strings.Split(got.detail, "\n") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
				return strings.TrimSpace(rest)
			}
		}
		t.Fatalf("no %q line in:\n%s", prefix, got.detail)
		return ""
	}
	index := hinted("Staged changes (the saved index): ")
	out, runErr := exec.Command("sh", "-c", index).CombinedOutput()
	require.NoError(t, runErr, "%s\n%s", index, out)
	assert.Contains(t, string(out), "staged-murmur.json", "the ^2 guidance must surface the staged add")
	worktree := hinted("Worktree changes: ")
	worktree = strings.TrimSpace(strings.SplitN(worktree, "   (oldest", 2)[0])
	out, runErr = exec.Command("sh", "-c", worktree).CombinedOutput()
	require.NoError(t, runErr, "%s\n%s", worktree, out)

	// detection only: the stashes are all still there
	list, err := runIsolatedGit(t, repo, "stash", "list")
	require.NoError(t, err)
	assert.Equal(t, 4, strings.Count(strings.TrimSpace(list), "\n")+1)
}

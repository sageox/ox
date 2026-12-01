package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckLedgerStrandedAutostash(t *testing.T) {
	skipIntegration(t)
	repo := t.TempDir()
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
	got := checkLedgerStrandedAutostashAt(repo)
	assert.True(t, got.passed, "a warning, not a failure")
	assert.True(t, got.warning)
	assert.Equal(t, CheckSlugLedgerStrandedAutostash, got.slug)
	assert.Contains(t, got.message, "2 autostash entries")
	assert.Contains(t, got.detail, "stash show --name-only stash@{0}")
	assert.Contains(t, got.detail, "git -C "+shellQuote(repo)+" ", "the ledger path must be shell-quoted")
	// a stash keeps the staged state as its second parent; a staged add lives only there
	assert.Contains(t, got.detail, "stash@{0}^2", "recovery guidance must cover the saved index")
	assert.Contains(t, got.detail, "both")

	// detection only: the stashes are all still there
	out, err := runIsolatedGit(t, repo, "stash", "list")
	require.NoError(t, err)
	assert.Equal(t, 3, strings.Count(strings.TrimSpace(out), "\n")+1)
}

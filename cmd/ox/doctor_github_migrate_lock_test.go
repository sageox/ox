package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCommitGitHubMigration_WaitsForTheLedgerLock: the migration staged and
// committed on the Ledger branch with no lock, so it could move main under a
// daemon pull's rebase. It must queue behind the repo lock like every other
// Ledger writer, and make no commit while it cannot get it.
func TestCommitGitHubMigration_WaitsForTheLedgerLock(t *testing.T) {
	skipIntegration(t)
	repo := t.TempDir()
	mustRunGit(t, repo, "init", "--initial-branch=main")
	mustRunGit(t, repo, "config", "user.email", "person@test.sageox.ai")
	mustRunGit(t, repo, "config", "user.name", "Person A")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("x\n"), 0o644))
	mustRunGit(t, repo, "add", "README.md")
	mustRunGit(t, repo, "commit", "-m", "base")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "data", "github"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "data", "github", "pr-1.json"), []byte("{}\n"), 0o644))
	head := func() string {
		out, err := runIsolatedGit(t, repo, "rev-parse", "HEAD")
		require.NoError(t, err)
		return out
	}
	before := head()

	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = gitutil.WithRepoLock(context.Background(), repo, func() error { close(held); <-release; return nil })
	}()
	<-held

	done := make(chan error, 1)
	go func() { done <- commitGitHubMigration(context.Background(), repo, 1, 0) }()

	// unlocked, add+commit finish in well under this; locked, nothing may land
	assert.Never(t, func() bool { return head() != before }, 3*time.Second, 50*time.Millisecond,
		"a commit landed on the branch while another writer held the repo lock")

	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("migration commit never ran after the lock was released")
	}
	assert.NotEqual(t, before, head(), "once the lock is free the migration commits")
}

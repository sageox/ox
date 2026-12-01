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

// TestFixGitHubDataMigration_BusyLockLeavesFilesForTheRetry: the migration
// renamed and deleted files first and asked for the lock second, so a lock
// timeout left the changes uncommitted and the next `ox doctor --fix` found
// nothing to migrate. Blocked, it must touch nothing; once the lock frees, the
// same fix must still find the work and commit it.
func TestFixGitHubDataMigration_BusyLockLeavesFilesForTheRetry(t *testing.T) {
	skipIntegration(t)
	repo := t.TempDir()
	mustRunGit(t, repo, "init", "--initial-branch=main")
	mustRunGit(t, repo, "config", "user.email", "person@test.sageox.ai")
	mustRunGit(t, repo, "config", "user.name", "Person A")
	corrupt := filepath.Join(repo, "data", "github", "2026", "11", "30", "pr", "1.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(corrupt), 0o755))
	require.NoError(t, os.WriteFile(corrupt, []byte("<<<<<<< HEAD\n{}\n=======\n{}\n>>>>>>> theirs\n"), 0o644))
	mustRunGit(t, repo, "add", "-A")
	mustRunGit(t, repo, "commit", "-m", "base")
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

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	blocked := fixGitHubDataMigration(ctx, repo)
	cancel()
	assert.False(t, blocked.passed, "a busy lock must not report success")
	assert.FileExists(t, corrupt, "nothing may be changed before the lock is held")
	assert.Equal(t, before, head())

	close(release)
	retried := fixGitHubDataMigration(context.Background(), repo)
	assert.True(t, retried.passed, "retry after the lock frees: %s %s", retried.message, retried.detail)
	assert.NoFileExists(t, corrupt)
	assert.NotEqual(t, before, head(), "the retry must commit the deletion")
}

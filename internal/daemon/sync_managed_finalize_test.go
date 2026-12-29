package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPullManagedRepo_SkipsWhileSessionFinalizeHoldsCaptureLock verifies that
// the daemon skips Ledger pulls while a CLI session stop holds the session's
// raw.jsonl capture lock with an active .upload-retry-pending marker, and
// resumes pulling as soon as the capture lock is released (including after a
// crashed stop that left the marker behind).
//
// Failure prevented (sageox/ox#2400): a daemon pull-rebase/autostash running
// concurrently with a session stop rewrites sessions/<name>/meta.json mid-finalize.
func TestPullManagedRepo_SkipsWhileSessionFinalizeHoldsCaptureLock(t *testing.T) {
	t.Parallel()
	clone := behindClone(t)

	sessionDir := filepath.Join(clone, ".sageox", "cache", "sessions", "2026-01-01T00-00-testuser-OxStop1")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	rawPath := filepath.Join(sessionDir, "raw.jsonl")
	require.NoError(t, os.WriteFile(rawPath, []byte(`{"type":"user","content":"hi"}`+"\n"), 0o600))
	require.NoError(t, session.WriteUploadRetryPending(sessionDir, "ses_01950000-0000-7000-8000-0000000000bb"))

	pullLedgerOpts := ManagedRepoPullOpts{
		RepoPath:                  clone,
		RepoName:                  "ledger",
		SkipDuringSessionFinalize: true,
		Logger:                    discardLogger(),
	}

	// Hold the raw.jsonl capture lock as an active `ox agent session stop` does.
	inside := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- fileutil.WithFileLock(context.Background(), rawPath, func() error {
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside

	res := newTestScheduler(clone).pullManagedRepo(context.Background(), pullLedgerOpts)
	assert.True(t, res.Skipped, "pull must skip while a session stop holds the capture lock with pending upload")
	assert.Equal(t, skipReasonSessionFinalizeInFlight, res.SkipReason)
	assert.NoError(t, res.Err)
	assert.Equal(t, "v1\n", readF(t, clone), "remote commit must not be pulled while finalize is in flight")

	// Release the capture lock while leaving .upload-retry-pending in place
	// (the exact state left after a crashed stop): pull must no longer skip.
	close(release)
	require.NoError(t, <-done)

	res = newTestScheduler(clone).pullManagedRepo(context.Background(), pullLedgerOpts)
	assert.False(t, res.Skipped, "pull must resume once the capture lock is free (skip=%q)", res.SkipReason)
	assert.NoError(t, res.Err)
	assert.True(t, res.PullRan)
	assert.Equal(t, "v2\n", readF(t, clone), "remote commit must be pulled once finalize is no longer in flight")
}

// TestPullManagedRepo_DoesNotSkipForNormalTurnCaptureLock is the negative
// control: an ordinary turn-by-turn hook briefly holds raw.jsonl without
// .upload-retry-pending and must not suppress Ledger sync pulls.
func TestPullManagedRepo_DoesNotSkipForNormalTurnCaptureLock(t *testing.T) {
	t.Parallel()
	clone := behindClone(t)

	sessionDir := filepath.Join(clone, ".sageox", "cache", "sessions", "2026-01-01T00-00-testuser-OxHook1")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	rawPath := filepath.Join(sessionDir, "raw.jsonl")
	require.NoError(t, os.WriteFile(rawPath, []byte(`{"type":"user","content":"turn"}`+"\n"), 0o600))

	inside := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- fileutil.WithFileLock(context.Background(), rawPath, func() error {
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside
	defer func() {
		close(release)
		require.NoError(t, <-done)
	}()

	res := newTestScheduler(clone).pullManagedRepo(context.Background(), ManagedRepoPullOpts{
		RepoPath:                  clone,
		RepoName:                  "ledger",
		SkipDuringSessionFinalize: true,
		Logger:                    discardLogger(),
	})
	assert.False(t, res.Skipped, "normal turn lock without .upload-retry-pending must not skip pull (skip=%q)", res.SkipReason)
	assert.NoError(t, res.Err)
	assert.True(t, res.PullRan)
	assert.Equal(t, "v2\n", readF(t, clone))
}

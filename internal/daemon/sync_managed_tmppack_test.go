package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// plantTmpPacks leaves in the clone what a fetch that ran out of disk leaves, a
// read-only tmp_pack_* untouched for two hours, and a recent one, as a fetch
// still running writes.
func plantTmpPacks(t *testing.T, clone string) (left, writing string) {
	t.Helper()
	packDir := filepath.Join(clone, ".git", "objects", "pack")
	left = filepath.Join(packDir, "tmp_pack_KVQlWn")
	require.NoError(t, os.WriteFile(left, make([]byte, 1<<20), 0o444))
	hoursAgo := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(left, hoursAgo, hoursAgo))
	writing = filepath.Join(packDir, "tmp_pack_Zx81Pd")
	require.NoError(t, os.WriteFile(writing, nil, 0o444))
	return left, writing
}

// TestTeamSync_RemovesTmpPacksAFailedFetchLeft: a fetch that ran out of disk
// left objects/pack/tmp_pack_* in a live Team Context. Failure prevented:
// nothing removed it before git's own two-week prune, so the disk stayed full
// and later pulls failed for space too. Each case is a checkout state the sync
// cycle still has to reach, and in each the clone's own packs survive. Ledger
// and knowledge-bubble pulls share pullManagedRepo's sweep.
func TestTeamSync_RemovesTmpPacksAFailedFetchLeft(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	for name, hold := range map[string]func(t *testing.T, ws *WorkspaceState){
		"healthy checkout": func(*testing.T, *WorkspaceState) {},
		"sync suspended after repeated failures": func(_ *testing.T, ws *WorkspaceState) {
			ws.SyncFailures, ws.SyncSuspended = 2, true
		},
		"a full disk stopped the clone lock from being created": func(t *testing.T, ws *WorkspaceState) {
			require.NoError(t, os.Mkdir(filepath.Join(ws.Path, ".git", "ox-sync.flock"), 0o755))
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, clone, s := setupClonedTeamContext(t, "version 1\ninclude .sageox/\ninclude SOUL.md\n", nil)
			ws := &WorkspaceState{ID: "team-tmp", Type: WorkspaceTypeTeamContext, TeamName: "tmp", Path: clone, Exists: true}
			hold(t, ws)
			registry := s.WorkspaceRegistry()
			registry.mu.Lock()
			primeConfigCacheLocked(registry)
			registry.ledger = nil
			registry.workspaces = map[string]*WorkspaceState{ws.ID: ws}
			registry.mu.Unlock()
			packDir := filepath.Join(clone, ".git", "objects", "pack")
			own, err := os.ReadDir(packDir)
			require.NoError(t, err)
			require.NotEmpty(t, own, "the clone holds real packs")
			// as old as a long-lived clone's, so the age rule alone cannot spare them
			daysAgo := time.Now().Add(-72 * time.Hour)
			for _, entry := range own {
				require.NoError(t, os.Chtimes(filepath.Join(packDir, entry.Name()), daysAgo, daysAgo))
			}
			left, writing := plantTmpPacks(t, clone)

			_, _ = s.doTeamSync(t.Context(), nil, false)

			assert.NoFileExists(t, left)
			assert.FileExists(t, writing, "a recent temp pack may belong to a fetch still running")
			for _, entry := range own {
				assert.FileExists(t, filepath.Join(packDir, entry.Name()), "the clone's own pack files are never removed")
			}
		})
	}
}

// TestSweepStaleTmpPacks_SkipsWhileAnotherOxProcessHoldsTheClone: the sweep
// never runs while another ox process holds the clone's repo lock. Failure
// prevented: a fetch frozen on a paused sandbox writes nothing until it
// resumes, so by age alone its live temp pack looks left behind, and removing
// it fails that fetch.
func TestSweepStaleTmpPacks_SkipsWhileAnotherOxProcessHoldsTheClone(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clone")
	}
	_, clone, _ := setupClonedTeamContext(t, "version 1\ninclude .sageox/\ninclude SOUL.md\n", nil)
	left, _ := plantTmpPacks(t, clone)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- gitutil.WithRepoLock(context.Background(), clone, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	sweepStaleTmpPacks(t.Context(), clone, logger)
	assert.FileExists(t, left, "the sweep ran while another ox process held the clone")

	close(release)
	require.NoError(t, <-done)
	sweepStaleTmpPacks(t.Context(), clone, logger)
	assert.NoFileExists(t, left, "the next sweep after the lock is released removes it")
}

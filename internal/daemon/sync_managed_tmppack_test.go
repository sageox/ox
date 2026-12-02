package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTeamSync_RemovesTmpPacksAFailedFetchLeft: a fetch that ran out of disk
// left objects/pack/tmp_pack_* in a live Team Context. Failure prevented:
// nothing removed it before git's own two-week prune, so the disk stayed full
// and later pulls failed for space too. Each case is a checkout state the sync
// cycle still has to reach. Ledger and knowledge-bubble pulls share
// pullManagedRepo's sweep.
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
			left := filepath.Join(packDir, "tmp_pack_KVQlWn")
			require.NoError(t, os.WriteFile(left, make([]byte, 1<<20), 0o444))
			hoursAgo := time.Now().Add(-2 * time.Hour)
			require.NoError(t, os.Chtimes(left, hoursAgo, hoursAgo))
			writing := filepath.Join(packDir, "tmp_pack_Zx81Pd")
			require.NoError(t, os.WriteFile(writing, nil, 0o444))

			_, _ = s.doTeamSync(t.Context(), nil, false)

			assert.NoFileExists(t, left)
			assert.FileExists(t, writing, "a recent temp pack may belong to a fetch still running")
		})
	}
}

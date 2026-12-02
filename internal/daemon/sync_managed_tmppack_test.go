package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPullTeamContext_RemovesTmpPacksAFailedFetchLeft: a fetch that ran out of
// disk left objects/pack/tmp_pack_* in a live Team Context. Failure prevented:
// nothing removed it before git's own two-week prune, so the disk stayed full
// and later pulls failed for space too. Ledger and knowledge-bubble pulls share
// pullManagedRepo, where the sweep runs.
func TestPullTeamContext_RemovesTmpPacksAFailedFetchLeft(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clone")
	}
	_, clone, s := setupClonedTeamContext(t, "version 1\ninclude .sageox/\ninclude SOUL.md\n", nil)
	packDir := filepath.Join(clone, ".git", "objects", "pack")
	left := filepath.Join(packDir, "tmp_pack_KVQlWn")
	require.NoError(t, os.WriteFile(left, make([]byte, 1<<20), 0o444))
	hoursAgo := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(left, hoursAgo, hoursAgo))
	writing := filepath.Join(packDir, "tmp_pack_Zx81Pd")
	require.NoError(t, os.WriteFile(writing, nil, 0o444))

	_, err := s.pullTeamContext(t.Context(), clone)

	require.NoError(t, err)
	assert.NoFileExists(t, left)
	assert.FileExists(t, writing, "a recent temp pack may belong to a fetch still running")
}

package daemon

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPullChanges_PublishesMurmurQueuedBeforeFirstLedgerClone(t *testing.T) {
	if testing.Short() {
		t.Skip("short: clones and pushes to a local Git Ledger")
	}
	isolateMurmurOutbox(t)
	bare, seed := initBareRepo(t, "first-ledger")
	gitInDir(t, seed, "commit", "--allow-empty", "-m", "seed Ledger")
	gitInDir(t, seed, "push", "origin", "HEAD:main")

	scheduler, target := newCloneLifecycleScheduler(t, "file://"+bare)
	scheduler.SetWhisperRegistry(NewWhisperRegistry(openTestStore(t), nil))
	require.Empty(t, scheduler.config.LedgerPath, "the daemon started before the clone")
	require.False(t, scheduler.workspaceRegistry.GetLedger().Exists)
	p := makeOutboxMurmur(t, target, "queued before first Ledger clone", time.Now().UTC())
	require.NoError(t, WritePendingOutboxMurmur(target, p))
	require.NoDirExists(t, target)

	// Complete a real clone and refresh the registry as the background clone
	// does when it finishes. The scheduler keeps its original startup config.
	gitInDir(t, filepath.Dir(target), "clone", bare, target)
	gitConfig(t, target)
	scheduler.workspaceRegistry.RefreshExists()
	require.True(t, scheduler.workspaceRegistry.GetLedger().Exists)

	scheduler.pullChanges(t.Context())

	require.Equal(t, p.RelPath, gitCmd(t, bare, "ls-tree", "-r", "--name-only", "HEAD", "--", p.RelPath),
		"ordinary sync should publish the pre-clone note to the remote without a daemon restart")
	require.JSONEq(t, string(p.MurmurJSON), gitCmd(t, bare, "show", "HEAD:"+p.RelPath))
	entries, err := ReadOutboxMurmurs(target)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.Empty(t, scheduler.config.LedgerPath)
}

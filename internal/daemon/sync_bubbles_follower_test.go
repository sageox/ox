package daemon

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/paths"
)

// Failure prevented: with several projects open, only the global-sync owner synced
// bubbles, and only for its own team. Every other team's bubbles stopped updating.
func TestSyncTeamsAndBubbles_FollowerSyncsItsOwnTeam(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git clone operations")
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows lease backend is a no-op (ADR-017 §5)")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	withIsolatedLeaseDir(t)
	kbTestEnv(t)
	owner, err := AcquireGlobalSyncLease(endpoint.Get())
	require.NoError(t, err)
	t.Cleanup(func() { _ = owner.Release() })

	s, _ := kbTestScheduler(t)
	s.config.SyncIntervalRead = time.Hour // a slow clone must not make the next list due
	s.SetGlobalSyncLease(endpoint.Get(), nil)
	require.False(t, s.IsGlobalSyncOwner())
	bare := makeBareRepo(t, "ours", "AGENTS.md", "first\n")
	lister := &fakeKBLister{bubbles: []api.KB{{KBID: "kb_ours", KBType: api.KBTypeTeam, Slug: "team", RepoURL: "file://" + bare}}}
	s.SetKBBubbleListerFactory(func(_, _ string) KBBubbleLister { return lister })

	s.syncTeamsAndBubbles(t.Context())
	require.FileExists(t, filepath.Join(paths.KBDir(s.kbEndpoint(), "kb_ours"), "AGENTS.md"))
	require.Equal(t, []api.KBScope{{Type: api.KBScopeTypeTeam, ID: kbTestTeamID}}, lister.scopes)

	// The next tick is far sooner than a pull is due, so it must not ask again.
	s.syncTeamsAndBubbles(t.Context())
	require.Equal(t, 1, lister.callCnt)

	s.lastBubbleSync = s.lastBubbleSync.Add(-intervalForType(s.config, ""))
	s.syncTeamsAndBubbles(t.Context())
	require.Equal(t, 2, lister.callCnt)
}

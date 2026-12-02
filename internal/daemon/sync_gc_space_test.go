package daemon

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/ox/internal/manifest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Team Context GC on a disk that cannot hold a second copy of the checkout.
// Seen on a 15 GB sandbox: every hourly check recloned the team context, ran
// out of disk, failed validation, threw the copy away and tried again.

const gcSpaceTestManifest = "version 1\ninclude .sageox/\ninclude SOUL.md\n"

// plentyOfSpace is a free-space reading no test checkout comes near.
func plentyOfSpace(string) (uint64, error) { return 1 << 50, nil }

// gcSpaceTestScheduler clones a team context, registers it as the scheduler's
// only workspace (not yet recloned), and captures the scheduler's INFO log.
func gcSpaceTestScheduler(t *testing.T) (bare, clone string, s *SyncScheduler, logs *lockedBuffer) {
	t.Helper()
	bare, clone, s = setupClonedTeamContext(t, gcSpaceTestManifest, nil)
	s.logger, logs = captureLogger()
	s.SetIssueTracker(NewIssueTracker())

	ws := &WorkspaceState{ID: "team-space", Type: WorkspaceTypeTeamContext, TeamName: "space",
		Path: clone, CloneURL: "file://" + bare, Exists: true}
	registry := s.WorkspaceRegistry()
	registry.mu.Lock()
	primeConfigCacheLocked(registry)
	registry.ledger = nil
	registry.workspaces = map[string]*WorkspaceState{ws.ID: ws}
	registry.mu.Unlock()
	return bare, clone, s, logs
}

// dropUpstreamCoreFiles makes every fresh clone of bare fail GC validation, the
// way the sandbox's did once its sparse checkout ran out of disk. The clone's
// own commit (its checkout .gitignore) goes upstream first, as a sync would
// have left it, so GC has nothing to push before recloning.
func dropUpstreamCoreFiles(t *testing.T, bare, clone string) {
	t.Helper()
	gitInDir(t, clone, "push", "-q", "origin", "HEAD:main")
	work := filepath.Join(t.TempDir(), "work")
	require.NoError(t, exec.Command("git", "clone", "-q", bare, work).Run())
	gitConfig(t, work)
	gitInDir(t, work, "rm", "-q", "SOUL.md", "TEAM.md")
	gitInDir(t, work, "commit", "-q", "-m", "drop core files")
	gitInDir(t, work, "push", "-q", "origin", "HEAD:main")
}

// TestTeamContextGC_FailedRecloneIsNotRetriedAtTheNextCheck: a reclone that
// fails waits out a backoff. Failure prevented: LastGCTime moves only on
// success, so a reclone that could never succeed started again at every check.
func TestTeamContextGC_FailedRecloneIsNotRetriedAtTheNextCheck(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	bare, clone, s, logs := gcSpaceTestScheduler(t)
	s.gcFreeBytesTestHook = plentyOfSpace
	dropUpstreamCoreFiles(t, bare, clone)

	awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))
	require.Equal(t, 1, strings.Count(logs.String(), "gc: starting reclone"), "the first check reclones")
	require.Contains(t, logs.String(), "gc: validation failed, keeping old")

	awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))
	assert.Equal(t, 1, strings.Count(logs.String(), "gc: starting reclone"), "the next check must not reclone again")
	assert.FileExists(t, filepath.Join(clone, "SOUL.md"), "the live checkout is kept")
	assert.NoDirExists(t, clone+".new")
}

// TestTeamContextGC_SkipsRecloneWithoutRoomForASecondCopy: a reclone starts only
// when a second copy of the checkout fits above gcMinFreeBytes. Failure
// prevented: on a disk that could not hold two copies, the reclone filled it.
func TestTeamContextGC_SkipsRecloneWithoutRoomForASecondCopy(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	for name, tc := range map[string]struct {
		free     func(string) (uint64, error)
		reclones bool
	}{
		"no room above the floor": {free: func(string) (uint64, error) { return gcMinFreeBytes, nil }},
		"a big disk":              {free: plentyOfSpace, reclones: true},
	} {
		t.Run(name, func(t *testing.T) {
			_, clone, s, logs := gcSpaceTestScheduler(t)
			s.gcFreeBytesTestHook = tc.free

			awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))

			issue, raised := s.issues.GetIssue(IssueTypeGCFailed, "space")
			if tc.reclones {
				assert.Contains(t, logs.String(), "gc: reclone complete")
				assert.False(t, raised)
				return
			}
			assert.NotContains(t, logs.String(), "gc: starting reclone")
			require.True(t, raised, "the skip must be surfaced")
			assert.Equal(t, SeverityWarning, issue.Severity)
			assert.Equal(t, gcNoSpaceSummary, issue.Summary)
			assert.FileExists(t, filepath.Join(clone, "SOUL.md"))
			assert.NoDirExists(t, clone+".new")
		})
	}
}

// TestTriggerGC_SaysWhyItDidNotReclone: a forced reclone on a disk without room
// for a second copy is refused with the reason, in its response and as an
// issue, instead of filling the disk; and the next periodic check waits out the
// backoff it set rather than trying the same clone again.
func TestTriggerGC_SaysWhyItDidNotReclone(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	_, _, s, logs := gcSpaceTestScheduler(t)
	s.gcFreeBytesTestHook = func(string) (uint64, error) { return gcMinFreeBytes, nil }

	resp := s.TriggerGC(t.Context())

	assert.Equal(t, []string{"space: " + gcNoSpaceSummary}, resp.Errors)
	assert.Zero(t, resp.Triggered)
	assert.NotContains(t, logs.String(), "gc: starting reclone")
	_, raised := s.issues.GetIssue(IssueTypeGCFailed, "space")
	assert.True(t, raised)

	s.gcFreeBytesTestHook = plentyOfSpace
	awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))
	assert.NotContains(t, logs.String(), "gc: starting reclone", "the periodic check backs off too")
}

// TestTeamContextGC_StopsRecloneAtTheFreeSpaceFloor: a running reclone is stopped
// once free space falls below gcMinFreeBytes. Failure prevented: a checkout git
// had rolled back to .sageox/ measured small, passed the size check, and its
// reclone wrote until the disk was full.
func TestTeamContextGC_StopsRecloneAtTheFreeSpaceFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	_, clone, s, _ := gcSpaceTestScheduler(t)
	// a remote that never answers keeps the clone running until it is stopped
	stalled := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(stalled.Close)
	var reads atomic.Int32
	s.gcFreeBytesTestHook = func(string) (uint64, error) {
		if reads.Add(1) == 1 {
			return 1 << 50, nil // the check before the clone passes
		}
		return gcMinFreeBytes - 1, nil // then the disk fills
	}
	ws := WorkspaceState{ID: "team-space", Type: WorkspaceTypeTeamContext, TeamName: "space",
		Path: clone, CloneURL: stalled.URL + "/team.git", Exists: true}

	start := time.Now()
	result := s.runBlueGreenGC(t.Context(), ws)

	require.Equal(t, gcSkippedNoSpace, result, "the clone must be stopped at the floor")
	// git's own stall timeout (http.lowSpeedTime) would end it after 15s
	assert.Less(t, time.Since(start), 10*time.Second, "stopped by the floor")
	assert.NoDirExists(t, clone+".new")
	assert.FileExists(t, filepath.Join(clone, "SOUL.md"))
}

// TestTeamContextGC_ReportsCheckoutWithoutCoreFiles: a team context checkout
// with no core files raises an issue until it is repaired. Failure prevented: a
// sparse checkout that failed on a full disk left only .git and .sageox/, and
// AI coworkers silently lost the rest of the team context.
func TestTeamContextGC_ReportsCheckoutWithoutCoreFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	_, clone, s, _ := gcSpaceTestScheduler(t)
	s.gcFreeBytesTestHook = plentyOfSpace
	healthy := func() {
		awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))
		_, raised := s.issues.GetIssue(IssueTypeTeamContextIncomplete, "space")
		assert.False(t, raised)
	}
	healthy()

	// what git leaves when a sparse checkout fails partway: .sageox/ only
	gitInDir(t, clone, "sparse-checkout", "set", "--no-cone", ".sageox/")
	require.NoFileExists(t, filepath.Join(clone, "SOUL.md"))
	awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))
	issue, raised := s.issues.GetIssue(IssueTypeTeamContextIncomplete, "space")
	require.True(t, raised, "a checkout without core files must be surfaced")
	assert.Equal(t, SeverityWarning, issue.Severity)

	// a later pull re-applies the manifest's sparse set; the issue clears
	cfg := manifest.ParseFile(filepath.Join(clone, ".sageox", "sync.manifest"), manifest.RepoKindTeamContext)
	require.NoError(t, applySparseFromManifest(t.Context(), clone, cfg, manifest.RepoKindTeamContext, nil))
	require.FileExists(t, filepath.Join(clone, "SOUL.md"))
	healthy()
}

// TestTeamContextGC_IncompleteWarningFollowsTheReclone: a reclone that repairs
// an incomplete checkout clears the warning in the same check, and one that
// fails leaves it raised. Failure prevented: a repaired checkout reported broken
// until the next hourly check, or a failed repair hiding a broken checkout.
func TestTeamContextGC_IncompleteWarningFollowsTheReclone(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	for name, recloneFails := range map[string]bool{"repairing reclone": false, "failed reclone": true} {
		t.Run(name, func(t *testing.T) {
			bare, clone, s, _ := gcSpaceTestScheduler(t)
			s.gcFreeBytesTestHook = plentyOfSpace
			if recloneFails {
				dropUpstreamCoreFiles(t, bare, clone)
			}
			gitInDir(t, clone, "sparse-checkout", "set", "--no-cone", ".sageox/")

			for check := 1; check <= 2; check++ {
				awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))
				_, raised := s.issues.GetIssue(IssueTypeTeamContextIncomplete, "space")
				assert.Equal(t, recloneFails, raised, "after check %d", check)
			}
		})
	}
}

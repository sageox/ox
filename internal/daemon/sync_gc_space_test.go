package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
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
	// local state GC copies before cloning: an untracked file and the cache
	require.NoError(t, os.WriteFile(filepath.Join(clone, "notes.md"), []byte("mine"), 0o644))
	cacheFile := filepath.Join(clone, ".sageox", "cache", "sync-state.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile), 0o755))
	require.NoError(t, os.WriteFile(cacheFile, []byte("{}"), 0o644))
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
	// the live checkout still holds what was copied, so the copies are freed
	assert.NoDirExists(t, clone+".gc-untracked")
	assert.NoDirExists(t, clone+".gc-cache")
	assert.FileExists(t, filepath.Join(clone, "notes.md"))
	assert.FileExists(t, cacheFile)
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

// TestTeamContextGC_IncompleteWarningFollowsTheReclone: the warning follows what
// a reclone leaves behind. Failure prevented: a repaired checkout reported
// broken until the next hourly check, or a checkout still missing its core
// files (a failed reclone, or local deletions restored onto the new clone)
// reported repaired.
func TestTeamContextGC_IncompleteWarningFollowsTheReclone(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	rollBack := func(t *testing.T, _, clone string) {
		gitInDir(t, clone, "sparse-checkout", "set", "--no-cone", ".sageox/")
	}
	for name, tc := range map[string]struct {
		breakCheckout func(t *testing.T, bare, clone string)
		stillBroken   bool
	}{
		"reclone repairs a rolled-back checkout": {breakCheckout: rollBack},
		"reclone fails validation": {stillBroken: true, breakCheckout: func(t *testing.T, bare, clone string) {
			dropUpstreamCoreFiles(t, bare, clone)
			rollBack(t, bare, clone)
		}},
		"reclone restores local deletions of the core files": {stillBroken: true, breakCheckout: func(t *testing.T, _, clone string) {
			require.NoError(t, os.Remove(filepath.Join(clone, "SOUL.md")))
			require.NoError(t, os.Remove(filepath.Join(clone, "TEAM.md")))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			bare, clone, s, _ := gcSpaceTestScheduler(t)
			s.gcFreeBytesTestHook = plentyOfSpace
			tc.breakCheckout(t, bare, clone)

			for check := 1; check <= 2; check++ {
				awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))
				_, raised := s.issues.GetIssue(IssueTypeTeamContextIncomplete, "space")
				assert.Equal(t, tc.stillBroken, raised, "after check %d", check)
			}
		})
	}
}

// TestTeamContextGC_RecoveredSwapFreesItsOldCopyFirst: after an interrupted
// swap is recovered, the old copy is deleted before the size check. Failure
// prevented: the retained .old took the space the size check asked for, and
// only the swap of a reclone that never started would have deleted it.
func TestTeamContextGC_RecoveredSwapFreesItsOldCopyFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	bare, clone, s, _ := gcSpaceTestScheduler(t)
	// the interrupted GC pushed the clone's own commit before cloning
	gitInDir(t, clone, "push", "-q", "origin", "HEAD:main")
	// the swap finished, the carry of the old copy did not
	require.NoError(t, os.Rename(clone, clone+".old"))
	require.NoError(t, exec.Command("git", "clone", "-q", "file://"+bare, clone).Run())
	// a disk with room for a fresh clone only once .old is gone
	s.gcFreeBytesTestHook = func(string) (uint64, error) {
		if _, err := os.Stat(clone + ".old"); err == nil {
			return gcMinFreeBytes, nil
		}
		return 1 << 50, nil
	}
	ws := WorkspaceState{ID: "team-space", Type: WorkspaceTypeTeamContext, TeamName: "space",
		Path: clone, CloneURL: "file://" + bare, Exists: true}

	require.Equal(t, gcSuccess, s.runBlueGreenGC(t.Context(), ws), "the reclone runs once .old is gone")
	assert.NoDirExists(t, clone+".old")
}

// TestTeamContextGC_SizesTheCloneByItsFiles: a .git far bigger than the
// checked-out files is not counted whole. Failure prevented: a full clone's
// object store counted as space the fresh partial clone needs refused the
// reclone that upgrades it and reclaims that space.
func TestTeamContextGC_SizesTheCloneByItsFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	_, clone, s, logs := gcSpaceTestScheduler(t)
	// 1 GiB of history the fresh clone does not fetch; sparse, so it takes no disk
	padding, err := os.Create(filepath.Join(clone, ".git", "old-history.pack"))
	require.NoError(t, err)
	require.NoError(t, padding.Truncate(1<<30))
	require.NoError(t, padding.Close())
	// room for the checked-out files twice over, far less than the old .git
	s.gcFreeBytesTestHook = func(string) (uint64, error) { return gcMinFreeBytes + 64<<20, nil }

	awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))

	assert.Contains(t, logs.String(), "gc: reclone complete")
}

// TestGC_UntrackedCaptureLeavesTheCacheToItsOwnBackup: a checkout whose
// .gitignore misses .sageox/cache lists the cache as untracked. Failure
// prevented: the untracked capture copied the cache a second time, a copy
// restore never reads, on a disk the size check sized for one.
func TestGC_UntrackedCaptureLeavesTheCacheToItsOwnBackup(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git repositories")
	}
	s := gcTestScheduler(t)
	repo := t.TempDir()
	gcInitGitRepo(t, repo)
	cache := filepath.Join(repo, ".sageox", "cache", "sessions", "raw.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(cache), 0o755))
	require.NoError(t, os.WriteFile(cache, []byte("{}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("mine"), 0o644))
	dest := filepath.Join(t.TempDir(), "untracked")
	// a global excludes file that ignores .sageox would make this pass vacuously
	ls := exec.Command("git", "ls-files", "--others", "--exclude-standard")
	ls.Dir = repo
	untracked, err := ls.Output()
	require.NoError(t, err)
	require.Contains(t, string(untracked), ".sageox/cache/sessions/raw.jsonl")

	has, err := s.gcCaptureUntracked(t.Context(), repo, dest)

	require.NoError(t, err)
	assert.True(t, has)
	assert.FileExists(t, filepath.Join(dest, "notes.txt"), "real untracked files are still captured")
	assert.NoDirExists(t, filepath.Join(dest, ".sageox"))
}

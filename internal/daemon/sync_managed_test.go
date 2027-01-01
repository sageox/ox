package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/doctor/autofix"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/manifest"
	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- A. sessions/*/meta.json conflict classification ---
//
// sessions/ is hard-denied from auto-resolve by design (see
// internal/manifest/auto_resolve.go), so a genuine content conflict there
// can never be tier-1/2/3 resolved — pullManagedRepo must classify it as
// IssueTypeSessionConflictWedge, not the generic IssueTypeDiverged ordinary
// lag also produces. Without this discrimination, sync.go has no way to
// escalate severity for a truly stuck conflict versus a repo that's simply
// behind and will resolve on its own next cycle.

// makeSessionMetaConflictClone builds a bare remote plus a local clone where
// both sides modified the same sessions/<id>/meta.json content differently:
// the local clone has an unpushed commit, and the remote has since advanced
// past it on the same file. Running `git pull --rebase` against this clone
// reproduces the exact conflict shape the bug report described. Returns the
// local clone path.
func makeSessionMetaConflictClone(t *testing.T) string {
	t.Helper()
	isolateCredentials(t)

	bareDir := filepath.Join(t.TempDir(), "origin.git")
	out, err := runGitOut(t, t.TempDir(), "init", "--bare", "--initial-branch=main", bareDir)
	require.NoError(t, err, out)

	writeMeta := func(dir, content string) {
		metaPath := filepath.Join(dir, "sessions", "2026-07-19T00-00-test-Ox0001", "meta.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(metaPath), 0o755))
		require.NoError(t, os.WriteFile(metaPath, []byte(content), 0o644))
	}
	commitAndPush := func(dir, msg string) {
		out, err := runGitOut(t, dir, "add", "-A")
		require.NoError(t, err, out)
		out, err = runGitOut(t, dir, "commit", "-m", msg)
		require.NoError(t, err, out)
		out, err = runGitOut(t, dir, "push", "origin", "HEAD:main")
		require.NoError(t, err, out)
	}

	// seed the remote with an initial version of the session's meta.json
	seedDir := t.TempDir()
	out, err = runGitOut(t, t.TempDir(), "clone", bareDir, seedDir)
	require.NoError(t, err, out)
	writeMeta(seedDir, `{"stop_reason":"initial"}`)
	commitAndPush(seedDir, "seed session")

	// local clone under test: modifies meta.json, commits, but never pushes
	localDir := t.TempDir()
	out, err = runGitOut(t, t.TempDir(), "clone", bareDir, localDir)
	require.NoError(t, err, out)
	writeMeta(localDir, `{"stop_reason":"local-in-flight"}`)
	out, err = runGitOut(t, localDir, "add", "-A")
	require.NoError(t, err, out)
	out, err = runGitOut(t, localDir, "commit", "-m", "local: finalize session")
	require.NoError(t, err, out)

	// a second writer advances the remote on the same file, so localDir is
	// simultaneously ahead (its own unpushed commit) and behind (remote
	// moved) on sessions/2026-07-19T00-00-test-Ox0001/meta.json.
	remoteWriterDir := t.TempDir()
	out, err = runGitOut(t, t.TempDir(), "clone", bareDir, remoteWriterDir)
	require.NoError(t, err, out)
	writeMeta(remoteWriterDir, `{"stop_reason":"remote-writer"}`)
	commitAndPush(remoteWriterDir, "remote: finalize session")

	return localDir
}

func TestPullManagedRepo_SessionMetaConflict_ClassifiesAsSessionConflictWedge(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git clone operations")
	}
	localDir := makeSessionMetaConflictClone(t)

	s := newTestScheduler(t.TempDir())
	result := s.pullManagedRepo(context.Background(), ManagedRepoPullOpts{
		RepoPath: localDir,
		RepoName: "ledger",
		// Deliberately NOT ledger.DefaultResolveRules: production now
		// auto-resolves sessions/, so this fixture would reconcile cleanly and
		// never produce an Issue to escalate. The subject under test is the
		// escalation MATH surviving a daemon restart, which applies to every
		// wedge type; drive it with rules that leave the conflict unresolved so
		// there is something to escalate. Coverage that production rules now
		// resolve this fixture lives in
		// TestSessionMetaConflict_AutoResolvesUnderProductionRules.
		ResolveRules: []manifest.ResolveRule{{Mode: manifest.ResolveModeAuto, Path: "data/"}},
		Logger:       discardLogger(),
	})

	require.NotNil(t, result.Err, "the conflicting rebase must surface as a pull error, not a silent success")
	require.NotNil(t, result.Issue, "a sessions/ content conflict must produce a classified issue")
	assert.Equal(t, IssueTypeSessionConflictWedge, result.Issue.Type,
		"must be classified distinctly from generic IssueTypeDiverged so sync.go can escalate it by elapsed time")
	assert.Equal(t, "ledger", result.Issue.Repo)
	assert.False(t, result.AutoResolved, "sessions/ must never auto-resolve — it's hard-denied by design")

	// the rebase must actually be cleared (AuditAndAbort ran), not left wedged
	// mid-rebase — that's a separate, already-covered failure mode
	// (sync_rebase_recovery_test.go); this test only proves classification.
	assert.NoDirExists(t, filepath.Join(localDir, ".git", "rebase-merge"),
		"AuditAndAbort should have cleared the rebase-merge dir")
}

// A canceled resolver still aborts the rebase using a fresh context. The
// subsequent autostash inspection then fails on cancellation; it must not
// replace the pull failure or the divergence issue already reported — and
// since #962 it must not contribute anything of its own either, because the
// re-read of the index that follows finds it clean, so the inspection failure
// described the probe rather than the repo.
func TestPullManagedRepo_AutostashInspectionPreservesPullFailure(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git clone operations")
	}
	localDir := makeSessionMetaConflictClone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resolverCalled := false
	s := newTestScheduler(t.TempDir())
	result := s.pullManagedRepo(ctx, ManagedRepoPullOpts{
		RepoPath:         localDir,
		RepoName:         "ledger",
		DetectDivergence: true,
		ResolveRules:     []manifest.ResolveRule{{Mode: manifest.ResolveModeAuto, Path: "data/"}},
		Logger:           discardLogger(),
		LLMResolver: func(ctx context.Context, _ string, _ []string) (bool, error) {
			resolverCalled = true
			cancel()
			return false, ctx.Err()
		},
	})

	require.True(t, resolverCalled, "the real pull must reach conflict resolution before cancellation")
	assert.False(t, gitutil.IsRebaseInProgress(localDir), "abort must finish despite the canceled pull context")
	require.NotNil(t, result.Issue)
	assert.Equal(t, IssueTypeDiverged, result.Issue.Type)
	require.Error(t, result.Err)
	assert.ErrorContains(t, result.Err, "pull failed")
	assert.NotErrorIs(t, result.Err, gitutil.ErrConflictProbeFailed,
		"a probe that never determined the index state must not join the pull failure")
	assert.NotContains(t, result.Err.Error(), "could not determine index state")
	var pullExit *exec.ExitError
	assert.ErrorAs(t, result.Err, &pullExit, "the original git pull error must remain in the error chain")
}

// --- B. Severity escalation by elapsed time ---
//
// escalateSessionConflictSeverity must escalate purely as a function of how
// long the (Type, Repo) issue has existed, using IssueTracker.SetIssue's
// existing Since-preservation — not a separate timer that resets on daemon
// restart (internal/daemon/workspace_registry.go's in-memory SyncFailures
// counter has exactly that fragility, which is why this doesn't reuse it).
// Failure prevented: a genuinely stuck conflict retrying forever at
// SeverityWarning, indistinguishable from a conflict that just started.

func TestEscalateSessionConflictSeverity_EscalatesByElapsedTime(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		age          time.Duration
		wantSeverity string
		wantConfirm  bool
	}{
		{"fresh_no_prior_issue", 0, SeverityWarning, false},
		{"under_6h", 5 * time.Hour, SeverityWarning, false},
		{"exactly_6h", 6 * time.Hour, SeverityError, true},
		{"under_24h", 23 * time.Hour, SeverityError, true},
		{"exactly_24h", 24 * time.Hour, SeverityCritical, true},
		{"well_past_24h", 72 * time.Hour, SeverityCritical, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tracker := NewIssueTracker()
			if tc.age > 0 {
				tracker.SetIssue(DaemonIssue{
					Type:     IssueTypeSessionConflictWedge,
					Repo:     "ledger",
					Severity: SeverityWarning,
					Summary:  "seed",
					Since:    time.Now().Add(-tc.age),
				})
			}

			issue := DaemonIssue{
				Type:    IssueTypeSessionConflictWedge,
				Repo:    "ledger",
				Summary: "1 session(s) have unresolvable meta.json conflicts",
			}
			// no git-plumbing signal here — this test is exercising the
			// pure tracker-based path in isolation (see the restart test
			// below for the combined-signal path with a real git fixture).
			escalateSessionConflictSeverity(tracker, &issue, 0)

			assert.Equal(t, tc.wantSeverity, issue.Severity)
			assert.Equal(t, tc.wantConfirm, issue.RequiresConfirm)
		})
	}
}

// TestEscalateSessionConflictSeverity_PreservesSinceAcrossCycles proves the
// full loop a real sync cycle drives: classify, escalate, SetIssue, repeat —
// Since must anchor to the FIRST detection, not reset on every retry (which
// would keep a permanently-stuck conflict stuck at SeverityWarning forever).
func TestEscalateSessionConflictSeverity_PreservesSinceAcrossCycles(t *testing.T) {
	t.Parallel()
	tracker := NewIssueTracker()

	firstIssue := DaemonIssue{Type: IssueTypeSessionConflictWedge, Repo: "ledger", Summary: "1 session(s) have unresolvable meta.json conflicts"}
	escalateSessionConflictSeverity(tracker, &firstIssue, 0)
	tracker.SetIssue(firstIssue)

	firstSeen, ok := tracker.GetIssue(IssueTypeSessionConflictWedge, "ledger")
	require.True(t, ok)
	assert.Equal(t, SeverityWarning, firstSeen.Severity)

	// simulate the issue having existed for 7 hours by backdating Since directly
	tracker.SetIssue(DaemonIssue{
		Type:     IssueTypeSessionConflictWedge,
		Repo:     "ledger",
		Severity: firstSeen.Severity,
		Summary:  firstSeen.Summary,
		Since:    firstSeen.Since.Add(-7 * time.Hour),
	})

	// next sync cycle re-detects the identical, still-unresolved conflict
	secondIssue := DaemonIssue{Type: IssueTypeSessionConflictWedge, Repo: "ledger", Summary: "1 session(s) have unresolvable meta.json conflicts"}
	escalateSessionConflictSeverity(tracker, &secondIssue, 0)
	tracker.SetIssue(secondIssue)

	assert.Equal(t, SeverityError, secondIssue.Severity, "7h-old conflict must have escalated past the 6h threshold")
	assert.True(t, secondIssue.RequiresConfirm)

	final, ok := tracker.GetIssue(IssueTypeSessionConflictWedge, "ledger")
	require.True(t, ok)
	assert.Equal(t, SeverityError, final.Severity, "escalated severity must actually persist in the tracker, not just the local variable")
}

// --- C. Severity escalation survives a daemon restart ---
//
// internal/daemon/issues.go's IssueTracker is pure in-memory — daemon.go
// constructs `d.issues = NewIssueTracker()` on every daemon startup, with no
// persistence and no reload. A restart mid-incident (crash, `ox upgrade`,
// reboot, manual `ox daemon restart` — all realistic over a multi-hour
// wedge) therefore replaces a long-lived tracker with a brand-new empty
// one. Before this fix, the next detection of the SAME still-unresolved
// session conflict called GetIssue on the fresh tracker, got (zero-value,
// false), computed elapsed=0, and silently reset severity to Warning —
// indistinguishable from a conflict that just started. Failure prevented: a
// multi-hour incident going quiet (and un-escalated) purely because the
// daemon happened to restart.

// TestEscalateSessionConflictSeverity_SurvivesDaemonRestart proves severity
// is anchored to the restart-durable git-commit-timestamp signal
// (oldestUnpushedCommitAge / ManagedRepoPullResult.SessionConflictAge), not
// solely to the in-memory tracker. It runs the real sessions/*/meta.json
// conflict fixture through pullManagedRepo with a backdated local commit,
// then evaluates escalation against a completely fresh IssueTracker — the
// exact shape of a daemon restart — and asserts severity is still Critical.
func TestEscalateSessionConflictSeverity_SurvivesDaemonRestart(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git clone operations")
	}
	localDir := makeSessionMetaConflictClone(t)

	// Backdate the unpushed local commit well past the 24h Critical
	// threshold. This is the one fact a restarted daemon can still
	// observe — the tracker's Since cannot, since it no longer exists.
	const backdateAge = 30 * time.Hour
	backdateCommitTimestamp(t, localDir, -backdateAge)

	// An hours-old conflict is normally settled by setting the local version
	// aside. Make that impossible, so the wedge lasts.
	blocked := filepath.Join(localDir, filepath.FromSlash(gitutil.SetAsideDir))
	require.NoError(t, os.MkdirAll(filepath.Dir(blocked), 0o755))
	require.NoError(t, os.WriteFile(blocked, nil, 0o644))

	s := newTestScheduler(t.TempDir())
	result := s.pullManagedRepo(context.Background(), ManagedRepoPullOpts{
		RepoPath: localDir,
		RepoName: "ledger",
		// Deliberately NOT ledger.DefaultResolveRules: production now
		// auto-resolves sessions/, so this fixture would reconcile cleanly and
		// never produce an Issue to escalate. The subject under test is the
		// escalation MATH surviving a daemon restart, which applies to every
		// wedge type; drive it with rules that leave the conflict unresolved so
		// there is something to escalate. Coverage that production rules now
		// resolve this fixture lives in
		// TestSessionMetaConflict_AutoResolvesUnderProductionRules.
		ResolveRules: []manifest.ResolveRule{{Mode: manifest.ResolveModeAuto, Path: "data/"}},
		Logger:       discardLogger(),
	})
	require.NotNil(t, result.Issue)
	require.Equal(t, IssueTypeSessionConflictWedge, result.Issue.Type)
	require.GreaterOrEqual(t, result.SessionConflictAge, 24*time.Hour,
		"pullManagedRepo must surface the backdated commit's real age on the result")

	// Sanity check: a tracker that has known about this issue the whole
	// time (no restart) already reports Critical — proves the fixture and
	// thresholds are set up correctly before testing the restart case.
	longLivedTracker := NewIssueTracker()
	longLivedTracker.SetIssue(DaemonIssue{
		Type:     IssueTypeSessionConflictWedge,
		Repo:     "ledger",
		Severity: SeverityWarning,
		Summary:  "seed",
		Since:    time.Now().Add(-backdateAge),
	})
	beforeRestart := *result.Issue
	escalateSessionConflictSeverity(longLivedTracker, &beforeRestart, result.SessionConflictAge)
	require.Equal(t, SeverityCritical, beforeRestart.Severity, "sanity check: an uninterrupted tracker already reports Critical")

	// The actual regression: a brand-new tracker — exactly what
	// daemon.go's NewIssueTracker() constructs on every restart — sees
	// this identical, still-unresolved conflict for what looks like the
	// first time. Without the git-plumbing floor, GetIssue would return
	// (zero-value, false), elapsed would compute as 0, and severity would
	// silently reset to Warning.
	freshTracker := NewIssueTracker()
	afterRestart := *result.Issue
	escalateSessionConflictSeverity(freshTracker, &afterRestart, result.SessionConflictAge)

	assert.Equal(t, SeverityCritical, afterRestart.Severity,
		"severity must not silently drop after a daemon restart while the underlying conflict remains unresolved")
	assert.True(t, afterRestart.RequiresConfirm)
}

// --- D. oldestUnpushedCommitAge (git-plumbing age primitive) ---
//
// Direct coverage of the primitive escalateSessionConflictSeverity's
// restart-durable signal is built on, independent of the full
// pullManagedRepo conflict pipeline exercised above.

func TestOldestUnpushedCommitAge_NoUnpushedCommits_ReturnsNotOK(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git clone operations")
	}
	isolateCredentials(t)
	_, cloneDir := gcInitBareAndClone(t, t.TempDir())

	age, ok := oldestUnpushedCommitAge(context.Background(), cloneDir)
	assert.False(t, ok, "a clone with nothing unpushed must report no signal")
	assert.Zero(t, age)
}

func TestOldestUnpushedCommitAge_PicksOldestAcrossMultipleUnpushedCommits(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git clone operations")
	}
	isolateCredentials(t)
	_, cloneDir := gcInitBareAndClone(t, t.TempDir())

	// two unpushed commits: an older one (backdated), then a newer one on
	// top. The function must report the OLDER commit's age, not the
	// newer one's — a naive implementation (e.g. reading only the first
	// or last `git log` line without regard to order) would get this
	// backwards.
	require.NoError(t, os.WriteFile(filepath.Join(cloneDir, "older.txt"), []byte("x"), 0o644))
	require.NoError(t, exec.Command("git", "-C", cloneDir, "add", "-A").Run())
	require.NoError(t, exec.Command("git", "-C", cloneDir, "commit", "-m", "older").Run())
	backdateCommitTimestamp(t, cloneDir, -10*time.Hour)

	require.NoError(t, os.WriteFile(filepath.Join(cloneDir, "newer.txt"), []byte("x"), 0o644))
	require.NoError(t, exec.Command("git", "-C", cloneDir, "add", "-A").Run())
	require.NoError(t, exec.Command("git", "-C", cloneDir, "commit", "-m", "newer").Run())

	age, ok := oldestUnpushedCommitAge(context.Background(), cloneDir)
	require.True(t, ok)
	assert.GreaterOrEqual(t, age, 10*time.Hour, "must report the OLDEST unpushed commit's age, not the newest")
}

// TestSessionMetaConflict_AutoResolvesUnderProductionRules is the counterpart
// to the escalation test above: under the REAL production rules, the same
// sessions/*/meta.json fixture must reconcile cleanly instead of raising a
// wedge issue.
//
// Failure prevented: sessions/ silently dropping out of
// ledger.DefaultResolveRules would restore the 13-day production wedge, and
// every other test in this file would still pass because they pin the
// escalation math rather than the resolve outcome.
func TestSessionMetaConflict_AutoResolvesUnderProductionRules(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git clone operations")
	}
	localDir := makeSessionMetaConflictClone(t)

	s := newTestScheduler(t.TempDir())
	result := s.pullManagedRepo(context.Background(), ManagedRepoPullOpts{
		RepoPath:     localDir,
		RepoName:     "ledger",
		ResolveRules: ledger.DefaultResolveRules,
		Logger:       discardLogger(),
	})

	require.Nil(t, result.Issue,
		"sessions/ conflicts must auto-resolve under production rules, not wedge")
	require.False(t, gitutil.IsRebaseInProgress(localDir),
		"no rebase may be left in progress after a successful reconcile")
}

// sessionTitleRepair returns the session-meta-titles autofix check. The daemon's
// scheduler runs it with the Ledger path.
func sessionTitleRepair(t *testing.T) *autofix.Check {
	t.Helper()
	for _, c := range autofix.Default().All() {
		if c.Slug == "session-meta-titles" {
			return c
		}
	}
	t.Fatal("session-meta-titles check is not registered")
	return nil
}

// Failure prevented (2026-10-28): every clone's title repair was left as an
// uncommitted meta.json edit, so a teammate's different summary of the same
// session made the autostash pop refuse and wedged the Ledger. Committed, the
// repair is replayed by the rebase, which the production rules resolve.
func TestPullManagedRepo_CommittedTitleRepairNeverWedges(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: real git pull")
	}
	const session = "2026-10-22T16-37-owner-OxTITL"
	writeMeta := func(t *testing.T, repo string, meta *lfs.SessionMeta) {
		t.Helper()
		dir := filepath.Join(repo, "sessions", session)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, lfs.WriteSessionMetaOnly(dir, meta))
	}
	untitled := func() *lfs.SessionMeta {
		return &lfs.SessionMeta{Version: "1.0", SessionName: session, Username: "Owner",
			CreatedAt: time.Date(2026, 10, 22, 16, 37, 0, 0, time.UTC), Files: map[string]lfs.FileRef{}}
	}
	for _, tc := range []struct {
		name     string
		teammate func(t *testing.T, writer string) // what the other clone commits and pushes first
	}{
		{"teammate pushed the same title repair", func(t *testing.T, writer string) {
			res := sessionTitleRepair(t).Run(context.Background(), writer)
			require.Equal(t, autofix.StatusFixed, res.Status, res.Summary)
		}},
		{"teammate pushed a different summary", func(t *testing.T, writer string) {
			meta := untitled()
			meta.Title, meta.Summary, meta.SummaryStatus = "Teammate title", "A different summary written on a teammate's machine.", "ok"
			writeMeta(t, writer, meta)
			gitInDir(t, writer, "commit", "-qam", "finalize session "+session)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCredentials(t)
			bare, writer := initBareRepo(t, "titles")
			writeMeta(t, writer, untitled())
			require.NoError(t, os.WriteFile(filepath.Join(writer, "sessions", session, "summary.json"), []byte(`{"title":"Owner title"}`), 0o644))
			gitInDir(t, writer, "add", "sessions")
			gitInDir(t, writer, "commit", "-qm", "finalize session "+session)
			gitInDir(t, writer, "push", "-q", "origin", "main")
			local := filepath.Join(t.TempDir(), "local")
			gitInDir(t, writer, "clone", "-q", bare, local)
			gitConfig(t, local)

			tc.teammate(t, writer)
			gitInDir(t, writer, "push", "-q", "origin", "main")

			// This clone's autofix repairs the same session, then the daemon pulls.
			res := sessionTitleRepair(t).Run(context.Background(), local)
			require.Equal(t, autofix.StatusFixed, res.Status, res.Summary)
			s := newTestScheduler(t.TempDir())
			result := s.pullManagedRepo(context.Background(), ManagedRepoPullOpts{
				RepoPath: local, RepoName: "ledger", ResolveRules: ledger.DefaultResolveRules, Logger: discardLogger(),
			})

			require.Nil(t, result.Issue, "a title repair must never wedge the Ledger")
			require.NoError(t, result.Err)
			assert.False(t, gitutil.IsRebaseInProgress(local))
			unmerged, err := runGitOut(t, local, "ls-files", "--unmerged")
			require.NoError(t, err)
			assert.Empty(t, unmerged)
			_, err = runGitOut(t, local, "merge-base", "--is-ancestor", "origin/main", "HEAD")
			assert.NoError(t, err, "the pull must integrate the teammate's push")
		})
	}
}

// A successful pull can leave autostash conflicts without a rebase in progress.
// Both the first pull and later cycles must recover, and a value that differs
// from the team's must be kept aside rather than stop the clone.
func TestPullManagedRepo_AutostashConflicts(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git pull and autostash")
	}
	isolateCredentials(t)
	bareTemplate, writerTemplate := initBareRepo(t, "autostash")
	const rel = "sessions/test/meta.json"
	require.NoError(t, os.MkdirAll(filepath.Join(writerTemplate, "sessions/test"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(writerTemplate, rel), []byte(`{"session_id":"s","title":""}`+"\n"), 0o644))
	gitInDir(t, writerTemplate, "add", "--sparse", rel)
	gitInDir(t, writerTemplate, "commit", "-m", "seed")
	gitInDir(t, writerTemplate, "push", "origin", "main")
	localTemplate := filepath.Join(t.TempDir(), "local-template")
	gitInDir(t, writerTemplate, "clone", bareTemplate, localTemplate)
	gitConfig(t, localTemplate)
	require.NoError(t, os.WriteFile(filepath.Join(writerTemplate, rel), []byte(`{"session_id":"s","title":"Recovered"}`+"\n"), 0o644))
	gitInDir(t, writerTemplate, "commit", "-am", "remote title repair")
	gitInDir(t, writerTemplate, "push", "origin", "main")

	for _, tc := range []struct {
		name        string
		preexisting bool
		localTitle  string
		differs     bool
		delayedPull bool
	}{
		{"new agreeing conflict", false, "Recovered", false, false},
		{"existing agreeing conflict", true, "Recovered", false, false},
		{"new differing conflict", false, "Local title", true, false},
		{"existing differing conflict", true, "Local title", true, false},
		{"agreeing conflict after cycle deadline", false, "Recovered", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.delayedPull && runtime.GOOS == "windows" {
				t.Skip("requires a shell Git wrapper")
			}
			subDir := t.TempDir()
			bare := filepath.Join(subDir, "bare.git")
			writer := filepath.Join(subDir, "writer")
			local := filepath.Join(subDir, "local")
			require.NoError(t, os.CopyFS(bare, os.DirFS(bareTemplate)))
			require.NoError(t, os.CopyFS(writer, os.DirFS(writerTemplate)))
			require.NoError(t, os.CopyFS(local, os.DirFS(localTemplate)))
			gitInDir(t, writer, "remote", "set-url", "origin", bare)
			gitInDir(t, local, "remote", "set-url", "origin", bare)
			localMeta := `{"title":"` + tc.localTitle + `","session_id":"s","summary_attempts":0,"validation_error":""}` + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(local, rel), []byte(localMeta), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(local, "unrelated.txt"), []byte("keep me"), 0o644))
			if tc.preexisting {
				out, err := runGitOut(t, local, "pull", "--rebase", "--autostash", "--quiet")
				require.NoError(t, err, out)
				require.False(t, gitutil.IsRebaseInProgress(local))
				unmerged, err := runGitOut(t, local, "ls-files", "--unmerged")
				require.NoError(t, err)
				require.NotEmpty(t, unmerged, "successful pull must leave an autostash conflict")
			}
			s := newTestScheduler(t.TempDir())
			opts := ManagedRepoPullOpts{RepoPath: local, RepoName: "ledger", ResolveRules: ledger.DefaultResolveRules, Logger: discardLogger()}
			ctx := t.Context()
			var path string
			if tc.delayedPull {
				path = os.Getenv("PATH")
				realGit, err := exec.LookPath("git")
				require.NoError(t, err)
				t.Setenv("OX_TEST_REAL_GIT", realGit)
				bin := t.TempDir()
				require.NoError(t, fakecli.WriteFile(filepath.Join(bin, "git"), []byte(`#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = pull ]; then
    "$OX_TEST_REAL_GIT" "$@" || exit $?
    sleep 3.2
    exit 0
  fi
done
exec "$OX_TEST_REAL_GIT" "$@"
`), 0o755))
				t.Setenv("PATH", bin+string(os.PathListSeparator)+path)
				var cancel context.CancelFunc
				// room for the git commands before the pull on a loaded machine
				ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
			}
			result := s.pullManagedRepo(ctx, opts)
			if tc.delayedPull {
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				require.NoError(t, result.Err)
				require.True(t, result.PullRan)
				s.recordSyncState(ctx, local)
				head, err := gitHeadSHA(t.Context(), local)
				require.NoError(t, err)
				require.Equal(t, head, LoadSyncState(local).LastSyncCommit)
				t.Setenv("PATH", path)
			}
			assert.False(t, gitutil.IsRebaseInProgress(local))
			conflicts, err := runGitOut(t, local, "ls-files", "--unmerged")
			require.NoError(t, err)
			require.NoError(t, result.Err)
			require.Nil(t, result.Issue)
			assert.True(t, result.AutoResolved)
			assert.Empty(t, conflicts)
			kept, err := gitutil.ListSetAside(local)
			require.NoError(t, err)
			wantKept := 0
			if tc.differs {
				wantKept = 1
			}
			assert.Len(t, kept, wantKept)
			meta, err := os.ReadFile(filepath.Join(local, rel))
			require.NoError(t, err)
			assert.JSONEq(t, strings.Replace(localMeta, tc.localTitle, "Recovered", 1), string(meta))
			// Recovery must allow a later remote update to arrive too.
			require.NoError(t, os.WriteFile(filepath.Join(writer, "next.txt"), []byte("next pull"), 0o644))
			gitInDir(t, writer, "add", "next.txt")
			gitInDir(t, writer, "commit", "-m", "next remote update")
			gitInDir(t, writer, "push", "origin", "main")
			old := time.Now().Add(-time.Hour)
			require.NoError(t, os.Chtimes(filepath.Join(local, ".git/FETCH_HEAD"), old, old))
			result = newTestScheduler(t.TempDir()).pullManagedRepo(context.Background(), opts)
			require.NoError(t, result.Err)
			assert.FileExists(t, filepath.Join(local, "next.txt"))
			stash, err := runGitOut(t, local, "stash", "list")
			require.NoError(t, err)
			assert.Contains(t, stash, "autostash", "retain the original local changes")
			unrelated, err := os.ReadFile(filepath.Join(local, "unrelated.txt"))
			require.NoError(t, err)
			assert.Equal(t, "keep me", string(unrelated))
		})
	}
}

func TestLocalSyncCompletionContext(t *testing.T) {
	t.Parallel()

	expired := func(t *testing.T) context.Context {
		t.Helper()
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return ctx
	}

	t.Run("a live cycle context is returned unchanged", func(t *testing.T) {
		t.Parallel()
		s := &SyncScheduler{ctx: context.Background()}
		parent, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		got, release := s.localSyncCompletionContext(parent)
		defer release()
		assert.Equal(t, parent, got)
	})

	t.Run("an expired cycle gets a fresh bounded context", func(t *testing.T) {
		t.Parallel()
		s := &SyncScheduler{ctx: context.Background()}
		got, release := s.localSyncCompletionContext(expired(t))
		defer release()
		require.NoError(t, got.Err())
		dl, ok := got.Deadline()
		require.True(t, ok)
		assert.InDelta(t, (10 * time.Second).Seconds(), time.Until(dl).Seconds(), 2)
	})

	t.Run("daemon shutdown cancels the completion context", func(t *testing.T) {
		t.Parallel()
		shutdown, stop := context.WithCancel(context.Background())
		s := &SyncScheduler{ctx: shutdown}
		got, release := s.localSyncCompletionContext(expired(t))
		defer release()
		require.NoError(t, got.Err())
		stop()
		select {
		case <-got.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("completion context outlived daemon shutdown")
		}
	})

	t.Run("an already stopped daemon gets a canceled context", func(t *testing.T) {
		t.Parallel()
		shutdown, stop := context.WithCancel(context.Background())
		stop()
		s := &SyncScheduler{ctx: shutdown}
		got, release := s.localSyncCompletionContext(expired(t))
		defer release()
		assert.ErrorIs(t, got.Err(), context.Canceled)
	})
}

// --- E. Automatic git maintenance (#2057) ---

// An existing managed clone gets maintenance.auto=false on its next pull, so
// git commands that reach it without gitutil's helpers start no detached
// maintenance either. Failure prevented: clones made before ox set it at clone
// time keep forking repacks from every direct git commit or merge.
func TestPullManagedRepo_TurnsOffAutoMaintenanceInAnExistingClone(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: real git pull")
	}
	isolateCredentials(t)
	bare, writer := initBareRepo(t, "maintenance")
	gitInDir(t, writer, "commit", "--allow-empty", "-qm", "first")
	gitInDir(t, writer, "push", "-q", "origin", "main")
	local := filepath.Join(t.TempDir(), "local")
	gitInDir(t, writer, "clone", "-q", bare, local)
	gitConfig(t, local)
	gitInDir(t, local, "config", "maintenance.auto", "true")
	gitInDir(t, writer, "commit", "--allow-empty", "-qm", "second")
	gitInDir(t, writer, "push", "-q", "origin", "main")
	second, err := runGitOut(t, writer, "rev-parse", "HEAD")
	require.NoError(t, err)

	s := newTestScheduler(t.TempDir())
	result := s.pullManagedRepo(context.Background(), ManagedRepoPullOpts{
		RepoPath: local, RepoName: "ledger", ResolveRules: ledger.DefaultResolveRules, Logger: discardLogger(),
	})

	require.NoError(t, result.Err)
	require.Nil(t, result.Issue)
	_, err = runGitOut(t, local, "merge-base", "--is-ancestor", strings.TrimSpace(second), "HEAD")
	require.NoError(t, err, "the pull must still integrate the new commit")
	setting, err := runGitOut(t, local, "config", "--local", "maintenance.auto")
	require.NoError(t, err)
	assert.Equal(t, "false", strings.TrimSpace(setting))
}

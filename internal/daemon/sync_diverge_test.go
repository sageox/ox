package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/manifest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- A. Diverged branch detection ---
// These tests verify that detectDivergedBranches correctly distinguishes
// normal fast-forward pushes from force-pushed/diverged histories.
// Failure prevented: silent data loss when remote is force-pushed and
// the daemon doesn't notice, or false-positive diverge warnings on normal pushes.

func TestDetectDivergedBranches_NormalPush(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}

	tmpDir := t.TempDir()
	cloneDir := filepath.Join(tmpDir, "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0755))
	setupGitRepo(t, cloneDir)
	bareDir := bareRepoPath(cloneDir)

	// push a normal commit from a separate clone
	pushFromSeparateClone(t, bareDir, "remote.txt", "remote content")

	// fetch in our clone so we see the new commit
	gitCmd(t, cloneDir, "fetch", "origin")

	s := newPullTestScheduler(t, cloneDir)
	assert.False(t, s.detectDivergedBranches(context.Background()),
		"normal fast-forward should not be detected as diverged")
}

func TestDetectDivergedBranches_Diverged(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}

	tmpDir := t.TempDir()
	cloneDir := filepath.Join(tmpDir, "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0755))
	setupGitRepo(t, cloneDir)
	bareDir := bareRepoPath(cloneDir)

	// make a local commit
	require.NoError(t, os.WriteFile(filepath.Join(cloneDir, "local.txt"), []byte("local"), 0o644))
	gitCmd(t, cloneDir, "add", "local.txt")
	gitCmd(t, cloneDir, "commit", "-m", "local commit")

	// force push a rewritten history from a separate clone
	tmpClone := filepath.Join(t.TempDir(), "force-clone")
	gitCmd(t, t.TempDir(), "clone", bareDir, tmpClone)
	gitCmd(t, tmpClone, "config", "user.name", "test")
	gitCmd(t, tmpClone, "config", "user.email", "test@test.com")
	require.NoError(t, os.WriteFile(filepath.Join(tmpClone, "rewritten.txt"), []byte("rewritten"), 0o644))
	gitCmd(t, tmpClone, "add", "rewritten.txt")
	gitCmd(t, tmpClone, "commit", "-m", "rewritten history")
	gitCmd(t, tmpClone, "push", "--force", "origin", "HEAD")

	// fetch the force-pushed changes
	gitCmd(t, cloneDir, "fetch", "origin")

	s := newPullTestScheduler(t, cloneDir)
	assert.True(t, s.detectDivergedBranches(context.Background()),
		"diverged branches should be detected as force push")
}

func TestDetectDivergedBranches_NoRemote(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}
	dir := t.TempDir()
	gitCmd(t, dir, "init")
	gitCmd(t, dir, "config", "user.name", "test")
	gitCmd(t, dir, "config", "user.email", "test@test.com")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.txt"), []byte("data"), 0o644))
	gitCmd(t, dir, "add", "file.txt")
	gitCmd(t, dir, "commit", "-m", "init")

	s := newPullTestScheduler(t, dir)
	assert.False(t, s.detectDivergedBranches(context.Background()),
		"repo with no remote should return false gracefully")
}

// --- B. Rebase and conflict handling ---
// These tests verify that doPull correctly handles diverged ledger repos:
// successful rebase, auto-resolve in safe paths, abort on unsafe conflicts.
// Failure prevented: data loss from unresolved conflicts, stuck rebase state,
// or failure to report issues when auto-resolve cannot fix conflicts.

func TestDoPull_DivergedLedger_RebasesSuccessfully(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}

	tmpDir := t.TempDir()
	cloneDir := filepath.Join(tmpDir, "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0755))
	setupGitRepo(t, cloneDir)
	bareDir := bareRepoPath(cloneDir)

	// create a local commit (simulates CLI session upload)
	require.NoError(t, os.WriteFile(filepath.Join(cloneDir, "local-session.txt"), []byte("session data"), 0o644))
	gitCmd(t, cloneDir, "add", "local-session.txt")
	gitCmd(t, cloneDir, "commit", "-m", "local session")

	// push a different file from a separate clone (simulates cloud/github sync)
	pushFromSeparateClone(t, bareDir, "remote-data.txt", "github sync data")

	s := newPullTestScheduler(t, cloneDir)

	err := s.doPull(context.Background(), nil, true, true)
	assert.NoError(t, err, "doPull should succeed by rebasing diverged branches")

	// verify both files exist (rebase landed both)
	assert.FileExists(t, filepath.Join(cloneDir, "local-session.txt"))
	assert.FileExists(t, filepath.Join(cloneDir, "remote-data.txt"))

	// verify no diverged or merge conflict issue was set
	for _, issue := range s.issues.GetIssues() {
		assert.NotEqual(t, IssueTypeDiverged, issue.Type,
			"no diverged issue should be set after successful rebase")
		assert.NotEqual(t, IssueTypeMergeConflict, issue.Type,
			"no merge conflict issue should be set after clean rebase")
	}
}

func TestDoPull_DivergedLedger_ConflictInSafePath_AutoResolves(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}

	tmpDir := t.TempDir()
	cloneDir := filepath.Join(tmpDir, "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0755))
	setupGitRepo(t, cloneDir)
	bareDir := bareRepoPath(cloneDir)

	// local commit: modify a file under data/ (safe auto-resolve path)
	require.NoError(t, os.MkdirAll(filepath.Join(cloneDir, "data", "github"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cloneDir, "data", "github", "prs.json"), []byte(`{"local":true}`), 0o644))
	gitCmd(t, cloneDir, "add", "data/github/prs.json")
	gitCmd(t, cloneDir, "commit", "-m", "local github data")

	// push conflicting change from separate clone
	tmpClone := filepath.Join(t.TempDir(), "conflict-clone")
	gitCmd(t, t.TempDir(), "clone", bareDir, tmpClone)
	gitCmd(t, tmpClone, "config", "user.name", "test")
	gitCmd(t, tmpClone, "config", "user.email", "test@test.com")
	require.NoError(t, os.MkdirAll(filepath.Join(tmpClone, "data", "github"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpClone, "data", "github", "prs.json"), []byte(`{"remote":true}`), 0o644))
	gitCmd(t, tmpClone, "add", "data/github/prs.json")
	gitCmd(t, tmpClone, "commit", "-m", "remote github data")
	gitCmd(t, tmpClone, "push", "origin", "HEAD")

	s := newPullTestScheduler(t, cloneDir)

	err := s.doPull(context.Background(), nil, true, true)
	assert.NoError(t, err, "doPull should auto-resolve conflict in data/github/")

	// verify no issues set
	issues := s.issues.GetIssues()
	assert.Empty(t, issues, "no issues should remain after auto-resolve")
}

func TestDoPull_ConflictInUnsafePath_ReportsIssueAndAborts(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}

	tmpDir := t.TempDir()
	cloneDir := filepath.Join(tmpDir, "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0755))
	setupGitRepo(t, cloneDir)
	bareDir := bareRepoPath(cloneDir)

	// local commit: modify a path that's neither under AutoResolvePrefixes
	// NOR in kb.MergeUnionPaths. SOUL.md / AGENTS.md / etc. are now
	// union-merged automatically, so we use a code path here to keep the
	// "unsafe path causes abort" assertion valid.
	require.NoError(t, os.MkdirAll(filepath.Join(cloneDir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cloneDir, "src", "main.go"), []byte("package main // local"), 0o644))
	gitCmd(t, cloneDir, "add", "src/main.go")
	gitCmd(t, cloneDir, "commit", "-m", "local code edit")

	// push conflicting change from separate clone
	tmpClone := filepath.Join(t.TempDir(), "conflict-clone")
	gitCmd(t, t.TempDir(), "clone", bareDir, tmpClone)
	gitCmd(t, tmpClone, "config", "user.name", "test")
	gitCmd(t, tmpClone, "config", "user.email", "test@test.com")
	require.NoError(t, os.MkdirAll(filepath.Join(tmpClone, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpClone, "src", "main.go"), []byte("package main // remote"), 0o644))
	gitCmd(t, tmpClone, "add", "src/main.go")
	gitCmd(t, tmpClone, "commit", "-m", "remote code edit")
	gitCmd(t, tmpClone, "push", "origin", "HEAD")

	s := newPullTestScheduler(t, cloneDir)

	err := s.doPull(context.Background(), nil, true, true)
	assert.Error(t, err, "doPull should fail when conflict is in unsafe path")

	// rebase should have been aborted (not left in progress)
	rebaseMerge := filepath.Join(cloneDir, ".git", "rebase-merge")
	_, statErr := os.Stat(rebaseMerge)
	assert.True(t, os.IsNotExist(statErr), "rebase should be aborted, not left in progress")

	// diverged+failed pull should report IssueTypeDiverged
	issues := s.issues.GetIssues()
	foundDiverged := false
	for _, issue := range issues {
		if issue.Type == IssueTypeDiverged {
			foundDiverged = true
			assert.Contains(t, issue.Summary, "diverged")
			assert.Contains(t, issue.Summary, "ox doctor --fix")
			break
		}
	}
	assert.True(t, foundDiverged, "should report IssueTypeDiverged after auto-resolve fails on unsafe path")
}

func TestDoPull_DivergedWithMixedConflicts_AbortsRebase(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}

	tmpDir := t.TempDir()
	cloneDir := filepath.Join(tmpDir, "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0755))
	setupGitRepo(t, cloneDir)
	bareDir := bareRepoPath(cloneDir)

	// local commit: modify both a safe (data/github/) and an
	// unsafe (src/main.go — neither in AutoResolvePrefixes nor in the
	// merge=union list) file. AGENTS.md was the historical unsafe choice
	// here, but with the daemon-side EnsureMergeAttributes pre-flight
	// AGENTS.md now union-merges automatically, so we use a truly
	// unresolvable code path instead.
	require.NoError(t, os.MkdirAll(filepath.Join(cloneDir, "data", "github"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(cloneDir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cloneDir, "data", "github", "prs.json"), []byte(`{"local":true}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(cloneDir, "src", "main.go"), []byte("package main // local"), 0o644))
	gitCmd(t, cloneDir, "add", ".")
	gitCmd(t, cloneDir, "commit", "-m", "local mixed changes")

	// push conflicting changes to both files from remote
	tmpClone := filepath.Join(t.TempDir(), "conflict-clone")
	gitCmd(t, t.TempDir(), "clone", bareDir, tmpClone)
	gitCmd(t, tmpClone, "config", "user.name", "test")
	gitCmd(t, tmpClone, "config", "user.email", "test@test.com")
	require.NoError(t, os.MkdirAll(filepath.Join(tmpClone, "data", "github"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpClone, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpClone, "data", "github", "prs.json"), []byte(`{"remote":true}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpClone, "src", "main.go"), []byte("package main // remote"), 0o644))
	gitCmd(t, tmpClone, "add", ".")
	gitCmd(t, tmpClone, "commit", "-m", "remote mixed changes")
	gitCmd(t, tmpClone, "push", "origin", "HEAD")

	s := newPullTestScheduler(t, cloneDir)

	err := s.doPull(context.Background(), nil, true, true)
	assert.Error(t, err, "doPull should fail when mixed safe/unsafe conflicts exist")

	// rebase must be aborted
	rebaseMerge := filepath.Join(cloneDir, ".git", "rebase-merge")
	_, statErr := os.Stat(rebaseMerge)
	assert.True(t, os.IsNotExist(statErr), "rebase should be aborted after mixed conflict failure")
}

// --- C. Successful pull ---
// Verifies the happy-path pull works end-to-end.
// Failure prevented: regression in basic pull functionality.

func TestDoPull_SuccessfulPull(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}

	tmpDir := t.TempDir()
	cloneDir := filepath.Join(tmpDir, "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0755))
	setupGitRepo(t, cloneDir)
	bareDir := bareRepoPath(cloneDir)

	// push a change from a separate clone
	pushFromSeparateClone(t, bareDir, "new-file.txt", "new content")

	s := newPullTestScheduler(t, cloneDir)

	err := s.doPull(context.Background(), nil, true, true)
	assert.NoError(t, err)

	// verify the file was pulled
	data, err := os.ReadFile(filepath.Join(cloneDir, "new-file.txt"))
	assert.NoError(t, err)
	assert.Equal(t, "new content", string(data))
}

// --- D. Team context pull conflicts ---
// Verifies pullTeamContext handles diverged branches and conflicts.
// Failure prevented: team context sync silently failing or leaving
// repos in broken rebase state.

func TestPullTeamContext_DivergedBranches_RebasesSuccessfully(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}

	tmpDir := t.TempDir()
	cloneDir := filepath.Join(tmpDir, "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0755))
	setupGitRepo(t, cloneDir)
	bareDir := bareRepoPath(cloneDir)

	// local commit (simulates daemon EnsureCheckoutGitignore or user edit)
	require.NoError(t, os.WriteFile(filepath.Join(cloneDir, "local-doc.md"), []byte("local docs"), 0o644))
	gitCmd(t, cloneDir, "add", "local-doc.md")
	gitCmd(t, cloneDir, "commit", "-m", "local documentation")

	// push a different file from remote (simulates new discussion synced)
	pushFromSeparateClone(t, bareDir, "remote-discussion.md", "architecture discussion")

	s := newPullTestScheduler(t, cloneDir)

	_, err := s.pullTeamContext(context.Background(), cloneDir)
	assert.NoError(t, err, "pullTeamContext should rebase diverged branches")

	// both files should exist after rebase
	assert.FileExists(t, filepath.Join(cloneDir, "local-doc.md"))
	assert.FileExists(t, filepath.Join(cloneDir, "remote-discussion.md"))

	// no diverged or conflict issues
	for _, issue := range s.issues.GetIssues() {
		assert.NotEqual(t, IssueTypeDiverged, issue.Type)
		assert.NotEqual(t, IssueTypeMergeConflict, issue.Type)
	}
}

func TestPullTeamContext_ConflictReportsIssue(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}

	tmpDir := t.TempDir()
	cloneDir := filepath.Join(tmpDir, "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0755))
	setupGitRepo(t, cloneDir)
	bareDir := bareRepoPath(cloneDir)

	// local commit: edit a path that's neither auto-resolved nor union-
	// merged. SOUL.md is now in kb.MergeUnionPaths and gets union-merged
	// automatically; we use src/main.go here to keep this test exercising
	// the non-resolvable-conflict code path.
	require.NoError(t, os.MkdirAll(filepath.Join(cloneDir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cloneDir, "src", "main.go"), []byte("package main // local"), 0o644))
	gitCmd(t, cloneDir, "add", "src/main.go")
	gitCmd(t, cloneDir, "commit", "-m", "local code")

	// push conflicting change from remote
	tmpClone := filepath.Join(t.TempDir(), "conflict-clone")
	gitCmd(t, t.TempDir(), "clone", bareDir, tmpClone)
	gitCmd(t, tmpClone, "config", "user.name", "test")
	gitCmd(t, tmpClone, "config", "user.email", "test@test.com")
	require.NoError(t, os.MkdirAll(filepath.Join(tmpClone, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpClone, "src", "main.go"), []byte("package main // remote"), 0o644))
	gitCmd(t, tmpClone, "add", "src/main.go")
	gitCmd(t, tmpClone, "commit", "-m", "remote code")
	gitCmd(t, tmpClone, "push", "origin", "HEAD")

	s := newPullTestScheduler(t, cloneDir)

	_, err := s.pullTeamContext(context.Background(), cloneDir)
	assert.Error(t, err, "pullTeamContext should fail on conflict (no auto-resolve for src/main.go)")

	// team context uses fallback manifest which includes data/ auto-resolve,
	// but src/main.go is NOT under data/ so it should fail with IssueTypeDiverged
	issues := s.issues.GetIssues()
	foundDiverged := false
	for _, issue := range issues {
		if issue.Type == IssueTypeDiverged {
			foundDiverged = true
			assert.Contains(t, issue.Summary, "diverged")
			assert.Contains(t, issue.Summary, "ox doctor --fix")
			break
		}
	}
	assert.True(t, foundDiverged, "should report IssueTypeDiverged for team context conflict")
}

// A leftover conflict in the generated discussions index clears itself only
// when the team's own manifest was read and does not opt out (#2385).
func TestPullTeamContext_DiscussionsIndexConflictFollowsManifest(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}
	const usable = "version 1\ninclude data/\ninclude discussions/\n"
	for _, tc := range []struct {
		name, manifest string
		wantResolved   bool
	}{
		{"usable manifest", usable, true},
		{"manifest opts out", usable + "resolve none discussions/\n", false},
		{"unusable manifest that opts out", "version 999\ninclude data/\nresolve none discussions/\n", false},
		{"no manifest", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "clone")
			require.NoError(t, os.MkdirAll(repo, 0o755))
			setupGitRepo(t, repo)
			index := filepath.Join(repo, "discussions", "INDEX.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(index), 0o755))
			require.NoError(t, os.WriteFile(index, []byte("[]\n"), 0o644))
			if tc.manifest != "" {
				require.NoError(t, os.MkdirAll(filepath.Join(repo, ".sageox"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(repo, ".sageox", "sync.manifest"), []byte(tc.manifest), 0o644))
				gitCmd(t, repo, "add", "-f", ".sageox/sync.manifest")
			}
			gitCmd(t, repo, "add", "discussions")
			gitCmd(t, repo, "commit", "-m", "base")
			require.NoError(t, os.WriteFile(index, []byte("[\"local\"]\n"), 0o644))
			gitCmd(t, repo, "stash", "push", "-m", "autostash")
			require.NoError(t, os.WriteFile(index, []byte("[\"upstream\"]\n"), 0o644))
			gitCmd(t, repo, "commit", "-am", "upstream")
			gitCmd(t, repo, "push", "origin", "HEAD")
			apply := exec.Command("git", "stash", "apply")
			apply.Dir = repo
			out, err := apply.CombinedOutput()
			require.Error(t, err, "fixture must conflict: %s", out)

			_, err = newPullTestScheduler(t, repo).pullTeamContext(context.Background(), repo)

			after, readErr := os.ReadFile(index)
			require.NoError(t, readErr)
			if tc.wantResolved {
				require.NoError(t, err)
				assert.Equal(t, "[\"upstream\"]\n", string(after))
				return
			}
			require.Error(t, err)
			assert.Contains(t, string(after), "<<<<<<<", "the conflict must be left for a person")
		})
	}
}

// The same pull can bring in a team's opt-out and leave the index conflicted.
// The opt-out now on disk decides, not the manifest read before the pull.
func TestPullTeamContext_DiscussionsIndexHonorsOptOutFromSamePull(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}
	const usable = "version 1\ninclude data/\ninclude discussions/\n"
	for _, tc := range []struct {
		name, upstreamManifest string
		wantResolved           bool
	}{
		{"pull keeps the manifest usable", usable + "include memory/\n", true},
		{"pull adds the opt-out", usable + "resolve none discussions/\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "clone")
			require.NoError(t, os.MkdirAll(repo, 0o755))
			setupGitRepo(t, repo)
			write := func(root, name, content string) {
				path := filepath.Join(root, filepath.FromSlash(name))
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			}
			const index, sync = "discussions/INDEX.json", ".sageox/sync.manifest"
			write(repo, index, "[]\n")
			write(repo, sync, usable)
			gitCmd(t, repo, "add", "-f", index, sync)
			gitCmd(t, repo, "commit", "-m", "base")
			gitCmd(t, repo, "push", "origin", "HEAD")

			other := filepath.Join(t.TempDir(), "other")
			gitCmd(t, t.TempDir(), "clone", bareRepoPath(repo), other)
			gitCmd(t, other, "config", "user.name", "test")
			gitCmd(t, other, "config", "user.email", "test@test.com")
			write(other, index, "[\"upstream\"]\n")
			write(other, sync, tc.upstreamManifest)
			gitCmd(t, other, "add", "-f", index, sync)
			gitCmd(t, other, "commit", "-m", "upstream")
			gitCmd(t, other, "push", "origin", "HEAD")
			write(repo, index, "[\"local\"]\n")

			_, err := newPullTestScheduler(t, repo).pullTeamContext(context.Background(), repo)

			pulled, readErr := os.ReadFile(filepath.Join(repo, filepath.FromSlash(sync)))
			require.NoError(t, readErr)
			require.Equal(t, tc.upstreamManifest, string(pulled), "fixture: the pull must bring the manifest")
			after, readErr := os.ReadFile(filepath.Join(repo, filepath.FromSlash(index)))
			require.NoError(t, readErr)
			if tc.wantResolved {
				require.NoError(t, err)
				assert.Equal(t, "[\"upstream\"]\n", string(after))
				return
			}
			require.Error(t, err)
			assert.Contains(t, string(after), "<<<<<<<", "the conflict must be left for a person")
		})
	}
}

// An interrupted pull can leave the opt-out itself in the autostash. It counts
// once restored, before the index conflict restored with it is looked at.
func TestPullTeamContext_DiscussionsIndexHonorsOptOutFromLeftoverAutostash(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}
	const usable = "version 1\ninclude data/\ninclude discussions/\n"
	repo := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "discussions"), 0o755))
	setupGitRepo(t, repo)
	index := filepath.Join(repo, "discussions", "INDEX.json")
	sync := filepath.Join(repo, ".sageox", "sync.manifest")
	require.NoError(t, os.MkdirAll(filepath.Dir(sync), 0o755))
	require.NoError(t, os.WriteFile(index, []byte("[]\n"), 0o644))
	require.NoError(t, os.WriteFile(sync, []byte(usable), 0o644))
	gitCmd(t, repo, "add", "-f", "discussions/INDEX.json", ".sageox/sync.manifest")
	gitCmd(t, repo, "commit", "-m", "base")
	require.NoError(t, os.WriteFile(index, []byte("[\"local\"]\n"), 0o644))
	require.NoError(t, os.WriteFile(sync, []byte(usable+"resolve none discussions/\n"), 0o644))
	gitCmd(t, repo, "stash", "push", "-m", "autostash")
	require.NoError(t, os.WriteFile(index, []byte("[\"upstream\"]\n"), 0o644))
	gitCmd(t, repo, "commit", "-am", "upstream")
	gitCmd(t, repo, "push", "origin", "HEAD")
	gitCmd(t, repo, "update-ref", "MERGE_AUTOSTASH", "refs/stash")
	gitCmd(t, repo, "stash", "drop")

	_, err := newPullTestScheduler(t, repo).pullTeamContext(context.Background(), repo)

	require.Error(t, err)
	after, readErr := os.ReadFile(index)
	require.NoError(t, readErr)
	assert.Contains(t, string(after), "<<<<<<<", "the conflict must be left for a person")
}

// Upstream deletes one discussion and adds another whose files differ only in
// IDs, while the local tree already holds the same deletion uncommitted (the
// 2026-10-12 SageOx Internal wedge). With rename detection on, the autostash
// re-apply pairs old/* with new/* and leaves rename/delete conflicts behind.
func TestPullTeamContext_LookAlikeDiscussions_NoFalseRenameConflict(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git operations")
	}

	tmpDir := t.TempDir()
	cloneDir := filepath.Join(tmpDir, "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0755))
	setupGitRepo(t, cloneDir)
	bareDir := bareRepoPath(cloneDir)

	discussionFiles := func(recID, createdAt string) map[string]string {
		r := strings.NewReplacer("{rec}", recID, "{at}", createdAt)
		return map[string]string{
			"metadata.json": r.Replace(`{
  "recording_id": "rec_{rec}",
  "title": "",
  "created_at": "{at}",
  "user_id": "usr_owner",
  "context_type": "team",
  "context_id": "team_test"
}
`),
			"layers.json": r.Replace(`{
  "recording_id": "rec_{rec}",
  "layers": [
    {"kind": "transcript", "id": "clyr_{rec}_t", "format": "json", "status": "complete"},
    {"kind": "summary", "id": "clyr_{rec}_s", "format": "json", "status": "complete"},
    {"kind": "audio", "id": "clyr_{rec}_a", "format": "opus", "status": "complete"}
  ]
}
`),
			"layers/transcript/layer.json": r.Replace(`{
  "id": "clyr_{rec}_t",
  "kind": "transcript",
  "recording_id": "rec_{rec}",
  "created_at": "{at}",
  "schema_version": 1,
  "source": "pipeline",
  "status": "complete"
}
`),
		}
	}
	writeDiscussion := func(root, name string, files map[string]string) {
		for rel, body := range files {
			p := filepath.Join(root, "discussions", name, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
		}
	}

	writeDiscussion(cloneDir, "old", discussionFiles("aaaa1111", "2026-10-07T21:57:53Z"))
	gitCmd(t, cloneDir, "add", "discussions")
	gitCmd(t, cloneDir, "commit", "-m", "add old discussion")
	gitCmd(t, cloneDir, "push", "origin", "HEAD:main")

	// upstream: the old recording is deleted, then a new one lands
	newFiles := discussionFiles("bbbb2222", "2026-10-13T01:15:17Z")
	upstream := filepath.Join(t.TempDir(), "upstream")
	gitCmd(t, t.TempDir(), "clone", bareDir, upstream)
	gitCmd(t, upstream, "rm", "-r", "-q", "discussions/old")
	gitCmd(t, upstream, "commit", "-m", "delete old recording")
	writeDiscussion(upstream, "new", newFiles)
	gitCmd(t, upstream, "add", "discussions")
	gitCmd(t, upstream, "commit", "-m", "add new discussion")
	gitCmd(t, upstream, "push", "origin", "HEAD")

	// local already applied the deletion but never committed it
	require.NoError(t, os.RemoveAll(filepath.Join(cloneDir, "discussions", "old")))

	s := newPullTestScheduler(t, cloneDir)

	_, err := s.pullTeamContext(context.Background(), cloneDir)
	require.NoError(t, err)

	assert.Empty(t, gitCmd(t, cloneDir, "ls-files", "-u"), "no unmerged entries")
	assert.Empty(t, gitCmd(t, cloneDir, "status", "--porcelain"), "tree matches upstream")
	assert.Empty(t, gitCmd(t, cloneDir, "stash", "list"), "autostash applied and dropped")
	assert.NoDirExists(t, filepath.Join(cloneDir, "discussions", "old"))
	for rel, want := range newFiles {
		got, readErr := os.ReadFile(filepath.Join(cloneDir, "discussions", "new", filepath.FromSlash(rel)))
		require.NoError(t, readErr)
		assert.Equal(t, want, string(got), rel)
	}
	for _, issue := range s.issues.GetIssues() {
		assert.NotEqual(t, IssueTypeMergeConflict, issue.Type, issue.Summary)
		assert.NotEqual(t, IssueTypeDiverged, issue.Type, issue.Summary)
	}
}

// verifyAutoResolvePaths confirms the ledger default resolve rules include data/.
// This is a guard against accidental removal of the auto-resolve config that
// would break the ConflictInSafePath test above.
func TestLedgerDefaultResolveRules_IncludeDataDir(t *testing.T) {
	paths := manifest.AutoResolvePaths(ledger.DefaultResolveRules)
	found := false
	for _, p := range paths {
		if strings.HasPrefix("data/github/prs.json", p) {
			found = true
			break
		}
	}
	assert.True(t, found, "ledger default resolve rules should cover data/ prefix")
}

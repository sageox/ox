package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createBareAndClone creates a bare git repo (simulating remote) and a clone of it.
// Returns (barePath, clonePath). Both are inside t.TempDir() and auto-cleaned.
func createBareAndClone(t *testing.T) (string, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("short: initializes and clones a real bare git repository")
	}

	base := t.TempDir()
	barePath := filepath.Join(base, "remote.git")
	clonePath := filepath.Join(base, "local")

	initBareRemote(t, barePath)

	// clone it
	runGit(t, base, "clone", barePath, clonePath)

	// same reason as the bare repo — no background gc in the clone either
	disableBackgroundGitMaintenance(t, filepath.Join(clonePath, ".git"))

	// configure git identity in clone (isolated to temp dir)
	runGit(t, clonePath, "config", "user.email", "test@example.com")
	runGit(t, clonePath, "config", "user.name", "Test")

	// create initial commit so main branch exists
	initFile := filepath.Join(clonePath, ".gitkeep")
	require.NoError(t, os.WriteFile(initFile, []byte(""), 0644))
	runGit(t, clonePath, "add", ".gitkeep")
	runGit(t, clonePath, "commit", "--no-verify", "-m", "initial")
	runGit(t, clonePath, "push")

	return barePath, clonePath
}

// runGit runs a git command in the given directory and fails the test on error.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s failed in %s: %s", strings.Join(args, " "), dir, string(out))
	return strings.TrimSpace(string(out))
}

// initTestGitRepo creates a minimal git repo at dir with an initial commit.
func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	gitEnv := append(os.Environ(), // safe: git subprocess in temp dir, not ox
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)

	cmds := [][]string{
		{"git", "init"},
		{"git", "config", "user.name", "Dev"},
		{"git", "config", "user.email", "dev@example.com"},
		{"git", "config", "commit.gpgsign", "false"},
	}
	for _, args := range cmds {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		cmd.Env = gitEnv
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "failed: %v: %s", args, string(out))
	}

	readme := filepath.Join(dir, "README.md")
	require.NoError(t, os.WriteFile(readme, []byte("repo"), 0644))

	cmd := exec.Command("git", "add", "README.md")
	cmd.Dir = dir
	cmd.Env = gitEnv
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git add: %s", string(out))

	cmd = exec.Command("git", "commit", "-m", "initial")
	cmd.Dir = dir
	cmd.Env = gitEnv
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "git commit: %s", string(out))
}

// writeSessionFiles creates a session directory with meta.json and .gitignore
// in the ledger, ready for commitAndPushLedger.
func writeSessionFiles(t *testing.T, ledgerPath, sessionName string) string {
	t.Helper()

	sessionsDir := filepath.Join(ledgerPath, "sessions")
	sessionDir := filepath.Join(sessionsDir, sessionName)
	require.NoError(t, os.MkdirAll(sessionDir, 0755))

	// write meta.json (the file that gets git-tracked)
	meta := fmt.Sprintf(`{"session_name":"%s","agent_id":"OxTest","created_at":"2026-01-01T00:00:00Z"}`, sessionName)
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "meta.json"), []byte(meta), 0644))

	// ensure .gitignore exists
	require.NoError(t, ensureSessionsGitignore(sessionsDir))

	return sessionDir
}

// cloneBare creates a second clone of the bare repo (simulating another team member).
func cloneBare(t *testing.T, barePath string) string {
	t.Helper()
	base := t.TempDir()
	clonePath := filepath.Join(base, "other")
	runGit(t, base, "clone", barePath, clonePath)
	runGit(t, clonePath, "config", "user.email", "other@example.com")
	runGit(t, clonePath, "config", "user.name", "Other")
	return clonePath
}

// commitCount returns the number of commits on the current branch.
func commitCount(t *testing.T, dir string) int {
	t.Helper()
	out := runGit(t, dir, "rev-list", "--count", "HEAD")
	var count int
	_, err := fmt.Sscanf(out, "%d", &count)
	require.NoError(t, err)
	return count
}

// isolatePushEnv changes CWD to the clone and sets SAGEOX_ENDPOINT to a fake
// value so pushLedger's RefreshRemoteCredentials finds no real credentials
// and doesn't rewrite the local file:// remote URL.
func isolatePushEnv(t *testing.T, clonePath string) {
	t.Helper()
	t.Chdir(clonePath)
	t.Setenv("SAGEOX_ENDPOINT", "https://test-only-no-creds.invalid")
}

func TestCommitAndPushLedger_Success(t *testing.T) {
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	sessionName := "2026-01-01T00-00-testuser-OxAbc1"
	writeSessionFiles(t, clonePath, sessionName)

	err := commitAndPushLedger(clonePath, sessionName)
	require.NoError(t, err)

	// verify the commit landed on the remote by cloning fresh and checking
	verifyClone := cloneBare(t, barePath)
	metaPath := filepath.Join(verifyClone, "sessions", sessionName, "meta.json")
	_, statErr := os.Stat(metaPath)
	assert.NoError(t, statErr, "meta.json should exist on remote after push")

	// verify commit message format
	msg := runGit(t, verifyClone, "log", "-1", "--format=%s")
	assert.Equal(t, fmt.Sprintf("session: %s", sessionName), msg)
}

// TestCommitAndPushLedger_LeavesAStagedPlanFileStaged: a session's commit,
// from session stop or `ox doctor`'s upload retry, never carries a plan file
// someone else staged; the file stays staged for the plan's own save. Failure
// prevented: an unsaved plan edit reaches the team in a `session:` commit
// (#1409).
func TestCommitAndPushLedger_LeavesAStagedPlanFileStaged(t *testing.T) {
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)
	const plan = "data/plans/2026-10-01-p/plan.md"
	require.NoError(t, os.MkdirAll(filepath.Join(clonePath, "data", "plans", "2026-10-01-p"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(clonePath, filepath.FromSlash(plan)), []byte("# unsaved\n"), 0o644))
	runGit(t, clonePath, "add", plan)
	sessionName := "2026-01-01T00-00-testuser-OxAbc1"
	writeSessionFiles(t, clonePath, sessionName)

	require.NoError(t, commitAndPushLedger(clonePath, sessionName))

	verifyClone := cloneBare(t, barePath)
	assert.FileExists(t, filepath.Join(verifyClone, "sessions", sessionName, "meta.json"))
	assert.NoFileExists(t, filepath.Join(verifyClone, filepath.FromSlash(plan)), "the session commit published a staged plan file")
	assert.Equal(t, plan, runGit(t, clonePath, "diff", "--cached", "--name-only"), "the plan file must stay staged")
}

func TestCommitAndPushLedger_NothingToCommit(t *testing.T) {
	_, clonePath := createBareAndClone(t)

	// git add will fail since the session files don't exist
	err := commitAndPushLedger(clonePath, "nonexistent-session")
	assert.Error(t, err, "should error when session files don't exist")
}

func TestPushLedger_ConflictWithDivergedRemote(t *testing.T) {
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	// local: write and commit a session (but don't push yet)
	sessionName := "2026-01-01T00-00-testuser-OxDiv1"
	writeSessionFiles(t, clonePath, sessionName)
	runGit(t, clonePath, "add", filepath.Join(clonePath, "sessions"))
	runGit(t, clonePath, "commit", "--no-verify", "-m", "session: "+sessionName)

	// remote: push a different commit from another clone to create divergence
	otherClone := cloneBare(t, barePath)
	otherFile := filepath.Join(otherClone, "other-file.txt")
	require.NoError(t, os.WriteFile(otherFile, []byte("diverge"), 0644))
	runGit(t, otherClone, "add", "other-file.txt")
	runGit(t, otherClone, "commit", "--no-verify", "-m", "concurrent commit")
	runGit(t, otherClone, "push")

	// now push from local — should handle the non-fast-forward with rebase retry
	err := pushLedger(context.Background(), clonePath)
	require.NoError(t, err, "pushLedger should succeed after rebase retry on diverged remote")

	// verify both commits exist on remote
	verifyClone := cloneBare(t, barePath)
	count := commitCount(t, verifyClone)
	// initial + concurrent + session = 3
	assert.Equal(t, 3, count, "remote should have all 3 commits after rebase")

	// verify our session file made it
	metaPath := filepath.Join(verifyClone, "sessions", sessionName, "meta.json")
	_, statErr := os.Stat(metaPath)
	assert.NoError(t, statErr, "session meta.json should be on remote after rebase+push")
}

func TestPushLedger_AuthFailureSurfacesClearError(t *testing.T) {
	_, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	// write and commit a file so there's something to push
	sessionName := "2026-01-01T00-00-testuser-OxAuth"
	writeSessionFiles(t, clonePath, sessionName)
	runGit(t, clonePath, "add", filepath.Join(clonePath, "sessions"))
	runGit(t, clonePath, "commit", "--no-verify", "-m", "session: "+sessionName)

	// point the remote to a URL that will produce "could not read Username"
	// which is one of the permanent failure patterns in pushLedger
	runGit(t, clonePath, "remote", "set-url", "origin", "https://github.com/nonexistent-org-12345/nonexistent-repo-67890.git")

	// disable git credential helpers so git fails immediately with "could not read Username"
	runGit(t, clonePath, "config", "credential.helper", "")
	// also set GIT_TERMINAL_PROMPT=0 to prevent interactive prompt
	t.Setenv("GIT_TERMINAL_PROMPT", "0")

	err := pushLedger(context.Background(), clonePath)
	require.Error(t, err, "should fail on auth error")
	assert.Contains(t, err.Error(), "not retryable",
		"auth errors should be flagged as not retryable")

	// verify the local commit is preserved (not lost due to the failed push)
	log := runGit(t, clonePath, "log", "--oneline")
	assert.Contains(t, log, sessionName,
		"local commit should still exist after failed push")
}

func TestPushLedger_RetryExhaustion(t *testing.T) {
	_, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	// write and commit
	sessionName := "2026-01-01T00-00-testuser-OxRetry"
	writeSessionFiles(t, clonePath, sessionName)
	runGit(t, clonePath, "add", filepath.Join(clonePath, "sessions"))
	runGit(t, clonePath, "commit", "--no-verify", "-m", "session: "+sessionName)

	// point to a nonexistent local path — git push fails with a transient-looking
	// error ("does not appear to be a git repository") that doesn't match permanent patterns
	runGit(t, clonePath, "remote", "set-url", "origin", "/nonexistent/bare/repo.git")

	err := pushLedger(context.Background(), clonePath)
	require.Error(t, err, "should fail after retry exhaustion")
	assert.Contains(t, err.Error(), "failed after 3 attempts",
		"error should indicate retry exhaustion")

	// the critical invariant: local commit must survive even though push failed
	log := runGit(t, clonePath, "log", "--oneline")
	assert.Contains(t, log, sessionName,
		"local commit MUST be preserved after push retry exhaustion")
}

func TestConcurrentSessionUploads(t *testing.T) {
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	// sequential uploads to same repo — the real-world pattern is sequential
	// per repo (CLI serializes), but we verify concurrent writes to different
	// session dirs don't corrupt each other
	const numSessions = 3
	errs := make([]error, numSessions)

	for i := 0; i < numSessions; i++ {
		sessionName := fmt.Sprintf("2026-01-01T00-%02d-user%d-Ox%04d", i, i, i)
		writeSessionFiles(t, clonePath, sessionName)
		errs[i] = commitAndPushLedger(clonePath, sessionName)
	}

	// all sequential uploads should succeed
	for i, err := range errs {
		assert.NoError(t, err, "session %d should succeed", i)
	}

	// verify all sessions reached remote
	verifyClone := cloneBare(t, barePath)
	for i := 0; i < numSessions; i++ {
		sessionName := fmt.Sprintf("2026-01-01T00-%02d-user%d-Ox%04d", i, i, i)
		metaPath := filepath.Join(verifyClone, "sessions", sessionName, "meta.json")
		_, statErr := os.Stat(metaPath)
		assert.NoError(t, statErr, "session %s should exist on remote", sessionName)
	}

	// verify total commit count: initial + 3 sessions = 4
	count := commitCount(t, verifyClone)
	assert.Equal(t, 4, count, "should have initial + 3 session commits")
}

func TestConcurrentSessionUploads_Parallel(t *testing.T) {
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	// true concurrent uploads — some will fail due to git index.lock contention
	// but the ones that succeed must not corrupt the repo
	const numSessions = 4
	var wg sync.WaitGroup
	errs := make([]error, numSessions)

	for i := 0; i < numSessions; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sessionName := fmt.Sprintf("2026-01-01T01-%02d-user%d-Ox%04d", idx, idx, idx)
			writeSessionFiles(t, clonePath, sessionName)
			errs[idx] = commitAndPushLedger(clonePath, sessionName)
		}(i)
	}
	wg.Wait()

	var succeeded int
	for _, err := range errs {
		if err == nil {
			succeeded++
		}
	}

	// at least one should succeed; git lock contention may fail others
	assert.Greater(t, succeeded, 0, "at least one concurrent session should succeed")

	// verify remote integrity: successful sessions must be present
	verifyClone := cloneBare(t, barePath)
	for i := 0; i < numSessions; i++ {
		sessionName := fmt.Sprintf("2026-01-01T01-%02d-user%d-Ox%04d", i, i, i)
		metaPath := filepath.Join(verifyClone, "sessions", sessionName, "meta.json")
		if errs[i] == nil {
			_, statErr := os.Stat(metaPath)
			assert.NoError(t, statErr, "session %s succeeded but missing from remote", sessionName)
		}
	}

	// verify no corruption: git fsck on the bare repo
	cmd := exec.Command("git", "-C", barePath, "fsck", "--no-dangling")
	out, err := cmd.CombinedOutput()
	assert.NoError(t, err, "git fsck should pass (no corruption): %s", string(out))
}

func TestPushLedger_EmptyGitRoot_NoPanic(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git operations")
	}
	barePath, clonePath := createBareAndClone(t)

	// capture original remote URL before pushLedger runs
	originalRemote := strings.TrimSpace(runGit(t, clonePath, "remote", "get-url", "origin"))

	// cd to a non-git dir so findGitRoot() returns ""
	nonGitDir := t.TempDir()
	t.Chdir(nonGitDir)

	sessionName := "2026-01-01T00-00-testuser-OxEmpty"
	writeSessionFiles(t, clonePath, sessionName)
	runGit(t, clonePath, "add", filepath.Join(clonePath, "sessions"))
	runGit(t, clonePath, "commit", "--no-verify", "-m", "session: "+sessionName)

	// when findGitRoot() is empty, pushLedger must skip credential refresh
	// entirely — not fall back to the Default endpoint which would corrupt
	// the remote URL by injecting oauth2 credentials into a file:// URL
	assert.NotPanics(t, func() {
		_ = pushLedger(context.Background(), clonePath)
	})

	// verify remote URL was not corrupted by credential injection
	afterRemote := strings.TrimSpace(runGit(t, clonePath, "remote", "get-url", "origin"))
	assert.Equal(t, originalRemote, afterRemote,
		"remote URL must not be modified when git root is empty")

	// verify push still succeeded (no credential injection needed for file:// remotes)
	verifyClone := cloneBare(t, barePath)
	metaPath := filepath.Join(verifyClone, "sessions", sessionName, "meta.json")
	_, err := os.Stat(metaPath)
	assert.NoError(t, err, "session should be pushed to remote despite empty git root")
}

func TestEnsureSessionsGitignore(t *testing.T) {
	t.Run("creates gitignore when missing", func(t *testing.T) {
		dir := t.TempDir()
		sessionsDir := filepath.Join(dir, "sessions")
		require.NoError(t, os.MkdirAll(sessionsDir, 0755))

		err := ensureSessionsGitignore(sessionsDir)
		require.NoError(t, err)

		content, err := os.ReadFile(filepath.Join(sessionsDir, ".gitignore"))
		require.NoError(t, err)
		assert.Contains(t, string(content), "LFS pointer files")
		assert.Contains(t, string(content), "committed to git")
	})

	t.Run("idempotent when gitignore exists", func(t *testing.T) {
		dir := t.TempDir()
		sessionsDir := filepath.Join(dir, "sessions")
		require.NoError(t, os.MkdirAll(sessionsDir, 0755))

		require.NoError(t, ensureSessionsGitignore(sessionsDir))
		require.NoError(t, ensureSessionsGitignore(sessionsDir))
	})

	t.Run("overwrites legacy gitignore", func(t *testing.T) {
		dir := t.TempDir()
		sessionsDir := filepath.Join(dir, "sessions")
		require.NoError(t, os.MkdirAll(sessionsDir, 0755))

		// write legacy content that excluded pointer files
		legacy := "*.jsonl\n*.html\n*.md\n!meta.json\n"
		require.NoError(t, os.WriteFile(filepath.Join(sessionsDir, ".gitignore"), []byte(legacy), 0644))

		err := ensureSessionsGitignore(sessionsDir)
		require.NoError(t, err)

		content, err := os.ReadFile(filepath.Join(sessionsDir, ".gitignore"))
		require.NoError(t, err)
		assert.NotContains(t, string(content), "*.jsonl", "should remove legacy exclusion patterns")
		assert.NotContains(t, string(content), "!meta.json", "should remove legacy inclusion pattern")
		assert.Contains(t, string(content), "LFS pointer files")
	})
}

func TestCommitAndPushLedger_IncludesPointerFiles(t *testing.T) {
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	sessionName := "2026-01-01T00-00-testuser-OxPtr1"
	sessionDir := writeSessionFiles(t, clonePath, sessionName)

	// write LFS pointer files (simulating what WriteSessionMeta does)
	pointerContent := "version https://git-lfs.github.com/spec/v1\noid sha256:abc123\nsize 1024\n"
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "raw.jsonl"), []byte(pointerContent), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "summary.md"), []byte(pointerContent), 0644))

	err := commitAndPushLedger(clonePath, sessionName)
	require.NoError(t, err)

	// verify pointer files reached remote
	verifyClone := cloneBare(t, barePath)
	for _, name := range []string{"raw.jsonl", "summary.md"} {
		path := filepath.Join(verifyClone, "sessions", sessionName, name)
		data, readErr := os.ReadFile(path)
		require.NoError(t, readErr, "%s should exist on remote", name)
		assert.Contains(t, string(data), "sha256:abc123", "%s should contain OID reference", name)
	}
}

func TestCommitAndPushLedgerWithExtras_IncludesPointerFiles(t *testing.T) {
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	sessionName := "2026-01-01T00-00-testuser-OxPtr2"
	sessionDir := writeSessionFiles(t, clonePath, sessionName)

	// write summary.json (not a field named "key": the secret guard treats that as a credential name)
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "summary.json"), []byte(`{"topic":"value"}`), 0644))

	err := commitAndPushLedgerWithExtras(clonePath, sessionName, true)
	require.NoError(t, err)

	// verify summary.json reached remote
	verifyClone := cloneBare(t, barePath)
	for _, name := range []string{"summary.json"} {
		path := filepath.Join(verifyClone, "sessions", sessionName, name)
		_, readErr := os.Stat(path)
		assert.NoError(t, readErr, "%s should exist on remote", name)
	}
}

func TestCommitAndPushLedgerWithExtras_IncludesSummary(t *testing.T) {
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	sessionName := "2026-01-01T00-00-testuser-OxExtr"

	// write session files plus summary.json
	sessionDir := writeSessionFiles(t, clonePath, sessionName)
	summaryJSON := `{"key_decisions":["used table-driven tests"]}`
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "summary.json"), []byte(summaryJSON), 0644))

	err := commitAndPushLedgerWithExtras(clonePath, sessionName, true)
	require.NoError(t, err)

	// verify summary.json reached remote
	verifyClone := cloneBare(t, barePath)
	summaryPath := filepath.Join(verifyClone, "sessions", sessionName, "summary.json")
	data, readErr := os.ReadFile(summaryPath)
	require.NoError(t, readErr, "summary.json should exist on remote")
	assert.Contains(t, string(data), "key_decisions")
}

func TestCommitAndPushLedgerWithExtras_WithoutSummary(t *testing.T) {
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	sessionName := "2026-01-01T00-00-testuser-OxNoSm"
	writeSessionFiles(t, clonePath, sessionName)

	// includeSummary=false should still commit meta.json and .gitignore
	err := commitAndPushLedgerWithExtras(clonePath, sessionName, false)
	require.NoError(t, err)

	verifyClone := cloneBare(t, barePath)
	metaPath := filepath.Join(verifyClone, "sessions", sessionName, "meta.json")
	_, statErr := os.Stat(metaPath)
	assert.NoError(t, statErr, "meta.json should exist on remote")

	// summary.json should NOT be present
	summaryPath := filepath.Join(verifyClone, "sessions", sessionName, "summary.json")
	_, statErr = os.Stat(summaryPath)
	assert.True(t, os.IsNotExist(statErr), "summary.json should not exist on remote when not included")
}

func TestFindGitRootFrom(t *testing.T) {
	t.Run("finds root from nested dir", func(t *testing.T) {
		dir := t.TempDir()
		runGit(t, dir, "init")

		nested := filepath.Join(dir, "a", "b", "c")
		require.NoError(t, os.MkdirAll(nested, 0755))

		root, err := findGitRootFrom(nested)
		require.NoError(t, err)
		// resolve symlinks for macOS /private/var/folders vs /var/folders
		expected, _ := filepath.EvalSymlinks(dir)
		got, _ := filepath.EvalSymlinks(root)
		assert.Equal(t, expected, got)
	})

	t.Run("errors when no git root", func(t *testing.T) {
		dir := t.TempDir()
		_, err := findGitRootFrom(dir)
		assert.Error(t, err, "should error when no .git exists")
	})
}

func TestPushLedger_RebaseConflict_LocalCommitPreserved(t *testing.T) {
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	// create a file that will conflict
	conflictFile := filepath.Join(clonePath, "conflict.txt")
	require.NoError(t, os.WriteFile(conflictFile, []byte("local version"), 0644))
	runGit(t, clonePath, "add", "conflict.txt")
	runGit(t, clonePath, "commit", "--no-verify", "-m", "local change")
	localCommitHash := runGit(t, clonePath, "rev-parse", "HEAD")

	// push a conflicting change from another clone
	otherClone := cloneBare(t, barePath)
	otherConflictFile := filepath.Join(otherClone, "conflict.txt")
	require.NoError(t, os.WriteFile(otherConflictFile, []byte("remote version"), 0644))
	runGit(t, otherClone, "add", "conflict.txt")
	runGit(t, otherClone, "commit", "--no-verify", "-m", "conflicting remote change")
	runGit(t, otherClone, "push")

	// push from local — rebase will conflict
	err := pushLedger(context.Background(), clonePath)
	require.Error(t, err, "push should fail when rebase encounters conflict")
	assert.Contains(t, err.Error(), "rebase",
		"failure should come from rebase conflict handling")

	// critical safety: the local commit must survive a failed rebase
	currentHead := runGit(t, clonePath, "rev-parse", "HEAD")
	assert.Equal(t, localCommitHash, currentHead,
		"local commit must be preserved after failed rebase — HEAD should be restored")

	// verify the local file content is intact
	content, readErr := os.ReadFile(conflictFile)
	require.NoError(t, readErr)
	assert.Equal(t, "local version", string(content),
		"local file content must be preserved after failed rebase")
}

func TestPushFailure_LedgerCommitPreserved(t *testing.T) {
	_, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	sessionName := "2026-01-01T00-00-testuser-OxComP"
	writeSessionFiles(t, clonePath, sessionName)

	// break remote so push fails but commit succeeds
	runGit(t, clonePath, "remote", "set-url", "origin", "/nonexistent/broken/repo.git")

	err := commitAndPushLedger(clonePath, sessionName)
	require.Error(t, err, "push should fail with broken remote")

	// the local git commit must survive the failed push so a future push can
	// succeed without re-committing
	log := runGit(t, clonePath, "log", "--oneline")
	assert.Contains(t, log, sessionName,
		"local commit must be preserved after push failure")

	// verify the committed tree contains the session files
	files := runGit(t, clonePath, "diff", "--name-only", "HEAD~1", "HEAD")
	assert.Contains(t, files, "sessions/"+sessionName+"/meta.json",
		"meta.json should be in the committed diff")
}

func TestPushFailure_RetrySucceedsAfterRemoteFix(t *testing.T) {
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	sessionName := "2026-01-01T00-00-testuser-OxRFix"
	writeSessionFiles(t, clonePath, sessionName)

	// break remote so initial push fails
	runGit(t, clonePath, "remote", "set-url", "origin", "/nonexistent/broken/repo.git")

	err := commitAndPushLedger(clonePath, sessionName)
	require.Error(t, err, "first push should fail with broken remote")

	// fix the remote back to the real bare repo
	runGit(t, clonePath, "remote", "set-url", "origin", barePath)

	// retry push — the commit already exists locally, so just push
	err = pushLedger(context.Background(), clonePath)
	require.NoError(t, err, "retry push should succeed after remote is fixed")

	// verify the session reached the remote
	verifyClone := cloneBare(t, barePath)
	metaPath := filepath.Join(verifyClone, "sessions", sessionName, "meta.json")
	_, statErr := os.Stat(metaPath)
	assert.NoError(t, statErr, "session meta.json should exist on remote after retry")
}

func TestCommitAndPushLedger_EmptySessionDir(t *testing.T) {
	_, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)

	sessionName := "2026-01-01T00-00-testuser-OxEmty"
	// create the session directory but put NO files in it
	sessionsDir := filepath.Join(clonePath, "sessions")
	sessionDir := filepath.Join(sessionsDir, sessionName)
	require.NoError(t, os.MkdirAll(sessionDir, 0755))
	require.NoError(t, ensureSessionsGitignore(sessionsDir))

	err := commitAndPushLedger(clonePath, sessionName)
	require.Error(t, err, "should error when session dir exists but has no files to commit")
	assert.ErrorIs(t, err, errSessionFilesMoved, "the caller must learn the files are gone, so it can write them again")
}

// A push that never got the Ledger lock says so, instead of reading as a slow
// secret scan.
// Failure prevented: with the daemon holding the lock, every push failed with
// a bare "context deadline exceeded" under secret_gate, which sent the coworker
// hunting for a scan-budget bug while the real fix was to stop the daemon.
func TestPushLedger_LockHeldByAnotherProcessIsNamed(t *testing.T) {
	if testing.Short() {
		t.Skip("short: waits out the 2m repo lock timeout")
	}
	if runtime.GOOS == "windows" {
		// fileutil.tryFlock is a no-op on Windows, so a lock held by another
		// process cannot block this one there; the claim does not hold.
		t.Skip("windows: the repo lock is in-process only")
	}
	barePath, clonePath := createBareAndClone(t)
	isolatePushEnv(t, clonePath)
	sessionName := "2026-01-01T00-00-testuser-OxLock1"
	writeSessionFiles(t, clonePath, sessionName)
	runGit(t, clonePath, "add", filepath.Join(clonePath, "sessions"))
	runGit(t, clonePath, "commit", "--no-verify", "-m", "session: "+sessionName)

	// The lock holder is a separate process, as the daemon was: the in-process
	// gate in fileutil must not be what makes this pass.
	holder := exec.Command(os.Args[0], "-test.run=^TestHelperHoldRepoLock$")
	holder.Env = append(os.Environ(), "OX_TEST_HOLD_REPO_LOCK="+clonePath) // safe: re-execs this test binary with the test's isolated env, not ox
	stdin, err := holder.StdinPipe()
	require.NoError(t, err)
	stdout, err := holder.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, holder.Start())
	t.Cleanup(func() { _ = holder.Process.Kill(); _ = holder.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "held\n", line, "the subprocess must hold the lock before the push starts")

	prevGateTimeout := pushLedgerGateTimeout
	pushLedgerGateTimeout = 300 * time.Millisecond
	t.Cleanup(func() { pushLedgerGateTimeout = prevGateTimeout })

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err = pushLedger(ctx, clonePath)
	pushLedgerGateTimeout = prevGateTimeout
	require.NoError(t, stdin.Close(), "release the subprocess lock")
	require.NoError(t, holder.Wait())

	require.ErrorIs(t, err, errLedgerLockBusy)
	assert.Equal(t, 1, commitCount(t, cloneBare(t, barePath)), "nothing reaches the remote without the lock")

	require.NoError(t, pushLedger(context.Background(), clonePath), "the push succeeds once the lock is free")
	assert.Equal(t, 2, commitCount(t, cloneBare(t, barePath)))
}

// TestHelperHoldRepoLock is the lock-holding subprocess for
// TestPushLedger_LockHeldByAnotherProcessIsNamed; it does nothing otherwise.
func TestHelperHoldRepoLock(t *testing.T) {
	repo := os.Getenv("OX_TEST_HOLD_REPO_LOCK")
	if repo == "" {
		t.Skip("helper process only")
	}
	require.NoError(t, gitutil.WithRepoLock(context.Background(), repo, func() error {
		fmt.Println("held")
		_, _ = io.Copy(io.Discard, os.Stdin) // hold until the parent closes stdin
		return nil
	}))
}

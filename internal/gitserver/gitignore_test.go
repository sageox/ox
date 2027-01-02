package gitserver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/addons"
	"github.com/sageox/ox/internal/gitutil"
)

// runGit runs a git command in the given directory and fails the test on error.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
}

// setupGitRepoWithSageox creates a git repo with a committed .sageox/sync.manifest.
func setupGitRepoWithSageox(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	require.NoError(t, exec.Command("git", "init", "--initial-branch=main", dir).Run())
	require.NoError(t, exec.Command("git", "-C", dir, "config", "user.name", "test").Run())
	require.NoError(t, exec.Command("git", "-C", dir, "config", "user.email", "test@test.com").Run())

	sageoxDir := filepath.Join(dir, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, "sync.manifest"), []byte("includes: [\"*\"]"), 0644))
	require.NoError(t, exec.Command("git", "-C", dir, "add", ".sageox/sync.manifest").Run())
	require.NoError(t, exec.Command("git", "-C", dir, "commit", "-m", "initial").Run())
	return dir
}

func TestEnsureCheckoutGitignore_CreatesAndCommits(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := setupGitRepoWithSageox(t)

	require.NoError(t, EnsureCheckoutGitignore(dir))

	content, err := os.ReadFile(filepath.Join(dir, ".sageox", ".gitignore"))
	require.NoError(t, err)

	for _, entry := range checkoutRequiredEntries {
		assert.Contains(t, string(content), entry,
			"gitignore should contain required entry: %s", entry)
	}

	// verify it was committed (not untracked)
	output, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(output)),
		"gitignore should be committed, not untracked")
}

func TestEnsureCheckoutGitignore_Idempotent(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := setupGitRepoWithSageox(t)

	// run twice
	require.NoError(t, EnsureCheckoutGitignore(dir))
	require.NoError(t, EnsureCheckoutGitignore(dir))

	content, err := os.ReadFile(filepath.Join(dir, ".sageox", ".gitignore"))
	require.NoError(t, err)

	// each entry should appear exactly once
	for _, entry := range checkoutRequiredEntries {
		count := strings.Count(string(content), entry)
		assert.Equal(t, 1, count,
			"entry %q should appear exactly once, found %d", entry, count)
	}
}

// A sparse Team Context mirror can lose the worktree copy while HEAD still
// owns the policy. Rebuilding it from defaults loses team rules and leaves a
// housekeeping commit ahead of the remote.
func TestEnsureCheckoutGitignore_RestoresTrackedSparsePolicy(t *testing.T) {
	dir := setupGitRepoWithSageox(t)
	const rel = ".sageox/.gitignore"
	ignorePath := filepath.Join(dir, rel)
	policy := strings.Join(append([]string{"# team policy", "!team-custom.json"}, checkoutRequiredEntries...), "\n") + "\n"
	require.NoError(t, os.WriteFile(ignorePath, []byte(policy), 0o644))
	runGit(t, dir, "add", "--", rel)
	runGit(t, dir, "commit", "-m", "track the team's ignore policy", "--", rel)
	before, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	runGit(t, dir, "sparse-checkout", "set", "--no-cone", "/.sageox/sync.manifest")
	require.NoFileExists(t, ignorePath)

	t.Chdir(filepath.Dir(dir))
	t.Setenv("GIT_TRACE", "1")
	require.NoError(t, EnsureCheckoutGitignore(filepath.Base(dir)))

	after, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	require.Equal(t, string(before), string(after), "a lost worktree file must not create a new commit")
	restored, err := os.ReadFile(ignorePath)
	require.NoError(t, err)
	require.Equal(t, policy, string(restored))
}

func TestEnsureCheckoutGitignore_ReportsCorruptIndex(t *testing.T) {
	t.Parallel()
	dir := setupGitRepoWithSageox(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "index"), []byte("invalid git index\n"), 0o644))

	err := EnsureCheckoutGitignore(dir)
	require.ErrorContains(t, err, "check tracked checkout gitignore")
	require.ErrorContains(t, err, "index file")
	require.NoFileExists(t, filepath.Join(dir, CheckoutGitignorePath))
}

func TestEnsureCheckoutGitignore_CancelsWhileHelperHoldsStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a shell Git wrapper")
	}
	dir := setupGitRepoWithSageox(t)
	bin := t.TempDir()
	started := filepath.Join(bin, "started")
	t.Setenv("OX_TEST_GIT_STARTED", started)
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("requires perl to detach the helper's process group")
	}
	// The helper leaves Git's process group, so the group kill misses it and
	// it keeps stderr open. Only WaitDelay can end the wait.
	require.NoError(t, fakecli.WriteFile(filepath.Join(bin, "git"), []byte(`#!/bin/sh
perl -e 'setpgrp(0, 0); exec "sleep", "10"' >/dev/null &
echo $! > "$OX_TEST_GIT_STARTED.pid"
touch "$OX_TEST_GIT_STARTED"
wait
`), 0o755))
	t.Cleanup(func() {
		data, err := os.ReadFile(started + ".pid")
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	})
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithCancel(gitutil.WithGitWaitDelay(t.Context(), 100*time.Millisecond))
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- EnsureCheckoutGitignoreCtx(ctx, dir) }()
	require.Eventually(t, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "Git wrapper never started its helper")
	cancel()

	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("checkout waited for the canceled Git helper")
	}
}

func TestEnsureCheckoutGitignore_RejectsNonRegularTrackedPolicy(t *testing.T) {
	t.Parallel()
	dir := setupGitRepoWithSageox(t)
	const rel = ".sageox/.gitignore"
	ignorePath := filepath.Join(dir, rel)
	if err := os.Symlink("unrelated-policy", ignorePath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	runGit(t, dir, "add", "--", rel)
	runGit(t, dir, "commit", "-m", "track a non-regular ignore policy", "--", rel)
	runGit(t, dir, "sparse-checkout", "set", "--no-cone", "/.sageox/sync.manifest")

	require.ErrorContains(t, EnsureCheckoutGitignore(dir), "must be a regular file")
	_, err := os.Lstat(ignorePath)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestEnsureCheckoutGitignore_RejectsInvalidCheckoutShapes(t *testing.T) {
	t.Parallel()
	t.Run("repo path is a file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(file, nil, 0o644))
		require.Error(t, EnsureCheckoutGitignore(file))
	})
	t.Run(".sageox is a file", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".sageox"), nil, 0o644))
		require.ErrorContains(t, EnsureCheckoutGitignore(dir), "must be a directory")
	})
	t.Run("policy is a directory", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, CheckoutGitignorePath), 0o755))
		require.ErrorContains(t, EnsureCheckoutGitignore(dir), "must be a regular file")
	})
}

func TestEnsureCheckoutGitignore_ReportsUnreadablePolicy(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires POSIX permission enforcement")
	}
	t.Run("policy unreadable", func(t *testing.T) {
		dir := t.TempDir()
		policy := filepath.Join(dir, CheckoutGitignorePath)
		require.NoError(t, os.MkdirAll(filepath.Dir(policy), 0o755))
		require.NoError(t, os.WriteFile(policy, []byte("*\n"), 0o000))
		require.ErrorContains(t, EnsureCheckoutGitignore(dir), "read checkout gitignore")
	})
	t.Run(".sageox unsearchable", func(t *testing.T) {
		dir := t.TempDir()
		sageox := filepath.Join(dir, ".sageox")
		require.NoError(t, os.MkdirAll(sageox, 0o755))
		require.NoError(t, os.Chmod(sageox, 0o000))
		t.Cleanup(func() { _ = os.Chmod(sageox, 0o755) })
		require.ErrorContains(t, EnsureCheckoutGitignore(dir), "inspect checkout gitignore")
	})
}

func TestEnsureCheckoutGitignore_PreservesExisting(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := setupGitRepoWithSageox(t)

	// write an old-style gitignore with custom entries, then commit
	existing := "# Custom\nmy-custom-file.txt\ncheckout.json\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".sageox", ".gitignore"), []byte(existing), 0644))
	require.NoError(t, exec.Command("git", "-C", dir, "add", ".sageox/.gitignore").Run())
	require.NoError(t, exec.Command("git", "-C", dir, "commit", "-m", "existing gitignore").Run())

	require.NoError(t, EnsureCheckoutGitignore(dir))

	content, err := os.ReadFile(filepath.Join(dir, ".sageox", ".gitignore"))
	require.NoError(t, err)

	// custom entries preserved
	assert.Contains(t, string(content), "my-custom-file.txt")
	assert.Contains(t, string(content), "checkout.json")
	// required entries added
	assert.Contains(t, string(content), "*")
	assert.Contains(t, string(content), "!.gitignore")
	assert.Contains(t, string(content), "!sync.manifest")
}

func TestEnsureCheckoutGitignore_NoSageoxDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// no .sageox/ — should be a no-op
	require.NoError(t, EnsureCheckoutGitignore(dir))

	_, err := os.Stat(filepath.Join(dir, ".sageox", ".gitignore"))
	assert.True(t, os.IsNotExist(err), "should not create .sageox/.gitignore when .sageox/ doesn't exist")
}

func TestEnsureCheckoutGitignore_CommittedFilesReIncluded(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	// The .sageox/.gitignore uses * to ignore everything, then !sync.manifest
	// to re-include it. Files already committed (like sync.manifest) remain
	// tracked regardless, but the re-include ensures new clones can also
	// add them without the gitignore blocking the operation.
	dir := setupGitRepoWithSageox(t)

	require.NoError(t, EnsureCheckoutGitignore(dir))

	content, err := os.ReadFile(filepath.Join(dir, ".sageox", ".gitignore"))
	require.NoError(t, err)

	// sync.manifest must be re-included via negation pattern
	assert.Contains(t, string(content), "!sync.manifest",
		"gitignore must re-include sync.manifest")

	// verify sync.manifest is still tracked
	lsOutput, err := exec.Command("git", "-C", dir, "ls-files", ".sageox/sync.manifest").Output()
	require.NoError(t, err)
	assert.Contains(t, string(lsOutput), "sync.manifest",
		"sync.manifest should still be tracked by git")
}

// TestEnsureCheckoutGitignore_GitStatusClean verifies that after writing
// the gitignore and creating daemon cache files, git status --porcelain
// does not report .sageox/cache/ files as untracked. This is the core
// regression test for the GC reclone blocking bug.
func TestEnsureCheckoutGitignore_GitStatusClean(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := setupGitRepoWithSageox(t)

	// apply the gitignore (simulates what clone does — writes + commits)
	require.NoError(t, EnsureCheckoutGitignore(dir))

	// simulate daemon writing cache files
	cacheDir := filepath.Join(dir, ".sageox", "cache")
	require.NoError(t, os.MkdirAll(cacheDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "sync-state.json"), []byte(`{"last_sync":"2024-01-01T00:00:00Z"}`), 0600))

	// git status should be clean — cache/ is ignored by .sageox/.gitignore
	output, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(output)),
		"git status should be clean after gitignore excludes cache/, got: %s", output)
}

// TestEnsureCheckoutGitignore_ForceCommittedFilesStayTracked verifies that
// files which MUST be committed in .sageox/ (like sync.manifest) remain
// tracked even after the gitignore is applied. This is a regression guard
// ensuring the gitignore doesn't accidentally hide committed files.
func TestEnsureCheckoutGitignore_ForceCommittedFilesStayTracked(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := setupGitRepoWithSageox(t)

	// apply gitignore
	require.NoError(t, EnsureCheckoutGitignore(dir))

	// these files MUST remain tracked after gitignore is applied
	mustBeTracked := []string{
		".sageox/sync.manifest",
		".sageox/.gitignore", // the gitignore itself should be committed
	}

	for _, file := range mustBeTracked {
		output, err := exec.Command("git", "-C", dir, "ls-files", file).Output()
		require.NoError(t, err)
		assert.NotEmpty(t, strings.TrimSpace(string(output)),
			"%s must remain tracked by git after gitignore is applied", file)
	}

	// these files should NOT be tracked (daemon-written, ignored by gitignore)
	mustNotBeTracked := []string{
		".sageox/cache/sync-state.json",
		".sageox/checkout.json",
		".sageox/workspaces.jsonl",
	}

	// create them first so we can verify they're ignored
	for _, file := range mustNotBeTracked {
		full := filepath.Join(dir, file)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0755))
		require.NoError(t, os.WriteFile(full, []byte("test"), 0644))
	}

	// verify git status doesn't show them
	output, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(output)),
		"daemon-written files should be ignored, got: %s", output)
}

// TestEnsureCheckoutGitignore_AddOnsLockReIncluded is the regression test for
// ADR-032 D5's first silent-failure trap: .sageox/.gitignore is deny-all, so a
// lock file left off the allow-list is silently never committed and never
// reaches a teammate — no error, nothing in the logs. A test that only checks
// the entry is a substring of checkoutRequiredEntries proves nothing about
// actual git behavior; this drives the real writer and asks real git.
func TestEnsureCheckoutGitignore_AddOnsLockReIncluded(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := setupGitRepoWithSageox(t)
	require.NoError(t, EnsureCheckoutGitignore(dir))

	lockRel := addons.LockRelativePath // ".sageox/add-ons.lock.json"
	scratchRel := ".sageox/scratch-cache.json"

	// git check-ignore evaluates a pattern against a path; the target file
	// need not exist on disk. Exit 1 with no output means "not ignored" —
	// exactly what the team's add-ons selection needs to be committable.
	lockOut, lockErr := exec.Command("git", "-C", dir, "check-ignore", lockRel).CombinedOutput()
	assert.Error(t, lockErr,
		"add-ons.lock.json must NOT be ignored by .sageox/.gitignore (ADR-032 D5), git check-ignore matched: %s", lockOut)

	// a sibling scratch file has no re-include entry and must remain caught by
	// the deny-all `*` baseline — proves the allow-list entry is scoped to the
	// lock file, not a blanket unignore of .sageox/.
	scratchOut, scratchErr := exec.Command("git", "-C", dir, "check-ignore", scratchRel).CombinedOutput()
	require.NoError(t, scratchErr, "sibling scratch file should remain ignored by the deny-all baseline: %s", scratchOut)
	assert.Equal(t, scratchRel, strings.TrimSpace(string(scratchOut)))
}

// TestEnsureCheckoutGitignore_AddOnsLockCommittable proves the practical
// consequence of the allow-list entry end to end: once .sageox/.gitignore is
// written, an actual add-ons.lock.json on disk shows up as stageable/committed
// rather than as an untracked-and-ignored file `git status --porcelain` (and
// therefore `ox addons`) would silently drop.
func TestEnsureCheckoutGitignore_AddOnsLockCommittable(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := setupGitRepoWithSageox(t)
	require.NoError(t, EnsureCheckoutGitignore(dir))

	lockAbs := filepath.Join(dir, filepath.FromSlash(addons.LockRelativePath))
	require.NoError(t, os.MkdirAll(filepath.Dir(lockAbs), 0755))
	require.NoError(t, os.WriteFile(lockAbs, []byte(`{"schema_version":1,"addons":[]}`), 0644))

	runGit(t, dir, "add", "--sparse", addons.LockRelativePath)
	staged, err := exec.Command("git", "-C", dir, "diff", "--cached", "--name-only").Output()
	require.NoError(t, err)
	assert.Contains(t, strings.Split(strings.TrimSpace(string(staged)), "\n"), addons.LockRelativePath,
		"add-ons.lock.json must be stageable, not silently ignored")
}

func TestCheckoutGitignoreNeedsFix_NoSageoxDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	assert.False(t, CheckoutGitignoreNeedsFix(dir))
}

func TestCheckoutGitignoreNeedsFix_MissingFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".sageox"), 0755))
	assert.True(t, CheckoutGitignoreNeedsFix(dir))
}

func TestCheckoutGitignoreNeedsFix_OldStyleFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sageoxDir := filepath.Join(dir, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755))

	// old-style gitignore that enumerates files — missing * and re-includes
	require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, ".gitignore"),
		[]byte("checkout.json\nworkspaces.jsonl\ncache/\n"), 0644))
	assert.True(t, CheckoutGitignoreNeedsFix(dir), "should detect old-style gitignore missing * and re-includes")
}

func TestCheckoutGitignoreNeedsFix_IncompleteReIncludes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sageoxDir := filepath.Join(dir, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755))

	// has wildcard but missing !sync.manifest
	require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, ".gitignore"),
		[]byte("*\n!.gitignore\n"), 0644))
	assert.True(t, CheckoutGitignoreNeedsFix(dir), "should detect missing !sync.manifest")
}

func TestCheckoutGitignoreNeedsFix_Complete(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sageoxDir := filepath.Join(dir, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755))

	// build from checkoutRequiredEntries itself, not a hardcoded literal list —
	// a second copy of the same fact drifts the moment a new entry (e.g. the
	// add-ons lock allow-list) is added and this test forgets to follow.
	content := strings.Join(checkoutRequiredEntries, "\n") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, ".gitignore"), []byte(content), 0644))
	assert.False(t, CheckoutGitignoreNeedsFix(dir), "should not need fix when all entries present")
}

// TestEnsureGitignoreBeforeCommit_UntracksRootCodeDB is a regression test for the
// bug where codedb/ was committed to the ledger root because CodeDBSharedDir
// pointed to the ledger root instead of .sageox/cache/codedb/.
func TestEnsureGitignoreBeforeCommit_UntracksRootCodeDB(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := setupGitRepoWithSageox(t)

	// simulate: codedb/ was committed at the ledger root (the old bug)
	codedbDir := filepath.Join(dir, "codedb")
	require.NoError(t, os.MkdirAll(codedbDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(codedbDir, "index.db"), []byte("fake-db"), 0644))
	runGit(t, dir, "add", "codedb/")
	runGit(t, dir, "commit", "-m", "accidentally commit codedb")

	// verify codedb/ is tracked before the fix
	lsOut, err := exec.Command("git", "-C", dir, "ls-files", "codedb/").Output()
	require.NoError(t, err)
	assert.NotEmpty(t, strings.TrimSpace(string(lsOut)), "codedb/ should be tracked before fix")

	// run the pre-commit guard
	EnsureGitignoreBeforeCommit(dir)

	// verify codedb/ is no longer tracked
	lsOut, err = exec.Command("git", "-C", dir, "ls-files", "codedb/").Output()
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(lsOut)), "codedb/ should be untracked after fix")

	// verify codedb/ directory was deleted from disk (prevents git add -A re-staging)
	_, err = os.Stat(codedbDir)
	assert.True(t, os.IsNotExist(err), "codedb/ should be deleted from disk after fix")
}

// TestEnsureCheckoutGitignore_WithSparseCheckout is a regression test for the
// bug where git add .sageox/.gitignore fails during TwoPhaseClone because
// sparse-checkout blocks staging files outside the sparse definition.
// Without --sparse on git add, this test fails with:
//
//	"The following paths and/or pathspecs matched paths that exist
//	 outside of your sparse-checkout definition"
func TestEnsureCheckoutGitignore_WithSparseCheckout(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := setupGitRepoWithSageox(t)

	// enable sparse-checkout in --no-cone mode (same as TwoPhaseClone)
	runGit(t, dir, "sparse-checkout", "set", "--no-cone", ".sageox/")

	// this is the exact call that fails during TwoPhaseClone (line 106)
	require.NoError(t, EnsureCheckoutGitignore(dir))

	// verify file exists with required entries
	content, err := os.ReadFile(filepath.Join(dir, ".sageox", ".gitignore"))
	require.NoError(t, err)
	for _, entry := range checkoutRequiredEntries {
		assert.Contains(t, string(content), entry)
	}

	// verify committed (not untracked)
	output, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(output)),
		"gitignore should be committed, not untracked")
}

// TestEnsureGitignoreBeforeCommit_IgnoresAndUntracksRej is the regression for
// .rej patch-reject artifacts polluting ledger history. The class: any junk a
// broad `git add -A` can sweep in must be ignored repo-wide and untracked once
// detected. Failure prevented: blue-green GC `git apply --reject` artifacts
// committed into the ledger forever.
func TestEnsureGitignoreBeforeCommit_IgnoresAndUntracksRej(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	runGit(t, dir, "init", "--initial-branch=main")
	runGit(t, dir, "config", "user.name", "test")
	runGit(t, dir, "config", "user.email", "test@test.com")
	runGit(t, dir, "config", "commit.gpgsign", "false")

	// commit a .rej deep in a session dir, mirroring the real pollution path
	relRej := filepath.Join("sessions", "2026-01-01T00-00-x", "meta.json.rej")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(relRej)), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, relRej), []byte("<<<<<<< reject"), 0644))
	runGit(t, dir, "add", relRej)
	runGit(t, dir, "commit", "-m", "oops: committed a .rej")

	tracked, err := RejFilesTracked(dir)
	require.NoError(t, err)
	require.True(t, tracked, "fixture should leave a tracked .rej")

	EnsureGitignoreBeforeCommit(dir)

	// untracked from the index (local file may remain; doctor deletes it)
	tracked, err = RejFilesTracked(dir)
	require.NoError(t, err)
	assert.False(t, tracked, "EnsureGitignoreBeforeCommit must untrack .rej")

	// *.rej now ignored repo-wide, so future adds skip it
	out, err := exec.Command("git", "-C", dir, "check-ignore", relRej).CombinedOutput()
	require.NoError(t, err, "check-ignore should match: %s", out)
	assert.Equal(t, relRej, strings.TrimSpace(string(out)))

	// commit the untrack (clears the staged deletion), then drop a FRESH .rej
	// and prove a broad `git add -A` won't sweep it back into the index.
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-m", "untrack .rej")
	require.NoError(t, os.WriteFile(filepath.Join(dir, relRej), []byte("new reject"), 0644))
	fresh := filepath.Join("sessions", "2026-02-02T00-00-y", "session.md.rej")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(fresh)), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, fresh), []byte("another"), 0644))

	runGit(t, dir, "add", "-A")
	staged, err := exec.Command("git", "-C", dir, "diff", "--cached", "--name-only").Output()
	require.NoError(t, err)
	assert.NotContains(t, string(staged), ".rej", "a broad add must not stage ignored .rej")
	tracked, err = RejFilesTracked(dir)
	require.NoError(t, err)
	assert.False(t, tracked, "no .rej should be tracked after the sweep")
}

// TestEnsureRootGitignoreEntry_Idempotent verifies the root-.gitignore writer
// appends once and is a no-op on repeat — so repeated daemon/doctor passes
// don't grow the file.
func TestEnsureRootGitignoreEntry_Idempotent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, ensureRootGitignoreEntry(dir, "*.rej"))
	require.NoError(t, ensureRootGitignoreEntry(dir, "*.rej"))
	content, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(content), "*.rej"), "entry must be written exactly once")
}

// TestEnsureGitignoreBeforeCommit_StagesRootGitignore is the regression for the
// class: the guard WRITES a root .gitignore (the repo-wide *.rej ignore) that a
// caller staging NARROWLY — an explicit pathspec, not `git add -A` — never
// commits, so the file lingers untracked and the post-commit worktree is dirty.
// A dirty worktree here trips the pointer-commit clean-worktree (autostash-race)
// invariant that guards ledger sync. The guard must therefore stage what it
// writes, symmetric with its `git rm --cached *.rej` untrack, so the caller's
// commit tracks it regardless of how narrowly that caller stages.
//
// Adversarial design: this commits with a NARROW pathspec (an unrelated file),
// deliberately NOT `git add -A`. A `-A` commit would sweep up the untracked
// .gitignore and pass even with the fix reverted — that is exactly the theater
// this test avoids. Neutering the fix (dropping the guard's `git add .gitignore`)
// must turn this red at both the staged-index and clean-worktree assertions.
func TestEnsureGitignoreBeforeCommit_StagesRootGitignore(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	runGit(t, dir, "init", "--initial-branch=main")
	runGit(t, dir, "config", "user.name", "test")
	runGit(t, dir, "config", "user.email", "test@test.com")
	// commit directly here (not via gitutil.RunGit), so neutralize any global
	// signing config that would hang a non-interactive commit in this test.
	runGit(t, dir, "config", "commit.gpgsign", "false")

	// the caller's own artifact — staged with an explicit pathspec, mirroring
	// commitAndPushLedger (meta.json + specific files), NOT a broad `git add -A`.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "payload.txt"), []byte("x"), 0644))

	EnsureGitignoreBeforeCommit(dir)

	// 1. the guard must have STAGED the root .gitignore it wrote — present in the
	//    index, not merely sitting untracked on disk.
	staged, err := exec.Command("git", "-C", dir, "diff", "--cached", "--name-only").Output()
	require.NoError(t, err)
	assert.Contains(t, strings.Split(strings.TrimSpace(string(staged)), "\n"), ".gitignore",
		"guard must stage the root .gitignore it writes")

	// 2. the caller stages ONLY its own file, then commits the index. This is the
	//    narrow-staging path the bug lives on.
	runGit(t, dir, "add", "--sparse", "payload.txt")
	runGit(t, dir, "commit", "--no-verify", "-m", "narrow commit")

	// 3. worktree must be clean — no `?? .gitignore` left behind.
	out, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(out)),
		"worktree must be clean after a narrow-pathspec commit; an untracked root .gitignore here trips the pointer-commit clean-worktree invariant, got: %s", out)

	// 4. and the root .gitignore is genuinely tracked now (belt to the status check).
	ls, err := exec.Command("git", "-C", dir, "ls-files", ".gitignore").Output()
	require.NoError(t, err)
	assert.NotEmpty(t, strings.TrimSpace(string(ls)), "root .gitignore must be tracked after the commit")
}

// Failure prevented: a publish carrying out an ignore file that changes what a
// team chose, or that holds text someone typed locally.
func TestOnlyAddsCheckoutRules(t *testing.T) {
	t.Parallel()
	const older = "# Ignore all daemon-written files; re-include committed files\n*\n!.gitignore\n!sync.manifest\n"
	for _, tc := range []struct {
		name, before, after string
		want                bool
	}{
		{"first file", "", older + "!add-ons.lock.json\n", true},
		{"first file from an older ox", "", older, true},
		{"missing rule added", older, older + "!add-ons.lock.json\n", true},
		{"nothing added", older, older, false},
		{"file deleted", older, "", false},
		{"team excludes the lock", older + "/add-ons.lock.json\n", older + "/add-ons.lock.json\n!add-ons.lock.json\n", false},
		{"repeated rule beats a team exclusion", "*\n!sync.manifest\nsync.manifest\n", "*\n!sync.manifest\nsync.manifest\n!sync.manifest\n", false},
		{"deny-all after a re-include", "!sync.manifest\n", "!sync.manifest\n*\n", false},
		{"local comment", older, older + "# my note\n!add-ons.lock.json\n", false},
		{"leading space is another pattern", older, older + " !add-ons.lock.json\n", false},
		{"unknown rule", older, older + "!secrets.env\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, OnlyAddsCheckoutRules(tc.before, tc.after))
		})
	}
}

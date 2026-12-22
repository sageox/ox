//go:build !short

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/config"
	"github.com/stretchr/testify/require"
)

// TestDoctorFreshInstall_NoWarnings verifies that after a fresh `ox init` in a new repo,
// `ox doctor` reports no warnings or failures.
//
// Rationale: Users should never start in a "dirty" or "bad" state. A fresh install
// should be clean and ready to use without any remediation steps.
//
// This is a critical invariant for user experience - if init creates a broken state,
// users lose trust in the tool immediately.
// sandboxDoctorEnv isolates a doctor test from the developer's real machine.
//
// These tests assert "a fresh install produces no warnings", but they ran with
// HOME and the XDG dirs still pointing at the real user, so doctor's Knowledge
// Bubbles and team-context checks inspected the developer's actual state. One
// genuinely stale bubble on the machine turned this invariant test red for a
// reason that had nothing to do with a fresh install — the worst outcome for a
// test whose whole job is telling you that a fresh install is clean.
//
// Setting the XDG vars is what actually isolates it: internal/paths memoizes
// os.UserHomeDir() process-wide via sync.Once, so in a shared test binary
// t.Setenv("HOME", ...) alone does not redirect paths.*Dir() — but the XDG dirs
// are consulted before the cached home.
func sandboxDoctorEnv(t *testing.T) {
	t.Helper()
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", t.TempDir())
	for _, v := range []string{
		"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",
		"XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	} {
		t.Setenv(v, t.TempDir())
	}
}

func TestDoctorFreshInstall_NoWarnings(t *testing.T) {
	sandboxDoctorEnv(t)

	// create a fresh git repo
	tmpDir := testGitRepo(t)

	originalWd, _ := os.Getwd()
	defer os.Chdir(originalWd)
	os.Chdir(tmpDir)

	// simulate ox init by creating the minimal required structure
	// (we can't call initCmd directly due to auth requirements, so we create the structure)
	createFreshSageoxStructure(t, tmpDir)
	// Failure prevented: the fresh-init fixture omits the Git hooks installed by init.
	require.NoError(t, InstallGitHooks(tmpDir))
	require.True(t, HasGitHooks(tmpDir))

	// run doctor checks with default options (no fix)
	opts := doctorOptions{
		fix:      false,
		verbose:  true, // see all checks for debugging
		forceYes: true, // non-interactive
	}
	categories, err := runDoctorChecks(context.Background(), opts)
	require.NoError(t, err)

	// collect all warnings, failures, and fixable issues
	var warnings []string
	var failures []string
	var fixableIssues []string

	for _, cat := range categories {
		for _, check := range cat.checks {
			collectIssues(check, cat.name, &warnings, &failures)
			collectFixableIssues(check, cat.name, &fixableIssues)
		}
	}

	// authentication is expected to fail in test environment (no token)
	// filter out auth-related issues since this test is about project structure
	warnings = filterTestEnvironmentIssues(warnings)
	failures = filterTestEnvironmentIssues(failures)
	fixableIssues = filterTestEnvironmentIssues(fixableIssues)

	// assert no warnings
	if len(warnings) > 0 {
		t.Errorf("fresh install should have no warnings, got %d:\n%v", len(warnings), warnings)
	}

	// assert no failures (except auth which is expected)
	if len(failures) > 0 {
		t.Errorf("fresh install should have no failures, got %d:\n%v", len(failures), failures)
	}

	// assert no fixable issues - a fresh install should be clean with nothing to fix
	if len(fixableIssues) > 0 {
		t.Errorf("fresh install should have no fixable issues (no [--fix] or [auto-fix] needed), got %d:\n%v",
			len(fixableIssues), fixableIssues)
	}
}

// TestDoctorFreshInstall_EmptyRepo_NoWarnings verifies that in an empty repo
// (no ox init yet), doctor reports appropriate status without confusing warnings.
func TestDoctorFreshInstall_EmptyRepo_NoWarnings(t *testing.T) {
	sandboxDoctorEnv(t)

	// create a fresh git repo with no .sageox
	tmpDir := testGitRepo(t)

	originalWd, _ := os.Getwd()
	defer os.Chdir(originalWd)
	os.Chdir(tmpDir)

	// run doctor checks with default options
	opts := doctorOptions{
		fix:      false,
		verbose:  true,
		forceYes: true,
	}
	categories, err := runDoctorChecks(context.Background(), opts)
	require.NoError(t, err)

	// in an empty repo, we expect .sageox check to be skipped (not a warning)
	// the user simply hasn't run init yet
	var unexpectedWarnings []string

	for _, cat := range categories {
		for _, check := range cat.checks {
			// skip expected issues in an empty repo test environment
			if isExpectedEmptyRepoIssue(cat.name, check) {
				continue
			}
			if check.warning && !check.skipped {
				unexpectedWarnings = append(unexpectedWarnings, cat.name+": "+check.name+": "+check.message)
			}
		}
	}

	if len(unexpectedWarnings) > 0 {
		t.Errorf("empty repo should not have unexpected warnings, got:\n%v", unexpectedWarnings)
	}
}

// isExpectedEmptyRepoIssue returns true if the check result is expected in an
// empty repo test environment (no .sageox, no auth, no daemon, no API)
func isExpectedEmptyRepoIssue(category string, check checkResult) bool {
	// Authentication is expected to fail in test environment
	if category == "Authentication" {
		return true
	}
	// Updates check fires whenever upstream releases a new version after
	// this binary's pinned ldflags version — not a state the test controls.
	if category == "Updates" {
		return true
	}
	// Session trailer coverage is a soft signal that fires whenever recent
	// commits lack a SageOx-Session trailer. A fresh test repo's commits are
	// made without ox running, so coverage is always 0%. Working as designed.
	if check.name == "session trailer coverage" {
		return true
	}
	// .sageox missing should be skipped, not a warning
	if check.name == ".sageox" && check.skipped {
		return true
	}
	// Integration: Agent file not found is expected in empty repo
	if category == "Integration" && strings.Contains(check.message, "none found") {
		return true
	}
	// Git remotes - test repos have no remotes
	if strings.Contains(check.name, "Git remotes") {
		return true
	}
	// The go-test binary lives in a throwaway build dir, so it is genuinely
	// off-PATH with no adapter siblings beside it. Both checks are reporting
	// the truth about the test binary, not about a user's install. The sibling
	// test exempts "ox in PATH" the same way in filterTestEnvironmentIssues.
	if check.name == "ox in PATH" || check.name == "Adapter binaries" {
		return true
	}
	// Discovery not run is optional/expected
	if strings.Contains(check.name, "discovery") {
		return true
	}
	// API unavailable in test environment
	if strings.Contains(check.message, "API unavailable") || strings.Contains(check.message, "unreachable") {
		return true
	}
	// Daemon not running in tests
	if strings.Contains(check.name, "heartbeat") {
		return true
	}
	// Team not registered in tests
	if strings.Contains(check.message, "not registered") {
		return true
	}
	// Ledger for sessions not provisioned/cloned in test environment
	if strings.Contains(check.name, "ledger") &&
		(strings.Contains(check.message, "not provisioned") || strings.Contains(check.message, "not found")) {
		return true
	}
	// Agent environment detection (test runs inside an agent)
	if strings.Contains(check.name, "AGENT_ENV") {
		return true
	}
	// Credential helper not configured in CI
	if strings.Contains(check.message, "credential helper") {
		return true
	}
	// Agent worker binary not installed in test environment
	if strings.Contains(check.message, "agent CLI") || strings.Contains(check.name, "agent worker") {
		return true
	}
	// ox binary not in PATH in CI/test environments
	if strings.Contains(check.name, "ox in PATH") && strings.Contains(check.message, "not found") {
		return true
	}
	return false
}

// createFreshSageoxStructure creates the minimal .sageox structure that ox init would create
func createFreshSageoxStructure(t *testing.T, gitRoot string) {
	t.Helper()

	sageoxDir := filepath.Join(gitRoot, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755), "failed to create .sageox")

	// use the same config creation as ensureSageoxConfig() - uses config.GetDefaultProjectConfig()
	result := ensureSageoxConfig(gitRoot)
	require.True(t, result == configCreated || result == configPreserved, "failed to create config.json")

	// create repo marker (ox init creates .repo_<uuid>)
	repoID := "repo_01test000000000000000000"
	markerPath := filepath.Join(sageoxDir, ".repo_"+repoID[5:]) // strip "repo_" prefix
	require.NoError(t, os.WriteFile(markerPath, []byte("{}"), 0644), "failed to create repo marker")

	// add repo_id to project config (needed for ledger path resolution)
	cfg, err := config.LoadProjectConfig(gitRoot)
	require.NoError(t, err)
	cfg.RepoID = repoID
	require.NoError(t, config.SaveProjectConfig(gitRoot, cfg))

	// README.md
	readmeContent := GetSageoxReadmeContent(cfg)
	require.NoError(t, os.WriteFile(
		filepath.Join(sageoxDir, "README.md"),
		[]byte(readmeContent),
		0644,
	), "failed to create README.md")

	// .gitignore for .sageox directory - match what init creates
	gitignorePath := filepath.Join(sageoxDir, ".gitignore")
	require.NoError(t, os.WriteFile(gitignorePath, []byte(sageoxGitignoreContent), 0644),
		"failed to create .sageox/.gitignore")

	// AGENTS.md in repo root with canonical SageOx format (both header and footer markers)
	agentsContent := OxPrimeCheckBlock + "\n# AI Agent Instructions\n\n" + OxPrimeLine + "\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(gitRoot, "AGENTS.md"),
		[]byte(agentsContent),
		0644,
	), "failed to create AGENTS.md")

	// install project-level Claude Code hooks (ox init does this)
	require.NoError(t, InstallProjectClaudeHooks(gitRoot), "failed to install project Claude hooks")

	// .gitignore in repo root (ensure sageox files are properly handled)
	rootGitignore := `# SageOx
.sageox/*.local.*
.sageox/discovered.jsonl
`
	require.NoError(t, os.WriteFile(
		filepath.Join(gitRoot, ".gitignore"),
		[]byte(rootGitignore),
		0644,
	), "failed to create root .gitignore")

	// commit the initial structure so git status is clean
	cmd := exec.Command("git", "add", "-A")
	cmd.Dir = gitRoot
	require.NoError(t, cmd.Run(), "failed to git add")

	cmd = exec.Command("git", "commit", "-m", "Initial SageOx setup")
	cmd.Dir = gitRoot
	require.NoError(t, cmd.Run(), "failed to git commit")
}

// collectIssues recursively collects warnings and failures from check results.
// Info-priority checks (priority="info") are excluded — they are informational, not actionable.
func collectIssues(check checkResult, category string, warnings, failures *[]string) {
	prefix := category + ": " + check.name + ": "

	if check.warning && check.priority != "info" {
		*warnings = append(*warnings, prefix+check.message)
	}
	if !check.passed && !check.skipped && !check.warning {
		*failures = append(*failures, prefix+check.message)
	}

	// recurse into children
	for _, child := range check.children {
		collectIssues(child, category, warnings, failures)
	}
}

// collectFixableIssues recursively collects checks that have fixes available
// (i.e., would show [--fix] or [auto-fix] badges in output)
func collectFixableIssues(check checkResult, category string, fixable *[]string) {
	prefix := category + ": " + check.name + ": "

	// a fixable issue is one that:
	// 1. is not passed (has a problem)
	// 2. is not skipped (is applicable)
	// 3. has a fix level that's not check-only
	if !check.passed && !check.skipped && check.fixLevel != "" && check.fixLevel != FixLevelCheckOnly {
		*fixable = append(*fixable, prefix+check.message+" ["+string(check.fixLevel)+"]")
	}

	// recurse into children
	for _, child := range check.children {
		collectFixableIssues(child, category, fixable)
	}
}

// TestDoctorFreshCheckout_NoSideEffectDirectories verifies that running doctor
// on a freshly checked-out repo (with .sageox/ committed) does not create
// the sibling _sageox directory as a side-effect. This was the root cause of
// bug #35: checkStorageHealth created an empty ledger directory, which then
// caused checkGitRepoPaths to fail with "empty directory".
func TestDoctorFreshCheckout_NoSideEffectDirectories(t *testing.T) {
	isolateFreshInstallDoctorState(t)

	// create a fresh git repo simulating a checkout that already has .sageox/
	tmpDir := testGitRepo(t)

	originalWd, _ := os.Getwd()
	defer os.Chdir(originalWd)
	os.Chdir(tmpDir)

	// simulate a checkout that already has .sageox/ committed (like cloning ox)
	createFreshSageoxStructure(t, tmpDir)

	// record the parent directory contents before doctor
	parentDir := filepath.Dir(tmpDir)
	beforeEntries, err := os.ReadDir(parentDir)
	require.NoError(t, err)
	beforeNames := make(map[string]bool)
	for _, e := range beforeEntries {
		beforeNames[e.Name()] = true
	}

	// run doctor checks (no --fix)
	opts := doctorOptions{
		fix:      false,
		verbose:  false,
		forceYes: true,
	}
	_, err = runDoctorChecks(context.Background(), opts)
	require.NoError(t, err)

	// verify no new directories were created in the parent
	afterEntries, err := os.ReadDir(parentDir)
	require.NoError(t, err)

	var newDirs []string
	for _, e := range afterEntries {
		if !beforeNames[e.Name()] && e.IsDir() {
			newDirs = append(newDirs, e.Name())
		}
	}

	repoName := filepath.Base(tmpDir)
	siblingName := repoName + "_sageox"
	for _, dir := range newDirs {
		if dir == siblingName || strings.HasSuffix(dir, "_sageox") {
			t.Errorf("ox doctor created sibling directory %q as side-effect; "+
				"health checks must not create filesystem state", dir)
		}
	}
}

// isolateFreshInstallDoctorState makes the fresh-install checks observe the
// empty user-level state their names promise. Doctor reads config, Knowledge
// Bubbles, caches, and daemon state through the canonical XDG roots; leaving
// any of them inherited lets a developer's unrelated state affect the result.
func isolateFreshInstallDoctorState(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "runtime"))
}

// filterTestEnvironmentIssues removes issues that are expected in a test environment
// without real credentials, API access, or daemon running
func filterTestEnvironmentIssues(issues []string) []string {
	var filtered []string
	for _, issue := range issues {
		// skip auth-related issues
		if strings.Contains(issue, "Authentication") ||
			strings.Contains(issue, "not logged in") ||
			strings.Contains(issue, "Logged in") {
			continue
		}
		// skip API connectivity issues (test environment has no API)
		if strings.Contains(issue, "API unavailable") ||
			strings.Contains(issue, "unreachable") ||
			strings.Contains(issue, "not registered") {
			continue
		}
		// skip daemon-related issues (no daemon in test)
		if strings.Contains(issue, "heartbeat") ||
			strings.Contains(issue, "no heartbeat") {
			continue
		}
		// skip git remote issues (test repos have no remotes)
		if strings.Contains(issue, "no remotes configured") ||
			strings.Contains(issue, "Git remotes") {
			continue
		}
		// skip repo paths when no ledger/team contexts configured or syncing
		if strings.Contains(issue, "git repo paths") &&
			(strings.Contains(issue, "no repos configured") ||
				strings.Contains(issue, "repos syncing")) {
			continue
		}
		// skip ox in PATH - not expected in test environment
		if strings.Contains(issue, "ox in PATH") {
			continue
		}
		// same reason: the go-test binary lives in a throwaway build dir with
		// no ox-adapter-* siblings beside it. The check is telling the truth
		// about the test binary, not about a user's install.
		if strings.Contains(issue, "Adapter binaries") {
			continue
		}
		// same cause, seen only on a machine with agy installed: no
		// ox-adapter-antigravity beside the go-test binary.
		if strings.Contains(issue, "Antigravity adapter not found") {
			continue
		}
		// skip discovery - optional and not run in tests
		if strings.Contains(issue, "discovery") &&
			strings.Contains(issue, "not run") {
			continue
		}
		// skip ledger for sessions - not provisioned in test environment
		if strings.Contains(issue, "ledger for sessions") &&
			strings.Contains(issue, "not provisioned") {
			continue
		}
		// skip agent environment detection (test runs inside an agent)
		if strings.Contains(issue, "AGENT_ENV") {
			continue
		}
		// NOTE: "uncommitted change" filter was intentionally removed —
		// it was hiding a real bug where init didn't properly re-stage files.
		// skip credential helper warning — CI runners typically have no helper configured
		if strings.Contains(issue, "credential helper") {
			continue
		}
		// skip agent worker binary — not installed in test environment
		if strings.Contains(issue, "agent worker") || strings.Contains(issue, "agent CLI") {
			continue
		}
		// skip update-available warnings — the test binary's version is
		// pinned by ldflags but upstream releases keep advancing, so this
		// warning fires whenever a new release ships. Matches the exemption
		// already present in doctor_e2e_test.go.
		if strings.HasPrefix(issue, "Updates:") {
			continue
		}
		// skip session trailer coverage — a soft signal that fires whenever
		// recent commits lack a SageOx-Session trailer. A fresh test repo's
		// commits are made without ox running, so coverage is always 0%.
		// Working as designed; not a state init controls.
		if strings.Contains(issue, "session trailer coverage") {
			continue
		}
		filtered = append(filtered, issue)
	}
	return filtered
}

//go:build !short

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/errkind"
)

// secondMachine returns a fresh clone of the repo the harness initialized on
// "machine A": the committed files arrive, and nothing under .git/ or any
// gitignored file does — exactly what a coworker gets from `git clone`.
func secondMachine(t *testing.T, env *oxE2E) string {
	t.Helper()
	runGit(t, env.Root, "-c", "user.email=e2e@example.com", "-c", "user.name=E2E", "commit", "-qm", "SageOx init")
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	clone := filepath.Join(parent, "machine-b")
	out, err := exec.Command("git", "clone", "-q", env.Root, clone).CombinedOutput()
	require.NoErrorf(t, err, "git clone: %s", out)
	t.Chdir(clone)
	return clone
}

// asSecondMachine sets the flags a coworker has on a second Mac: none. (The
// harness restores them when the test ends.)
func asSecondMachine() {
	initForce, initTeamFlag, initAgentsFlag = false, "", ""
}

// initOnMachineA runs the first-run init the way a coworker would on their
// first Mac, and returns the clone a second Mac gets from it.
//
// withSkills adds what init writes when an AI coworker adapter is installed —
// the harness has none — so the committed lockfile selects Claude Code's skills:
// ox's own are gitignored, and only the lockfile and the on-ramp skill travel.
func initOnMachineA(t *testing.T, env *oxE2E, withSkills bool) string {
	t.Helper()
	withInitFlags(t, env.TeamID)
	initAgentsFlag = "claude-code"
	require.NoError(t, runInit(), "harness setup: first-machine ox init must succeed")
	require.Len(t, env.InitRequests(), 1)
	if withSkills {
		_, err := reconcileSelectedSkills(env.Root, detectedOrClaudeTargets(env.Root))
		require.NoError(t, err, "harness setup: skills reconcile")
		runGit(t, env.Root, "add", "-f", "--", ".sageox/skills.lock.json", ".claude/skills/sageox")
	}
	return secondMachine(t, env)
}

// TestRunInit_SecondMachineJoinsInitializedRepo drives `ox init` on a fresh
// clone of an already-initialized repo — the second Mac.
//
// Failure prevented: the second machine's coworker follows the installer's
// next steps, runs `ox login` then `ox init`, and is told to `git pull` a repo
// they already pulled; the git hook that stamps their commits never arrives
// (hooks live in .git/ and do not travel), and the gitignored skills their AI
// coworker needs never exist on this machine.
func TestRunInit_SecondMachineJoinsInitializedRepo(t *testing.T) {
	env := newOxE2E(t)
	clone := initOnMachineA(t, env, true)

	// What a clone really gives you: no hook, no gitignored skills.
	require.NotEmpty(t, missingGitHooks(clone), "a clone must start without ox's git hooks")
	skill := filepath.Join(clone, ".claude", "skills", "ox-cli-prime", "SKILL.md")
	require.NoFileExists(t, skill, "a clone must start without ox's gitignored skills")

	// the second machine: not forced, no --team, as the installer tells them
	asSecondMachine()
	require.NoError(t, runInit())

	assert.Empty(t, missingGitHooks(clone), "join must install the git hooks a pull cannot bring")
	assert.FileExists(t, skill, "join must materialize the skills the committed lockfile selects")
	assert.Len(t, env.InitRequests(), 1, "join must not register the repo again or rebind its team")
	assert.Empty(t, stagedPaths(t, clone), "join must not stage anything: the repo is already committed")
	status, err := exec.Command("git", "-C", clone, "status", "--porcelain").CombinedOutput()
	require.NoError(t, err)
	assert.Empty(t, string(status), "join must leave the working tree clean, so there is nothing to commit")
}

// TestRunInit_SecondMachineJoinIsRepeatable proves a second `ox init` on the
// same machine changes nothing: join is the answer to "what does this machine
// need", not a one-way door.
func TestRunInit_SecondMachineJoinIsRepeatable(t *testing.T) {
	env := newOxE2E(t)
	clone := initOnMachineA(t, env, true)
	asSecondMachine()
	require.NoError(t, runInit())
	hook := filepath.Join(clone, ".git", "hooks", "prepare-commit-msg")
	before, err := os.ReadFile(hook)
	require.NoError(t, err)

	require.NoError(t, runInit())

	after, err := os.ReadFile(hook)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "a repeat join must not rewrite or duplicate the hook")
	assert.Empty(t, missingGitHooks(clone))
	assert.Len(t, env.InitRequests(), 1)
}

// TestRunInit_SecondMachineNotLoggedInSaysLogin pins what the second machine
// reads before they have logged in.
//
// Failure prevented: the join path sends a coworker who already pulled to
// `git pull` again, or installs hooks for a machine that cannot yet reach the
// team, instead of naming the one missing step: `ox login`.
func TestRunInit_SecondMachineNotLoggedInSaysLogin(t *testing.T) {
	env := newOxE2E(t)
	clone := initOnMachineA(t, env, false)
	require.NoError(t, auth.RemoveTokenForEndpoint(env.Server.URL))
	asSecondMachine()
	initQuiet = false

	var err error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdoutForPlanCLI(t, func() { err = runInit() })
	})

	assertFailureKind(t, err, errkind.NotLoggedIn, "ox init requires authentication")
	assert.ErrorIs(t, err, cli.ErrSilent)
	assert.Contains(t, stdout+stderr, "already set up with SageOx")
	assert.Contains(t, stdout+stderr, "ox login")
	assert.NotContains(t, stdout+stderr, "git pull", "the repo is already pulled: do not send them back")
	assert.NotEmpty(t, missingGitHooks(clone), "nothing is installed before the login gate")
}

// TestRunInit_SecondMachineSaysWhatItDid pins the join summary a coworker reads.
func TestRunInit_SecondMachineSaysWhatItDid(t *testing.T) {
	env := newOxE2E(t)
	initOnMachineA(t, env, false)
	asSecondMachine()
	initQuiet = false

	var err error
	stdout := captureStdoutForPlanCLI(t, func() { err = runInit() })

	require.NoError(t, err)
	assert.Contains(t, stdout, "already set up with SageOx")
	assert.Contains(t, stdout, "Installed git commit hooks")
	assert.Contains(t, stdout, "ox doctor")
	assert.NotContains(t, stdout, "Commit and push", "a joined repo has nothing to commit")
	assert.NotContains(t, stdout, "Could not restore", "a repo with no selected assets is not a failure")
}

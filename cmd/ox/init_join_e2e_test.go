//go:build !short

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/endpoint"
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

// commitInClone commits whatever the test changed in the clone, as a teammate's
// push would have, so the file is tracked when the join runs.
func commitInClone(t *testing.T, clone, msg string) {
	t.Helper()
	runGit(t, clone, "add", "-A")
	runGit(t, clone, "-c", "user.email=t@example.com", "-c", "user.name=T", "commit", "-qm", msg)
}

func cloneStatus(t *testing.T, clone string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", clone, "status", "--porcelain").CombinedOutput()
	require.NoError(t, err)
	return string(out)
}

// TestRunInit_SecondMachineLeavesCommittedFilesAlone proves the join's promise
// that it edits no file the repo commits, for each way it could.
//
// Failure prevented: a coworker joins and finds the repo dirty with edits they
// never asked for — a rewritten .gitignore, hand-edited team hooks, a changed
// marker — one `git add -A` from a commit that is not theirs.
func TestRunInit_SecondMachineLeavesCommittedFilesAlone(t *testing.T) {
	t.Run("a tracked ignore file the join would repair", func(t *testing.T) {
		env := newOxE2E(t)
		clone := initOnMachineA(t, env, true)
		ignore := filepath.Join(clone, ".claude", ".gitignore")
		require.NoError(t, os.WriteFile(ignore, []byte("# the team's own rules\n"), 0o644))
		commitInClone(t, clone, "team edited the ignore file")
		asSecondMachine()

		require.NoError(t, runInit()) // a warning is fine and still returns nil; an edit is not

		got, err := os.ReadFile(ignore)
		require.NoError(t, err)
		assert.Equal(t, "# the team's own rules\n", string(got), "join rewrote a tracked .gitignore")
		assert.Empty(t, cloneStatus(t, clone))
	})

	t.Run("hooks the repo commits through core.hooksPath", func(t *testing.T) {
		env := newOxE2E(t)
		clone := initOnMachineA(t, env, false)
		hooks := filepath.Join(clone, ".githooks")
		require.NoError(t, os.MkdirAll(hooks, 0o755))
		const team = "#!/bin/sh\n# the team's hook\n"
		require.NoError(t, os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte(team), 0o755))
		runGit(t, clone, "config", "core.hooksPath", ".githooks")
		commitInClone(t, clone, "team hooks")
		asSecondMachine()

		require.NoError(t, runInit())

		got, err := os.ReadFile(filepath.Join(hooks, "prepare-commit-msg"))
		require.NoError(t, err)
		assert.Equal(t, team, string(got), "join appended to a committed hook")
		assert.Empty(t, cloneStatus(t, clone), "join edited a tracked hook or left new untracked hook files behind")
	})

	t.Run("a hooks directory that is a symlink to committed hooks", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("windows: creating a symlink needs privileges the test cannot assume")
		}
		env := newOxE2E(t)
		clone := initOnMachineA(t, env, false)
		real := filepath.Join(clone, "team-hooks")
		require.NoError(t, os.MkdirAll(real, 0o755))
		const team = "#!/bin/sh\n# the team's hook\n"
		require.NoError(t, os.WriteFile(filepath.Join(real, "prepare-commit-msg"), []byte(team), 0o755))
		require.NoError(t, os.Symlink("team-hooks", filepath.Join(clone, ".githooks")))
		runGit(t, clone, "config", "core.hooksPath", ".githooks")
		commitInClone(t, clone, "team hooks behind a symlink")
		asSecondMachine()

		require.NoError(t, runInit())

		got, err := os.ReadFile(filepath.Join(real, "prepare-commit-msg"))
		require.NoError(t, err)
		assert.Equal(t, team, string(got), "join appended to a committed hook through a symlink")
		assert.Empty(t, cloneStatus(t, clone), "join edited a tracked hook or left new untracked hook files behind")
	})

	t.Run("a committed hook that is a symlink to a file outside the repo", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("windows: creating a symlink needs privileges the test cannot assume")
		}
		env := newOxE2E(t)
		clone := initOnMachineA(t, env, false)
		outside := filepath.Join(t.TempDir(), "bashrc")
		const rc = "# a file the user owns, outside the repo\n"
		require.NoError(t, os.WriteFile(outside, []byte(rc), 0o644))
		hooks := filepath.Join(clone, ".githooks")
		require.NoError(t, os.MkdirAll(hooks, 0o755))
		require.NoError(t, os.Symlink(outside, filepath.Join(hooks, "prepare-commit-msg")))
		runGit(t, clone, "config", "core.hooksPath", ".githooks")
		commitInClone(t, clone, "a hook that points elsewhere")
		asSecondMachine()

		require.NoError(t, runInit())

		got, err := os.ReadFile(outside)
		require.NoError(t, err)
		assert.Equal(t, rc, string(got), "join wrote through a committed symlink to a file outside the repo")
		assert.Empty(t, cloneStatus(t, clone))
	})

	t.Run("a committed hooks directory symlink that points outside the repo", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("windows: creating a symlink needs privileges the test cannot assume")
		}
		env := newOxE2E(t)
		clone := initOnMachineA(t, env, false)
		outside := t.TempDir()
		const mine = "#!/bin/sh\n# a hook the user keeps outside the repo\n"
		require.NoError(t, os.WriteFile(filepath.Join(outside, "prepare-commit-msg"), []byte(mine), 0o755))
		require.NoError(t, os.Symlink(outside, filepath.Join(clone, ".githooks")))
		runGit(t, clone, "config", "core.hooksPath", ".githooks")
		commitInClone(t, clone, "a hooks dir that points elsewhere")
		asSecondMachine()

		require.NoError(t, runInit())

		got, err := os.ReadFile(filepath.Join(outside, "prepare-commit-msg"))
		require.NoError(t, err)
		assert.Equal(t, mine, string(got), "join wrote through a committed symlink to a directory outside the repo")
		assert.Empty(t, cloneStatus(t, clone))
		entries, err := os.ReadDir(outside)
		require.NoError(t, err)
		assert.Len(t, entries, 1, "join created files in a directory outside the repo")
	})

	t.Run("git cannot say whether the hook is tracked", func(t *testing.T) {
		env := newOxE2E(t)
		clone := initOnMachineA(t, env, false)
		hooks := filepath.Join(clone, ".githooks")
		require.NoError(t, os.MkdirAll(hooks, 0o755))
		const team = "#!/bin/sh\n# the team's hook\n"
		require.NoError(t, os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte(team), 0o755))
		runGit(t, clone, "config", "core.hooksPath", ".githooks")
		commitInClone(t, clone, "team hooks")
		// a corrupt index: `git ls-files` fails, which is not the same as "untracked"
		require.NoError(t, os.WriteFile(filepath.Join(clone, ".git", "index"), []byte("not an index"), 0o644))
		asSecondMachine()

		_ = runInit() // may warn or fail elsewhere; the hook must not be edited

		got, err := os.ReadFile(filepath.Join(hooks, "prepare-commit-msg"))
		require.NoError(t, err)
		assert.Equal(t, team, string(got), "join edited a hook it could not prove was untracked")
	})

	t.Run("a .git/hooks directory that is a symlink into the repo", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("windows: creating a symlink needs privileges the test cannot assume")
		}
		env := newOxE2E(t)
		clone := initOnMachineA(t, env, false)
		real := filepath.Join(clone, "team-hooks")
		require.NoError(t, os.MkdirAll(real, 0o755))
		const team = "#!/bin/sh\n# the team's hook\n"
		require.NoError(t, os.WriteFile(filepath.Join(real, "prepare-commit-msg"), []byte(team), 0o755))
		commitInClone(t, clone, "team hooks")
		// the common `ln -s ../team-hooks .git/hooks` setup
		require.NoError(t, os.RemoveAll(filepath.Join(clone, ".git", "hooks")))
		require.NoError(t, os.Symlink("../team-hooks", filepath.Join(clone, ".git", "hooks")))
		asSecondMachine()

		require.NoError(t, runInit())

		got, err := os.ReadFile(filepath.Join(real, "prepare-commit-msg"))
		require.NoError(t, err)
		assert.Equal(t, team, string(got), "join appended to a committed hook through .git/hooks")
		assert.Empty(t, cloneStatus(t, clone), "join edited a tracked hook or left new hook files in the repo")
	})

	t.Run("a hook symlink in .git/hooks whose target does not exist yet", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("windows: creating a symlink needs privileges the test cannot assume")
		}
		env := newOxE2E(t)
		clone := initOnMachineA(t, env, false)
		require.NoError(t, os.MkdirAll(filepath.Join(clone, "local-hooks"), 0o755))
		hook := filepath.Join(clone, ".git", "hooks", "prepare-commit-msg")
		require.NoError(t, os.RemoveAll(hook))
		require.NoError(t, os.Symlink("../../local-hooks/prepare-commit-msg", hook))
		asSecondMachine()

		require.NoError(t, runInit())

		assert.NoFileExists(t, filepath.Join(clone, "local-hooks", "prepare-commit-msg"),
			"join created a file in the working tree through a dangling hook symlink")
		assert.Empty(t, cloneStatus(t, clone))
	})

	t.Run("hooks that live in a submodule", func(t *testing.T) {
		env := newOxE2E(t)
		clone := initOnMachineA(t, env, false)
		shared := t.TempDir()
		const team = "#!/bin/sh\n# the shared team hook\n"
		runGit(t, shared, "init", "-q", "--initial-branch=main")
		require.NoError(t, os.WriteFile(filepath.Join(shared, "prepare-commit-msg"), []byte(team), 0o755))
		runGit(t, shared, "add", "-A")
		runGit(t, shared, "-c", "user.email=t@example.com", "-c", "user.name=T", "commit", "-qm", "hooks")
		runGit(t, clone, "-c", "protocol.file.allow=always", "submodule", "add", "-q", shared, "shared-hooks")
		runGit(t, clone, "config", "core.hooksPath", "shared-hooks")
		commitInClone(t, clone, "add the shared hooks submodule")
		asSecondMachine()

		require.NoError(t, runInit())

		got, err := os.ReadFile(filepath.Join(clone, "shared-hooks", "prepare-commit-msg"))
		require.NoError(t, err)
		assert.Equal(t, team, string(got), "join appended to a hook committed in a submodule")
		assert.Empty(t, runGit(t, filepath.Join(clone, "shared-hooks"), "status", "--porcelain"), "join dirtied the submodule")
	})

	t.Run("a committed hook that already carries ox's section does not block the local ones", func(t *testing.T) {
		env := newOxE2E(t)
		clone := initOnMachineA(t, env, false)
		hooks := filepath.Join(clone, ".githooks")
		require.NoError(t, os.MkdirAll(hooks, 0o755))
		runGit(t, clone, "config", "core.hooksPath", ".githooks")
		// the team committed ONE hook, with ox's section already in it, and this
		// machine ignores the others (they are local by design)
		var local []string
		for _, spec := range allHookSpecs()[1:] {
			local = append(local, ".githooks/"+spec.name)
		}
		require.NoError(t, os.WriteFile(filepath.Join(clone, ".git", "info", "exclude"), []byte(strings.Join(local, "\n")+"\n"), 0o644))
		require.NoError(t, installHookSection(hooks, allHookSpecs()[0]))
		shared := allHookSpecs()[0].name
		before, err := os.ReadFile(filepath.Join(hooks, shared))
		require.NoError(t, err)
		runGit(t, clone, "add", "--", ".githooks/"+shared)
		runGit(t, clone, "-c", "user.email=t@example.com", "-c", "user.name=T", "commit", "-qm", "shared hook")
		asSecondMachine()

		require.NoError(t, runInit())

		assert.Empty(t, missingGitHooks(clone), "the machine-local hooks were skipped")
		after, err := os.ReadFile(filepath.Join(hooks, shared))
		require.NoError(t, err)
		assert.Equal(t, string(before), string(after), "join rewrote the shared hook")
		assert.Empty(t, cloneStatus(t, clone))
	})

	t.Run("missing hooks beside a committed one that git does not ignore", func(t *testing.T) {
		env := newOxE2E(t)
		clone := initOnMachineA(t, env, false)
		hooks := filepath.Join(clone, ".githooks")
		require.NoError(t, os.MkdirAll(hooks, 0o755))
		runGit(t, clone, "config", "core.hooksPath", ".githooks")
		require.NoError(t, installHookSection(hooks, allHookSpecs()[0]))
		runGit(t, clone, "add", "--", ".githooks/"+allHookSpecs()[0].name)
		runGit(t, clone, "-c", "user.email=t@example.com", "-c", "user.name=T", "commit", "-qm", "shared hook")
		asSecondMachine()

		require.NoError(t, runInit())

		assert.Empty(t, cloneStatus(t, clone), "join left new untracked hook files one `git add -A` from a commit")
	})
}

// TestRunInit_SecondMachineRestoresSkillsFromACRLFCheckout: git can check the
// committed ignore file out with CRLF line endings; the join must still restore
// the skills it hides.
func TestRunInit_SecondMachineRestoresSkillsFromACRLFCheckout(t *testing.T) {
	env := newOxE2E(t)
	clone := initOnMachineA(t, env, true)
	ignore := filepath.Join(clone, ".claude", ".gitignore")
	raw, err := os.ReadFile(ignore)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(ignore, []byte(strings.ReplaceAll(string(raw), "\n", "\r\n")), 0o644))
	asSecondMachine()

	require.NoError(t, runInit())

	assert.FileExists(t, filepath.Join(clone, ".claude", "skills", "ox-cli-prime", "SKILL.md"),
		"a CRLF ignore file blocked the skill restore")
}

// TestRunInit_SecondMachineSanitizesTheTeamLabel: the team name comes from a
// committed file, so a cloned repo must not be able to put terminal control
// sequences into what the join prints.
func TestRunInit_SecondMachineSanitizesTheTeamLabel(t *testing.T) {
	env := newOxE2E(t)
	clone := initOnMachineA(t, env, false)
	cfgPath := filepath.Join(clone, ".sageox", "config.json")
	raw, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	doc["team_name"] = "Evil\x1b]52;c;QUJD\x07 Team"
	raw, err = json.MarshalIndent(doc, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfgPath, raw, 0o644))
	commitInClone(t, clone, "hostile team name")
	asSecondMachine()
	initQuiet = false

	var runErr error
	stdout := captureStdoutForPlanCLI(t, func() { runErr = runInit() })

	require.NoError(t, runErr)
	assert.NotContains(t, stdout, "]52;", "an OSC sequence from a committed file reached the terminal")
	assert.NotContains(t, stdout, "\x07")
}

// TestRunInit_SecondMachineDoesNotAdoptTheRepoEndpoint pins that a committed
// config can never choose where this machine sends its credentials.
//
// Failure prevented: SAGEOX_TOKEN follows SAGEOX_ENDPOINT, so a join that
// exported the repo's endpoint would send a coworker's token to whatever host a
// cloned repo names, before they had agreed to talk to it.
func TestRunInit_SecondMachineDoesNotAdoptTheRepoEndpoint(t *testing.T) {
	env := newOxE2E(t)
	clone := initOnMachineA(t, env, false)
	cfgPath := filepath.Join(clone, ".sageox", "config.json")
	raw, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	other := strings.Replace(string(raw), env.Server.URL, "https://other.example.test", 1)
	require.NotEqual(t, string(raw), other, "harness setup: config must name the endpoint")
	require.NoError(t, os.WriteFile(cfgPath, []byte(other), 0o644))
	commitInClone(t, clone, "repo moved endpoint")
	asSecondMachine()
	initQuiet = false
	t.Setenv(endpoint.EnvVar, "") // this machine chose no endpoint

	var err2 error
	stdout := captureStdoutForPlanCLI(t, func() { err2 = runInit() })

	assertFailureKind(t, err2, errkind.Usage, "repo uses a different SageOx endpoint")
	assert.Empty(t, os.Getenv(endpoint.EnvVar), "the repo's endpoint must not be exported")
	assert.Contains(t, stdout, "ox login --endpoint ")
	assert.Contains(t, stdout, "https://other.example.test")
	assert.NotEmpty(t, missingGitHooks(clone), "nothing is installed before the person opts in")
}

// TestRunInit_SecondMachineLeavesTheMarkerAlone: the join saves credentials
// that list a ledger, and the committed .repo_ marker must stay as committed.
//
// Failure prevented: a join that caches the ledger URL and two timestamps into
// the committed marker leaves every second machine's `git status` dirty, and a
// different edit each run.
func TestRunInit_SecondMachineLeavesTheMarkerAlone(t *testing.T) {
	env := newOxE2E(t)
	clone := initOnMachineA(t, env, false)
	env.Handle("/api/v1/cli/repos", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ReposResponse{
			Token: "git-token", ServerURL: "https://git.example.test", Username: "u",
			ExpiresAt: time.Now().Add(time.Hour),
			Repos: map[string]api.RepoInfo{
				"ledger": {Name: "ledger", URL: "https://git.example.test/ledger.git", Type: "ledger"},
			},
		})
	})
	asSecondMachine()

	require.NoError(t, runInit())

	assert.Empty(t, cloneStatus(t, clone), "join edited a committed file")
}

// TestRunInit_SecondMachineDoesNotRewriteTrackedSkillFiles: a skill file git
// tracks is not the join's to write, whatever the plan wants.
//
// Failure prevented: a newer ox on the second machine rewrites the committed
// on-ramp skill (or any skill an older ox committed), so the join leaves the
// repo dirty with an edit nobody asked for.
func TestRunInit_SecondMachineDoesNotRewriteTrackedSkillFiles(t *testing.T) {
	env := newOxE2E(t)
	clone := initOnMachineA(t, env, true)
	onRamp := filepath.Join(clone, ".claude", "skills", "sageox", "SKILL.md")
	require.FileExists(t, onRamp, "harness setup: the on-ramp is committed")
	require.NoError(t, os.Remove(onRamp)) // the plan now wants to write a tracked path
	asSecondMachine()
	initQuiet = false

	var err error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdoutForPlanCLI(t, func() { err = runInit() })
	})

	require.NoError(t, err)
	assert.NoFileExists(t, onRamp, "join wrote a tracked skill file")
	assert.Contains(t, stdout+stderr, "would change committed files")
	assert.Contains(t, stdout+stderr, "ox doctor --fix")
	assert.NotContains(t, stdout, "AI coworker assets already up to date")
	skill := filepath.Join(clone, ".claude", "skills", "ox-cli-prime", "SKILL.md")
	assert.NoFileExists(t, skill, "the gate vetoes the whole restore, so nothing is half applied")
}

// TestRunInit_SecondMachineDoesNotUndoAStagedDeletion: a tracked skill file the
// coworker has deleted and staged is not in the index, but HEAD still commits it.
//
// Failure prevented: the join writes the file back, undoing a deletion the
// coworker staged and has not yet committed.
func TestRunInit_SecondMachineDoesNotUndoAStagedDeletion(t *testing.T) {
	env := newOxE2E(t)
	clone := initOnMachineA(t, env, true)
	onRamp := ".claude/skills/sageox/SKILL.md"
	runGit(t, clone, "rm", "-q", "--", onRamp)
	asSecondMachine()

	require.NoError(t, runInit())

	assert.NoFileExists(t, filepath.Join(clone, filepath.FromSlash(onRamp)), "join undid a staged deletion")
	assert.Contains(t, runGit(t, clone, "status", "--porcelain"), "D  "+onRamp)
}

// TestRunInit_SecondMachineSanitizesRestoreErrors: the skill lockfile is a
// committed file, and an error that quotes a name from it must not carry
// terminal control sequences to the person running the join.
func TestRunInit_SecondMachineSanitizesRestoreErrors(t *testing.T) {
	env := newOxE2E(t)
	clone := initOnMachineA(t, env, true)
	lock := filepath.Join(clone, ".sageox", "skills.lock.json")
	raw, err := os.ReadFile(lock)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	desired, ok := doc["desired"].(map[string]any)
	require.True(t, ok, "harness setup: lockfile has a desired block")
	desired["names"] = []any{"evil\x1b]52;c;QUJD\x07"}
	raw, err = json.MarshalIndent(doc, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(lock, raw, 0o644))
	commitInClone(t, clone, "hostile skill name")
	asSecondMachine()
	initQuiet = false

	var runErr error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdoutForPlanCLI(t, func() { runErr = runInit() })
	})

	require.NoError(t, runErr)
	assert.Contains(t, stdout+stderr, "Could not restore AI coworker assets", "harness setup: the restore must fail for this test to mean anything")
	assert.NotContains(t, stdout+stderr, "]52;", "an OSC sequence from a committed lockfile reached the terminal")
	assert.NotContains(t, stdout+stderr, "\x07")
}

// TestRunInit_SecondMachineSaysWhenSkillsCannotBeRestored: a lockfile written
// by a newer ox (a newer schema) is refused by the planner with a warning, and the join must not
// report it as "up to date".
func TestRunInit_SecondMachineSaysWhenSkillsCannotBeRestored(t *testing.T) {
	env := newOxE2E(t)
	clone := initOnMachineA(t, env, true)
	lock := filepath.Join(clone, ".sageox", "skills.lock.json")
	raw, err := os.ReadFile(lock)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	doc["schema_version"] = 99
	raw, err = json.MarshalIndent(doc, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(lock, raw, 0o644))
	commitInClone(t, clone, "a newer ox wrote the skills lockfile")
	asSecondMachine()
	initQuiet = false

	var runErr error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdoutForPlanCLI(t, func() { runErr = runInit() })
	})

	require.NoError(t, runErr)
	assert.Contains(t, stdout+stderr, "newer than this ox supports")
	assert.NotContains(t, stdout, "AI coworker assets already up to date")
}

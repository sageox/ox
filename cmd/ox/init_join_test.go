package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/skillmanager"
)

// commitSageoxConfig writes .sageox/config.json into repo and, when tracked,
// commits it, so a test can stand in for either side of a second-machine pull.
func commitSageoxConfig(t *testing.T, repo, body string, tracked bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".sageox", "config.json"), []byte(body), 0o644))
	if !tracked {
		return
	}
	runGit(t, repo, "add", ".sageox/config.json")
	runGit(t, repo, "-c", "user.email=t@example.com", "-c", "user.name=T", "commit", "-q", "-m", "initialize SageOx")
}

// TestJoinableInitializedRepo pins which repositories `ox init` joins instead of
// initializing. The join path must claim only a repo another machine already
// initialized and pushed: claiming a half-finished local init, or a repo with
// no repo_id, would skip the registration that those repos still need.
//
// Failure prevented: `ox init` joins a repo it should register (nothing is
// registered, the repo looks set up and is not), or registers a repo it should
// join (a second machine rebinds the repo to another team).
func TestJoinableInitializedRepo(t *testing.T) {
	const configBody = `{"repo_id":"repo_abc","team_id":"team_abc"}` + "\n"
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, repo string)
		want  bool
	}{
		{
			name:  "config committed with a repo id: another machine initialized it",
			setup: func(t *testing.T, repo string) { commitSageoxConfig(t, repo, configBody, true) },
			want:  true,
		},
		{
			// init staged the config, then stopped before registering: the index
			// has it, no commit does
			name: "config staged but not committed: init stopped before registering",
			setup: func(t *testing.T, repo string) {
				runGit(t, repo, "-c", "user.email=t@example.com", "-c", "user.name=T", "commit", "-q", "--allow-empty", "-m", "seed")
				commitSageoxConfig(t, repo, configBody, false)
				runGit(t, repo, "add", ".sageox/config.json")
			},
			want: false,
		},
		{
			name:  "config on disk but never committed: a local init that did not finish",
			setup: func(t *testing.T, repo string) { commitSageoxConfig(t, repo, configBody, false) },
			want:  false,
		},
		{
			name:  "config committed without a team id: registration never finished",
			setup: func(t *testing.T, repo string) { commitSageoxConfig(t, repo, `{"repo_id":"repo_abc"}`+"\n", true) },
			want:  false,
		},
		{
			// the file is committed, so any teammate can write it: an ID that
			// can walk a path must never reach the marker write
			name: "config committed with a repo id that is a path",
			setup: func(t *testing.T, repo string) {
				commitSageoxConfig(t, repo, `{"repo_id":"repo_/../../../.claude/settings.json","team_id":"team_abc"}`+"\n", true)
			},
			want: false,
		},
		{
			name:  "config committed without a repo id: nothing to join",
			setup: func(t *testing.T, repo string) { commitSageoxConfig(t, repo, "{}\n", true) },
			want:  false,
		},
		{
			name:  "no .sageox at all: a new repo",
			setup: func(t *testing.T, repo string) {},
			want:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := createTestGitRepo(t)
			tc.setup(t, repo)
			assert.Equal(t, tc.want, joinableInitializedRepo(repo))
		})
	}
}

// TestDescribeSkillConflictsIn_CommittedFileIsNotCalledForeign pins the doctor
// wording for a skill file git already tracks.
//
// Failure prevented: a coworker pulls a repo whose skill files a teammate's ox
// committed, and `ox doctor` calls those files "not managed by ox" — as if a
// stranger had written them — with no command that says what to do.
func TestDescribeSkillConflictsIn_CommittedFileIsNotCalledForeign(t *testing.T) {
	repo := createTestGitRepo(t)
	committed := ".claude/skills/widget/SKILL.md"
	local := ".claude/skills/mine/SKILL.md"
	for _, rel := range []string{committed, local} {
		abs := filepath.Join(repo, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte("---\nname: x\n---\n"), 0o644))
	}
	runGit(t, repo, "add", committed)
	runGit(t, repo, "-c", "user.email=t@example.com", "-c", "user.name=T", "commit", "-q", "-m", "skills")

	conflicts := []skillmanager.Conflict{
		{TargetKey: "claude", Path: committed, Reason: skillmanager.ReasonUnrecordedSkill},
		{TargetKey: "claude", Path: local, Reason: skillmanager.ReasonUnrecordedSkill},
	}
	got := describeSkillConflictsIn(repo, conflicts)

	parts := strings.Split(got, "; ")
	require.Len(t, parts, 2, got)
	assert.Contains(t, parts[0], committed)
	assert.Contains(t, parts[0], "committed to this repo", "a tracked file must say it was committed")
	assert.Contains(t, parts[1], local)
	assert.NotContains(t, parts[1], "committed to this repo", "an untracked file was not committed")
	assert.NotContains(t, got, "not managed by ox", "the file is ox's or a teammate's, not a stranger's")

	hint := skillConflictHint(conflicts)
	assert.Contains(t, hint, "ox doctor --fix", "one repair command")
	assert.NotContains(t, hint, "delete", "an untracked or edited file exists in no other copy: never advise deleting it")
	assert.Contains(t, hint, "move")
}

// TestSkillConflictHint_OtherReasonsKeepTheirOwnMessage keeps the new hint from
// swallowing conflicts it does not describe.
func TestSkillConflictHint_OtherReasonsKeepTheirOwnMessage(t *testing.T) {
	conflicts := []skillmanager.Conflict{{TargetKey: "claude", Path: ".claude/skills/a/SKILL.md", Reason: "a checked-in skill owns this name"}}
	assert.Equal(t, describeSkillConflicts(conflicts), describeSkillConflictsIn(createTestGitRepo(t), conflicts))
	assert.Empty(t, skillConflictHint(conflicts), "a conflict ox does not describe gets no invented repair")
}

// TestCheckGitCommitHooks_MissingHookSaysWhyAndHowToRepair pins the doctor text
// for the one gap every second machine has.
//
// Failure prevented: `ox doctor` reports "prepare-commit-msg hook not installed"
// and the coworker cannot tell a broken install from the normal state of a fresh
// clone, where git hooks never travel with `git pull`.
func TestCheckGitCommitHooks_MissingHookSaysWhyAndHowToRepair(t *testing.T) {
	repo := createTestGitRepo(t)
	commitSageoxConfig(t, repo, `{"repo_id":"repo_abc"}`+"\n", false)
	t.Chdir(repo)

	result := checkGitCommitHooks(false)
	require.False(t, result.passed)
	assert.Contains(t, result.detail, "ox doctor --fix")
	assert.Contains(t, result.detail, "git pull", "name the cause: hooks do not travel with a pull")
}

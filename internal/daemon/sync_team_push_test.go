package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/secretguard"
	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The push decision is the whole safety property of the daemon's Team Context
// push leg: `git push` moves the branch, so one foreign commit underneath a
// publish must stop it.
func TestShouldPushTeamPublishes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		subjects    string
		wantOK      bool
		wantBlocker string
	}{
		{name: "nothing unpushed", subjects: "", wantOK: false},
		{name: "output without records is not a push", subjects: "add team skill: deploy\n", wantOK: false},
		{name: "one publish", subjects: "add team skill: deploy\x00\n", wantOK: true},
		{name: "several publishes", subjects: "add team skill: a, b\x00\nadd team skill: c\x00\n", wantOK: true},
		{name: "a coworker's own commit underneath", subjects: "add team skill: deploy\x00\nfix the onboarding doc\x00\n",
			wantBlocker: "fix the onboarding doc"},
		{name: "ox's gitignore commit goes along", subjects: gitserver.CheckoutGitignoreCommitSubject + "\x00\nadd team skill: deploy\x00\n", wantOK: true},
		{name: "ox's gitignore commit alone is no reason to push", subjects: gitserver.CheckoutGitignoreCommitSubject + "\x00\n"},
		{name: "prefix must be the subject start", subjects: "revert add team skill: deploy\x00\n", wantBlocker: "revert add team skill: deploy"},
		// An empty-message commit is a record with an empty subject, not a
		// separator: it blocks the push like any other foreign commit.
		{name: "empty-message commit blocks", subjects: "add team skill: a\x00\n\x00\nadd team skill: b\x00\n",
			wantBlocker: "(a commit with an empty message)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			blocker, ok := ShouldPushTeamPublishes(tt.subjects)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantBlocker, blocker)
		})
	}
}

func TestTeamPublishRetriesWithoutCollapsingCommitScopes(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: large Git backlog")
	}
	clone := filepath.Join(t.TempDir(), "team")
	require.NoError(t, os.MkdirAll(clone, 0o755))
	setupGitRepo(t, clone)
	bare := bareRepoPath(clone)
	gitCmd(t, bare, "config", "gc.auto", "0")
	for i := range 101 {
		name := "skill-" + strconv.Itoa(i)
		commitLocal(t, clone, "agents/skills/"+name+"/SKILL.md", "add team skill: "+name)
	}
	pushFromSeparateClone(t, bare, "remote-doc.md", "coworker's doc")
	upstream := gitCmd(t, bare, "rev-parse", "HEAD")

	require.NoError(t, gitutil.PushWithRetry(t.Context(), clone, gitutil.PushOpts{
		ValidatePush:          ValidateTeamPublishPush,
		PreserveCommitHistory: true,
	}))
	require.Equal(t, "101", gitCmd(t, bare, "rev-list", "--count", upstream+"..HEAD"))
}

// commitLocal writes one file and commits it in the clone with subject.
func commitLocal(t *testing.T, clone, rel, subject string) {
	t.Helper()
	path := filepath.Join(clone, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("content of "+rel+"\n"), 0o644))
	gitCmd(t, clone, "add", rel)
	gitCmd(t, clone, "commit", "-m", subject)
}

// Failure prevented: a team whose remote never got .sageox/.gitignore. ox commits
// the file in each checkout, and that commit then blocked every publish from it.
// Updating an older file must not block either; replacing the team's rules must (ox#1286).
func TestPullTeamContext_GitignoreCommitDoesNotBlockAPublish(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	for _, tc := range []struct {
		name       string
		teamFile   string
		localFile  string
		symlink    bool
		alsoEdits  string
		wantPushed bool
	}{
		{name: "the team lacks the file", localFile: "*\n", wantPushed: true},
		{name: "the team's file predates a rule", teamFile: "*\n!.gitignore\n", localFile: "*\n!.gitignore\n!add-ons.lock.json\n", wantPushed: true},
		{name: "the team's own rule is dropped", teamFile: "*\n!ours.md\n", localFile: "*\n!.gitignore\n"},
		{name: "the commit makes it a symlink", symlink: true},
		{name: "the commit carries another file", localFile: "*\n", alsoEdits: "notes.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clone := filepath.Join(t.TempDir(), "team")
			require.NoError(t, os.MkdirAll(clone, 0o755))
			setupGitRepo(t, clone)
			ignore := gitserver.CheckoutGitignorePath
			require.NoError(t, os.MkdirAll(filepath.Join(clone, ".sageox"), 0o755))
			if tc.teamFile != "" {
				require.NoError(t, os.WriteFile(filepath.Join(clone, ignore), []byte(tc.teamFile), 0o644))
				gitCmd(t, clone, "add", "-f", ignore)
				gitCmd(t, clone, "commit", "-m", "team file")
				gitCmd(t, clone, "push")
			}
			if tc.symlink {
				// The target text alone would pass as an ox rule.
				require.NoError(t, os.Symlink("*\n", filepath.Join(clone, ignore)))
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(clone, ignore), []byte(tc.localFile), 0o644))
			}
			if tc.alsoEdits != "" {
				require.NoError(t, os.WriteFile(filepath.Join(clone, tc.alsoEdits), []byte("mine\n"), 0o644))
				gitCmd(t, clone, "add", tc.alsoEdits)
			}
			gitCmd(t, clone, "add", "-f", ignore)
			gitCmd(t, clone, "commit", "-m", gitserver.CheckoutGitignoreCommitSubject)
			commitLocal(t, clone, "agents/skills/deploy/SKILL.md", "add team skill: deploy")

			_, err := newPullTestScheduler(t, clone).pullTeamContext(context.Background(), clone)
			require.NoError(t, err)

			pushed := gitCmd(t, clone, "rev-parse", "HEAD") == gitCmd(t, bareRepoPath(clone), "rev-parse", "HEAD")
			assert.Equal(t, tc.wantPushed, pushed)
		})
	}
}

// Failure prevented: a coworker lands the same publish first, a retry's rebase
// drops ours, and ox's gitignore commit goes out with no publish to carry it.
func TestTeamPublishRetry_GitignoreCommitAloneStaysLocal(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	clone := filepath.Join(t.TempDir(), "team")
	require.NoError(t, os.MkdirAll(filepath.Join(clone, ".sageox"), 0o755))
	setupGitRepo(t, clone)
	require.NoError(t, os.WriteFile(filepath.Join(clone, gitserver.CheckoutGitignorePath), []byte("*\n"), 0o644))
	gitCmd(t, clone, "add", "-f", gitserver.CheckoutGitignorePath)
	gitCmd(t, clone, "commit", "-m", gitserver.CheckoutGitignoreCommitSubject)

	const skill = "agents/skills/deploy/SKILL.md"
	commitLocal(t, clone, skill, "add team skill: deploy")
	bare := bareRepoPath(clone)
	coworker := filepath.Join(t.TempDir(), "coworker")
	gitCmd(t, clone, "clone", bare, coworker)
	gitCmd(t, coworker, "config", "user.name", "coworker")
	gitCmd(t, coworker, "config", "user.email", "coworker@test.com")
	commitLocal(t, coworker, skill, "add team skill: deploy")
	gitCmd(t, coworker, "push", "origin", "HEAD")
	remoteTip := gitCmd(t, bare, "rev-parse", "HEAD")

	validations := 0
	require.NoError(t, gitutil.PushWithRetry(t.Context(), clone, gitutil.PushOpts{
		ValidatePush: func(ctx context.Context, repoPath string) (bool, error) {
			validations++
			return ValidateTeamPublishPush(ctx, repoPath)
		},
		PreserveCommitHistory: true,
	}))
	assert.Equal(t, 2, validations, "the first push must be rejected and retried")
	assert.Equal(t, remoteTip, gitCmd(t, bare, "rev-parse", "HEAD"))
	assert.Equal(t, gitserver.CheckoutGitignoreCommitSubject, gitCmd(t, clone, "log", "--format=%s", "@{upstream}..HEAD"))
}

// A Team Context one commit ahead with a skill publish must reach the remote on
// the daemon's next team pull — including when the remote did not move.
// Failure prevented (ox#1477): `ox skills publish` committed locally and printed
// "distribution is automatic", but the daemon only ever pulled team contexts, so
// the commit sat `[ahead 1]` and no coworker ever received the skill.
func TestPullTeamContext_PushesALocalPublishCommit(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	for _, tc := range []struct {
		name        string
		remoteMoved bool
		endpoint    string
	}{
		{name: "remote unchanged"},
		{name: "remote moved underneath", remoteMoved: true},
		// With an endpoint the push refreshes credentials first; a remote that
		// is not on that endpoint's server must be pushed as-is, never rewritten.
		{name: "endpoint configured", endpoint: "https://api.test.sageox.ai"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clone := filepath.Join(t.TempDir(), "team")
			require.NoError(t, os.MkdirAll(clone, 0o755))
			setupGitRepo(t, clone)
			bare := bareRepoPath(clone)
			commitLocal(t, clone, "agents/skills/deploy/SKILL.md", "add team skill: deploy")
			if tc.remoteMoved {
				pushFromSeparateClone(t, bare, "remote-doc.md", "teammate's doc")
			}

			s := newPullTestScheduler(t, clone)
			if tc.endpoint != "" {
				s.workspaceRegistry.mu.Lock()
				s.workspaceRegistry.endpoint = tc.endpoint
				s.workspaceRegistry.mu.Unlock()
			}
			_, err := s.pullTeamContext(context.Background(), clone)
			require.NoError(t, err)

			assert.Equal(t, "add team skill: deploy", gitCmd(t, bare, "log", "-1", "--format=%s", "main"),
				"the publish commit must be on the remote after one team sync")
			assert.Empty(t, gitCmd(t, clone, "log", "--format=%s", "@{upstream}..HEAD"),
				"the clone must no longer be ahead")
			assert.Equal(t, bare, gitCmd(t, clone, "remote", "get-url", "origin"),
				"the credential refresh rewrote a remote that is not on the endpoint's server")
		})
	}
}

// A commit ox did not make keeps the whole branch local, publish included.
func TestPullTeamContext_LeavesAForeignUnpushedCommitAlone(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	clone := filepath.Join(t.TempDir(), "team")
	require.NoError(t, os.MkdirAll(clone, 0o755))
	setupGitRepo(t, clone)
	bare := bareRepoPath(clone)
	before := gitCmd(t, bare, "rev-parse", "main")
	commitLocal(t, clone, "docs/draft.md", "my private draft")
	commitLocal(t, clone, "agents/skills/deploy/SKILL.md", "add team skill: deploy")

	s := newPullTestScheduler(t, clone)
	_, err := s.pullTeamContext(context.Background(), clone)
	require.NoError(t, err)

	assert.Equal(t, before, gitCmd(t, bare, "rev-parse", "main"), "the daemon published a commit that was not ox's")
}

// A normal Team Context sync must drain supported commits stranded by a
// failed CLI push, including when skill, add-on and observation writes mix.
func TestPullTeamContext_PushesMixedTeamWrites(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	clone := filepath.Join(t.TempDir(), "team")
	require.NoError(t, os.MkdirAll(clone, 0o755))
	setupGitRepo(t, clone)
	bare := bareRepoPath(clone)
	commitLocal(t, clone, "agents/skills/deploy/SKILL.md", "add team skill: deploy")
	commitLocal(t, clone, ".sageox/add-ons.lock.json", "add-ons: install post-cutoff 1.0.0")
	commitLocal(t, clone, "memory/.observations/2026-11-17/observation.jsonl", "observation: agreed on the release checklist")

	s := newPullTestScheduler(t, clone)
	_, err := s.pullTeamContext(context.Background(), clone)
	require.NoError(t, err)

	require.Equal(t, gitCmd(t, clone, "rev-parse", "HEAD"), gitCmd(t, bare, "rev-parse", "main"))
}

// The CLI no longer writes observations, but CLIs released before that still do,
// and their commits sit unpushed on laptops until the daemon drains them. The
// daemon must keep treating the exact commits those CLIs made as its own, in both
// subjects they used, and push them with the rest of a Team Context's local work.
//
// Failure prevented: dropping the observation push scope made every such commit
// a foreign commit, and one foreign commit blocks every Team Context publish for
// that coworker, so skills, add-ons and notes all stopped reaching the team.
func TestPullTeamContext_StillPushesObservationCommitsFromOlderCLIs(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	// the bytes an older `ox memory put` and `ox agent session stop` wrote: a
	// schema header line, then one fact line
	const oldFile = `{"_meta":{"schema_version":"2","source_type":"observation","recorded_at":"2026-11-20T10:00:00Z"}}` + "\n" +
		`{"headline":"Session ended: 12m, 41 entries","source_type":"observation","timestamp":"2026-11-20T10:00:00Z"}` + "\n"

	for _, tt := range []struct {
		name    string
		subject string
	}{
		{name: "constant subject newer CLIs wrote", subject: TeamObservationCommitPrefix + "record team memory"},
		{name: "per-note subject older CLIs wrote", subject: TeamObservationCommitPrefix + "Session ended: 12m, 41 entries"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clone := filepath.Join(t.TempDir(), "team")
			require.NoError(t, os.MkdirAll(clone, 0o755))
			setupGitRepo(t, clone)
			bare := bareRepoPath(clone)

			rel := TeamObservationDir + "/2026-11-20/0193f4a2-7c00-7000-8000-000000000001.jsonl"
			require.NoError(t, os.MkdirAll(filepath.Join(clone, filepath.Dir(rel)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(clone, rel), []byte(oldFile), 0o644))
			gitCmd(t, clone, "add", "--sparse", "--", TeamObservationDir)
			gitCmd(t, clone, "commit", "-m", tt.subject)
			require.NotEqual(t, gitCmd(t, clone, "rev-parse", "HEAD"), gitCmd(t, bare, "rev-parse", "main"), "setup: the observation commit must start unpushed")

			s := newPullTestScheduler(t, clone)
			_, err := s.pullTeamContext(context.Background(), clone)
			require.NoError(t, err)

			require.Equal(t, gitCmd(t, clone, "rev-parse", "HEAD"), gitCmd(t, bare, "rev-parse", "main"),
				"an observation commit from an older CLI must still reach the remote")
		})
	}
}

// rejectPushes installs a pre-receive hook on the bare remote that refuses every
// push with message, as a server-side rejection reads to git.
func rejectPushes(t *testing.T, bare, message string) {
	t.Helper()
	hook := filepath.Join(bare, "hooks", "pre-receive")
	require.NoError(t, os.MkdirAll(filepath.Dir(hook), 0o755))
	require.NoError(t, fakecli.WriteFile(hook, []byte("#!/bin/sh\necho \""+message+"\" >&2\nexit 1\n"), 0o755))
}

// A publish push the remote refuses is a WARN naming the clone, and the commit
// stays local for the next sync's retry — never dropped, never reported pushed.
func TestPushTeamPublishCommits_ARejectedPushKeepsTheCommitAndWarns(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	clone := filepath.Join(t.TempDir(), "team")
	require.NoError(t, os.MkdirAll(clone, 0o755))
	setupGitRepo(t, clone)
	bare := bareRepoPath(clone)
	before := gitCmd(t, bare, "rev-parse", "main")
	commitLocal(t, clone, "agents/skills/deploy/SKILL.md", "add team skill: deploy")
	// "Permission denied" is a permanent rejection, so the push fails on its
	// first attempt instead of spending the retry backoff.
	rejectPushes(t, bare, "Permission denied (test remote)")

	s := newPullTestScheduler(t, clone)
	h := &recordingHandler{}
	s.logger = slog.New(h)
	s.pushTeamPublishCommits(context.Background(), clone)

	assert.Equal(t, before, gitCmd(t, bare, "rev-parse", "main"))
	assert.Equal(t, "add team skill: deploy", gitCmd(t, clone, "log", "--format=%s", "@{upstream}..HEAD"),
		"the publish commit must survive a rejected push for the next sync to retry")
	warned := h.byMessage("team publish push failed (will retry next sync)")
	require.Len(t, warned, 1)
	assert.Equal(t, slog.LevelWarn, warned[0].Level)
	attrs := attrsOf(warned[0])
	assert.Equal(t, clone, attrs["path"])
	assert.Contains(t, attrs["error"], "Permission denied")
}

// A Team Context whose pushes are suspended (an LFS rejection no repair could
// fix) is skipped before git runs: re-pushing it only repeats the rejection.
func TestPushTeamPublishCommits_SkipsAWedgedTeamContext(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	clone := filepath.Join(t.TempDir(), "team")
	require.NoError(t, os.MkdirAll(clone, 0o755))
	setupGitRepo(t, clone)
	bare := bareRepoPath(clone)
	before := gitCmd(t, bare, "rev-parse", "main")
	commitLocal(t, clone, "agents/skills/deploy/SKILL.md", "add team skill: deploy")

	// Trip the process-wide breaker the way a ledger push does. It is keyed by
	// this test's own temp path, so no other test sees it.
	rejectPushes(t, bare, "LFS objects are missing")
	err := gitutil.PushWithRetry(context.Background(), clone, gitutil.PushOpts{
		MaxRetries:        1,
		OpTimeout:         20 * time.Second,
		Logger:            slog.New(slog.DiscardHandler),
		SuspendWhenWedged: true,
		ReconcileLFS:      func(string) (bool, error) { return false, nil },
	})
	require.ErrorIs(t, err, gitutil.ErrPushWedged)
	_, wedged := gitutil.PushWedgedUntil(clone)
	require.True(t, wedged)
	// The remote would accept the push now; only the breaker stands in the way.
	require.NoError(t, os.Remove(filepath.Join(bare, "hooks", "pre-receive")))

	s := newPullTestScheduler(t, clone)
	h := &recordingHandler{}
	s.logger = slog.New(h)
	s.pushTeamPublishCommits(context.Background(), clone)

	assert.Equal(t, before, gitCmd(t, bare, "rev-parse", "main"), "a wedged Team Context was pushed")
	skipped := h.byMessage("skipping team publish push: push wedged")
	require.Len(t, skipped, 1)
	assert.Equal(t, clone, attrsOf(skipped[0])["path"])
	assert.Empty(t, h.byMessage("team publish push failed (will retry next sync)"))
}

// The real git output for an empty-message commit ahead of a publish must block
// the push: the record format is what keeps that commit visible.
// Failure prevented: a newline-separated %s rendered the empty-message commit as
// a blank line, which the check skipped, so the daemon would push it out.
func TestShouldPushTeamPublishes_RealEmptyMessageCommitBlocks(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	bare := t.TempDir()
	gitCmd(t, bare, "init", "--bare", "-q")
	clone := t.TempDir()
	gitCmd(t, clone, "clone", "-q", bare, ".")
	commitLocal(t, clone, "README.md", "init")
	gitCmd(t, clone, "push", "-q", "-u", "origin", "HEAD")

	require.NoError(t, os.WriteFile(filepath.Join(clone, "draft.md"), []byte("draft\n"), 0o644))
	gitCmd(t, clone, "add", "draft.md")
	gitCmd(t, clone, "commit", "-q", "--allow-empty-message", "-m", "")
	commitLocal(t, clone, "agents/skills/deploy/SKILL.md", TeamPublishCommitPrefix+"deploy")

	out, err := gitutil.RunGit(context.Background(), clone, TeamPublishLogArgs...)
	require.NoError(t, err)
	blocker, ok := ShouldPushTeamPublishes(out)
	require.False(t, ok, "an empty-message commit rode along with a publish push")
	require.Equal(t, "(a commit with an empty message)", blocker)
}

// A commit that lands after the caller's publish-only check, but before the
// push, must still stop the push: the check is repeated under the repository
// lock PushWithRetry holds through the push.
// Failure prevented: a coworker's commit made in that window rode a publish out.
func TestValidateTeamPublishPush_RefusesACommitThatLandsAfterTheCheck(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	ctx := context.Background()
	bare := t.TempDir()
	gitCmd(t, bare, "init", "--bare", "-q")
	clone := t.TempDir()
	gitCmd(t, clone, "clone", "-q", bare, ".")
	commitLocal(t, clone, "README.md", "init")
	gitCmd(t, clone, "push", "-q", "-u", "origin", "HEAD")
	commitLocal(t, clone, "agents/skills/deploy/SKILL.md", TeamPublishCommitPrefix+"deploy")

	already, err := ValidateTeamPublishPush(ctx, clone)
	require.NoError(t, err)
	require.False(t, already, "a lone publish commit is ox's to push")

	commitLocal(t, clone, "docs/draft.md", "my private draft")
	before := strings.TrimSpace(gitCmd(t, bare, "rev-parse", "HEAD"))
	err = gitutil.PushWithRetry(ctx, clone, gitutil.PushOpts{ValidatePush: ValidateTeamPublishPush, MaxRetries: 1})
	require.ErrorIs(t, err, ErrForeignCommitAhead)
	require.Equal(t, before, strings.TrimSpace(gitCmd(t, bare, "rev-parse", "HEAD")), "the foreign commit reached the remote")

	gitCmd(t, clone, "push", "-q")
	already, err = ValidateTeamPublishPush(ctx, clone)
	require.NoError(t, err)
	require.True(t, already, "nothing ahead means a concurrent sync already pushed it")
}

// A commit that borrows the publish subject while changing a file outside the
// skills root must stop the push: the subject is a claim, the paths are proof.
// Failure prevented: any reachable commit subjected "add team skill: ..." could
// push unrelated Team Context changes out with the daemon's credential.
func TestValidateTeamPublishPush_RefusesAPublishSubjectOutsideTheSkillsRoot(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	ctx := context.Background()
	bare := t.TempDir()
	gitCmd(t, bare, "init", "--bare", "-q")
	clone := t.TempDir()
	gitCmd(t, clone, "clone", "-q", bare, ".")
	commitLocal(t, clone, "README.md", "init")
	gitCmd(t, clone, "push", "-q", "-u", "origin", "HEAD")

	commitLocal(t, clone, "agents/skills/deploy/SKILL.md", TeamPublishCommitPrefix+"deploy")
	already, err := ValidateTeamPublishPush(ctx, clone)
	require.NoError(t, err)
	require.False(t, already, "a publish that stays under the skills root is ox's to push")

	commitLocal(t, clone, "docs/onboarding.md", TeamPublishCommitPrefix+"onboarding")
	before := strings.TrimSpace(gitCmd(t, bare, "rev-parse", "HEAD"))
	err = gitutil.PushWithRetry(ctx, clone, gitutil.PushOpts{ValidatePush: ValidateTeamPublishPush, MaxRetries: 1})
	require.ErrorIs(t, err, ErrForeignCommitAhead)
	require.Contains(t, err.Error(), gitCmd(t, clone, "rev-parse", "HEAD"))
	require.Equal(t, before, strings.TrimSpace(gitCmd(t, bare, "rev-parse", "HEAD")), "a disguised commit reached the remote")
}

// Even when the branch contains a legitimate add-on and observation, each
// commit must stay within its own publisher's paths.
func TestPullTeamContext_RefusesCommitOutsideItsPublishScope(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	for _, tt := range []struct{ name, path, subject string }{
		{name: "skill cannot write a rule", path: "agents/rules/team.md", subject: "add team skill: deploy"},
		{name: "add-on cannot write arbitrary settings", path: ".sageox/sync.manifest", subject: "add-ons: install post-cutoff 1.0.0"},
		{name: "observation cannot write a team skill", path: "agents/skills/deploy/SKILL.md", subject: "observation: testing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clone := filepath.Join(t.TempDir(), "team")
			require.NoError(t, os.MkdirAll(clone, 0o755))
			setupGitRepo(t, clone)
			bare := bareRepoPath(clone)
			before := gitCmd(t, bare, "rev-parse", "main")
			commitLocal(t, clone, "agents/rules/real-addon.md", "add-ons: install real-addon 1.0.0")
			commitLocal(t, clone, "memory/.observations/2026-11-17/valid.jsonl", "observation: recorded")
			commitLocal(t, clone, tt.path, tt.subject)

			offendingCommit := strings.TrimSpace(gitCmd(t, clone, "rev-parse", "HEAD"))
			_, err := ValidateTeamPublishPush(t.Context(), clone)
			require.ErrorIs(t, err, ErrForeignCommitAhead)
			require.ErrorContains(t, err, offendingCommit)

			s := newPullTestScheduler(t, clone)
			_, err = s.pullTeamContext(t.Context(), clone)
			require.NoError(t, err)
			require.Equal(t, before, gitCmd(t, bare, "rev-parse", "main"))
			require.Equal(t, "3", gitCmd(t, clone, "rev-list", "--count", "@{upstream}..HEAD"))
		})
	}
}

func TestTeamPublishScopeForeignAllowsNoPath(t *testing.T) {
	t.Parallel()
	require.False(t, foreignCommit.allowsPath("agents/skills/deploy/SKILL.md"))
	require.False(t, foreignCommit.allowsPath(TeamObservationDir+"/2026-11-19/a.jsonl"))
}

// An observation commit must carry checkable content: a credential in its
// message or a commit with no paths stays local.
func TestValidateTeamPublishPush_RefusesUnverifiableObservationCommits(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git operations")
	}
	for _, tt := range []struct {
		name    string
		commit  func(t *testing.T, clone string)
		refused bool
	}{
		{name: "credential in the message", refused: true, commit: func(t *testing.T, clone string) {
			rel := TeamObservationDir + "/2026-11-19/note.jsonl"
			require.NoError(t, os.MkdirAll(filepath.Join(clone, filepath.Dir(rel)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(clone, rel), []byte("{}\n"), 0o644))
			gitCmd(t, clone, "add", rel)
			gitCmd(t, clone, "commit", "-m", TeamObservationCommitPrefix+"record team memory", "-m", "AKIA"+"QWERTYUIOPASDFGH")
		}},
		{name: "empty commit", commit: func(t *testing.T, clone string) {
			gitCmd(t, clone, "commit", "--allow-empty", "-m", TeamObservationCommitPrefix+"record team memory")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bare := t.TempDir()
			gitCmd(t, bare, "init", "--bare", "-q")
			clone := t.TempDir()
			gitCmd(t, clone, "clone", "-q", bare, ".")
			commitLocal(t, clone, "README.md", "init")
			gitCmd(t, clone, "push", "-q", "-u", "origin", "HEAD")
			tt.commit(t, clone)

			_, err := ValidateTeamPublishPush(context.Background(), clone)
			require.Error(t, err)
			_, refused := errors.AsType[*secretguard.RefusedError](err)
			require.Equal(t, tt.refused, refused, "%v", err)
			if !tt.refused {
				require.ErrorIs(t, err, ErrForeignCommitAhead)
			}
		})
	}
}

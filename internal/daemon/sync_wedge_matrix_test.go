package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/manifest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The wedge matrix: every broken git state a managed clone has been found in
// (or can be left in by a crash, a full disk, a killed git or a raced writer)
// is built with real git, then the daemon's own pull and push run for a few
// cycles with nobody helping.
//
// Failure prevented: a clone that stays broken until a person runs git in it.
// Every session recorded meanwhile sits on that machine and never reaches the
// team, often for weeks, with nothing visible but "missing on the web".

// wedgeClone is a bare remote, a teammate's clone that pushes to it, and the
// local managed clone under test.
type wedgeClone struct {
	t                   *testing.T
	bare, writer, local string
}

const (
	wedgeOldMeta   = "sessions/2026-09-01T00-00-person-OxOld1/meta.json"
	wedgeMineMeta  = "sessions/2026-09-02T00-00-person-OxMine/meta.json"
	wedgeNewMeta   = "sessions/2026-09-03T00-00-person-OxNew1/meta.json"
	wedgeIndexJSON = "discussions/INDEX.json"
	wedgeSkill     = "agents/skills/demo/SKILL.md"
)

func newWedgeClone(t *testing.T) *wedgeClone {
	t.Helper()
	isolateCredentials(t)
	bare, writer := initBareRepo(t, "wedge")
	f := &wedgeClone{t: t, bare: bare, writer: writer, local: filepath.Join(t.TempDir(), "local")}
	f.write(writer, wedgeOldMeta, "{\n  \"session_id\": \"old\",\n  \"title\": \"base\",\n  \"summary_status\": \"failed\",\n  \"validation_error\": \"too short\",\n  \"summary_attempts\": 1\n}\n")
	f.write(writer, wedgeIndexJSON, "{\n  \"discussions\": [\n    \"one\"\n  ]\n}\n")
	f.write(writer, wedgeSkill, "# Demo\n\nbase line\n")
	f.write(writer, "data/plans/p1/plan.md", "# plan\n")
	f.write(writer, "README.md", "readme\n")
	f.push("seed")
	gitInDir(t, writer, "clone", "-q", bare, f.local)
	gitConfig(t, f.local)
	return f
}

func (f *wedgeClone) write(repo, rel, content string) {
	f.t.Helper()
	p := filepath.Join(repo, filepath.FromSlash(rel))
	require.NoError(f.t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(f.t, os.WriteFile(p, []byte(content), 0o644))
}

func (f *wedgeClone) git(args ...string) string {
	f.t.Helper()
	out, err := runGitOut(f.t, f.local, args...)
	require.NoError(f.t, err, "git %v: %s", args, out)
	return strings.TrimSpace(out)
}

// push commits everything in the teammate's clone and pushes it.
func (f *wedgeClone) push(msg string) {
	f.t.Helper()
	gitInDir(f.t, f.writer, "add", "-A")
	gitInDir(f.t, f.writer, "commit", "-qm", msg)
	gitInDir(f.t, f.writer, "push", "-q", "origin", "HEAD:main")
}

func (f *wedgeClone) commit(rel, content, msg string) {
	f.t.Helper()
	f.write(f.local, rel, content)
	f.git("add", "--sparse", "--", rel)
	f.git("commit", "-qm", msg, "--", rel)
}

// commitAged commits rel as if it happened age ago.
func (f *wedgeClone) commitAged(msg string, age time.Duration, rel string) {
	f.t.Helper()
	cmd := exec.Command("git", "-C", f.local, "commit", "-qm", msg, "--", rel)
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+time.Now().Add(-age).Format(time.RFC3339)) // safe: git subprocess in temp dir, not ox CLI
	out, err := cmd.CombinedOutput()
	require.NoError(f.t, err, string(out))
}

// dirtyPull leaves the conflict `pull --autostash` reports as success: the
// local edit to rel collides with the teammate's pushed edit to it.
func (f *wedgeClone) dirtyPull(rel, theirs, mine string) {
	f.t.Helper()
	f.write(f.writer, rel, theirs)
	f.push("teammate edit")
	f.write(f.local, rel, mine)
	_, _ = runGitOut(f.t, f.local, "pull", "-q", "--rebase", "--autostash")
	require.NotEmpty(f.t, f.git("ls-files", "--unmerged"), "fixture: the pull must leave a conflict")
	require.False(f.t, gitutil.IsRebaseInProgress(f.local))
}

func (f *wedgeClone) gitFile(name, content string, age time.Duration) {
	f.t.Helper()
	p := filepath.Join(f.local, ".git", filepath.FromSlash(name))
	require.NoError(f.t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(f.t, os.WriteFile(p, []byte(content), 0o644))
	old := time.Now().Add(-age)
	require.NoError(f.t, os.Chtimes(p, old, old))
}

// cycle runs one daemon pull the way the Ledger or a Team Context is pulled,
// then the shared push.
func (f *wedgeClone) cycle(s *SyncScheduler, rules []manifest.ResolveRule) (ManagedRepoPullResult, error) {
	f.t.Helper()
	// stand-in for the time between two cycles
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(f.local, ".git", "FETCH_HEAD"), old, old)
	res := s.pullManagedRepo(context.Background(), ManagedRepoPullOpts{
		ImmutablePaths: true, NoSymlinks: true, RepoPath: f.local, RepoName: "ledger",
		DetectDivergence: true, ResolveRules: rules, EnsureKBMergeAttrs: true, Logger: discardLogger(),
	})
	pushErr := gitutil.PushWithRetry(context.Background(), f.local, gitutil.PushOpts{
		ImmutablePaths: true, AutoResolvePrefixes: manifest.AutoResolvePaths(rules), Logger: discardLogger(),
		RetryBackoff: time.Millisecond,
	})
	return res, pushErr
}

// holds reports whether any place a person or ox could still read from has the
// bytes: the working tree, or any commit reachable from a ref or the stash list.
func (f *wedgeClone) holds(want string) bool {
	f.t.Helper()
	found := false
	_ = filepath.WalkDir(f.local, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || found {
			return nil
		}
		if strings.Contains(p, string(filepath.Separator)+"objects"+string(filepath.Separator)) {
			return nil
		}
		if b, rerr := os.ReadFile(p); rerr == nil && strings.Contains(string(b), want) {
			found = true
		}
		return nil
	})
	if found {
		return true
	}
	args := []string{"log", "--all", "--reflog", "-m", "-p", "--format=", "-S", want}
	if sha, err := runGitOut(f.t, f.local, "rev-parse", "-q", "--verify", "MERGE_AUTOSTASH"); err == nil {
		args = append(args, strings.TrimSpace(sha))
	}
	out, _ := runGitOut(f.t, f.local, args...)
	return strings.Contains(out, want)
}

type wedgeCase struct {
	name string
	team bool // Team Context rules instead of the Ledger's
	// break puts the clone into the state.
	wedge func(f *wedgeClone)
	// keep lists bytes that existed only on this machine.
	keep []string
}

func wedgeCases() []wedgeCase {
	const aged = 2 * time.Hour
	lock := func(name string) wedgeCase {
		return wedgeCase{name: "abandoned " + name, wedge: func(f *wedgeClone) { f.gitFile(name, "", aged) }}
	}
	return []wedgeCase{
		{name: "healthy clone", wedge: func(*wedgeClone) {}},
		// --- autostash conflicts ---
		{name: "autostash: status differs on both sides", wedge: func(f *wedgeClone) {
			f.dirtyPull(wedgeOldMeta,
				"{\n  \"session_id\": \"old\",\n  \"title\": \"base\",\n  \"summary_status\": \"unrecoverable\",\n  \"validation_error\": \"gave up\",\n  \"summary_attempts\": 3\n}\n",
				"{\n  \"session_id\": \"old\",\n  \"title\": \"base\",\n  \"summary_status\": \"pending\",\n  \"validation_error\": \"LOCAL-ONLY-ERR\",\n  \"summary_attempts\": 2\n}\n")
		}, keep: []string{"LOCAL-ONLY-ERR"}},
		{name: "autostash: fields cleared here, bumped there", wedge: func(f *wedgeClone) {
			f.dirtyPull(wedgeOldMeta,
				"{\n  \"session_id\": \"old\",\n  \"title\": \"base\",\n  \"summary_status\": \"failed\",\n  \"validation_error\": \"too short\",\n  \"summary_attempts\": 2\n}\n",
				"{\n  \"session_id\": \"old\",\n  \"title\": \"base\",\n  \"stopped_at\": \"LOCAL-ONLY-STOP\"\n}\n")
		}, keep: []string{"LOCAL-ONLY-STOP"}},
		{name: "autostash: generated discussions index", team: true, wedge: func(f *wedgeClone) {
			f.dirtyPull(wedgeIndexJSON, "{\n  \"discussions\": [\n    \"two\"\n  ]\n}\n", "{\n  \"discussions\": [\n    \"LOCAL-ONLY-IDX\"\n  ]\n}\n")
		}},
		{name: "autostash: teammate and local edit one skill", team: true, wedge: func(f *wedgeClone) {
			f.dirtyPull(wedgeSkill, "# Demo\n\nteammate line\n", "# Demo\n\nLOCAL-ONLY-SKILL\n")
		}, keep: []string{"LOCAL-ONLY-SKILL"}},
		{name: "autostash: file deleted upstream", wedge: func(f *wedgeClone) {
			require.NoError(f.t, os.Remove(filepath.Join(f.writer, "data/plans/p1/plan.md")))
			f.push("teammate deletes")
			f.write(f.local, "data/plans/p1/plan.md", "# plan LOCAL-ONLY-PLAN\n")
			_, _ = runGitOut(f.t, f.local, "pull", "-q", "--rebase", "--autostash")
			require.NotEmpty(f.t, f.git("ls-files", "--unmerged"))
		}, keep: []string{"LOCAL-ONLY-PLAN"}},
		{name: "autostash: same file added on both sides", wedge: func(f *wedgeClone) {
			f.write(f.writer, wedgeMineMeta, "{\n  \"session_id\": \"theirs\"\n}\n")
			f.push("teammate adds")
			f.write(f.local, wedgeMineMeta, "{\n  \"session_id\": \"LOCAL-ONLY-ADD\"\n}\n")
			f.git("add", "--sparse", wedgeMineMeta)
			_, _ = runGitOut(f.t, f.local, "pull", "-q", "--rebase", "--autostash")
		}, keep: []string{"LOCAL-ONLY-ADD"}},
		{name: "autostash: one hopeless file beside one easy file", wedge: func(f *wedgeClone) {
			f.write(f.local, "data/plans/p1/plan.md", "# plan LOCAL-ONLY-EASY\n")
			f.write(f.writer, "data/plans/p1/plan.md", "# plan theirs\n")
			f.dirtyPull("README.md", "readme theirs\n", "readme LOCAL-ONLY-README\n")
		}, keep: []string{"LOCAL-ONLY-EASY", "LOCAL-ONLY-README"}},
		{name: "autostash: conflict file edited by hand, then left", wedge: func(f *wedgeClone) {
			f.dirtyPull("README.md", "readme theirs\n", "readme mine\n")
			f.write(f.local, "README.md", "half resolved LOCAL-ONLY-HAND\n")
			old := time.Now().Add(-aged)
			require.NoError(f.t, os.Chtimes(filepath.Join(f.local, "README.md"), old, old))
		}, keep: []string{"LOCAL-ONLY-HAND"}},
		// --- committed conflicts ---
		{name: "committed edit conflicts with a teammate's", team: true, wedge: func(f *wedgeClone) {
			f.write(f.writer, wedgeSkill, "# Demo\n\nteammate line\n")
			f.push("teammate")
			f.write(f.local, wedgeSkill, "# Demo\n\nLOCAL-ONLY-COMMITTED\n")
			f.commitAged("local edit", aged, wedgeSkill)
		}, keep: []string{"LOCAL-ONLY-COMMITTED"}},
		// --- untracked files in the way ---
		{name: "untracked file where a teammate added one", wedge: func(f *wedgeClone) {
			f.write(f.writer, wedgeMineMeta, "{\n  \"session_id\": \"theirs\"\n}\n")
			f.push("server publishes pointer")
			f.write(f.local, wedgeMineMeta, "{\n  \"session_id\": \"LOCAL-ONLY-UNTRACKED\"\n}\n")
		}, keep: []string{"LOCAL-ONLY-UNTRACKED"}},
		{name: "untracked directory where a teammate added a file", wedge: func(f *wedgeClone) {
			f.write(f.writer, "data/notes", "a file\n")
			f.push("adds a file")
			f.write(f.local, "data/notes/mine.md", "LOCAL-ONLY-DIR\n")
		}, keep: []string{"LOCAL-ONLY-DIR"}},
		// --- HEAD and branch configuration ---
		{name: "detached HEAD with new commits", wedge: func(f *wedgeClone) {
			f.git("checkout", "-q", "--detach")
			f.commit(wedgeMineMeta, "{\n  \"session_id\": \"LOCAL-ONLY-DETACHED\"\n}\n", "finalize session")
		}, keep: []string{"LOCAL-ONLY-DETACHED"}},
		{name: "detached HEAD, nothing new", wedge: func(f *wedgeClone) { f.git("checkout", "-q", "--detach") }},
		{name: "detached HEAD and main both moved", wedge: func(f *wedgeClone) {
			f.commit("data/on-main.txt", "LOCAL-ONLY-ONMAIN\n", "on main")
			f.git("checkout", "-q", "--detach", "HEAD~1")
			f.commit(wedgeMineMeta, "{\n  \"session_id\": \"LOCAL-ONLY-FORK\"\n}\n", "finalize session")
		}, keep: []string{"LOCAL-ONLY-ONMAIN", "LOCAL-ONLY-FORK"}},
		{name: "left on a rescue branch", wedge: func(f *wedgeClone) {
			f.git("checkout", "-q", "-b", "rescue-wedge-20260901-000000", "--no-track")
			f.commit(wedgeMineMeta, "{\n  \"session_id\": \"LOCAL-ONLY-RESCUE\"\n}\n", "finalize session")
		}, keep: []string{"LOCAL-ONLY-RESCUE"}},
		{name: "upstream tracking lost", wedge: func(f *wedgeClone) { f.git("config", "--remove-section", "branch.main") }},
		{name: "fetch refspec lost", wedge: func(f *wedgeClone) { f.git("config", "--unset-all", "remote.origin.fetch") }},
		// --- operations nobody finished ---
		{name: "merge left unfinished, resolved", wedge: func(f *wedgeClone) {
			f.write(f.writer, "data/a.txt", "a\n")
			f.push("teammate")
			f.commit(wedgeMineMeta, "{\n  \"session_id\": \"LOCAL-ONLY-MERGE\"\n}\n", "finalize session")
			f.git("fetch", "-q")
			f.git("merge", "-q", "--no-commit", "--no-ff", "origin/main")
			f.age("MERGE_HEAD")
		}, keep: []string{"LOCAL-ONLY-MERGE"}},
		{name: "merge left unfinished, conflicted", wedge: func(f *wedgeClone) {
			f.write(f.writer, "README.md", "readme theirs\n")
			f.push("teammate")
			f.commit("README.md", "readme LOCAL-ONLY-MC\n", "local edit")
			f.git("fetch", "-q")
			_, err := runGitOut(f.t, f.local, "merge", "-q", "origin/main")
			require.Error(f.t, err)
			f.age("MERGE_HEAD")
		}, keep: []string{"LOCAL-ONLY-MC"}},
		{name: "cherry-pick left unfinished", wedge: func(f *wedgeClone) {
			f.write(f.writer, "README.md", "readme theirs\n")
			f.push("teammate")
			f.commit("README.md", "readme LOCAL-ONLY-CP\n", "local edit")
			f.git("fetch", "-q")
			_, err := runGitOut(f.t, f.local, "cherry-pick", "origin/main")
			require.Error(f.t, err)
			f.age("CHERRY_PICK_HEAD")
		}, keep: []string{"LOCAL-ONLY-CP"}},
		{name: "revert left unfinished", wedge: func(f *wedgeClone) {
			f.commit("README.md", "readme one\n", "one")
			f.commit("README.md", "readme LOCAL-ONLY-RV\n", "two")
			_, err := runGitOut(f.t, f.local, "revert", "--no-edit", "HEAD~1")
			require.Error(f.t, err)
			f.age("REVERT_HEAD")
		}, keep: []string{"LOCAL-ONLY-RV"}},
		{name: "rebase killed mid-replay", wedge: func(f *wedgeClone) {
			f.write(f.writer, "README.md", "readme theirs\n")
			f.push("teammate")
			f.commit(wedgeMineMeta, "{\n  \"session_id\": \"LOCAL-ONLY-RB\"\n}\n", "finalize session")
			f.commit("data/x.txt", "x\n", "data")
			f.git("fetch", "-q")
			_, _ = runGitOut(f.t, f.local, "-c", "sequence.editor=sed -i.bak -e 's/^pick/edit/'", "rebase", "-i", "origin/main")
			require.True(f.t, gitutil.IsRebaseInProgress(f.local))
			backdateRebaseDir(f.t, f.local, aged)
		}, keep: []string{"LOCAL-ONLY-RB"}},
		// --- damage from a crash or a full disk ---
		{name: "index truncated to zero bytes", wedge: func(f *wedgeClone) {
			f.write(f.local, "data/plans/p1/plan.md", "# plan LOCAL-ONLY-IX0\n")
			f.gitFile("index", "", 0)
		}, keep: []string{"LOCAL-ONLY-IX0"}},
		{name: "checkout died after emptying the index", team: true, wedge: func(f *wedgeClone) {
			f.git("rm", "-rqf", "--sparse", ".")
		}},
		{name: "index corrupt", wedge: func(f *wedgeClone) {
			f.write(f.local, "data/plans/p1/plan.md", "# plan LOCAL-ONLY-IXC\n")
			f.gitFile("index", "not an index at all, sorry", 0)
		}, keep: []string{"LOCAL-ONLY-IXC"}},
		{name: "remote-tracking ref truncated", wedge: func(f *wedgeClone) { f.gitFile("refs/remotes/origin/main", "", 0) }},
		{name: "branch ref truncated", wedge: func(f *wedgeClone) {
			f.commit(wedgeMineMeta, "{\n  \"session_id\": \"LOCAL-ONLY-REF\"\n}\n", "finalize session")
			f.gitFile("refs/heads/main", "", 0)
		}, keep: []string{"LOCAL-ONLY-REF"}},
		{name: "FETCH_HEAD truncated", wedge: func(f *wedgeClone) { f.gitFile("FETCH_HEAD", "", 0) }},
		{name: "stale MERGE_AUTOSTASH", wedge: func(f *wedgeClone) {
			f.write(f.local, "README.md", "readme LOCAL-ONLY-MA\n")
			sha := f.git("stash", "create")
			f.git("checkout", "-q", "--", "README.md")
			f.git("update-ref", "MERGE_AUTOSTASH", sha)
		}, keep: []string{"LOCAL-ONLY-MA"}},
		// --- locks a dead git left ---
		lock("index.lock"), lock("HEAD.lock"), lock("config.lock"), lock("shallow.lock"), lock("info/sparse-checkout.lock"),
		lock("packed-refs.lock"), lock("refs/heads/main.lock"), lock("refs/remotes/origin/main.lock"), lock("refs/stash.lock"),
		lock("ORIG_HEAD.lock"), lock("MERGE_AUTOSTASH.lock"), lock("gc.pid.lock"),
	}
}

func (f *wedgeClone) age(marker string) {
	f.t.Helper()
	old := time.Now().Add(-2 * time.Hour)
	for _, n := range []string{marker, "MERGE_MSG", "index"} {
		p := filepath.Join(f.local, ".git", n)
		if _, err := os.Stat(p); err == nil {
			require.NoError(f.t, os.Chtimes(p, old, old))
		}
	}
}

func TestWedgeMatrix_EveryStateRecoversWithoutHelp(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: real git clones per state")
	}
	for _, tc := range wedgeCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newWedgeClone(t)
			tc.wedge(f)
			for _, want := range tc.keep {
				require.True(t, f.holds(want), "fixture: %q must exist before recovery", want)
			}
			// the team keeps working meanwhile
			f.write(f.writer, "data/news.txt", "news\n")
			f.push("teammate pushes after the wedge")

			rules := ledger.DefaultResolveRules
			if tc.team {
				rules = manifest.DefaultResolveRules
			}
			s := newTestScheduler(t.TempDir())
			var trail []string
			for i := 0; i < 3; i++ {
				res, pushErr := f.cycle(s, rules)
				trail = append(trail, strings.TrimSpace(strings.Join([]string{
					"skip=" + res.SkipReason, errText("pull", res.Err), errText("push", pushErr)}, " ")))
			}
			history := strings.Join(trail, "\n")

			unmerged, err := runGitOut(t, f.local, "ls-files", "--unmerged")
			assert.NoError(t, err, "index must be readable\n%s", history)
			assert.Empty(t, unmerged, "no conflict may be left\n%s", history)
			assert.NoError(t, gitutil.IsSafeForGitOps(f.local), history)
			head, _ := runGitOut(t, f.local, "symbolic-ref", "--short", "HEAD")
			assert.Equal(t, "main", strings.TrimSpace(head), "sessions are committed to the checked-out branch\n%s", history)
			assert.FileExists(t, filepath.Join(f.local, "data/news.txt"), "the teammate's later push must arrive\n%s", history)
			assert.FileExists(t, filepath.Join(f.local, "README.md"), "a file nobody deleted must be there\n%s", history)
			for _, want := range tc.keep {
				assert.True(t, f.holds(want), "local-only bytes %q are gone\n%s", want, history)
			}

			// what users lose in a wedge: the next session has to get out
			if !assert.ObjectsAreEqual("main", strings.TrimSpace(head)) || unmerged != "" {
				return
			}
			f.commit(wedgeNewMeta, "{\n  \"session_id\": \"next\"\n}\n", "finalize session next")
			_, pushErr := f.cycle(s, rules)
			assert.NoError(t, pushErr)
			_, err = runGitOut(t, f.bare, "cat-file", "-e", "main:"+wedgeNewMeta)
			assert.NoError(t, err, "a session recorded after the wedge must reach the remote\n%s", history)
			_, err = runGitOut(t, f.bare, "cat-file", "-e", "main:README.md")
			assert.NoError(t, err, "recovery must not delete the team's files\n%s", history)
		})
	}
}

func errText(what string, err error) string {
	if err == nil {
		return ""
	}
	return what + "=" + strings.ReplaceAll(err.Error(), "\n", " | ")
}

// Failure prevented: a conflict ox can resolve is aborted instead, because
// putting set-aside session metadata back left the tree dirty mid-rebase.
func TestPull_ResolvesAConflictWhileMetadataIsSetAside(t *testing.T) {
	if testing.Short() {
		t.Skip("short: several real clones")
	}
	f := newWedgeClone(t)
	f.write(f.writer, wedgeMineMeta, "{\n  \"session_id\": \"mine\"\n}\n")
	f.write(f.writer, wedgeOldMeta, "{\n  \"session_id\": \"old\",\n  \"title\": \"theirs\"\n}\n")
	f.push("teammate")
	f.commit(wedgeOldMeta, "{\n  \"session_id\": \"old\",\n  \"title\": \"mine\"\n}\n", "local title")
	f.write(f.local, wedgeMineMeta, "{\n  \"session_id\": \"mine\",\n  \"title\": \"LOCAL-TITLE\"\n}\n")

	s := newTestScheduler(t.TempDir())
	res := s.pullManagedRepo(context.Background(), ManagedRepoPullOpts{
		RepoPath: f.local, RepoName: "ledger", ResolveRules: ledger.DefaultResolveRules, Logger: discardLogger(),
	})

	require.NoError(t, res.Err)
	assert.Nil(t, res.Issue)
	assert.True(t, res.AutoResolved, "the conflict must resolve in this pull")
	assert.False(t, gitutil.IsRebaseInProgress(f.local))
	data, err := os.ReadFile(filepath.Join(f.local, filepath.FromSlash(wedgeMineMeta)))
	require.NoError(t, err)
	assert.JSONEq(t, `{"session_id":"mine","title":"LOCAL-TITLE"}`, string(data), "the local field is merged once the rebase ends")
}

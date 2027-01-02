package gitutil

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/sessionid"
	"github.com/sageox/ox/internal/testutil/fakecli"
)

// failNthGit makes the nth git command from now on fail without running, as a
// kill, a full disk or a lock would. n = 0 fails none. The returned function
// reports how many commands ran.
func failNthGit(t *testing.T, realGit, realPath string, n int) (calls func() int) {
	t.Helper()
	dir := t.TempDir()
	counter := filepath.Join(dir, "calls")
	require.NoError(t, fakecli.WriteFile(filepath.Join(dir, "git"), fmt.Appendf(nil, `#!/bin/sh
printf x >> %[1]q
[ "$(wc -c < %[1]q)" -eq %[2]d ] && { echo "fatal: injected failure" >&2; exit 128; }
exec %[3]q "$@"
`, counter, n, realGit), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+realPath)
	return func() int {
		info, err := os.Stat(counter)
		if err != nil {
			return 0
		}
		return int(info.Size())
	}
}

// Every repair runs in the same conditions that broke the clone, so any of its
// own git commands can fail too. Failure prevented: a repair that dies half way
// loses the local version, or leaves a state the next run cannot finish.
//
// For each broken state, each git command of the repair is made to fail once.
// The local bytes must survive that, and a second, undisturbed run must recover.
func TestRepairs_SurviveAFailureAtEveryGitCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows: the injected git is a POSIX shell script")
	}
	if testing.Short() {
		t.Skip("short: one real clone per injected failure")
	}
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	realPath := os.Getenv("PATH")
	quiet := slog.New(slog.DiscardHandler)
	repair := func(repo string) error {
		_, err := RepairClone(context.Background(), repo, quiet)
		return err
	}
	// two branches from one base that disagree about n.txt; main is checked out
	diverge := func(t *testing.T, repo string) {
		addCommit(t, repo, "n.txt", "base\n", "base")
		gitInRepo(t, repo, "checkout", "-q", "-b", "up")
		addCommit(t, repo, "n.txt", "upstream\n", "upstream")
		writeGitutilFixture(t, repo, "new/incoming.txt", "incoming\n")
		gitInRepo(t, repo, "add", "new")
		gitInRepo(t, repo, "commit", "-qm", "upstream adds")
		gitInRepo(t, repo, "checkout", "-q", "main")
	}
	const sharedName, localSessionID = "2026-09-01T03-00-testuser-OxAgain", "ses_019d0000-0000-7000-8000-000000000007"
	onMain := func(t *testing.T, repo string) {
		assert.Equal(t, "main", gitInRepo(t, repo, "symbolic-ref", "--short", "HEAD"))
		assert.Empty(t, gitInRepo(t, repo, "ls-files", "--unmerged"))
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, repo string)
		run   func(repo string) error
		keep  string // local bytes that must exist somewhere at all times
		want  func(t *testing.T, repo string)
	}{
		{name: "empty branch ref", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			addCommit(t, repo, "l.txt", "LOCAL\n", "local")
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".git/refs/heads/main"), nil, 0o644))
		}, want: func(t *testing.T, repo string) {
			assert.Equal(t, "LOCAL", gitInRepo(t, repo, "show", "HEAD:l.txt"))
		}},
		{name: "damaged index, sparse", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			diverge(t, repo)
			gitInRepo(t, repo, "sparse-checkout", "set", "--no-cone", "/*", "!/new/")
			writeGitutilFixture(t, repo, "n.txt", "LOCAL\n")
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".git/index"), []byte("garbage"), 0o644))
		}, want: func(t *testing.T, repo string) {
			assert.Equal(t, "M n.txt", gitInRepo(t, repo, "status", "--porcelain"))
		}},
		{name: "emptied index", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			diverge(t, repo)
			addCommit(t, repo, "gone.txt", "team file\n", "team file")
			gitInRepo(t, repo, "rm", "-rqf", ".")
			writeGitutilFixture(t, repo, "n.txt", "LOCAL\n")
			require.Empty(t, gitInRepo(t, repo, "ls-files"))
		}, want: func(t *testing.T, repo string) {
			assert.Equal(t, "M n.txt", gitInRepo(t, repo, "status", "--porcelain"), "only the local edit differs")
			assert.Equal(t, "team file\n", string(mustRead(t, filepath.Join(repo, "gone.txt"))))
		}},
		{name: "no index at all, sparse", run: repair, setup: func(t *testing.T, repo string) {
			diverge(t, repo)
			gitInRepo(t, repo, "sparse-checkout", "set", "--no-cone", "/n.txt")
			require.NoError(t, os.Remove(filepath.Join(repo, "n.txt")))
			require.NoError(t, os.Remove(filepath.Join(repo, ".git/index")))
		}, want: func(t *testing.T, repo string) {
			assert.Empty(t, gitInRepo(t, repo, "status", "--porcelain"))
			assert.Equal(t, "base\n", string(mustRead(t, filepath.Join(repo, "n.txt"))))
		}},
		{name: "stranded murmur", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			gitInRepo(t, repo, "add", writeMurmur(t, repo, "stranded", 48*time.Hour))
		}, want: func(t *testing.T, repo string) {
			assert.Empty(t, gitInRepo(t, repo, "diff", "--cached", "--name-only"), "a later commit would publish it")
			assert.NoFileExists(t, filepath.Join(repo, "data/murmurs", time.Now().UTC().Add(-48*time.Hour).Format("2006-01-02/15"), "stranded.json"))
		}},
		{name: "session metadata staged with markers", run: repair, keep: "LOCAL", setup: stageMarkedMeta, want: func(t *testing.T, repo string) {
			assert.JSONEq(t, `{"title":"team"}`, string(mustRead(t, filepath.Join(repo, markedMeta))))
			assert.Empty(t, gitInRepo(t, repo, "diff", "HEAD", "--name-only"))
		}},
		{name: "abandoned merge", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			diverge(t, repo)
			addCommit(t, repo, "n.txt", "mine\n", "mine")
			_, err := RunGit(context.Background(), repo, "merge", "up")
			require.Error(t, err)
			writeGitutilFixture(t, repo, "n.txt", "LOCAL\n")
			makeOld(t, filepath.Join(repo, ".git/MERGE_HEAD"), filepath.Join(repo, ".git/index"))
		}, want: onMain},
		{name: "abandoned cherry-pick", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			diverge(t, repo)
			addCommit(t, repo, "n.txt", "mine\n", "mine")
			_, err := RunGit(context.Background(), repo, "cherry-pick", "up~1")
			require.Error(t, err)
			writeGitutilFixture(t, repo, "n.txt", "LOCAL\n")
			makeOld(t, filepath.Join(repo, ".git/CHERRY_PICK_HEAD"), filepath.Join(repo, ".git/index"))
		}, want: onMain},
		{name: "upstream config gone", run: repair, setup: func(t *testing.T, repo string) {
			gitInRepo(t, repo, "config", "--remove-section", "branch.main")
		}, want: func(t *testing.T, repo string) {
			assert.Equal(t, "origin/main", gitInRepo(t, repo, "rev-parse", "--abbrev-ref", "@{u}"))
		}},
		{name: "detached ahead", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			gitInRepo(t, repo, "checkout", "-q", "--detach")
			addCommit(t, repo, "l.txt", "LOCAL\n", "local")
		}, want: func(t *testing.T, repo string) {
			onMain(t, repo)
			assert.Equal(t, "LOCAL", gitInRepo(t, repo, "show", "main:l.txt"))
		}},
		{name: "detached behind", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			addCommit(t, repo, "l.txt", "LOCAL\n", "local")
			gitInRepo(t, repo, "checkout", "-q", "HEAD~1")
		}, want: onMain},
		{name: "detached and diverged", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			gitInRepo(t, repo, "checkout", "-q", "--detach")
			addCommit(t, repo, "l.txt", "LOCAL\n", "local")
			lost := gitInRepo(t, repo, "rev-parse", "HEAD")
			gitInRepo(t, repo, "checkout", "-q", "main")
			addCommit(t, repo, "m.txt", "main\n", "main")
			gitInRepo(t, repo, "checkout", "-q", lost)
		}, want: onMain},
		{name: "parked changes, newer copy in the way", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			addCommit(t, repo, "edited.txt", "base\n", "base")
			writeGitutilFixture(t, repo, "edited.txt", "my edit\n")
			writeGitutilFixture(t, repo, "one.txt", "old\n")
			writeGitutilFixture(t, repo, "two.txt", "LOCAL\n")
			gitInRepo(t, repo, "add", ".")
			gitInRepo(t, repo, "stash", "push", "-q", "-m", "autostash")
			writeGitutilFixture(t, repo, ".git/"+parkedAutostashFile, gitInRepo(t, repo, "rev-parse", "refs/stash")+"\n")
			writeGitutilFixture(t, repo, "one.txt", "newer\n")
		}, want: func(t *testing.T, repo string) {
			assert.Equal(t, "LOCAL\n", string(mustRead(t, filepath.Join(repo, "two.txt"))))
			assert.Equal(t, "newer\n", string(mustRead(t, filepath.Join(repo, "one.txt"))))
			assert.Equal(t, "my edit\n", string(mustRead(t, filepath.Join(repo, "edited.txt"))), "one blocked file must not hold back the others")
			assert.NotEmpty(t, gitInRepo(t, repo, "stash", "list"), "the old one.txt is only there")
		}},
		{name: "parked changes", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			writeGitutilFixture(t, repo, "two.txt", "LOCAL\n")
			gitInRepo(t, repo, "add", ".")
			gitInRepo(t, repo, "stash", "push", "-q", "-m", "autostash")
			writeGitutilFixture(t, repo, ".git/"+parkedAutostashFile, gitInRepo(t, repo, "rev-parse", "refs/stash")+"\n")
		}, want: func(t *testing.T, repo string) {
			assert.Equal(t, "LOCAL\n", string(mustRead(t, filepath.Join(repo, "two.txt"))))
		}},
		{name: "abandoned pick sequence, nothing half applied", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			diverge(t, repo)
			addCommit(t, repo, "n.txt", "mine\n", "mine")
			_, err := RunGit(context.Background(), repo, "cherry-pick", "up~1", "up")
			require.Error(t, err)
			gitInRepo(t, repo, "reset", "-q", "--hard")
			require.DirExists(t, filepath.Join(repo, ".git/sequencer"))
			writeGitutilFixture(t, repo, "n.txt", "LOCAL\n")
			makeOld(t, filepath.Join(repo, ".git/sequencer"), filepath.Join(repo, ".git/index"))
		}, want: func(t *testing.T, repo string) {
			onMain(t, repo)
			assert.NoDirExists(t, filepath.Join(repo, ".git/sequencer"))
			assert.Equal(t, "LOCAL\n", string(mustRead(t, filepath.Join(repo, "n.txt"))), "an ordinary edit stays where it is")
		}},
		{name: "parked changes, staged and edited again", run: repair, keep: "LOCAL", setup: func(t *testing.T, repo string) {
			addCommit(t, repo, "n.txt", "base\n", "base")
			writeGitutilFixture(t, repo, "n.txt", "LOCAL staged\n")
			gitInRepo(t, repo, "add", ".")
			writeGitutilFixture(t, repo, "n.txt", "edited\n")
			gitInRepo(t, repo, "stash", "push", "-q", "-m", "autostash")
			writeGitutilFixture(t, repo, ".git/"+parkedAutostashFile, gitInRepo(t, repo, "rev-parse", "refs/stash")+"\n")
		}, want: func(t *testing.T, repo string) {
			assert.Equal(t, "edited\n", string(mustRead(t, filepath.Join(repo, "n.txt"))))
			// a failed --index leaves the staged version in the stash entry instead
			assert.True(t, bytesExist(t, repo, "LOCAL staged") || gitInRepo(t, repo, "show", ":n.txt") == "LOCAL staged", "the staged version is gone")
		}},
		{name: "upstream emptied the locally edited file", keep: "LOCAL", setup: func(t *testing.T, repo string) {
			addCommit(t, repo, "n.txt", "base\n", "base")
			writeGitutilFixture(t, repo, "n.txt", "LOCAL\n")
			gitInRepo(t, repo, "stash", "push", "-q", "-m", "autostash")
			addCommit(t, repo, "n.txt", "", "upstream empties")
			_, err := RunGit(context.Background(), repo, "stash", "apply")
			require.Error(t, err)
		}, run: func(repo string) error {
			_, err := ResolveAutostashConflicts(context.Background(), repo, nil, nil)
			return err
		}, want: func(t *testing.T, repo string) {
			onMain(t, repo)
			assert.Empty(t, mustRead(t, filepath.Join(repo, "n.txt")))
			assert.Empty(t, gitInRepo(t, repo, "diff", "--cached", "--name-only"), "an emptied file is not a deleted one")
		}},
		{name: "upstream deleted the locally edited file", keep: "LOCAL", setup: func(t *testing.T, repo string) {
			addCommit(t, repo, "n.txt", "base\n", "base")
			writeGitutilFixture(t, repo, "n.txt", "LOCAL\n")
			gitInRepo(t, repo, "stash", "push", "-q", "-m", "autostash")
			gitInRepo(t, repo, "rm", "-q", "n.txt")
			gitInRepo(t, repo, "commit", "-qm", "upstream deletes")
			_, err := RunGit(context.Background(), repo, "stash", "apply")
			require.Error(t, err)
		}, run: func(repo string) error {
			_, err := ResolveAutostashConflicts(context.Background(), repo, nil, nil)
			return err
		}, want: func(t *testing.T, repo string) {
			onMain(t, repo)
			assert.NoFileExists(t, filepath.Join(repo, "n.txt"), "a file the team deleted must not come back")
			assert.Equal(t, "LOCAL\n", setAsideCopy(t, repo, "n.txt"))
		}},
		{name: "autostash conflict", keep: "LOCAL", setup: func(t *testing.T, repo string) {
			diverge(t, repo)
			writeGitutilFixture(t, repo, "n.txt", "LOCAL\n")
			gitInRepo(t, repo, "stash", "push", "-q", "-m", "autostash")
			gitInRepo(t, repo, "merge", "-q", "--ff-only", "up")
			_, err := RunGit(context.Background(), repo, "stash", "apply")
			require.Error(t, err)
		}, run: func(repo string) error {
			_, err := ResolveAutostashConflicts(context.Background(), repo, nil, nil)
			return err
		}, want: func(t *testing.T, repo string) {
			onMain(t, repo)
			assert.Equal(t, "upstream\n", string(mustRead(t, filepath.Join(repo, "n.txt"))))
			assert.Equal(t, "LOCAL\n", setAsideCopy(t, repo, "n.txt"))
		}},
		{name: "committed conflict settled", keep: "LOCAL", setup: func(t *testing.T, repo string) {
			diverge(t, repo)
			addCommit(t, repo, "n.txt", "LOCAL\n", "local")
			addCommit(t, repo, "other.txt", "other\n", "local too")
		}, run: func(repo string) error {
			if !IsRebaseInProgress(repo) {
				_, _ = RunGit(context.Background(), repo, "rebase", "-q", "up")
			}
			if !IsRebaseInProgress(repo) {
				return nil
			}
			return ResolveRebaseSettingAside(context.Background(), repo, nil, nil, 0)
		}, want: func(t *testing.T, repo string) {
			onMain(t, repo)
			assert.Equal(t, "upstream", gitInRepo(t, repo, "show", "HEAD:n.txt"))
			assert.Equal(t, "other", gitInRepo(t, repo, "show", "HEAD:other.txt"), "commits that do not conflict are kept")
			assert.Equal(t, "LOCAL\n", setAsideCopy(t, repo, "n.txt"))
			assert.NotEmpty(t, gitInRepo(t, repo, "for-each-ref", "refs/ox-backup/"))
		}},
		{name: "untracked file in the way", keep: "LOCAL", setup: func(t *testing.T, repo string) {
			diverge(t, repo)
			writeGitutilFixture(t, repo, "new/incoming.txt", "LOCAL\n")
		}, run: func(repo string) error {
			restore, err := SetAsideUntrackedInTheWay(context.Background(), repo, "up", quiet)
			restore()
			return err
		}, want: func(t *testing.T, repo string) {
			assert.NoFileExists(t, filepath.Join(repo, "new/incoming.txt"))
			assert.Equal(t, "LOCAL\n", setAsideCopy(t, repo, "new/incoming.txt"))
		}},
		// Failure prevented: a separation that stopped half way mixed two sessions
		// in one folder, or left a clone that no later run could push from.
		{name: "two sessions of one folder name", keep: "LOCAL", setup: func(t *testing.T, repo string) {
			publish := func(id, transcript string) {
				writeGitutilFixture(t, repo, "sessions/"+sharedName+"/meta.json", `{"session_id":"`+id+`"}`+"\n")
				gitInRepo(t, repo, "add", "sessions")
				addCommit(t, repo, "sessions/"+sharedName+"/raw.jsonl", transcript, "session")
			}
			gitInRepo(t, repo, "checkout", "-q", "-b", "up")
			publish("ses_019d0000-0000-7000-8000-0000000000ff", "theirs\n")
			gitInRepo(t, repo, "checkout", "-q", "main")
			publish(localSessionID, "LOCAL\n")
			addCommit(t, repo, "sessions/"+sharedName+"/session.md", "my page\n", "page") // applies cleanly, into their folder
			writeGitutilFixture(t, repo, "sessions/"+sharedName+"/session.md", "my edit\n")
			_, err := RunGit(context.Background(), repo, "rebase", "-q", "--autostash", "up")
			require.Error(t, err)
			writeGitutilFixture(t, repo, "sessions/"+sharedName+"/notes.md", "my notes\n")
		}, run: func(repo string) error {
			if IsRebaseInProgress(repo) {
				return ResolveRebaseAcceptTheirs(context.Background(), repo, []string{"sessions/"})
			}
			if separationUnfinished(repo) {
				return repair(repo)
			}
			return nil
		}, want: func(t *testing.T, repo string) {
			onMain(t, repo)
			assert.False(t, separationUnfinished(repo), "a push would wait forever")
			theirs, mine := "sessions/"+sharedName, "sessions/"+sessionid.UniqueFolderName(sharedName, localSessionID)
			assert.Equal(t, theirs+"/meta.json\n"+theirs+"/raw.jsonl", gitInRepo(t, repo, "ls-tree", "-r", "--name-only", "HEAD", "--", theirs))
			assert.Equal(t, "theirs", gitInRepo(t, repo, "show", "HEAD:"+theirs+"/raw.jsonl"))
			assert.Equal(t, "LOCAL", gitInRepo(t, repo, "show", "HEAD:"+mine+"/raw.jsonl"))
			assert.Equal(t, "my page", gitInRepo(t, repo, "show", "HEAD:"+mine+"/session.md"))
			for _, edit := range []string{"my edit", "my notes"} {
				assert.True(t, bytesExist(t, repo, edit), "%q is gone", edit)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			template := newManagedClone(t)
			tc.setup(t, template)
			for n := 0; ; n++ {
				repo := filepath.Join(t.TempDir(), "clone")
				out, err := exec.Command("cp", "-Rp", template, repo).CombinedOutput()
				require.NoError(t, err, string(out))
				calls := failNthGit(t, realGit, realPath, n)
				firstErr := tc.run(repo)
				ran := calls()
				t.Setenv("PATH", realPath)
				if n == 0 {
					require.NoError(t, firstErr)
					tc.want(t, repo)
					continue
				}
				if ran < n {
					require.Greater(t, n, 1, "the fixture ran no git at all")
					return
				}
				at := "failure at git command " + strconv.Itoa(n)
				assert.True(t, tc.keep == "" || bytesExist(t, repo, tc.keep), "%s lost the local version", at)
				require.NoError(t, tc.run(repo), at)
				tc.want(t, repo)
				if t.Failed() {
					t.Fatal(at)
				}
			}
		})
	}
}

// bytesExist looks for text in the worktree, the set-aside folder, and every
// commit a ref, the stash, HEAD or a rebase in progress still reaches.
func bytesExist(t *testing.T, repo, text string) bool {
	t.Helper()
	found := false
	require.NoError(t, filepath.WalkDir(repo, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() && d.Name() == ".git" {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return err
		}
		if d.Type().IsRegular() && strings.Contains(string(mustRead(t, path)), text) {
			found = true
		}
		return nil
	}))
	if found {
		return true
	}
	revs := append(strings.Fields(gitOut(t, repo, "for-each-ref", "--format=%(objectname)")), RebaseOrigHead(repo), "refs/stash^2") // ^2: what was staged
	if head, err := RunGit(context.Background(), repo, "rev-parse", "-q", "--verify", "HEAD"); err == nil {
		revs = append(revs, strings.TrimSpace(head))
	}
	if index, err := RunGit(context.Background(), repo, "grep", "--cached", "-h", text); err == nil && index != "" {
		return true
	}
	for _, rev := range revs {
		if rev == "" {
			continue
		}
		if _, err := RunGit(context.Background(), repo, "grep", "-q", text, rev); err == nil {
			return true
		}
	}
	return false
}

// Parked changes must wait for the tree they belong on, and for a busy index:
// applying them then is how git lost them the first time.
func TestRestorePendingAutostash_WaitsUntilItIsSafe(t *testing.T) {
	t.Parallel()
	quiet := slog.New(slog.DiscardHandler)
	for name, block := range map[string]string{"busy index": ".git/index.lock", "rebase in progress": ".git/rebase-merge/onto"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := newManagedClone(t)
			writeGitutilFixture(t, repo, "two.txt", "LOCAL\n")
			gitInRepo(t, repo, "add", ".")
			gitInRepo(t, repo, "stash", "push", "-q", "-m", "autostash")
			pending := filepath.Join(repo, ".git", parkedAutostashFile)
			require.NoError(t, os.WriteFile(pending, []byte(gitInRepo(t, repo, "rev-parse", "refs/stash")), 0o600))
			writeGitutilFixture(t, repo, block, "")

			restored, _ := restorePendingAutostash(context.Background(), repo, filepath.Join(repo, ".git"), quiet)
			assert.False(t, restored)
			assert.FileExists(t, pending, "still owed")
			assert.NoFileExists(t, filepath.Join(repo, "two.txt"))

			require.NoError(t, os.RemoveAll(filepath.Join(repo, filepath.FromSlash(block))))
			_ = os.RemoveAll(filepath.Join(repo, ".git/rebase-merge"))
			restored, err := restorePendingAutostash(context.Background(), repo, filepath.Join(repo, ".git"), quiet)
			require.NoError(t, err)
			assert.True(t, restored)
			assert.Equal(t, "LOCAL\n", string(mustRead(t, filepath.Join(repo, "two.txt"))))
			assert.NoFileExists(t, pending)
			assert.Empty(t, gitInRepo(t, repo, "stash", "list"))
		})
	}
}

// A commit that conflicts is overruled only once it is old. An older commit that
// replayed cleanly before it says nothing about it.
func TestResolveRebaseSettingAside_JudgesTheConflictingCommit(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		clean, conflicting, emptied string
		signed                      bool
		wantErr                     error
	}{
		"fresh conflict behind an old commit": {clean: "2026-01-01T00:00:00Z", wantErr: ErrConflictTooFresh},
		"old conflict":                        {conflicting: "2026-01-01T00:00:00Z"},
		"old signed conflict":                 {conflicting: "2026-01-01T00:00:00Z", signed: true},
		"upstream emptied the file":           {conflicting: "2026-01-01T00:00:00Z", emptied: "yes"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := newManagedClone(t)
			addCommit(t, repo, "n.txt", "base\n", "base")
			gitInRepo(t, repo, "checkout", "-q", "-b", "up")
			signer := ""
			if tc.signed {
				signer = filepath.Join(t.TempDir(), "key")
				out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", signer).CombinedOutput()
				require.NoError(t, err, string(out))
				gitInRepo(t, repo, "config", "gpg.format", "ssh")
				gitInRepo(t, repo, "config", "user.signingkey", signer)
			}
			theirs := "upstream\n"
			if tc.emptied != "" {
				theirs = ""
			}
			addCommit(t, repo, "n.txt", theirs, "upstream")
			gitInRepo(t, repo, "checkout", "-q", "main")
			commit := func(rel, when string) {
				writeGitutilFixture(t, repo, rel, "LOCAL\n")
				gitInRepo(t, repo, "add", rel)
				cmd := exec.Command("git", "-C", repo, "commit", "-qm", rel)
				if signer != "" {
					cmd.Args = append(cmd.Args, "-S")
				}
				if when == "" {
					when = time.Now().Format(time.RFC3339)
				}
				cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+when) // safe: git subprocess in temp dir, not ox CLI
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
			}
			commit("other.txt", tc.clean)
			commit("n.txt", tc.conflicting)
			_, err := RunGit(context.Background(), repo, "rebase", "-q", "up")
			require.Error(t, err)

			// a signed commit then prints its check into the output ox parses
			gitInRepo(t, repo, "config", "log.showSignature", "true")
			err = ResolveRebaseSettingAside(context.Background(), repo, nil, nil, time.Hour)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Empty(t, gitInRepo(t, repo, "for-each-ref", "refs/ox-backup/"), "a ref per retry would pile up")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, strings.TrimSpace(theirs), gitInRepo(t, repo, "show", "HEAD:n.txt"), "upstream's version stands")
			assert.Equal(t, "LOCAL\n", setAsideCopy(t, repo, "n.txt"))
		})
	}
}

// Failure prevented: a pull puts back, and the next commit publishes, work that
// a person stashed by hand while the pull ran.
func TestWatchAutostash_LeavesAPersonsStashAlone(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	putBack := WatchAutostash(context.Background(), repo, slog.New(slog.DiscardHandler))
	writeGitutilFixture(t, repo, "private.txt", "not yet\n")
	gitInRepo(t, repo, "add", ".")
	gitInRepo(t, repo, "stash", "push", "-q")
	putBack()
	assert.NoFileExists(t, filepath.Join(repo, "private.txt"))
	assert.NotEmpty(t, gitInRepo(t, repo, "stash", "list"))
}

// Failure prevented: a clone its owner moved and linked back to never settling a
// conflict in a top-level file.
func TestResolveAutostashConflicts_SymlinkedClone(t *testing.T) {
	t.Parallel()
	real := newManagedClone(t)
	repo := filepath.Join(t.TempDir(), "linked")
	symlinkOrSkip(t, real, repo)
	addCommit(t, repo, "n.txt", "base\n", "base")
	writeGitutilFixture(t, repo, "n.txt", "LOCAL\n")
	gitInRepo(t, repo, "stash", "push", "-q", "-m", "autostash")
	addCommit(t, repo, "n.txt", "upstream\n", "upstream")
	_, err := RunGit(context.Background(), repo, "stash", "apply")
	require.Error(t, err)

	_, err = ResolveAutostashConflicts(context.Background(), repo, nil, nil)

	require.NoError(t, err)
	assert.Equal(t, "upstream\n", string(mustRead(t, filepath.Join(repo, "n.txt"))))
	assert.Equal(t, "LOCAL\n", setAsideCopy(t, repo, "n.txt"))
}

// stoppedRebase returns a clone stopped on a conflict in n.txt, with a dirty
// tracked file the rebase autostashed.
func stoppedRebase(t *testing.T) string {
	t.Helper()
	repo := newManagedClone(t)
	addCommit(t, repo, "n.txt", "base\n", "base")
	addCommit(t, repo, "dirty.txt", "base\n", "base")
	gitInRepo(t, repo, "checkout", "-q", "-b", "up")
	addCommit(t, repo, "n.txt", "upstream\n", "upstream")
	gitInRepo(t, repo, "checkout", "-q", "main")
	addCommit(t, repo, "n.txt", "LOCAL\n", "local")
	writeGitutilFixture(t, repo, "dirty.txt", "UNCOMMITTED\n")
	_, err := RunGit(context.Background(), repo, "rebase", "-q", "--autostash", "up")
	require.Error(t, err)
	require.True(t, IsRebaseInProgress(repo))
	return repo
}

// Git applies a rebase's autostash when the rebase ends, which for a conflict is
// long after the pull returned. Failure prevented: changes parked at that point
// stay in the stash list and nothing ever puts them back.
func TestRebaseEnd_PutsBackAnAutostashGitParked(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(repo string) error{
		"settled": func(repo string) error {
			return ResolveRebaseSettingAside(context.Background(), repo, nil, nil, 0)
		},
		"aborted": func(repo string) error {
			return AuditAndAbort(context.Background(), repo, AuditOpRebase, "test", slog.New(slog.DiscardHandler))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := stoppedRebase(t)
			// git refuses the autostash over an untracked file it also holds
			stash := strings.TrimSpace(string(mustRead(t, filepath.Join(repo, ".git", "rebase-merge", "autostash"))))
			tree := gitInRepo(t, repo, "rev-parse", stash+"^{tree}")
			blob := gitInRepo(t, repo, "rev-parse", stash+":dirty.txt")
			index := filepath.Join(t.TempDir(), "index")
			plumb := func(args ...string) string {
				cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
				cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index) // safe: git subprocess in temp dir, not ox CLI
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				return strings.TrimSpace(string(out))
			}
			plumb("read-tree", tree)
			plumb("update-index", "--add", "--cacheinfo", "100644,"+blob+",added.txt")
			blocked := plumb("commit-tree", plumb("write-tree"), "-p", stash+"^1", "-p", stash+"^2", "-m", "autostash")
			writeGitutilFixture(t, repo, ".git/rebase-merge/autostash", blocked+"\n")
			writeGitutilFixture(t, repo, "added.txt", "newer\n")

			require.NoError(t, end(repo))

			require.False(t, IsRebaseInProgress(repo))
			require.NotEmpty(t, gitInRepo(t, repo, "stash", "list"), "fixture: git must have parked the autostash")
			assert.Equal(t, "UNCOMMITTED\n", string(mustRead(t, filepath.Join(repo, "dirty.txt"))))
			assert.Equal(t, "newer\n", string(mustRead(t, filepath.Join(repo, "added.txt"))))
		})
	}
}

// Failure prevented: an edit made while the rebase was stopped is overwritten
// along with git's conflict markers.
func TestResolveRebaseSettingAside_KeepsAnEditMadeMeanwhile(t *testing.T) {
	t.Parallel()
	for _, edited := range []bool{false, true} {
		t.Run(fmt.Sprintf("edited=%v", edited), func(t *testing.T) {
			t.Parallel()
			repo := stoppedRebase(t)
			if edited {
				writeGitutilFixture(t, repo, "n.txt", "HAND EDIT\n")
				later := time.Now().Add(time.Minute)
				require.NoError(t, os.Chtimes(filepath.Join(repo, "n.txt"), later, later))
			}
			require.NoError(t, ResolveRebaseSettingAside(context.Background(), repo, nil, nil, 0))
			assert.Equal(t, "LOCAL\n", setAsideCopy(t, repo, "n.txt"), "ListSetAside sorts conflict before edited")
			want := ""
			if edited {
				want = "HAND EDIT\n"
			}
			dirs, err := filepath.Glob(filepath.Join(repo, filepath.FromSlash(SetAsideDir), "*-edited-*"))
			require.NoError(t, err)
			got := ""
			for _, dir := range dirs {
				got += string(mustRead(t, filepath.Join(dir, "n.txt")))
			}
			assert.Equal(t, want, got)
		})
	}
}

// One blocked file sends the rest of a parked entry through restoreUnblocked.
func TestRestoreUnblocked_TrackedFiles(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	git := func(args ...string) { gitInRepo(t, repo, args...) }
	writeGitutilFixture(t, repo, "run.sh", "base\n")
	require.NoError(t, os.Chmod(filepath.Join(repo, "run.sh"), 0o755))
	writeGitutilFixture(t, repo, "reverted.txt", "first\n\n\n\n\nlast\n")
	writeGitutilFixture(t, repo, "staged.txt", "base\n")
	git("add", ".")
	git("commit", "-qm", "base")
	writeGitutilFixture(t, repo, "run.sh", "parked\n")
	writeGitutilFixture(t, repo, "reverted.txt", "first\n\n\n\n\nparked\n")
	writeGitutilFixture(t, repo, "staged.txt", "parked\n")
	git("stash", "push", "-q", "-m", "autostash")
	sha := gitInRepo(t, repo, "rev-parse", "refs/stash")
	addCommit(t, repo, "reverted.txt", "team\n\n\n\n\nlast\n", "upstream edit")
	writeGitutilFixture(t, repo, "reverted.txt", "first\n\n\n\n\nlast\n") // put back by hand
	writeGitutilFixture(t, repo, "staged.txt", "mine\n")
	git("add", "staged.txt")
	writeGitutilFixture(t, repo, "staged.txt", "base\n")

	left, err := restoreUnblocked(context.Background(), repo, sha)

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"reverted.txt", "staged.txt"}, left)
	assert.Equal(t, "first\n\n\n\n\nlast\n", string(mustRead(t, filepath.Join(repo, "reverted.txt"))), "a deliberate revert must stand")
	assert.Equal(t, "base\n", string(mustRead(t, filepath.Join(repo, "staged.txt"))))
	assert.Equal(t, "parked\n", string(mustRead(t, filepath.Join(repo, "run.sh"))))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(repo, "run.sh"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "the script must stay executable")
	}
}

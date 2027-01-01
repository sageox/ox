package gitutil

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func repairForTest(t *testing.T, repo string) []string {
	t.Helper()
	repaired, err := RepairClone(context.Background(), repo, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	return repaired
}

// newManagedClone is a clone as ox makes them: main, tracking origin/main.
func newManagedClone(t *testing.T) string {
	t.Helper()
	repo, _ := initBareRemoteRepo(t)
	gitInRepo(t, repo, "branch", "-M", "main")
	gitInRepo(t, repo, "push", "-q", "-u", "origin", "main")
	return repo
}

func makeOld(t *testing.T, paths ...string) {
	t.Helper()
	old := time.Now().Add(-2 * AbandonedLockAge)
	for _, p := range paths {
		require.NoError(t, os.Chtimes(p, old, old))
	}
}

// RepairClone runs before every pull and push, so on a working clone it must
// change nothing: not a ref, not the index, not a staged or dirty file.
func TestRepairClone_LeavesAWorkingCloneAlone(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	addCommit(t, repo, "a.txt", "a\n", "unpushed")
	writeGitutilFixture(t, repo, "staged.txt", "staged\n")
	gitInRepo(t, repo, "add", "staged.txt")
	writeGitutilFixture(t, repo, "a.txt", "dirty\n")
	index := mustRead(t, filepath.Join(repo, ".git", "index"))
	refs := gitInRepo(t, repo, "for-each-ref")

	assert.Empty(t, repairForTest(t, repo))

	assert.Equal(t, index, mustRead(t, filepath.Join(repo, ".git", "index")))
	assert.Equal(t, refs, gitInRepo(t, repo, "for-each-ref"))
	assert.Equal(t, "dirty\n", string(mustRead(t, filepath.Join(repo, "a.txt"))))
}

func TestRepairClone_IgnoresAPathThatIsNotAClone(t *testing.T) {
	t.Parallel()
	assert.Empty(t, repairForTest(t, t.TempDir()))
}

// What looks abandoned may be somebody working right now. Failure prevented:
// ox deletes a live git's lock, or aborts a merge a person is resolving.
func TestRepairClone_LeavesFreshStateAlone(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(t *testing.T, repo string) (marker string){
		"lock": func(t *testing.T, repo string) string {
			writeGitutilFixture(t, repo, ".git/packed-refs.lock", "")
			return ".git/packed-refs.lock"
		},
		"ref lock": func(t *testing.T, repo string) string {
			writeGitutilFixture(t, repo, ".git/refs/heads/main.lock", "")
			return ".git/refs/heads/main.lock"
		},
		"merge": func(t *testing.T, repo string) string {
			writeGitutilFixture(t, repo, ".git/MERGE_HEAD", gitInRepo(t, repo, "rev-parse", "HEAD")+"\n")
			return ".git/MERGE_HEAD"
		},
		// the merge began long ago, but something was staged just now
		"old merge still being resolved": func(t *testing.T, repo string) string {
			writeGitutilFixture(t, repo, ".git/MERGE_HEAD", gitInRepo(t, repo, "rev-parse", "HEAD")+"\n")
			makeOld(t, filepath.Join(repo, ".git", "MERGE_HEAD"))
			writeGitutilFixture(t, repo, "resolving.txt", "x\n")
			gitInRepo(t, repo, "add", "resolving.txt")
			return ".git/MERGE_HEAD"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := newManagedClone(t)
			marker := setup(t, repo)
			assert.Empty(t, repairForTest(t, repo))
			assert.FileExists(t, filepath.Join(repo, marker))
		})
	}
}

// A lock whose name carries a process ID is RemoveStaleLockFiles' to judge: it
// can ask whether that process is alive, and age alone cannot.
func TestRepairClone_SweepsOnlyOldUnownedLocks(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	lock := filepath.Join(repo, ".git", "packed-refs.lock")
	refLock := filepath.Join(repo, ".git", "refs", "heads", "main.lock")
	for _, p := range []string{lock, refLock} {
		require.NoError(t, os.WriteFile(p, nil, 0o644))
		makeOld(t, p)
	}
	assert.Equal(t, []string{"abandoned_locks"}, repairForTest(t, repo))
	assert.NoFileExists(t, lock)
	assert.NoFileExists(t, refLock)
}

// A rebuilt index must respect the sparse checkout. Failure prevented: every
// file outside it looks deleted, and the next commit deletes them for the team.
func TestRepairClone_RebuiltIndexKeepsSparseFilesUndeleted(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	addCommit(t, repo, "in.txt", "in\n", "in")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "out"), 0o755))
	addCommit(t, repo, "out/far.txt", "far\n", "out")
	gitInRepo(t, repo, "sparse-checkout", "set", "--no-cone", "/*", "!/out/")
	require.NoFileExists(t, filepath.Join(repo, "out", "far.txt"))
	writeGitutilFixture(t, repo, "in.txt", "local edit\n")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "index"), []byte("DIRC garbage"), 0o644))

	assert.Equal(t, []string{"unreadable_index"}, repairForTest(t, repo))

	assert.Equal(t, "M in.txt", strings.TrimSpace(gitInRepo(t, repo, "status", "--porcelain", "--untracked-files=no")))
	assert.FileExists(t, filepath.Join(repo, ".git", "index.damaged"))
}

// An index that cannot be rebuilt goes back where it was, so the clone is no
// worse off and the next cycle starts from the same state.
func TestRepairClone_PutsTheIndexBackWhenRebuildFails(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	gitInRepo(t, repo, "init", "-b", "main") // no commit: nothing to read from
	index := filepath.Join(repo, ".git", "index")
	require.NoError(t, os.WriteFile(index, []byte("garbage"), 0o644))

	_, err := RepairClone(context.Background(), repo, slog.New(slog.DiscardHandler))
	require.ErrorContains(t, err, "unreadable_index")
	assert.Equal(t, "garbage", string(mustRead(t, index)))
}

func TestRepairClone_RestoresAnEmptyRef(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	addCommit(t, repo, "a.txt", "a\n", "unpushed")
	head := gitInRepo(t, repo, "rev-parse", "HEAD")
	ref := filepath.Join(repo, ".git", "refs", "heads", "main")
	require.NoError(t, os.WriteFile(ref, make([]byte, 41), 0o644))
	// a ref with no history anywhere holds nothing and only blocks fetches
	orphan := filepath.Join(repo, ".git", "refs", "remotes", "origin", "gone")
	require.NoError(t, os.MkdirAll(filepath.Dir(orphan), 0o755))
	require.NoError(t, os.WriteFile(orphan, nil, 0o644))

	assert.Equal(t, []string{"empty_refs"}, repairForTest(t, repo))
	assert.Equal(t, head, gitInRepo(t, repo, "rev-parse", "HEAD"), "the unpushed commit must be back")
	assert.NoFileExists(t, orphan)
}

// Ending an abandoned cherry-pick must keep both the commits already picked and
// what was resolved by hand so far.
func TestRepairClone_EndsAnAbandonedCherryPick(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	addCommit(t, repo, "n.txt", "base\n", "base")
	gitInRepo(t, repo, "checkout", "-q", "-b", "other")
	addCommit(t, repo, "n.txt", "other\n", "other")
	gitInRepo(t, repo, "checkout", "-q", "main")
	addCommit(t, repo, "n.txt", "main\n", "main")
	head := gitInRepo(t, repo, "rev-parse", "HEAD")
	_, err := RunGit(context.Background(), repo, "cherry-pick", "other")
	require.Error(t, err, "fixture must conflict")
	writeGitutilFixture(t, repo, "n.txt", "half resolved\n")
	makeOld(t, filepath.Join(repo, ".git", "CHERRY_PICK_HEAD"), filepath.Join(repo, ".git", "index"))

	assert.Equal(t, []string{"abandoned_operation"}, repairForTest(t, repo))

	assert.Equal(t, head, gitInRepo(t, repo, "rev-parse", "HEAD"))
	assert.Empty(t, gitInRepo(t, repo, "ls-files", "--unmerged"))
	assert.NoFileExists(t, filepath.Join(repo, ".git", "CHERRY_PICK_HEAD"))
	assert.Equal(t, "half resolved\n", setAsideCopy(t, repo, "n.txt"))
}

// Commits made off the branch that conflict with it cannot be merged by ox.
// They must stay reachable by name, and HEAD must still return to the branch.
func TestRepairClone_ConflictingDetachedCommitsStayOnARescueBranch(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	addCommit(t, repo, "n.txt", "base\n", "base")
	gitInRepo(t, repo, "checkout", "-q", "--detach")
	addCommit(t, repo, "n.txt", "detached\n", "detached")
	lost := gitInRepo(t, repo, "rev-parse", "HEAD")
	gitInRepo(t, repo, "checkout", "-q", "main")
	addCommit(t, repo, "n.txt", "main\n", "main")
	gitInRepo(t, repo, "checkout", "-q", lost)

	assert.Equal(t, []string{"head_off_branch"}, repairForTest(t, repo))

	assert.Equal(t, "main", gitInRepo(t, repo, "symbolic-ref", "--short", "HEAD"))
	assert.Empty(t, gitInRepo(t, repo, "status", "--porcelain"))
	assert.Contains(t, gitInRepo(t, repo, "branch", "--contains", lost), rescueBranchPrefix)
}

// A branch with its own upstream is somebody's deliberate choice.
func TestRepairClone_LeavesATrackedBranchCheckedOut(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	gitInRepo(t, repo, "checkout", "-q", "-b", "feature", "--track", "origin/main")
	assert.Empty(t, repairForTest(t, repo))
	assert.Equal(t, "feature", gitInRepo(t, repo, "symbolic-ref", "--short", "HEAD"))
}

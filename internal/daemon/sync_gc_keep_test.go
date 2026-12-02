package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GC must never delete context someone still needs. The checkout a reclone
// replaces is removed only once the new checkout holds everything it held.

// TestGCUnpreservedPaths: what GC checks before it deletes a previous
// checkout. Failure prevented: content that lives only in the old checkout is
// reported safe to delete, or content the new checkout already holds keeps the
// old one forever.
func TestGCUnpreservedPaths(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git repositories")
	}
	bare, old := gcInitBareAndClone(t, t.TempDir())
	write := func(dir, name, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	for _, name := range []string{"a.md", "b.md", "gone.md", "upstream.md"} {
		write(old, name, "v1\n")
	}
	gitInDir(t, old, "add", ".")
	gitInDir(t, old, "commit", "-q", "-m", "seed")
	gitInDir(t, old, "push", "-q", "origin", "HEAD:main")
	live := filepath.Join(t.TempDir(), "live")
	require.NoError(t, exec.Command("git", "clone", "-q", bare, live).Run())
	gitConfig(t, live)

	// upstream moves on: the new checkout has it, the old one only fetched it
	other := filepath.Join(t.TempDir(), "other")
	require.NoError(t, exec.Command("git", "clone", "-q", bare, other).Run())
	gitConfig(t, other)
	write(other, "upstream.md", "v2\n")
	gitInDir(t, other, "commit", "-q", "-am", "upstream change")
	gitInDir(t, other, "push", "-q", "origin", "HEAD:main")
	gitInDir(t, live, "pull", "-q")
	gitInDir(t, old, "fetch", "-q")

	write(old, "a.md", "local\n") // carried: the same edit is in the new checkout
	write(live, "a.md", "local\n")
	write(old, "b.md", "only in old\n")
	write(old, "notes.txt", "copied\n") // carried: untracked, copied across
	write(live, "notes.txt", "copied\n")
	write(old, "late.txt", "written after the capture\n")
	write(old, "committed.md", "unpushed\n")
	gitInDir(t, old, "add", "committed.md")
	gitInDir(t, old, "commit", "-q", "-m", "unpushed work")
	require.NoError(t, os.Remove(filepath.Join(old, "gone.md"))) // nothing left to keep
	write(old, ".sageox/cache/raw.jsonl", "{}\n")                // carried by rename
	write(old, "upstream.md", "v1\n")                            // unchanged; behind its upstream

	paths, err := gcUnpreservedPaths(t.Context(), old, live)

	require.NoError(t, err)
	assert.Equal(t, []string{"b.md", "committed.md", "late.txt"}, paths)

	_, err = gcUnpreservedPaths(t.Context(), t.TempDir(), live)
	assert.Error(t, err, "a copy that is not a checkout cannot be checked")
}

// gcLedgerFixture is a Ledger remote holding sessions/ and a clone of it.
func gcLedgerFixture(t *testing.T) (bare, clone string) {
	t.Helper()
	tmp := t.TempDir()
	bare = filepath.Join(tmp, "ledger.bare")
	seed := filepath.Join(tmp, "seed")
	require.NoError(t, exec.Command("git", "init", "-q", "--bare", "--initial-branch=main", bare).Run())
	require.NoError(t, exec.Command("git", "clone", "-q", bare, seed).Run())
	gitConfig(t, seed)
	require.NoError(t, os.MkdirAll(filepath.Join(seed, "sessions"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seed, "sessions", ".gitkeep"), nil, 0o644))
	gitInDir(t, seed, "add", ".")
	gitInDir(t, seed, "commit", "-q", "-m", "initial ledger")
	gitInDir(t, seed, "push", "-q", "origin", "HEAD:main")
	clone = filepath.Join(tmp, "ledger")
	require.NoError(t, exec.Command("git", "clone", "-q", "file://"+bare, clone).Run())
	gitConfig(t, clone)
	return bare, clone
}

// TestGC_KeepsThePreviousCheckoutWhileItHoldsWorkTheNewOneLacks: a write that
// lands in the checkout after GC captured local state ends up in the replaced
// checkout only. Failure prevented: GC deleted that checkout right after the
// swap, losing the write with no error: a session commit whose push failed
// while the clone ran, an import, a hand edit.
func TestGC_KeepsThePreviousCheckoutWhileItHoldsWorkTheNewOneLacks(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real clones")
	}
	for name, setup := range map[string]func(t *testing.T) (*SyncScheduler, WorkspaceState, string){
		"team context": func(t *testing.T) (*SyncScheduler, WorkspaceState, string) {
			bare, clone, s := setupClonedTeamContext(t, "version 1\ninclude .sageox/\ninclude SOUL.md\n", nil)
			return s, WorkspaceState{ID: "team-keep", Type: WorkspaceTypeTeamContext, TeamName: "keep",
				Path: clone, CloneURL: "file://" + bare, Exists: true}, "keep"
		},
		"ledger": func(t *testing.T) (*SyncScheduler, WorkspaceState, string) {
			isolateCredentials(t)
			bare, clone := gcLedgerFixture(t)
			return newTestScheduler(setupProjectWithConfig(t, "")), WorkspaceState{ID: "ledger", Type: WorkspaceTypeLedger,
				Path: clone, CloneURL: "file://" + bare, Exists: true}, "ledger"
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, ws, repo := setup(t)
			s.SetIssueTracker(NewIssueTracker())
			late := filepath.Join("sessions", "late", "meta.json")
			s.gcSwapWindowTestHook = func() {
				require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(ws.Path, late)), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(ws.Path, late), []byte("written while GC ran"), 0o644))
			}

			require.Equal(t, gcSuccess, s.runBlueGreenGC(t.Context(), ws))

			assert.NoFileExists(t, filepath.Join(ws.Path, late), "the new checkout never saw the write")
			data, err := os.ReadFile(filepath.Join(ws.Path+".old", late))
			require.NoError(t, err, "the previous checkout must be kept with the write in it")
			assert.Equal(t, "written while GC ran", string(data))
			issue, raised := s.issues.GetIssue(IssueTypeGCKeptPreviousCheckout, repo)
			require.True(t, raised)
			assert.True(t, issue.RequiresConfirm)
			assert.Contains(t, issue.Summary, late)
		})
	}
}

// TestGC_KeepsALeftoverPreviousCheckoutUntilTheNewOneHoldsItsWork: a crash
// after a swap can leave the replaced checkout behind. Failure prevented: the
// next GC deleted it to make room, with whatever work only it held.
func TestGC_KeepsALeftoverPreviousCheckoutUntilTheNewOneHoldsItsWork(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	bare, clone, s := setupClonedTeamContext(t, "version 1\ninclude .sageox/\ninclude SOUL.md\n", nil)
	var logs *lockedBuffer
	s.logger, logs = captureLogger()
	s.SetIssueTracker(NewIssueTracker())
	// the interrupted GC pushed the clone's own commit, swapped, then crashed
	gitInDir(t, clone, "push", "-q", "origin", "HEAD:main")
	require.NoError(t, os.Rename(clone, clone+".old"))
	require.NoError(t, exec.Command("git", "clone", "-q", "file://"+bare, clone).Run())
	require.NoError(t, os.WriteFile(filepath.Join(clone+".old", "notes.md"), []byte("mine"), 0o644))
	ws := WorkspaceState{ID: "team-left", Type: WorkspaceTypeTeamContext, TeamName: "left",
		Path: clone, CloneURL: "file://" + bare, Exists: true}

	assert.Equal(t, gcFailed, s.runBlueGreenGC(t.Context(), ws))
	assert.FileExists(t, filepath.Join(clone+".old", "notes.md"))
	assert.NotContains(t, logs.String(), "gc: starting reclone", "no reclone while it is kept")
	_, raised := s.issues.GetIssue(IssueTypeGCKeptPreviousCheckout, "left")
	require.True(t, raised)

	// once the new checkout holds the work too, GC removes the copy and goes ahead
	require.NoError(t, os.WriteFile(filepath.Join(clone, "notes.md"), []byte("mine"), 0o644))
	assert.Equal(t, gcSuccess, s.runBlueGreenGC(t.Context(), ws))
	assert.NoDirExists(t, clone+".old")
	_, raised = s.issues.GetIssue(IssueTypeGCKeptPreviousCheckout, "left")
	assert.False(t, raised)
	assert.Contains(t, logs.String(), "gc: reclone complete")
}

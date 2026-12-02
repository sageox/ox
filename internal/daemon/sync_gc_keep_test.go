package daemon

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/gitutil"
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
	for _, name := range []string{"a.md", "b.md", "gone.md", "dropped.md", "upstream.md", "keep.log", "script.sh"} {
		write(old, name, "v1\n")
	}
	write(old, "merged.md", "top\nmiddle\nbottom\n")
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

	// the local edits GC captured, and the new checkout after restoring them
	write(old, "a.md", "local\n")
	write(old, "merged.md", "LOCAL top\nmiddle\nbottom\n")
	gitInDir(t, old, "rm", "-q", "--cached", "keep.log") // untracked from git, left on disk...
	write(old, ".gitignore", "*.log\n")                  // ...and ignored, so nothing backs it up
	require.NoError(t, os.Remove(filepath.Join(old, "dropped.md")))
	base, err := gitutil.RunGit(t.Context(), old, "rev-parse", "HEAD")
	require.NoError(t, err)
	patch := filepath.Join(t.TempDir(), "patch")
	_, err = gcTestScheduler(t).gcCaptureDiff(t.Context(), old, patch, strings.TrimSpace(base))
	require.NoError(t, err)
	captured := gcCapture{head: strings.TrimSpace(base), base: strings.TrimSpace(base), patchHash: fileSHA256(patch)}
	write(live, "a.md", "local\n")
	write(live, "merged.md", "LOCAL top\nmiddle\nbottom\nUPSTREAM\n") // merged with an upstream edit
	write(live, ".gitignore", "*.log\n")
	require.NoError(t, os.Remove(filepath.Join(live, "keep.log")))   // the patch deletes it
	require.NoError(t, os.Remove(filepath.Join(live, "dropped.md"))) // and this one

	paths, err := gcUnpreservedPaths(t.Context(), old, live, captured)
	require.NoError(t, err)
	assert.Equal(t, []string{"keep.log"}, paths,
		"the merged file was carried by the patch; the deleted one's bytes only survive on disk in the old checkout")

	// what happened in the old checkout after the capture
	write(old, "b.md", "only in old\n")
	write(old, "notes.txt", "copied\n") // carried: untracked, copied across
	write(live, "notes.txt", "copied\n")
	write(old, "tool.sh", "#!/bin/sh\n") // untracked, so nothing else records its mode:
	write(live, "tool.sh", "#!/bin/sh\n")
	require.NoError(t, os.Chmod(filepath.Join(old, "tool.sh"), 0o750))
	require.NoError(t, os.Chmod(filepath.Join(live, "tool.sh"), 0o700)) // the group lost execute
	require.NoError(t, os.Chmod(filepath.Join(old, "a.md"), 0o744))     // tracked: git records only the owner's bit,
	require.NoError(t, os.Chmod(filepath.Join(live, "a.md"), 0o755))    // so a different umask loses nothing
	write(old, "late.txt", "written after the capture\n")
	write(old, "committed.md", "unpushed\n")
	gitInDir(t, old, "add", "committed.md")
	gitInDir(t, old, "commit", "-q", "-m", "unpushed work")
	require.NoError(t, os.Remove(filepath.Join(old, "gone.md"))) // deleted after the capture; the new checkout still has it
	write(old, ".sageox/cache/raw.jsonl", "{}\n")                // carried by rename
	write(old, "upstream.md", "v1\n")                            // unchanged; behind its upstream
	require.NoError(t, os.Chmod(filepath.Join(old, "script.sh"), 0o755))
	write(old, "vanished.md", "only in a commit\n") // committed, then gone from the worktree
	gitInDir(t, old, "add", "vanished.md")
	gitInDir(t, old, "commit", "-q", "-m", "work whose file is then deleted")
	require.NoError(t, os.Remove(filepath.Join(old, "vanished.md")))
	newCommits, err := gitutil.RunGit(t.Context(), old, "rev-list", captured.head+"..HEAD")
	require.NoError(t, err)

	paths, err = gcUnpreservedPaths(t.Context(), old, live, captured)
	require.NoError(t, err)
	want := []string{"b.md", "committed.md", "gone.md", "keep.log", "late.txt", "merged.md", "script.sh", "tool.sh"}
	for _, sha := range strings.Fields(newCommits) {
		want = append(want, "unpushed commit "+sha[:12])
	}
	slices.Sort(want)
	assert.Equal(t, want, paths,
		"once the old checkout changed after the capture, the patch no longer describes it: every file is compared byte for byte, and a new commit is kept even where its file is gone")

	_, err = gcUnpreservedPaths(t.Context(), t.TempDir(), live, gcCapture{})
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

// TestGCRestoreUntracked_MovesFilesBack: restoring untracked files moves them
// out of the backup. Failure prevented: copying them made a third copy while
// the previous checkout was still kept, which a small disk could not hold, and
// a backup kept for one failed file still held every restored one for a later
// pass to copy over newer edits.
// TestTeamContextGC_AKeptCheckoutWaitsForTheNormalTriggers: a previous
// checkout GC kept on purpose finished its swap. Failure prevented: every
// check took it for an interrupted swap, skipped the backoff and checked it
// again; a daemon restart dropped its issue until the next GC; and the issue
// stayed up after a person deleted the copy.
func TestTeamContextGC_AKeptCheckoutWaitsForTheNormalTriggers(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	for name, deleted := range map[string][]string{
		"person deletes the copy":            {".old"},
		"person deletes the copy and marker": {".old", ".gc-kept"},
	} {
		t.Run(name, func(t *testing.T) {
			bare, clone, s, logs := gcSpaceTestScheduler(t)
			gitInDir(t, bare, "config", "uploadpack.allowfilter", "true") // a partial reclone, as from the real server
			registry := s.WorkspaceRegistry()
			registry.mu.Lock()
			registry.workspaces["team-space"].Path += string(filepath.Separator) // marker paths must not inherit it
			registry.mu.Unlock()
			gitInDir(t, clone, "push", "-q", "origin", "HEAD:main")
			s.gcSwapWindowTestHook = func() {
				require.NoError(t, os.WriteFile(filepath.Join(clone, "late.md"), []byte("written while GC ran"), 0o644))
			}
			awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))
			require.FileExists(t, filepath.Join(clone+".old", "late.md"), "the first check keeps the previous checkout")
			s.gcSwapWindowTestHook = nil

			s.SetIssueTracker(NewIssueTracker()) // a daemon restart empties the tracker
			awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))
			assert.Equal(t, 1, strings.Count(logs.String(), "gc: keeping the previous checkout"),
				"a GC that just ran is not due again because it kept a checkout")
			issue, raised := s.issues.GetIssue(IssueTypeGCKeptPreviousCheckout, "space")
			require.True(t, raised, "the issue outlives a daemon restart")
			assert.Contains(t, issue.Summary, "late.md")

			for _, suffix := range deleted {
				require.NoError(t, os.RemoveAll(clone+suffix))
			}
			awaitStartupCompletion(t, s.checkAndRunGC(t.Context()))
			_, raised = s.issues.GetIssue(IssueTypeGCKeptPreviousCheckout, "space")
			assert.False(t, raised, "the issue goes with the copy, at the next check")
			assert.NoFileExists(t, clone+".gc-kept")
		})
	}
}

// TestGC_KeepsItsRecordWhenTheMarkerCannotBeCreated: a full disk can refuse to
// create the kept marker; HFS+ does, yet still renames a file. Failure
// prevented: with no marker, the next check recovered the kept checkout as an
// interrupted swap, and a daemon restart dropped its issue.
func TestGC_KeepsItsRecordWhenTheMarkerCannotBeCreated(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	bare, clone, s := setupClonedTeamContext(t, "version 1\ninclude .sageox/\ninclude SOUL.md\n", nil)
	s.SetIssueTracker(NewIssueTracker())
	gitInDir(t, clone, "push", "-q", "origin", "HEAD:main")
	// creating the marker fails: the write would land in a directory that does not exist
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "missing", "marker"), clone+".gc-kept"))
	s.gcSwapWindowTestHook = func() {
		require.NoError(t, os.WriteFile(filepath.Join(clone, "late.md"), []byte("written while GC ran"), 0o644))
	}
	ws := WorkspaceState{ID: "team-nomark", Type: WorkspaceTypeTeamContext, TeamName: "nomark",
		Path: clone, CloneURL: "file://" + bare, Exists: true}

	require.Equal(t, gcSuccess, s.runBlueGreenGC(t.Context(), ws))

	info, err := os.Lstat(clone + ".gc-kept")
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), "the swap marker became the kept marker")
	s.SetIssueTracker(NewIssueTracker()) // a daemon restart empties the tracker
	s.reportKeptCheckout(ws)
	issue, raised := s.issues.GetIssue(IssueTypeGCKeptPreviousCheckout, "nomark")
	require.True(t, raised, "the kept checkout is still reported")
	assert.Contains(t, issue.Summary, clone+".old")
}

// TestGC_ABothFailedMarkerLeavesNothingToReplay: a disk full enough to refuse
// both creating the kept marker and renaming the swap marker leaves .old
// looking like an interrupted swap. Failure prevented: once space returned,
// recovery replayed the restore's leftover diff over the live checkout, failed
// there at every check, and never reported the kept checkout again.
func TestGC_ABothFailedMarkerLeavesNothingToReplay(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	bare, clone, s := teamContextWithUpstreamEdit(t, func(work string) {
		require.NoError(t, os.WriteFile(filepath.Join(work, "notes", "guide.md"), []byte("1 upstream\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"), 0o644))
	})
	require.NoError(t, os.WriteFile(filepath.Join(clone, "notes", "guide.md"), []byte("1 local\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"), 0o644))
	ws := WorkspaceState{ID: "team-both", Type: WorkspaceTypeTeamContext, TeamName: "both",
		Path: clone, CloneURL: "file://" + bare, Exists: true}
	require.Equal(t, gcSuccess, s.runBlueGreenGC(t.Context(), ws))
	require.DirExists(t, clone+".old", "the local edit conflicts with upstream, so .old is kept")
	require.FileExists(t, clone+".gc-diff", "the restore leaves its copy of the edit")

	// both fail: the marker cannot be created, and no swap marker is left to rename
	require.NoError(t, os.Remove(clone+".gc-kept"))
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "missing", "marker"), clone+".gc-kept"))
	s.markKeptCheckout(ws, "kept")
	assert.NoFileExists(t, clone+".gc-diff", "the leftover copy goes")
	data, err := os.ReadFile(filepath.Join(clone+".old", "notes", "guide.md"))
	require.NoError(t, err)
	assert.Equal(t, "1 local\n2\n3\n4\n5\n6\n7\n8\n9\n10\n", string(data), ".old still holds the edit")

	// space returns, and the daemon restarts
	require.NoError(t, os.Remove(clone+".gc-kept"))
	live, err := os.ReadFile(filepath.Join(clone, "notes", "guide.md"))
	require.NoError(t, err)
	s.SetIssueTracker(NewIssueTracker())
	assert.Equal(t, gcFailed, s.runBlueGreenGC(t.Context(), ws), "GC keeps .old again")
	after, err := os.ReadFile(filepath.Join(clone, "notes", "guide.md"))
	require.NoError(t, err)
	assert.Equal(t, string(live), string(after), "nothing was replayed over the live checkout")
	assert.FileExists(t, clone+".gc-kept")
	_, raised := s.issues.GetIssue(IssueTypeGCKeptPreviousCheckout, "both")
	assert.True(t, raised, "the kept checkout is reported again")
}

func TestGCRestoreUntracked_MovesFilesBack(t *testing.T) {
	repo, backup := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(backup, "notes.md"), []byte("mine"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(backup, "draft.md"), []byte("draft"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(repo, "draft.md"), 0o755)) // upstream made it a directory

	err := gcTestScheduler(t).gcRestoreUntracked(repo, backup)

	require.Error(t, err)
	data, readErr := os.ReadFile(filepath.Join(repo, "notes.md"))
	require.NoError(t, readErr)
	assert.Equal(t, "mine", string(data))
	assert.NoFileExists(t, filepath.Join(backup, "notes.md"), "a restored file leaves the backup")
	assert.FileExists(t, filepath.Join(backup, "draft.md"), "the file that did not restore stays in the backup")
}

// teamContextWithUpstreamEdit clones a Team Context holding TEAM.md and
// notes/guide.md, makes the clone's own commit upstream as GC would, then
// lets edit change a file upstream.
func teamContextWithUpstreamEdit(t *testing.T, edit func(work string)) (bare, clone string, s *SyncScheduler) {
	t.Helper()
	guide := "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"
	bare, clone, s = setupClonedTeamContext(t, "version 1\ninclude .sageox/\ninclude SOUL.md\ninclude TEAM.md\ninclude notes/\n",
		map[string]string{"notes/guide.md": guide})
	s.SetIssueTracker(NewIssueTracker())
	gitInDir(t, clone, "push", "-q", "origin", "HEAD:main")
	work := filepath.Join(t.TempDir(), "upstream")
	require.NoError(t, exec.Command("git", "clone", "-q", bare, work).Run())
	gitConfig(t, work)
	edit(work)
	gitInDir(t, work, "add", "-A")
	gitInDir(t, work, "commit", "-q", "-m", "upstream edit")
	gitInDir(t, work, "push", "-q", "origin", "HEAD:main")
	return bare, clone, s
}

// TestGC_ACleanMergeWithUpstreamDoesNotKeepThePreviousCheckout: a local edit
// GC restores by merging it with an upstream edit to the same file. Failure
// prevented: the merged file differed from the old copy, so GC kept the whole
// previous checkout and stopped recloning until someone removed it.
func TestGC_ACleanMergeWithUpstreamDoesNotKeepThePreviousCheckout(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	bare, clone, s := teamContextWithUpstreamEdit(t, func(work string) {
		require.NoError(t, os.WriteFile(filepath.Join(work, "notes", "guide.md"), []byte("1\n2\n3\n4\n5\n6\n7\n8\n9\n10 upstream\n"), 0o644))
	})
	require.NoError(t, os.WriteFile(filepath.Join(clone, "notes", "guide.md"), []byte("1 local\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"), 0o644))
	ws := WorkspaceState{ID: "team-merge", Type: WorkspaceTypeTeamContext, TeamName: "merge",
		Path: clone, CloneURL: "file://" + bare, Exists: true}

	require.Equal(t, gcSuccess, s.runBlueGreenGC(t.Context(), ws))

	data, err := os.ReadFile(filepath.Join(clone, "notes", "guide.md"))
	require.NoError(t, err)
	assert.Equal(t, "1 local\n2\n3\n4\n5\n6\n7\n8\n9\n10 upstream\n", string(data), "both edits are in the new checkout")
	assert.NoDirExists(t, clone+".old")
	_, kept := s.issues.GetIssue(IssueTypeGCKeptPreviousCheckout, "merge")
	assert.False(t, kept)
}

// TestGC_KeptPreviousCheckoutIsNotReplayedOverLaterEdits: GC kept the previous
// checkout because an untracked file could not be restored (upstream had made
// its path a directory), and then someone resolved that by hand. Failure
// prevented: the next GC took the kept copy for an interrupted swap and moved
// the old backup over the file they wrote.
func TestGC_KeptPreviousCheckoutIsNotReplayedOverLaterEdits(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	bare, clone, s := teamContextWithUpstreamEdit(t, func(work string) {
		require.NoError(t, os.MkdirAll(filepath.Join(work, "notes", "draft.md"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(work, "notes", "draft.md", "readme"), []byte("upstream"), 0o644))
	})
	draft := filepath.Join("notes", "draft.md")
	require.NoError(t, os.WriteFile(filepath.Join(clone, draft), []byte("old draft"), 0o644))
	ws := WorkspaceState{ID: "team-replay", Type: WorkspaceTypeTeamContext, TeamName: "replay",
		Path: clone, CloneURL: "file://" + bare, Exists: true}

	require.Equal(t, gcSuccess, s.runBlueGreenGC(t.Context(), ws))
	require.DirExists(t, filepath.Join(clone, draft), "the untracked file could not be restored over upstream's directory")
	_, kept := s.issues.GetIssue(IssueTypeGCKeptPreviousCheckout, "replay")
	require.True(t, kept)

	// someone moves upstream's directory aside and writes their own draft
	require.NoError(t, os.RemoveAll(filepath.Join(clone, draft)))
	require.NoError(t, os.WriteFile(filepath.Join(clone, draft), []byte("their draft"), 0o644))
	assert.Equal(t, gcFailed, s.runBlueGreenGC(t.Context(), ws), "kept until the new checkout holds what it held")

	data, err := os.ReadFile(filepath.Join(clone, draft))
	require.NoError(t, err)
	assert.Equal(t, "their draft", string(data))
	old, err := os.ReadFile(filepath.Join(clone+".old", draft))
	require.NoError(t, err)
	assert.Equal(t, "old draft", string(old))
}

// TestGCRestoreUntracked_NeverReplacesAFileTheNewCheckoutHas: an untracked file
// whose path the new checkout now has. Failure prevented: moving it into place
// replaced the team's newly tracked file, even with a symbolic link.
func TestGCRestoreUntracked_NeverReplacesAFileTheNewCheckoutHas(t *testing.T) {
	repo, backup := t.TempDir(), t.TempDir()
	write := func(dir, name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	write(backup, "notes.md", "mine")
	require.NoError(t, os.Symlink("notes.md", filepath.Join(backup, "link.md")))
	write(backup, "same.md", "same")
	write(repo, "notes.md", "upstream")
	write(repo, "link.md", "upstream")
	write(repo, "same.md", "same")

	err := gcTestScheduler(t).gcRestoreUntracked(repo, backup)

	require.Error(t, err)
	for _, name := range []string{"notes.md", "link.md"} {
		data, readErr := os.ReadFile(filepath.Join(repo, name))
		require.NoError(t, readErr)
		assert.Equal(t, "upstream", string(data), "%s: the new checkout's file stays", name)
		_, statErr := os.Lstat(filepath.Join(backup, name))
		assert.NoError(t, statErr, "%s: the local one stays in the backup", name)
	}
	assert.NoFileExists(t, filepath.Join(backup, "same.md"), "an identical file counts as restored")
}

// TestGCRemoveOldCopy_WaitsForAWriterInTheOldCheckout: an ox process that took
// the clone's repo lock before the swap still writes into the renamed
// directory. Failure prevented: GC checked and removed the old checkout while
// that write was in flight, losing it with no issue raised.
// TestMoveNoReplace: restoring an untracked file by exclusive rename, or by
// hard link where the platform or volume has no exclusive rename. Failure
// prevented: a restore overwrites a file the new checkout has, or drops a file
// or link.
func TestMoveNoReplace(t *testing.T) {
	for name, move := range map[string]func(src, dst string) error{"rename": moveNoReplace, "link": linkNoReplace} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src, link, taken := filepath.Join(dir, "src"), filepath.Join(dir, "link"), filepath.Join(dir, "taken")
			require.NoError(t, os.WriteFile(src, []byte("mine"), 0o644))
			require.NoError(t, os.Symlink("src", link))
			require.NoError(t, os.WriteFile(taken, []byte("theirs"), 0o644))

			assert.ErrorIs(t, move(src, taken), fs.ErrExist)
			data, err := os.ReadFile(taken)
			require.NoError(t, err)
			assert.Equal(t, "theirs", string(data), "an existing name is never replaced")
			assert.FileExists(t, src, "a file that did not move stays where it was")

			require.NoError(t, move(src, filepath.Join(dir, "file")))
			data, err = os.ReadFile(filepath.Join(dir, "file"))
			require.NoError(t, err)
			assert.Equal(t, "mine", string(data))
			require.NoError(t, move(link, filepath.Join(dir, "symlink")))
			target, err := os.Readlink(filepath.Join(dir, "symlink"))
			require.NoError(t, err)
			assert.Equal(t, "src", target, "a link moves as a link")
			for _, gone := range []string{src, link} {
				_, err := os.Lstat(gone)
				assert.ErrorIs(t, err, fs.ErrNotExist, "%s: a moved name leaves its old place", filepath.Base(gone))
			}
		})
	}
}

func TestGCRemoveOldCopy_WaitsForAWriterInTheOldCheckout(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	bare, clone, s := setupClonedTeamContext(t, "version 1\ninclude .sageox/\ninclude SOUL.md\n", nil)
	s.SetIssueTracker(NewIssueTracker())
	gitInDir(t, clone, "push", "-q", "origin", "HEAD:main")
	old := clone + ".old"
	require.NoError(t, os.Rename(clone, old))
	require.NoError(t, exec.Command("git", "clone", "-q", "file://"+bare, clone).Run())
	ws := WorkspaceState{ID: "team-writer", Type: WorkspaceTypeTeamContext, TeamName: "writer",
		Path: clone, CloneURL: "file://" + bare, Exists: true}
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- gitutil.WithRepoLock(context.Background(), old, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	removed, started := make(chan bool, 1), make(chan struct{})
	go func() {
		close(started)
		removed <- s.gcRemoveOldCopy(t.Context(), ws, old, gcCapture{})
	}()
	<-started // GC is running; only path setup lies between it and the lock
	require.Never(t, func() bool { return len(removed) > 0 }, 300*time.Millisecond, 10*time.Millisecond,
		"GC checked the old checkout while a writer held it")
	require.NoError(t, os.WriteFile(filepath.Join(old, "late.md"), []byte("the writer's"), 0o644))
	close(release)
	require.NoError(t, <-done)

	assert.False(t, <-removed, "the writer's file is only in the old checkout")
	assert.FileExists(t, filepath.Join(old, "late.md"))
}

// TestHasTeamCoreFile_NeedsAFile: a directory named like a core file is not
// one. Failure prevented: it cleared the incomplete-checkout warning.
func TestHasTeamCoreFile_NeedsAFile(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, "SOUL.md"), 0o755))
	assert.False(t, hasTeamCoreFile(repo))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "TEAM.md"), []byte("# Team"), 0o644))
	assert.True(t, hasTeamCoreFile(repo))
}

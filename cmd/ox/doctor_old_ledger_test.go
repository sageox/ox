package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sageox/ox/internal/ledger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: doctor deleted an old Ledger after looking only at git
// status, and with it sessions never pushed and recordings never uploaded.
func TestRetireOldLedger(t *testing.T) {
	t.Parallel()
	const recording = ".sageox/cache/sessions/2026-09-01T03-00-testuser-OxOld/"
	tests := []struct {
		name      string
		setup     func(t *testing.T, oldPath, newPath string)
		wantKeep  string // empty: the old Ledger is removed
		wantMoved string // file that must end up in the new Ledger
	}{
		{name: "everything is pushed", setup: func(*testing.T, string, string) {}},
		{name: "only rebuildable cache", setup: func(t *testing.T, oldPath, _ string) {
			writeFixtureFile(t, filepath.Join(oldPath, ".sageox/cache/codedb/index"), "x")
			writeFixtureFile(t, filepath.Join(oldPath, ".sageox/cache/sync-state.json"), "{}")
			require.NoError(t, os.MkdirAll(filepath.Join(oldPath, ".sageox/cache/quarantine"), 0o755))
		}},
		{name: "a recording waiting to upload", wantMoved: recording + "raw.jsonl", setup: func(t *testing.T, oldPath, _ string) {
			writeFixtureFile(t, filepath.Join(oldPath, recording+"raw.jsonl"), "precious")
		}},
		{name: "an unpushed commit", wantKeep: "1 commit(s)", setup: func(t *testing.T, oldPath, _ string) {
			writeFixtureFile(t, filepath.Join(oldPath, "sessions/s1/meta.json"), "{}")
			oldLedgerGit(t, oldPath, "add", "sessions")
			oldLedgerGit(t, oldPath, "commit", "-qm", "session")
		}},
		{name: "edits a stopped pull parked", wantKeep: "MERGE_AUTOSTASH", setup: func(t *testing.T, oldPath, _ string) {
			writeFixtureFile(t, filepath.Join(oldPath, ".git", "MERGE_AUTOSTASH"), "0123456789012345678901234567890123456789\n")
		}},
		{name: "a recording of another Ledger", wantKeep: "different remote", setup: func(t *testing.T, oldPath, newPath string) {
			writeFixtureFile(t, filepath.Join(oldPath, recording+"raw.jsonl"), "precious")
			oldLedgerGit(t, newPath, "remote", "set-url", "origin", "https://git.test.sageox.ai/other/ledger.git")
		}},
		{name: "a link where the new recordings go", wantKeep: "not a real directory", setup: func(t *testing.T, oldPath, newPath string) {
			writeFixtureFile(t, filepath.Join(oldPath, recording+"raw.jsonl"), "precious")
			require.NoError(t, os.MkdirAll(filepath.Join(newPath, ".sageox", "cache"), 0o755))
			require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(newPath, ".sageox", "cache", "sessions")))
		}},
		{name: "a plan waiting to be pushed", wantKeep: "work waiting to be sent", setup: func(t *testing.T, oldPath, _ string) {
			writeFixtureFile(t, filepath.Join(oldPath, ledger.PlanPushPendingDir, "p1"), "x")
		}},
		{name: "cache ox cannot rebuild", wantKeep: ".sageox/cache/quarantine", setup: func(t *testing.T, oldPath, _ string) {
			writeFixtureFile(t, filepath.Join(oldPath, ".sageox/cache/quarantine/s1"), "x")
		}},
		{name: "a recording that has not ended", wantKeep: "has not ended", setup: func(t *testing.T, oldPath, _ string) {
			writeFixtureFile(t, filepath.Join(oldPath, recording+".recording.json"), "{}")
		}},
		{name: "a recording of that name in both", wantKeep: "new location also has", setup: func(t *testing.T, oldPath, newPath string) {
			writeFixtureFile(t, filepath.Join(oldPath, recording+"raw.jsonl"), "precious")
			writeFixtureFile(t, filepath.Join(newPath, recording+"raw.jsonl"), "other")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			oldPath, newPath := oldAndNewLedger(t)
			tt.setup(t, oldPath, newPath)
			before, err := backupFiles(oldPath)
			require.NoError(t, err)

			keep, err := retireOldLedger(oldPath, newPath)

			require.NoError(t, err)
			if tt.wantKeep == "" {
				assert.Empty(t, keep)
				assert.NoDirExists(t, oldPath)
				if tt.wantMoved != "" {
					assert.Equal(t, "precious", readFixtureFile(t, filepath.Join(newPath, tt.wantMoved)))
				}
				return
			}
			require.Len(t, keep, 1)
			assert.Contains(t, keep[0], tt.wantKeep)
			after, err := backupFiles(oldPath)
			require.NoError(t, err)
			assert.Equal(t, before, after, "a kept Ledger loses nothing")
		})
	}
}

// Failure prevented: a Ledger git could not read counted as one with nothing in it.
func TestRetireOldLedger_KeepsWhatItCannotInspect(t *testing.T) {
	t.Parallel()
	oldPath := filepath.Join(t.TempDir(), "old")
	writeFixtureFile(t, filepath.Join(oldPath, ".git", "HEAD"), "garbage")

	_, err := retireOldLedger(oldPath, filepath.Join(t.TempDir(), "new"))

	require.Error(t, err)
	assert.FileExists(t, filepath.Join(oldPath, ".git", "HEAD"))
}

func oldLedgerGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	mustRunGit(t, dir, append([]string{"-c", "user.name=T", "-c", "user.email=t@test.sageox.ai"}, args...)...)
}

// oldAndNewLedger makes two clones of one Ledger, the old one fully pushed.
func oldAndNewLedger(t *testing.T) (oldPath, newPath string) {
	t.Helper()
	root := t.TempDir()
	oldPath, newPath = filepath.Join(root, "old"), filepath.Join(root, "new")
	writeFixtureFile(t, filepath.Join(oldPath, ".sageox", ".gitignore"), "cache/\n")
	oldLedgerGit(t, oldPath, "init", "-q", "-b", "main")
	disableBackgroundGitMaintenance(t, filepath.Join(oldPath, ".git"))
	oldLedgerGit(t, oldPath, "add", ".sageox")
	oldLedgerGit(t, oldPath, "commit", "-qm", "init")
	oldLedgerGit(t, oldPath, "update-ref", "refs/remotes/origin/main", "HEAD")
	oldLedgerGit(t, oldPath, "remote", "add", "origin", "https://oauth2:token@git.test.sageox.ai/team/ledger.git")
	require.NoError(t, os.MkdirAll(newPath, 0o755))
	oldLedgerGit(t, newPath, "init", "-q")
	disableBackgroundGitMaintenance(t, filepath.Join(newPath, ".git"))
	oldLedgerGit(t, newPath, "remote", "add", "origin", "https://git.test.sageox.ai/team/ledger.git")
	return oldPath, newPath
}

// Failure prevented: a move that stopped halfway cost the recordings not moved
// yet, or could not be finished by the next run.
func TestRetireOldLedger_FinishesAStoppedMove(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("windows: folder permissions do not stop the owner")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission that stops the move")
	}
	oldPath, newPath := oldAndNewLedger(t)
	const sessions = ".sageox/cache/sessions"
	for _, name := range []string{"a", "b"} {
		writeFixtureFile(t, filepath.Join(oldPath, sessions, name, "raw.jsonl"), name)
	}
	stuck := filepath.Join(oldPath, sessions, "b")
	require.NoError(t, os.Chmod(stuck, 0o500)) // a folder cannot change parents without write access to it
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o700) })

	_, err := retireOldLedger(oldPath, newPath)
	require.Error(t, err)
	assert.Equal(t, "a", readFixtureFile(t, filepath.Join(newPath, sessions, "a", "raw.jsonl")))
	assert.Equal(t, "b", readFixtureFile(t, filepath.Join(stuck, "raw.jsonl")))

	require.NoError(t, os.Chmod(stuck, 0o700))
	keep, err := retireOldLedger(oldPath, newPath)
	require.NoError(t, err)
	assert.Empty(t, keep)
	assert.NoDirExists(t, oldPath)
	for _, name := range []string{"a", "b"} {
		assert.Equal(t, name, readFixtureFile(t, filepath.Join(newPath, sessions, name, "raw.jsonl")))
	}
}

// Failure prevented: a folder ox could not read counted as an empty one, and the
// recording or queued plan in it was deleted with the old Ledger.
func TestRetireOldLedger_KeepsWhatItCannotRead(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("windows: folder permissions do not stop the owner")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permissions this relies on")
	}
	const cache = ".sageox/cache"
	for _, tt := range []struct {
		name, file, locked string
		mode               os.FileMode
		inNew              bool
	}{
		{name: "queued plans", file: ledger.PlanPushPendingDir + "/p1", locked: ledger.PlanPushPendingDir},
		{name: "the cache", file: cache + "/quarantine/s1", locked: cache},
		{name: "the list of the cache", file: cache + "/quarantine/s1", locked: cache, mode: 0o300},
		{name: "a cache entry", file: cache + "/quarantine/s1", locked: cache + "/quarantine"},
		{name: "the recordings", file: cache + "/sessions/s1/raw.jsonl", locked: cache + "/sessions"},
		{name: "where the recordings go", file: cache + "/sessions/s1/raw.jsonl", locked: ".sageox", mode: 0o500, inNew: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			oldPath, newPath := oldAndNewLedger(t)
			writeFixtureFile(t, filepath.Join(oldPath, tt.file), "precious")
			locked := filepath.Join(oldPath, tt.locked)
			if tt.inNew {
				locked = filepath.Join(newPath, tt.locked)
				require.NoError(t, os.MkdirAll(locked, 0o755))
			}
			require.NoError(t, os.Chmod(locked, tt.mode))
			t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

			_, err := retireOldLedger(oldPath, newPath)

			require.ErrorIs(t, err, os.ErrPermission)
			require.NoError(t, os.Chmod(locked, 0o700))
			assert.Equal(t, "precious", readFixtureFile(t, filepath.Join(oldPath, tt.file)))
		})
	}
}

// Failure prevented: a coworker was not told that more was kept than the list
// shows, or why doctor stopped.
func TestPrintKeptLedger(t *testing.T) {
	out := string(captureRealStdout(t, func() {
		printKeptLedger("old", []string{"r1", "r2", "r3", "r4", "r5", "r6", "r7"}, errors.New("disk full"))
	}))

	assert.Contains(t, out, "r5")
	assert.NotContains(t, out, "r6")
	assert.Contains(t, out, "and 2 more")
	assert.Contains(t, out, "disk full")
	assert.Contains(t, out, "Nothing was deleted")
}

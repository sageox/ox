package main

import (
	"os"
	"path/filepath"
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
			backupTestWrite(t, filepath.Join(oldPath, ".sageox/cache/codedb/index"), "x")
			backupTestWrite(t, filepath.Join(oldPath, ".sageox/cache/sync-state.json"), "{}")
			require.NoError(t, os.MkdirAll(filepath.Join(oldPath, ".sageox/cache/quarantine"), 0o755))
		}},
		{name: "a recording waiting to upload", wantMoved: recording + "raw.jsonl", setup: func(t *testing.T, oldPath, _ string) {
			backupTestWrite(t, filepath.Join(oldPath, recording+"raw.jsonl"), "precious")
		}},
		{name: "an unpushed commit", wantKeep: "1 commit(s)", setup: func(t *testing.T, oldPath, _ string) {
			backupTestWrite(t, filepath.Join(oldPath, "sessions/s1/meta.json"), "{}")
			backupTestGit(t, oldPath, "add", "sessions")
			backupTestGit(t, oldPath, "commit", "-qm", "session")
		}},
		{name: "a plan waiting to be pushed", wantKeep: "work waiting to be sent", setup: func(t *testing.T, oldPath, _ string) {
			backupTestWrite(t, filepath.Join(oldPath, ledger.PlanPushPendingDir, "p1"), "x")
		}},
		{name: "cache ox cannot rebuild", wantKeep: ".sageox/cache/quarantine", setup: func(t *testing.T, oldPath, _ string) {
			backupTestWrite(t, filepath.Join(oldPath, ".sageox/cache/quarantine/s1"), "x")
		}},
		{name: "a recording that has not ended", wantKeep: "has not ended", setup: func(t *testing.T, oldPath, _ string) {
			backupTestWrite(t, filepath.Join(oldPath, recording+".recording.json"), "{}")
		}},
		{name: "a recording of that name in both", wantKeep: "new location also has", setup: func(t *testing.T, oldPath, newPath string) {
			backupTestWrite(t, filepath.Join(oldPath, recording+"raw.jsonl"), "precious")
			backupTestWrite(t, filepath.Join(newPath, recording+"raw.jsonl"), "other")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			oldPath, newPath := filepath.Join(root, "old"), filepath.Join(root, "new")
			backupTestWrite(t, filepath.Join(oldPath, ".sageox", ".gitignore"), "cache/\n")
			backupTestGit(t, oldPath, "init", "-q", "-b", "main")
			backupTestGit(t, oldPath, "add", ".sageox")
			backupTestGit(t, oldPath, "commit", "-qm", "init")
			backupTestGit(t, oldPath, "update-ref", "refs/remotes/origin/main", "HEAD")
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
	backupTestWrite(t, filepath.Join(oldPath, ".git", "HEAD"), "garbage")

	_, err := retireOldLedger(oldPath, filepath.Join(t.TempDir(), "new"))

	require.Error(t, err)
	assert.FileExists(t, filepath.Join(oldPath, ".git", "HEAD"))
}

package gitutil

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The kept copy may hold anything a local file did, so it must never be
// committed, and a path from the (teammate-writable) repo must not escape.
func TestSetAside(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	files := func() []setAsideFile {
		return []setAsideFile{{path: "b/two.txt", data: []byte("2")}, {path: "a.txt", data: []byte("1")}}
	}
	dir, err := setAside(repo, "conflict", files())
	require.NoError(t, err)
	again, err := setAside(repo, "conflict", files())
	require.NoError(t, err)
	assert.Equal(t, dir, again, "a retried repair must reuse its folder")
	assert.Equal(t, "2", setAsideCopy(t, repo, "b/two.txt"))
	assert.Empty(t, gitInRepo(t, repo, "status", "--porcelain"), "kept copies must be invisible to git")

	other, err := setAside(repo, "conflict", []setAsideFile{{path: "a.txt", data: []byte("different")}})
	require.NoError(t, err)
	assert.NotEqual(t, dir, other)

	_, err = setAside(repo, "conflict", []setAsideFile{{path: "../escape.txt", data: []byte("x")}})
	require.ErrorContains(t, err, "not inside the clone")
	dirs, err := ListSetAside(t.TempDir())
	require.NoError(t, err)
	assert.Empty(t, dirs)
}

// symlinkOrSkip skips where creating a symlink needs privileges (Windows).
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if err != nil && runtime.GOOS == "windows" {
		t.Skipf("windows: cannot create a symlink here: %v", err)
	}
	require.NoError(t, err)
}

// A teammate can commit symlinks, so a repair must not write through one.
func TestSetAside_RefusesSymlinkedFolder(t *testing.T) {
	t.Parallel()
	for name, link := range map[string]string{"gitignore": SetAsideDir + "/.gitignore", "folder": ".sageox/cache"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo, outside := newManagedClone(t), t.TempDir()
			victim := filepath.Join(outside, "victim")
			require.NoError(t, os.WriteFile(victim, []byte("mine"), 0o600))
			target := outside
			if name == "gitignore" {
				target = victim
			}
			at := filepath.Join(repo, filepath.FromSlash(link))
			require.NoError(t, os.RemoveAll(at))
			require.NoError(t, os.MkdirAll(filepath.Dir(at), 0o755))
			symlinkOrSkip(t, target, at)

			_, err := setAside(repo, "conflict", []setAsideFile{{path: "a.txt", data: []byte("1")}})
			require.Error(t, err)
			assert.Equal(t, "mine", string(mustRead(t, victim)))
			entries, err := os.ReadDir(outside)
			require.NoError(t, err)
			assert.Len(t, entries, 1, "nothing may be written outside the clone")
		})
	}
}

func TestSetAsideUntrackedInTheWay(t *testing.T) {
	t.Parallel()
	const meta = "sessions/s/meta.json"
	for _, tc := range []struct {
		name         string
		lands        bool
		wantMeta     string
		wantIncoming bool
	}{
		{"pull lands: fields are merged", true, `{"session_id":"s","cloud":true,"local":true}`, true},
		// the recorder still writes to this file; it must not disappear
		{"pull fails: the live file goes back", false, `{"session_id":"s","local":true}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := newManagedClone(t)
			gitInRepo(t, repo, "checkout", "-q", "-b", "up")
			writeGitutilFixture(t, repo, meta, `{"session_id":"s","cloud":true}`)
			writeGitutilFixture(t, repo, "data/x/file.txt", "incoming\n")
			gitInRepo(t, repo, "add", ".")
			gitInRepo(t, repo, "commit", "-qm", "upstream adds")
			gitInRepo(t, repo, "checkout", "-q", "main")
			writeGitutilFixture(t, repo, meta, `{"session_id":"s","local":true}`)
			writeGitutilFixture(t, repo, "data/x", "a file where a folder must go\n")
			writeGitutilFixture(t, repo, "unrelated.txt", "stay\n")

			restore, err := SetAsideUntrackedInTheWay(context.Background(), repo, "up", slog.New(slog.DiscardHandler))
			require.NoError(t, err)
			if tc.lands {
				gitInRepo(t, repo, "merge", "-q", "--ff-only", "up")
			}
			restore()

			assert.JSONEq(t, tc.wantMeta, string(mustRead(t, filepath.Join(repo, meta))))
			assert.Equal(t, "a file where a folder must go\n", setAsideCopy(t, repo, "data/x"))
			assert.FileExists(t, filepath.Join(repo, "unrelated.txt"))
			_, statErr := os.Stat(filepath.Join(repo, "data/x/file.txt"))
			assert.Equal(t, tc.wantIncoming, statErr == nil)
		})
	}
}

// A parked entry that no longer applies because a newer copy of one file exists
// must still give back the files that are missing, and keep the newer copy.
func TestRestoreParkedAutostash_NewerCopyInTheWay(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	writeGitutilFixture(t, repo, "data/one.json", "old one\n")
	writeGitutilFixture(t, repo, "data/two.json", "two\n")
	gitInRepo(t, repo, "add", "data")
	gitInRepo(t, repo, "stash", "push", "-q", "-m", "autostash")
	sha := gitInRepo(t, repo, "rev-parse", "refs/stash")
	writeGitutilFixture(t, repo, ".git/"+parkedAutostashFile, sha+"\n")
	writeGitutilFixture(t, repo, "data/one.json", "newer one\n")

	assert.Equal(t, []string{"parked_changes"}, repairForTest(t, repo))

	assert.Equal(t, "newer one\n", string(mustRead(t, filepath.Join(repo, "data/one.json"))))
	assert.Equal(t, "two\n", string(mustRead(t, filepath.Join(repo, "data/two.json"))))
	assert.Equal(t, sha, gitInRepo(t, repo, "rev-parse", "refs/stash"), "the original entry must stay")
	assert.Empty(t, repairForTest(t, repo), "one restore, not one per sync")
}

// Somebody dropped the entry by hand: the reminder must not fail every sync.
func TestRestoreParkedAutostash_EntryGone(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	pending := filepath.Join(repo, ".git", parkedAutostashFile)
	require.NoError(t, os.WriteFile(pending, []byte("0123456789012345678901234567890123456789\n"), 0o600))
	assert.Empty(t, repairForTest(t, repo))
	assert.NoFileExists(t, pending)
}

//go:build !short

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/skillmanager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeAgentFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, want, string(got))
}

// Failure prevented: init reads whole checkouts and dependency trees that live
// inside an AI coworker's directory.
func TestSnapshotAgentFiles_SkipsNestedCheckoutsAndDependencies(t *testing.T) {
	root := t.TempDir()
	want := []string{
		writeAgentFile(t, root, ".claude/settings.json", "{}"),
		writeAgentFile(t, root, ".agents/skills/mine/SKILL.md", "mine"),
		writeAgentFile(t, root, ".thirdparty/hooks.json", "{}"),
		writeAgentFile(t, root, "AGENTS.md", "rules"),
	}
	writeAgentFile(t, root, ".claude/worktrees/a/.git", "gitdir: elsewhere")
	writeAgentFile(t, root, ".claude/worktrees/a/main.go", "package main")
	writeAgentFile(t, root, ".opencode/node_modules/dep/index.js", "x")
	writeAgentFile(t, root, ".venv/lib/site.py", "x")
	writeAgentFile(t, root, "src/main.go", "package main")

	var got []string
	for path := range snapshotAgentFiles(root).files {
		got = append(got, path)
	}
	assert.ElementsMatch(t, want, got)
}

// Failure prevented: rollback deletes a user's file that init could not
// snapshot. It can only be left as it is.
func TestInitTracker_RollbackKeepsAPreexistingFileItCouldNotSnapshot(t *testing.T) {
	root := t.TempDir()
	git(t, root, "init")
	git(t, root, "config", "user.email", "t@test.sageox.ai")
	git(t, root, "config", "user.name", "t")
	big := writeAgentFile(t, root, ".agents/skills/mine/data.bin", string(bytes.Repeat([]byte("x"), maxAgentSnapshotSize+1)))
	// nested in a directory the snapshot does not read, but known to git
	nested := writeAgentFile(t, root, ".thirdparty/config/hooks.json", "{}")
	git(t, root, "add", ".thirdparty")
	git(t, root, "commit", "-qm", "third party")

	tracker := newInitTracker(root)
	before := snapshotAgentFiles(root)
	for _, path := range []string{big, nested} {
		require.NoError(t, os.WriteFile(path, []byte("written by an adapter"), 0o644))
	}
	tracker.trackInstalledFiles(before, []string{big, nested})
	tracker.rollback(true)

	assert.FileExists(t, big)
	assert.FileExists(t, nested)
}

// Failure prevented: rollback deletes a settings file shared through a link, or
// the link itself, or writes through it to a file outside the repository.
func TestInitTracker_RollbackLeavesSymlinkedSettingsAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root, outside := t.TempDir(), t.TempDir()
	target := writeAgentFile(t, outside, "settings.json", "shared")
	link := filepath.Join(root, ".claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
	require.NoError(t, os.Symlink(target, link))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, ".factory")))
	throughDir := filepath.Join(root, ".factory", "settings.json")

	tracker := newInitTracker(root)
	before := snapshotAgentFiles(root)
	require.NoError(t, os.WriteFile(target, []byte("changed"), 0o644))
	tracker.trackInstalledFiles(before, []string{link, throughDir})
	tracker.rollback(true)

	got, err := os.Readlink(link)
	require.NoError(t, err)
	assert.Equal(t, target, got)
	assertFile(t, target, "changed")
}

// Installers delete files without reporting them, such as a retired command or
// a settings.local.json left with nothing in it.
// Failure prevented: a failed init loses them.
func TestInitTracker_RollbackRestoresDeletedFileAndItsMode(t *testing.T) {
	root := t.TempDir()
	path := writeAgentFile(t, root, ".claude/commands/ox-old.md", "old")
	require.NoError(t, os.Chmod(path, 0o600))

	tracker := newInitTracker(root)
	before := snapshotAgentFiles(root)
	require.NoError(t, os.RemoveAll(filepath.Dir(path)))
	tracker.trackInstalledFiles(before, nil)
	tracker.rollback(true)

	assertFile(t, path, "old")
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

// On a case-insensitive disk an adapter that writes AGENTS.md rewrites the
// user's agents.md. Failure prevented: rollback deletes it as a new file.
func TestInitTracker_RollbackRestoresAFileReportedInAnotherCase(t *testing.T) {
	root := t.TempDir()
	path := writeAgentFile(t, root, "agents.md", "mine")
	reported := filepath.Join(root, "AGENTS.md")
	if _, err := os.Stat(reported); err != nil {
		t.Skip("case-sensitive disk: the two names are different files")
	}
	tracker := newInitTracker(root)
	before := snapshotAgentFiles(root)
	require.NoError(t, os.WriteFile(reported, []byte("ox"), 0o644))
	tracker.trackInstalledFiles(before, []string{reported})
	tracker.rollback(true)
	assertFile(t, path, "mine")
}

// Failure prevented: on a case-insensitive disk an adapter writes .codex/rules
// into the user's .CODEX directory, and rollback deletes the user's rules.
func TestInitTracker_RollbackRestoresAFileInADirectoryOfAnotherCase(t *testing.T) {
	root := t.TempDir()
	path := writeAgentFile(t, root, ".CODEX/rules/sageox.rules", "mine")
	reported := filepath.Join(root, ".codex", "rules", "sageox.rules")
	if _, err := os.Stat(reported); err != nil {
		t.Skip("case-sensitive disk: the two names are different files")
	}
	tracker := newInitTracker(root)
	before := snapshotAgentFiles(root)
	require.NoError(t, os.WriteFile(reported, []byte("ox"), 0o644))
	tracker.trackInstalledFiles(before, []string{reported})
	tracker.rollback(true)
	assertFile(t, path, "mine")
}

// The one rule behind every case here: rollback deletes only a file it can prove
// is new. Failure prevented: an adapter ox does not know rewrites a user's file
// that git does not track either, and rollback deletes it.
func TestInitTracker_RollbackKeepsAFileItCannotProveIsNew(t *testing.T) {
	root := t.TempDir()
	mine := writeAgentFile(t, root, ".thirdparty/config/hooks.json", "{}")
	settings := writeAgentFile(t, root, "thirdparty.toml", "mine = true")

	tracker := newInitTracker(root)
	before := snapshotAgentFiles(root)
	require.NoError(t, os.WriteFile(mine, []byte("written by an adapter"), 0o644))
	require.NoError(t, os.WriteFile(settings, []byte("written by an adapter"), 0o644))
	created := writeAgentFile(t, root, ".thirdparty/added/hooks.json", "{}")
	tracker.trackInstalledFiles(before, []string{mine, settings, created})
	tracker.rollback(true)

	assert.FileExists(t, mine)
	assert.FileExists(t, settings)
	assert.NoFileExists(t, created, "its directory did not exist, so init created it")
}

// Failure prevented: a settings file over the snapshot's size limit keeps the
// installer's edits after a failed init.
func TestInitTracker_RollbackRestoresLargeSettings(t *testing.T) {
	root := t.TempDir()
	content := `{"mine":"` + strings.Repeat("x", maxAgentSnapshotSize) + `"}`
	hooks := writeAgentFile(t, root, ".codex/hooks.json", content)
	devin := writeAgentFile(t, root, ".devin/config.json", content)

	tracker := newInitTracker(root)
	before := snapshotAgentFiles(root)
	for _, path := range []string{hooks, devin} {
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0o644))
	}
	tracker.trackInstalledFiles(before, []string{hooks, devin})
	tracker.rollback(true)

	for _, path := range []string{hooks, devin} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.True(t, string(got) == content, "%s must come back in full", path)
	}
}

// Failure prevented: an installer replaces a settings file with a link, and
// rollback writes the old settings through it, outside the repository.
func TestInitTracker_RollbackReplacesALinkAnInstallerMade(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root, outside := t.TempDir(), t.TempDir()
	target := writeAgentFile(t, outside, "shared.json", "shared")
	linkedDirFile := writeAgentFile(t, outside, "rules/a.md", "shared")
	settings := writeAgentFile(t, root, ".claude/settings.json", "mine")
	rule := writeAgentFile(t, root, ".claude/rules/a.md", "mine")

	tracker := newInitTracker(root)
	before := snapshotAgentFiles(root)
	require.NoError(t, os.Remove(settings))
	require.NoError(t, os.Symlink(target, settings))
	require.NoError(t, os.RemoveAll(filepath.Dir(rule)))
	require.NoError(t, os.Symlink(filepath.Dir(linkedDirFile), filepath.Dir(rule)))
	tracker.trackInstalledFiles(before, []string{settings, rule})
	tracker.rollback(true)

	assertFile(t, target, "shared")
	assertFile(t, linkedDirFile, "shared")
	assertFile(t, settings, "mine")
	info, err := os.Lstat(settings)
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular())
}

// Failure prevented: ox init hangs, or fills memory, on a checked-in link to a
// device or pipe.
func TestInitTracker_NeverReadsThroughASkillRecordLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root := t.TempDir()
	pipe := filepath.Join(t.TempDir(), "pipe")
	require.NoError(t, exec.Command("mkfifo", pipe).Run())
	lock := skillmanager.LockPath(root)
	require.NoError(t, os.MkdirAll(filepath.Dir(lock), 0o755))
	require.NoError(t, os.Symlink(pipe, lock))

	done := make(chan struct{})
	go func() {
		defer close(done)
		newInitTracker(root).trackInstalledFiles(snapshotAgentFiles(root), nil)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("init waits forever on the pipe behind the link")
	}
}

// Failure prevented: a private directory comes back readable by other accounts.
func TestInitTracker_RollbackRestoresDirectoryPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no such permissions")
	}
	root := t.TempDir()
	path := writeAgentFile(t, root, ".claude/skills/mine-team/SKILL.md", "private")
	private := filepath.Join(root, ".claude", "skills")
	require.NoError(t, os.Chmod(private, 0o700))

	tracker := newInitTracker(root)
	before := snapshotAgentFiles(root)
	require.NoError(t, os.RemoveAll(private))
	tracker.trackInstalledFiles(before, nil)
	tracker.rollback(true)

	assertFile(t, path, "private")
	info, err := os.Stat(private)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

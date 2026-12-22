//go:build !short

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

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
	writeAgentFile(t, root, "main.go", "package main")

	var got []string
	for path := range snapshotAgentFiles(root) {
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
	big := writeAgentFile(t, root, ".agents/hooks.json", string(bytes.Repeat([]byte("x"), maxAgentSnapshotSize+1)))
	// nested in a directory the snapshot does not read, but known to git
	nested := writeAgentFile(t, root, ".thirdparty/config/hooks.json", "{}")
	git(t, root, "add", ".thirdparty")
	git(t, root, "commit", "-qm", "third party")

	tracker := newInitTracker(root)
	before := snapshotAgentFiles(root)
	for _, path := range []string{big, nested} {
		require.NoError(t, os.WriteFile(path, []byte("written by an adapter"), 0o644))
	}
	created := writeAgentFile(t, root, ".thirdparty/config/new.json", "{}")
	tracker.trackInstalledFiles(before, []string{big, nested, created}, nil)
	tracker.rollback(true)

	assert.FileExists(t, big)
	assert.FileExists(t, nested)
	assert.NoFileExists(t, created)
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
	tracker.trackInstalledFiles(before, []string{link, throughDir}, nil)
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
	tracker.trackInstalledFiles(before, nil, nil)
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
	tracker.trackInstalledFiles(before, []string{reported}, nil)
	tracker.rollback(true)
	assertFile(t, path, "mine")
}

package checks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nestedZsh runs `print -r -- $PATH` inside depth zsh shells, one started by
// the next, the way a hook shell starts a tool that starts another shell. Each
// level reads ~/.zshenv again, so a block that appends without checking adds
// the directory once per level. The shells run with the scrubbed environment
// of a hook shell, never the developer's real PATH or startup files.
func nestedZsh(t *testing.T, zsh, home string, depth int) []string {
	t.Helper()
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	script := `print -r -- $PATH`
	for i := 1; i < depth; i++ {
		script = quote(zsh) + " -c " + quote(script)
	}
	cmd := exec.Command(zsh, "-c", script)
	cmd.Env = []string{"HOME=" + home, "USER=ox-test", "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.Split(strings.TrimSpace(string(out)), ":")
}

func countEntry(entries []string, want string) int {
	n := 0
	for _, e := range entries {
		if e == want {
			n++
		}
	}
	return n
}

// The block runs in every zsh, and a nested zsh inherits the PATH its parent
// already extended. An unguarded `export PATH="$PATH:dir"` then lists dir once
// per level: three nested shells gave three copies. A real zsh is the only
// judge, since the failure is zsh re-reading the file the writer produced.
// Failure prevented: PATH grows with every nested shell and tools that scan
// it (and the ox-in-path shadow check) wade through duplicates.
func TestEnsureZshenvPath_NestedZshShellsAddTheDirectoryOnce(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	home := t.TempDir()
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")
	dir := filepath.Join(home, ".local", "bin")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ox"), []byte("#!/bin/sh\n"), 0o755))

	got := EnsureZshenvPath(home, dir)
	require.True(t, got.Changed, got.Reason)

	for depth := 1; depth <= 3; depth++ {
		entries := nestedZsh(t, zsh, home, depth)
		assert.Equal(t, 1, countEntry(entries, dir), "depth %d: PATH is %v", depth, entries)
	}
}

// The guard compares whole entries, so a directory that merely contains the
// install directory as a prefix must not suppress the install directory.
func TestEnsureZshenvPath_GuardMatchesWholeEntries(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	home := t.TempDir()
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")
	dir := filepath.Join(home, "bin")
	// a sibling whose name starts with dir, placed first on PATH by an earlier startup file
	require.NoError(t, os.WriteFile(filepath.Join(home, ".zshenv"),
		[]byte("export PATH=\""+dir+"-extra:$PATH\"\n"), 0o644))

	got := EnsureZshenvPath(home, dir)
	require.True(t, got.Changed, got.Reason)

	// the fixture line above is unguarded on purpose and may repeat; only dir is judged
	for depth := 1; depth <= 2; depth++ {
		entries := nestedZsh(t, zsh, home, depth)
		assert.Equal(t, 1, countEntry(entries, dir), "depth %d: PATH is %v", depth, entries)
	}
}

// A directory name with shell metacharacters must still reach zsh as one
// literal entry through the guard's case pattern, the way it does through
// the export (issue #1162).
func TestEnsureZshenvPath_GuardKeepsMetacharactersLiteral(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	home := t.TempDir()
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")
	dir := filepath.Join(home, "a $(touch pwned) `id` *?[x] \"q\" \\b")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	got := EnsureZshenvPath(home, dir)
	require.True(t, got.Changed, got.Reason)

	entries := nestedZsh(t, zsh, home, 2)
	assert.Equal(t, 1, countEntry(entries, dir), "PATH is %v", entries)
	assert.NoFileExists(t, filepath.Join(home, "pwned"))
}

// An empty PATH entry means the current directory. When a line above the block
// unsets PATH, the block must not start the new PATH with one.
// Failure prevented: a program in a checkout runs in place of a system command.
func TestEnsureZshenvPath_UnsetPATHAddsNoWorkingDirectoryEntry(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	home := t.TempDir()
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")
	dir := filepath.Join(home, "bin")
	require.NoError(t, os.WriteFile(filepath.Join(home, ".zshenv"), []byte("unset PATH\n"), 0o600))

	got := EnsureZshenvPath(home, dir)
	require.True(t, got.Changed, got.Reason)

	assert.Equal(t, []string{dir}, nestedZsh(t, zsh, home, 1))
}

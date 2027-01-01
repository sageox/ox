package fakecli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func skipWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("scripts are plain files on Windows")
	}
}

// Failure prevented: a converted fake behaves differently from the script it
// replaced, so the test around it proves something else.
func TestWriteFile_BehavesLikeTheScriptItself(t *testing.T) {
	t.Parallel()
	skipWindows(t)
	body := []byte("#!/bin/sh\nprintf '%s|' \"$0\" \"$#\" \"$@\"\ncat\necho err >&2\nexit 7\n")
	dir := t.TempDir()
	run := func(write func(string, []byte, os.FileMode) error) (string, string, int) {
		path := filepath.Join(dir, "tool")
		require.NoError(t, os.RemoveAll(path))
		require.NoError(t, write(path, body, 0o755))
		cmd := exec.Command(path, "a b", "", "$HOME")
		stdin, err := cmd.StdinPipe()
		require.NoError(t, err)
		_, err = stdin.Write([]byte("input"))
		require.NoError(t, err)
		require.NoError(t, stdin.Close())
		out, err := cmd.Output()
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		return string(out), string(exit.Stderr), exit.ExitCode()
	}
	wantOut, wantErr, wantCode := run(os.WriteFile)
	gotOut, gotErr, gotCode := run(WriteFile)
	assert.Equal(t, filepath.Join(dir, "tool")+"|3|a b||$HOME|input", wantOut)
	assert.Equal(t, wantOut, gotOut)
	assert.Equal(t, wantErr, gotErr)
	assert.Equal(t, 7, wantCode)
	assert.Equal(t, wantCode, gotCode)
}

// Failure prevented: every fake becomes a new executable again, and macOS scans
// each one.
func TestWriteFile_SharesOneReadOnlyLauncher(t *testing.T) {
	t.Parallel()
	skipWindows(t)
	dir := t.TempDir()
	first, second := filepath.Join(dir, "git"), filepath.Join(dir, "claude")
	require.NoError(t, WriteFile(first, []byte("#!/bin/sh\necho one\n"), 0o755))
	require.NoError(t, WriteFile(second, []byte("#!/bin/sh\necho two\n"), 0o755))
	firstTarget, err := os.Readlink(first)
	require.NoError(t, err)
	secondTarget, err := os.Readlink(second)
	require.NoError(t, err)
	assert.Equal(t, firstTarget, secondTarget)
	info, err := os.Stat(firstTarget)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o555), info.Mode().Perm())
}

func TestWriteFile_RewriteTakesEffect(t *testing.T) {
	t.Parallel()
	skipWindows(t)
	path := filepath.Join(t.TempDir(), "tool")
	for _, word := range []string{"before", "after"} {
		require.NoError(t, WriteFile(path, []byte("#!/bin/sh\necho "+word+"\n"), 0o755))
		out, err := exec.Command(path).Output()
		require.NoError(t, err)
		assert.Equal(t, word+"\n", string(out))
	}
}

func TestWriteFile_OtherContentIsAPlainFile(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"#!/usr/bin/env python3\nprint()\n", "not a script", ""} {
		path := filepath.Join(t.TempDir(), "tool")
		require.NoError(t, WriteFile(path, []byte(body), 0o755))
		info, err := os.Lstat(path)
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular(), "%q", body)
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, body, string(got))
	}
}

// Failure prevented: one test's os.Chmod makes fakes in unrelated packages fail
// with "executable file not found".
func TestWriteFile_RefusesALauncherChangedThroughALink(t *testing.T) {
	skipWindows(t)
	t.Setenv("TMPDIR", t.TempDir())
	path := filepath.Join(t.TempDir(), "tool")
	require.NoError(t, WriteFile(path, []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Chmod(path, 0o600))
	require.ErrorContains(t, WriteFile(path, []byte("#!/bin/sh\n"), 0o755), "os.Chmod on a fake")
}

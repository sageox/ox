//go:build unix

package daemon

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGC_RestoresUntrackedFilesWithTheirModeUnderAStrictUmask: GC backs up
// untracked files under the daemon's umask, which is 077 while it creates its
// socket. Failure prevented: a script comes back without the execute bits it
// had and GC deletes the old checkout holding the original, or GC keeps the
// old checkout over a difference its own backup made.
func TestGC_RestoresUntrackedFilesWithTheirModeUnderAStrictUmask(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real team context clones")
	}
	bare, clone, s := teamContextWithUpstreamEdit(t, func(work string) {
		require.NoError(t, os.WriteFile(filepath.Join(work, "notes", "upstream.md"), []byte("new\n"), 0o644))
	})
	modes := map[string]fs.FileMode{"notes/tool.sh": 0o755, "notes/group.sh": 0o650}
	for name, mode := range modes {
		require.NoError(t, os.WriteFile(filepath.Join(clone, name), []byte("#!/bin/sh\n"), 0o600))
		require.NoError(t, os.Chmod(filepath.Join(clone, name), mode))
	}
	ws := WorkspaceState{ID: "team-umask", Type: WorkspaceTypeTeamContext, TeamName: "umask",
		Path: clone, CloneURL: "file://" + bare, Exists: true}

	defer syscall.Umask(syscall.Umask(0o077)) // process-wide: this test must not run in parallel
	require.Equal(t, gcSuccess, s.runBlueGreenGC(t.Context(), ws))

	for name, mode := range modes {
		info, err := os.Lstat(filepath.Join(clone, name))
		require.NoError(t, err)
		assert.Equal(t, mode, info.Mode().Perm(), "%s comes back with its mode", name)
	}
	assert.NoDirExists(t, clone+".old", "the new checkout holds both files as they were")
	_, kept := s.issues.GetIssue(IssueTypeGCKeptPreviousCheckout, "umask")
	assert.False(t, kept)
}

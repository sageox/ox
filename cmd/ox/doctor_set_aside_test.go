package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/paths"
)

// Sync no longer stops for a conflict it cannot merge, so doctor is where a
// person finds out that a local version was kept aside, and where it is.
func TestCheckSetAsideFiles(t *testing.T) {
	t.Parallel()
	clean, used := t.TempDir(), t.TempDir()
	assert.True(t, checkSetAsideFiles([]string{clean}).passed)
	assert.False(t, checkSetAsideFiles([]string{clean}).warning)

	root := filepath.Join(used, filepath.FromSlash(gitutil.SetAsideDir))
	for _, folder := range []string{"2026-12-30-conflict-aaaaaaaaaaaa", "2026-12-31-conflict-bbbbbbbbbbbb"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, folder), 0o700))
	}
	got := checkSetAsideFiles([]string{clean, used})
	assert.True(t, got.warning)
	assert.Equal(t, CheckSlugSetAsideFiles, got.slug)
	assert.Equal(t, "2 to review", got.message)
	assert.Contains(t, got.detail, root)
	assert.Contains(t, got.detail, "2026-12-31-conflict-bbbbbbbbbbbb")
}

// Failure prevented: the check looks only at the Ledger and never mentions a
// version kept aside in a Team Context or Knowledge Bubble.
func TestManagedCloneDirs_IncludesTeamContextsAndBubbles(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Chdir(t.TempDir())
	ep := endpoint.GetForProject(findGitRoot())
	team := filepath.Join(paths.TeamsDataDir(ep), "team_a")
	bubble := paths.KBDir(ep, "kb_a")
	for _, dir := range []string{team, bubble} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(team), "stray-file"), nil, 0o644))

	dirs := managedCloneDirs()
	assert.Contains(t, dirs, team)
	assert.Contains(t, dirs, bubble)
	for _, dir := range dirs {
		assert.NotEqual(t, "stray-file", filepath.Base(dir))
	}
}

func TestCheckSetAsideFiles_UnreadableFolderIsNotReportedClean(t *testing.T) {
	t.Parallel()
	clone := t.TempDir()
	root := filepath.Join(clone, filepath.FromSlash(gitutil.SetAsideDir))
	require.NoError(t, os.MkdirAll(filepath.Dir(root), 0o755))
	require.NoError(t, os.WriteFile(root, nil, 0o644))
	assert.True(t, checkSetAsideFiles([]string{clone}).skipped)
}

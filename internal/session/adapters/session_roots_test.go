package adapters

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A Codex session under $CODEX_HOME is one the adapter finds there, so the
// daemon's path check accepts it too, beside the default root; with
// CODEX_HOME unset only the default root is Codex's.
func TestCodexSessionRootFollowsCODEX_HOME(t *testing.T) {
	home := t.TempDir()
	custom := t.TempDir()
	session := filepath.Join(custom, "sessions", "2026", "04", "02", "rollout-a.jsonl")

	t.Setenv("CODEX_HOME", custom)
	require.Contains(t, KnownSessionRoots("codex", home), filepath.Join(custom, "sessions"))
	require.True(t, IsSessionFileAllowed("codex", session, home))
	require.True(t, IsSessionFileAllowed("codex", filepath.Join(home, ".codex", "sessions", "rollout-b.jsonl"), home))

	t.Setenv("CODEX_HOME", "")
	require.Equal(t, []string{filepath.Join(home, ".codex", "sessions")}, KnownSessionRoots("codex", home))
	require.False(t, IsSessionFileAllowed("codex", session, home))
}

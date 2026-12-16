package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/paths"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionCacheSearchRejectsInvalidRepoID(t *testing.T) {
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	bases := append([]string{paths.SessionCacheDir("")}, paths.AlternateSessionCacheDirs("")...)
	for _, base := range bases {
		t.Run(base, func(t *testing.T) {
			outside := t.TempDir()
			repoID, err := filepath.Rel(base, outside)
			require.NoError(t, err)
			projectRoot := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(projectRoot, ".sageox"), 0700))
			data, err := json.Marshal(map[string]string{"repo_id": repoID})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(projectRoot, ".sageox", "config.json"), data, 0600))

			// This aged, header-only directory would otherwise qualify for the
			// doctor orphan sweep beneath the injected cache root.
			stub := makeStub(t, filepath.Join(outside, "sessions"), "2026-01-01T00-00-user-OxTest",
				map[string]string{"raw.jsonl": headerLine}, 2*orphanStubGracePeriod)
			require.Empty(t, sessionsSearchPaths(projectRoot), "neither normal nor alternate cache paths may use the rejected ID")
			assert.Empty(t, cacheSessionsDirs(projectRoot))
			assert.Zero(t, CleanupOrphanedStubs(projectRoot).Removed)
			assert.DirExists(t, stub)
		})
	}
}

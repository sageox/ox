package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented (#1374): a read-only check takes index.lock to save its
// refresh, a pull meets that lock, and git parks the local changes it was about
// to re-apply in the stash while reporting success.
func TestIsCheckoutClean_LeavesTheIndexAlone(t *testing.T) {
	_, repo := initBareRepo(t, "status-locks")
	tracked := filepath.Join(repo, "stat-dirty.txt")
	require.NoError(t, os.WriteFile(tracked, []byte("x"), 0o600))
	gitInDir(t, repo, "add", "--sparse", "stat-dirty.txt")
	gitInDir(t, repo, "commit", "-m", "add")
	// same content, newer mtime: a plain status would rewrite the index
	later := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(tracked, later, later))
	index := filepath.Join(repo, ".git", "index")
	before, err := os.ReadFile(index)
	require.NoError(t, err)

	assert.True(t, isCheckoutClean(repo))

	after, err := os.ReadFile(index)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

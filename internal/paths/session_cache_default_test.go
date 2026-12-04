package paths

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The idle end marker's second copy lands here, so a hook that resolved
// another cache root still finds it (sageox/ox#2115).
func TestDefaultSessionCacheDir(t *testing.T) {
	assert.Empty(t, DefaultSessionCacheDir(""), "no repo, no directory")
	if getHomeDir() == "" {
		t.Skip("no home directory")
	}
	got := DefaultSessionCacheDir("repo_default_cache")
	assert.True(t, strings.HasSuffix(got, filepath.Join(".cache", "sageox", "sessions", "repo_default_cache")), got)
}

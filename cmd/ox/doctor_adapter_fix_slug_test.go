//go:build !short

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDoctor_FixSlugRepairsNamespacedAdapterIssue runs doctor against an adapter
// that already namespaces its slugs, as most bundled ones do.
// Failure prevented: ox prefixing the name again, so the slug the adapter and
// its docs use silently repairs nothing.
func TestDoctor_FixSlugRepairsNamespacedAdapterIssue(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script adapters require unix")
	}
	const name = "fixslugfake"
	script := `#!/bin/sh
case "$1" in
  info) echo '{"protocol_version":1,"name":"fixslugfake","display_name":"fixslugfake","version":"0.1.0","type":"session","capabilities":["session_reader"]}' ;;
  diagnose)
    if [ -n "$(git config --local --get fake.fixed)" ]; then echo '{"ok":true}'
    else echo '{"ok":false,"issues":[{"slug":"fixslugfake:stale","severity":"warning","title":"stale","fix":"git config fake.fixed 1","fix_argv":["git","config","fake.fixed","1"],"fix_safe":true}]}'
    fi ;;
  *) echo '{}' ;;
esac
`
	adapterDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(adapterDir, "ox-adapter-"+name), []byte(script), 0o755))
	t.Setenv("OX_ADAPTER_PATH", adapterDir)
	t.Cleanup(func() { adapters.Unregister(name) })

	tests := []struct {
		requested string
		wantFixed bool
	}{
		{"fixslugfake:stale", true},
		// what `ox doctor --json` printed before the prefix was deduplicated
		{"fixslugfake:fixslugfake:stale", true},
		{"fixslugfake:other", false},
	}
	for _, tt := range tests {
		t.Run(tt.requested, func(t *testing.T) {
			repo := testGitRepo(t)
			t.Chdir(repo)

			results := checkExternalAdapters(doctorOptions{fix: true, fixSlugs: canonicalFixSlugs([]string{tt.requested})})

			var slugs []string
			for _, r := range results {
				slugs = append(slugs, r.slug)
			}
			assert.Contains(t, slugs, "fixslugfake:stale")
			out, _ := exec.Command("git", "-C", repo, "config", "--local", "--get", "fake.fixed").Output()
			assert.Equal(t, tt.wantFixed, len(out) > 0, "whether the repair ran")
		})
	}
}

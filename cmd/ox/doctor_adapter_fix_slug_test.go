//go:build !short

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/testguard"
	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixSlugFakeAdapter puts an adapter on OX_ADAPTER_PATH that already namespaces
// its slugs, as most bundled ones do, and whose repair sets a git config key.
func fixSlugFakeAdapter(t *testing.T) (adapterDir string) {
	t.Helper()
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
	adapterDir = t.TempDir()
	require.NoError(t, fakecli.WriteFile(filepath.Join(adapterDir, "ox-adapter-"+name), []byte(script), 0o755))
	t.Setenv("OX_ADAPTER_PATH", adapterDir)
	t.Cleanup(func() { adapters.Unregister(name) })
	return adapterDir
}

func fixSlugFakeRepaired(t *testing.T, repo string) bool {
	t.Helper()
	out, _ := exec.Command("git", "-C", repo, "config", "--local", "--get", "fake.fixed").Output()
	return len(out) > 0
}

// TestDoctor_FixSlugRepairsNamespacedAdapterIssue requests one adapter repair.
// Failure prevented: ox prefixing the name again, so the slug the adapter and
// its docs use silently repairs nothing.
func TestDoctor_FixSlugRepairsNamespacedAdapterIssue(t *testing.T) {
	fixSlugFakeAdapter(t)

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
			assert.Equal(t, tt.wantFixed, fixSlugFakeRepaired(t, repo), "whether the repair ran")
		})
	}
}

// TestDoctor_FixSlugWithJSONKeepsStdoutParseable runs the compiled binary, since
// the repair announcement and the report reach stdout by different routes.
// Failure prevented: a "running:" line ahead of the report, which breaks every
// script that parses `ox doctor --json`.
func TestDoctor_FixSlugWithJSONKeepsStdoutParseable(t *testing.T) {
	adapterDir := fixSlugFakeAdapter(t)
	bin := buildOxForPrimeTest(t)
	const closedPort = "http://127.0.0.1:1"
	repo := newCommittedConfigRepo(t, closedPort, "")
	home := t.TempDir()

	cmd := testguard.OxCmd(t, bin, repo, []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"OX_ADAPTER_PATH=" + adapterDir,
		"SAGEOX_ENDPOINT=" + closedPort,
		"SAGEOX_TOKEN=fake-test-token",
	}, "doctor", "--json", "--fix-slug", "fixslugfake:stale")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// other checks may fail against a closed port; only the output matters here
	_ = cmd.Run()

	require.True(t, fixSlugFakeRepaired(t, repo), "the repair must run; stdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	dec := json.NewDecoder(&stdout)
	var report JSONDoctorOutput
	require.NoError(t, dec.Decode(&report), "stdout must start with the report")
	assert.NotEmpty(t, report.Categories)
	assert.ErrorIs(t, dec.Decode(new(any)), io.EOF, "stdout must hold nothing after the report")
	assert.Contains(t, stderr.String(), "running: git config fake.fixed 1", "the command must still be shown")
}

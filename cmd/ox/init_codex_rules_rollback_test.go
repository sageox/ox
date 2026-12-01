//go:build !short

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A failed `ox init` must put things back. A Codex rules file init CREATED goes
// away; one that ALREADY EXISTED is restored to its old bytes, never deleted.
// Failure prevented: init fails after the adapter step and removes command
// rules that were already working on this machine.
func TestInit_FailedRunKeepsCodexRulesThatExistedBefore(t *testing.T) {
	adapterBin := buildCodexCaptureAdapter(t)
	for name, preexisting := range map[string]bool{"created by this run": false, "existed before": true} {
		t.Run(name, func(t *testing.T) {
			repoRoot := t.TempDir()
			gitInit := exec.Command("git", "init")
			gitInit.Dir = repoRoot
			require.NoError(t, gitInit.Run())
			t.Chdir(repoRoot)
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", os.Getenv("HOME"))
			t.Setenv("CODEX_HOME", "")

			adapterDir := t.TempDir()
			data, err := os.ReadFile(adapterBin)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(adapterDir, "ox-adapter-codex"), data, 0o755))
			t.Setenv("OX_ADAPTER_PATH", adapterDir)
			adapters.Unregister("codex")
			t.Cleanup(func() { adapters.Unregister("codex") })

			rules := filepath.Join(repoRoot, ".codex", "rules", "sageox.rules")
			// the previous install's bytes: ours, but not byte-identical to the current file
			previous := "# ox-managed: sageox-codex-rules v1\n# an older version of the rules\n"
			if preexisting {
				require.NoError(t, os.MkdirAll(filepath.Dir(rules), 0o755))
				require.NoError(t, os.WriteFile(rules, []byte(previous), 0o644))
			}

			// the same steps runInit takes around the adapter install
			tracker := newInitTracker(repoRoot)
			existed := snapshotPreexistingCodexRules(tracker, repoRoot, map[string]bool{"codex": true})
			installed := installAgentHooks(repoRoot, true, map[string]bool{"codex": true})
			trackCreatedHookFiles(tracker, installed, existed)
			require.Contains(t, installed, rules, "init stages what the adapter reports")

			// init stages what the adapter reports, before it registers with the server
			tracker.trackForceStage(rules)
			git(t, repoRoot, "add", "--force", "--", rules)

			tracker.rollback(true)

			staged := git(t, repoRoot, "ls-files", "--", ".codex/rules/sageox.rules")
			assert.Empty(t, strings.TrimSpace(staged), "an aborted init must not leave the rules staged")

			if preexisting {
				got, err := os.ReadFile(rules)
				require.NoError(t, err, "rollback must not delete a rules file that existed")
				assert.Equal(t, previous, string(got))
			} else {
				assert.NoFileExists(t, rules)
			}
		})
	}
}

// A repository can point .codex/rules at a directory outside the checkout. The
// adapter then writes nothing, and rollback must not "restore" a snapshot of a
// file it never touched.
func TestSnapshotPreexistingCodexRules_IgnoresASymlinkedRulesDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	repoRoot := t.TempDir()
	outside := t.TempDir()
	external := filepath.Join(outside, "sageox.rules")
	require.NoError(t, os.WriteFile(external, []byte("# ox-managed: sageox-codex-rules v1\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, ".codex"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(repoRoot, ".codex", "rules")))
	tracker := newInitTracker(repoRoot)

	existed := snapshotPreexistingCodexRules(tracker, repoRoot, map[string]bool{"codex": true})

	assert.Empty(t, existed)
	require.NoError(t, os.WriteFile(external, []byte("changed while init waited\n"), 0o644))
	tracker.rollback(true)
	got, err := os.ReadFile(external)
	require.NoError(t, err)
	assert.Equal(t, "changed while init waited\n", string(got), "rollback must not rewrite a file outside the repository")
}

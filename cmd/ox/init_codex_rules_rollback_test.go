//go:build !short

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A failed init must restore the v1 prompt and any pre-existing hooks.
// A fresh install must leave neither a rules file nor staged hooks behind.
func TestInit_FailedRunKeepsCodexRulesThatExistedBefore(t *testing.T) {
	adapterBin := buildCodexCaptureAdapter(t)
	previous, err := os.ReadFile(filepath.Join(findModuleRoot(t), "cmd", "ox-adapter-codex", "sageox-v1.rules"))
	require.NoError(t, err)
	for name, preexisting := range map[string]bool{"fresh": false, "migrated": true} {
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
			hooks := filepath.Join(repoRoot, ".codex", "hooks.json")
			userHooks := `{"hooks":{"PreToolUse":[{"matcher":"","hooks":[{"type":"command","command":"echo mine"}]}]}}` + "\n"
			if preexisting {
				require.NoError(t, os.MkdirAll(filepath.Dir(rules), 0o755))
				require.NoError(t, os.WriteFile(rules, previous, 0o644))
				require.NoError(t, os.WriteFile(hooks, []byte(userHooks), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(repoRoot, ".gitignore"), []byte(".codex/hooks.json\n"), 0o644))
			}

			// the same steps runInit takes around the adapter install
			tracker := newInitTracker(repoRoot)
			existed := snapshotPreexistingCodexFiles(tracker, repoRoot, map[string]bool{"codex": true})
			installed, _ := installAgentHooks(repoRoot, true, map[string]bool{"codex": true})
			tracker.forgetUnreportedSnapshots(installed, existed)
			trackCreatedHookFiles(tracker, installed, existed)
			if preexisting {
				require.Contains(t, installed, hooks)
				require.Contains(t, installed, rules)
				migrated, err := os.ReadFile(rules)
				require.NoError(t, err)
				require.NotContains(t, string(migrated), "prefix_rule")
			} else {
				require.NotContains(t, installed, rules)
			}

			// init stages what the adapter reports, before it registers with the server
			for _, path := range stageableInstalledPaths(repoRoot, installed) {
				tracker.trackForceStage(path)
			}
			tracker.stageAll()
			if preexisting {
				assert.Equal(t, ".codex/rules/sageox.rules", git(t, repoRoot, "ls-files", "--", ".codex"),
					"repairing a shared hooks file must not force-stage private handlers")
			}

			tracker.rollback(true)

			staged := git(t, repoRoot, "ls-files", "--", ".codex")
			assert.Empty(t, strings.TrimSpace(staged), "an aborted init must not leave Codex files staged")

			if preexisting {
				got, err := os.ReadFile(rules)
				require.NoError(t, err, "rollback must not delete a rules file that existed")
				assert.Equal(t, previous, got)
				// the hooks file holds the user's own hooks too
				gotHooks, err := os.ReadFile(hooks)
				require.NoError(t, err, "rollback must not delete a hooks file that existed")
				assert.Equal(t, userHooks, string(gotHooks))
			} else {
				assert.NoFileExists(t, rules)
				assert.NoFileExists(t, hooks)
			}
		})
	}
}

// A previous install left current files on disk. Edits saved while init waits
// for confirmation must survive cancellation, even for a file staged by init.
func TestInit_RollbackPreservesEditsToCurrentCodexFiles(t *testing.T) {
	adapter := buildCodexCaptureAdapter(t)
	previous, err := os.ReadFile(filepath.Join(findModuleRoot(t), "cmd", "ox-adapter-codex", "sageox-v1.rules"))
	require.NoError(t, err)
	repo := setupUninstallAllTest(t, nil)
	t.Setenv("OX_ADAPTER_PATH", filepath.Dir(adapter))
	adapters.Unregister("codex")
	t.Cleanup(func() { adapters.Unregister("codex") })
	hooks := filepath.Join(repo, ".codex", "hooks.json")
	rules := filepath.Join(repo, ".codex", "rules", "sageox.rules")
	require.NoError(t, os.MkdirAll(filepath.Dir(rules), 0o755))
	require.NoError(t, os.WriteFile(rules, previous, 0o644))
	require.NoError(t, installCodexHooks(false))

	selected := map[string]bool{"codex": true}
	tracker := newInitTracker(repo)
	existed := snapshotPreexistingCodexFiles(tracker, repo, selected)
	installed, stageOnly := installAgentHooks(repo, true, selected)
	assert.NotContains(t, installed, hooks)
	assert.NotContains(t, installed, rules)
	require.ElementsMatch(t, []string{hooks, rules}, stageOnly)
	tracker.forgetUnreportedSnapshots(installed, existed)
	trackCreatedHookFiles(tracker, installed, existed)
	for _, path := range stageableInstalledPaths(repo, slices.Concat(installed, stageOnly)) {
		tracker.trackForceStage(path)
	}
	tracker.stageAll()
	assert.Equal(t, ".codex/hooks.json\n.codex/rules/sageox.rules", git(t, repo, "ls-files", "--", ".codex"))

	edits := map[string]string{hooks: `{"hooks":{}}`, rules: "# my policy\n"}
	for path, edit := range edits {
		require.NoError(t, os.WriteFile(path, []byte(edit), 0o644))
	}
	tracker.rollback(true)
	for path, edit := range edits {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, edit, string(got))
	}
	assert.Empty(t, git(t, repo, "ls-files", "--", ".codex"))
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

	existed := snapshotPreexistingCodexFiles(tracker, repoRoot, map[string]bool{"codex": true})

	assert.Empty(t, existed)
	require.NoError(t, os.WriteFile(external, []byte("changed while init waited\n"), 0o644))
	tracker.rollback(true)
	got, err := os.ReadFile(external)
	require.NoError(t, err)
	assert.Equal(t, "changed while init waited\n", string(got), "rollback must not rewrite a file outside the repository")
}

// Forcing a path out of the index is right only when it was NOT in the index
// before init. When it was, `git rm --cached -f` would stage its deletion and
// lose the user's staged edit. In a SHA-256 repository the exact-entry restore
// cannot run, so rollback falls through to the removal: it must not force there.
// Failure prevented: an aborted init stages the deletion of a tracked file.
func TestInitTracker_RollbackNeverForcesATrackedPathOutOfTheIndex(t *testing.T) {
	repoRoot := t.TempDir()
	init := exec.Command("git", "init", "--object-format=sha256")
	init.Dir = repoRoot
	if out, err := init.CombinedOutput(); err != nil {
		t.Skipf("this git cannot create a SHA-256 repository: %s", out)
	}
	git(t, repoRoot, "config", "user.email", "t@example.com")
	git(t, repoRoot, "config", "user.name", "t")
	file := filepath.Join(repoRoot, "tracked.txt")
	require.NoError(t, os.WriteFile(file, []byte("v1\n"), 0o644))
	git(t, repoRoot, "add", "tracked.txt")
	git(t, repoRoot, "commit", "-q", "-m", "v1")
	// the user's own staged edit
	require.NoError(t, os.WriteFile(file, []byte("v2 staged by the user\n"), 0o644))
	git(t, repoRoot, "add", "tracked.txt")

	tracker := newInitTracker(repoRoot)
	tracker.trackModifiedFile(file)
	// init rewrites and stages the file
	require.NoError(t, os.WriteFile(file, []byte("v3 from init\n"), 0o644))
	tracker.trackForceStage(file)
	git(t, repoRoot, "add", "--force", "--", "tracked.txt")

	tracker.rollback(true)

	status := git(t, repoRoot, "status", "--porcelain")
	assert.NotContains(t, status, "D  tracked.txt", "rollback must not stage the deletion of a tracked file")
	assert.Contains(t, git(t, repoRoot, "ls-files"), "tracked.txt")
	// the exact pre-init entry comes back; the 40-digit zero ID that update-index
	// needs in SHA-1 repositories is rejected here, so this needs the 64-digit one
	assert.Equal(t, "v2 staged by the user", git(t, repoRoot, "show", ":tracked.txt"),
		"the user's staged edit must survive an aborted init")
}

// A snapshot promises to restore what the adapter changed. When the adapter
// refuses to write (invalid JSON in hooks.json, say) it reports nothing, and a
// rollback that still restored the snapshot would overwrite edits the user saved
// while init waited on a prompt. Failure prevented: a canceled init erases the
// user's own hook edits.
func TestInitTracker_RollbackLeavesAFileTheAdapterNeverReported(t *testing.T) {
	repoRoot := t.TempDir()
	hooks := filepath.Join(repoRoot, ".codex", "hooks.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(hooks), 0o755))
	require.NoError(t, os.WriteFile(hooks, []byte("{ not json"), 0o644))
	tracker := newInitTracker(repoRoot)
	existed := snapshotPreexistingCodexFiles(tracker, repoRoot, map[string]bool{"codex": true})
	require.True(t, existed[hooks])

	// init waits on a prompt; the user fixes the file; the adapter reported nothing
	require.NoError(t, os.WriteFile(hooks, []byte(`{"hooks":{}}`+"\n"), 0o644))
	tracker.forgetUnreportedSnapshots(nil, existed)
	tracker.rollback(true)

	got, err := os.ReadFile(hooks)
	require.NoError(t, err)
	assert.Equal(t, `{"hooks":{}}`+"\n", string(got), "rollback must not restore a file init never changed")

	// a file the adapter did report is still restored
	tracker = newInitTracker(repoRoot)
	existed = snapshotPreexistingCodexFiles(tracker, repoRoot, map[string]bool{"codex": true})
	require.NoError(t, os.WriteFile(hooks, []byte("changed by the adapter\n"), 0o644))
	tracker.forgetUnreportedSnapshots([]string{hooks}, existed)
	tracker.rollback(true)
	got, err = os.ReadFile(hooks)
	require.NoError(t, err)
	assert.Equal(t, `{"hooks":{}}`+"\n", string(got))
}

// When git cannot say what was staged before init, the index is left alone:
// guessing could stage a deletion.
func TestInitTracker_RollbackLeavesAPathWhoseIndexStateIsUnknown(t *testing.T) {
	repoRoot := t.TempDir()
	git(t, repoRoot, "init")
	git(t, repoRoot, "config", "user.email", "t@example.com")
	git(t, repoRoot, "config", "user.name", "t")
	file := filepath.Join(repoRoot, "tracked.txt")
	require.NoError(t, os.WriteFile(file, []byte("v1\n"), 0o644))
	git(t, repoRoot, "add", "tracked.txt")
	git(t, repoRoot, "commit", "-q", "-m", "v1")

	tracker := newInitTracker(repoRoot)
	// no snapshot was taken: the pre-init index state is unknown
	tracker.createdFiles = append(tracker.createdFiles, file)

	tracker.rollback(true)

	assert.Contains(t, git(t, repoRoot, "ls-files"), "tracked.txt")
	assert.NotContains(t, git(t, repoRoot, "status", "--porcelain"), "D  tracked.txt")
}

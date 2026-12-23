//go:build !short

package main

import (
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/skillmanager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	userClaudeSettings = `{"model":"opus","permissions":{"allow":["Bash(make test)"]}}`
	userHooksJSON      = `{"hooks":{"PreToolUse":[{"matcher":"","hooks":[{"type":"command","command":"echo mine"}]}]}}`
	userInstructions   = "# House rules\n\nRun the tests.   \n\n\n"
)

// buildAdapters builds real adapters into one directory and points ox at it.
func buildAdapters(t *testing.T, names ...string) {
	t.Helper()
	dir := t.TempDir()
	args := []string{"build", "-o", dir + string(filepath.Separator)}
	for _, name := range names {
		args = append(args, "./cmd/ox-adapter-"+name)
		adapters.Unregister(name)
		t.Cleanup(func() { adapters.Unregister(name) })
	}
	build := exec.Command("go", args...)
	build.Dir = findModuleRoot(t)
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	t.Setenv("OX_ADAPTER_PATH", dir)
}

func rejectRegistration(env *oxE2E, beforeReply func()) {
	env.OnRegister(func(api.RepoInitRequest) (int, any) {
		if beforeReply != nil {
			beforeReply()
		}
		return http.StatusForbidden, map[string]any{"success": false, "error": "you don't have access to this repository"}
	})
}

// worktree maps every file outside .git to its mode and content, so a test
// catches a file init left behind as well as one it changed or deleted.
func worktree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel) // the fixtures use slashes on every OS
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			files[rel] = "-> " + target
			return err
		}
		if filepath.Base(path) == "skills-apply.lock" {
			return nil // an empty lock file, kept so that two ox processes never lock different ones
		}
		data, err := os.ReadFile(path)
		files[rel] = fmt.Sprintf("%v\n%s", info.Mode(), data)
		return err
	}))
	return files
}

// A refused registration must leave the repository as it was, for every AI
// coworker ox configures: files that existed come back byte for byte with their
// permissions and git state, and files init created are gone.
// Failure prevented: a failed init deletes the user's settings (GH #854).
func TestRunInit_RefusedRegistrationRestoresAgentFiles(t *testing.T) {
	skipIntegration(t)
	claude := map[string]string{
		".claude/settings.json": userClaudeSettings,
		// holds an old ox hook, which init removes from this file
		".claude/settings.local.json": `{"hooks":{"SessionStart":[{"matcher":"","hooks":[{"type":"command",` +
			`"command":"ox agent prime"}]}]},"permissions":{"allow":["Bash(ls)"]}}`,
		"CLAUDE.md": userInstructions,
	}
	// init adds its rules to an ignore file in every agent directory that exists,
	// whichever AI coworker is selected
	for _, f := range scopedIgnoreFiles() {
		claude[f.Dir+"/.gitignore"] = "scratch/\n"
	}
	// one user file for each path an adapter writes in the repository
	external := map[string]string{
		".codex/hooks.json":                       userHooksJSON,
		".cursor/hooks.json":                      `{"version":1,"hooks":{"stop":[{"command":"echo mine"}]}}`,
		".factory/settings.json":                  userHooksJSON,
		".gemini/settings.json":                   userHooksJSON,
		".agents/hooks.json":                      `{"mine":{"PreToolUse":[]}}`,
		".agents/plugins/sageox/plugin.json":      `{"name":"sageox","x-ox-managed":true,"version":"0"}`,
		".agents/plugins/sageox/hooks/hooks.json": userHooksJSON,
		".omp/AGENTS.md":                          userInstructions,
		"AGENTS.md":                               userInstructions, // Amp and Pi
		"CONVENTIONS.md":                          userInstructions, // Aider
	}
	externalNames := []string{"codex", "cursor", "droid", "gemini", "antigravity", "goose", "amp", "pi", "omp", "aider", "opencode"}
	buildAdapters(t, append(externalNames, "claude-code")...)
	// OpenCode replaces only the plugin an earlier ox shipped, so start from that one
	scratch := t.TempDir()
	require.NoError(t, InstallProjectOpenCodeHooks(scratch))
	plugin, err := os.ReadFile(filepath.Join(scratch, ".opencode", "plugin", "ox-prime.ts"))
	require.NoError(t, err)
	external[".opencode/plugin/ox-prime.ts"] = strings.Replace(string(plugin), "await $", "await ", 1)

	for _, tc := range []struct {
		name, agents string
		files        map[string]string
	}{
		{"claude-code", "claude-code", claude},
		{"external", strings.Join(externalNames, ","), external},
	} {
		for _, state := range []string{"absent", "untracked", "staged", "committed"} {
			t.Run(tc.name+"/"+state, func(t *testing.T) {
				env := newOxE2E(t)
				withInitFlags(t, env.TeamID)
				initAgentsFlag = tc.agents

				if state != "absent" {
					for rel, content := range tc.files {
						path := filepath.Join(env.Root, rel)
						require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
						require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
						if state != "untracked" {
							git(t, env.Root, "add", "-f", rel)
						}
						if state == "staged" && !strings.HasSuffix(rel, ".ts") {
							// the staged version and the file differ
							require.NoError(t, os.WriteFile(path, []byte(content+"\n"), 0o600))
						}
					}
					if state == "committed" {
						git(t, env.Root, "commit", "-qm", "add settings")
					}
				}
				before := worktree(t, env.Root)
				index := git(t, env.Root, "ls-files", "--stage")
				rejectRegistration(env, func() {
					// without this, an adapter that wrote nothing would pass as restored
					during := worktree(t, env.Root)
					for rel := range tc.files {
						if state == "absent" && filepath.Base(rel) == ".gitignore" {
							continue // written only where its directory exists
						}
						assert.Contains(t, during, rel)
						assert.NotEqual(t, before[rel], during[rel], "init must have written %s", rel)
					}
				})

				require.Error(t, runInit())
				require.Len(t, env.InitRequests(), 1, "init must reach registration")

				after := worktree(t, env.Root)
				for rel, want := range before {
					assert.Equal(t, want, after[rel], "%s must come back as it was", rel)
				}
				for rel := range after {
					assert.Contains(t, before, rel, "init must not leave %s behind", rel)
				}
				assert.Equal(t, index, git(t, env.Root, "ls-files", "--stage"))
			})
		}
	}
}

// The rollback restores what the installers changed, not what the user did while
// init waited: a file that was already current keeps an edit saved meanwhile.
func TestRunInit_RefusedRegistrationKeepsEditsToUntouchedFiles(t *testing.T) {
	env := newOxE2E(t)
	withInitFlags(t, env.TeamID)
	initAgentsFlag = "claude-code"
	t.Setenv("OX_ADAPTER_PATH", t.TempDir())
	require.NoError(t, InstallProjectClaudeHooks(env.Root))
	settings := filepath.Join(env.Root, ".claude", "settings.json")
	local := filepath.Join(env.Root, ".claude", "settings.local.json")
	rejectRegistration(env, func() {
		assert.NoError(t, os.WriteFile(settings, []byte(userClaudeSettings), 0o644))
		assert.NoError(t, os.WriteFile(local, []byte(`{"model":"opus"}`), 0o644))
	})

	require.Error(t, runInit())

	got, err := os.ReadFile(settings)
	require.NoError(t, err)
	assert.Equal(t, userClaudeSettings, string(got))
	got, err = os.ReadFile(local)
	require.NoError(t, err)
	assert.Equal(t, `{"model":"opus"}`, string(got))
}

// A checkout can hold a link where ox keeps its own files, pointing at a pipe or
// a device. Failure prevented: ox init waits on it forever.
func TestRunInit_DoesNotHangOnALinkToAPipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	env := newOxE2E(t)
	withInitFlags(t, env.TeamID)
	initAgentsFlag = "claude-code"
	t.Setenv("OX_ADAPTER_PATH", t.TempDir())
	pipe := filepath.Join(t.TempDir(), "pipe")
	require.NoError(t, exec.Command("mkfifo", pipe).Run())
	for _, link := range []string{skillmanager.LockPath(env.Root), filepath.Join(env.Root, ".claude", ".gitignore")} {
		require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
		require.NoError(t, os.Symlink(pipe, link))
	}
	rejectRegistration(env, nil)

	done := make(chan error, 1)
	go func() { done <- runInit() }()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("init waits on the pipe")
	}
}

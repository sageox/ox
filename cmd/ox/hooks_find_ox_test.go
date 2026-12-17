package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHooksRunOxThatIsOffPATH runs the installed Claude Code hook command and
// an installed git hook under a real sh, with stub ox binaries in the places a
// person can have one. A hook gets the PATH its AI coding tool was started
// with, which often lacks ox's install directory.
//
// Failures prevented: a session goes unrecorded or a commit loses its trailer
// although ox is installed (issue #1280); a hook runs a stale ox, an unrelated
// program named ox, or an ox from the checkout.
func TestHooksRunOxThatIsOffPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs POSIX hook text and shell-script stubs; Windows permission bits cannot make a stub non-executable")
	}
	skipIntegration(t) // Starts a real sh for every case, about 3s in all.

	type env struct {
		home, path, gobin string
	}
	// Paths are relative to a fresh directory per case. "usr-local" and
	// "homebrew" stand in for /usr/local/bin and /opt/homebrew/bin, so a real
	// ox on the machine that runs the test is never found or started.
	cases := []struct {
		name  string
		files map[string]os.FileMode
		dirs  []string
		env   env
		want  string // stub that must run; empty means no ox may run
	}{
		{name: "installer directory", files: stubs("home/.local/bin/ox"), want: "home/.local/bin/ox"},
		{name: "go install directory", files: stubs("home/go/bin/ox"), want: "home/go/bin/ox"},
		{name: "GOBIN", files: stubs("gobin/ox"), env: env{gobin: "gobin"}, want: "gobin/ox"},
		{name: "directory with a space", files: stubs("go tools/ox"), env: env{gobin: "go tools"}, want: "go tools/ox"},
		{
			name:  "current installer build beats a leftover go build",
			files: stubs("home/.local/bin/ox", "home/go/bin/ox"),
			want:  "home/.local/bin/ox",
		},
		{
			name:  "current installer build beats a leftover go build reached through GOBIN",
			files: stubs("home/.local/bin/ox", "home/go/bin/ox"),
			env:   env{gobin: "home/go/bin"},
			want:  "home/.local/bin/ox",
		},
		{
			name:  "ox on PATH beats every install directory",
			files: stubs("on-path/ox", "home/.local/bin/ox"),
			env:   env{path: "on-path"},
			want:  "on-path/ox",
		},
		{
			name:  "usr-local with ox's adapter",
			files: stubs("usr-local/ox", "usr-local/ox-adapter-claude-code"),
			want:  "usr-local/ox",
		},
		{
			name:  "homebrew with ox's adapter",
			files: stubs("homebrew/ox", "homebrew/ox-adapter-claude-code"),
			want:  "homebrew/ox",
		},
		{name: "unrelated ox in usr-local", files: stubs("usr-local/ox")},
		{name: "unrelated ox in homebrew", files: stubs("homebrew/ox")},
		{name: "relative GOBIN", files: stubs("cwd/bin/ox"), env: env{gobin: "RELATIVE:bin"}},
		{name: "colon in HOME", files: stubs("a:b/.local/bin/ox", "cwd/b/.local/bin/ox"), env: env{home: "a:b"}},
		{name: "no HOME", files: stubs("home/.local/bin/ox"), env: env{home: "UNSET"}},
		{name: "ox is not executable", files: map[string]os.FileMode{"home/.local/bin/ox": 0o644}},
		{name: "ox is a directory", dirs: []string{"home/.local/bin/ox"}},
		{name: "no ox anywhere"},
	}

	hooks := []struct {
		name   string
		script func(t *testing.T, root string) string
		args   string // what ox must be called with
	}{
		{
			name:   "Claude Code",
			script: func(*testing.T, string) string { return oxHookCommandForEvent("SessionStart") },
			args:   "agent hook SessionStart",
		},
		{
			name: "git",
			// set -eu, then a line of the user's own hook after ox's section:
			// ox's section must not abort it or change the PATH it sees.
			script: func(t *testing.T, root string) string {
				return "set -eu\n" + oxPostCommitSection + "\nprintf '%s' \"$PATH\" > \"" + root + "/path-after\"\n"
			},
			args: "hooks post-commit",
		},
	}

	for _, hook := range hooks {
		for _, tc := range cases {
			t.Run(hook.name+"/"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				for name, mode := range tc.files {
					path := filepath.Join(root, name)
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					body := "#!/bin/sh\nprintf '%s | %s\\n' \"$0\" \"$*\" >> \"" + root + "/calls\"\n"
					require.NoError(t, os.WriteFile(path, []byte(body), mode))
				}
				for _, dir := range append(tc.dirs, "cwd", "home") {
					require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
				}

				path := "/usr/bin:/bin"
				if tc.env.path != "" {
					path = filepath.Join(root, tc.env.path) + ":" + path
				}
				vars := []string{"PATH=" + path, "SHELL=/bin/zsh"}
				switch tc.env.home {
				case "":
					vars = append(vars, "HOME="+filepath.Join(root, "home"))
				case "UNSET":
				default:
					vars = append(vars, "HOME="+filepath.Join(root, tc.env.home))
				}
				if rel, ok := strings.CutPrefix(tc.env.gobin, "RELATIVE:"); ok {
					vars = append(vars, "GOBIN="+rel)
				} else if tc.env.gobin != "" {
					vars = append(vars, "GOBIN="+filepath.Join(root, tc.env.gobin))
				}

				script := strings.NewReplacer(
					"/usr/local/bin", filepath.Join(root, "usr-local"),
					"/opt/homebrew/bin", filepath.Join(root, "homebrew"),
				).Replace(hook.script(t, root))

				cmd := exec.Command("/bin/sh", "-c", script)
				cmd.Dir = filepath.Join(root, "cwd")
				cmd.Env = vars
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "hook failed: %s", out)

				calls, err := os.ReadFile(filepath.Join(root, "calls"))
				if tc.want == "" {
					require.ErrorIs(t, err, os.ErrNotExist, "no ox may run, got %s", calls)
				} else {
					require.NoError(t, err, "no ox ran; hook printed: %s", out)
					assert.Equal(t, filepath.Join(root, tc.want)+" | "+hook.args+"\n", string(calls))
				}

				if hook.name == "git" {
					after, err := os.ReadFile(filepath.Join(root, "path-after"))
					require.NoError(t, err, "the user's line after ox's section did not run: %s", out)
					assert.Equal(t, path, string(after), "ox's section changed PATH for the rest of the hook")
				}
			})
		}
	}
}

func stubs(paths ...string) map[string]os.FileMode {
	files := make(map[string]os.FileMode, len(paths))
	for _, p := range paths {
		files[p] = 0o755
	}
	return files
}

// Failure prevented: ox tells its own Claude Code hooks apart by the literal
// "ox agent hook". A command without it is added again on every prime.
func TestClaudeHookCommandIsRecognizedAsOx(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, InstallProjectClaudeHooks(root))
	first, err := os.ReadFile(getSharedClaudeSettingsPath(root))
	require.NoError(t, err)
	require.NoError(t, InstallProjectClaudeHooks(root))
	second, err := os.ReadFile(getSharedClaudeSettingsPath(root))
	require.NoError(t, err)

	assert.Equal(t, string(first), string(second), "a second install must add nothing")
	assert.True(t, HasProjectClaudeHooks(root))
	for _, event := range claudeLifecycleEvents {
		assert.Contains(t, oxHookCommandForEvent(event), "ox agent hook "+event)
	}
}

// Failure prevented: a clone set up by an older ox keeps git hooks that run ox
// only when it is on PATH, so its commits never get a SageOx-Session trailer
// and doctor reports the hooks as fine.
func TestCheckGitCommitHooks_UpdatesSectionsFromAnOlderOx(t *testing.T) {
	skipIntegration(t) // Real git repository and hook installation.
	const before = "#!/bin/sh\necho mine-before\n\n"
	const after = "\necho mine-after\n"

	older := func(spec hookSpec) string { return before + spec.outdatedSection() + after }
	edited := func(spec hookSpec) string {
		return before + strings.Replace(spec.outdatedSection(), "|| true", "|| echo mine", 1) + after
	}

	for _, tt := range []struct {
		name    string
		content func(hookSpec) string
		remove  string
		warning string
		fixed   string
		updated bool
	}{
		{
			name:    "older ox",
			content: older,
			warning: "prepare-commit-msg, post-commit, post-rewrite, pre-push hooks out of date",
			fixed:   "updated prepare-commit-msg, post-commit, post-rewrite, pre-push hooks",
			updated: true,
		},
		{
			name:    "older ox and one hook missing",
			content: older,
			remove:  prePushHookName,
			fixed:   "installed pre-push hook; updated prepare-commit-msg, post-commit, post-rewrite hooks",
			updated: true,
		},
		{name: "section edited by hand", content: edited},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, _ := gitHooksWorktree(t)
			require.NoError(t, config.SaveProjectConfig(root, config.GetDefaultProjectConfig()))
			hooksDir := filepath.Join(root, ".git", "hooks")
			require.NoError(t, os.MkdirAll(hooksDir, 0o755))
			for _, spec := range allHookSpecs() {
				require.NoError(t, os.WriteFile(filepath.Join(hooksDir, spec.name), []byte(tt.content(spec)), 0o755))
			}
			if tt.remove != "" {
				require.NoError(t, os.Remove(filepath.Join(hooksDir, tt.remove)))
			}
			t.Chdir(root)

			if tt.warning != "" {
				result := checkGitCommitHooks(false)
				assert.True(t, result.warning)
				assert.Equal(t, tt.warning, result.message)
				assert.Contains(t, result.detail, "ox doctor --fix")
			}

			result := checkGitCommitHooks(true)
			assert.True(t, result.passed)
			assert.False(t, result.warning)
			if tt.fixed != "" {
				assert.Equal(t, tt.fixed, result.message)
			}

			for _, spec := range allHookSpecs() {
				got, err := os.ReadFile(filepath.Join(hooksDir, spec.name))
				require.NoError(t, err)
				switch {
				case spec.name == tt.remove:
					assert.Equal(t, "#!/bin/sh\n"+spec.section+"\n", string(got))
				case tt.updated:
					assert.Equal(t, before+spec.section+after, string(got))
				default:
					assert.Equal(t, tt.content(spec), string(got))
				}
			}

			again := checkGitCommitHooks(false)
			assert.True(t, again.passed)
			assert.False(t, again.warning)
		})
	}
}

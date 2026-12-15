package codexpaths

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/testguard"
	"github.com/stretchr/testify/require"
)

// Codex's data directory is $CODEX_HOME when set, made absolute so a
// relative setting names the same place from any working directory, and
// .codex under the user's home otherwise. Neither known is an error, never a
// guessed root.
func TestHome(t *testing.T) {
	userHome := t.TempDir()
	custom := t.TempDir()
	relative, err := filepath.Abs("codex-work")
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		env, userHome, want string
		err                 error
	}{
		"the default":           {"", userHome, filepath.Join(userHome, ".codex"), nil},
		"CODEX_HOME":            {custom, userHome, custom, nil},
		"a relative CODEX_HOME": {"codex-work", userHome, relative, nil},
		"CODEX_HOME, no home":   {custom, "", custom, nil},
		"neither":               {"", "", "", ErrNoHome},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CODEX_HOME", tc.env)
			got, err := Home(tc.userHome)
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, got)
			if tc.err == nil {
				sessions, err := SessionsDir(tc.userHome)
				require.NoError(t, err)
				require.Equal(t, filepath.Join(tc.want, "sessions"), sessions)
			} else {
				_, err := SessionsDir(tc.userHome)
				require.ErrorIs(t, err, tc.err)
			}
		})
	}
}

// A missing project root must never pick up the caller's own .codex layer.
func TestHasProjectLayer(t *testing.T) {
	root := t.TempDir()
	layer := filepath.Join(root, ".codex")
	present, err := HasProjectLayer(root)
	require.NoError(t, err)
	require.False(t, present)

	require.NoError(t, os.WriteFile(layer, nil, 0o600))
	present, err = HasProjectLayer(root)
	require.Error(t, err)
	require.False(t, present)
	require.NoError(t, os.Remove(layer))
	require.NoError(t, os.Mkdir(layer, 0o755))
	present, err = HasProjectLayer(root)
	require.NoError(t, err)
	require.True(t, present)

	t.Chdir(root)
	present, err = HasProjectLayer("")
	require.NoError(t, err)
	require.False(t, present)
}

// A .git file can also point to a standalone Git directory. Its parent is
// not a checkout and must never supply hook definitions.
func TestProjectHookRootKeepsSeparateGitDirLocal(t *testing.T) {
	root := t.TempDir()
	require.Empty(t, ProjectHookRoot(""))
	require.Equal(t, root, ProjectHookRoot(root))

	for _, name := range []string{"repo.git", ".git"} {
		root := t.TempDir()
		cmd := exec.Command("git", "--git-dir", filepath.Join(root, ".git"), "init", "-q", "--separate-git-dir", filepath.Join(t.TempDir(), name))
		cmd.Dir = root
		cmd.Env = testguard.MinimalEnv([]string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"})
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.FileExists(t, filepath.Join(root, ".git"))
		require.Equal(t, root, ProjectHookRoot(root), name)
	}
}

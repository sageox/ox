package codexpaths

import (
	"path/filepath"
	"testing"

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

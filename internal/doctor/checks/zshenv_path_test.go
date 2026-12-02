package checks

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The block skips the export when the directory is already a PATH entry, so a
// nested zsh does not add it again.
const testBlock = "# >>> ox >>>\n" +
	`case ":$PATH:" in *":/opt/ox/bin:"*) ;; *) export PATH="$PATH:/opt/ox/bin" ;; esac` + "\n" +
	"# <<< ox <<<\n"

func TestEnsureZshenvPath(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T, home string)
		env        map[string]string
		wantFile   func(t *testing.T, got string)
		wantChange bool
		wantAlread bool
		wantReason string // substring; empty means the write happened or was a no-op
	}{
		{
			name:       "creates .zshenv when missing",
			wantChange: true,
			wantFile: func(t *testing.T, got string) {
				assert.Equal(t, testBlock, got)
			},
		},
		{
			name: "appends after existing content on its own line",
			setup: func(t *testing.T, home string) {
				// no trailing newline: the block must not glue onto the last line
				require.NoError(t, os.WriteFile(filepath.Join(home, ".zshenv"), []byte("export EDITOR=vim"), 0o644))
			},
			wantChange: true,
			wantFile: func(t *testing.T, got string) {
				assert.Equal(t, "export EDITOR=vim\n\n"+testBlock, got)
			},
		},
		{
			name: "leaves a file that already has the block untouched",
			setup: func(t *testing.T, home string) {
				require.NoError(t, os.WriteFile(filepath.Join(home, ".zshenv"), []byte("a=1\n"+testBlock), 0o644))
			},
			wantAlread: true,
			wantFile: func(t *testing.T, got string) {
				assert.Equal(t, "a=1\n"+testBlock, got)
			},
		},
		{
			name: "rewrites the block when ox moved to another directory",
			setup: func(t *testing.T, home string) {
				old := zshenvBlock("/old/bin")
				require.NoError(t, os.WriteFile(filepath.Join(home, ".zshenv"), []byte("a=1\n"+old+"b=2\n"), 0o644))
			},
			wantChange: true,
			wantFile: func(t *testing.T, got string) {
				assert.Equal(t, "a=1\n"+testBlock+"b=2\n", got)
			},
		},
		{
			// a block written before the guard existed adds its directory on every nested shell
			name: "rewrites an unguarded block for the same directory to the guarded form",
			setup: func(t *testing.T, home string) {
				unguarded := "# >>> ox >>>\nexport PATH=\"$PATH:/opt/ox/bin\"\n# <<< ox <<<\n"
				require.NoError(t, os.WriteFile(filepath.Join(home, ".zshenv"), []byte("a=1\n"+unguarded), 0o644))
			},
			wantChange: true,
			wantFile: func(t *testing.T, got string) {
				assert.Equal(t, "a=1\n"+testBlock, got)
			},
		},
		{
			name: "refuses an unterminated block rather than guess where it ends",
			setup: func(t *testing.T, home string) {
				require.NoError(t, os.WriteFile(filepath.Join(home, ".zshenv"), []byte("# >>> ox >>>\nexport PATH=x\n"), 0o644))
			},
			wantReason: "unterminated",
			wantFile: func(t *testing.T, got string) {
				assert.Equal(t, "# >>> ox >>>\nexport PATH=x\n", got)
			},
		},
		{
			name:       "opt-out env var writes nothing",
			env:        map[string]string{NoModifyPathEnv: "1"},
			wantReason: NoModifyPathEnv,
		},
		{
			name:       "ZDOTDIR means zsh reads a different file",
			env:        map[string]string{"ZDOTDIR": "/somewhere/else"},
			wantReason: "ZDOTDIR",
		},
		{
			name: "a symlinked .zshenv belongs to a dotfile manager",
			setup: func(t *testing.T, home string) {
				target := filepath.Join(home, "dotfiles-zshenv")
				require.NoError(t, os.WriteFile(target, []byte("managed=1\n"), 0o644))
				require.NoError(t, os.Symlink(target, filepath.Join(home, ".zshenv")))
			},
			wantReason: "symlink",
			wantFile: func(t *testing.T, got string) {
				assert.Equal(t, "managed=1\n", got)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("ZDOTDIR", "")
			t.Setenv(NoModifyPathEnv, "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if tc.setup != nil {
				tc.setup(t, home)
			}

			got := EnsureZshenvPath(home, "/opt/ox/bin")

			assert.Equal(t, filepath.Join(home, ".zshenv"), got.Path)
			assert.Equal(t, tc.wantChange, got.Changed, "Changed")
			assert.Equal(t, tc.wantAlread, got.Already, "Already")
			if tc.wantReason == "" {
				assert.Empty(t, got.Reason)
			} else {
				assert.Contains(t, got.Reason, tc.wantReason)
			}
			if tc.wantFile != nil {
				data, err := os.ReadFile(filepath.Join(home, ".zshenv"))
				require.NoError(t, err)
				tc.wantFile(t, string(data))
			}
			if tc.wantReason != "" && tc.wantFile == nil {
				assert.NoFileExists(t, filepath.Join(home, ".zshenv"))
			}
		})
	}
}

func TestEnsureZshenvPath_IsIdempotent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")

	first := EnsureZshenvPath(home, "/opt/ox/bin")
	second := EnsureZshenvPath(home, "/opt/ox/bin")

	assert.True(t, first.Changed)
	assert.False(t, second.Changed)
	assert.True(t, second.Already)
	data, err := os.ReadFile(filepath.Join(home, ".zshenv"))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(data), "# >>> ox >>>"))
}

// A directory named with $ or a backtick must read as text in a startup file
// that runs on every shell, never as code (issue #1162).
func TestEnsureZshenvPath_EscapesTheDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")

	EnsureZshenvPath(home, "/opt/$(touch pwned)/`id`/bin")

	data, err := os.ReadFile(filepath.Join(home, ".zshenv"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "export PATH=\"$PATH:/opt/\\$(touch pwned)/\\`id\\`/bin\"")
	// the guard's pattern reads the directory as text too
	assert.Contains(t, string(data), "*\":/opt/\\$(touch pwned)/\\`id\\`/bin:\"*)")
}

// A directory where the file belongs fails the read on every platform; the
// installer must report it and carry on, never fail the install.
func TestEnsureZshenvPath_UnreadableTargetIsNotAnError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")
	require.NoError(t, os.Mkdir(filepath.Join(home, ".zshenv"), 0o755))

	got := EnsureZshenvPath(home, "/opt/ox/bin")

	assert.False(t, got.Changed)
	assert.False(t, got.Already)
	assert.Contains(t, got.Reason, "could not read")
}

// A newline in the directory would end the export line early and put the rest
// in a file every zsh runs. Failure prevented: a crafted install path becomes
// code in ~/.zshenv.
func TestEnsureZshenvPath_RefusesADirectoryThatBreaksOutOfOnePathEntry(t *testing.T) {
	for name, dir := range map[string]string{
		"newline":         "/opt/ox\nrm -rf ~\n/bin",
		"carriage return": "/opt/ox\rbin",
		// a colon splits one directory into two PATH entries, the second relative
		"colon": "/opt/ox:v1/bin",
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("ZDOTDIR", "")
			t.Setenv(NoModifyPathEnv, "")

			got := EnsureZshenvPath(home, dir)

			assert.False(t, got.Changed)
			assert.Contains(t, got.Reason, "colon")
			assert.NoFileExists(t, filepath.Join(home, ".zshenv"))
		})
	}
}

// A startup file other users can write is a way to run commands as the user.
// Failure prevented: a group-writable ~/.zshenv created under umask 0002.
func TestEnsureZshenvPath_NewFileIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on Windows")
	}
	home := t.TempDir()
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")

	EnsureZshenvPath(home, "/opt/ox/bin")

	info, err := os.Stat(filepath.Join(home, ".zshenv"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// An existing file keeps the mode its owner chose.
func TestEnsureZshenvPath_ExistingFileKeepsItsMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on Windows")
	}
	home := t.TempDir()
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")
	path := filepath.Join(home, ".zshenv")
	require.NoError(t, os.WriteFile(path, []byte("a=1\n"), 0o644))
	require.NoError(t, os.Chmod(path, 0o644))

	got := EnsureZshenvPath(home, "/opt/ox/bin")

	require.True(t, got.Changed, "the block must have been written: %q", got.Reason)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `export PATH="$PATH:/opt/ox/bin"`)
	assert.Contains(t, string(data), "a=1\n", "the user's own lines stay")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

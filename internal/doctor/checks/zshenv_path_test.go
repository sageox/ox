package checks

import (
	"context"
	"os"
	"os/exec"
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
	`case ":$PATH:" in *":/opt/ox/bin:"*) ;; *) export PATH="${PATH:+$PATH:}/opt/ox/bin" ;; esac` + "\n" +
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
	assert.Contains(t, string(data), "export PATH=\"${PATH:+$PATH:}/opt/\\$(touch pwned)/\\`id\\`/bin\"")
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
	assert.Contains(t, string(data), `export PATH="${PATH:+$PATH:}/opt/ox/bin"`)
	assert.Contains(t, string(data), "a=1\n", "the user's own lines stay")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

func TestMigrateZshenvBlock(t *testing.T) {
	legacy := func(dir string) string {
		return "# >>> ox >>>\nexport PATH=\"$PATH:" + dir + "\"\n# <<< ox <<<\n"
	}
	tests := []struct {
		name       string
		content    string // "" means no file
		env        map[string]string
		want       string // expected file content
		wantChange bool
	}{
		{
			name:       "adds the guard and keeps the directory",
			content:    "a=1\n" + legacy("/opt/ox/bin") + "b=2\n",
			want:       "a=1\n" + zshenvBlock("/opt/ox/bin") + "b=2\n",
			wantChange: true,
		},
		{
			name:       "keeps an escaped directory byte for byte",
			content:    legacy(`/opt/\$x/\"q\"/bin`),
			want:       "# >>> ox >>>\n" + `case ":$PATH:" in *":/opt/\$x/\"q\"/bin:"*) ;; *) export PATH="${PATH:+$PATH:}/opt/\$x/\"q\"/bin" ;; esac` + "\n# <<< ox <<<\n",
			wantChange: true,
		},
		{name: "leaves a current block alone", content: zshenvBlock("/opt/ox/bin"), want: zshenvBlock("/opt/ox/bin")},
		{name: "does not create a file", content: "", want: ""},
		{name: "leaves a file without a block alone", content: "a=1\n", want: "a=1\n"},
		{
			// a person's own edit is not ours to reshape or to run twice
			name:    "leaves a hand-edited block alone",
			content: "# >>> ox >>>\nexport PATH=\"$PATH:$HOME/bin\"\nexport EXTRA=1\n# <<< ox <<<\n",
			want:    "# >>> ox >>>\nexport PATH=\"$PATH:$HOME/bin\"\nexport EXTRA=1\n# <<< ox <<<\n",
		},
		{
			name:    "leaves a line with a command substitution alone",
			content: legacy("/opt/$(touch pwned)/bin"),
			want:    legacy("/opt/$(touch pwned)/bin"),
		},
		{
			name:    "leaves an unterminated block alone",
			content: "# >>> ox >>>\nexport PATH=\"$PATH:/opt/ox/bin\"\n",
			want:    "# >>> ox >>>\nexport PATH=\"$PATH:/opt/ox/bin\"\n",
		},
		{
			name:    "honors the opt-out",
			content: legacy("/opt/ox/bin"),
			env:     map[string]string{NoModifyPathEnv: "1"},
			want:    legacy("/opt/ox/bin"),
		},
		{
			name:    "honors ZDOTDIR",
			content: legacy("/opt/ox/bin"),
			env:     map[string]string{"ZDOTDIR": "/elsewhere"},
			want:    legacy("/opt/ox/bin"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("ZDOTDIR", "")
			t.Setenv(NoModifyPathEnv, "")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			path := filepath.Join(home, ".zshenv")
			if tt.content != "" {
				require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o640))
			}

			got := MigrateZshenvBlock(home)

			assert.Equal(t, tt.wantChange, got.Changed, got.Reason)
			if tt.want == "" {
				assert.NoFileExists(t, path)
				return
			}
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(data))
			if tt.wantChange {
				info, err := os.Stat(path)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o640), info.Mode().Perm(), "permissions are kept")
			}
		})
	}
}

func TestMigrateZshenvBlock_SymlinkIsLeftToTheDotfileManager(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")
	target := filepath.Join(home, "dotfiles-zshenv")
	old := "# >>> ox >>>\nexport PATH=\"$PATH:/opt/ox/bin\"\n# <<< ox <<<\n"
	require.NoError(t, os.WriteFile(target, []byte(old), 0o644))
	if err := os.Symlink(target, filepath.Join(home, ".zshenv")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}

	got := MigrateZshenvBlock(home)

	assert.False(t, got.Changed)
	assert.Contains(t, got.Reason, "symlink")
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, old, string(data))
}

// The migrated block must do what the guard promises in a real zsh.
func TestMigrateZshenvBlock_NestedZshShellsAddTheDirectoryOnce(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	home := t.TempDir()
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")
	dir := filepath.Join(home, ".local", "bin")
	require.NoError(t, os.WriteFile(filepath.Join(home, ".zshenv"),
		[]byte("# >>> ox >>>\nexport PATH=\"$PATH:"+dir+"\"\n# <<< ox <<<\n"), 0o644))
	require.True(t, MigrateZshenvBlock(home).Changed)

	for depth := 1; depth <= 3; depth++ {
		entries := nestedZsh(t, zsh, home, depth)
		assert.Equal(t, 1, countEntry(entries, dir), "depth %d: PATH is %v", depth, entries)
	}
}

// A replacement copies only the mode bits, so a file that others can write is
// not ox's to replace. A POSIX ACL that grants write shows in those bits.
// Failure prevented: write access for one account becomes write access for a
// whole group on a file that every zsh runs.
func TestZshenvWriters_LeaveAFileThatOthersCanWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no group or world mode bits")
	}
	for _, mode := range []os.FileMode{0o660, 0o602, 0o666} {
		t.Run(mode.String(), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("ZDOTDIR", "")
			t.Setenv(NoModifyPathEnv, "")
			path := filepath.Join(home, ".zshenv")
			legacy := zshenvBlockStart + "\nexport PATH=\"$PATH:/old/bin\"\n" + zshenvBlockEnd + "\n"
			require.NoError(t, os.WriteFile(path, []byte(legacy), 0o600))
			require.NoError(t, os.Chmod(path, mode)) // past the umask

			for name, write := range map[string]func() ZshenvOutcome{
				"migrate": func() ZshenvOutcome { return MigrateZshenvBlock(home) },
				"write":   func() ZshenvOutcome { return EnsureZshenvPath(home, "/opt/ox/bin") },
			} {
				outcome := write()
				assert.False(t, outcome.Changed, name)
				assert.Contains(t, outcome.Reason, "others can write", name)
			}
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, legacy, string(data))
		})
	}
}

// sudo can keep HOME and ZDOTDIR, which then name the invoking person's files.
// Failure prevented: their .zshenv runs as root, or root leaves them a startup
// file they cannot edit.
func TestZshStartupFiles_UntouchedUnderSudo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sudo and the stub shell are unix-only")
	}
	original := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = original })
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")
	t.Setenv("SUDO_USER", "dev")
	home := isolateHome(t)
	marker := filepath.Join(t.TempDir(), "ran")
	shell := filepath.Join(t.TempDir(), "zsh")
	require.NoError(t, os.WriteFile(shell, []byte("#!/bin/sh\n: > '"+marker+"'\n"), 0o755))

	_, err := probeShellPath(context.Background(), shell, "ox")
	assert.ErrorIs(t, err, ErrShellProbeInconclusive)
	assert.NoFileExists(t, marker)

	outcome := EnsureZshenvPath(home, "/opt/ox/bin")
	assert.False(t, outcome.Changed)
	assert.Contains(t, outcome.Reason, "sudo")
	assert.NoFileExists(t, filepath.Join(home, ".zshenv"))

	// root in its own session, not through sudo, owns its home
	t.Setenv("SUDO_USER", "")
	assert.True(t, EnsureZshenvPath(home, "/opt/ox/bin").Changed)
}

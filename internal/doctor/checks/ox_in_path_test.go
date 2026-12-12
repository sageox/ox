package checks

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/doctor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOxInPathCheck_DetectsOffPathForHooksEvenWhenProcessPATHHasIt is the
// direct regression test for the bug this check exists to catch: a plain
// exec.LookPath (the process's own, possibly interactive, PATH) can resolve
// ox just fine while the non-interactive shell that AI coding tool hooks
// actually run in cannot, because PATH was only added to ~/.zshrc.
//
// The stubbed lookPath alone demonstrates what the OLD check
// (internal/doctor/checks/ox_in_path.go pre-fix, which called
// exec.LookPath and nothing else) would have reported: a false pass. The
// check under test must instead warn, using the stubbed shell probe as the
// authority.
func TestOxInPathCheck_DetectsOffPathForHooksEvenWhenProcessPATHHasIt(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")

	stubLookPath := func(string) (string, error) { return "/opt/ox/bin/ox", nil }
	stubExecutable := func() (string, error) { return "/opt/ox/bin/ox", nil }
	stubShellProbe := func(_ context.Context, _, _ string) (string, error) {
		return "", ErrNotFoundInShell
	}

	// Sanity check: this is exactly the signal the OLD check trusted, and
	// it says "found" -- which is why it returned a false pass.
	oldSignal, err := stubLookPath("ox")
	require.NoError(t, err)
	require.NotEmpty(t, oldSignal, "process PATH resolves ox -- this is what made the pre-fix check a false green")

	check := NewOxInPathCheckForTest(stubLookPath, stubShellProbe, stubExecutable)
	result := check.Run(context.Background(), false)

	assert.Equal(t, doctor.StatusWarn, result.Status)
	assert.Contains(t, result.Message, "/opt/ox/bin/ox")
	assert.Contains(t, result.Message, "not on PATH for non-interactive shells")
	assert.Contains(t, result.Fix, "~/.zshenv")
	assert.Contains(t, result.Fix, `export PATH="$PATH:/opt/ox/bin"`)
}

func TestOxInPathCheck_OffPath_MessageMatchesContractD3(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")

	check := NewOxInPathCheckForTest(
		func(string) (string, error) { return "", assertNotCalled(t) },
		func(_ context.Context, _, _ string) (string, error) { return "", ErrNotFoundInShell },
		func() (string, error) { return "/home/dev/go/bin/ox", nil },
	)
	result := check.Run(context.Background(), false)

	require.Equal(t, doctor.StatusWarn, result.Status)
	assert.Equal(t, "ox is installed at /home/dev/go/bin/ox but is not on PATH for non-interactive shells.", result.Message)
	assert.Equal(t,
		"Every zsh reads ~/.zshenv. AI coding tool hooks can miss a PATH set only in ~/.zshrc.\n"+
			"Add this line to ~/.zshenv:\n"+
			`    export PATH="$PATH:/home/dev/go/bin"`,
		result.Fix,
	)
}

// TestOxInPathCheck_NotInstalled verifies users with and without Homebrew both
// receive safe installation guidance when ox is absent.
func TestOxInPathCheck_NotInstalled(t *testing.T) {
	check := NewOxInPathCheckForTest(
		func(string) (string, error) { return "", assertErrNotFound() },
		func(_ context.Context, _, _ string) (string, error) { return "", ErrNotFoundInShell },
		func() (string, error) { return "", assertErrNotFound() },
	)
	result := check.Run(context.Background(), false)

	assert.Equal(t, doctor.StatusWarn, result.Status)
	assert.Equal(t, "ox is not installed", result.Message)
	assert.Equal(t,
		"brew install sageox/tap/ox        # recommended\n"+
			"Download a release: https://github.com/sageox/ox/releases/latest",
		result.Fix,
	)
}

func TestOxInPathCheck_Pass_WhenShellAgreesWithRunningBinary(t *testing.T) {
	check := NewOxInPathCheckForTest(
		func(string) (string, error) { return "", assertNotCalled(t) },
		func(_ context.Context, _, _ string) (string, error) { return "/usr/local/bin/ox", nil },
		func() (string, error) { return "/usr/local/bin/ox", nil },
	)
	result := check.Run(context.Background(), false)

	assert.Equal(t, doctor.StatusPass, result.Status)
}

func TestOxInPathCheck_Shadowed_WhenShellResolvesADifferentBinary(t *testing.T) {
	check := NewOxInPathCheckForTest(
		func(string) (string, error) { return "", assertNotCalled(t) },
		func(_ context.Context, _, _ string) (string, error) { return "/opt/homebrew/bin/ox", nil },
		func() (string, error) { return "/Users/dev/go/bin/ox", nil },
	)
	result := check.Run(context.Background(), false)

	assert.Equal(t, doctor.StatusWarn, result.Status)
	assert.Contains(t, result.Message, "/opt/homebrew/bin/ox")
	assert.Contains(t, result.Message, "/Users/dev/go/bin/ox")
}

// TestOxInPathCheck_InconclusiveProbe_NeverReportsAFalseFailure verifies
// that when the shell probe itself cannot run to completion (missing
// shell, permission error, timeout), the check skips rather than reporting
// a failure or a pass it cannot back up. A user's exotic shell config must
// never make `ox doctor` lie.
func TestOxInPathCheck_InconclusiveProbe_NeverReportsAFalseFailure(t *testing.T) {
	check := NewOxInPathCheckForTest(
		func(string) (string, error) { return "", assertNotCalled(t) },
		func(_ context.Context, _, _ string) (string, error) { return "", ErrShellProbeInconclusive },
		func() (string, error) { return "/usr/local/bin/ox", nil },
	)
	result := check.Run(context.Background(), false)

	assert.Equal(t, doctor.StatusSkip, result.Status)
}

// TestOxInPathCheck_OffPathFixText_PerShell covers contract D15: only zsh
// has a rc file genuinely always read by a non-interactive shell, so every
// other shell must (a) name its own rc file for editing the interactive
// shell, (b) never claim that file is "always read", and (c) carry the
// restart-the-tool line, since editing the file alone does not affect an
// already-running non-interactive invocation.
func TestOxInPathCheck_OffPathFixText_PerShell(t *testing.T) {
	// The bash row depends on the platform and on which startup files exist
	// in $HOME (issue #1162); an empty HOME gives the platform default.
	t.Setenv("HOME", t.TempDir())
	wantBash := "~/.bashrc"
	if runtime.GOOS == "darwin" {
		wantBash = "~/.bash_profile"
	}
	tests := []struct {
		name         string
		kind         shellKind
		wantFile     string
		wantLine     string
		wantsRestart bool
	}{
		{"zsh", shellZsh, "~/.zshenv", `export PATH="$PATH:/some/dir"`, false},
		{"bash", shellBash, wantBash, `export PATH="$PATH:/some/dir"`, true},
		{"fish", shellFish, "~/.config/fish/config.fish", `fish_add_path -- "/some/dir"`, true},
		{"unknown", shellUnknown, "your shell's startup file", `export PATH="$PATH:/some/dir"`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := offPathFixText(tt.kind, "/some/dir")
			assert.Contains(t, got, "Add this line to "+tt.wantFile+":")
			assert.Contains(t, got, tt.wantLine)
			if tt.kind != shellZsh {
				assert.NotContains(t, got, "~/.zshrc", "must never say .zshrc for a non-zsh shell")
				assert.NotContains(t, got, "always read", "non-zsh shells must not claim a file is always read (D15)")
			}
			if tt.wantsRestart {
				assert.Contains(t, got, nonZshRestartLine)
			} else {
				assert.NotContains(t, got, nonZshRestartLine, "zsh's ~/.zshenv is always read; no restart needed")
			}
		})
	}
}

// TestBashStartupFile covers issue #1162. A macOS terminal opens a login
// bash, which reads the first of ~/.bash_profile, ~/.bash_login and
// ~/.profile that exists and never ~/.bashrc on its own, so advising
// ~/.bashrc there left ox off PATH for a tool restarted from a new terminal.
// Naming the file that already exists keeps a new ~/.bash_profile from
// shadowing an existing ~/.profile.
func TestBashStartupFile(t *testing.T) {
	tests := []struct {
		name     string
		goos     string
		home     string
		existing []string
		want     string
	}{
		{"linux reads bashrc", "linux", "/h", []string{".bash_profile"}, "~/.bashrc"},
		{"darwin with nothing", "darwin", "/h", nil, "~/.bash_profile"},
		{"darwin with only profile", "darwin", "/h", []string{".profile"}, "~/.profile"},
		{"darwin with bash_login and profile", "darwin", "/h", []string{".bash_login", ".profile"}, "~/.bash_login"},
		{"darwin prefers bash_profile", "darwin", "/h", []string{".profile", ".bash_login", ".bash_profile"}, "~/.bash_profile"},
		{"darwin without HOME", "darwin", "", []string{".profile"}, "~/.bash_profile"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exists := func(path string) bool {
				for _, name := range tt.existing {
					if path == filepath.Join(tt.home, name) {
						return true
					}
				}
				return false
			}
			assert.Equal(t, tt.want, bashStartupFile(tt.goos, tt.home, exists))
		})
	}
}

// TestFileExists: bashStartupFile counts a regular file only.
func TestFileExists(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, ".profile")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	assert.True(t, fileExists(file))
	assert.False(t, fileExists(dir), "a directory is not a startup file")
	assert.False(t, fileExists(filepath.Join(dir, ".bash_profile")))
}

// hostileDirs are install directories whose names a shell would expand or
// run if pasted unescaped inside double quotes.
var hostileDirs = []string{
	"/opt/Go Tools/bin",
	"/opt/it's/bin",
	`/opt/$(touch PWNED)/bin`,
	"/opt/`touch PWNED`/bin",
	`/opt/a"; touch PWNED; "/bin`,
	`/opt/back\slash\"; touch PWNED; #/bin`,
	`/opt/$HOME/bin`,
}

// TestOffPathFixText_EscapesDirectoryForTheStartupFile sources the exact
// line ox doctor prints under a real POSIX shell and checks that the
// directory lands on PATH byte for byte and that nothing in its name ran.
// The person pastes this line into a file every new shell reads, so a
// directory named with $, a backtick or " must stay text (issue #1162).
func TestOffPathFixText_EscapesDirectoryForTheStartupFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, kind := range []shellKind{shellZsh, shellBash, shellUnknown} {
		for _, dir := range hostileDirs {
			t.Run(string(kind)+" "+dir, func(t *testing.T) {
				line := shellRCFor(kind).line(dir)
				work := t.TempDir()
				rc := filepath.Join(work, "rc")
				require.NoError(t, os.WriteFile(rc, []byte(line+"\n"), 0o644))

				cmd := exec.Command("sh", "-c", `PATH=/base; . ./rc; printf '%s' "$PATH"`)
				cmd.Dir = work
				cmd.Env = []string{"HOME=" + work}
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "sourcing %q failed: %s", line, out)

				assert.Equal(t, "/base:"+dir, string(out), "line %q", line)
				assert.NoFileExists(t, filepath.Join(work, "PWNED"), "line %q ran code", line)
			})
		}
	}
}

// TestOffPathFixText_FishLineEscapesDirectory runs the fish line under a
// real fish when one is installed; otherwise it checks the escaping fish
// needs: \, " and $ escaped, a backtick left alone (fish does not expand it).
func TestOffPathFixText_FishLineEscapesDirectory(t *testing.T) {
	line := shellRCFor(shellFish).line(`/opt/a"b$c` + "`d`" + `\e/bin`)
	assert.Equal(t, `fish_add_path -- "/opt/a\"b\$c`+"`d`"+`\\e/bin"`, line)

	fish, err := exec.LookPath("fish")
	if err != nil {
		t.Skip("fish not installed; escaping checked above")
	}
	for _, dir := range hostileDirs {
		t.Run(dir, func(t *testing.T) {
			work := t.TempDir()
			script := "function fish_add_path; printf '%s' $argv[2]; end; " + shellRCFor(shellFish).line(dir)
			cmd := exec.Command(fish, "--no-config", "-c", script)
			cmd.Dir = work
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			assert.Equal(t, dir, string(out))
			assert.NoFileExists(t, filepath.Join(work, "PWNED"))
		})
	}
}

func TestProbeShellPath_ShellBinaryMissing_IsInconclusive(t *testing.T) {
	_, err := probeShellPath(context.Background(), "/no/such/shell", "ox")
	assert.ErrorIs(t, err, ErrShellProbeInconclusive)
}

func TestProbeShellPath_EmptyShellPath_IsInconclusive(t *testing.T) {
	_, err := probeShellPath(context.Background(), "", "ox")
	assert.ErrorIs(t, err, ErrShellProbeInconclusive)
}

func TestProbeShellPath_ResolvesARealBinaryViaScrubbedEnv(t *testing.T) {
	// "command -v sh" should resolve even under the scrubbed PATH
	// (/usr/bin:/bin:/usr/sbin:/sbin), proving the scrub doesn't zero PATH
	// outright.
	resolved, err := probeShellPath(context.Background(), "/bin/sh", "sh")
	require.NoError(t, err)
	assert.NotEmpty(t, resolved)
}

func TestProbeShellPath_BinaryNotFound_ReturnsErrNotFoundInShell(t *testing.T) {
	_, err := probeShellPath(context.Background(), "/bin/sh", "definitely-not-a-real-binary-xyz")
	assert.ErrorIs(t, err, ErrNotFoundInShell)
}

// TestProbeShellPath_StartupOutputDoesNotMaskTheAnswer covers a shell whose
// startup file prints to stdout before the probe script runs -- an `echo` in
// ~/.zshenv is the ordinary case. The answer is the final line; treating the
// whole output as the answer would read "noise\n<sentinel>" as a resolved
// path and report a shadowed binary that does not exist, and would corrupt a
// real resolved path with the noise prefix.
func TestProbeShellPath_StartupOutputDoesNotMaskTheAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shells only")
	}
	dir := t.TempDir()
	chattyShell := filepath.Join(dir, "chatty-shell.sh")
	require.NoError(t, os.WriteFile(chattyShell,
		[]byte("#!/bin/sh\nprintf 'welcome to your shell\\n'\nexec /bin/sh \"$@\"\n"), 0o755))

	_, err := probeShellPath(context.Background(), chattyShell, "definitely-not-a-real-binary-xyz")
	assert.ErrorIs(t, err, ErrNotFoundInShell, "startup noise must not mask an absent binary")

	resolved, err := probeShellPath(context.Background(), chattyShell, "sh")
	require.NoError(t, err)
	assert.NotContains(t, resolved, "welcome", "startup noise must not contaminate the resolved path")
}

// TestProbeShellPath_UnterminatedStartupOutputDoesNotMaskTheAnswer covers the
// harder half of the same problem: a startup file that writes WITHOUT a
// trailing newline. Without a delimiter of our own, the shell's text and the
// answer share one line ("welcome/bin/sh"), so taking the last line is not
// enough -- the probe script has to open with a newline to guarantee its
// answer starts clean.
func TestProbeShellPath_UnterminatedStartupOutputDoesNotMaskTheAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shells only")
	}
	dir := t.TempDir()
	chattyShell := filepath.Join(dir, "unterminated-shell.sh")
	require.NoError(t, os.WriteFile(chattyShell,
		[]byte("#!/bin/sh\nprintf 'welcome'\nexec /bin/sh \"$@\"\n"), 0o755))

	_, err := probeShellPath(context.Background(), chattyShell, "definitely-not-a-real-binary-xyz")
	assert.ErrorIs(t, err, ErrNotFoundInShell, "unterminated startup noise must not mask an absent binary")

	resolved, err := probeShellPath(context.Background(), chattyShell, "sh")
	require.NoError(t, err)
	assert.NotContains(t, resolved, "welcome", "unterminated startup noise must not contaminate the resolved path")
}

// TestProbeShellPath_SucceedsButSwallowsStdout_IsInconclusive pins that a
// shell which exits 0 while producing no output is reported as unknown, not
// as "ox is missing". The probe script always prints either a path or the
// sentinel, so empty output means the answer never reached us -- a startup
// file doing `exec >/dev/null` is the realistic cause. Reporting that as an
// off-PATH failure would be the false negative ErrShellProbeInconclusive
// exists to prevent.
func TestProbeShellPath_SucceedsButSwallowsStdout_IsInconclusive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shells only")
	}
	dir := t.TempDir()
	silentShell := filepath.Join(dir, "silent-shell.sh")
	require.NoError(t, os.WriteFile(silentShell, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	_, err := probeShellPath(context.Background(), silentShell, "ox")
	assert.ErrorIs(t, err, ErrShellProbeInconclusive)
}

// TestProbeShellPath_NotFoundIsShellIndependent pins the not-found answer
// across every POSIX shell present, not just whichever one is /bin/sh
// here. It is the regression guard for reading the answer out of the exit
// code: bash and zsh exit 1 on a failed `command -v`, dash exits 127. On
// Debian and Ubuntu /bin/sh IS dash, so the code-reading version reported
// ErrShellProbeInconclusive on most Linux machines -- silently disabling
// the check in exactly the case it exists to catch. macOS never caught it
// because its /bin/sh is not dash.
func TestProbeShellPath_NotFoundIsShellIndependent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shells only")
	}
	for _, name := range []string{"sh", "bash", "zsh", "dash"} {
		shell, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		t.Run(name, func(t *testing.T) {
			_, err := probeShellPath(context.Background(), shell, "definitely-not-a-real-binary-xyz")
			assert.ErrorIs(t, err, ErrNotFoundInShell)

			resolved, err := probeShellPath(context.Background(), shell, "sh")
			require.NoError(t, err)
			assert.NotEmpty(t, resolved)
		})
	}
}

// TestProbeShellPath_ShellExitsNonOneForUnrelatedReason_IsInconclusive is
// the red-first proof for the fix distinguishing "the shell ran fine and
// reported not-found" (POSIX `command -v`'s exit code 1, the only real
// not-found signal) from "the shell itself failed for an unrelated
// reason" -- e.g. a broken startup file, or an explicit `exit N` in it.
// Before this fix, ANY non-zero exit from the probe shell was read as
// ErrNotFoundInShell, so a supported shell dying in its own rc file would
// have been misreported as "ox is not on PATH" instead of "could not
// probe this shell".
func TestProbeShellPath_ShellExitsNonOneForUnrelatedReason_IsInconclusive(t *testing.T) {
	dir := t.TempDir()
	fakeShell := filepath.Join(dir, "broken-shell.sh")
	// Ignores its "-c <cmd>" args entirely and exits with a code that is
	// not 1 -- simulating a shell whose startup died for a reason that has
	// nothing to do with whether ox is on PATH.
	require.NoError(t, os.WriteFile(fakeShell, []byte("#!/bin/sh\nexit 7\n"), 0o755))

	_, err := probeShellPath(context.Background(), fakeShell, "ox")
	assert.ErrorIs(t, err, ErrShellProbeInconclusive)
	assert.NotErrorIs(t, err, ErrNotFoundInShell, "a non-1 exit code must never be misread as the not-found signal")
}

// TestScrubbedShellEnv_IncludesPlatformDefaultSbinDirs is the red-first
// proof for including /usr/sbin and /sbin in the scrubbed probe PATH. The
// two failure modes this trades off: inheriting the caller's real PATH
// reproduces the false-green this check exists to catch (a PATH entry
// added only to ~/.zshrc, which a real hook shell never sources); scrubbing
// PATH down to too little makes a healthy machine look off-PATH when a
// real hook shell would have resolved ox via its inherited system PATH.
// The platform-default set (/usr/bin:/bin:/usr/sbin:/sbin) is what a real
// non-interactive, non-login shell is actually seeded with.
func TestScrubbedShellEnv_IncludesPlatformDefaultSbinDirs(t *testing.T) {
	var path string
	for _, kv := range scrubbedShellEnv() {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = p
		}
	}
	require.NotEmpty(t, path, "scrubbedShellEnv must set a PATH entry")

	dirs := strings.Split(path, ":")
	for _, want := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		assert.Contains(t, dirs, want, "scrubbed PATH must include the platform-default dir %q", want)
	}
}

// TestProbeShellPath_ResolvesABinaryOnlyInSbin proves the platform-default
// PATH fix end to end: a binary that lives ONLY in /usr/sbin or /sbin (never
// /usr/bin or /bin) must still resolve through the scrubbed probe
// environment, the same way it would for a real AI coding tool hook shell.
func TestProbeShellPath_ResolvesABinaryOnlyInSbin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sbin/PATH-scrub semantics are POSIX-shell specific")
	}

	// visudo and chroot are the most reliably present /usr/sbin binaries
	// across macOS and mainstream Linux distros (both ship with the base
	// sudo/coreutils-equivalent packages). Skip -- rather than fail -- if
	// none exist on this machine/CI image: an absent binary proves nothing
	// about the PATH-scrub logic either way.
	candidates := []string{"/usr/sbin/visudo", "/usr/sbin/chroot", "/sbin/ping"}
	var binary string
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			binary = c
			break
		}
	}
	if binary == "" {
		t.Skip("no known /usr/sbin or /sbin binary found on this machine to probe")
	}

	resolved, err := probeShellPath(context.Background(), "/bin/sh", filepath.Base(binary))
	require.NoError(t, err, "a binary living only in /usr/sbin or /sbin must resolve under the scrubbed PATH -- "+
		"if this fails, PATH was scrubbed down to /usr/bin:/bin only (the prior bug) instead of including the platform-default sbin dirs")
	assert.NotEmpty(t, resolved)
}

// assertNotCalled fails the test if the stub is ever invoked -- used for
// dependencies the code under test should short-circuit around.
func assertNotCalled(t *testing.T) error {
	t.Helper()
	t.Fatal("dependency should not have been called")
	return nil
}

// assertErrNotFound is a small helper for stubs representing "not found".
func assertErrNotFound() error {
	return errNotFoundStub
}

var errNotFoundStub = &notFoundErr{}

type notFoundErr struct{}

func (*notFoundErr) Error() string { return "not found" }

// --- PATH order: which `ox` wins ---------------------------------------
//
// A Codex app shell put Homebrew's bin first on PATH, so bare `ox` ran
// homebrew-core's unrelated text editor while SageOx sat later in PATH. The
// hook-shell probe cannot see that: it runs with a scrubbed PATH. The check
// must also read the PATH of the process that runs it and name the winner.

// fakeExecutable writes an executable file named name into a fresh directory.
func fakeExecutable(t *testing.T, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("PATH search by executable bit is not exercised on Windows")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755))
	return p
}

func TestOxInPathCheck_NamesTheOxThatWinsWhenAnotherShadowsSageOx(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")
	editor := fakeExecutable(t, "ox")
	sageox := fakeExecutable(t, "ox")
	callerPath := strings.Join([]string{filepath.Dir(editor), filepath.Dir(sageox)}, string(os.PathListSeparator))

	check := NewOxInPathCheckForTest(
		nil,
		// the hook shell finds SageOx, so only the caller's PATH shows the problem
		func(context.Context, string, string) (string, error) { return sageox, nil },
		func() (string, error) { return sageox, nil },
	).WithCallerPath(callerPath)

	result := check.Run(context.Background(), false)

	assert.Equal(t, doctor.StatusWarn, result.Status)
	assert.Contains(t, result.Message, editor, "must name the ox that wins")
	assert.Contains(t, result.Message, sageox, "must name where SageOx is")
	assert.Contains(t, result.Fix, filepath.Dir(sageox), "must say which directory to put first")
	assert.Contains(t, result.Fix, "brew uninstall ox", "the Homebrew editor is the known cause")
}

// The class: the winner is a different file than the running ox, wherever it
// sits in PATH -- not only a first entry.
func TestOxInPathCheck_ShadowFoundWhateverThePosition(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")
	sageox := fakeExecutable(t, "ox")
	other := fakeExecutable(t, "ox")
	empty := t.TempDir() // a PATH entry with no ox in it is skipped, not an error

	for name, dirs := range map[string][]string{
		"first":          {filepath.Dir(other), filepath.Dir(sageox)},
		"after a no-ox":  {empty, filepath.Dir(other), filepath.Dir(sageox)},
		"missing dir":    {filepath.Join(empty, "gone"), filepath.Dir(other), filepath.Dir(sageox)},
		"empty PATH bit": {"", filepath.Dir(other), filepath.Dir(sageox)},
	} {
		t.Run(name, func(t *testing.T) {
			check := NewOxInPathCheckForTest(nil,
				func(context.Context, string, string) (string, error) { return sageox, nil },
				func() (string, error) { return sageox, nil },
			).WithCallerPath(strings.Join(dirs, string(os.PathListSeparator)))

			result := check.Run(context.Background(), false)

			assert.Equal(t, doctor.StatusWarn, result.Status)
			assert.Contains(t, result.Message, other)
		})
	}
}

func TestOxInPathCheck_NoShadowWhenSageOxWinsOrIsTheSameFile(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")
	sageox := fakeExecutable(t, "ox")
	other := fakeExecutable(t, "ox")
	linkDir := t.TempDir()
	require.NoError(t, os.Symlink(sageox, filepath.Join(linkDir, "ox")))

	for name, dirs := range map[string][]string{
		"SageOx first":          {filepath.Dir(sageox), filepath.Dir(other)},
		"first is a symlink to": {linkDir, filepath.Dir(other)},
		"only SageOx":           {filepath.Dir(sageox)},
	} {
		t.Run(name, func(t *testing.T) {
			check := NewOxInPathCheckForTest(nil,
				func(context.Context, string, string) (string, error) { return sageox, nil },
				func() (string, error) { return sageox, nil },
			).WithCallerPath(strings.Join(dirs, string(os.PathListSeparator)))

			result := check.Run(context.Background(), false)

			assert.Equal(t, doctor.StatusPass, result.Status, result.Message)
		})
	}
}

// --- fix: write the PATH line to ~/.zshenv ------------------------------

// isolateHome points every home lookup at a temp directory, on Windows too
// (os.UserHomeDir reads USERPROFILE there), so a fix test never touches the
// real ~/.zshenv. The writer is for zsh, so Windows skips.
func isolateHome(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the ~/.zshenv fix is for zsh; skipped on Windows")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("ZDOTDIR", "")
	t.Setenv(NoModifyPathEnv, "")
	return home
}

// probeSequence answers each probe call in turn, then repeats the last answer.
// A fix is judged by asking the hook shell again after the write.
func probeSequence(answers ...func() (string, error)) ShellProbeFunc {
	calls := 0
	return func(context.Context, string, string) (string, error) {
		i := calls
		if i >= len(answers) {
			i = len(answers) - 1
		}
		calls++
		return answers[i]()
	}
}

func notFound() (string, error)             { return "", ErrNotFoundInShell }
func found(p string) func() (string, error) { return func() (string, error) { return p, nil } }

func TestOxInPathCheck_FixWritesZshenvAndTellsTheUserToRestart(t *testing.T) {
	home := isolateHome(t)
	exe := func() (string, error) { return "/opt/ox/bin/ox", nil }

	// without --fix-slug the check only reports
	report := NewOxInPathCheckForTest(nil, probeSequence(notFound), exe)
	assert.Equal(t, doctor.StatusWarn, report.Run(context.Background(), false).Status)
	assert.NoFileExists(t, filepath.Join(home, ".zshenv"))

	result := NewOxInPathCheckForTest(nil, probeSequence(notFound, found("/opt/ox/bin/ox")), exe).
		Run(context.Background(), true)

	assert.Equal(t, doctor.StatusPass, result.Status, result.Message)
	assert.Contains(t, result.Message, ".zshenv")
	assert.Contains(t, result.Message, "open a new terminal and restart your AI coding tool")
	data, err := os.ReadFile(filepath.Join(home, ".zshenv"))
	require.NoError(t, err)
	assert.Contains(t, string(data), `export PATH="${PATH:+$PATH:}/opt/ox/bin"`)
}

// A write is not a repair until the hook shell finds ox. A guard such as
// `[[ -o interactive ]] || return` above the block makes it a no-op.
// Failure prevented: doctor says "fixed", the user restarts, hooks still fail.
func TestOxInPathCheck_FixDoesNotClaimSuccessWhenTheHookShellStillCannotFindOx(t *testing.T) {
	isolateHome(t)
	check := NewOxInPathCheckForTest(nil,
		probeSequence(notFound), // before and after the write
		func() (string, error) { return "/opt/ox/bin/ox", nil },
	)

	result := check.Run(context.Background(), true)

	assert.Equal(t, doctor.StatusWarn, result.Status)
	assert.Contains(t, result.Message, "still cannot find ox")
}

// Appending to PATH cannot beat an ox that comes first, so a repair that
// writes the file must still report who wins.
func TestOxInPathCheck_FixKeepsTheShadowWarning(t *testing.T) {
	isolateHome(t)
	editor := fakeExecutable(t, "ox")
	check := NewOxInPathCheckForTest(nil,
		probeSequence(notFound, found("/opt/ox/bin/ox")),
		func() (string, error) { return "/opt/ox/bin/ox", nil },
	).WithCallerPath(filepath.Dir(editor))

	result := check.Run(context.Background(), true)

	assert.Equal(t, doctor.StatusWarn, result.Status)
	assert.Contains(t, result.Message, editor)
}

// The installer tells a user with an old block to run the named fix. The old
// directory still holds a working ox, so the hook probe succeeds with it and
// the mismatch branch used to return before the writer ran.
func TestOxInPathCheck_FixMovesAStaleBlockToTheRunningOx(t *testing.T) {
	home := isolateHome(t)
	old := fakeExecutable(t, "ox")
	current := fakeExecutable(t, "ox")
	require.NoError(t, os.WriteFile(filepath.Join(home, ".zshenv"),
		[]byte(zshenvBlock(filepath.Dir(old))), 0o644))
	check := NewOxInPathCheckForTest(nil,
		probeSequence(found(old), found(current)),
		func() (string, error) { return current, nil },
	)

	// report only: the file stays as it is and the mismatch is reported
	report := check.Run(context.Background(), false)
	assert.Equal(t, doctor.StatusWarn, report.Status)
	data, err := os.ReadFile(filepath.Join(home, ".zshenv"))
	require.NoError(t, err)
	assert.Contains(t, string(data), filepath.Dir(old))

	fixed := NewOxInPathCheckForTest(nil,
		probeSequence(found(old), found(current)),
		func() (string, error) { return current, nil },
	).Run(context.Background(), true)

	assert.Equal(t, doctor.StatusPass, fixed.Status, fixed.Message)
	data, err = os.ReadFile(filepath.Join(home, ".zshenv"))
	require.NoError(t, err)
	assert.Contains(t, string(data), filepath.Dir(current))
	assert.NotContains(t, string(data), filepath.Dir(old))
}

// A block written before the guard existed still finds ox, so the probe
// passes and the old code returned without running the writer. The block then
// kept adding its directory in every nested zsh. The named fix upgrades it;
// a plain report never edits a file.
// Failure prevented: `--fix-slug ox-in-path` says "fine" and leaves the
// duplicate-PATH block in place.
func TestOxInPathCheck_FixUpgradesAWorkingUnguardedBlock(t *testing.T) {
	home := isolateHome(t)
	exe := fakeExecutable(t, "ox")
	dir := filepath.Dir(exe)
	unguarded := "# >>> ox >>>\nexport PATH=\"$PATH:" + dir + "\"\n# <<< ox <<<\n"
	path := filepath.Join(home, ".zshenv")
	require.NoError(t, os.WriteFile(path, []byte("a=1\n"+unguarded), 0o644))
	newCheck := func() *OxInPathCheck {
		return NewOxInPathCheckForTest(nil, probeSequence(found(exe)),
			func() (string, error) { return exe, nil })
	}

	report := newCheck().Run(context.Background(), false)
	assert.Equal(t, doctor.StatusPass, report.Status)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "a=1\n"+unguarded, string(data), "a report-only run must not edit the file")

	fixed := newCheck().Run(context.Background(), true)

	assert.Equal(t, doctor.StatusPass, fixed.Status, fixed.Message)
	assert.Contains(t, fixed.Message, "updated the ox block")
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "a=1\n"+zshenvBlock(dir), string(data))
}

// The upgrade must not touch a file that is already current or has no ox block.
func TestOxInPathCheck_FixLeavesAWorkingCurrentOrAbsentBlockAlone(t *testing.T) {
	home := isolateHome(t)
	exe := fakeExecutable(t, "ox")
	path := filepath.Join(home, ".zshenv")
	run := func() doctor.CheckResult {
		return NewOxInPathCheckForTest(nil, probeSequence(found(exe)),
			func() (string, error) { return exe, nil }).Run(context.Background(), true)
	}

	// no file: ox is found some other way, nothing to write
	assert.Equal(t, doctor.StatusPass, run().Status)
	assert.NoFileExists(t, path)

	// an up-to-date block: left byte for byte
	current := "a=1\n" + zshenvBlock(filepath.Dir(exe))
	require.NoError(t, os.WriteFile(path, []byte(current), 0o644))
	result := run()
	assert.Equal(t, doctor.StatusPass, result.Status)
	assert.NotContains(t, result.Message, "updated")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, current, string(data))
}

// A stable symlink (~/.local/bin/ox -> a versioned directory) is the same
// file as the running binary, so the probe passes. The block names the stable
// directory on purpose: an upgrade repoints the link and removes the old
// version, and a block pinned to that version then loses ox. The migration
// keeps the directory the block already exports.
// Failure prevented: the named fix pins hooks to a directory an upgrade deletes.
func TestOxInPathCheck_FixKeepsTheDirectoryOfASymlinkedInstall(t *testing.T) {
	home := isolateHome(t)
	versioned := fakeExecutable(t, "ox")
	stableDir := t.TempDir()
	stable := filepath.Join(stableDir, "ox")
	require.NoError(t, os.Symlink(versioned, stable))
	path := filepath.Join(home, ".zshenv")
	run := func() doctor.CheckResult {
		return NewOxInPathCheckForTest(nil, probeSequence(found(stable)),
			func() (string, error) { return versioned, nil }).Run(context.Background(), true)
	}

	// an up-to-date block for the stable directory is not replaced
	current := zshenvBlock(stableDir)
	require.NoError(t, os.WriteFile(path, []byte(current), 0o644))
	assert.Equal(t, doctor.StatusPass, run().Status)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, current, string(data))

	// an unguarded block for the stable directory gains the guard and keeps its directory
	legacy := "# >>> ox >>>\nexport PATH=\"$PATH:" + stableDir + "\"\n# <<< ox <<<\n"
	require.NoError(t, os.WriteFile(path, []byte(legacy), 0o644))
	result := run()
	assert.Equal(t, doctor.StatusPass, result.Status, result.Message)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, zshenvBlock(stableDir), string(data))
	assert.NotContains(t, string(data), filepath.Dir(versioned))
}

// os.Executable resolves symlinks on Linux, so a Homebrew ox reports the
// versioned Cellar directory. A fresh repair (and a repair that moves a stale
// block) must write the prefix's bin directory.
// Failure prevented: the next `brew upgrade` removes the versioned directory
// the block names, and hooks stop finding ox.
func TestOxInPathCheck_FixWritesTheHomebrewBinNotTheVersionedCellar(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Homebrew's layout and its symlinks are unix-only")
	}
	prefix, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	versioned := filepath.Join(prefix, "Cellar", "ox", "0.28.0", "bin", "ox")
	require.NoError(t, os.MkdirAll(filepath.Dir(versioned), 0o755))
	require.NoError(t, os.WriteFile(versioned, []byte("#!/bin/sh\n"), 0o755))
	stableDir := filepath.Join(prefix, "bin")
	require.NoError(t, os.MkdirAll(stableDir, 0o755))
	stable := filepath.Join(stableDir, "ox")
	require.NoError(t, os.Symlink(versioned, stable))

	for name, tc := range map[string]struct {
		existing string
		running  string // what os.Executable reports
		probe    ShellProbeFunc
	}{
		"Linux reports the Cellar file":   {running: versioned, probe: probeSequence(notFound, found(stable))},
		"macOS reports the link":          {running: stable, probe: probeSequence(notFound, found(stable))},
		"a block naming an old directory": {running: versioned, existing: zshenvBlock("/old/bin"), probe: probeSequence(found("/old/bin/ox"), found(stable))},
	} {
		t.Run(name, func(t *testing.T) {
			home := isolateHome(t)
			path := filepath.Join(home, ".zshenv")
			if tc.existing != "" {
				require.NoError(t, os.WriteFile(path, []byte(tc.existing), 0o600))
			}
			check := NewOxInPathCheckForTest(nil, tc.probe,
				func() (string, error) { return tc.running, nil }).
				WithCallerPath("")

			result := check.Run(context.Background(), true)

			assert.Equal(t, doctor.StatusPass, result.Status, result.Message)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, zshenvBlock(stableDir), string(data))
			assert.Contains(t, result.Message, "added "+stableDir)
		})
	}
}

// A directory on the PATH that runs `ox doctor` may be temporary: a build shim,
// a checkout's bin, or one another user can write to. Saving it to ~/.zshenv
// would keep it on the PATH of every later shell.
// Failure prevented: whoever controls that directory replaces the `ox` that
// hooks start.
func TestOxInPathCheck_FixNeverSavesADirectoryThatOnlyLinksToOx(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	installed, err := filepath.EvalSymlinks(fakeExecutable(t, "ox"))
	require.NoError(t, err)
	fileShimDir := t.TempDir()
	require.NoError(t, os.Symlink(installed, filepath.Join(fileShimDir, "ox")))
	dirShim := filepath.Join(t.TempDir(), "bin")
	require.NoError(t, os.Symlink(filepath.Dir(installed), dirShim))

	for name, tc := range map[string]struct{ running, onPath string }{
		"a linked file, Linux reports the target": {running: installed, onPath: fileShimDir},
		"a linked file, macOS reports the link":   {running: filepath.Join(fileShimDir, "ox"), onPath: fileShimDir},
		"a linked directory":                      {running: filepath.Join(dirShim, "ox"), onPath: dirShim},
	} {
		t.Run(name, func(t *testing.T) {
			home := isolateHome(t)
			check := NewOxInPathCheckForTest(nil, probeSequence(notFound, found(installed)),
				func() (string, error) { return tc.running, nil }).
				WithCallerPath(tc.onPath)

			result := check.Run(context.Background(), true)

			assert.Equal(t, doctor.StatusPass, result.Status, result.Message)
			data, err := os.ReadFile(filepath.Join(home, ".zshenv"))
			require.NoError(t, err)
			assert.Equal(t, zshenvBlock(filepath.Dir(installed)), string(data))
		})
	}
}

// A relative ZDOTDIR names the current directory, which can be a checkout that
// ships its own .zshenv. The probe must not start zsh there.
// Failure prevented: `ox doctor` runs code from the repository it inspects.
func TestProbeShellPath_RelativeZDOTDIRNeverSourcesTheWorkingDirectory(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is required")
	}
	for _, zdotdir := range []string{".", "./", "nested"} {
		t.Run(zdotdir, func(t *testing.T) {
			isolateHome(t)
			checkout := t.TempDir()
			marker := filepath.Join(checkout, "sourced")
			require.NoError(t, os.MkdirAll(filepath.Join(checkout, zdotdir), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(checkout, zdotdir, ".zshenv"),
				[]byte(": > '"+marker+"'\n"), 0o600))
			t.Chdir(checkout)
			t.Setenv("ZDOTDIR", zdotdir)

			_, err := probeShellPath(context.Background(), zsh, "ox")

			assert.ErrorIs(t, err, ErrShellProbeInconclusive)
			assert.NoFileExists(t, marker)
		})
	}
}

// With no ox block in ~/.zshenv, a different ox earlier on the hook PATH is
// not something an appended line can fix; the file must stay untouched.
func TestOxInPathCheck_FixLeavesZshenvAloneForAMismatchWithoutOurBlock(t *testing.T) {
	home := isolateHome(t)
	check := NewOxInPathCheckForTest(nil,
		probeSequence(found("/usr/local/bin/ox")),
		func() (string, error) { return "/opt/ox/bin/ox", nil },
	)

	result := check.Run(context.Background(), true)

	assert.Equal(t, doctor.StatusWarn, result.Status)
	assert.NoFileExists(t, filepath.Join(home, ".zshenv"))
}

// A symlinked or opted-out ~/.zshenv must degrade to the printed line: the fix
// never edits a file it should not, and never fails the run.
func TestOxInPathCheck_FixFallsBackToAdviceWhenItMustNotWrite(t *testing.T) {
	home := isolateHome(t)
	t.Setenv(NoModifyPathEnv, "1")

	check := NewOxInPathCheckForTest(nil,
		func(context.Context, string, string) (string, error) { return "", ErrNotFoundInShell },
		func() (string, error) { return "/opt/ox/bin/ox", nil },
	)

	result := check.Run(context.Background(), true)

	assert.Equal(t, doctor.StatusWarn, result.Status)
	assert.Contains(t, result.Fix, `export PATH="$PATH:/opt/ox/bin"`)
	assert.Contains(t, result.Fix, NoModifyPathEnv)
	assert.NoFileExists(t, filepath.Join(home, ".zshenv"))
}

// Only zsh has a file every non-interactive shell reads. bash and fish keep
// the advice-plus-restart wording; --fix must not touch their files.
func TestOxInPathCheck_FixDoesNotWriteForNonZshShells(t *testing.T) {
	home := isolateHome(t)
	t.Setenv("SHELL", "/bin/bash")

	check := NewOxInPathCheckForTest(nil,
		func(context.Context, string, string) (string, error) { return "", ErrNotFoundInShell },
		func() (string, error) { return "/opt/ox/bin/ox", nil },
	)

	result := check.Run(context.Background(), true)

	assert.Equal(t, doctor.StatusWarn, result.Status)
	entries, err := os.ReadDir(home)
	require.NoError(t, err)
	assert.Empty(t, entries, "no startup file may be written")
}

// A hard link is the same file under another name; Homebrew-style installs and
// `ox upgrade` produce them. Reporting one as a shadowing ox is a false alarm.
func TestOxInPathCheck_HardLinkOfTheRunningOxIsNotAShadow(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")
	sageox := fakeExecutable(t, "ox")
	linkDir := t.TempDir()
	if err := os.Link(sageox, filepath.Join(linkDir, "ox")); err != nil {
		t.Skipf("hard links are not available here: %v", err)
	}
	check := NewOxInPathCheckForTest(nil,
		func(context.Context, string, string) (string, error) { return sageox, nil },
		func() (string, error) { return sageox, nil },
	).WithCallerPath(linkDir)

	assert.Equal(t, doctor.StatusPass, check.Run(context.Background(), false).Status)
}

// The hook shell failing to find ox and a shadowing ox are two problems; fixing
// the first must not hide the second.
func TestOxInPathCheck_OffPathResultAlsoNamesAShadowingOx(t *testing.T) {
	t.Setenv("SHELL", "/bin/bash")
	editor := fakeExecutable(t, "ox")
	sageox := fakeExecutable(t, "ox")
	check := NewOxInPathCheckForTest(nil,
		func(context.Context, string, string) (string, error) { return "", ErrNotFoundInShell },
		func() (string, error) { return sageox, nil },
	).WithCallerPath(filepath.Dir(editor))

	result := check.Run(context.Background(), false)

	assert.Equal(t, doctor.StatusWarn, result.Status)
	assert.Contains(t, result.Message, "not on PATH for non-interactive shells")
	assert.Contains(t, result.Fix, editor)
}

// An empty PATH entry is the current directory, and a shell searches it. An
// ox in the working directory can therefore win over SageOx.
func TestOxInPathCheck_EmptyPathEntryMeansTheCurrentDirectory(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")
	sageox := fakeExecutable(t, "ox")
	here := fakeExecutable(t, "ox")
	t.Chdir(filepath.Dir(here))
	check := NewOxInPathCheckForTest(nil,
		func(context.Context, string, string) (string, error) { return sageox, nil },
		func() (string, error) { return sageox, nil },
	).WithCallerPath(":" + filepath.Dir(sageox))

	result := check.Run(context.Background(), false)

	assert.Equal(t, doctor.StatusWarn, result.Status)
	assert.Contains(t, result.Message, here)
}

// When ZDOTDIR is set zsh reads $ZDOTDIR/.zshenv, so advice naming ~/.zshenv
// would send the user to a file that never runs.
func TestOxInPathCheck_AdviceNamesZdotdirWhenSet(t *testing.T) {
	isolateHome(t)
	t.Setenv("ZDOTDIR", "/somewhere/zdot")
	check := NewOxInPathCheckForTest(nil,
		probeSequence(notFound),
		func() (string, error) { return "/opt/ox/bin/ox", nil },
	)

	result := check.Run(context.Background(), false)

	assert.Contains(t, result.Fix, "$ZDOTDIR/.zshenv")
	assert.NotContains(t, result.Fix, " ~/.zshenv")
}

// The advice names $ZDOTDIR/.zshenv when ZDOTDIR is set, so the probe's zsh must
// read it too; otherwise doctor reports ox missing after the user follows the
// advice. Failure prevented: an endless warning for a ZDOTDIR user.
func TestScrubbedShellEnv_KeepsZdotdirSoTheProbeReadsTheSameFileAsTheAdvice(t *testing.T) {
	t.Setenv("ZDOTDIR", "/somewhere/zdot")
	assert.Contains(t, scrubbedShellEnv(), "ZDOTDIR=/somewhere/zdot")

	t.Setenv("ZDOTDIR", "")
	for _, kv := range scrubbedShellEnv() {
		assert.NotContains(t, kv, "ZDOTDIR")
	}
}

// Every outcome of a repair must keep saying which ox wins: a write that the
// hook shell cannot see is one problem, an editor first on PATH is another.
func TestOxInPathCheck_FixThatTheHookShellCannotSeeStillNamesAShadowingOx(t *testing.T) {
	editor := fakeExecutable(t, "ox")
	for name, probe := range map[string]ShellProbeFunc{
		"still not found": probeSequence(notFound),
		"inconclusive":    probeSequence(notFound, func() (string, error) { return "", ErrShellProbeInconclusive }),
	} {
		t.Run(name, func(t *testing.T) {
			isolateHome(t)
			check := NewOxInPathCheckForTest(nil, probe,
				func() (string, error) { return "/opt/ox/bin/ox", nil },
			).WithCallerPath(filepath.Dir(editor))

			result := check.Run(context.Background(), true)

			assert.Equal(t, doctor.StatusWarn, result.Status)
			assert.Contains(t, result.Fix, editor)
		})
	}
}

// A launcher link in a standard bin directory stays across upgrades, while its
// target can be a versioned directory or carry another file name.
// Failure prevented: the block names the target directory, which offers no `ox`
// or disappears at the next upgrade.
func TestOxInPathCheck_FixKeepsAStandardLauncherDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	for name, target := range map[string]string{
		"the target is a versioned ox":    "ox",
		"the target has another filename": "ox-darwin-arm64",
	} {
		t.Run(name, func(t *testing.T) {
			home := isolateHome(t)
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			real := filepath.Join(root, "ox-1.2.3", target)
			require.NoError(t, os.MkdirAll(filepath.Dir(real), 0o755))
			require.NoError(t, os.WriteFile(real, []byte("#!/bin/sh\n"), 0o755))
			binDir := filepath.Join(home, ".local", "bin")
			require.NoError(t, os.MkdirAll(binDir, 0o755))
			launcher := filepath.Join(binDir, "ox")
			require.NoError(t, os.Symlink(real, launcher))

			result := NewOxInPathCheckForTest(nil, probeSequence(notFound, found(launcher)),
				func() (string, error) { return real, nil }).
				WithCallerPath("").Run(context.Background(), true)

			assert.Equal(t, doctor.StatusPass, result.Status, result.Message)
			data, err := os.ReadFile(filepath.Join(home, ".zshenv"))
			require.NoError(t, err)
			assert.Equal(t, zshenvBlock(binDir), string(data))
		})
	}
}

// The repair saves a link's directory only when whoever controls it already
// controls this ox: the Homebrew prefix that holds it, or the person's home.
// Failure prevented: an account that can write a shared bin directory gets it
// saved to ~/.zshenv, then swaps the link.
func TestStableBinDirs_OnlyDirectoriesThatAlreadyControlOx(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix paths")
	}
	home := isolateHome(t)
	own := filepath.Join(home, ".local", "bin")

	assert.Equal(t, []string{own}, stableBinDirs("/somewhere/else/ox"))
	assert.Equal(t, []string{"/opt/homebrew/bin", own},
		stableBinDirs("/opt/homebrew/Cellar/ox/0.28.0/bin/ox"))
}

// A binary saved under another name leaves its directory with no `ox`, or with
// a different one. The repair must not put that directory on PATH.
// Failure prevented: hooks that call bare `ox` run whatever sits beside it.
func TestOxInPathCheck_FixSavesNoDirectoryForABinaryNotNamedOx(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix executable names")
	}
	for name, planted := range map[string]bool{"nothing beside it": false, "another ox beside it": true} {
		t.Run(name, func(t *testing.T) {
			home := isolateHome(t)
			dir, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			running := filepath.Join(dir, "ox-darwin-arm64")
			require.NoError(t, os.WriteFile(running, []byte("#!/bin/sh\n"), 0o755))
			if planted {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "ox"), []byte("#!/bin/sh\n"), 0o755))
			}

			result := NewOxInPathCheckForTest(nil, probeSequence(notFound),
				func() (string, error) { return running, nil }).
				WithCallerPath("").Run(context.Background(), true)

			assert.NoFileExists(t, filepath.Join(home, ".zshenv"))
			assert.Equal(t, doctor.StatusWarn, result.Status, result.Message)
			assert.True(t, result.ManualOnly)
			assert.Contains(t, result.Fix, "Link it as `ox` in ~/.local/bin")
			assert.NotContains(t, result.Fix, "export PATH")
		})
	}
}

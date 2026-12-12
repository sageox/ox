package checks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/sageox/ox/internal/doctor"
)

// LookPathFunc abstracts exec.LookPath for testability.
type LookPathFunc func(file string) (string, error)

// ShellProbeFunc resolves a binary name the way the given shell would when
// invoked non-interactively with a scrubbed environment -- a stand-in for the
// environment of an AI coding tool hook (see OxInPathCheck). It returns:
//   - (path, nil) if the shell resolved the binary
//   - ("", ErrNotFoundInShell) if the shell ran successfully but could not
//     resolve the binary
//   - ("", ErrShellProbeInconclusive) if the probe itself could not run
//     (missing shell, permission error, timeout) -- this must never be
//     reported as an off-PATH failure
type ShellProbeFunc func(ctx context.Context, shellPath, binary string) (string, error)

// ErrNotFoundInShell indicates the probe shell ran successfully but could
// not resolve the requested binary.
var ErrNotFoundInShell = errors.New("not found in shell")

// ErrShellProbeInconclusive indicates the shell probe itself could not be
// run to completion. Callers must treat this as "unknown", never as a
// false negative.
var ErrShellProbeInconclusive = errors.New("shell probe inconclusive")

// shellProbeTimeout bounds how long we wait on the probe shell. A user's
// exotic shell config (slow .zshenv, a hung command) must not make
// `ox doctor` hang.
const shellProbeTimeout = 2 * time.Second

// shellKind identifies the shell family being probed, matching the
// onboarding-fixes contract's shell table (D1).
type shellKind string

const (
	shellZsh     shellKind = "zsh"
	shellBash    shellKind = "bash"
	shellFish    shellKind = "fish"
	shellUnknown shellKind = "unknown"
)

// OxInPathCheck verifies that ox is reachable from a non-interactive,
// non-login shell -- not just whatever PATH happened to launch `ox doctor`
// itself. Testing the latter is a false green: it passes in an interactive
// terminal even when a `zsh -c` hook, sourcing only ~/.zshenv, cannot find ox.
//
// The probe is a stand-in, not a copy of every tool. Codex (0.164.0) runs hooks
// with `zsh -c`. Claude Code (2.1.335) runs them with `/bin/sh -c` on the PATH
// Claude Code itself started with. So for Claude Code the probe can warn about
// a setup that works (PATH set only in ~/.zshrc, tool started from a terminal)
// and pass one that fails (tool started with no shell).
type OxInPathCheck struct {
	lookPath   LookPathFunc
	shellProbe ShellProbeFunc
	executable func() (string, error)
	// callerPath is the PATH of the process running the check. A tool that
	// starts a shell from its own environment (the Codex app put Homebrew's
	// bin first) resolves a bare `ox` through it, not through the scrubbed
	// hook-shell PATH the probe uses.
	callerPath func() string
}

// NewOxInPathCheck creates a new OxInPathCheck.
// If lookPath is nil, exec.LookPath is used.
func NewOxInPathCheck(lookPath LookPathFunc) *OxInPathCheck {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	return &OxInPathCheck{
		lookPath:   lookPath,
		shellProbe: probeShellPath,
		executable: os.Executable,
		callerPath: func() string { return os.Getenv("PATH") },
	}
}

// NewOxInPathCheckForTest creates an OxInPathCheck with every environment
// dependency injectable, so the check is unit-testable without depending
// on the developer's real shell configuration, PATH, or installed ox.
// Passing nil for any parameter falls back to the production default.
func NewOxInPathCheckForTest(lookPath LookPathFunc, shellProbe ShellProbeFunc, executable func() (string, error)) *OxInPathCheck {
	c := NewOxInPathCheck(lookPath)
	// tests must not read the developer's real PATH; see WithCallerPath
	c.callerPath = func() string { return "" }
	if shellProbe != nil {
		c.shellProbe = shellProbe
	}
	if executable != nil {
		c.executable = executable
	}
	return c
}

// WithCallerPath sets the PATH the check searches for an `ox` that shadows the
// running one. It exists for tests, which must not depend on the real PATH.
func (c *OxInPathCheck) WithCallerPath(path string) *OxInPathCheck {
	c.callerPath = func() string { return path }
	return c
}

func (c *OxInPathCheck) Name() string {
	return "ox in PATH"
}

func (c *OxInPathCheck) Category() string {
	return "Ecosystem"
}

func (c *OxInPathCheck) Run(ctx context.Context, fix bool) doctor.CheckResult {
	exePath, exeErr := c.executable()
	if exeErr != nil {
		// os.Executable() essentially never fails while the calling binary
		// is running; fall back to a plain LookPath as a last resort so we
		// still have a candidate path to report against the shell probe.
		if p, err := c.lookPath("ox"); err == nil {
			exePath, exeErr = p, nil
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, shellProbeTimeout)
	defer cancel()

	shellPath, kind := detectHookShell()
	resolved, probeErr := c.shellProbe(probeCtx, shellPath, "ox")

	switch {
	case errors.Is(probeErr, ErrShellProbeInconclusive):
		// never report a false failure (or false pass) when we couldn't
		// actually probe the hook shell.
		return doctor.CheckResult{
			Name:    c.Name(),
			Status:  doctor.StatusSkip,
			Message: "could not probe the non-interactive shell environment",
		}

	case probeErr == nil:
		if exeErr == nil && !samePath(resolved, exePath) {
			// A stale ox block in ~/.zshenv puts the old directory on the hook
			// PATH. The named fix moves that block to the running ox. Without
			// a block of ours there is nothing to move: an appended line
			// cannot beat an ox that comes earlier.
			if fix && kind == shellZsh && zshenvHasBlock(homeDir()) {
				dir := pathDir(exePath)
				if outcome := EnsureZshenvPath(homeDir(), dir); outcome.Changed {
					return c.afterZshenvWrite(ctx, shellPath, exePath, outcome, fmt.Sprintf("added %s to %s", dir, outcome.Path))
				}
			}
			return doctor.CheckResult{
				Name:   c.Name(),
				Status: doctor.StatusWarn,
				Message: fmt.Sprintf(
					"ox on PATH resolves to %s, which differs from the running binary at %s.",
					resolved, exePath,
				),
				Fix: "These should be the same install. Remove the stale entry (old PATH " +
					"directory or leftover binary) so hooks and your interactive shell agree.",
				// the repair only moves a block of ours, and it already ran when fix is set
				ManualOnly: fix || kind != shellZsh || !zshenvHasBlock(homeDir()) ||
					zshenvRefusal(homeDir(), pathDir(exePath)) != "",
			}
		}
		// A block written before it skipped a directory already on PATH still
		// finds ox, so the probe passes, but it adds the directory again in
		// every nested zsh. The named fix adds the guard and keeps the
		// directory the block names: the probe passed, so that directory is
		// the person's choice (often a stable symlink), not ours to replace.
		if fix && exeErr == nil && kind == shellZsh {
			if outcome := MigrateZshenvBlock(homeDir()); outcome.Changed {
				return c.afterZshenvWrite(ctx, shellPath, exePath, outcome,
					fmt.Sprintf("updated the ox block in %s so nested shells add its directory once", outcome.Path))
			}
		}
		if exeErr == nil {
			if winner := c.shadowingOx(exePath); winner != "" {
				return shadowedResult(c.Name(), winner, exePath)
			}
		}
		return doctor.CheckResult{
			Name:    c.Name(),
			Status:  doctor.StatusPass,
			Message: filepath.Dir(resolved),
		}

	case errors.Is(probeErr, ErrNotFoundInShell):
		if exeErr == nil {
			dir := pathDir(exePath)
			if dir == "" {
				return doctor.CheckResult{
					Name:   c.Name(),
					Status: doctor.StatusWarn,
					Message: fmt.Sprintf(
						"ox is installed at %s, a file not named `ox`, and non-interactive shells cannot find it.",
						exePath,
					),
					Fix:        "Link it as `ox` in ~/.local/bin, then run `~/.local/bin/ox doctor --fix-slug ox-in-path`.",
					ManualOnly: true,
				}
			}
			fixText := offPathFixText(kind, dir)
			if kind == shellZsh {
				if fix {
					outcome := EnsureZshenvPath(homeDir(), dir)
					if outcome.Changed {
						return c.afterZshenvWrite(ctx, shellPath, exePath, outcome, fmt.Sprintf("added %s to %s", dir, outcome.Path))
					}
					fixText += "\nox did not edit ~/.zshenv: " + zshenvSkipReason(outcome)
				}
				// zsh reads $ZDOTDIR/.zshenv when it is set
				if os.Getenv("ZDOTDIR") != "" {
					fixText = strings.ReplaceAll(fixText, "~/.zshenv", "$ZDOTDIR/.zshenv")
				}
			}
			if winner := c.shadowingOx(exePath); winner != "" {
				fixText += "\n\n" + shadowedResult(c.Name(), winner, exePath).Fix
			}
			return doctor.CheckResult{
				Name:   c.Name(),
				Status: doctor.StatusWarn,
				Message: fmt.Sprintf(
					"ox is installed at %s but is not on PATH for non-interactive shells.",
					exePath,
				),
				Fix: fixText,
				// the repair writes ~/.zshenv only for zsh, only where it may, and
				// it already ran when fix is set
				ManualOnly: fix || kind != shellZsh || zshenvRefusal(homeDir(), dir) != "",
			}
		}
		return doctor.CheckResult{
			Name:       c.Name(),
			Status:     doctor.StatusWarn,
			Message:    "ox is not installed",
			Fix:        notInstalledFixText,
			ManualOnly: true,
		}

	default:
		// unreachable: shellProbe implementations must only return nil,
		// ErrNotFoundInShell, or ErrShellProbeInconclusive.
		return doctor.CheckResult{
			Name:    c.Name(),
			Status:  doctor.StatusSkip,
			Message: "could not probe the non-interactive shell environment",
		}
	}
}

// afterZshenvWrite judges a ~/.zshenv write by asking the hook shell again. A
// write is not a repair until a non-interactive zsh finds the running ox: a
// guard above the block (for example `[[ -o interactive ]] || return`) makes
// it a no-op, and an ox that comes earlier on the caller's PATH still wins.
func (c *OxInPathCheck) afterZshenvWrite(ctx context.Context, shellPath, exePath string, outcome ZshenvOutcome, added string) doctor.CheckResult {
	undo := fmt.Sprintf("To undo, delete the lines from %q to %q.", zshenvBlockStart, zshenvBlockEnd)

	// whatever else went wrong, an ox that comes first on the caller's PATH still
	// wins; and the repair just ran, so running it again changes nothing
	keepShadow := func(r doctor.CheckResult) doctor.CheckResult {
		r.ManualOnly = true
		if winner := c.shadowingOx(exePath); winner != "" {
			if r.Fix != "" {
				r.Fix += "\n\n"
			}
			r.Fix += shadowedResult(c.Name(), winner, exePath).Fix
		}
		return r
	}

	probeCtx, cancel := context.WithTimeout(ctx, shellProbeTimeout)
	defer cancel()
	resolved, err := c.shellProbe(probeCtx, shellPath, "ox")
	switch {
	case errors.Is(err, ErrShellProbeInconclusive):
		return keepShadow(doctor.CheckResult{
			Name:   c.Name(),
			Status: doctor.StatusWarn,
			Message: added + ", but the check could not confirm that a non-interactive zsh now finds ox. " +
				"Open a new terminal, restart your AI coding tool, and run `ox doctor` again. " + undo,
		})
	case err != nil:
		return keepShadow(doctor.CheckResult{
			Name:    c.Name(),
			Status:  doctor.StatusWarn,
			Message: added + ", but a non-interactive zsh still cannot find ox.",
			Fix: "Look in ~/.zshenv above the ox block for a line that stops zsh early, such as " +
				"`[[ -o interactive ]] || return`, and move the block above it. " + undo,
		})
	case !samePath(resolved, exePath):
		return keepShadow(doctor.CheckResult{
			Name:   c.Name(),
			Status: doctor.StatusWarn,
			Message: fmt.Sprintf("%s, but a non-interactive zsh still resolves ox to %s, not the running %s.",
				added, resolved, exePath),
			Fix: "Remove the other ox, or put " + filepath.Dir(exePath) + " ahead of " + filepath.Dir(resolved) + " on PATH. " + undo,
		})
	}
	if winner := c.shadowingOx(exePath); winner != "" {
		shadow := shadowedResult(c.Name(), winner, exePath)
		shadow.Message = added + ", but " + shadow.Message
		return shadow
	}
	return doctor.CheckResult{
		Name:    c.Name(),
		Status:  doctor.StatusPass,
		Message: added + "; open a new terminal and restart your AI coding tool so it picks up the change. " + undo,
	}
}

// zshenvHasBlock reports whether ~/.zshenv already holds an ox block.
func zshenvHasBlock(home string) bool {
	if home == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(home, ".zshenv"))
	return err == nil && strings.Contains(string(data), zshenvBlockStart)
}

// homeDir returns the user's home directory, or "" when it is unknown.
func homeDir() string {
	home, _ := os.UserHomeDir()
	return home
}

// zshenvSkipReason explains a fix that wrote nothing. An outcome with neither
// a write nor a reason means the block was already there, which the probe
// contradicts: ~/.zshenv holds the line, yet the hook shell cannot find ox.
func zshenvSkipReason(o ZshenvOutcome) string {
	if o.Reason != "" {
		return o.Reason
	}
	return "it already holds the ox block, so look for an early exit above it"
}

// pathDir is the directory to put on the hook PATH for the ox at exePath. It
// never comes from the caller's PATH: an entry there can be temporary or
// writable by someone else, and ~/.zshenv would keep it for every later shell.
// A standard bin directory that links to the binary wins, because it stays
// across upgrades. Otherwise it is where the binary really is; os.Executable
// reports a symlink on macOS, so links are resolved first. It returns "" when no
// directory offers this binary as `ox`: saving one would put no ox on PATH, or
// someone else's.
func pathDir(exePath string) string {
	resolved, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		resolved = exePath
	}
	name := "ox"
	if runtime.GOOS == "windows" {
		name = "ox.exe"
	}
	for _, dir := range stableBinDirs(resolved) {
		if samePath(filepath.Join(dir, name), resolved) {
			return dir
		}
	}
	if filepath.Base(resolved) != name {
		return ""
	}
	return filepath.Dir(resolved)
}

// stableBinDirs are the bin directories whose owner already controls this ox:
// the Homebrew prefix that holds a Cellar binary, and the person's own
// ~/.local/bin. A shared directory such as /usr/local/bin is not preferred,
// since another account may write it; an ox installed there as a real file is
// still found through its own path.
func stableBinDirs(resolved string) []string {
	var dirs []string
	// three levels above <prefix>/Cellar/<formula>/<version>/bin
	cellar := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(resolved))))
	if filepath.Base(cellar) == "Cellar" {
		dirs = append(dirs, filepath.Join(filepath.Dir(cellar), "bin"))
	}
	if home := homeDir(); home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	return dirs
}

// shadowingOx returns the first `ox` on the caller's PATH when it is a
// different file than the running ox, or "" when the running ox wins, no ox is
// on PATH, or the check could not read PATH. Entries that are missing
// or not executable are skipped, as the shell skips them. An empty entry is the
// current directory.
func (c *OxInPathCheck) shadowingOx(exePath string) string {
	name := "ox"
	if runtime.GOOS == "windows" {
		name = "ox.exe"
	}
	for _, dir := range filepath.SplitList(c.callerPath()) {
		if dir == "" {
			// an empty entry is the current directory, and shells search it
			wd, err := os.Getwd()
			if err != nil {
				continue
			}
			dir = wd
		}
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		if samePath(candidate, exePath) {
			return ""
		}
		return candidate
	}
	return ""
}

// shadowedResult reports that a bare `ox` starts winner, not the SageOx at
// exePath. It names both files and the one move that fixes it.
func shadowedResult(name, winner, exePath string) doctor.CheckResult {
	return doctor.CheckResult{
		Name:   name,
		Status: doctor.StatusWarn,
		Message: fmt.Sprintf(
			"bare `ox` resolves to %s, not the SageOx at %s.",
			winner, exePath,
		),
		Fix: fmt.Sprintf(
			"A hook or tool with this PATH order starts %s instead of SageOx.\n"+
				"Put %s ahead of %s on PATH, or remove the other ox.\n"+
				"If it is homebrew-core's `ox` (a text editor), run `brew uninstall ox` first;\n"+
				"`brew install sageox/tap/ox` installs SageOx.",
			winner, filepath.Dir(exePath), filepath.Dir(winner),
		),
		// the repair only appends to PATH, which cannot beat an ox that comes first
		ManualOnly: true,
	}
}

// notInstalledFixText points at the official install routes
// rather than `go install`/`make install`, which do not track releases.
// The brew formula must stay fully qualified: homebrew-core ships an
// unrelated `ox` (a Rust text editor) and core wins every bare-name lookup,
// so `brew install ox` installs that instead, tap or no tap. Do not link the
// README here: it recommends a `curl … | bash` installer fetched from a
// mutable branch (issue #937).
const notInstalledFixText = "brew install sageox/tap/ox        # recommended\n" +
	"Download a release: https://github.com/sageox/ox/releases/latest"

// nonZshRestartLine is required by contract D15: non-interactive,
// non-login bash sources nothing by default (not ~/.bashrc, not
// ~/.profile -- only $BASH_ENV, which is too obscure and too global to
// send users to). So for every shell except zsh, editing the rc file
// alone does not help a tool that is already running: it must be
// restarted from a fresh terminal to pick up the change.
const nonZshRestartLine = "Then restart your AI coding tool from a new terminal so it picks up the change."

// offPathFixText renders the canonical off-PATH remediation for the
// detected shell: why the shell can't see PATH edits made elsewhere, the
// exact line to add to the file that shell actually reads, and (per D15)
// a restart reminder for every shell but zsh.
func offPathFixText(kind shellKind, dir string) string {
	rc := shellRCFor(kind)
	fix := explanationFor(kind) + "\n" +
		"Add this line to " + rc.file + ":\n" +
		"    " + rc.line(dir)
	if kind != shellZsh {
		fix += "\n" + nonZshRestartLine
	}
	return fix
}

// explanationFor returns why the given shell can't see PATH edits made to
// the wrong file. The zsh sentence is the contract's canonical wording
// (D2, amended by D14 to say "tools" not "agents") -- copied verbatim,
// since zsh is the macOS default and ~/.zshenv is the one file genuinely
// always read by a non-interactive shell. Per D15, non-zsh shells must NOT
// claim any file is "always read" (non-interactive, non-login bash reads
// nothing by default) -- state plainly that the tool only sees the
// environment of the terminal it was started from.
func explanationFor(kind shellKind) string {
	if kind == shellZsh {
		return "Every zsh reads ~/.zshenv. AI coding tool hooks can miss a PATH set only in ~/.zshrc."
	}
	return "AI coding tools inherit the environment of the terminal they were started from, not any change made after they launched."
}

// shellRCFile names the file a shell's non-interactive hook actually reads,
// plus how to render the PATH-append line for that shell.
type shellRCFile struct {
	file string
	line func(dir string) string
}

// shellRCFor maps a shell family to its rc file per contract D15 (the
// corrected D1 table). The zsh/bash/fish rows are the shells AI coding
// tools commonly run under; "unknown" never claims a specific file that
// might be wrong.
//
// The directory is escaped for the inside of a double-quoted string before
// it lands in the line (issue #1162): the person pastes this line into a
// startup file that runs on every new shell, so a directory named with $,
// ` or " must read as text there, never as code. Same escaping as
// scripts/install.sh's dq_escape_posix / dq_escape_fish.
func shellRCFor(kind shellKind) shellRCFile {
	exportLine := func(dir string) string {
		return fmt.Sprintf(`export PATH="$PATH:%s"`, posixDQEscaper.Replace(dir))
	}
	switch kind {
	case shellZsh:
		return shellRCFile{file: "~/.zshenv", line: exportLine}
	case shellBash:
		home, _ := os.UserHomeDir()
		return shellRCFile{file: bashStartupFile(runtime.GOOS, home, fileExists), line: exportLine}
	case shellFish:
		return shellRCFile{
			file: "~/.config/fish/config.fish",
			line: func(dir string) string { return fmt.Sprintf(`fish_add_path -- "%s"`, fishDQEscaper.Replace(dir)) },
		}
	default:
		return shellRCFile{file: "your shell's startup file", line: exportLine}
	}
}

// posixDQEscaper escapes text for the inside of a POSIX double-quoted
// string, where sh, bash and zsh expand \, ", $ and `.
var posixDQEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`")

// fishDQEscaper escapes text for the inside of a fish double-quoted string,
// where fish expands only \, " and $ (a backtick is literal there).
var fishDQEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`)

// bashStartupFile names the file the bash in a new terminal reads, which is
// the environment an AI coding tool started from that terminal inherits
// (issue #1162). macOS terminals open login shells, which read the first of
// ~/.bash_profile, ~/.bash_login and ~/.profile that exists and never read
// ~/.bashrc on their own. Naming the file that already exists matters: a new
// ~/.bash_profile would stop bash from reading an existing ~/.profile. Linux
// terminals open non-login shells, which read ~/.bashrc.
func bashStartupFile(goos, home string, exists func(string) bool) string {
	if goos != "darwin" {
		return "~/.bashrc"
	}
	if home != "" {
		for _, name := range []string{".bash_profile", ".bash_login", ".profile"} {
			if exists(filepath.Join(home, name)) {
				return "~/" + name
			}
		}
	}
	return "~/.bash_profile"
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// detectHookShell returns the shell binary to probe and its family,
// detected from $SHELL's basename. When $SHELL is unset, it defaults to
// the zsh row on darwin and the bash row on linux (contract D1).
func detectHookShell() (path string, kind shellKind) {
	if shellEnv := os.Getenv("SHELL"); shellEnv != "" {
		return shellEnv, classifyShell(shellEnv)
	}
	switch runtime.GOOS {
	case "darwin":
		return "/bin/zsh", shellZsh
	case "linux":
		return "/bin/bash", shellBash
	default:
		return "", shellUnknown
	}
}

func classifyShell(path string) shellKind {
	switch filepath.Base(path) {
	case "zsh":
		return shellZsh
	case "bash":
		return shellBash
	case "fish":
		return shellFish
	default:
		return shellUnknown
	}
}

// notFoundSentinel is what the probe script prints when `command -v`
// fails. The not-found answer travels on stdout rather than in the exit
// code because shells disagree on the code: bash and zsh exit 1, but dash
// -- which IS /bin/sh on Debian and Ubuntu -- exits 127. Reading the code
// instead made the check report "inconclusive" on most Linux machines,
// exactly where it was supposed to report "ox is off PATH".
const notFoundSentinel = "__OX_NOT_FOUND__"

// probeShellPath runs `<shellPath> -c "command -v <binary>"` under a
// scrubbed environment -- deliberately NOT inheriting the caller's PATH,
// since that would just re-test whatever shell launched `ox doctor` and
// reproduce the exact false-green this check exists to catch.
func probeShellPath(ctx context.Context, shellPath, binary string) (string, error) {
	if shellPath == "" {
		return "", ErrShellProbeInconclusive
	}
	if _, err := os.Stat(shellPath); err != nil {
		return "", ErrShellProbeInconclusive
	}
	// startup files kept by sudo belong to another account; do not run them as root
	if underSudo() {
		return "", ErrShellProbeInconclusive
	}
	// zsh resolves a relative ZDOTDIR against the working directory, which can be
	// a checkout that ships its own .zshenv, so do not start it there
	if zdot := os.Getenv("ZDOTDIR"); zdot != "" && !filepath.IsAbs(zdot) {
		return "", ErrShellProbeInconclusive
	}

	// The leading newline guarantees our answer starts its own line even if
	// a startup file wrote without a trailing one -- otherwise its text and
	// the answer share a line ("welcome/bin/sh") and no amount of line
	// splitting can separate them. The `|| printf` makes a clean not-found
	// exit 0, so a non-zero exit now means only one thing: the shell failed.
	script := "printf '\\n'; command -v " + binary + " 2>/dev/null || printf '%s' " + notFoundSentinel
	cmd := exec.CommandContext(ctx, shellPath, "-c", script)
	cmd.Env = scrubbedShellEnv()

	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ErrShellProbeInconclusive
		}
		// Any non-zero exit means the shell exited for a reason unrelated
		// to whether ox is on PATH: a config error in the user's own
		// startup file (zsh -c always sources ~/.zshenv, even
		// non-interactively), or an explicit `exit N` in it. That must be
		// reported as inconclusive, never misread as "ox is missing" -- a
		// supported shell dying in its own rc file is not the same fact as
		// ox being absent. This also covers failing to start the shell at
		// all (bad path, permission denied).
		return "", ErrShellProbeInconclusive
	}

	resolved := strings.TrimSpace(string(out))
	// A startup file is free to print to stdout before our script ever runs
	// (an `echo` in ~/.zshenv is the common case). Both `command -v` and the
	// sentinel emit exactly one final line, so the answer is the last line
	// and anything above it is the shell's own noise. Comparing the whole
	// output instead would read "noise\n<sentinel>" as a resolved path and
	// report a shadowed binary that does not exist.
	if idx := strings.LastIndexByte(resolved, '\n'); idx >= 0 {
		resolved = strings.TrimSpace(resolved[idx+1:])
	}
	if resolved == notFoundSentinel {
		return "", ErrNotFoundInShell
	}
	if resolved == "" {
		// The script always prints either a path or the sentinel, so empty
		// output means we never saw the answer -- a startup file that
		// redirects stdout (`exec >/dev/null`) is the realistic cause. That
		// is unknown, not absent, and must not become an off-PATH warning.
		return "", ErrShellProbeInconclusive
	}
	return resolved, nil
}

// scrubbedShellEnv builds the minimal environment a non-interactive agent
// hook shell actually gets: HOME/USER so shell startup files resolve
// correctly, plus the platform-default PATH a login-less shell inherits
// before its own startup files run (the macOS/Linux "_PATH_DEFPATH" set) --
// the shell's own startup files are expected to extend it further.
//
// This trades off two failure modes, and picking the wrong side of either
// has already happened once on this exact line:
//   - Inheriting the caller's real PATH re-tests whatever shell launched
//     `ox doctor` and reproduces the exact false-green this check exists to
//     catch (a PATH entry ox needs lives only in ~/.zshrc, which a `zsh -c`
//     hook never sources).
//   - Scrubbing PATH down to nothing (or too little) makes a healthy
//     machine look off-PATH when a real hook shell would have resolved ox
//     via its inherited system PATH -- a false positive that trains people
//     to ignore doctor.
//
// The platform-default set is what a real non-interactive, non-login shell
// is actually seeded with before its own rc files run, so it reproduces
// that environment without importing the caller's PATH.
func scrubbedShellEnv() []string {
	env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		env = append(env, "HOME="+home)
	}
	if user := os.Getenv("USER"); user != "" {
		env = append(env, "USER="+user)
	}
	// zsh reads $ZDOTDIR/.zshenv when it is set, and the advice and the fix name
	// that file, so the probe must read it too
	if zdot := os.Getenv("ZDOTDIR"); zdot != "" {
		env = append(env, "ZDOTDIR="+zdot)
	}
	return env
}

// samePath reports whether two paths refer to the same file, resolving
// symlinks on both sides so a symlinked launcher isn't reported as
// "shadowed" by its own target.
func samePath(a, b string) bool {
	if a == b {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA == nil && errB == nil && ra == rb {
		return true
	}
	// a hard link is the same file under another name
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// compile-time interface check
var _ doctor.Check = (*OxInPathCheck)(nil)

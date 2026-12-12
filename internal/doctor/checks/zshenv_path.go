package checks

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/sageox/ox/internal/fileutil"
)

// NoModifyPathEnv opts a machine out of every ox write to a shell startup
// file: the installer and `ox doctor --fix-slug ox-in-path` print the PATH
// line instead. Modeled on rustup's --no-modify-path, for people who manage
// their dotfiles themselves. Any value except "" and "0" opts out.
const NoModifyPathEnv = "SAGEOX_NO_MODIFY_PATH"

// The markers fence the one block ox owns in ~/.zshenv, so a later run can
// find, update and remove it without touching the user's own lines.
// scripts/install.sh writes the same block; keep the two in step.
const (
	zshenvBlockStart = "# >>> ox >>>"
	zshenvBlockEnd   = "# <<< ox <<<"
)

// ZshenvOutcome says what EnsureZshenvPath did and, when it wrote nothing
// because it must not or could not, why.
type ZshenvOutcome struct {
	Path    string // the file zsh reads for every shell, ~/.zshenv
	Changed bool   // the file was written
	Already bool   // the block was already there with this directory
	Reason  string // why nothing was written; empty when Changed or Already
}

// EnsureZshenvPath puts dir on PATH for every zsh, interactive or not, by
// writing a marked block to ~/.zshenv. That reaches a hook that runs in
// `zsh -c` and a tool started from any zsh; an export that lives only in
// ~/.zshrc reaches neither unless the tool was started interactively. A tool
// that starts with no shell and runs hooks in sh reads neither file.
//
// It never fails the caller. When it must not write (opted out, ZDOTDIR moves
// the file, ~/.zshenv is a symlink a dotfile manager owns) or cannot, it
// returns a Reason and leaves the file alone, and the caller prints the line
// for the person to add.
func EnsureZshenvPath(home, dir string) ZshenvOutcome {
	out := ZshenvOutcome{}
	if home != "" {
		out.Path = filepath.Join(home, ".zshenv")
	}
	if reason := zshenvRefusal(home, dir); reason != "" {
		out.Reason = reason
		return out
	}

	existing, err := os.ReadFile(out.Path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		out.Reason = fmt.Sprintf("could not read ~/.zshenv: %v", err)
		return out
	}

	block := zshenvBlock(dir)
	updated, changed, err := withZshenvBlock(string(existing), block)
	if err != nil {
		out.Reason = err.Error()
		return out
	}
	if !changed {
		out.Already = true
		return out
	}

	// a new startup file is private: one that others can write runs their code
	perm := os.FileMode(0o600)
	if info, statErr := os.Stat(out.Path); statErr == nil {
		perm = info.Mode().Perm()
	}
	if err := fileutil.AtomicWriteBytes(out.Path, []byte(updated), perm); err != nil {
		out.Reason = fmt.Sprintf("could not write ~/.zshenv: %v", err)
		return out
	}
	out.Changed = true
	return out
}

// zshenvRefusal says why EnsureZshenvPath must not write dir into the
// ~/.zshenv under home, or "" when it may. The check also asks it before a
// repair runs, so that doctor does not offer a repair it would refuse.
func zshenvRefusal(home, dir string) string {
	if home == "" {
		return "the home directory is unknown"
	}
	if dir == "" {
		return "no directory holds this binary as `ox`"
	}
	// the directory lands inside one line of a file every zsh runs, as one
	// PATH entry: a newline ends the line and a colon makes a second entry
	if strings.ContainsAny(dir, "\r\n:") {
		return "the install directory has a newline, carriage return or colon in its name"
	}
	return zshenvOffLimits(filepath.Join(home, ".zshenv"))
}

// geteuid is a seam so tests can act as root.
var geteuid = os.Geteuid

// underSudo reports root acting through sudo. HOME and ZDOTDIR can then still
// name the invoking person's files: running them would run their code as root,
// and a file root writes there is one they cannot edit.
func underSudo() bool {
	return geteuid() == 0 && os.Getenv("SUDO_USER") != ""
}

// zshenvOffLimits says why ox must not edit the startup file at path, or ""
// when it may: the person opted out, ZDOTDIR moves the file zsh reads, a
// dotfile manager owns it, others can write it, or this runs under sudo.
func zshenvOffLimits(path string) string {
	if v := os.Getenv(NoModifyPathEnv); v != "" && v != "0" {
		return NoModifyPathEnv + " is set"
	}
	if underSudo() {
		return "this runs under sudo, so ~/.zshenv is left to your own account"
	}
	// zsh reads $ZDOTDIR/.zshenv when ZDOTDIR is set, so ~/.zshenv may not be
	// the file a hook shell reads.
	if os.Getenv("ZDOTDIR") != "" {
		return "ZDOTDIR is set, so zsh reads $ZDOTDIR/.zshenv instead of ~/.zshenv"
	}
	// stow, chezmoi and home-manager keep ~/.zshenv as a link into a managed
	// tree; an edit there is overwritten or breaks their next apply.
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "~/.zshenv is a symlink, so a dotfile manager owns it"
	}
	// the write replaces the file and copies only its mode bits. A POSIX ACL
	// shows there as group write, so a copy could hand the whole group write
	// access to code that zsh runs. Windows reports these bits for any file.
	if info, err := os.Stat(path); err == nil && runtime.GOOS != "windows" && info.Mode().Perm()&0o022 != 0 {
		return "others can write to ~/.zshenv, and replacing it could change who can"
	}
	return ""
}

// zshenvPathLine is the one line inside the block. dirEscaped is already
// escaped for the inside of a double-quoted string. The separator is added only
// to a non-empty PATH: an empty entry means the current directory.
func zshenvPathLine(dirEscaped string) string {
	return fmt.Sprintf(`case ":$PATH:" in *":%s:"*) ;; *) export PATH="${PATH:+$PATH:}%s" ;; esac`, dirEscaped, dirEscaped)
}

// zshenvBlock renders the block for dir. The directory is escaped for the
// inside of a double-quoted string, so a name with $ or a backtick reads as
// text in a file that runs on every shell (issue #1162).
//
// The export is skipped when dir is already a whole PATH entry. Every zsh
// reads ~/.zshenv, and a nested shell inherits the PATH its parent extended,
// so an unconditional append lists dir once per nesting level. scripts/install.sh
// writes the same line; keep the two in step.
func zshenvBlock(dir string) string {
	return zshenvBlockStart + "\n" +
		zshenvPathLine(posixDQEscaper.Replace(dir)) + "\n" +
		zshenvBlockEnd + "\n"
}

// legacyZshenvLine matches the line an earlier build wrote inside the block,
// before it skipped a directory already on PATH. The directory part may hold
// only literal characters and backslash escapes, what the writer produced: a
// $ or backtick means someone edited the line, and re-emitting it in the guard
// would run their expansion twice.
var legacyZshenvLine = regexp.MustCompile("^export PATH=\"\\$PATH:((?:[^\"\\\\$`]|\\\\.)*)\"$")

// MigrateZshenvBlock rewrites an ox block written before the guard so that it
// has the guard, keeping the directory it already exports. It never changes
// which directory a block names: a stable symlink directory is chosen on
// purpose, and an upgrade that removes the versioned target must not leave
// hooks without ox. Anything else, including a block someone edited, is left
// as it is. Like EnsureZshenvPath it never fails the caller; Changed says
// whether the file was written.
func MigrateZshenvBlock(home string) ZshenvOutcome {
	out := ZshenvOutcome{}
	if home == "" {
		out.Reason = "the home directory is unknown"
		return out
	}
	out.Path = filepath.Join(home, ".zshenv")
	if reason := zshenvOffLimits(out.Path); reason != "" {
		out.Reason = reason
		return out
	}
	existing, err := os.ReadFile(out.Path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			out.Reason = fmt.Sprintf("could not read ~/.zshenv: %v", err)
		}
		return out
	}
	updated, changed := migrateLegacyZshenvBlock(string(existing))
	if !changed {
		return out
	}
	perm := os.FileMode(0o600)
	if info, statErr := os.Stat(out.Path); statErr == nil {
		perm = info.Mode().Perm()
	}
	if err := fileutil.AtomicWriteBytes(out.Path, []byte(updated), perm); err != nil {
		out.Reason = fmt.Sprintf("could not write ~/.zshenv: %v", err)
		return out
	}
	out.Changed = true
	return out
}

// migrateLegacyZshenvBlock replaces the first ox block with its guarded form
// when the block is exactly the three lines an earlier build wrote.
func migrateLegacyZshenvBlock(content string) (string, bool) {
	lines := strings.SplitAfter(content, "\n")
	for i := 0; i+2 < len(lines); i++ {
		if strings.TrimRight(lines[i], "\r\n") != zshenvBlockStart {
			continue
		}
		m := legacyZshenvLine.FindStringSubmatch(strings.TrimRight(lines[i+1], "\r\n"))
		if m == nil || strings.TrimRight(lines[i+2], "\r\n") != zshenvBlockEnd {
			return content, false
		}
		block := zshenvBlockStart + "\n" + zshenvPathLine(m[1]) + "\n" + zshenvBlockEnd + "\n"
		return strings.Join(lines[:i], "") + block + strings.Join(lines[i+3:], ""), true
	}
	return content, false
}

// withZshenvBlock returns content with block in place and whether that
// changed anything: a missing block is appended on its own line, a block
// naming another directory is rewritten where it stands, and an identical
// block is left alone.
func withZshenvBlock(content, block string) (string, bool, error) {
	lines := strings.SplitAfter(content, "\n")
	start, end := -1, -1
	for i, line := range lines {
		switch strings.TrimRight(line, "\r\n") {
		case zshenvBlockStart:
			if start == -1 {
				start = i
			}
		case zshenvBlockEnd:
			if start != -1 && end == -1 {
				end = i
			}
		}
	}

	switch {
	case start == -1:
		// A file without a final newline would glue the marker onto its last
		// line, so end that line first and leave a blank line before ours.
		sep := ""
		if content != "" {
			sep = "\n"
			if !strings.HasSuffix(content, "\n") {
				sep = "\n\n"
			}
		}
		return content + sep + block, true, nil
	case end == -1:
		return "", false, errors.New("~/.zshenv has an unterminated ox block; fix it by hand")
	}

	current := strings.Join(lines[start:end+1], "")
	if !strings.HasSuffix(current, "\n") {
		current += "\n"
	}
	if current == block {
		return content, false, nil
	}
	return strings.Join(lines[:start], "") + block + strings.Join(lines[end+1:], ""), true, nil
}

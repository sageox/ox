package checks

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
// writing a marked block to ~/.zshenv. AI coding tools run hooks in a
// non-interactive shell that reads ~/.zshenv and never ~/.zshrc, so a PATH
// export that lives only in ~/.zshrc leaves every hook unable to find ox.
//
// It never fails the caller. When it must not write (opted out, ZDOTDIR moves
// the file, ~/.zshenv is a symlink a dotfile manager owns) or cannot, it
// returns a Reason and leaves the file alone, and the caller prints the line
// for the person to add.
func EnsureZshenvPath(home, dir string) ZshenvOutcome {
	out := ZshenvOutcome{}
	if home == "" {
		out.Reason = "the home directory is unknown"
		return out
	}
	out.Path = filepath.Join(home, ".zshenv")

	// the directory lands inside one line of a file every zsh runs, as one
	// PATH entry: a newline ends the line and a colon makes a second entry
	if strings.ContainsAny(dir, "\r\n:") {
		out.Reason = "the install directory has a newline, carriage return or colon in its name"
		return out
	}
	if v := os.Getenv(NoModifyPathEnv); v != "" && v != "0" {
		out.Reason = NoModifyPathEnv + " is set"
		return out
	}
	// zsh reads $ZDOTDIR/.zshenv when ZDOTDIR is set, so ~/.zshenv may not be
	// the file a hook shell reads.
	if os.Getenv("ZDOTDIR") != "" {
		out.Reason = "ZDOTDIR is set, so zsh reads $ZDOTDIR/.zshenv instead of ~/.zshenv"
		return out
	}
	// stow, chezmoi and home-manager keep ~/.zshenv as a link into a managed
	// tree; an edit there is overwritten or breaks their next apply.
	if info, err := os.Lstat(out.Path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		out.Reason = "~/.zshenv is a symlink, so a dotfile manager owns it"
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

// zshenvBlock renders the block for dir. The directory is escaped for the
// inside of a double-quoted string, so a name with $ or a backtick reads as
// text in a file that runs on every shell (issue #1162).
//
// The export is skipped when dir is already a whole PATH entry. Every zsh
// reads ~/.zshenv, and a nested shell inherits the PATH its parent extended,
// so an unconditional append lists dir once per nesting level. scripts/install.sh
// writes the same line; keep the two in step.
func zshenvBlock(dir string) string {
	d := posixDQEscaper.Replace(dir)
	return zshenvBlockStart + "\n" +
		fmt.Sprintf(`case ":$PATH:" in *":%s:"*) ;; *) export PATH="$PATH:%s" ;; esac`, d, d) + "\n" +
		zshenvBlockEnd + "\n"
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

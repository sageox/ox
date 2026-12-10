package main

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/sageox/ox/extensions/rulecatalog"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/fileutil"
)

// OxMurmurMarker tags the murmur section ox adds to AGENTS.md / CLAUDE.md. A
// team that deletes the text and keeps the marker does not get the text back.
const OxMurmurMarker = "<!-- ox:murmur -->"

// ensureMurmurSection puts the request for murmurs into the repository's own
// instruction files, and returns the files it wrote.
//
// Claude Code's auto mode blocks a message that neither the user nor those files
// asked for. The directive `ox agent prime` prints is hook output and does not
// count, and .claude/rules/ox-cli.md is gitignored, so a new clone or worktree
// starts without it and `ox murmur` is blocked.
//
// The section is added once: a file that has the marker or the heading is left
// alone, so a team's own wording stays.
func ensureMurmurSection(root *os.Root) ([]string, error) {
	section := rulecatalog.MurmurSection()
	if section == "" || !projectAsksForMurmurs(root.Name()) {
		return nil, nil
	}
	hasAgentsFile := false
	var written []string
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return written, err
		}
		// a symlink's target is handled under its own name, and writing through
		// the link would replace it with a copy. Read-only files stay as they are.
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o200 == 0 {
			continue
		}
		content, err := root.ReadFile(name)
		if err != nil {
			return written, err
		}
		if name == "AGENTS.md" {
			hasAgentsFile = true
		} else if hasAgentsFile && importsAgentsFile(string(content)) {
			continue // Claude Code already reads the section through the import
		}
		updated, changed := addMurmurSection(string(content), section)
		if !changed {
			continue
		}
		if err := fileutil.AtomicWriteBytesInRoot(root, name, []byte(updated), info.Mode().Perm()); err != nil {
			return written, err
		}
		written = append(written, name)
	}
	return written, nil
}

// addMurmurSection inserts section above the ox:prime footer, or at the end.
func addMurmurSection(content, section string) (string, bool) {
	if strings.Contains(content, OxMurmurMarker) || strings.Contains(content, rulecatalog.MurmurHeading) {
		return content, false
	}
	before, footer := content, ""
	if i := strings.Index(content, OxPrimeMarker); i >= 0 && (i == 0 || content[i-1] == '\n') {
		before, footer = content[:i], content[i:]
	}
	block := OxMurmurMarker + "\n" + section
	eol := "\n"
	if strings.Contains(content, "\r\n") {
		eol = "\r\n"
		block = strings.ReplaceAll(block, "\n", eol)
	}
	out := block
	if before = strings.TrimRight(before, "\r\n"); before != "" {
		out = before + eol + eol + block
	}
	if footer != "" {
		out += eol + footer
	}
	return out, true
}

func importsAgentsFile(content string) bool {
	for line := range strings.Lines(content) {
		if strings.TrimSpace(line) == "@AGENTS.md" {
			return true
		}
	}
	return false
}

// projectAsksForMurmurs reads the project setting only. The file is committed,
// so one person's user setting must not decide what the whole team gets. An
// unreadable config means no write.
func projectAsksForMurmurs(gitRoot string) bool {
	cfg, err := config.LoadProjectConfig(gitRoot)
	if err != nil || cfg == nil {
		return false
	}
	return config.NormalizeMurmuring(cfg.GetMurmuring()) == config.MurmuringAuto
}

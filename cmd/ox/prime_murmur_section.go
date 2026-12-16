package main

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"strings"

	"github.com/sageox/ox/extensions/rulecatalog"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/fileutil"
)

// OxMurmurMarker tags the murmur section ox adds to AGENTS.md / CLAUDE.md. A
// team that deletes the text and keeps the marker does not get the text back.
const OxMurmurMarker = "<!-- ox:murmur -->"

// oxMurmurEndMarker closes the section, so uninstall can take out exactly it.
const oxMurmurEndMarker = "<!-- /ox:murmur -->"

// ensureMurmurSection puts the request for murmurs into the repository's own
// instruction files, and returns the files it wrote or linked.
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
		} else if hasAgentsFile && pointsAtAgentsFile(string(content)) {
			continue // the section is in AGENTS.md already
		}
		updated, changed := addMurmurSection(string(content), section)
		if !changed {
			continue
		}
		// a save that landed since the read wins; the next prime tries again
		if cur, err := root.ReadFile(name); err != nil || string(cur) != string(content) {
			continue
		}
		if err := fileutil.AtomicWriteBytesInRoot(root, name, []byte(updated), info.Mode().Perm()); err != nil {
			return written, err
		}
		written = append(written, name)
	}
	if hasAgentsFile && linkClaudeFile(root) {
		written = append(written, "CLAUDE.md")
	}
	return written, nil
}

// linkClaudeFile adds the CLAUDE.md link `ox init` makes, where it is missing:
// Claude Code does not read AGENTS.md on its own. A link that cannot be made
// (Windows without developer mode) is not fatal, so the markers still count.
func linkClaudeFile(root *os.Root) bool {
	if _, err := root.Lstat("CLAUDE.md"); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err := root.Symlink("AGENTS.md", "CLAUDE.md"); err != nil {
		slog.Warn("link CLAUDE.md to AGENTS.md", "error", err)
		return false
	}
	return true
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
	block := OxMurmurMarker + "\n" + section + oxMurmurEndMarker + "\n"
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

// removeMurmurSection drops the block from the opening marker to the closing
// one. With no closing marker only the opening line goes, because the text
// below it may be the team's.
func removeMurmurSection(content string) string {
	i := strings.Index(content, OxMurmurMarker)
	// a marker quoted inside a line of prose is not a section
	if i < 0 || (i > 0 && content[i-1] != '\n') {
		return content
	}
	rest := content[i+len(OxMurmurMarker):]
	if _, after, found := strings.Cut(rest, oxMurmurEndMarker); found {
		rest = after
	}
	return content[:i] + strings.TrimLeft(rest, "\r\n")
}

// pointsAtAgentsFile reports a CLAUDE.md that imports AGENTS.md, or that is a
// symlink git checked out as a text file holding its target. Writing into that
// one would commit a broken link.
func pointsAtAgentsFile(content string) bool {
	if strings.TrimSpace(content) == "AGENTS.md" {
		return true
	}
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

package main

import (
	"os"
	"regexp"
	"strings"

	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/claude"
	"github.com/sageox/ox/internal/constants"
)

// Values of teamContextInfo.MemoryStatus, set only when there is no team memory
// to show. The empty string means memory is present and inlined as usual.
const (
	memoryStatusNotEnabled = "not_enabled"
	memoryStatusEmpty      = "empty"
)

// memoryStatusText is what prime tells the AI coworker for each status.
var memoryStatusText = map[string]string{
	memoryStatusNotEnabled: "memory not enabled",
	memoryStatusEmpty:      "no team memory yet",
}

var htmlCommentRe = regexp.MustCompile(`(?s)<!--.*?-->`)

// headingRe matches a Markdown heading: 1-6 #, then a space or the line end.
// "#1937 fixed" and "#tag" are text, not headings.
var headingRe = regexp.MustCompile(`^#{1,6}(\s|$)`)

// isBlankMemoryTemplate reports whether a MEMORY.md carries nothing a reader
// could use: only headings, blank lines, and complete HTML comments. That is
// the file a new team context starts with, before the first distill.
//
// A comment that never closes is not stripped. Text after it may be real
// memory, and hiding real memory is worse than inlining a blank template.
func isBlankMemoryTemplate(content string) bool {
	for _, line := range strings.Split(htmlCommentRe.ReplaceAllString(content, ""), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || headingRe.MatchString(line) {
			continue
		}
		return false
	}
	return true
}

// teamMemoryStatus says why prime has no MEMORY.md content to show, or returns
// "" when it has some. Daily, weekly, and monthly summaries count as memory:
// they are reachable even when MEMORY.md is still the blank template.
func teamMemoryStatus(info *teamContextInfo) string {
	if info.MemoryContent != "" ||
		len(info.MemoryDaily) > 0 || len(info.MemoryWeekly) > 0 || len(info.MemoryMonthly) > 0 {
		return ""
	}
	if !auth.IsMemoryEnabled() {
		return memoryStatusNotEnabled
	}
	return memoryStatusEmpty
}

// readTeamMemoryMD reads the inline prefix of a MEMORY.md, or "" when the whole
// file is only the blank template. The prefix is capped, so a prefix that looks
// blank is checked against the full file: memory written after a long header
// must not be hidden. An unreadable file is shown, never hidden.
func readTeamMemoryMD(path string) string {
	content := claude.ReadFirstLines(path, constants.MaxInlineContextLines)
	if content == "" || !isBlankMemoryTemplate(content) {
		return content
	}
	if full, err := os.ReadFile(path); err != nil || !isBlankMemoryTemplate(string(full)) {
		return content
	}
	return ""
}

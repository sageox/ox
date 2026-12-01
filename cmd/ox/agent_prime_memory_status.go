package main

import (
	"io"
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

// readTeamMemoryMD reads the inline text of a MEMORY.md, or "" when the whole
// file is only the blank template. The read is capped, so a prefix that looks
// blank is checked against the full file: memory written after a long header
// must not be hidden, and the header must not crowd it out of the cap. An
// unreadable file is shown as read, never hidden.
func readTeamMemoryMD(path string) string {
	content := claude.ReadFirstLines(path, constants.MaxInlineContextLines)
	if content == "" || !isBlankMemoryTemplate(content) {
		return content
	}
	data, truncated := readMemoryScanWindow(path)
	if data == nil {
		return content
	}
	if isBlankMemoryTemplate(string(data)) {
		if truncated {
			// blank so far, but the rest was not read: blank is not proven
			return content
		}
		return ""
	}
	return memoryExcerpt(string(data), constants.MaxInlineContextLines)
}

// memoryScanBudget bounds how much of a MEMORY.md the blank check reads. The
// file is shared team content, so its size is not ours to trust.
const memoryScanBudget = 256 << 10

// readMemoryScanWindow reads at most memoryScanBudget bytes of path. It returns
// nil when the file cannot be read, and truncated when the file is longer.
func readMemoryScanWindow(path string) (data []byte, truncated bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err = io.ReadAll(io.LimitReader(f, memoryScanBudget+1))
	if err != nil {
		return nil, false
	}
	if len(data) > memoryScanBudget {
		return data[:memoryScanBudget], true
	}
	return data, false
}

// memoryExcerpt trims the scaffold off the top of a MEMORY.md and keeps the
// first maxLines lines of what follows. Only the leading run is touched: blank
// lines and complete HTML comments are dropped, headings are kept, and the
// first line of anything else starts the body, which is kept exactly as
// written. A code example in the body keeps its comments and blank lines.
func memoryExcerpt(full string, maxLines int) string {
	var head []string
	rest := full
lead:
	for rest != "" {
		line, tail, _ := strings.Cut(rest, "\n")
		t := strings.TrimSpace(line)
		switch {
		case t == "":
			rest = tail
		case headingRe.MatchString(t):
			head = append(head, line)
			rest = tail
		case strings.HasPrefix(t, "<!--"):
			open := strings.Index(rest, "<!--") + len("<!--")
			end := strings.Index(rest[open:], "-->")
			if end < 0 {
				break lead // never closes: it is text, not scaffold
			}
			rest = rest[open+end+len("-->"):]
		default:
			break lead
		}
	}
	out := append(head, strings.Split(rest, "\n")...)
	if len(out) > maxLines {
		out = out[:maxLines]
	}
	return strings.Join(out, "\n")
}

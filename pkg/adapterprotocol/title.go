package adapterprotocol

import (
	"strings"
	"unicode/utf8"
)

// MaxTitleRunes caps a session title, as the live session stream's title line
// contract (sessionstream.LineTypeTitle) does.
const MaxTitleRunes = 200

// CleanTitle is the one shape a RoleTitle entry's Content takes: whitespace
// runs (newlines included) collapsed to single spaces, trimmed, and clipped
// to MaxTitleRunes. An empty result means there is no title to emit.
func CleanTitle(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > MaxTitleRunes {
		s = strings.TrimSpace(string([]rune(s)[:MaxTitleRunes]))
	}
	return s
}

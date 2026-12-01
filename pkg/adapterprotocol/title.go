package adapterprotocol

import (
	"strings"
	"unicode/utf8"
)

// MaxTitleRunes caps a session title as ox writes it, as the live session
// stream's title line contract (sessionstream.LineTypeTitle) does.
const MaxTitleRunes = 200

// MaxRawTitleBytes bounds a title as an adapter sends it. Agent titles run to
// tens of characters, so a longer one is not a title: it is dropped whole,
// never cut, since a cut can leave a credential prefix no detector matches.
const MaxRawTitleBytes = 8 << 10

// RawTitle is a title as an adapter sends it (RoleTitle Content): trimmed and
// nothing more. ox redacts the whole title before it collapses whitespace or
// clips it (CleanTitle); doing either first can hide text from a redaction
// rule. ok is false when there is no title to send: blank, or longer than
// MaxRawTitleBytes.
func RawTitle(s string) (title string, ok bool) {
	s = strings.TrimSpace(s)
	return s, s != "" && len(s) <= MaxRawTitleBytes
}

// CleanTitle is the shape ox writes a title in: whitespace runs (newlines
// included) collapsed to single spaces, trimmed, and clipped to MaxTitleRunes.
// Apply it only to a title that is already redacted in full.
func CleanTitle(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > MaxTitleRunes {
		s = strings.TrimSpace(string([]rune(s)[:MaxTitleRunes]))
	}
	return s
}

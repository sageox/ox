package adapterprotocol

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestCleanTitle(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", MaxTitleRunes+5) // multi-byte: clipped by rune, never mid-character
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain", in: "Fix login redirect", want: "Fix login redirect"},
		{name: "whitespace collapsed and trimmed", in: "  Fix\n\tlogin   redirect \r\n", want: "Fix login redirect"},
		{name: "blank", in: " \n\t ", want: ""},
		{name: "empty", in: "", want: ""},
		{name: "clipped to the cap", in: long, want: strings.Repeat("é", MaxTitleRunes)},
		{name: "no trailing space after a clip", in: strings.Repeat("a", MaxTitleRunes-1) + " b", want: strings.Repeat("a", MaxTitleRunes-1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := CleanTitle(tt.in)
			assert.Equal(t, tt.want, got)
			assert.True(t, utf8.ValidString(got))
			assert.LessOrEqual(t, utf8.RuneCountInString(got), MaxTitleRunes)
		})
	}
}

func TestTitleEntryValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		entry   RawEntry
		wantErr bool
	}{
		{name: "title", entry: RawEntry{Role: RoleTitle, Content: "Fix login redirect", Timestamp: "2026-11-30T20:41:07Z"}},
		{name: "empty title", entry: RawEntry{Role: RoleTitle, Content: ""}, wantErr: true},
		{name: "blank title", entry: RawEntry{Role: RoleTitle, Content: " \n "}, wantErr: true},
		{name: "uncollapsed title", entry: RawEntry{Role: RoleTitle, Content: "Fix   login\nredirect"}},
		{name: "title over the bound", entry: RawEntry{Role: RoleTitle, Content: strings.Repeat("x", MaxRawTitleBytes+1)}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.entry.Validate()
			assert.Equal(t, tt.wantErr, err != nil, "err = %v", err)
		})
	}
}

// An adapter sends a title as written, trimmed only: collapsing or clipping it
// first would hide text from ox's redaction.
func TestRawTitle(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		in     string
		want   string
		wantOK bool
	}{
		{name: "trimmed only", in: "  Fix   login\nredirect \n", want: "Fix   login\nredirect", wantOK: true},
		{name: "longer than the clip", in: strings.Repeat("a", MaxTitleRunes+50), want: strings.Repeat("a", MaxTitleRunes+50), wantOK: true},
		{name: "at the bound", in: strings.Repeat("a", MaxRawTitleBytes), want: strings.Repeat("a", MaxRawTitleBytes), wantOK: true},
		{name: "over the bound", in: strings.Repeat("a", MaxRawTitleBytes+1), want: strings.Repeat("a", MaxRawTitleBytes+1)},
		{name: "blank", in: " \t\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := RawTitle(tt.in)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantOK, ok)
		})
	}
}

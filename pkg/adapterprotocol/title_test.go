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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.entry.Validate()
			assert.Equal(t, tt.wantErr, err != nil, "err = %v", err)
		})
	}
}

package ui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2/compat"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/theme"
)

// TestMarkSource_IsTheWholeBitmap pins the drawing's size: braille packs it 2
// by 4, so a row or column added or dropped silently crops the mark.
func TestMarkSource_IsTheWholeBitmap(t *testing.T) {
	require.Len(t, markSource, MarkRows*4)
	for i, row := range markSource {
		assert.Len(t, []rune(row), MarkWidth*2, "row %d", i)
	}
}

// TestRenderMark_KeepsEveryDot verifies the braille carries the bitmap exactly:
// as many raised dots as the source has ink.
// Failure prevented: a wrong dot bit mirroring or shearing the mark while it
// still looks like "some logo".
func TestRenderMark_KeepsEveryDot(t *testing.T) {
	ink := 0
	for _, row := range markSource {
		ink += len(row) - strings.Count(row, " ")
	}
	dots := 0
	for _, line := range markCells() {
		for _, r := range line {
			if r >= 0x2800 {
				for b := r - 0x2800; b != 0; b &= b - 1 {
					dots++
				}
			}
		}
	}
	assert.Equal(t, ink, dots)

	assert.Equal(t, []string{
		"⠠⣦⣄⡀    ⣠⣴⣾⡿",
		" ⠹⠋⣠⣶⣿⣿⣶⣄⠙⡿⠁",
		"  ⣼⣿⠁  ⠈⣿⣧  ",
		"  ⢻⣿⡀  ⢀⣿⡟  ",
		"⢀⣾⣄⠙⠿⣿⣿⠿⠋⣠⣆ ",
		"⣾⡿⠟⠋    ⠈⠙⠻⠂",
	}, markCells())
}

// TestRenderMark_SameShapeWithAndWithoutColor verifies every row is MarkWidth
// columns in both renderings, and that no-color output carries no escape.
// Failure prevented: rows of uneven width shearing the text drawn beside the
// mark, or an escape sequence reaching a NO_COLOR terminal.
func TestRenderMark_SameShapeWithAndWithoutColor(t *testing.T) {
	prev := theme.Profile
	t.Cleanup(func() { theme.Profile = prev })

	for _, profile := range []colorprofile.Profile{colorprofile.TrueColor, colorprofile.ASCII} {
		theme.Profile = profile
		lines := RenderMark()
		require.Len(t, lines, MarkRows)
		for _, line := range lines {
			assert.Equal(t, MarkWidth, ansi.StringWidth(line))
			if profile == colorprofile.ASCII {
				assert.Equal(t, ansi.Strip(line), line)
			}
		}
	}
}

// TestLockupSource_IsTheWholeBitmap pins the logo drawing's size, for the same
// reason as the mark's: a row or column added or dropped silently crops it.
func TestLockupSource_IsTheWholeBitmap(t *testing.T) {
	require.Len(t, lockupSource, WordmarkRows*4)
	for i, row := range lockupSource {
		assert.Len(t, []rune(row), WordmarkWidth*2, "row %d", i)
	}
}

// TestRenderWordmark_SameShapeWithAndWithoutColor verifies the logo is
// WordmarkRows rows of WordmarkWidth columns that fit an 80-column terminal,
// that the version line follows it, and that no-color output carries no escape.
// Failure prevented: `ox doctor` opening on a logo that wraps or shears, or an
// escape sequence reaching a NO_COLOR terminal.
func TestRenderWordmark_SameShapeWithAndWithoutColor(t *testing.T) {
	prev := theme.Profile
	t.Cleanup(func() { theme.Profile = prev })

	for _, profile := range []colorprofile.Profile{colorprofile.TrueColor, colorprofile.ASCII} {
		theme.Profile = profile
		out := RenderWordmark("1.2.3", true)
		lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
		require.Len(t, lines, WordmarkRows+1)
		for _, line := range lines[:WordmarkRows] {
			assert.Equal(t, WordmarkWidth, ansi.StringWidth(line))
		}
		assert.LessOrEqual(t, WordmarkWidth, 80)
		assert.Contains(t, ansi.Strip(lines[1]), "⣿", "something is drawn")
		assert.Equal(t, "ox 1.2.3 — fix mode", ansi.Strip(lines[WordmarkRows]))
		if profile == colorprofile.ASCII {
			assert.Equal(t, ansi.Strip(out), out)
		}

		bare := RenderWordmark("", false)
		assert.Len(t, strings.Split(strings.TrimSuffix(bare, "\n"), "\n"), WordmarkRows, "no version, no version line")
	}
}

// TestLogos_AreTheLogoGreen verifies both the mark and the full logo are drawn
// in the green the design system gives the logo: sage-400 on a dark terminal,
// sage-700 on a light one.
// Failure prevented: the logo drifting to another sage (it was the darker
// primary green) or the on-dark green being used on a light background, where
// it does not hold.
func TestLogos_AreTheLogoGreen(t *testing.T) {
	prevProfile, prevDark := theme.Profile, compat.HasDarkBackground
	t.Cleanup(func() { theme.Profile, compat.HasDarkBackground = prevProfile, prevDark })
	theme.Profile = colorprofile.TrueColor

	for _, tt := range []struct {
		name string
		dark bool
		want string // the 24-bit foreground escape
	}{
		{name: "dark terminal: sage-400 #99C693", dark: true, want: "38;2;153;198;147"},
		{name: "light terminal: sage-700 #4E7D4C", dark: false, want: "38;2;78;125;76"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			compat.HasDarkBackground = tt.dark
			for _, line := range RenderMark() {
				assert.Contains(t, line, tt.want)
			}
			logo := strings.Split(strings.TrimSuffix(RenderWordmark("1.2.3", false), "\n"), "\n")
			for _, line := range logo {
				assert.Contains(t, line, tt.want)
			}
		})
	}
}

package ui

import (
	"fmt"
	"io"
	"strings"

	lipgloss "charm.land/lipgloss/v2"

	"github.com/sageox/ox/internal/theme"
)

// lockupSource is the SageOx logo, the mark with the word "SageOx" beside it,
// as a 106 by 24 bitmap: any non-space rune is ink. Like markSource it is the
// drawing itself; what a terminal shows is derived from it.
var lockupSource = []string{
	"                   --                                                                                     ",
	"  -              ----                                                                                     ",
	" ----          ------         ----                                                -----                   ",
	"  ----         -----        --------                                            ---------                 ",
	"  ---   ------  ----       ---------                                           -----------                ",
	"   -  ---------  --        ----  ---                                          ------ ------               ",
	"     -----------  -       ----           ----          ----         ---      -----      ----              ",
	"     ---     ----         ----         --------     ----------    -------    ----        ---- ----   ---- ",
	"    ---       ---          ----        ---------   -----------   ---------  ----         ----  ----  ---- ",
	"    ---        --          -------     --   ----  -----   ----  ----   ---- ----         ----   --- ----  ",
	"    ---        ---          --------         ---  ----    ----  ---     --- ----         ----   -------   ",
	"    ---        ---           --------       ----  ---     ----  ---    ---- ----         ----    -----    ",
	"    ---       ---               -----  ---------  ---     ----  ----------- ----         ----     ----    ",
	"    ----      ---                ---- ----------  ---     ----  ----------- ----         ----    -----    ",
	"     ----   ----                  --- ----   ---  ----    ----  ---          ----       ----    -------   ",
	"  --  ----------  -        -     ---- ---    ---  -----   ----  ----         ------    -----    --- ----  ",
	"  ---  -------   --        ---------- ----- ----   -----------   ----------   -------------    ----  ---  ",
	" -----    -     ----       ---------   ---------    ----------   ----------    -----------    ----   ---- ",
	" ------        -----        ------      --------      --------     -------       -------      ---     ----",
	"-----             --                                      ----                                            ",
	"---                                                -      ---                                             ",
	"                                                   ----------                                             ",
	"                                                   ---------                                              ",
	"                                                    -------                                               ",
}

// The logo in braille cells; see markCells for the packing.
const (
	WordmarkWidth = 53
	WordmarkRows  = 6
)

// RenderWordmark returns the SageOx logo (mark and word) followed by an
// optional version line. Pass version="" to suppress the version line
// entirely; pass fixMode=true to append a dim "— fix mode" tag.
//
// The logo is one green, theme.ColorAccent: the logo's own on-dark and
// on-light greens. Without color it is the same characters, unstyled.
func RenderWordmark(version string, fixMode bool) string {
	style := lipgloss.NewStyle().Foreground(theme.Adapt(theme.ColorAccent))
	dimStyle := lipgloss.NewStyle().Foreground(theme.Adapt(theme.ColorDim))
	render := style.Render
	if !theme.ColorEnabled() {
		render = func(s ...string) string { return strings.Join(s, " ") }
	}

	var b strings.Builder
	for _, line := range brailleCells(lockupSource, WordmarkWidth, WordmarkRows) {
		fmt.Fprintln(&b, render(line))
	}
	if version != "" {
		ver := render("ox " + version)
		if fixMode {
			ver += dimStyle.Render(" — fix mode")
		}
		fmt.Fprintln(&b, ver)
	}
	return b.String()
}

// WriteWordmark writes the wordmark to w. Convenience for callers that
// already have an io.Writer (e.g., os.Stderr in doctor's header path).
func WriteWordmark(w io.Writer, version string, fixMode bool) {
	fmt.Fprintln(w)
	fmt.Fprint(w, RenderWordmark(version, fixMode))
	fmt.Fprintln(w)
}

// markSource is the SageOx mark as a 24 by 24 bitmap, in the mark's own
// proportions: any non-space rune is ink. It is the drawing itself; what a
// terminal shows is derived from it.
var markSource = []string{
	"                     ---",
	"  -                -----",
	" ----            -------",
	"  -----         ------- ",
	"  ----    ----    ----- ",
	"   --   --------   ---  ",
	"   -   ----------   --  ",
	"      ------------  -   ",
	"     ----      ----     ",
	"     ---        ---     ",
	"    ----        ----    ",
	"    ----        ----    ",
	"    ----        ----    ",
	"    ----        ----    ",
	"     ---        ---     ",
	"     ----      ----     ",
	"   -  ------------      ",
	"  --   ----------   -   ",
	"  ---   --------   --   ",
	" -----    ----    ----  ",
	" -------         -----  ",
	"-------            ---- ",
	"-----                -  ",
	"---                     ",
}

// Each braille cell holds a 2 by 4 block of the bitmap, so the mark fits in
// MarkWidth by MarkRows cells with nothing lost.
const (
	MarkWidth = 12
	MarkRows  = 6
)

// brailleDots maps a position inside a cell, [row][column], to its dot bit.
var brailleDots = [4][2]rune{{0x01, 0x08}, {0x02, 0x10}, {0x04, 0x20}, {0x40, 0x80}}

// markCells is the mark in braille, one string per terminal row, every row
// MarkWidth cells wide.
func markCells() []string {
	return brailleCells(markSource, MarkWidth, MarkRows)
}

// brailleCells packs a bitmap into braille, 2 by 4 dots to a cell: rows
// strings, each width cells wide. A cell with no ink is a space, not a blank
// braille rune, so the rows read as plain padding wherever braille is
// unavailable.
func brailleCells(source []string, width, rows int) []string {
	ink := func(x, y int) bool {
		if y >= len(source) {
			return false
		}
		row := []rune(source[y])
		return x < len(row) && row[x] != ' '
	}
	out := make([]string, rows)
	for cy := range out {
		cells := []rune(strings.Repeat(" ", width))
		for cx := range cells {
			var dots rune
			for dy := 0; dy < 4; dy++ {
				for dx := 0; dx < 2; dx++ {
					if ink(cx*2+dx, cy*4+dy) {
						dots |= brailleDots[dy][dx]
					}
				}
			}
			if dots != 0 {
				cells[cx] = 0x2800 + dots
			}
		}
		out[cy] = string(cells)
	}
	return out
}

// RenderMark returns the SageOx mark for a spot beside other text: MarkRows
// strings, each MarkWidth columns wide, in the logo's green (theme.ColorAccent,
// the same green as RenderWordmark). Without color it is the same characters,
// unstyled.
func RenderMark() []string {
	style := lipgloss.NewStyle().Foreground(theme.Adapt(theme.ColorAccent))
	lines := markCells()
	if !theme.ColorEnabled() {
		return lines
	}
	for i, line := range lines {
		lines[i] = style.Render(line)
	}
	return lines
}

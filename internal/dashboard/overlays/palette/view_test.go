package palette

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertFits(t *testing.T, out string, width, height int) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	assert.Len(t, lines, height)
	for _, line := range lines {
		assert.LessOrEqual(t, ansi.StringWidth(line), width, "line %q", ansi.Strip(line))
	}
}

// highlighted reports whether the row carrying label uses the selection style
// (near-black text; the background color is dropped on non-color test output).
func highlighted(t *testing.T, out, label string) bool {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(ansi.Strip(line), label) {
			return strings.Contains(line, "38;2;26;29;28")
		}
	}
	require.Failf(t, "row not shown", "%q", label)
	return false
}

// Failure prevented: the palette hides what was typed, highlights the wrong row, or gives no empty state.
func TestViewShowsQueryMatchesAndSelection(t *testing.T) {
	t.Parallel()
	o := New([]Item{
		{Icon: "◎", Label: "Alpha session", Sub: "sessions"},
		{Icon: "⬡", Label: "Beta workspace", Sub: "workspaces"},
		{Icon: "◎", Label: "Gamma session", Sub: "sessions"},
	})
	out := o.View(80, 24)
	assertFits(t, out, 80, 24)
	assert.True(t, highlighted(t, out, "Alpha session"))
	assert.False(t, highlighted(t, out, "Beta workspace"))

	o.Update(keyPress("j"))
	out = o.View(80, 24)
	assert.False(t, highlighted(t, out, "Alpha session"))
	assert.True(t, highlighted(t, out, "Beta workspace"))

	for _, r := range "gam" {
		o.Update(keyPress(string(r)))
	}
	got := ansi.Strip(o.View(80, 24))
	assert.Contains(t, got, "▸ gam")
	assert.Contains(t, got, "Gamma session")
	assert.NotContains(t, got, "Alpha session")
	assert.NotContains(t, got, "no matches")

	o.Update(keyPress("z"))
	got = ansi.Strip(o.View(80, 24))
	assert.Contains(t, got, "no matches")
	assert.NotContains(t, got, "Gamma session")
}

// Failure prevented: a long list overflows the screen or silently drops entries; a long label wraps.
func TestViewCapsTheListAndTruncatesLongLabels(t *testing.T) {
	t.Parallel()
	items := []Item{{Icon: "◎", Label: strings.Repeat("long-label-", 20) + "tail", Sub: "sessions"}}
	for i := 1; i < 14; i++ {
		items = append(items, Item{Icon: "◎", Label: fmt.Sprintf("item-%02d", i), Sub: "sessions"})
	}
	for _, width := range []int{40, 100} {
		out := New(items).View(width, 30)
		assertFits(t, out, width, 30)
		got := ansi.Strip(out)
		assert.Contains(t, got, "long-label-")
		assert.NotContains(t, got, "tail")
		assert.Contains(t, got, "…")
		assert.Contains(t, got, "item-09")
		assert.NotContains(t, got, "item-10")
		assert.Contains(t, got, "+4 more")
	}
	assert.NotContains(t, ansi.Strip(New(items[:10]).View(80, 30)), "more —")
}

package viz

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// waterfall plot area when no row carries a note.
const testPlotX, testPlotW = 214.0, 480.0

// Failure prevented: bars drawn off the shared clock, out of start order, or
// labeled with durations in the wrong scale.
func TestRenderWaterfallSharedClock(t *testing.T) {
	t.Parallel()
	root := renderTree(t, "waterfall", `{"title":"Build","unit":"s","scale":1000,
		"phases":[{"key":"q","label":"queued"},{"key":"r"}],
		"milestones":[{"at":5000,"label":"ready"},{"at":99000,"label":"never"}],
		"rows":[
			{"label":"second","start":4000,"segments":[{"phase":"q","dur":1000},{"phase":"r","dur":5000}]},
			{"label":"first","start":0,"dur":2000,"status":"error"}]}`)

	assert.Equal(t, []string{"first", "second"}, texts(root.all("text", "wfall-lab")))
	assert.Equal(t, []string{"2 s", "6 s"}, texts(root.all("text", "wfall-dur")))

	bars := root.all("rect", "wfall-bar")
	require.Len(t, bars, 3)
	span := 10000.0
	for i, want := range [][2]float64{{0, 2000}, {4000, 1000}, {5000, 5000}} {
		assert.InDelta(t, testPlotX+want[0]/span*testPlotW, bars[i].num(t, "x"), 0.02, "bar %d x", i)
		assert.InDelta(t, want[1]/span*testPlotW, bars[i].num(t, "width"), 0.02, "bar %d width", i)
	}
	assert.Equal(t, "fill:var(--red)", bars[0].attr["style"])
	assert.NotEqual(t, bars[1].attr["style"], bars[2].attr["style"], "phases are told apart")
	assert.Equal(t, []string{"first · 2 s", "second · 1 s", "second · 5 s"}, texts(bars))

	require.Equal(t, []string{"ready"}, texts(root.all("text", "wfall-mslab")), "a milestone past the span is not drawn")
	assert.InDelta(t, testPlotX+testPlotW/2, root.all("line", "wfall-ms")[0].num(t, "x1"), 0.02)

	ticks := root.all("text", "wfall-tick")
	assert.Equal(t, []string{"0 s", "0 s", "2 s", "2 s", "4 s", "4 s", "6 s", "6 s", "8 s", "8 s", "10 s", "10 s"}, texts(ticks))
	assert.InDelta(t, testPlotX+testPlotW, ticks[len(ticks)-1].num(t, "x"), 0.02)
	assert.Equal(t, []string{"queued", "r", "total 10 s"}, texts(root.all("li", "")))
}

// Failure prevented: the chart sends the reader to optimize the widest bar when
// a different chain set the total, or hides the idle time between stages.
func TestRenderWaterfallCriticalPath(t *testing.T) {
	t.Parallel()
	const rows = `[
		{"id":"fetch","label":"fetch","start":0,"dur":20},
		{"id":"lint","label":"lint","start":0,"dur":70,"note":"side job"},
		{"id":"test","label":"test","start":50,"dur":50,"after":"fetch","note":"slow suite"}]`

	root := renderTree(t, "waterfall", `{"unit":"s","rows":`+rows+`}`)
	var off []string
	for _, l := range root.all("text", "wfall-lab") {
		if l.hasClass("wfall-off") {
			off = append(off, l.text)
		}
	}
	assert.Equal(t, []string{"lint"}, off)
	assert.Equal(t, []string{"test"}, texts(root.all("text", "wfall-lab-pole")), "lint is wider but off the path")
	assert.Equal(t, []string{"wait 30 s"}, texts(root.all("text", "wfall-gaplab")))
	assert.Equal(t, []string{"slow suite"}, texts(root.all("text", "wfall-note")))
	assert.Equal(t, []string{"long pole", "wait (idle between stages)", "off critical path", "total 100 s"}, texts(root.all("li", "")))
	assert.Equal(t, "waterfall of 3 stages, total 100 s; longest stage test at 50 s", root.all("svg", "")[0].attr["aria-label"])

	hidden := renderTree(t, "waterfall", `{"hide_off_path":true,"rows":`+rows+`}`)
	assert.Equal(t, []string{"fetch", "test"}, texts(hidden.all("text", "wfall-lab")))
	assert.Equal(t, []string{"1", "2"}, texts(hidden.all("text", "wfall-idx")))
}

// Failure prevented: with no dependency edges the chart invents a critical path
// and dims rows on no evidence.
func TestRenderWaterfallWithoutEdgesAssertsNoPath(t *testing.T) {
	t.Parallel()
	root := renderTree(t, "waterfall", `{"hide_off_path":true,"rows":[{"id":"a","label":"wide","start":0,"dur":9},{"id":"b","label":"late","start":9,"dur":1}]}`)
	assert.Equal(t, []string{"wide", "late"}, texts(root.all("text", "wfall-lab")))
	assert.Empty(t, root.all("", "wfall-off"))
	assert.Empty(t, root.all("rect", "wfall-pole"))
	assert.Equal(t, []string{"total 10"}, texts(root.all("li", "")))
	assert.Equal(t, "waterfall of 2 stages, total 10; longest stage wide at 9", root.all("svg", "")[0].attr["aria-label"])
}

// Failure prevented: a malformed `after` loop hangs the render, or a stage too
// short to see disappears from the chart.
func TestRenderWaterfallDegradesSafely(t *testing.T) {
	t.Parallel()
	loop := renderTree(t, "waterfall", `{"rows":[{"id":"a","label":"a","dur":1,"after":"b"},{"id":"b","label":"b","start":1,"dur":100000,"after":"a"}]}`)
	bars := loop.all("rect", "wfall-bar")
	require.Len(t, bars, 2)
	assert.InDelta(t, 0.6, bars[0].num(t, "width"), 0.001)

	instant := renderTree(t, "waterfall", `{"rows":[{"label":"instant"}]}`)
	assert.Equal(t, []string{"0"}, texts(instant.all("text", "wfall-dur")))
}

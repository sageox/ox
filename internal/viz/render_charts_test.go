package viz

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// elem is one parsed element of a rendered fragment.
type elem struct {
	name     string
	attr     map[string]string
	text     string // own character data plus that of all descendants
	children []*elem
}

var notFinite = regexp.MustCompile(`NaN|[+-]Inf`)

// renderTree renders a pattern and parses the fragment strictly, so a label that
// breaks the markup fails here. No drawn number may be NaN or infinite.
func renderTree(t *testing.T, pattern, data string) *elem {
	t.Helper()
	out, err := Render(pattern, []byte(data))
	require.NoError(t, err)
	require.NotRegexp(t, notFinite, out)

	root := &elem{name: "root"}
	stack := []*elem{root}
	dec := xml.NewDecoder(strings.NewReader(out))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err, "fragment is not well formed: %s", out)
		switch v := tok.(type) {
		case xml.StartElement:
			e := &elem{name: v.Name.Local, attr: map[string]string{}}
			for _, a := range v.Attr {
				e.attr[a.Name.Local] = a.Value
			}
			parent := stack[len(stack)-1]
			parent.children = append(parent.children, e)
			stack = append(stack, e)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			for _, e := range stack {
				e.text += string(v)
			}
		}
	}
	require.Len(t, stack, 1, "unclosed element")
	return root
}

// all returns, in document order, elements with the tag name and class token.
// An empty argument matches anything.
func (e *elem) all(name, class string) []*elem {
	var out []*elem
	for _, c := range e.children {
		if (name == "" || c.name == name) && (class == "" || c.hasClass(class)) {
			out = append(out, c)
		}
		out = append(out, c.all(name, class)...)
	}
	return out
}

func (e *elem) hasClass(class string) bool {
	for _, c := range strings.Fields(e.attr["class"]) {
		if c == class {
			return true
		}
	}
	return false
}

func (e *elem) num(t *testing.T, attr string) float64 {
	t.Helper()
	f, err := strconv.ParseFloat(strings.TrimSuffix(e.attr[attr], "%"), 64)
	require.NoError(t, err, "attribute %s=%q on <%s>", attr, e.attr[attr], e.name)
	return f
}

func texts(es []*elem) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.text)
	}
	return out
}

var numberRE = regexp.MustCompile(`-?\d+(?:\.\d+)?`)

func numbers(t *testing.T, s string) []float64 {
	t.Helper()
	var out []float64
	for _, m := range numberRE.FindAllString(s, -1) {
		f, err := strconv.ParseFloat(m, 64)
		require.NoError(t, err)
		out = append(out, f)
	}
	return out
}

// styleWidth reads the percentage out of a "width:12.5%;..." style attribute.
func styleWidth(t *testing.T, e *elem) float64 {
	t.Helper()
	m := regexp.MustCompile(`width:([\d.]+)%`).FindStringSubmatch(e.attr["style"])
	require.Len(t, m, 2, "style %q", e.attr["style"])
	f, err := strconv.ParseFloat(m[1], 64)
	require.NoError(t, err)
	return f
}

// Failure prevented: a bar whose length or caption disagrees with its value,
// read as fact by whoever reviews the chart.
func TestRenderBarsAreProportionalToValues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, pattern, data, caption string
		labels, values               []string
		widths                       []float64
	}{
		{
			name: "bar chart keeps input order and scales to the largest", pattern: "bar-chart",
			data:    `{"title":"Latency","unit":"ms","bars":[{"label":"b","value":50},{"label":"a","value":200},{"label":"c","value":0}]}`,
			caption: "Latency", labels: []string{"b", "a", "c"}, values: []string{"50 ms", "200 ms", "0 ms"},
			widths: []float64{25, 100, 0},
		},
		{
			name: "cost waterfall captions the sum and puts the currency first", pattern: "cost-waterfall",
			data:    `{"unit":"$","items":[{"name":"compute","value":30},{"name":"storage","value":12.5}]}`,
			caption: "Total $42.5", labels: []string{"compute", "storage"}, values: []string{"$30", "$12.5"},
			widths: []float64{100, 41.7},
		},
		{
			name: "all zero draws empty bars", pattern: "bar-chart",
			data:   `{"bars":[{"label":"z","value":0}]}`,
			labels: []string{"z"}, values: []string{"0"}, widths: []float64{0},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := renderTree(t, tt.pattern, tt.data)
			assert.Equal(t, tt.caption, strings.Join(texts(root.all("figcaption", "")), "|"))
			assert.Equal(t, tt.labels, texts(root.all("span", "bl")))
			assert.Equal(t, tt.values, texts(root.all("span", "bv")))
			var widths []float64
			for _, bar := range root.all("span", "bf") {
				widths = append(widths, styleWidth(t, bar))
			}
			assert.InDeltaSlice(t, tt.widths, widths, 0.05)
		})
	}
}

// Failure prevented: a donut whose arcs or legend shares do not match the parts
// of the whole.
func TestRenderDonutSharesMatchValues(t *testing.T) {
	t.Parallel()
	root := renderTree(t, "donut", `{"unit":"hr","slices":[{"label":"review","value":1},{"label":"build","value":3},{"label":"idle","value":0}]}`)

	arcs := root.all("circle", "")[1:] // the first circle is the background track
	require.Len(t, arcs, 3)
	circ := 2 * math.Pi * 54
	starts := []float64{-90, 0, 270} // 12 o'clock, then a quarter turn, then the end
	wantLen := []float64{circ/4 - 2, circ*3/4 - 2, 0}
	for i, arc := range arcs {
		dash := numbers(t, arc.attr["stroke-dasharray"])
		assert.InDelta(t, wantLen[i], dash[0], 0.02, "arc %d length", i)
		assert.InDelta(t, circ, dash[0]+dash[1], 0.02, "arc %d pattern covers one turn", i)
		assert.InDelta(t, starts[i], numbers(t, arc.attr["transform"])[0], 0.01, "arc %d start", i)
	}
	assert.Equal(t, []string{"1 hr · 25.0%", "3 hr · 75.0%", "0 hr · 0.0%"}, texts(root.all("span", "donut-val")))
	assert.Equal(t, []string{"review", "build", "idle"}, texts(root.all("span", "donut-lab")))
	assert.Equal(t, []string{"4 hr"}, texts(root.all("text", "donut-ctr")))

	one := renderTree(t, "donut", `{"center":"all","slices":[{"label":"only","value":7}]}`)
	dash := numbers(t, one.all("circle", "")[1].attr["stroke-dasharray"])
	assert.InDelta(t, circ, dash[0], 0.02, "a single slice is a closed ring with no separator")
	assert.Equal(t, []string{"all"}, texts(one.all("text", "donut-ctr")))
}

// Failure prevented: a radar vertex that sits at the wrong distance or on the
// wrong axis, so one option looks stronger than it is.
func TestRenderRadarVerticesSitAtTheirValues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, data string
		radii      []float64 // fraction of the outer ring, per axis
	}{
		{"shared ceiling", `{"axes":["n","e","s","w"],"max":10,"series":[{"label":"A","values":[10,5,0,2.5]}]}`, []float64{1, .5, 0, .25}},
		{"observed ceiling", `{"axes":["n","e","s","w"],"series":[{"label":"A","values":[4,2,1,4]}]}`, []float64{1, .5, .25, 1}},
		{"all zero", `{"axes":["n","e","s","w"],"series":[{"label":"A","values":[0,0,0,0]}]}`, []float64{0, 0, 0, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := renderTree(t, "radar", tt.data)
			pts := numbers(t, root.all("polygon", "radar-series")[0].attr["points"])
			require.Len(t, pts, 8)
			dirs := [][2]float64{{0, -1}, {1, 0}, {0, 1}, {-1, 0}} // clockwise from the top
			for i, f := range tt.radii {
				assert.InDelta(t, 120+dirs[i][0]*84*f, pts[2*i], 0.02, "axis %d x", i)
				assert.InDelta(t, 116+dirs[i][1]*84*f, pts[2*i+1], 0.02, "axis %d y", i)
			}
			assert.Equal(t, []string{"n", "e", "s", "w"}, texts(root.all("text", "radar-axis")))
			assert.Equal(t, []string{"A"}, texts(root.all("li", "")))
		})
	}
}

// Failure prevented: a point plotted in the wrong quadrant (flipped y axis, or a
// point past x_max/y_max drawn outside the frame).
func TestRenderQuadrantPlacesPoints(t *testing.T) {
	t.Parallel()
	root := renderTree(t, "quadrant", `{"x_label":"effort","y_label":"impact","x_max":10,"y_max":10,"points":[
		{"label":"quick win","x":0,"y":10},{"label":"money pit","x":10,"y":0},{"label":"past max","x":20,"y":5}]}`)
	box := root.all("rect", "quad-box")[0]
	x0, y0, w, h := box.num(t, "x"), box.num(t, "y"), box.num(t, "width"), box.num(t, "height")

	// x_max grows to 20 so that no point leaves the frame
	want := [][2]float64{{x0, y0}, {x0 + w/2, y0 + h}, {x0 + w, y0 + h/2}}
	dots := root.all("circle", "quad-pt")
	require.Len(t, dots, len(want))
	for i, d := range dots {
		assert.InDelta(t, want[i][0], d.num(t, "cx"), 0.01, "%s x", d.text)
		assert.InDelta(t, want[i][1], d.num(t, "cy"), 0.01, "%s y", d.text)
	}
	assert.Equal(t, []string{"quick win", "money pit", "past max"}, texts(root.all("text", "quad-lab")))
	assert.Equal(t, "end", root.all("text", "quad-lab")[2].attr["text-anchor"], "a label at the right edge points inward")
	assert.Equal(t, []string{"effort →", "impact →"}, texts(root.all("text", "quad-axl")))
}

// Failure prevented: treemap cells whose area lies about size, overlap each
// other, or spill off the canvas.
func TestRenderTreemapAreaIsProportional(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, items string
		labels      []string  // largest first
		sizes       []float64 // in the same order
		total       float64
	}{
		{"mixed with a zero", `{"label":"one","size":1},{"label":"six","size":6},{"label":"none","size":0},{"label":"three","size":3}`,
			[]string{"six", "three", "one", "none"}, []float64{6, 3, 1, 0}, 10},
		// enough cells to share strips both across and down the canvas
		{"shared strips", `{"label":"a","size":6},{"label":"b","size":6},{"label":"c","size":4},{"label":"d","size":3},{"label":"e","size":2},{"label":"f","size":2},{"label":"g","size":1}`,
			[]string{"a", "b", "c", "d", "e", "f", "g"}, []float64{6, 6, 4, 3, 2, 2, 1}, 24},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := renderTree(t, "treemap", `{"unit":"MB","items":[`+tt.items+`]}`)
			assert.Equal(t, tt.labels, texts(root.all("span", "tmap-leg-lab")))
			assert.Equal(t, fmt.Sprintf("%g MB · %.1f%%", tt.sizes[0], tt.sizes[0]/tt.total*100), root.all("span", "tmap-leg-val")[0].text)

			rects := root.all("rect", "")
			require.Len(t, rects, len(tt.sizes))
			for i, r := range rects {
				x, y, w, h := r.num(t, "x"), r.num(t, "y"), r.num(t, "width"), r.num(t, "height")
				assert.InDelta(t, tt.sizes[i]/tt.total*320*200, w*h, 10, "area of %s", r.text)
				assert.True(t, x >= 0 && y >= 0 && x+w <= 320.02 && y+h <= 200.02, "%s leaves the canvas", r.text)
				for _, o := range rects[i+1:] {
					ow := math.Min(x+w, o.num(t, "x")+o.num(t, "width")) - math.Max(x, o.num(t, "x"))
					oh := math.Min(y+h, o.num(t, "y")+o.num(t, "height")) - math.Max(y, o.num(t, "y"))
					assert.False(t, ow > 0.02 && oh > 0.02, "%s overlaps %s", r.text, o.text)
				}
			}
		})
	}
}

// Failure prevented: a flow diagram whose node heights or ribbon widths do not
// match the quantities flowing, or whose stages are out of order.
func TestRenderSankeyWidthsFollowFlow(t *testing.T) {
	t.Parallel()
	root := renderTree(t, "sankey", `{"unit":"req","nodes":[{"name":"done"},{"name":"in"},{"name":"hit"},{"name":"miss"}],
		"links":[{"from":"in","to":"hit","value":30},{"from":"in","to":"miss","value":10},{"from":"hit","to":"done","value":30}]}`)

	nodes := map[string]*elem{}
	for _, r := range root.all("rect", "sankey-node") {
		nodes[strings.Split(r.text, ":")[0]] = r
	}
	require.Len(t, nodes, 4)
	assert.Equal(t, "in: 40 req", nodes["in"].text)
	assert.Equal(t, "done: 30 req", nodes["done"].text)
	perUnit := nodes["in"].num(t, "height") / 40
	for name, v := range map[string]float64{"hit": 30, "miss": 10, "done": 30} {
		assert.InDelta(t, v*perUnit, nodes[name].num(t, "height"), 0.05, "height of %s", name)
	}
	assert.Less(t, nodes["in"].num(t, "x"), nodes["hit"].num(t, "x"))
	assert.Equal(t, nodes["hit"].num(t, "x"), nodes["miss"].num(t, "x"), "same stage, same column")
	assert.Less(t, nodes["hit"].num(t, "x"), nodes["done"].num(t, "x"))
	assert.Greater(t, nodes["miss"].num(t, "y"), nodes["hit"].num(t, "y")+nodes["hit"].num(t, "height"), "nodes in a column do not overlap")

	ribbons := root.all("path", "sankey-link")
	require.Len(t, ribbons, 3)
	assert.Equal(t, []string{"in → hit: 30 req", "in → miss: 10 req", "hit → done: 30 req"}, texts(ribbons))
	srcTop := nodes["in"].num(t, "y")
	for i, v := range []float64{30, 10} {
		n := numbers(t, ribbons[i].attr["d"]) // M sx sy C .. .. tx ty L tx ty+h ...
		assert.InDelta(t, srcTop, n[1], 0.05, "ribbon %d stacks below the previous one", i)
		assert.InDelta(t, v*perUnit, n[9]-n[7], 0.05, "ribbon %d thickness", i)
		srcTop += v * perUnit
	}
}

// Failure prevented: chord arcs that do not reflect how coupled each entity is,
// or an asymmetric or diagonal cell counted into the picture.
func TestRenderChordArcsFollowCoupling(t *testing.T) {
	t.Parallel()
	root := renderTree(t, "chord", `{"labels":["api","web","cli"],"matrix":[[9,3,1],[0,0,0],[1,0,0]]}`)

	arcs := root.all("path", "chord-arc")
	require.Len(t, arcs, 3)
	assert.Equal(t, []string{"api: 4", "web: 3", "cli: 1"}, texts(arcs))
	angle := func(x, y float64) float64 { return math.Mod(math.Atan2(x-130, 130-y)*180/math.Pi+360, 360) }
	for i, total := range []float64{4, 3, 1} {
		n := numbers(t, arcs[i].attr["d"]) // M x y A r r rot large sweep x y ...
		sweep := math.Mod(angle(n[7], n[8])-angle(n[0], n[1])+360, 360)
		assert.InDelta(t, total/8*(360-9), sweep, 0.05, "arc %d", i)
	}
	assert.Equal(t, []string{"api ↔ web: 3", "api ↔ cli: 1"}, texts(root.all("path", "chord-rib")))
	assert.Equal(t, []string{"api", "web", "cli"}, texts(root.all("text", "chord-lab")))
}

// Failure prevented: a partition bar whose shares are wrong, which is how a
// flash or disk layout that does not fit gets approved.
func TestRenderPartitionBarShares(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, total string
		widths      []float64
		shares      []string
	}{
		{"total defaults to the sum", "", []float64{95, 5}, []string{"95.00%", "5.00%"}},
		{"declared capacity leaves free space", `"total":200,`, []float64{47.5, 2.5}, []string{"47.50%", "2.50%"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := renderTree(t, "partition-bar", `{`+tt.total+`"unit":"MB","partitions":[{"label":"app","size":95,"offset":"0x1000"},{"label":"nvs","size":5}]}`)
			var widths []float64
			for _, s := range root.all("span", "pseg") {
				widths = append(widths, styleWidth(t, s))
			}
			assert.InDeltaSlice(t, tt.widths, widths, 0.001)
			assert.Equal(t, []string{"app"}, texts(root.all("span", "pseg-lbl")), "a sliver gets no in-bar label")
			var cells []string
			for _, row := range root.all("tr", "")[1:] {
				cells = append(cells, strings.Join(texts(row.all("td", "")), "|"))
			}
			assert.Equal(t, []string{"app|0x1000|95 MB|" + tt.shares[0], "nvs|—|5 MB|" + tt.shares[1]}, cells)
		})
	}
}

// Failure prevented: a partition map that reorders the address space, hides a
// small partition, ranks sizes wrongly on the log rail, or omits that the rail
// is not linear.
func TestRenderPartitionMapOrderAndLogRail(t *testing.T) {
	t.Parallel()
	root := renderTree(t, "partition-map", `{"unit":"KB","partitions":[
		{"label":"boot","size":10,"offset":"0x0"},
		{"label":"app","size":1000,"flag":"SIGNED","note":"main image"},
		{"label":"cfg","size":100,"group":"proposed","proposed":true},
		{"label":"spare","size":0,"group":"proposed"}]}`)

	assert.Equal(t, []string{"size · log scale"}, texts(root.all("figcaption", "")))
	rows := root.all("div", "pmapv-row")
	require.Len(t, rows, 4)
	var labels, sizes, offsets []string
	var rails []float64
	for _, r := range rows {
		labels = append(labels, r.all("b", "")[0].text)
		sizes = append(sizes, r.all("span", "pmapv-sz")[0].text)
		offsets = append(offsets, r.all("span", "pmapv-off")[0].text)
		rails = append(rails, styleWidth(t, r.all("i", "")[0]))
	}
	assert.Equal(t, []string{"boot", "app", "cfg", "spare"}, labels)
	assert.Equal(t, []string{"10 KB", "1000 KB", "100 KB", "0 KB"}, sizes)
	assert.Equal(t, []string{"0x0", "TBD", "TBD", "TBD"}, offsets)
	assert.InDeltaSlice(t, []float64{10, 100, 55, 10}, rails, 0.05)
	assert.Equal(t, []string{"proposed"}, texts(root.all("div", "pmapv-group")), "one divider per group")
	assert.True(t, rows[2].hasClass("proposed"))
	assert.False(t, rows[1].hasClass("proposed"))
	assert.Equal(t, []string{"SIGNED"}, texts(rows[1].all("span", "pm-flag")))
	assert.Equal(t, []string{"1000 KB · 90.1%"}, texts(rows[1].all("span", "pm-tip-k")))
}

// Failure prevented: a file-impact tree that files a change under the wrong
// directory or shows a deletion styled as an edit.
func TestRenderFileImpactGroupsAndClasses(t *testing.T) {
	t.Parallel()
	root := renderTree(t, "file-impact-map", `{"files":[
		{"path":"z/b.go","change":"delete","scope":"LG","note":"gone"},
		{"path":"z/a.go","change":"NEW"},
		{"path":"README.md","change":"rename"},
		{"path":"a/deep/c.go","change":"read"}]}`)

	var groups []string
	for _, g := range root.all("li", "grp") {
		line := strings.TrimSpace(strings.Split(g.text, g.all("ul", "")[0].text)[0]) + ":"
		for _, f := range g.all("li", "") {
			line += " [" + f.all("span", "chg")[0].attr["class"] + "] " + f.text
		}
		groups = append(groups, line)
	}
	assert.Equal(t, []string{
		"(root): [chg edit] rename README.md",
		"a/deep: [chg read] read c.go",
		"z: [chg new] NEW a.go [chg del] delete b.go LG gone",
	}, groups)
}

// Failure prevented: risks listed out of severity order, a stat card colored as
// good news when it is not, or a rollout cell shown under the wrong env/stage.
func TestRenderTablesAndCards(t *testing.T) {
	t.Parallel()
	risks := renderTree(t, "risk-matrix", `{"risks":[{"title":"l","severity":"low"},{"title":"u","severity":"odd"},{"title":"h1","severity":"High"},{"title":"b","severity":"blocker"},{"title":"h2","severity":"high"}]}`)
	var rows []string
	for _, r := range risks.all("tr", "")[1:] {
		td := r.all("td", "")
		rows = append(rows, td[0].text+"="+td[1].text)
	}
	assert.Equal(t, []string{"b=■ blocker", "h1=▲ High", "h2=▲ high", "l=· low", "u=odd"}, rows)

	cards := renderTree(t, "stat-cards", `{"cards":[{"label":"p99","value":"12ms","delta":"3ms","trend":"down","intent":"good"},{"label":"errors","value":"4","intent":"great"}]}`)
	stats := cards.all("div", "stat")
	require.Len(t, stats, 2)
	assert.Equal(t, "stat good", stats[0].attr["class"])
	assert.Equal(t, []string{"▼ 3ms"}, texts(stats[0].all("div", "sd")))
	assert.Equal(t, "stat neutral", stats[1].attr["class"], "an unknown intent is not styled as a verdict")
	assert.Empty(t, stats[1].all("div", "sd"))
	assert.Equal(t, "4", stats[1].all("div", "sv")[0].text)

	flags := renderTree(t, "flag-rollout-matrix", `{"envs":["test","prod"],"stages":["dev","all"],"cells":{"test":{"all":"on"},"prod":{"dev":"10%"}}}`)
	var grid [][]string
	for _, r := range flags.all("tr", "") {
		grid = append(grid, texts(r.all("", "")))
	}
	assert.Equal(t, [][]string{{"env", "dev", "all"}, {"test", "", "on"}, {"prod", "10%", ""}}, grid)
}

// Failure prevented: a label from untrusted data injecting markup into the page
// that hosts the fragment.
func TestRenderEscapesHostileText(t *testing.T) {
	t.Parallel()
	const hostile = `"'><script>x&</script>`
	quoted, err := json.Marshal(hostile)
	require.NoError(t, err)
	tests := map[string]string{
		"bar-chart":           `{"title":H,"unit":H,"bars":[{"label":H,"value":1,"color":H}]}`,
		"cost-waterfall":      `{"unit":H,"items":[{"name":H,"value":1}]}`,
		"stat-cards":          `{"cards":[{"label":H,"value":H,"delta":H,"trend":H,"intent":H}]}`,
		"file-impact-map":     `{"files":[{"path":H,"change":H,"scope":H,"note":H}]}`,
		"risk-matrix":         `{"risks":[{"title":H,"severity":H,"category":H,"mitigation":H}]}`,
		"flag-rollout-matrix": `{"envs":[H],"stages":[H],"cells":{H:{H:H}}}`,
		"partition-bar":       `{"title":H,"unit":H,"partitions":[{"label":H,"size":1,"offset":H,"flag":H,"note":H,"color":H}]}`,
		"partition-map":       `{"title":H,"unit":H,"partitions":[{"label":H,"size":1,"offset":H,"flag":H,"note":H,"group":H,"proposed":true}]}`,
		"donut":               `{"title":H,"unit":H,"center":H,"slices":[{"label":H,"value":1,"color":H}]}`,
		"radar":               `{"title":H,"axes":[H,H,H],"series":[{"label":H,"values":[1,1,1],"color":H}]}`,
		"quadrant":            `{"title":H,"x_label":H,"y_label":H,"points":[{"label":H,"x":1,"y":1,"color":H}]}`,
		"treemap":             `{"title":H,"unit":H,"items":[{"label":H,"size":1,"color":H}]}`,
		"sankey":              `{"title":H,"unit":H,"nodes":[{"name":H,"color":H},{"name":"b"}],"links":[{"from":H,"to":"b","value":1,"color":H}]}`,
		"chord":               `{"title":H,"labels":[H,"b"],"matrix":[[0,1],[1,0]],"colors":[H]}`,
		"line-chart":          `{"title":H,"x_label":H,"y_label":H,"threshold":{"at":1,"label":H,"color":H},"series":[{"label":H,"color":H,"points":[{"x":0,"y":0,"note":H},{"x":1,"y":1}]}]}`,
		"waterfall":           `{"title":H,"unit":H,"phases":[{"key":"k","label":H,"color":H}],"milestones":[{"at":1,"label":H,"color":H}],"rows":[{"id":H,"label":H,"dur":2,"note":H}]}`,
	}
	require.Len(t, tests, len(RendererIDs()), "every renderer needs an escaping case")
	for pattern, data := range tests {
		t.Run(pattern, func(t *testing.T) {
			t.Parallel()
			root := renderTree(t, pattern, strings.ReplaceAll(data, "H", string(quoted)))
			assert.Empty(t, root.all("script", ""))
			assert.Contains(t, root.text, `<script`, "the label is shown as text, not dropped")
			for _, e := range root.all("", "") {
				assert.NotContains(t, e.attr["style"], "script", "caller color reached CSS")
			}
		})
	}
}

// Failure prevented: data that cannot be drawn truthfully yields a blank or
// misleading chart instead of an error the caller can fix.
func TestRenderRefusesUndrawableData(t *testing.T) {
	t.Parallel()
	tests := []struct{ pattern, data, want string }{
		{"bar-chart", `{"bars":[]}`, "no bars"},
		{"bar-chart", `{"bars":[{"label":"x","value":-1}]}`, "negative value -1"},
		{"cost-waterfall", `{"items":[]}`, "no items"},
		{"cost-waterfall", `{"items":[{"name":"x","value":-2}]}`, "negative value -2"},
		{"stat-cards", `{}`, "no cards"},
		{"file-impact-map", `{}`, "no files"},
		{"risk-matrix", `{}`, "no risks"},
		{"flag-rollout-matrix", `{"envs":["a"]}`, "need envs and stages"},
		{"partition-bar", `{}`, "no partitions"},
		{"partition-map", `{"partitions":[{"label":"x","size":-4}]}`, "negative size -4"},
		{"donut", `{"slices":[]}`, "no slices"},
		{"donut", `{"slices":[{"label":"x","value":-1},{"label":"y","value":5}]}`, "negative value"},
		{"donut", `{"slices":[{"label":"x","value":0}]}`, "total value is zero"},
		{"radar", `{"axes":["a","b"],"series":[{"values":[1,2]}]}`, "need >= 3 axes"},
		{"radar", `{"axes":["a","b","c"]}`, "no series"},
		{"radar", `{"axes":["a","b","c"],"series":[{},{},{},{}]}`, "max 3 series"},
		{"radar", `{"axes":["a","b","c"],"series":[{"label":"s","values":[1,2]}]}`, "2 values but there are 3 axes"},
		{"radar", `{"axes":["a","b","c"],"series":[{"label":"s","values":[1,-2,3]}]}`, "negative value"},
		{"quadrant", `{}`, "no points"},
		{"quadrant", `{"points":[{"label":"p","x":-1,"y":1}]}`, "negative coordinate"},
		{"treemap", `{}`, "no items"},
		{"treemap", `{"items":[{"label":"x","size":-1}]}`, "negative size"},
		{"treemap", `{"items":[{"label":"x","size":0}]}`, "total size is zero"},
		{"sankey", `{}`, "no nodes"},
		{"sankey", `{"nodes":[{"name":"a"}]}`, "no links"},
		{"sankey", `{"nodes":[{"name":" "}],"links":[{}]}`, "has no name"},
		{"sankey", `{"nodes":[{"name":"a"},{"name":"a"}],"links":[{}]}`, "duplicate node name"},
		{"sankey", `{"nodes":[{"name":"a"}],"links":[{"from":"q","to":"a","value":1}]}`, `unknown node "q"`},
		{"sankey", `{"nodes":[{"name":"a"}],"links":[{"from":"a","to":"r","value":1}]}`, `unknown node "r"`},
		{"sankey", `{"nodes":[{"name":"a"},{"name":"b"}],"links":[{"from":"a","to":"b","value":0}]}`, "must be > 0"},
		{"sankey", `{"nodes":[{"name":"a"}],"links":[{"from":"a","to":"a","value":1}]}`, "self-loop"},
		{"sankey", `{"nodes":[{"name":"a"},{"name":"b"}],"links":[{"from":"a","to":"b","value":1},{"from":"b","to":"a","value":1}]}`, "cycle"},
		{"chord", `{"labels":["a"]}`, "need >= 2 labels"},
		{"chord", `{"labels":["a","b"],"matrix":[[0,1]]}`, "1 rows but there are 2 labels"},
		{"chord", `{"labels":["a","b"],"matrix":[[0,1],[1]]}`, "row 1 has 1 cols"},
		{"chord", `{"labels":["a","b"],"matrix":[[0,-1],[1,0]]}`, "negative value"},
		{"chord", `{"labels":["a","b"],"matrix":[[5,0],[0,5]]}`, "all zero"},
		{"waterfall", `{}`, "no rows"},
		{"waterfall", `{"rows":[{"label":"x","start":-1}]}`, "negative start"},
		{"waterfall", `{"rows":[{"label":"x","dur":-1}]}`, "negative duration"},
		{"waterfall", `{"rows":[` + strings.Repeat(`{},`, 120) + `{}]}`, "121 rows exceeds"},
		{"donut", `{"slices":"nope"}`, "donut data"},
		{"donut", `{"slices":[]}`, "expected shape:"},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+" "+tt.want, func(t *testing.T) {
			t.Parallel()
			out, err := Render(tt.pattern, []byte(tt.data))
			assert.ErrorContains(t, err, tt.want)
			assert.Empty(t, out)
		})
	}
}

package glance

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func overlap(file string, authors ...string) FileOverlap {
	o := FileOverlap{FilePath: file, Authors: map[string][]string{}}
	for _, a := range authors {
		o.Authors[a] = []string{"id"}
	}
	return o
}

// Failure prevented: collisions are split per file, misranked, or name the wrong people.
func TestEnrichGroupsCollisionsIntoRankedActions(t *testing.T) {
	t.Parallel()
	d := &ActivityData{
		Conflicts: []FileOverlap{
			overlap("pair.go", "bob", "amy"),
			overlap("trio.go", "cat", "amy", "bob"),
			overlap("z.go", "dan", "eve"),
			overlap("y.go", "eve", "dan"),
			overlap("x.go", "dan", "eve"),
		},
		Stats: Stats{TotalMurmurs: 9, TotalAuthors: 5, TotalConflicts: 5, WIPCount: 4, FileChangeCount: 5},
	}
	d.Enrich()

	require.Len(t, d.Actions, 3)
	assert.Equal(t, Action{
		Text: "Collision risk: dan and eve are both working on x.go, y.go, z.go — coordinate now",
		Risk: "high", Files: []string{"x.go", "y.go", "z.go"}, People: []string{"dan", "eve"},
	}, d.Actions[0])
	assert.Equal(t, "high", d.Actions[1].Risk, "three people on one file is high risk")
	assert.Equal(t, []string{"amy", "bob", "cat"}, d.Actions[1].People)
	assert.Equal(t, "medium", d.Actions[2].Risk)
	assert.Equal(t, []string{"pair.go"}, d.Actions[2].Files)

	assert.Equal(t, "9 signals from 5 coworkers (4 WIP, 5 file-changes), 5 potential collisions detected.", d.Headline)
	assert.Contains(t, d.Guidance, "5 files have multiple coworkers")
	assert.Contains(t, d.Guidance, "trio.go (3 coworkers)")
	assert.NotContains(t, d.Guidance, "All clear")
}

// Failure prevented: a quiet or collision-free window raises a false alarm, or vice versa.
func TestEnrichHeadlineMatchesTheWindow(t *testing.T) {
	t.Parallel()
	quiet := &ActivityData{}
	quiet.Enrich()
	assert.Equal(t, "No murmurs found in this time window.", quiet.Headline)
	assert.Empty(t, quiet.Guidance)
	assert.Empty(t, quiet.Actions)

	clear := &ActivityData{Stats: Stats{TotalMurmurs: 2, TotalAuthors: 2, WIPCount: 2}}
	clear.Enrich()
	assert.Equal(t, "2 signals from 2 coworkers (2 WIP, 0 file-changes), all clear — no collision risk.", clear.Headline)
	assert.Contains(t, clear.Guidance, "All clear")
	assert.NotContains(t, clear.Guidance, "pre-crime")

	one := &ActivityData{Conflicts: []FileOverlap{overlap("a.go", "amy", "bob")}, Stats: Stats{TotalMurmurs: 2, TotalConflicts: 1}}
	one.Enrich()
	assert.Contains(t, one.Headline, "1 potential collision detected.")
	assert.Contains(t, one.Guidance, "1 file has multiple coworkers")
}

// Failure prevented: old activity is presented as happening now.
func TestEnrichLabelsMurmurAge(t *testing.T) {
	t.Parallel()
	ages := []struct {
		age  time.Duration
		want string
	}{
		{time.Second, "just now"},
		{5*time.Minute + time.Second, "5m ago"},
		{3*time.Hour + time.Minute, "3h ago"},
		{25 * time.Hour, "1d ago"},
		{73 * time.Hour, "3d ago"},
	}
	author := AuthorSummary{}
	for _, a := range ages {
		author.Murmurs = append(author.Murmurs, MurmurRecord{Time: time.Now().Add(-a.age)})
	}
	d := &ActivityData{Authors: []AuthorSummary{author}}
	d.Enrich()
	for i, a := range ages {
		assert.Equal(t, a.want, d.Authors[0].Murmurs[i].TimeAgo)
	}
}

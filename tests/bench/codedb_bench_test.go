//go:build unix

package bench

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// corpusTag is the commit of this repository the CodeDB benchmarks index,
// fixed so results compare across runs: 194 commits and about 1,100 files.
const corpusTag = "v0.5.0"

// corpus is a sandbox whose project is this repository cloned at corpusTag.
var corpus = sync.OnceValues(func() (*sandbox, error) {
	s, err := newSandbox()
	if err != nil {
		return nil, err
	}
	root, err := repoRoot()
	if err != nil {
		return nil, err
	}
	// On a branch, as people work: indexed on a detached HEAD, `type:symbol`
	// queries found nothing (seen at v0.28.0).
	for _, args := range [][]string{
		{"clone", "--quiet", "--no-tags", "--single-branch", "--branch", corpusTag, root, s.dir},
		{"-C", s.dir, "checkout", "--quiet", "-b", "main"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Env = s.env
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("git %s: %v\n%s(the corpus needs tag %s: git fetch --tags)", strings.Join(args, " "), err, out, corpusTag)
		}
	}
	return s, nil
})

// codeDBSize is the size on disk of the one CodeDB index under home.
func codeDBSize(home string) (int64, error) {
	var dirs []string
	_ = filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "metadata.db" {
			dirs = append(dirs, filepath.Dir(path))
		}
		return nil
	})
	if len(dirs) != 1 {
		return 0, fmt.Errorf("want one CodeDB index under %s, found %d: %v", home, len(dirs), dirs)
	}
	var size int64
	err := filepath.WalkDir(dirs[0], func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		size += info.Size()
		return nil
	})
	return size, err
}

// BenchmarkCodeIndex builds the corpus's CodeDB index from scratch, as
// `ox index code --full` does without a daemon, and reports the index's size
// on disk.
func BenchmarkCodeIndex(b *testing.B) {
	c := get(b, corpus)
	b.ResetTimer()
	var peak int64
	for range b.N {
		peak = max(peak, c.run(b, "", "index", "code", "--full").rss)
	}
	b.StopTimer()
	size, err := codeDBSize(c.home)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(size), "index-B")
	b.ReportMetric(float64(peak), "peak-RSS-B")
}

// corpusIndexed builds the corpus index once for the search benchmarks, unless
// BenchmarkCodeIndex already has.
var corpusIndexed = sync.OnceValues(func() (*sandbox, error) {
	c, err := corpus()
	if err != nil {
		return nil, err
	}
	if _, err := codeDBSize(c.home); err == nil {
		return c, nil
	}
	if _, err := c.call("", "index", "code", "--full"); err != nil {
		return nil, err
	}
	return c, nil
})

// BenchmarkCodeSearch runs `ox code search` on the corpus index, one query of
// each kind an AI coworker asks. Each call opens the index, searches, and
// prints its results.
func BenchmarkCodeSearch(b *testing.B) {
	c := get(b, corpusIndexed)
	for _, q := range []struct{ name, query string }{
		{"symbol", "type:symbol runAgentInstances"},
		{"text", "ParseQuery"},
		{"commit", "type:commit fix"},
		{"diff", "type:diff session"},
	} {
		b.Run(q.name, func(b *testing.B) {
			var peak int64
			for range b.N {
				r := c.run(b, "", "code", "search", q.query, "--limit", "10")
				// A search that finds nothing returns early; fail instead.
				var out struct {
					Total int `json:"total"`
				}
				if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out.Total == 0 {
					b.Fatalf("%q found nothing (%v): %s %s", q.query, err, r.stdout, r.stderr)
				}
				peak = max(peak, r.rss)
			}
			b.ReportMetric(float64(peak), "peak-RSS-B")
		})
	}
}

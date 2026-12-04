package symbols

import (
	"fmt"
	"strings"
	"testing"
)

// BenchmarkExtract_LargeFile extracts symbols from one large generated file.
// A large file is the input that shows how Extract's cost grows with a file's
// function count: the gotreesitter v0.59.0 upgrade (#2112) made extraction
// quadratic, taking the 4,000-method case from 192 ms to 3.8 s, while
// BenchmarkParseSymbols_Wide (25 functions per file) did not change.
func BenchmarkExtract_LargeFile(b *testing.B) {
	cases := []struct {
		lang      string
		functions int
		template  string // %[1]d is the function's index
	}{
		{"go", 1000, goMethodTemplate},
		{"go", 4000, goMethodTemplate},
		{"python", 2000, "def handler%[1]d(items):\n    return sum(v * %[1]d for v in items if v %% 2 == 0)\n\n\n"},
		{"typescript", 2000, "export function handler%[1]d(items: number[]): number {\n  return items.filter((v) => v %% 2 === 0).reduce((a, v) => a + v * %[1]d, 0);\n}\n\n"},
	}
	for _, c := range cases {
		var src strings.Builder
		if c.lang == "go" {
			src.WriteString("package main\n\n")
		}
		for i := range c.functions {
			fmt.Fprintf(&src, c.template, i)
		}
		source := src.String()
		// The first call per language loads the grammar and analyzes its tags
		// query; keep that out of the measured loop.
		Extract(fmt.Sprintf(c.template, 0), c.lang)
		b.Run(fmt.Sprintf("%s/functions=%d", c.lang, c.functions), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				// A parse that silently fails is fast; fail instead of
				// reporting it as a speedup.
				if syms, _ := Extract(source, c.lang); len(syms) < c.functions {
					b.Fatalf("extracted %d symbols from %d functions", len(syms), c.functions)
				}
			}
		})
	}
}

const goMethodTemplate = "func (s *Server) Handle%[1]d(ctx context.Context, req *Request%[1]d) (*Response%[1]d, error) {\n\treturn s.impl.Handle%[1]d(ctx, req)\n}\n\n"

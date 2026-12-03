package symbols

import (
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	gotreesitter "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars/c"
	"github.com/odvcencio/gotreesitter/grammars/cpp"
	golang "github.com/odvcencio/gotreesitter/grammars/go"
	"github.com/odvcencio/gotreesitter/grammars/java"
	"github.com/odvcencio/gotreesitter/grammars/javascript"
	"github.com/odvcencio/gotreesitter/grammars/php"
	"github.com/odvcencio/gotreesitter/grammars/python"
	"github.com/odvcencio/gotreesitter/grammars/ruby"
	"github.com/odvcencio/gotreesitter/grammars/rust"
	"github.com/odvcencio/gotreesitter/grammars/tsx"
	"github.com/odvcencio/gotreesitter/grammars/typescript"
)

// langs maps each language Extract parses to its grammar and tags query.
//
// Import gotreesitter's per-language grammar packages here, never its
// catch-all grammars package: that one compiles every bundled grammar into
// ox, GPL-3.0 ones included. Each per-language package imports
// grammars/runtime, whose init functions link every bundled grammar's
// scanner into ox unless the build sets grammar_subset and one
// grammar_subset_<language> tag per language to keep. Release builds set
// those tags, one per entry here (.config/goreleaser.yml).
// TestReleaseBuildLinksNoCopyleftGrammar fails if an entry lacks its tag or
// the release build links copyleft grammar code.
var langs = map[string]struct {
	language  func() *gotreesitter.Language
	tagsQuery string
}{
	"go":         {golang.Language, goTagsQuery},
	"python":     {python.Language, pythonTagsQuery},
	"javascript": {javascript.Language, javascriptTagsQuery},
	"typescript": {typescript.Language, typescriptTagsQuery},
	"tsx":        {tsx.Language, typescriptTagsQuery},
	"rust":       {rust.Language, rustTagsQuery},
	"c":          {c.Language, cTagsQuery},
	"cpp":        {cpp.Language, cppTagsQuery},
	"java":       {java.Language, javaTagsQuery},
	"ruby":       {ruby.Language, rubyTagsQuery},
	"php":        {php.Language, phpTagsQuery},
}

// queries holds one compiled tags query per language, keyed by the language's
// name in langs. Extract shares them because a query's first execution
// analyzes it against the grammar, which takes about 20 ms for C++ and 40 ms
// for Ruby, longer than parsing a small file. A gotreesitter.Query is safe for
// concurrent Execute calls.
var queries sync.Map

// Extract parses source code in the given language and returns symbol
// definitions and references using tree-sitter tags queries.
func Extract(source, language string) ([]Symbol, []Ref) {
	if source == "" {
		return nil, nil
	}

	language = strings.ToLower(language)
	if language == "c++" {
		language = "cpp"
	}
	l, ok := langs[language]
	if !ok {
		return nil, nil
	}
	lang := l.language()

	q, ok := queries.Load(language)
	if !ok {
		compiled, err := gotreesitter.NewQuery(l.tagsQuery, lang)
		if err != nil {
			return nil, nil
		}
		q, _ = queries.LoadOrStore(language, compiled)
	}

	srcBytes := []byte(source)
	tree, err := gotreesitter.NewParser(lang).Parse(srcBytes)
	if err != nil {
		return nil, nil
	}
	defer tree.Release()

	var syms []Symbol
	var refs []Ref
	var refStartBytes []uint32

	for _, m := range q.(*gotreesitter.Query).Execute(tree) {
		// Every pattern captures the name as @name and the definition or
		// reference node under its kind.
		var name, tagged gotreesitter.QueryCapture
		for _, c := range m.Captures {
			if c.Name == "name" {
				name = c
			} else {
				tagged = c
			}
		}
		nameText, nameRange, span := name.Text(srcBytes), name.Range(), tagged.Range()
		if nameText == "" {
			continue // a zero-width name node that error recovery inserted
		}
		if kind, ok := strings.CutPrefix(tagged.Name, "definition."); ok {
			sym := Symbol{
				Name:      nameText,
				Kind:      kind,
				Line:      int(nameRange.StartPoint.Row) + 1,
				Col:       int(nameRange.StartPoint.Column) + 1,
				EndLine:   int(span.EndPoint.Row) + 1,
				EndCol:    int(span.EndPoint.Column) + 1,
				ParentIdx: -1,
				startByte: span.StartByte,
				endByte:   span.EndByte,
			}
			if functionKinds[kind] {
				sym.Params = extractParams(tagged.Node, lang, srcBytes)
				sym.Signature = extractSignature(tagged.Node, lang, srcBytes)
				sym.ReturnType = extractReturnType(tagged.Node, lang, language, srcBytes)
			}
			syms = append(syms, sym)
		} else if kind, ok := strings.CutPrefix(tagged.Name, "reference."); ok {
			refs = append(refs, Ref{
				RefName:          nameText,
				Kind:             kind,
				Line:             int(nameRange.StartPoint.Row) + 1,
				Col:              int(nameRange.StartPoint.Column) + 1,
				ContainingSymIdx: -1,
			})
			refStartBytes = append(refStartBytes, nameRange.StartByte)
		}
	}

	assignParents(syms)
	assignContainingSymbols(syms, refs, refStartBytes)

	return syms, refs
}

// SupportedLanguages returns the list of languages supported by Extract.
func SupportedLanguages() []string {
	return slices.Sorted(maps.Keys(langs))
}

// assignParents sets ParentIdx for nested symbols using a stack-based
// approach. Symbols are sorted by (startByte ASC, endByte DESC) so that
// parents always appear before their children.
func assignParents(syms []Symbol) {
	if len(syms) == 0 {
		return
	}

	// build index mapping to preserve original positions after sort
	indices := make([]int, len(syms))
	for i := range indices {
		indices[i] = i
	}
	sort.Slice(indices, func(a, b int) bool {
		ia, ib := indices[a], indices[b]
		if syms[ia].startByte != syms[ib].startByte {
			return syms[ia].startByte < syms[ib].startByte
		}
		return syms[ia].endByte > syms[ib].endByte
	})

	type stackEntry struct {
		idx     int // original index in syms
		endByte uint32
	}
	var stack []stackEntry

	for _, origIdx := range indices {
		sym := &syms[origIdx]

		// Pop entries that ended before this symbol starts, and entries with
		// exactly its span: a declaration naming several symbols
		// (`const w, h = 1, 2`) gives each name the declaration's span, and
		// those names are siblings.
		for len(stack) > 0 {
			top := stack[len(stack)-1]
			sameSpan := syms[top.idx].startByte == sym.startByte && top.endByte == sym.endByte
			if !sameSpan && top.endByte > sym.startByte {
				break
			}
			stack = stack[:len(stack)-1]
		}

		// only assign parent if the stack top fully contains this symbol
		if len(stack) > 0 && stack[len(stack)-1].endByte >= sym.endByte {
			sym.ParentIdx = stack[len(stack)-1].idx
		}

		stack = append(stack, stackEntry{idx: origIdx, endByte: sym.endByte})
	}
}

// assignContainingSymbols finds the innermost symbol containing each ref
// (smallest byte span that encloses the ref's start byte).
// O(n*m) scan chosen for clarity; sufficient for typical file sizes.
// An interval tree could replace this if profiling shows it's a bottleneck.
func assignContainingSymbols(syms []Symbol, refs []Ref, refStartBytes []uint32) {
	if len(refs) == 0 || len(syms) == 0 {
		return
	}

	for i := range refs {
		rsb := refStartBytes[i]
		bestIdx := -1
		bestSpan := uint32(0)

		for j := range syms {
			if syms[j].startByte <= rsb && rsb < syms[j].endByte {
				span := syms[j].endByte - syms[j].startByte
				if bestIdx == -1 || span < bestSpan {
					bestIdx = j
					bestSpan = span
				}
			}
		}

		refs[i].ContainingSymIdx = bestIdx
	}
}

package symbols

// Edge is a resolved reference from a containing source symbol to a target
// symbol identified by its index in the syms slice. ADR-019 phase 1 resolves
// only within the same file (the syms slice is one blob's worth); cross-file
// resolution comes in later phases with per-language import/scope handling.
type Edge struct {
	SrcIdx     int    // index in syms — the containing symbol (caller)
	DstIdx     int    // index in syms — the resolved target (callee)
	DstName    string // the referenced name, always populated
	Kind       string // "call" | "reference" (from the underlying Ref.Kind)
	Confidence string // "inferred" | "ambiguous" — see ADR-019 confidence model
	Line       int
	Col        int
}

// ambiguousEdgeCap bounds how many candidate edges we emit for a single
// ambiguous reference, so pathological collisions (e.g. a name shared by
// hundreds of definitions) don't blow up the edges table.
const ambiguousEdgeCap = 8

// ResolverVersion is the structural version of Resolve's output. Bump when
// changing the resolver semantics (new edge kinds, scope rules, confidence
// policy). ParseSymbols stamps `blobs.edge_version` at this version after
// inserting edges; BackfillSymbolEdges processes blobs whose stored version
// is below this one. A bump makes that backfill resolve every parsed blob of
// every index again. It only inserts, so each edge would be stored twice, and
// its per-blob counts look up src_blob_id, which symbol_edges has no index for.
const ResolverVersion = 1

// Resolve produces same-file edges from refs to in-scope symbols (ADR-019
// phase 1). Drops refs that aren't inside any containing symbol (file-scope
// refs have no meaningful "caller"); drops refs whose name doesn't match any
// same-file symbol (they remain in symbol_refs for the name-fallback path).
//
// Confidence policy: one same-file match → "inferred" (heuristic but high
// signal in most languages); multiple matches → "ambiguous", emitted as one
// edge per candidate up to ambiguousEdgeCap. Reserve "extracted" for later
// phases that consult the language's actual scope/import rules. language is
// the blob's language, which decides the kinds a call can never invoke
// (typeOnlyKinds).
func Resolve(language string, syms []Symbol, refs []Ref) []Edge {
	if len(syms) == 0 || len(refs) == 0 {
		return nil
	}
	byName := make(map[string][]int, len(syms))
	for i := range syms {
		byName[syms[i].Name] = append(byName[syms[i].Name], i)
	}
	// callsByName is byName without the kinds a call never invokes, built once
	// so that a call does not filter its name's candidates again.
	callsByName := byName
	if typeOnly := typeOnlyKinds[language]; typeOnly != nil {
		callsByName = make(map[string][]int, len(syms))
		for i := range syms {
			if !typeOnly[syms[i].Kind] {
				callsByName[syms[i].Name] = append(callsByName[syms[i].Name], i)
			}
		}
	}

	var edges []Edge
	for i := range refs {
		ref := &refs[i]
		if ref.ContainingSymIdx < 0 {
			continue
		}
		names := byName
		if ref.Kind == "call" {
			names = callsByName
		}
		candidates, ok := names[ref.RefName]
		if !ok {
			continue
		}
		confidence := "inferred"
		if len(candidates) > 1 {
			confidence = "ambiguous"
		}
		n := min(len(candidates), ambiguousEdgeCap)
		for k := range n {
			edges = append(edges, Edge{
				SrcIdx:     ref.ContainingSymIdx,
				DstIdx:     candidates[k],
				DstName:    ref.RefName,
				Kind:       ref.Kind,
				Confidence: confidence,
				Line:       ref.Line,
				Col:        ref.Col,
			})
		}
	}
	return edges
}

// typeOnlyKinds holds, per language, the symbol kinds a call never invokes. A
// TypeScript type alias, interface or enum (tagged "type") can share its name
// with a function (`type Widget` and `function Widget`), and a call by that
// name invokes the function. In other languages a type can be what a call
// invokes: Go converts with `MyInt(x)`, and a Rust tuple struct, tagged
// "type", constructs with `Header(n)`.
var typeOnlyKinds = map[string]map[string]bool{
	"typescript": {"type": true, "interface": true},
	"tsx":        {"type": true, "interface": true},
}

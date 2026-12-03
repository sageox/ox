# Adding a New Language to codedb

How to add support for a new programming language in codedb's indexing and search pipeline.

## Overview

Language support spans three layers, each building on the previous:

```
1. Language Detection  (required)     extension -> language name
2. Comment Extraction  (recommended)  language -> comment syntax family
3. Symbol Extraction   (optional)     language -> AST symbols (gotreesitter, pure Go)
```

Adding a language to layer 1 is always the first step. Layers 2 and 3 are independent of each other.

## Step 1: Language Detection

**File:** `internal/codedb/language/detect.go`

Add a case to the `switch ext` block mapping file extension(s) to a canonical language name.

**Rules:**
- Language name must be lowercase, single word (e.g., `"rust"`, `"python"`, `"csharp"`)
- Multiple extensions can map to the same language (e.g., `"cpp", "cc", "cxx"` all return `"cpp"`)
- Return `""` for unrecognized extensions (the default case handles this)
- Extensions are already lowercased and dot-stripped before the switch

**Example — adding Nim:**
```go
case "nim", "nims":
    return "nim"
```

**Test:** `internal/codedb/language/detect_test.go`

Add entries to the table-driven test:
```go
{"main.nim", "nim"},
{"config.nims", "nim"},
```

Run: `go test ./internal/codedb/language/...`

## Step 2: Comment Extraction

**Package:** `internal/codedb/comments/`

Comment extraction uses a character-level scanner configured by "syntax families" — groups of languages that share the same comment delimiters.

### 2a: Check if an existing family covers the language

Most languages fit an existing family:

| Family | Line prefix | Block open/close | Languages |
|--------|------------|------------------|-----------|
| C-family | `//` | `/* */` | go, c, cpp, java, javascript, typescript, tsx, jsx, rust, swift, kotlin, scala, csharp, dart, php, zig, protobuf, css |
| Hash | `#` | (none) | python, ruby, shell, r, perl, elixir, yaml, toml |
| HTML | (none) | `<!-- -->` | html, xml, markdown |
| SQL | `--` | `/* */` | sql |
| Lua | `--` | `--[[ ]]` | lua |
| Haskell | `--` | `{- -}` | haskell |
| OCaml | (none) | `(* *)` | ocaml |
| Erlang | `%` | (none) | erlang |

If the new language uses the same comment syntax as an existing family, just add it to that family's language list.

**File:** `internal/codedb/comments/families.go`

**Example — Nim uses `#` line comments and `#[ ]#` block comments:**

Nim doesn't exactly match the hash family (different block syntax). Two options:

1. **If block comments aren't important yet**, add `"nim"` to the hash family's language list (line comments will work; block comments won't be extracted).
2. **If block comments matter**, create a new family.

### 2b: Create a new comment family (if needed)

Define a new `Family` in `families.go`:

```go
var nimFamily = Family{
    LinePrefix: "#",
    BlockOpen:  "#[",
    BlockClose: "]#",
}
```

Register it in the `FamilyForLanguage` function:

```go
case "nim":
    return &nimFamily
```

### 2c: String literal handling

The comment scanner must skip string literals to avoid false positives. If the new language has unusual string syntax (e.g., raw strings, heredocs, interpolated strings), the scanner's string-tracking state machine may need updating.

Common string syntaxes already handled:
- Double quotes `"..."` with `\` escape (most languages)
- Single quotes `'...'` (most languages)
- Backtick strings `` `...` `` (Go, JavaScript)
- Triple-quoted strings `"""..."""` / `'''...'''` (Python)
- Template literals `` `...${expr}...` `` (JavaScript/TypeScript)

If the language has a string syntax not in this list, add handling to the scanner in `extract.go`.

### 2d: Test

**File:** `internal/codedb/comments/extract_test.go`

Add table-driven test cases:

```go
{
    name: "nim line comment",
    lang: "nim",
    source: "let x = 1 # set x\nlet y = 2\n",
    want: []Comment{
        {Text: "set x", Kind: "line", Line: 1, Col: 13},
    },
},
{
    name: "nim block comment",
    lang: "nim",
    source: "#[ multi\nline ]#\nlet x = 1\n",
    want: []Comment{
        {Text: "multi\nline", Kind: "block", Line: 1, EndLine: 2, Col: 1},
    },
},
{
    name: "nim string not a comment",
    lang: "nim",
    source: `let s = "# not a comment"` + "\n",
    want:   nil,
},
```

Run: `go test ./internal/codedb/comments/...`

## Step 3: Symbol Extraction

**Package:** `internal/codedb/symbols/`

Symbol extraction parses with gotreesitter (pure Go, no CGO) and finds definitions and references with one tree-sitter tags query per language.

1. **Check the grammar's license** in gotreesitter's `licenses/grammars.json`, in the module cache (`go list -m -f '{{.Dir}}' github.com/odvcencio/gotreesitter`). Every release binary links the grammar, so it must be permissive: caddy, disassembly and jq (GPL-3.0) and nim (MPL-2.0) are out.
2. **Import the per-language package** `github.com/odvcencio/gotreesitter/grammars/<language>` in `extract.go`, and add an entry to `langs` keyed by the name `language.Detect` returns. `SupportedLanguages()` lists the keys of `langs`. Never import the catch-all `github.com/odvcencio/gotreesitter/grammars` package: it compiles every bundled grammar into ox, GPL-3.0 ones included.
3. **Add the tags query** to `tags_queries.go`. Each pattern captures the name as `@name` and the node as `@definition.<kind>` (a symbol) or `@reference.<kind>` (a reference). Start from the query gotreesitter resolves for the language, `grammars.ResolveTagsQuery(*grammars.DetectLanguage("x.<ext>"))`, printed by a throwaway program outside ox's packages, and name every pattern ox adds or changes in the query's comment. Then run it on real code. `Extract` records one symbol or reference per match, so a pattern that names no field matches every child of that type: `(method_invocation (identifier) @name)` also tags the receiver of `orders.get(id)` as a call. Name the field (`name:`) where a node can hold more than one such child. `calls:` and `calledby:` follow only symbols of kind `function`, `method` or `constructor`, so tag callables with one of those kinds and calls as `@reference.call`.
4. **Extract type info** in `languages.go`: add a case to `extractReturnType` if the language declares return types, and add the grammar's parameter-list and body node types to the `findChild` lists in `extractParams` and `extractSignature` if they are not there yet. Without the body type, a signature runs on through the whole body.
5. **Add the build tag** `grammar_subset_<language>` to the `ox_grammar_tags` list in `.config/goreleaser.yml`. Without it the release build fails. The `grammar_subset` tags keep gotreesitter's `grammars/runtime` package from linking every bundled grammar's scanner.
6. **Test:** add the language to `TestExtract_AllLanguages`, and a realistic file to the table in `TestExtract_DefinitionsAndCalls`, both in `extract_test.go`. Then run `go test ./internal/codedb/symbols/... ./internal/codedb/language/...` without `-short`. `TestReleaseBuildLinksNoCopyleftGrammar` builds ox with the release tags and fails if a tag is missing or ox links a copyleft grammar.

Existing indexes need no rebuild: `ParseSymbols` parses every branch-tip blob in a supported language still marked `parsed = 0`, and only `ParseSymbols` marks a blob parsed, so a newly supported language gets symbols on the next index run.

## Checklist

```
[ ] Extension(s) added to language/detect.go
[ ] Test case(s) added to language/detect_test.go
[ ] Comment family assigned or created in comments/families.go
[ ] String literal edge cases considered for scanner
[ ] Comment extraction tests added to comments/extract_test.go
[ ] Symbols (optional): grammar license checked, langs entry, tags query, type info, grammar_subset_<language> tag
[ ] go test ./internal/codedb/... passes
[ ] make lint passes
```

## Files Reference

| File | Purpose |
|------|---------|
| `internal/codedb/language/detect.go` | Extension-to-language mapping |
| `internal/codedb/language/detect_test.go` | Detection tests |
| `internal/codedb/comments/families.go` | Comment syntax families |
| `internal/codedb/comments/extract.go` | Comment scanner |
| `internal/codedb/comments/extract_test.go` | Extraction tests |
| `internal/codedb/symbols/symbols.go` | Symbol and Ref types |
| `internal/codedb/symbols/extract.go` | `langs` table and `Extract` |
| `internal/codedb/symbols/tags_queries.go` | Tags query per language |
| `internal/codedb/symbols/languages.go` | Return type, parameters and signature per language |
| `.config/goreleaser.yml` | `grammar_subset_<language>` tags of the release builds |

package search

import (
	"strings"
	"testing"
)

func mustParse(t *testing.T, input string) *ParsedQuery {
	t.Helper()
	q, err := ParseQuery(input)
	if err != nil {
		t.Fatalf("ParseQuery(%q): %v", input, err)
	}
	return q
}

func mustTranslate(t *testing.T, input string) *TranslatedQuery {
	t.Helper()
	q := mustParse(t, input)
	tq, err := Translate(q)
	if err != nil {
		t.Fatalf("Translate(%q): %v", input, err)
	}
	return tq
}

func hasParam(params []string, val string) bool {
	for _, p := range params {
		if p == val {
			return true
		}
	}
	return false
}

func hasParamContaining(params []string, sub string) bool {
	for _, p := range params {
		if strings.Contains(p, sub) {
			return true
		}
	}
	return false
}

func TestTranslateCodeBasic(t *testing.T) {
	tq := mustTranslate(t, "process_data")
	if tq.SearchType != SearchTypeCode {
		t.Errorf("type = %v", tq.SearchType)
	}
	if !strings.Contains(tq.SQL, "code_search(?1)") {
		t.Errorf("sql missing code_search: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "LIMIT 20") {
		t.Errorf("sql missing LIMIT 20: %s", tq.SQL)
	}
	if tq.Params[0] != "process_data" {
		t.Errorf("params[0] = %q", tq.Params[0])
	}
	if !hasParamContaining(tq.Params, "refs/heads/main") {
		t.Errorf("missing main ref param: %v", tq.Params)
	}
}

func TestTranslateCodeWithFilters(t *testing.T) {
	tq := mustTranslate(t, "lang:rust file:*.rs count:10 foo")
	if !strings.Contains(tq.SQL, "b.language =") {
		t.Errorf("sql missing language filter: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "LIMIT 10") {
		t.Errorf("sql missing LIMIT 10: %s", tq.SQL)
	}
	if tq.Params[0] != "foo" {
		t.Errorf("params[0] = %q", tq.Params[0])
	}
}

func TestTranslateCodeWithInternalFileRestriction(t *testing.T) {
	q := mustParse(t, "count:7 foo")
	q.RestrictFiles([]string{"docs/adr/*.md", "docs/decisions/*.md"})
	tq, err := Translate(q)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tq.SQL, "(lower(fr.path) GLOB lower(?") || !strings.Contains(tq.SQL, " OR lower(fr.path) GLOB lower(?") {
		t.Errorf("sql missing internal file restriction OR: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "LIMIT 7") {
		t.Errorf("sql missing query limit: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "docs/adr/*.md") || !hasParam(tq.Params, "docs/decisions/*.md") {
		t.Errorf("missing file restriction params: %v", tq.Params)
	}
}

func TestTranslateCodeNegFile(t *testing.T) {
	tq := mustTranslate(t, "-file:test foo")
	if !strings.Contains(tq.SQL, "NOT") {
		t.Errorf("sql missing NOT: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "fr.path LIKE") {
		t.Errorf("sql missing LIKE: %s", tq.SQL)
	}
}

func TestTranslateCodeRepoFilter(t *testing.T) {
	tq := mustTranslate(t, "repo:SFrame foo")
	if !strings.Contains(tq.SQL, "repos rp") {
		t.Errorf("sql missing repos join: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "rp.name LIKE") {
		t.Errorf("sql missing rp.name LIKE: %s", tq.SQL)
	}
}

func TestTranslateCodeSelectFile(t *testing.T) {
	tq := mustTranslate(t, "select:file foo")
	if !strings.Contains(tq.SQL, "SELECT DISTINCT fr.path") {
		t.Errorf("sql missing SELECT DISTINCT fr.path: %s", tq.SQL)
	}
	if strings.Contains(tq.SQL, "cs.score") {
		t.Errorf("sql should not contain cs.score: %s", tq.SQL)
	}
}

func TestTranslateCodeCustomRev(t *testing.T) {
	tq := mustTranslate(t, "rev:develop foo")
	if !hasParam(tq.Params, "refs/heads/develop") {
		t.Errorf("missing develop ref: %v", tq.Params)
	}
}

func TestTranslateCodeEmptyPatternError(t *testing.T) {
	q := mustParse(t, "lang:rust")
	_, err := Translate(q)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "requires a search pattern") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestTranslateCodeSubstringMatch(t *testing.T) {
	tq := mustTranslate(t, "file:csv foo")
	if !strings.Contains(tq.SQL, "LIKE") {
		t.Errorf("sql missing LIKE: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "%csv%") {
		t.Errorf("missing csv param: %v", tq.Params)
	}
}

func TestTranslateCodeGlobMatch(t *testing.T) {
	tq := mustTranslate(t, "file:*.rs foo")
	if !strings.Contains(tq.SQL, "lower(fr.path) GLOB") {
		t.Errorf("sql missing lower GLOB: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "*.rs") {
		t.Errorf("missing *.rs param: %v", tq.Params)
	}
}

func TestTranslateDiffBasic(t *testing.T) {
	tq := mustTranslate(t, "type:diff streaming")
	if tq.SearchType != SearchTypeDiff {
		t.Errorf("type = %v", tq.SearchType)
	}
	if !strings.Contains(tq.SQL, "diff_search(?1)") {
		t.Errorf("sql missing diff_search: %s", tq.SQL)
	}
	if tq.Params[0] != "streaming" {
		t.Errorf("params[0] = %q", tq.Params[0])
	}
}

func TestTranslateDiffWithAuthor(t *testing.T) {
	tq := mustTranslate(t, "type:diff author:ylow streaming")
	if !strings.Contains(tq.SQL, "c.author") {
		t.Errorf("sql missing c.author: %s", tq.SQL)
	}
	if !hasParamContaining(tq.Params, "ylow") {
		t.Errorf("missing ylow param: %v", tq.Params)
	}
}

func TestTranslateDiffWithDates(t *testing.T) {
	tq := mustTranslate(t, "type:diff before:2026-01-01 after:2025-06-01 streaming")
	if !strings.Contains(tq.SQL, "c.timestamp <") {
		t.Errorf("sql missing timestamp <: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "c.timestamp >") {
		t.Errorf("sql missing timestamp >: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "strftime") {
		t.Errorf("sql missing strftime: %s", tq.SQL)
	}
}

func TestTranslateDiffEmptyPatternError(t *testing.T) {
	q := mustParse(t, "type:diff")
	_, err := Translate(q)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "requires a search pattern") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestTranslateCommitBasic(t *testing.T) {
	tq := mustTranslate(t, "type:commit refactor")
	if tq.SearchType != SearchTypeCommit {
		t.Errorf("type = %v", tq.SearchType)
	}
	if !strings.Contains(tq.SQL, "commits c") {
		t.Errorf("sql missing commits c: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "c.message LIKE") {
		t.Errorf("sql missing c.message LIKE: %s", tq.SQL)
	}
}

func TestTranslateCommitAuthorOnly(t *testing.T) {
	tq := mustTranslate(t, "type:commit author:ylow")
	if !strings.Contains(tq.SQL, "c.author") {
		t.Errorf("sql missing c.author: %s", tq.SQL)
	}
}

func TestTranslateCommitNoFiltersError(t *testing.T) {
	q := mustParse(t, "type:commit")
	_, err := Translate(q)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "requires a search pattern") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestTranslateSymbolBasic(t *testing.T) {
	tq := mustTranslate(t, "type:symbol process_data")
	if tq.SearchType != SearchTypeSymbol {
		t.Errorf("type = %v", tq.SearchType)
	}
	if !strings.Contains(tq.SQL, "symbols s") {
		t.Errorf("sql missing symbols s: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "s.name LIKE") {
		t.Errorf("sql missing s.name LIKE: %s", tq.SQL)
	}
}

func TestTranslateSymbolWithLang(t *testing.T) {
	tq := mustTranslate(t, "type:symbol lang:rust SFrame")
	if !strings.Contains(tq.SQL, "b.language =") {
		t.Errorf("sql missing b.language: %s", tq.SQL)
	}
}

func TestTranslateSymbolKindFilter(t *testing.T) {
	tq := mustTranslate(t, "type:symbol select:symbol.function lang:rust foo")
	if !strings.Contains(tq.SQL, "s.kind =") {
		t.Errorf("sql missing s.kind: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "function") {
		t.Errorf("missing function param: %v", tq.Params)
	}
}

func TestTranslateSymbolNoFiltersError(t *testing.T) {
	q := mustParse(t, "type:symbol")
	_, err := Translate(q)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "requires a search pattern") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestTranslateCallsBasic(t *testing.T) {
	tq := mustTranslate(t, "calls:groupby")
	if tq.SearchType != SearchTypeSymbol {
		t.Errorf("type = %v", tq.SearchType)
	}
	if !strings.Contains(tq.SQL, "symbol_refs sr") {
		t.Errorf("sql missing symbol_refs: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "sr.ref_name LIKE") {
		t.Errorf("sql missing sr.ref_name LIKE: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "sr.kind = 'call'") {
		t.Errorf("sql missing sr.kind call: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "s.kind IN ('function', 'method', 'constructor')") {
		t.Errorf("sql missing callable kinds: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "%groupby%") {
		t.Errorf("missing groupby param: %v", tq.Params)
	}
}

func TestTranslateCalledByBasic(t *testing.T) {
	tq := mustTranslate(t, "calledby:groupby")
	if tq.SearchType != SearchTypeSymbol {
		t.Errorf("type = %v", tq.SearchType)
	}
	if !strings.Contains(tq.SQL, "FROM symbols s") {
		t.Errorf("sql missing FROM symbols s: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "symbol_refs sr ON sr.symbol_id = s.id") {
		t.Errorf("sql missing join: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "s.name LIKE") {
		t.Errorf("sql missing s.name LIKE: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "%groupby%") {
		t.Errorf("missing groupby param: %v", tq.Params)
	}
}

func TestTranslateCallsOverridesType(t *testing.T) {
	tq := mustTranslate(t, "type:commit calls:foo")
	if tq.SearchType != SearchTypeSymbol {
		t.Errorf("type = %v", tq.SearchType)
	}
	if !strings.Contains(tq.SQL, "symbol_refs sr") {
		t.Errorf("sql missing symbol_refs: %s", tq.SQL)
	}
}

func TestTranslateReturnsBasic(t *testing.T) {
	tq := mustTranslate(t, "returns:BatchIterator")
	if tq.SearchType != SearchTypeSymbol {
		t.Errorf("type = %v", tq.SearchType)
	}
	if !strings.Contains(tq.SQL, "s.return_type LIKE") {
		t.Errorf("sql missing s.return_type LIKE: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "s.kind IN ('function', 'method')") {
		t.Errorf("sql missing kind IN: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "%BatchIterator%") {
		t.Errorf("missing param: %v", tq.Params)
	}
}

func TestTranslateReturnsOverridesType(t *testing.T) {
	tq := mustTranslate(t, "type:commit returns:i32")
	if tq.SearchType != SearchTypeSymbol {
		t.Errorf("type = %v", tq.SearchType)
	}
}

func TestTranslateSymbolCaseSensitive(t *testing.T) {
	tq := mustTranslate(t, "type:symbol case:yes SFrame")
	if !strings.Contains(tq.SQL, "s.name GLOB") {
		t.Errorf("sql missing s.name GLOB: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "*SFrame*") {
		t.Errorf("missing *SFrame* param: %v", tq.Params)
	}
}

func TestTranslateSymbolCaseInsensitive(t *testing.T) {
	tq := mustTranslate(t, "type:symbol case:no SFrame")
	if !strings.Contains(tq.SQL, "s.name LIKE") {
		t.Errorf("sql missing s.name LIKE: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "%SFrame%") {
		t.Errorf("missing %%SFrame%% param: %v", tq.Params)
	}
}

func TestTranslateCodeRegex(t *testing.T) {
	tq := mustTranslate(t, `/err\d+/`)
	if !strings.Contains(tq.SQL, "code_search(?1, 'regex')") {
		t.Errorf("sql missing regex vtab: %s", tq.SQL)
	}
	if tq.Params[0] != `err\d+` {
		t.Errorf("params[0] = %q", tq.Params[0])
	}
}

func TestTranslateDiffRegex(t *testing.T) {
	tq := mustTranslate(t, "type:diff /TODO.*/")
	if !strings.Contains(tq.SQL, "diff_search(?1, 'regex')") {
		t.Errorf("sql missing regex vtab: %s", tq.SQL)
	}
}

// ── Complex Regex Translation ──────────────────────────────────────────────────

func TestTranslateRegex_CodeSearch(t *testing.T) {
	cases := []struct {
		name    string
		query   string
		wantSQL string
		wantPat string
	}{
		{"simple_regex", `/err\d+/`, "code_search(?1, 'regex')", `err\d+`},
		{"patterntype_regexp", `patterntype:regexp func\s+Test`, "code_search(?1, 'regex')", `func\s+Test`},
		{"regex_with_lang", `lang:go /^func\s/`, "code_search(?1, 'regex')", `^func\s`},
		{"regex_with_file", `file:*.go /TODO.*/`, "code_search(?1, 'regex')", `TODO.*`},
		{"diff_regex", `type:diff /fix.*auth/`, "diff_search(?1, 'regex')", `fix.*auth`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tq := mustTranslate(t, tc.query)
			if !strings.Contains(tq.SQL, tc.wantSQL) {
				t.Errorf("SQL missing %q:\n%s", tc.wantSQL, tq.SQL)
			}
			if !hasParamContaining(tq.Params, tc.wantPat) {
				t.Errorf("params missing %q: %v", tc.wantPat, tq.Params)
			}
		})
	}
}

func TestTranslateRegex_SymbolSearch(t *testing.T) {
	cases := []struct {
		name  string
		query string
	}{
		{"caret_prefix", "type:symbol /^Get/"},
		{"backslash_w", `type:symbol /\w+Handler/`},
		{"alternation", "type:symbol /Create|Update|Delete/"},
		{"case_insensitive", "type:symbol /(?i)config/"},
		{"quantifier", "type:symbol /Test.{0,5}Handler/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tq := mustTranslate(t, tc.query)
			if !strings.Contains(tq.SQL, "REGEXP") {
				t.Errorf("expected REGEXP in SQL:\n%s", tq.SQL)
			}
			if !strings.Contains(tq.SQL, "s.name") {
				t.Errorf("expected s.name column in SQL:\n%s", tq.SQL)
			}
		})
	}
}

func TestTranslateRegex_CommitSearch(t *testing.T) {
	cases := []struct {
		name  string
		query string
	}{
		{"fix_pattern", "type:commit /fix.*auth/"},
		{"issue_ref", `type:commit /\#\d+/`},
		{"conventional", "type:commit /^(feat|fix|chore):/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tq := mustTranslate(t, tc.query)
			if !strings.Contains(tq.SQL, "REGEXP") {
				t.Errorf("expected REGEXP in SQL:\n%s", tq.SQL)
			}
			if !strings.Contains(tq.SQL, "c.message") {
				t.Errorf("expected c.message column:\n%s", tq.SQL)
			}
		})
	}
}

func TestTranslateRegex_CallersCallees(t *testing.T) {
	// callers with regex via IsRegex flag (set programmatically)
	q := &ParsedQuery{
		IsRegex: true,
		Filters: Filters{Calls: `handle\w+`},
	}
	tq, err := Translate(q)
	if err != nil {
		t.Fatalf("callers regex: %v", err)
	}
	if !strings.Contains(tq.SQL, "REGEXP") {
		t.Errorf("callers: expected REGEXP:\n%s", tq.SQL)
	}

	// callees with regex
	q2 := &ParsedQuery{
		IsRegex: true,
		Filters: Filters{CalledBy: `main\w*`},
	}
	tq2, err := Translate(q2)
	if err != nil {
		t.Fatalf("callees regex: %v", err)
	}
	if !strings.Contains(tq2.SQL, "REGEXP") {
		t.Errorf("callees: expected REGEXP:\n%s", tq2.SQL)
	}
}

func TestTranslateRegex_NonRegexDoesNotUseREGEXP(t *testing.T) {
	// verify that non-regex queries never produce REGEXP
	queries := []string{
		"type:symbol GetUser",
		"type:commit fix auth",
		"calls:handleRequest",
		"calledby:main",
	}
	for _, q := range queries {
		t.Run(q, func(t *testing.T) {
			tq := mustTranslate(t, q)
			if strings.Contains(tq.SQL, "REGEXP") {
				t.Errorf("non-regex query should not contain REGEXP:\n%s", tq.SQL)
			}
		})
	}
}

func TestTranslateSymbolRegex(t *testing.T) {
	q := mustParse(t, "type:symbol /foo.*/")
	tq, err := Translate(q)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(tq.SQL, "REGEXP") {
		t.Errorf("expected REGEXP in symbol regex SQL: %s", tq.SQL)
	}
}

func TestTranslateCodeOR(t *testing.T) {
	tq := mustTranslate(t, "foo OR bar")
	if !strings.Contains(tq.SQL, "code_search(?1)") {
		t.Errorf("sql missing code_search: %s", tq.SQL)
	}
	if tq.Params[0] != "foo OR bar" {
		t.Errorf("params[0] = %q", tq.Params[0])
	}
}

func TestTranslateSymbolOR(t *testing.T) {
	tq := mustTranslate(t, "type:symbol foo OR bar")
	if !strings.Contains(tq.SQL, "(s.name LIKE") {
		t.Errorf("sql missing s.name LIKE: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, " OR ") {
		t.Errorf("sql missing OR: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "%foo%") {
		t.Errorf("missing foo param: %v", tq.Params)
	}
	if !hasParam(tq.Params, "%bar%") {
		t.Errorf("missing bar param: %v", tq.Params)
	}
}

func TestTranslateCommitOR(t *testing.T) {
	tq := mustTranslate(t, "type:commit fix OR refactor")
	if !strings.Contains(tq.SQL, "(c.message LIKE") {
		t.Errorf("sql missing c.message LIKE: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, " OR ") {
		t.Errorf("sql missing OR: %s", tq.SQL)
	}
}

func TestTranslateNegRepo(t *testing.T) {
	tq := mustTranslate(t, "-repo:unwanted foo")
	if !strings.Contains(tq.SQL, "repos rp") {
		t.Errorf("sql missing repos: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "NOT") {
		t.Errorf("sql missing NOT: %s", tq.SQL)
	}
}

func TestTranslateNegLang(t *testing.T) {
	tq := mustTranslate(t, "-lang:python foo")
	if !strings.Contains(tq.SQL, "b.language !=") {
		t.Errorf("sql missing b.language !=: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "python") {
		t.Errorf("missing python param: %v", tq.Params)
	}
}

func TestTranslateBothRepoAndNegRepo(t *testing.T) {
	tq := mustTranslate(t, "repo:myorg -repo:test foo")
	count := strings.Count(tq.SQL, "repos rp")
	if count != 1 {
		t.Errorf("should have exactly 1 repos join, got %d: %s", count, tq.SQL)
	}
}

func TestTranslateCallsWithLang(t *testing.T) {
	tq := mustTranslate(t, "calls:par_iter lang:rust")
	if !strings.Contains(tq.SQL, "b.language =") {
		t.Errorf("sql missing b.language: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "rust") {
		t.Errorf("missing rust param: %v", tq.Params)
	}
}

func TestTranslateCallsWithFile(t *testing.T) {
	tq := mustTranslate(t, "calls:groupby file:*.rs")
	if !strings.Contains(tq.SQL, "lower(fr.path) GLOB") {
		t.Errorf("sql missing lower GLOB: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "*.rs") {
		t.Errorf("missing *.rs param: %v", tq.Params)
	}
}

func TestTranslateCalledByWithCount(t *testing.T) {
	tq := mustTranslate(t, "calledby:groupby count:10")
	if !strings.Contains(tq.SQL, "LIMIT 10") {
		t.Errorf("sql missing LIMIT 10: %s", tq.SQL)
	}
}

func TestTranslateReturnsWithLang(t *testing.T) {
	tq := mustTranslate(t, "returns:String lang:rust")
	if !strings.Contains(tq.SQL, "s.return_type LIKE") {
		t.Errorf("sql missing return_type: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "b.language =") {
		t.Errorf("sql missing language: %s", tq.SQL)
	}
}

func TestTranslateNegAuthorDiff(t *testing.T) {
	tq := mustTranslate(t, "type:diff -author:bot streaming")
	if !strings.Contains(tq.SQL, "NOT") {
		t.Errorf("sql missing NOT: %s", tq.SQL)
	}
	if !hasParamContaining(tq.Params, "bot") {
		t.Errorf("missing bot param: %v", tq.Params)
	}
}

func TestTranslateNegMessageCommit(t *testing.T) {
	tq := mustTranslate(t, "type:commit -message:WIP author:alice")
	if !strings.Contains(tq.SQL, "NOT") {
		t.Errorf("sql missing NOT: %s", tq.SQL)
	}
	if !hasParamContaining(tq.Params, "WIP") {
		t.Errorf("missing WIP param: %v", tq.Params)
	}
}

func TestTranslateCaseSensitiveWithGlobPattern(t *testing.T) {
	tq := mustTranslate(t, "type:symbol case:yes file:*.RS lang:rust foo")
	if !strings.Contains(tq.SQL, "fr.path GLOB") {
		t.Errorf("sql missing fr.path GLOB: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "*.RS") {
		t.Errorf("missing *.RS param: %v", tq.Params)
	}
}

func TestTranslateCaseInsensitiveWithGlobPattern(t *testing.T) {
	tq := mustTranslate(t, "type:symbol case:no file:*.RS lang:rust foo")
	if !strings.Contains(tq.SQL, "lower(fr.path) GLOB lower(") {
		t.Errorf("sql missing lower GLOB lower(): %s", tq.SQL)
	}
	if !hasParam(tq.Params, "*.RS") {
		t.Errorf("missing *.RS param: %v", tq.Params)
	}
}

func TestTranslateRepoAtRevision(t *testing.T) {
	tq := mustTranslate(t, "repo:myrepo@develop foo")
	if !hasParamContaining(tq.Params, "myrepo") {
		t.Errorf("missing myrepo param: %v", tq.Params)
	}
	if !hasParam(tq.Params, "refs/heads/develop") {
		t.Errorf("missing develop ref: %v", tq.Params)
	}
}

func TestTranslateCaseSensitiveBracketEscape(t *testing.T) {
	// Regression: bracket chars in symbol names (e.g. "Array[Int]") must be
	// escaped for GLOB so SQLite treats them as literals, not character classes
	tq := mustTranslate(t, "type:symbol case:yes Array[Int]")
	found := false
	for _, p := range tq.Params {
		if strings.Contains(p, "[[]") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected bracket escape in params, got: %v", tq.Params)
	}
}

func TestTranslatePRBasic(t *testing.T) {
	tq := mustTranslate(t, "type:pr auth migration")
	if tq.SearchType != SearchTypePR {
		t.Errorf("type = %v, want pr", tq.SearchType)
	}
	if !strings.Contains(tq.SQL, "pull_requests p") {
		t.Errorf("sql missing pull_requests: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "LEFT JOIN pr_comments pc") {
		t.Errorf("sql missing pr_comments join: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "p.title LIKE") {
		t.Errorf("sql missing p.title LIKE: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "p.body LIKE") {
		t.Errorf("sql missing p.body LIKE: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "pc.body LIKE") {
		t.Errorf("sql missing pc.body LIKE: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "GROUP BY p.id") {
		t.Errorf("sql missing GROUP BY: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "ORDER BY p.updated_at DESC") {
		t.Errorf("sql missing ORDER BY: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "LIMIT 20") {
		t.Errorf("sql missing LIMIT 20: %s", tq.SQL)
	}
	if !hasParamContaining(tq.Params, "auth migration") {
		t.Errorf("missing search param: %v", tq.Params)
	}
}

func TestTranslatePRWithAuthor(t *testing.T) {
	tq := mustTranslate(t, "type:pr author:alice fix")
	if !strings.Contains(tq.SQL, "p.author = ") {
		t.Errorf("sql missing p.author: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "alice") {
		t.Errorf("missing alice param: %v", tq.Params)
	}
}

func TestTranslatePRWithState(t *testing.T) {
	tq := mustTranslate(t, "type:pr state:open")
	if !strings.Contains(tq.SQL, "p.state = ") {
		t.Errorf("sql missing p.state: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "open") {
		t.Errorf("missing open param: %v", tq.Params)
	}
}

func TestTranslatePREmptyPattern(t *testing.T) {
	// PR search allows empty pattern (listing mode)
	tq := mustTranslate(t, "type:pr state:open")
	if tq.SearchType != SearchTypePR {
		t.Errorf("type = %v, want pr", tq.SearchType)
	}
	// should not have title/body LIKE clauses when no pattern
	if strings.Contains(tq.SQL, "p.title LIKE") {
		t.Errorf("sql should not have title LIKE with empty pattern: %s", tq.SQL)
	}
}

func TestTranslatePRWithCount(t *testing.T) {
	tq := mustTranslate(t, "type:pr count:5 state:open")
	if !strings.Contains(tq.SQL, "LIMIT 5") {
		t.Errorf("sql missing LIMIT 5: %s", tq.SQL)
	}
}

func TestTranslatePRWithDates(t *testing.T) {
	tq := mustTranslate(t, "type:pr before:2026-01-01 after:2025-06-01 fix")
	if !strings.Contains(tq.SQL, "p.updated_at <") {
		t.Errorf("sql missing updated_at <: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "p.updated_at >") {
		t.Errorf("sql missing updated_at >: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "strftime") {
		t.Errorf("sql missing strftime for date conversion: %s", tq.SQL)
	}
}

func TestTranslatePRRegexError(t *testing.T) {
	q := mustParse(t, "type:pr /foo.*/")
	_, err := Translate(q)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "only supported for code and diff") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestTranslatePRSelectColumns(t *testing.T) {
	tq := mustTranslate(t, "type:pr fix")
	if !strings.Contains(tq.SQL, "p.number") {
		t.Errorf("sql missing p.number: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "p.url") {
		t.Errorf("sql missing p.url: %s", tq.SQL)
	}
}

func TestTranslateIssueBasic(t *testing.T) {
	tq := mustTranslate(t, "type:issue memory leak")
	if tq.SearchType != SearchTypeIssue {
		t.Errorf("type = %v, want issue", tq.SearchType)
	}
	if !strings.Contains(tq.SQL, "issues i") {
		t.Errorf("sql missing issues: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "LEFT JOIN issue_comments ic") {
		t.Errorf("sql missing issue_comments join: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "i.title LIKE") {
		t.Errorf("sql missing i.title LIKE: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "i.body LIKE") {
		t.Errorf("sql missing i.body LIKE: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "ic.body LIKE") {
		t.Errorf("sql missing ic.body LIKE: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "GROUP BY i.id") {
		t.Errorf("sql missing GROUP BY: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "ORDER BY i.updated_at DESC") {
		t.Errorf("sql missing ORDER BY: %s", tq.SQL)
	}
}

func TestTranslateIssueWithState(t *testing.T) {
	tq := mustTranslate(t, "type:issue state:closed")
	if !strings.Contains(tq.SQL, "i.state = ") {
		t.Errorf("sql missing i.state: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "closed") {
		t.Errorf("missing closed param: %v", tq.Params)
	}
}

func TestTranslateIssueWithAuthor(t *testing.T) {
	tq := mustTranslate(t, "type:issue author:bob bug")
	if !strings.Contains(tq.SQL, "i.author = ") {
		t.Errorf("sql missing i.author: %s", tq.SQL)
	}
	if !hasParam(tq.Params, "bob") {
		t.Errorf("missing bob param: %v", tq.Params)
	}
}

func TestTranslateIssueEmptyPattern(t *testing.T) {
	// issue search allows empty pattern (listing mode)
	tq := mustTranslate(t, "type:issue state:open")
	if tq.SearchType != SearchTypeIssue {
		t.Errorf("type = %v, want issue", tq.SearchType)
	}
	if strings.Contains(tq.SQL, "i.title LIKE") {
		t.Errorf("sql should not have title LIKE with empty pattern: %s", tq.SQL)
	}
}

func TestTranslatePRORSemantics(t *testing.T) {
	tq := mustTranslate(t, "type:pr auth OR migration")
	if !strings.Contains(tq.SQL, " OR ") {
		t.Errorf("sql missing OR: %s", tq.SQL)
	}
	// should have two separate search params
	if !hasParamContaining(tq.Params, "auth") {
		t.Errorf("missing auth param: %v", tq.Params)
	}
	if !hasParamContaining(tq.Params, "migration") {
		t.Errorf("missing migration param: %v", tq.Params)
	}
}

func TestTranslateIssueORSemantics(t *testing.T) {
	tq := mustTranslate(t, "type:issue bug OR crash")
	if !strings.Contains(tq.SQL, " OR ") {
		t.Errorf("sql missing OR: %s", tq.SQL)
	}
	if !hasParamContaining(tq.Params, "bug") {
		t.Errorf("missing bug param: %v", tq.Params)
	}
	if !hasParamContaining(tq.Params, "crash") {
		t.Errorf("missing crash param: %v", tq.Params)
	}
}

func TestTranslateIssueRegexError(t *testing.T) {
	q := mustParse(t, "type:issue /foo.*/")
	_, err := Translate(q)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "only supported for code and diff") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestTranslateIssueWithDates(t *testing.T) {
	tq := mustTranslate(t, "type:issue before:2026-01-01 after:2025-06-01 bug")
	if !strings.Contains(tq.SQL, "i.updated_at <") {
		t.Errorf("sql missing updated_at <: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "i.updated_at >") {
		t.Errorf("sql missing updated_at >: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "strftime") {
		t.Errorf("sql missing strftime for date conversion: %s", tq.SQL)
	}
}

func TestTranslateCallersDepth(t *testing.T) {
	tq := mustTranslate(t, "calls:handleRequest depth:3")
	if !strings.Contains(tq.SQL, "WITH RECURSIVE") {
		t.Errorf("expected recursive CTE for depth>1: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "call_chain") {
		t.Errorf("expected call_chain CTE: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "cc.depth < 3") {
		t.Errorf("expected the walk bounded at depth 3: %s", tq.SQL)
	}
}

func TestTranslateCalleesDepth(t *testing.T) {
	tq := mustTranslate(t, "calledby:main depth:2")
	if !strings.Contains(tq.SQL, "WITH RECURSIVE") {
		t.Errorf("expected recursive CTE for depth>1: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "cc.depth < 2") {
		t.Errorf("expected the walk bounded at depth 2: %s", tq.SQL)
	}
}

func TestTranslateCallersDefaultDepth(t *testing.T) {
	tq := mustTranslate(t, "calls:foo")
	if strings.Contains(tq.SQL, "WITH RECURSIVE") {
		t.Errorf("should NOT use recursive CTE when no depth specified: %s", tq.SQL)
	}
	if !strings.Contains(tq.SQL, "symbol_refs") {
		t.Errorf("expected symbol_refs in single-hop query: %s", tq.SQL)
	}
}

func TestParseQuery_DepthValidation(t *testing.T) {
	_, err := ParseQuery("calls:foo depth:0")
	if err == nil {
		t.Error("expected error for depth:0")
	}
	_, err = ParseQuery("calls:foo depth:11")
	if err == nil {
		t.Error("expected error for depth:11")
	}
	_, err = ParseQuery("calls:foo depth:abc")
	if err == nil {
		t.Error("expected error for depth:abc")
	}
	q, err := ParseQuery("calls:foo depth:5")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if q.Filters.Depth != 5 {
		t.Errorf("Depth = %d, want 5", q.Filters.Depth)
	}
}

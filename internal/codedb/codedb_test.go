package codedb

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/codedb/index"
)

func TestOpenAndClose(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	tmp := t.TempDir()

	db, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Store should be accessible
	if db.Store() == nil {
		t.Fatal("Store() returned nil")
	}

	// verify directory structure was created
	for _, rel := range []string{"metadata.db", "repos", "bleve/code", "bleve/diff"} {
		p := filepath.Join(tmp, rel)
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected %s to exist: %v", rel, err)
		}
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestOpenInvalidPath(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	if os.Getuid() == 0 {
		t.Skip("skipping permission test when running as root")
	}
	t.Parallel()

	// create a read-only dir so nested creation fails
	tmp := t.TempDir()
	unwritable := filepath.Join(tmp, "ro")
	if err := os.MkdirAll(unwritable, 0o500); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Cleanup(func() { os.Chmod(unwritable, 0o700) })

	_, err := Open(filepath.Join(unwritable, "nested"))
	if err == nil {
		t.Fatal("expected error opening in unwritable directory")
	}
}

func TestRawSQL(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	tmp := t.TempDir()

	db, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// insert test data
	_, err = db.Store().Exec("INSERT INTO repos (name, path) VALUES (?, ?)", "test-repo", "/tmp/test")
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	_, err = db.Store().Exec("INSERT INTO repos (name, path) VALUES (?, ?)", "other-repo", "/tmp/other")
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	cols, rows, err := db.RawSQL("SELECT name, path FROM repos ORDER BY name")
	if err != nil {
		t.Fatalf("RawSQL: %v", err)
	}

	if len(cols) != 2 {
		t.Fatalf("expected 2 columns, got %d", len(cols))
	}
	if cols[0] != "name" || cols[1] != "path" {
		t.Errorf("columns = %v, want [name path]", cols)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}
	if rows[0][0] != "other-repo" {
		t.Errorf("first row name = %q, want 'other-repo'", rows[0][0])
	}
}

func TestRawSQL_NullValues(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	tmp := t.TempDir()

	db, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// commits.author is nullable
	_, err = db.Store().Exec("INSERT INTO repos (name, path) VALUES ('r', '/r')")
	if err != nil {
		t.Fatalf("insert repo: %v", err)
	}
	_, err = db.Store().Exec(
		"INSERT INTO commits (repo_id, hash, author, message, timestamp) VALUES (1, 'abc', NULL, NULL, 0)",
	)
	if err != nil {
		t.Fatalf("insert commit: %v", err)
	}

	cols, rows, err := db.RawSQL("SELECT author, message FROM commits WHERE hash = 'abc'")
	if err != nil {
		t.Fatalf("RawSQL: %v", err)
	}

	if len(cols) != 2 {
		t.Fatalf("expected 2 columns, got %d", len(cols))
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	// NULL values should render as "NULL"
	if rows[0][0] != "NULL" {
		t.Errorf("null author = %q, want 'NULL'", rows[0][0])
	}
	if rows[0][1] != "NULL" {
		t.Errorf("null message = %q, want 'NULL'", rows[0][1])
	}
}

func TestRawSQL_EmptyResult(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	tmp := t.TempDir()

	db, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	cols, rows, err := db.RawSQL("SELECT name FROM repos WHERE 1=0")
	if err != nil {
		t.Fatalf("RawSQL: %v", err)
	}
	if len(cols) != 1 {
		t.Fatalf("expected 1 column, got %d", len(cols))
	}
	if len(rows) != 0 {
		t.Errorf("expected 0 rows, got %d", len(rows))
	}
}

func TestRawSQL_InvalidQuery(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	tmp := t.TempDir()

	db, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	_, _, err = db.RawSQL("SELECT * FROM nonexistent_table")
	if err == nil {
		t.Fatal("expected error for invalid query")
	}
}

func TestSearch_InvalidQuery(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	tmp := t.TempDir()

	db, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// empty query should still be parseable (or return parse error)
	// exercise the search path to verify it doesn't panic
	_, _ = db.Search(context.Background(), "")
}

// TestSearch_CallGraphDepth runs depth:2 call-graph queries, with and without
// `confidence:`, against an indexed chain handle → find → validate → check →
// Écrire. Failures prevented, on the recursive queries:
//   - with `confidence:`, the SQL named a column its table alias lacked, so
//     every such query failed with "no such column: e.confidence";
//   - the depth limit never stopped the walk, so depth:2 returned the third
//     hop and never finished on a recursive function;
//   - the starting name matched only as a plain substring, and repo: and lang:
//     (on the legacy paths file: too) were ignored, so globs and regexes found
//     nothing and those filters excluded nothing;
//   - case-insensitive matching lowered a pattern in Go but the name in SQLite,
//     which folds only ASCII, so Écr*, écr* and écrire all missed Écrire.
func TestSearch_CallGraphDepth(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	repoDir := initTestRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "chain.go"), []byte(`package main

func handle() { find() }

func find() { validate() }

func validate() { check() }

func check() { Écrire() }

func Écrire() {}
`), 0o644))
	runGit(t, repoDir, "add", "chain.go")
	runGit(t, repoDir, "commit", "-m", "add call chain")

	db, err := Open(filepath.Join(t.TempDir(), "codedb"))
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, db.IndexLocalRepo(ctx, repoDir, index.IndexOptions{}))
	_, err = db.ParseSymbols(ctx, nil)
	require.NoError(t, err)

	// Two hops from either end of the chain, never the third. Each recursive
	// path also gets a glob or regex start, and a filter that excludes the file.
	twoHops := []string{"find", "validate"}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"calls:check depth:2", twoHops},
		{"calledby:handle depth:2", twoHops},
		{"calls:check confidence:inferred depth:2", twoHops},
		{"calledby:handle confidence:inferred depth:2", twoHops},
		{"calls:chec* depth:2", twoHops},
		{"calledby:^handle$ patterntype:regexp depth:2", twoHops},
		{"calls:^check$ patterntype:regexp confidence:inferred depth:2", twoHops},
		{"calledby:hand* confidence:inferred depth:2", twoHops},
		{"calls:Écr* depth:2", []string{"check", "validate"}},
		{"calls:écr* depth:2", []string{"check", "validate"}},
		{"calls:écrire depth:2", []string{"check", "validate"}},
		{"calls:check lang:rust depth:2", nil},
		{"calledby:handle file:other.go depth:2", nil},
		{"calls:check -lang:go confidence:inferred depth:2", nil},
		{"calledby:handle repo:no-such-repo confidence:inferred depth:2", nil},
	} {
		results, err := db.Search(ctx, tc.query)
		require.NoError(t, err, tc.query)
		var got []string
		for _, r := range results {
			got = append(got, r.SymbolName)
		}
		assert.ElementsMatch(t, tc.want, got, tc.query)
	}
}

func TestTranslateQuery(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	tmp := t.TempDir()

	db, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// simple keyword query
	result, err := db.TranslateQuery("func main")
	if err != nil {
		t.Fatalf("TranslateQuery: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
}

func TestOpenReopen(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	tmp := t.TempDir()

	// open, write data, close
	db1, err := Open(tmp)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	_, err = db1.Store().Exec("INSERT INTO repos (name, path) VALUES ('persist', '/p')")
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	db1.Close()

	// reopen and verify data persists
	db2, err := Open(tmp)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer db2.Close()

	var name string
	if err := db2.Store().QueryRow("SELECT name FROM repos WHERE name='persist'").Scan(&name); err != nil {
		t.Fatalf("data did not persist: %v", err)
	}
	if name != "persist" {
		t.Errorf("expected 'persist', got %q", name)
	}
}

// TestSearch_JavaRubyPHPSymbols indexes a repository holding Java, Ruby and
// PHP files and runs the symbol searches `ox code search` serves, through the
// name-match, `depth:` and `confidence:` call-graph paths.
// Failure prevented: these files are indexed without symbols, or `calls:` and
// `calledby:` skip them because Java and Ruby record every callable as a
// method or constructor and the call graph matched only functions.
func TestSearch_JavaRubyPHPSymbols(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	repoDir := initTestRepo(t)
	for name, src := range map[string]string{
		"OrderService.java": `class OrderService {
    Order handle(String id) {
        return find(id);
    }

    Order find(String id) {
        validate(id);
        return null;
    }

    void validate(String id) {}
}
`,
		"ledger.rb": `class Ledger
  def total
    lines.sum(&:amount)
  end
end
`,
		"invoice.php": `<?php
class Invoice {
    public function pay(float $amount): bool {
        return $this->charge($amount);
    }
}
`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(repoDir, name), []byte(src), 0o644))
	}
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "add java, ruby and php")

	db, err := Open(filepath.Join(t.TempDir(), "codedb"))
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, db.IndexLocalRepo(ctx, repoDir, index.IndexOptions{}))
	_, err = db.ParseSymbols(ctx, nil)
	require.NoError(t, err)

	for _, tc := range []struct{ query, want string }{
		{"type:symbol OrderService", "OrderService.java class OrderService"},
		{"/^Order/ type:symbol", "OrderService.java class OrderService"},
		{"returns:Order", "OrderService.java method find"},
		{"calls:validate", "OrderService.java method find"},
		{"calledby:find", "OrderService.java call validate"},
		{"calls:validate depth:2", "OrderService.java method handle"},
		{"calledby:handle depth:2", "OrderService.java call validate"},
		{"calls:validate confidence:inferred", "OrderService.java method find"},
		{"calledby:find confidence:inferred", "OrderService.java method validate"},
		{"calls:sum", "ledger.rb method total"},
		{"calls:charge", "invoice.php method pay"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			results, err := db.Search(ctx, tc.query)
			require.NoError(t, err)
			var got []string
			for _, r := range results {
				got = append(got, r.FilePath+" "+r.SymbolKind+" "+r.SymbolName)
			}
			assert.Contains(t, got, tc.want)
		})
	}
}

// TestSearch_TypeScriptSymbols indexes TypeScript and TSX files whose
// functions are arrow functions and class fields, with a type alias and an
// abstract class, and runs the symbol searches over them.
// Failures prevented: a React component or handler written as
// `const List = () => …` or a class field `flush = () => …` is not a symbol,
// so `type:symbol` and `calls:` miss it; a call to a private member
// (`this.#drop()`) is not recorded; a type alias or an abstract class is not a
// symbol, or a type alias sharing a function's name makes calls to the
// function ambiguous; and `returns:Props` lists a type guard (`v is Props`) or
// an assertion (`asserts v is Props`), which return a boolean and nothing.
func TestSearch_TypeScriptSymbols(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	repoDir := initTestRepo(t)
	for name, src := range map[string]string{
		"List.tsx": `export const List = ({ items }: { items: string[] }) => (
  <ul>{items.map((item) => <li key={item}>{item}</li>)}</ul>
);

export const Item = ({ label }: { label: string }) => {
  const onClick = () => track(label);
  return <li onClick={onClick}>{label}</li>;
};
`,
		"props.ts": `export interface Props {
  title: string;
}

export const loadProps = async (id: string): Promise<Props> => request(id);

export const isProps = (v: unknown): v is Props => typeof v === "object";

export function assertProps(v: unknown): asserts v is Props {
  if (!isProps(v)) throw new Error("not props");
}

export type Status = "open" | "closed";

export abstract class Tracker {
  queue: string[] = [];
  flush = () => send(this.queue);
  #drop = () => clear();
  reset() {
    this.#drop();
  }
}

export type Widget = { id: number };

export function Widget(): Widget {
  return { id: 1 };
}

export function draw() {
  return Widget();
}
`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(repoDir, name), []byte(src), 0o644))
	}
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "add typescript")

	db, err := Open(filepath.Join(t.TempDir(), "codedb"))
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, db.IndexLocalRepo(ctx, repoDir, index.IndexOptions{}))
	_, err = db.ParseSymbols(ctx, nil)
	require.NoError(t, err)

	for _, tc := range []struct {
		query   string
		want    string
		notWant []string
	}{
		{query: "type:symbol List", want: "List.tsx function List"},
		{query: "calls:track", want: "List.tsx function onClick"},
		{query: "returns:boolean", want: "props.ts function isProps"},
		{query: "returns:void", want: "props.ts function assertProps"},
		{query: "returns:Props", want: "props.ts function loadProps",
			notWant: []string{"props.ts function isProps", "props.ts function assertProps"}},
		{query: "type:symbol Status", want: "props.ts type Status"},
		{query: "type:symbol Tracker", want: "props.ts class Tracker"},
		{query: "calls:send", want: "props.ts method flush"},
		{query: "calls:#drop", want: "props.ts method reset"},
		{query: "calledby:draw confidence:inferred", want: "props.ts function Widget",
			notWant: []string{"props.ts type Widget"}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			results, err := db.Search(ctx, tc.query)
			require.NoError(t, err)
			var got []string
			for _, r := range results {
				got = append(got, r.FilePath+" "+r.SymbolKind+" "+r.SymbolName)
			}
			assert.Contains(t, got, tc.want)
			for _, unwanted := range tc.notWant {
				assert.NotContains(t, got, unwanted)
			}
		})
	}
}

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/codedb"
	"github.com/sageox/ox/internal/codedb/index"
	"github.com/sageox/ox/internal/codedb/search"
	"github.com/sageox/ox/internal/paths"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The verb wrappers MUST round-trip through search.ParseQuery to the exact
// equivalent ParsedQuery the DSL would have produced. If a verb drifts, the
// agent gets a different result depending on which command it picked — that
// breaks the contract the verb wrappers exist to preserve.
//
// Only the callers/callees test runs a verb. The others parse the DSL string a
// verb should build, so they still pass if the verb builds a different one.

// TestVerbCallersCallees_ReturnTheCallGraphTheyName runs `ox code callers find`
// and `ox code callees find` against an index of handle → find → validate.
// Failure prevented: each verb built the other's filter, so callers listed
// what find calls and callees listed who calls find.
func TestVerbCallersCallees_ReturnTheCallGraphTheyName(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "chain.go"), []byte(`package main

func handle() { find() }

func find() { validate() }

func validate() {}
`), 0o644))
	gitOK(t, repo, "init", "-b", "main")
	gitOK(t, repo, "add", "chain.go")
	gitOK(t, repo, "commit", "-m", "add call chain")

	// runCodeSearch reads an uninitialized repo's index from this directory.
	db, err := codedb.Open(paths.CodeDBDataDir(repo))
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, db.IndexLocalRepo(ctx, repo, index.IndexOptions{}))
	_, err = db.ParseSymbols(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	t.Chdir(repo)
	t.Setenv("SAGEOX_AGENT_ID", "") // no agent context
	origIndexing := isCodeDBIndexing
	isCodeDBIndexing = func(bool) bool { return false }
	t.Cleanup(func() { isCodeDBIndexing = origIndexing })

	for verb, want := range map[*cobra.Command]string{
		codeCallersCmd: "handle",
		codeCalleesCmd: "validate",
	} {
		var runErr error
		out := captureRealStdout(t, func() { runErr = verb.RunE(verb, []string{"find"}) })
		require.NoError(t, runErr, verb.Name())
		var resp compactSearchResponse
		require.NoError(t, json.Unmarshal(out, &resp), "%s: %s", verb.Name(), out)
		var got []string
		for _, r := range resp.Results {
			got = append(got, r.Symbol)
		}
		assert.Equal(t, []string{want}, got, "ox code %s find", verb.Name())
	}
}

func TestVerbDefs_BuildsTypeSymbolDSL(t *testing.T) {
	q := `ResolveSession type:symbol`
	parsed, err := search.ParseQuery(q)
	require.NoError(t, err)
	assert.Equal(t, search.SearchTypeSymbol, parsed.Type)
	require.Len(t, parsed.SearchTerms, 1)
	assert.Equal(t, "ResolveSession", parsed.SearchTerms[0])
}

func TestVerbRefs_BuildsTypeCodeDSL(t *testing.T) {
	q := `authenticate type:code`
	parsed, err := search.ParseQuery(q)
	require.NoError(t, err)
	assert.Equal(t, search.SearchTypeCode, parsed.Type)
	require.Len(t, parsed.SearchTerms, 1)
	assert.Equal(t, "authenticate", parsed.SearchTerms[0])
}

func TestVerbRefs_WithLang(t *testing.T) {
	q := `migration type:code lang:go`
	parsed, err := search.ParseQuery(q)
	require.NoError(t, err)
	assert.Equal(t, "go", parsed.Filters.Lang)
	assert.Equal(t, search.SearchTypeCode, parsed.Type)
}

func TestVerbLog_BuildsFileTypeCommitDSL(t *testing.T) {
	q := `file:internal/codedb/ type:commit`
	parsed, err := search.ParseQuery(q)
	require.NoError(t, err)
	assert.Equal(t, "internal/codedb/", parsed.Filters.File)
	assert.Equal(t, search.SearchTypeCommit, parsed.Type)
}

func TestVerbLog_WithAuthorAndDateRange(t *testing.T) {
	q := `file:cmd/ox/code.go type:commit author:rupak after:2026-04-01 before:2026-05-01`
	parsed, err := search.ParseQuery(q)
	require.NoError(t, err)
	assert.Equal(t, "cmd/ox/code.go", parsed.Filters.File)
	assert.Equal(t, search.SearchTypeCommit, parsed.Type)
	assert.Equal(t, "rupak", parsed.Filters.Author)
	assert.Equal(t, "2026-04-01", parsed.Filters.After)
	assert.Equal(t, "2026-05-01", parsed.Filters.Before)
}

// The verb wrappers are registered into codeCmd; verify they show up so the
// `--help` table actually advertises them.
func TestVerbCommands_AreRegistered(t *testing.T) {
	wanted := map[string]bool{
		"callers": false,
		"callees": false,
		"defs":    false,
		"refs":    false,
		"log":     false,
	}
	for _, sub := range codeCmd.Commands() {
		name := sub.Name()
		if _, ok := wanted[name]; ok {
			wanted[name] = true
		}
	}
	for name, present := range wanted {
		assert.True(t, present, "verb subcommand %q must be registered on codeCmd", name)
	}
}

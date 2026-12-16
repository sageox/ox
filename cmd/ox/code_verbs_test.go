package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
// The callers/callees and log tests run a verb. The defs and refs tests parse
// the DSL string a verb should build, so they still pass if the verb builds a
// different one.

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

// TestVerbLog_ListsTheCommitsThatChangedThePath runs `ox code log` against an
// index of six commits, each of which changed one file, after the index's
// maintenance pass has run.
// Failure prevented: commit search ignored file:, so the verb listed the
// repository's newest commits whatever path it was given. And a path whose
// commits are older than the index keeps their file lists came back empty with
// nothing to say why.
func TestVerbLog_ListsTheCommitsThatChangedThePath(t *testing.T) {
	if testing.Short() {
		t.Skip("short: git indexing")
	}
	repo := t.TempDir()
	gitOK(t, repo, "init", "-b", "main")
	daysAgo := func(n int) time.Time { return time.Now().AddDate(0, 0, -n) }
	commit := func(path, message, author string, when time.Time) {
		t.Helper()
		full := filepath.Join(repo, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(message+"\n"), 0o644))
		gitOK(t, repo, "add", path)
		gitOK(t, repo, "commit", "-m", message, "--author", author+" <"+author+"@example.com>", "--date", when.Format(time.RFC3339))
	}
	commit("legacy/parser.go", "add the old parser", "riley", daysAgo(400))
	commit("api/server.go", "add the server", "riley", daysAgo(30))
	commit("docs/guide.md", "write the guide", "riley", daysAgo(20))
	commit("api/client.go", "add the client", "quinn", daysAgo(10))
	commit("old-api/server.go", "keep the old api", "riley", daysAgo(5))
	commit("app/[id]/page.tsx", "add the page", "riley", daysAgo(3))
	between := daysAgo(15).Format("2006-01-02")

	// runCodeSearch reads an uninitialized repo's index from this directory.
	db, err := codedb.Open(paths.CodeDBDataDir(repo))
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, db.IndexLocalRepo(ctx, repo, index.IndexOptions{}))
	// Maintenance drops the file list of the 400-day-old commit, as it does on
	// a coworker's machine.
	require.Positive(t, db.Store().Maintain(ctx).OldDiffsPruned, "precondition: maintenance pruned the old commit's file list")
	require.NoError(t, db.Close())

	t.Chdir(repo)
	t.Setenv("SAGEOX_AGENT_ID", "") // no agent context
	origIndexing := isCodeDBIndexing
	isCodeDBIndexing = func(bool) bool { return false }
	t.Cleanup(func() { isCodeDBIndexing = origIndexing })

	tests := []struct {
		name  string
		path  string
		flags map[string]string
		want  []string // commit messages, newest first
	}{
		// old-api/server.go contains "api/" and is newer than both
		{"a directory, not one whose name ends the same", "api/", nil, []string{"add the client", "add the server"}},
		{"a directory written with ./", "./api/", nil, []string{"add the client", "add the server"}},
		{"the repository root", ".", nil, []string{"add the page", "keep the old api", "add the client", "write the guide", "add the server"}},
		{"one file", "docs/guide.md", nil, []string{"write the guide"}},
		{"a path with a bracket", "app/[id]/", nil, []string{"add the page"}},
		{"a glob with a character class", "api/[cs]*.go", nil, []string{"add the client", "add the server"}},
		// a trailing * added to the glob would match app/[id]/page.tsx
		{"a glob that ends the file name", "*.ts", nil, nil},
		{"a path no commit changed", "vendor/", nil, nil},
		{"a path last changed before the index keeps file lists", "legacy/", nil, nil},
		{"with --author", "api/", map[string]string{"author": "riley"}, []string{"add the server"}},
		{"with --after", "api/", map[string]string{"after": between}, []string{"add the client"}},
		{"with --before", "api/", map[string]string{"before": between}, []string{"add the server"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for name, value := range tt.flags {
				require.NoError(t, codeLogCmd.Flags().Set(name, value))
				t.Cleanup(func() { _ = codeLogCmd.Flags().Set(name, "") })
			}
			var runErr error
			out := captureRealStdout(t, func() { runErr = codeLogCmd.RunE(codeLogCmd, []string{tt.path}) })
			require.NoError(t, runErr)
			var resp compactSearchResponse
			require.NoError(t, json.Unmarshal(out, &resp), "%s", out)
			var got []string
			for _, r := range resp.Results {
				got = append(got, r.CommitMessage)
			}
			assert.Equal(t, tt.want, got)
			assert.Contains(t, resp.Guidance, "git log -- <path>", "the answer must say where older commits are")
		})
	}

	t.Run("--full-json says where older commits are too", func(t *testing.T) {
		require.NoError(t, codeLogCmd.Flags().Set("full-json", "true"))
		t.Cleanup(func() { _ = codeLogCmd.Flags().Set("full-json", "false") })
		var runErr error
		out := captureRealStdout(t, func() { runErr = codeLogCmd.RunE(codeLogCmd, []string{"api/"}) })
		require.NoError(t, runErr)
		var resp combinedQueryResponse
		require.NoError(t, json.Unmarshal(out, &resp), "%s", out)
		assert.Len(t, resp.CodeResults, 2)
		assert.Contains(t, resp.Guidance, "git log -- <path>")
	})
}

// TestCommitFileHistoryNote_PointsToGitLogOnlyForAPathToList covers which
// queries get the note about commits the index no longer lists by file.
// Failure prevented: a search that only excludes a path is told to run
// git log -- <path>, which lists the commits it asked to leave out.
func TestCommitFileHistoryNote_PointsToGitLogOnlyForAPathToList(t *testing.T) {
	for _, tt := range []struct {
		query                string
		wantNote, wantGitLog bool
	}{
		{"file:api/* type:commit", true, true},
		{"file:api/ -file:api/gen/ type:commit", true, true},
		{"-file:vendor/ type:commit author:riley", true, false},
		{"type:commit author:riley", false, false},
		{"file:api/ retry", false, false},
	} {
		note := commitFileHistoryNote(tt.query)
		assert.Equal(t, tt.wantNote, strings.Contains(note, "can be missing"), "%s: %q", tt.query, note)
		assert.Equal(t, tt.wantGitLog, strings.Contains(note, "git log -- <path>"), "%s: %q", tt.query, note)
	}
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

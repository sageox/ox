package search

import (
	"context"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/codedb/store"
)

const (
	bleveGoSrc  = "package main\n\n// needle explains the cache\nfunc needle() {}\n"
	bleveRsSrc  = "// header\n\nfn other() {}\nfn needle() {}\n"
	bleveOldSrc = "package main\n"
)

// seedBleveStore builds a real index over a bare repository in a temp dir: two
// files at refs/heads/main, one on a feature branch, plus their diffs and one
// comment.
func seedBleveStore(t *testing.T) *store.Store {
	t.Helper()
	repoDir := t.TempDir()
	repo, err := git.PlainInit(repoDir, true)
	require.NoError(t, err)
	writeBlob := func(content string) string {
		obj := repo.Storer.NewEncodedObject()
		obj.SetType(plumbing.BlobObject)
		w, err := obj.Writer()
		require.NoError(t, err)
		_, err = io.WriteString(w, content)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		hash, err := repo.Storer.SetEncodedObject(obj)
		require.NoError(t, err)
		return hash.String()
	}
	featSrc := "needle on a branch\n"
	goHash, rsHash, oldHash, featHash := writeBlob(bleveGoSrc), writeBlob(bleveRsSrc), writeBlob(bleveOldSrc), writeBlob(featSrc)

	s := openTestStore(t)
	exec := func(query string, args ...any) {
		_, err := s.Exec(query, args...)
		require.NoError(t, err, query)
	}
	exec(`INSERT INTO repos (id, name, path) VALUES (1, 'github.com/test/alpha', ?)`, repoDir)
	exec(`INSERT INTO commits (id, repo_id, hash, author, message, timestamp) VALUES (1, 1, 'aaaaaaaaaaaaaaaa', 'alice', 'add needle', 1700000000)`)
	exec(`INSERT INTO commits (id, repo_id, hash, author, message, timestamp) VALUES (2, 1, 'bbbbbbbbbbbbbbbb', 'bob', 'branch work', 1710000000)`)
	exec(`INSERT INTO refs (repo_id, name, commit_id) VALUES (1, 'refs/heads/main', 1)`)
	exec(`INSERT INTO refs (repo_id, name, commit_id) VALUES (1, 'refs/heads/feature', 2)`)
	for id, b := range []struct{ hash, lang string }{{goHash, "go"}, {rsHash, "rust"}, {oldHash, "go"}, {featHash, "text"}} {
		exec(`INSERT INTO blobs (id, content_hash, language, parsed) VALUES (?, ?, ?, 1)`, id+1, b.hash, b.lang)
	}
	exec(`INSERT INTO file_revs (commit_id, path, blob_id) VALUES (1, 'cmd/main.go', 1)`)
	exec(`INSERT INTO file_revs (commit_id, path, blob_id) VALUES (1, 'src/lib.rs', 2)`)
	exec(`INSERT INTO file_revs (commit_id, path, blob_id) VALUES (2, 'notes.txt', 4)`)
	exec(`INSERT INTO diffs (id, commit_id, path, old_blob_id, new_blob_id) VALUES (1, 1, 'cmd/main.go', 3, 1)`)
	exec(`INSERT INTO diffs (id, commit_id, path, new_blob_id) VALUES (2, 2, 'notes.txt', 4)`)
	exec(`INSERT INTO comments (id, blob_id, text, kind, line, end_line, col, end_col) VALUES (1, 1, 'needle explains the cache', 'line', 3, 3, 1, 28)`)

	index := func(idx interface{ Index(string, any) error }, id, content string) {
		require.NoError(t, idx.Index(id, map[string]any{"content": content}))
	}
	index(s.CodeIndex, "blob_1", bleveGoSrc)
	index(s.CodeIndex, "blob_2", bleveRsSrc)
	index(s.CodeIndex, "blob_4", featSrc)
	index(s.DiffIndex, "diff_1", "+// needle explains the cache\n+func needle() {}")
	index(s.DiffIndex, "diff_2", "+needle on a branch")
	index(s.CommentIndex, "comment_1", "needle explains the cache")
	return s
}

func runQuery(t *testing.T, s *store.Store, query string) []Result {
	t.Helper()
	q, err := ParseQuery(query)
	require.NoError(t, err)
	results, err := Execute(context.Background(), s, q)
	require.NoError(t, err)
	return results
}

func filePaths(results []Result) []string {
	var out []string
	for _, r := range results {
		out = append(out, r.FilePath)
	}
	slices.Sort(out)
	return out
}

// Building the index is the slow part, so the read-only cases share one.
//
// Failure prevented: full-text search returns hits without their file, commit or
// comment metadata, or ignores a filter.
func TestExecuteFullTextSearch(t *testing.T) {
	t.Parallel()
	s := seedBleveStore(t)
	t.Run("code hits", func(t *testing.T) { checkCodeSearchEnrichesHitsFromRepository(t, s) })
	t.Run("code filters", func(t *testing.T) { checkCodeSearchFilters(t, s) })
	t.Run("diff", func(t *testing.T) { checkDiffSearch(t, s) })
	t.Run("comment", func(t *testing.T) { checkCommentSearch(t, s) })
	// last: attaching the overlay changes which index code search reads
	t.Run("dirty worktree", func(t *testing.T) { checkCodeSearchIncludesDirtyFiles(t, s) })
}

// Failure prevented: a code search hit that points at the wrong file or line, or
// shows no source, because the index stores no text and it is re-read from git.
func checkCodeSearchEnrichesHitsFromRepository(t *testing.T, s *store.Store) {

	results := runQuery(t, s, "needle")
	require.Equal(t, []string{"cmd/main.go", "notes.txt", "src/lib.rs"}, filePaths(results))
	want := map[string]struct {
		line          int
		lang, snippet string
	}{
		"cmd/main.go": {3, "go", "// needle explains the cache"},
		"src/lib.rs":  {4, "rust", "fn needle() {}"},
		"notes.txt":   {1, "text", "needle on a branch"},
	}
	for _, r := range results {
		w := want[r.FilePath]
		assert.Equal(t, w.line, r.Line, r.FilePath)
		assert.Equal(t, w.lang, r.Language, r.FilePath)
		assert.Contains(t, r.Content, w.snippet, r.FilePath)
		assert.Equal(t, "github.com/test/alpha", r.Repo, r.FilePath)
		assert.Positive(t, r.Score, r.FilePath)
	}
}

// Failure prevented: a search filter that is ignored, so results from other
// files, languages, repos or branches are presented as matching.
func checkCodeSearchFilters(t *testing.T, s *store.Store) {
	tests := []struct {
		query string
		want  []string
	}{
		{"needle lang:rust", []string{"src/lib.rs"}},
		{"needle -lang:rust", []string{"cmd/main.go", "notes.txt"}},
		{"needle file:cmd/", []string{"cmd/main.go"}},
		{"needle -file:cmd/", []string{"notes.txt", "src/lib.rs"}},
		{"needle file:*.rs", []string{"src/lib.rs"}},
		{"needle rev:feature", []string{"notes.txt"}},
		{"needle repo:alpha", []string{"cmd/main.go", "notes.txt", "src/lib.rs"}},
		{"needle repo:beta", nil},
		{"needle -repo:alpha", nil},
		{"absentterm", nil},
		{"absentterm lang:go", nil},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			assert.Equal(t, tt.want, filePaths(runQuery(t, s, tt.query)))
		})
	}
	assert.Len(t, runQuery(t, s, "needle count:2"), 2, "count caps the result list")
}

// Failure prevented: an unsaved worktree edit is missing from search results, or
// shows up without a path and language.
func checkCodeSearchIncludesDirtyFiles(t *testing.T, s *store.Store) {
	require.NoError(t, s.AttachDirtyOverlay())
	require.NoError(t, s.DirtyCodeIndex().Index("dirty_pkg/wip.go", map[string]any{"content": "unsavedterm here"}))

	results := runQuery(t, s, "unsavedterm")
	require.Len(t, results, 1)
	assert.Equal(t, filepath.ToSlash("pkg/wip.go"), results[0].FilePath)
	assert.Equal(t, "go", results[0].Language)
	assert.Contains(t, results[0].Content, "unsavedterm")
}

// Failure prevented: diff search attributes a change to the wrong commit or
// author, ignores author/date/file filters, or shows no changed text.
func checkDiffSearch(t *testing.T, s *store.Store) {

	results := runQuery(t, s, "type:diff explains")
	require.Len(t, results, 1)
	got := results[0]
	assert.Equal(t, "aaaaaaaaaa", got.CommitHash)
	assert.Equal(t, "alice", got.Author)
	assert.Equal(t, "add needle", got.Message)
	assert.Equal(t, "cmd/main.go", got.FilePath)
	assert.Contains(t, got.Content, "needle explains the cache")

	tests := []struct {
		filter string
		want   []string
	}{
		{"", []string{"cmd/main.go", "notes.txt"}},
		{"author:bob", []string{"notes.txt"}},
		{"-author:bob", []string{"cmd/main.go"}},
		{"file:cmd/", []string{"cmd/main.go"}},
		{"-file:cmd/", []string{"notes.txt"}},
		{"after:2024-01-01", []string{"notes.txt"}},
		{"before:2024-01-01", []string{"cmd/main.go"}},
		{"repo:beta", nil},
		{"-repo:alpha", nil},
	}
	for _, tt := range tests {
		t.Run("filter "+tt.filter, func(t *testing.T) {
			assert.Equal(t, tt.want, filePaths(runQuery(t, s, strings.TrimSpace("type:diff needle "+tt.filter))))
		})
	}
}

// Failure prevented: comment search loses the comment's location or kind, or
// returns comments that the filters exclude.
func checkCommentSearch(t *testing.T, s *store.Store) {

	results := runQuery(t, s, "type:comment needle")
	require.Len(t, results, 1)
	got := results[0]
	assert.Equal(t, "cmd/main.go:3", got.FilePath+":"+strconv.Itoa(got.Line))
	assert.Equal(t, "line", got.CommentKind)
	assert.Equal(t, "needle explains the cache", got.CommentText)
	assert.Equal(t, "needle explains the cache", got.Content)
	assert.Equal(t, "go", got.Language)

	for filter, want := range map[string]int{"ckind:line": 1, "ckind:doc": 0, "lang:go": 1, "lang:rust": 0, "-lang:go": 0, "file:src/": 0, "-file:src/": 1, "repo:beta": 0, "-repo:alpha": 0} {
		assert.Len(t, runQuery(t, s, "type:comment needle "+filter), want, filter)
	}
}

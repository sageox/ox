package gitutil

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/sessionid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: two sessions published under one folder name by two clones
// were resolved file by file. The later push replaced the first session's page,
// or left a folder holding files of both.
func TestResolveRebase_KeepsBothSessionsOfOneName(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real rebase")
	}
	t.Parallel()
	const name = "2026-09-01T03-00-testuser-OxAgain"
	const mine, theirs = "ses_019d0000-0000-7000-8000-000000000007", "ses_019d0000-0000-7000-8000-0000000000ff"
	const theirMeta = `{"session_name":"` + name + `","session_id":"` + theirs + `","title":"first"}` + "\n"
	myMeta := func(title string) string {
		return `{"session_name":"` + name + `","session_id":"` + mine + `","title":"` + title + `","added_later":12345678901234567890}` + "\n"
	}
	repo := t.TempDir()
	commit := func(msg string, files map[string]string) {
		for file, content := range files {
			writeGitutilFixture(t, repo, "sessions/"+name+"/"+file, content)
		}
		gitInRepo(t, repo, "add", "-A")
		gitInRepo(t, repo, "commit", "-qm", msg)
	}
	gitInRepo(t, repo, "init", "-q", "-b", "main")
	gitInRepo(t, repo, "commit", "-q", "--allow-empty", "-m", "base")
	gitInRepo(t, repo, "checkout", "-q", "-b", "up")
	commit("theirs", map[string]string{"meta.json": theirMeta, "raw.jsonl": "their transcript\n"})
	gitInRepo(t, repo, "checkout", "-q", "main")
	commit("mine", map[string]string{"meta.json": myMeta("second"), "raw.jsonl": "my transcript\n", "summary.json": "{}\n"})
	commit("my summary", map[string]string{"meta.json": myMeta("second, summarized")})
	_, err := RunGit(context.Background(), repo, "rebase", "up")
	require.Error(t, err)

	require.NoError(t, ResolveRebaseAcceptTheirs(context.Background(), repo, []string{"sessions/"}))

	unique := sessionid.UniqueFolderName(name, mine)
	read := func(dir, file string) string {
		data, err := os.ReadFile(filepath.Join(repo, "sessions", dir, file))
		require.NoError(t, err)
		return string(data)
	}
	assert.Equal(t, theirMeta, read(name, "meta.json"))
	assert.Equal(t, "their transcript\n", read(name, "raw.jsonl"))
	assert.NoFileExists(t, filepath.Join(repo, "sessions", name, "summary.json"), "my file must not join their session")
	assert.Equal(t, "my transcript\n", read(unique, "raw.jsonl"))
	assert.Equal(t, "{}\n", read(unique, "summary.json"))
	meta := read(unique, "meta.json")
	assert.Contains(t, meta, `"session_name": "`+unique+`"`)
	assert.Contains(t, meta, "second, summarized", "a later commit to the moved session follows it")
	assert.Contains(t, meta, "12345678901234567890", "fields this version does not know are kept exactly")
	assert.Empty(t, gitInRepo(t, repo, "status", "--porcelain"))
}

func TestRestoreSessionMeta_LeavesAnotherSessionAlone(t *testing.T) {
	t.Parallel()
	const theirs = `{"session_id":"ses_019d0000-0000-7000-8000-0000000000ff"}`
	full := filepath.Join(t.TempDir(), "meta.json")
	require.NoError(t, os.WriteFile(full, []byte(theirs), 0o644))

	require.NoError(t, restoreSessionMeta(full, []byte(`{"session_id":"ses_019d0000-0000-7000-8000-000000000007","title":"mine"}`)))

	got, err := os.ReadFile(full)
	require.NoError(t, err)
	assert.Equal(t, theirs, string(got))
}

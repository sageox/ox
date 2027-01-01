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
	commit("mine", map[string]string{"meta.json": myMeta("second"), "raw.jsonl": "my transcript\n", "summary.json": "{}\n", "stub.md": "deleted later\n"})
	require.NoError(t, os.Remove(filepath.Join(repo, "sessions", name, "stub.md")))
	commit("my summary", map[string]string{"meta.json": myMeta("second, summarized")})
	commit("my page", map[string]string{"session.md": "my page\n"}) // no conflict: theirs has none
	// an edit git puts back when the rebase ends, just before the last correction
	writeGitutilFixture(t, repo, "sessions/"+name+"/session.md", "my unsaved page\n")
	writeGitutilFixture(t, repo, "sessions/"+name+"/staged.md", "staged\n")
	gitInRepo(t, repo, "add", "sessions/"+name+"/staged.md")
	_, err := RunGit(context.Background(), repo, "rebase", "--autostash", "up")
	require.Error(t, err)
	unique := sessionid.UniqueFolderName(name, mine)
	writeGitutilFixture(t, repo, "sessions/"+unique+"/raw.jsonl", "never committed\n")

	require.NoError(t, ResolveRebaseAcceptTheirs(context.Background(), repo, []string{"sessions/"}))

	read := func(dir, file string) string {
		data, err := os.ReadFile(filepath.Join(repo, "sessions", dir, file))
		require.NoError(t, err)
		return string(data)
	}
	assert.Equal(t, theirMeta, read(name, "meta.json"))
	assert.Equal(t, "their transcript\n", read(name, "raw.jsonl"))
	assert.NoFileExists(t, filepath.Join(repo, "sessions", name, "summary.json"), "my file must not join their session")
	assert.NoFileExists(t, filepath.Join(repo, "sessions", name, "session.md"), "a later commit must not land in their session")
	assert.Equal(t, "my page\n", read(unique, "session.md"))
	for file, want := range map[string]string{"session.md": "my unsaved page\n", "staged.md": "staged\n"} {
		kept, err := filepath.Glob(filepath.Join(repo, SetAsideDir, "*", "sessions", name, file))
		require.NoError(t, err)
		require.Len(t, kept, 1, "the edit is kept")
		got, err := os.ReadFile(kept[0])
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}
	assert.NoFileExists(t, filepath.Join(repo, "sessions", unique, "stub.md"), "a later deletion follows the moved session")
	kept, err := filepath.Glob(filepath.Join(repo, SetAsideDir, "*", "sessions", unique, "raw.jsonl"))
	require.NoError(t, err)
	require.Len(t, kept, 1, "a file git had no copy of is kept")
	got, err := os.ReadFile(kept[0])
	require.NoError(t, err)
	assert.Equal(t, "never committed\n", string(got))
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

// Failure prevented: a draft that was published and then aborted, both while
// offline, came back as a page that stays "in progress" when its name turned
// out to be taken.
func TestResolveRebase_DeletedSessionStaysDeletedWhenItsNameIsTaken(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real rebase")
	}
	t.Parallel()
	const dir = "sessions/2026-09-01T03-00-testuser-OxAgain"
	const theirs = `{"session_id":"ses_019d0000-0000-7000-8000-0000000000ff"}` + "\n"
	repo := t.TempDir()
	add := func(content string) {
		writeGitutilFixture(t, repo, dir+"/meta.json", content)
		gitInRepo(t, repo, "add", "-A")
		gitInRepo(t, repo, "commit", "-qm", "draft")
	}
	gitInRepo(t, repo, "init", "-q", "-b", "main")
	gitInRepo(t, repo, "commit", "-q", "--allow-empty", "-m", "base")
	gitInRepo(t, repo, "checkout", "-q", "-b", "up")
	add(theirs)
	gitInRepo(t, repo, "checkout", "-q", "main")
	add(`{"session_id":"ses_019d0000-0000-7000-8000-000000000007","draft":true}` + "\n")
	gitInRepo(t, repo, "rm", "-rq", dir)
	gitInRepo(t, repo, "commit", "-qm", "abort")
	_, err := RunGit(context.Background(), repo, "rebase", "up")
	require.Error(t, err)

	require.NoError(t, ResolveRebaseAcceptTheirs(context.Background(), repo, []string{"sessions/"}))

	assert.Equal(t, dir+"/meta.json", gitInRepo(t, repo, "ls-files"), "only the other session is left")
	got, err := os.ReadFile(filepath.Join(repo, dir, "meta.json"))
	require.NoError(t, err)
	assert.Equal(t, theirs, string(got))
	assert.Empty(t, gitInRepo(t, repo, "status", "--porcelain"))
}

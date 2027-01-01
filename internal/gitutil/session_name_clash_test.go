package gitutil

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	t.Run("in one go", func(t *testing.T) {
		t.Parallel()
		keepsBothSessionsOfOneName(t, func(t *testing.T, repo string) {
			require.NoError(t, ResolveRebaseAcceptTheirs(context.Background(), repo, []string{"sessions/"}))
		})
	})
	// Failure prevented: a daemon killed right after the last rebase step left a
	// mixed folder, and the next push published it.
	t.Run("killed after the last step", func(t *testing.T) {
		t.Parallel()
		keepsBothSessionsOfOneName(t, func(t *testing.T, repo string) {
			for done := false; !done; {
				var err error
				done, err = resolveOneRebaseStep(context.Background(), repo, []string{"sessions/"}, nil, nil)
				require.NoError(t, err)
			}
			repaired, err := RepairClone(context.Background(), repo, slog.Default())
			require.NoError(t, err)
			assert.Contains(t, repaired, "mixed_sessions")
		})
	})
}

func keepsBothSessionsOfOneName(t *testing.T, resolve func(t *testing.T, repo string)) {
	t.Helper()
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
	commit("theirs", map[string]string{"meta.json": theirMeta, "raw.jsonl": "their transcript\n", "notes.md": "their notes\n", "same.md": "same in both\n"})
	gitInRepo(t, repo, "checkout", "-q", "main")
	commit("mine", map[string]string{"meta.json": myMeta("second"), "raw.jsonl": "my transcript\n", "summary.json": "{}\n", "stub.md": "deleted later\n", "same.md": "same in both\n"})
	require.NoError(t, os.Remove(filepath.Join(repo, "sessions", name, "stub.md")))
	commit("my summary", map[string]string{"meta.json": myMeta("second, summarized")})
	commit("my page", map[string]string{"session.md": "my page\n"}) // no conflict: theirs has none
	// an edit git puts back when the rebase ends, just before the last correction
	writeGitutilFixture(t, repo, "sessions/"+name+"/session.md", "my unsaved page\n")
	writeGitutilFixture(t, repo, "sessions/"+name+"/same.md", "my unsaved edit\n")
	writeGitutilFixture(t, repo, "sessions/"+name+"/staged.md", "staged\n")
	gitInRepo(t, repo, "add", "sessions/"+name+"/staged.md")
	_, err := RunGit(context.Background(), repo, "rebase", "--autostash", "up")
	require.Error(t, err)
	unique := sessionid.UniqueFolderName(name, mine)
	writeGitutilFixture(t, repo, "sessions/"+unique+"/raw.jsonl", "never committed\n")
	writeGitutilFixture(t, repo, "sessions/"+name+"/notes.md", "edited while the rebase was stopped\n")

	resolve(t, repo)

	read := func(dir, file string) string {
		data, err := os.ReadFile(filepath.Join(repo, "sessions", dir, file))
		require.NoError(t, err)
		return string(data)
	}
	assert.Equal(t, theirMeta, read(name, "meta.json"))
	assert.Equal(t, "their transcript\n", read(name, "raw.jsonl"))
	assert.Equal(t, "their notes\n", read(name, "notes.md"))
	assert.Equal(t, "same in both\n", read(name, "same.md"), "setting an edit aside must not read as a deletion")
	assert.False(t, separationUnfinished(repo))
	assert.NoFileExists(t, filepath.Join(repo, "sessions", name, "summary.json"), "my file must not join their session")
	assert.NoFileExists(t, filepath.Join(repo, "sessions", name, "session.md"), "a later commit must not land in their session")
	assert.Equal(t, "my page\n", read(unique, "session.md"))
	for file, want := range map[string]string{"session.md": "my unsaved page\n", "staged.md": "staged\n", "same.md": "my unsaved edit\n", "notes.md": "edited while the rebase was stopped\n"} {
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

// Failure prevented: the repair failed, was only logged, and the push published
// a folder with files of two sessions.
func TestPushWithRetry_WaitsForAnUnfinishedSeparation(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	gitInRepo(t, repo, "init", "-q", "-b", "main")
	gitInRepo(t, repo, "commit", "-q", "--allow-empty", "-m", "base")
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git", unfinishedSeparationFile), 0o755)) // unreadable

	err := PushWithRetry(context.Background(), repo, PushOpts{Logger: slog.Default()})

	require.ErrorIs(t, err, errSeparationUnfinished)
}

// Failure prevented: a record of a rebase that was aborted, or whose commits git
// has since dropped, blocked every later push.
func TestFinishPendingSeparation_DropsARecordThatNoLongerApplies(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	gitInRepo(t, repo, "init", "-q", "-b", "main")
	gitInRepo(t, repo, "commit", "-q", "--allow-empty", "-m", "base")
	head := gitInRepo(t, repo, "rev-parse", "HEAD")
	gitInRepo(t, repo, "checkout", "-q", "-b", "up")
	gitInRepo(t, repo, "commit", "-q", "--allow-empty", "-m", "upstream")
	upstream := gitInRepo(t, repo, "rev-parse", "HEAD")
	gitInRepo(t, repo, "checkout", "-q", "main")
	gone := strings.Repeat("ab", 20)
	for _, record := range []string{head + "\n" + upstream + "\n", gone + "\n" + head + "\n", "\n"} {
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", unfinishedSeparationFile), []byte(record), 0o600))

		changed, err := finishPendingSeparation(context.Background(), repo, filepath.Join(repo, ".git"), slog.Default())

		require.NoError(t, err, "%q", record)
		assert.False(t, changed)
		assert.False(t, separationUnfinished(repo))
		assert.Equal(t, head, gitInRepo(t, repo, "rev-parse", "HEAD"))
	}
}

// Failure prevented: a session removed between a killed rebase and the repair
// that finishes it came back with the next push.
func TestFinishPendingSeparation_KeepsALaterRemoval(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real rebase")
	}
	t.Parallel()
	const name = "2026-09-01T03-00-testuser-OxAgain"
	const mine = "ses_019d0000-0000-7000-8000-000000000007"
	const dir = "sessions/" + name
	repo := t.TempDir()
	commit := func(file, content string) {
		writeGitutilFixture(t, repo, dir+"/"+file, content)
		gitInRepo(t, repo, "add", "-A")
		// a clock that was ahead and has since been corrected
		gitInRepo(t, repo, "commit", "-qm", file, "--date", time.Now().Add(time.Hour).Format(time.RFC3339))
	}
	gitInRepo(t, repo, "init", "-q", "-b", "main")
	gitInRepo(t, repo, "commit", "-q", "--allow-empty", "-m", "base")
	gitInRepo(t, repo, "checkout", "-q", "-b", "up")
	commit("meta.json", `{"session_id":"ses_019d0000-0000-7000-8000-0000000000ff"}`+"\n")
	gitInRepo(t, repo, "checkout", "-q", "main")
	commit("meta.json", `{"session_id":"`+mine+`"}`+"\n")
	commit("session.md", "my page\n")
	_, err := RunGit(context.Background(), repo, "rebase", "up")
	require.Error(t, err)
	for done := false; !done; {
		done, err = resolveOneRebaseStep(context.Background(), repo, []string{"sessions/"}, nil, nil)
		require.NoError(t, err)
	}
	gitInRepo(t, repo, "rm", "-rq", "sessions/"+sessionid.UniqueFolderName(name, mine))
	gitInRepo(t, repo, "commit", "-qm", "remove")

	_, err = RepairClone(context.Background(), repo, slog.Default())

	require.NoError(t, err)
	// the page was not in the moved folder yet, so the removal could not name it
	files := gitInRepo(t, repo, "ls-files")
	assert.Contains(t, files, dir+"/meta.json")
	assert.NotContains(t, files, dir+"/session.md", "the other session's folder is still corrected")
	assert.NotContains(t, files, mine, "the removed session stays removed")
}

// Failure prevented: putting a moved session's files back ran the machine's Git
// LFS filter, which fetches from whatever server a pushed .lfsconfig names.
func TestRunPlumbing_NeverRunsTheLFSFilter(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	gitInRepo(t, repo, "init", "-q")
	writeGitutilFixture(t, repo, ".gitattributes", "*.bin filter=lfs\n")
	writeGitutilFixture(t, repo, "a.bin", "pointer")
	gitInRepo(t, repo, "add", "-A")
	gitInRepo(t, repo, "config", "filter.lfs.smudge", "echo SMUDGED")
	require.NoError(t, os.Remove(filepath.Join(repo, "a.bin")))

	_, err := runPlumbing(context.Background(), repo, []byte("a.bin\x00"), nil, "checkout-index", "-z", "--stdin")

	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(repo, "a.bin"))
	require.NoError(t, err)
	assert.Equal(t, "pointer", string(data))
}

// Failure prevented: correcting a folder after a rebase rewrote sessions that
// never shared a name: one both sides updated, one removed here, one without an
// ID, and one already in the folder named with its ID.
func TestFinishSeparatedSessions_LeavesOtherSessionsAlone(t *testing.T) {
	t.Parallel()
	const mine, theirs = "ses_019d0000-0000-7000-8000-000000000007", "ses_019d0000-0000-7000-8000-0000000000ff"
	const name = "2026-09-01T03-00-testuser-OxAgain"
	repo := t.TempDir()
	commit := func(files map[string]string) string {
		for dir, meta := range files {
			writeGitutilFixture(t, repo, "sessions/"+dir+"/meta.json", meta+"\n")
		}
		gitInRepo(t, repo, "add", "-A")
		gitInRepo(t, repo, "commit", "-qm", "sessions")
		return gitInRepo(t, repo, "rev-parse", "HEAD")
	}
	id := func(id, title string) string { return `{"session_id":"` + id + `","title":"` + title + `"}` }
	unique := sessionid.UniqueFolderName(name, mine)
	gitInRepo(t, repo, "init", "-q", "-b", "main")
	commit(map[string]string{"removed-here": id(theirs, "base")})
	gitInRepo(t, repo, "checkout", "-q", "-b", "up")
	onto := commit(map[string]string{"updated": id(mine, "up"), "removed-here": id(theirs, "up"), "no-id": id(theirs, "up"), unique: id(theirs, "up")})
	gitInRepo(t, repo, "checkout", "-q", "main")
	gitInRepo(t, repo, "rm", "-rq", "sessions/removed-here")
	local := commit(map[string]string{"updated": id(mine, "local"), "no-id": `{"title":"local"}`, unique: id(mine, "local")})

	require.NoError(t, finishSeparatedSessions(context.Background(), repo, local, onto))

	assert.Equal(t, local, gitInRepo(t, repo, "rev-parse", "HEAD"))
	assert.Empty(t, gitInRepo(t, repo, "status", "--porcelain"))
}

// Failure prevented: a move went ahead although nothing could finish it later,
// or a page ox cannot read was replaced with an empty one.
func TestSeparation_StopsWhenItCannotBeDoneSafely(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	gitInRepo(t, repo, "init", "-q")
	require.ErrorContains(t, recordUnfinishedSeparation(repo), "does not say where it started")
	assert.False(t, separationUnfinished(repo))

	writeGitutilFixture(t, repo, "meta.json", "[]\n")
	_, err := renamedSessionMeta(context.Background(), repo, gitInRepo(t, repo, "hash-object", "-w", "meta.json"), "new-name")
	require.ErrorContains(t, err, "read session metadata")

	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git", unfinishedSeparationFile), 0o755)) // unreadable
	_, err = finishPendingSeparation(context.Background(), repo, filepath.Join(repo, ".git"), slog.Default())
	require.Error(t, err)
	assert.True(t, separationUnfinished(repo), "an unread record must keep holding the push")
}

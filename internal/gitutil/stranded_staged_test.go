package gitutil

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	markedMeta      = "sessions/2026-10-22T16-37-testuser-OxMark/meta.json"
	markedMetaBytes = "{\n<<<<<<< Updated upstream\n  \"title\": \"team\"\n=======\n  \"title\": \"LOCAL\"\n>>>>>>> Stashed changes\n}\n"
)

// writeMurmur writes a note of the given age and returns its path in the clone.
func writeMurmur(t *testing.T, repo, id string, age time.Duration) string {
	t.Helper()
	at := time.Now().UTC().Add(-age)
	note := "data/murmurs/" + at.Format("2006-01-02/15") + "/" + id + ".json"
	writeGitutilFixture(t, repo, note, fmt.Sprintf(`{"schema_version":"1","id":%q,"timestamp":%q,"topic":"wip","content":"LOCAL %s"}`, id, at.Format(time.RFC3339), id))
	return note
}

func stageMarkedMeta(t *testing.T, repo string) {
	t.Helper()
	writeGitutilFixture(t, repo, markedMeta, `{"title":"team"}`+"\n")
	gitInRepo(t, repo, "add", markedMeta)
	gitInRepo(t, repo, "commit", "-qm", "session")
	writeGitutilFixture(t, repo, markedMeta, markedMetaBytes)
	gitInRepo(t, repo, "add", markedMeta)
}

// Failure prevented: a note whose commit was interrupted is carried through
// every pull for good, and the next session commit publishes months-old work.
func TestRepairClone_SetsAsideStrandedMurmurs(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	staged := writeMurmur(t, repo, "staged", 48*time.Hour)
	gitInRepo(t, repo, "add", staged)
	edited := writeMurmur(t, repo, "edited", 48*time.Hour)
	gitInRepo(t, repo, "add", edited)
	writeGitutilFixture(t, repo, edited, string(mustRead(t, filepath.Join(repo, edited)))+"\n")
	untracked := writeMurmur(t, repo, "untracked", 48*time.Hour)
	writeGitutilFixture(t, repo, "other.txt", "not a murmur\n")
	gitInRepo(t, repo, "add", "other.txt")
	head := gitInRepo(t, repo, "rev-parse", "HEAD")

	assert.Equal(t, []string{"stranded_murmurs"}, repairForTest(t, repo))

	dirs, err := ListSetAside(repo)
	require.NoError(t, err)
	require.Len(t, dirs, 1)
	for _, note := range []string{staged, edited, untracked} {
		assert.Contains(t, string(mustRead(t, filepath.Join(dirs[0], note))), "LOCAL")
		assert.NoFileExists(t, filepath.Join(repo, note))
	}
	assert.Equal(t, head, gitInRepo(t, repo, "rev-parse", "HEAD"), "a commit here could hold back other pushes")
	assert.Equal(t, "other.txt", gitInRepo(t, repo, "diff", "--cached", "--name-only"), "unrelated staged work stays")
	assert.Empty(t, repairForTest(t, repo), "a second run has nothing to do")
}

// Failure prevented: ox takes away a note its writer is still committing, or a
// file that is not a note.
func TestRepairClone_LeavesOtherMurmurFilesAlone(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(t *testing.T, repo string){
		"just written": func(t *testing.T, repo string) {
			gitInRepo(t, repo, "add", writeMurmur(t, repo, "fresh", 23*time.Hour))
		},
		"deleted before it was committed": func(t *testing.T, repo string) {
			note := writeMurmur(t, repo, "gone", 48*time.Hour)
			gitInRepo(t, repo, "add", note)
			require.NoError(t, os.Remove(filepath.Join(repo, note)))
		},
		"cut short": func(t *testing.T, repo string) {
			writeGitutilFixture(t, repo, "data/murmurs/2026-10-07/05/cut.json", `{"id":"cut","timest`)
		},
		"name is not its id": func(t *testing.T, repo string) {
			note := writeMurmur(t, repo, "one", 48*time.Hour)
			require.NoError(t, os.Rename(filepath.Join(repo, note), filepath.Join(repo, filepath.Dir(note), "two.json")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := newManagedClone(t)
			setup(t, repo)
			head := gitInRepo(t, repo, "rev-parse", "HEAD")
			assert.Empty(t, repairForTest(t, repo))
			assert.Equal(t, head, gitInRepo(t, repo, "rev-parse", "HEAD"))
		})
	}
}

// Failure prevented: a conflict staged with its markers is no longer a conflict
// to git, so no repair found it and ox could not read that session again.
func TestRepairClone_RestoresSessionMetaStagedWithMarkers(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	stageMarkedMeta(t, repo)

	assert.Equal(t, []string{"marked_session_meta"}, repairForTest(t, repo))

	assert.JSONEq(t, `{"title":"team"}`, string(mustRead(t, filepath.Join(repo, markedMeta))))
	assert.Empty(t, gitInRepo(t, repo, "diff", "HEAD", "--name-only"))
	dirs, err := ListSetAside(repo)
	require.NoError(t, err)
	require.Len(t, dirs, 1)
	assert.Equal(t, markedMetaBytes, string(mustRead(t, filepath.Join(dirs[0], markedMeta))))
}

// Failure prevented: ox throws away the work of somebody fixing the file.
func TestRepairClone_LeavesSessionMetaBeingFixedAlone(t *testing.T) {
	t.Parallel()
	repo := newManagedClone(t)
	stageMarkedMeta(t, repo)
	fixing := markedMetaBytes + "\n"
	writeGitutilFixture(t, repo, markedMeta, fixing)

	assert.Empty(t, repairForTest(t, repo))

	assert.Equal(t, fixing, string(mustRead(t, filepath.Join(repo, markedMeta))))
	dirs, err := ListSetAside(repo)
	require.NoError(t, err)
	assert.Empty(t, dirs)
}

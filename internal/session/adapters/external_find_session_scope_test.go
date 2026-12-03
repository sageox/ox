package adapters

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/stretchr/testify/require"
)

func buildDroidAdapterForTest(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "ox-adapter-droid")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", bin, "github.com/sageox/ox/cmd/ox-adapter-droid").CombinedOutput()
	require.NoError(t, err, "build ox-adapter-droid: %s", out)
	return bin
}

// Droid scans every project dir. A bucket it cannot read is skipped only when
// the lookup names a session and that session's file is provably not in it: a
// bucket's name proves nothing, as it may be a symlink alias of the repo. With
// no session id any unreadable bucket keeps the lookup an error, or a recording
// finalizes without a transcript the lookup never read. Checked across the
// process boundary, where an error is only text and absence is an empty result.
func TestExternalDroidFindSessionSkipsAnUnreadableBucketOnlyOnEvidence(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the droid adapter binary")
	}
	if runtime.GOOS == "windows" {
		t.Skip("chmod cannot remove directory access on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root lists a directory whatever its mode")
	}
	ea, err := NewExternalAdapter(buildDroidAdapterForTest(t))
	require.NoError(t, err)
	require.Equal(t, "droid", ea.Name())

	slug := func(path string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return r
			}
			return '-'
		}, path)
	}
	setup := func(t *testing.T) (sessions, repo string) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		got, err := os.UserHomeDir()
		require.NoError(t, err)
		require.Equal(t, home, got, "home not isolated")
		repo = filepath.Join(home, "repo")
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".sageox"), 0o755))
		return filepath.Join(home, ".factory", "sessions"), repo
	}
	unlistable := func(t *testing.T, dir string) {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.Chmod(dir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}
	lookup := func(repo string) SessionLookup {
		return SessionLookup{RepoRoot: repo, AgentID: "OxA1", Since: time.Now().Add(-time.Hour)}
	}

	const id = "22222222-2222-2222-2222-222222222222"
	// searchable but not listable: the bucket cannot be read, yet a direct probe
	// of <bucket>/<id>.jsonl answers not-exist
	searchOnly := func(t *testing.T, dir string) {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.Chmod(dir, 0o311))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}

	t.Run("an unreadable bucket whose session file is absent is verified absence", func(t *testing.T) {
		sessions, repo := setup(t)
		searchOnly(t, filepath.Join(sessions, slug("/elsewhere/other-repo")))
		l := lookup(repo)
		l.AgentSessionID = id
		_, err := ea.FindSessionFile(l)
		require.ErrorIs(t, err, ErrSessionNotFound)
	})

	t.Run("an unreadable bucket with no session id is a failed lookup", func(t *testing.T) {
		sessions, repo := setup(t)
		unlistable(t, filepath.Join(sessions, slug("/elsewhere/other-repo")))
		_, err := ea.FindSessionFile(lookup(repo))
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrSessionNotFound)
	})

	t.Run("a bucket named for an alias of the repo is a failed lookup", func(t *testing.T) {
		sessions, repo := setup(t)
		alias := filepath.Join(t.TempDir(), "shortcut")
		require.NoError(t, os.Symlink(repo, alias))
		unlistable(t, filepath.Join(sessions, slug(alias)))
		_, err := ea.FindSessionFile(lookup(repo))
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrSessionNotFound)
	})

	t.Run("an unreadable bucket whose session file probe is denied is a failed lookup", func(t *testing.T) {
		sessions, repo := setup(t)
		unlistable(t, filepath.Join(sessions, slug("/elsewhere/other-repo")))
		l := lookup(repo)
		l.AgentSessionID = id
		_, err := ea.FindSessionFile(l)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrSessionNotFound)
	})

	// a named session is never replaced by the repo's newest one
	t.Run("a missing session id is absence even with other sessions in the repo bucket", func(t *testing.T) {
		sessions, repo := setup(t)
		other := filepath.Join(sessions, slug(repo), "other.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(other), 0o755))
		require.NoError(t, os.WriteFile(other, []byte(fmt.Sprintf("{\"type\":\"session_start\",\"id\":\"x\",\"cwd\":%q,\"version\":2}\n", repo)), 0o600))
		l := lookup(repo)
		l.AgentSessionID = id
		_, err := ea.FindSessionFile(l)
		require.ErrorIs(t, err, ErrSessionNotFound)
	})

	t.Run("unrelated unreadable project does not hide the repo's session", func(t *testing.T) {
		sessions, repo := setup(t)
		unlistable(t, filepath.Join(sessions, slug("/elsewhere/other-repo")))
		want := filepath.Join(sessions, slug(repo), "a.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(want), 0o755))
		require.NoError(t, os.WriteFile(want, []byte(fmt.Sprintf("{\"type\":\"session_start\",\"id\":\"x\",\"cwd\":%q,\"version\":2}\n", repo)), 0o600))
		got, err := ea.FindSessionFile(lookup(repo))
		require.NoError(t, err)
		require.Equal(t, want, got)
	})
}

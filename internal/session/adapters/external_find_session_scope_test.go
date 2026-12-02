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

// Droid scans every project dir, so one it cannot read for another repo must
// not turn every lookup into an error: that keeps an owed recording pending on
// every sweep. A dir that could be this repo's still must, or a recording
// finalizes without a transcript the lookup never read. Checked across the
// process boundary, where an error is only text and absence is an empty result.
func TestExternalDroidFindSessionIgnoresAnUnreadableUnrelatedProject(t *testing.T) {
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

	t.Run("unrelated unreadable project is verified absence", func(t *testing.T) {
		sessions, repo := setup(t)
		unlistable(t, filepath.Join(sessions, slug("/elsewhere/other-repo")))
		_, err := ea.FindSessionFile(lookup(repo))
		require.ErrorIs(t, err, ErrSessionNotFound)
	})

	t.Run("a project dir named for the repo that cannot be read is a failed lookup", func(t *testing.T) {
		sessions, repo := setup(t)
		unlistable(t, filepath.Join(sessions, slug(repo)))
		_, err := ea.FindSessionFile(lookup(repo))
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrSessionNotFound)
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

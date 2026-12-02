package adapters

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// buildCodexAdapterForTest compiles the real codex adapter, so the answer is
// checked as it crosses the process boundary: there an error is only text,
// and only an empty successful result can say "no session".
func buildCodexAdapterForTest(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "ox-adapter-codex")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", bin, "github.com/sageox/ox/cmd/ox-adapter-codex").CombinedOutput()
	require.NoError(t, err, "build ox-adapter-codex: %s", out)
	return bin
}

// A verified absence reaches ox as ErrSessionNotFound, which lets a stop
// finish a recording with nothing to read; a lookup that failed reaches it as
// any other error, which keeps the recording until a later lookup completes.
// Mixing them up either strands an empty recording or finalizes one without
// the transcript the lookup could not read.
func TestExternalCodexFindSessionTellsAbsenceFromAFailedLookup(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the codex adapter binary")
	}
	if runtime.GOOS == "windows" {
		// os.UserHomeDir reads USERPROFILE there, and the adapter's sanitized
		// environment carries HOME only, so the child cannot see the fixture
		t.Skip("the adapter subprocess cannot resolve an isolated home on Windows")
	}
	ea, err := NewExternalAdapter(buildCodexAdapterForTest(t))
	require.NoError(t, err)
	require.Equal(t, "codex", ea.Name())

	const id = "019d2c0d-ac3c-7b72-bb1d-0f246ad1f0d0"
	repo := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".sageox"), 0o755))
	lookups := map[string]SessionLookup{
		"by id":      {RepoRoot: repo, AgentID: "OxA1", AgentSessionID: id, Since: time.Now().Add(-time.Hour)},
		"by recency": {RepoRoot: repo, AgentID: "OxA1", Since: time.Now().Add(-time.Hour)},
	}
	isolate := func(t *testing.T) string {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("CODEX_HOME", "") // the default root, whatever this shell set
		got, err := os.UserHomeDir()
		require.NoError(t, err)
		require.Equal(t, home, got, "home not isolated")
		return filepath.Join(home, ".codex", "sessions")
	}

	t.Run("verified absence", func(t *testing.T) {
		sessions := isolate(t)
		other := filepath.Join(sessions, "2026", "04", "02", "rollout-other.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(other), 0o755))
		require.NoError(t, os.WriteFile(other, []byte(`{"type":"session_meta","payload":{"id":"other-id","cwd":"/elsewhere"}}`+"\n"), 0o600))
		for name, lookup := range lookups {
			_, err := ea.FindSessionFile(lookup)
			require.ErrorIs(t, err, ErrSessionNotFound, name)
		}
	})

	t.Run("a lookup that failed", func(t *testing.T) {
		sessions := isolate(t)
		// a file where the sessions directory belongs: the search cannot run
		require.NoError(t, os.MkdirAll(filepath.Dir(sessions), 0o755))
		require.NoError(t, os.WriteFile(sessions, nil, 0o600))
		for name, lookup := range lookups {
			_, err := ea.FindSessionFile(lookup)
			require.Error(t, err, name)
			require.False(t, errors.Is(err, ErrSessionNotFound), "%s: a failed lookup read as absence: %v", name, err)
		}
	})

	// Codex writes under $CODEX_HOME when it is set: the adapter, run with
	// the environment ox hands it, finds the session there and reports a
	// session only under the default root absent
	t.Run("found under CODEX_HOME", func(t *testing.T) {
		isolated := isolate(t)
		codexHome := t.TempDir()
		t.Setenv("CODEX_HOME", codexHome)
		want := filepath.Join(codexHome, "sessions", "2026", "04", "02", "rollout-requested.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(want), 0o755))
		require.NoError(t, os.WriteFile(want, []byte(fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"cwd\":%q}}\n", id, repo)), 0o600))
		for name, lookup := range lookups {
			got, err := ea.FindSessionFile(lookup)
			require.NoError(t, err, name)
			require.Equal(t, want, got, name)
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(isolated), 0o755))
		require.NoError(t, os.Rename(filepath.Join(codexHome, "sessions"), isolated))
		for name, lookup := range lookups {
			_, err := ea.FindSessionFile(lookup)
			require.ErrorIs(t, err, ErrSessionNotFound, "%s: only the default root holds it", name)
		}
	})

	t.Run("found", func(t *testing.T) {
		sessions := isolate(t)
		want := filepath.Join(sessions, "2026", "04", "02", "rollout-requested.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(want), 0o755))
		require.NoError(t, os.WriteFile(want, []byte(fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"cwd\":%q}}\n", id, repo)), 0o600))
		for name, lookup := range lookups {
			got, err := ea.FindSessionFile(lookup)
			require.NoError(t, err, name)
			require.Equal(t, want, got, name)
		}
	})
}

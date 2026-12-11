package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const withheldRawContent = `{"metadata":{"schema_version":"1","agent_type":"claude-code","username":"testuser","agent_id":"OxTEST"}}
{"type":"user","content":"hello","seq":1}
{"type":"assistant","content":"world","seq":2}
{"entry_count":2}
`

// withheldSessionLedger is a Ledger whose working tree holds an unrelated
// dirty file and the Ledger files of one session this machine must not
// publish, some of them staged, as in sageox/ox#1864.
func withheldSessionLedger(t *testing.T, name string, withhold func(cacheDir string)) string {
	t.Helper()
	skipIntegration(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	repo := t.TempDir()
	mustRunGit(t, repo, "init", "--initial-branch=main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README"), []byte("ledger\n"), 0o644))
	mustRunGit(t, repo, "add", "README")
	mustRunGit(t, repo, "commit", "-m", "base")

	cacheDir := filepath.Join(repo, ".sageox", "cache", "sessions", name)
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "raw.jsonl"), []byte(withheldRawContent), 0o644))
	withhold(cacheDir)

	sessionDir := filepath.Join(repo, "sessions", name)
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	for file, content := range map[string]string{
		"meta.json":      `{"version":"1.0","title":"retracted"}`,
		"summary.json":   `{"title":"retracted"}`,
		"raw-session.md": "# retracted\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(sessionDir, file), []byte(content), 0o644))
	}
	mustRunGit(t, repo, "add", "sessions/"+name+"/meta.json")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "data"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "data", "notes.md"), []byte("keep\n"), 0o644))
	return repo
}

// TestFixLedgerDirtyWorkdir_LeavesOutWithheldSessions: plain `ox doctor`
// auto-commits the Ledger, and its branch-status check pushes that commit.
// Failure prevented: a session the same run reported as "Publication refused"
// (or held on this machine) was swept into the commit and re-published over
// a teammate's retraction (sageox/ox#1864).
func TestFixLedgerDirtyWorkdir_LeavesOutWithheldSessions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		withhold func(t *testing.T, cacheDir string)
	}{
		{"publication refused", func(t *testing.T, cacheDir string) {
			require.NoError(t, agentwork.MarkPublicationRefusedForTest(cacheDir))
		}},
		{"held on this machine", func(t *testing.T, cacheDir string) {
			require.NoError(t, session.WriteHoldMarker(cacheDir, session.HoldManualPublishing, "test"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "2026-11-10T04-23-642275-coworker-OxoNK4"
			repo := withheldSessionLedger(t, name, func(cacheDir string) { tc.withhold(t, cacheDir) })

			r := fixLedgerDirtyWorkdir(repo, 4)

			committed, err := runIsolatedGit(t, repo, "show", "--name-only", "--format=", "HEAD")
			require.NoError(t, err)
			assert.Contains(t, committed, "data/notes.md", "unrelated Ledger changes are still committed")
			assert.NotContains(t, committed, "sessions/"+name, "a withheld session must never be committed")
			assert.True(t, r.warning, "the left-out session is reported: %+v", r)
			assert.Contains(t, r.message+r.detail, name)

			staged, err := runIsolatedGit(t, repo, "diff", "--cached", "--name-only")
			require.NoError(t, err)
			assert.Equal(t, "sessions/"+name+"/meta.json", strings.TrimSpace(staged),
				"the session's staged files stay staged for its owner to decide")
		})
	}
}

// TestFixSessionUncommitted_LeavesOutWithheldSessions: `ox doctor --fix`
// commits and pushes uncommitted session files. Failure prevented: a session
// refused publication was pushed by this repair instead of the auto-commit
// (sageox/ox#1864).
func TestFixSessionUncommitted_LeavesOutWithheldSessions(t *testing.T) {
	ledger := newWedgedLedger(t, false)
	mustRunGit(t, ledger, "reset", "--hard", "origin/main")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	refused := "2026-11-10T04-23-642275-coworker-OxoNK4"
	cacheDir := filepath.Join(ledger, ".sageox", "cache", "sessions", refused)
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "raw.jsonl"), []byte(withheldRawContent), 0o644))
	require.NoError(t, agentwork.MarkPublicationRefusedForTest(cacheDir))
	writeLedgerFile(t, ledger, "sessions/"+refused+"/meta.json", `{"title":"retracted"}`+"\n")
	writeLedgerFile(t, ledger, "sessions/2026-11-10T05-00-ana-OxAAAA/meta.json", `{"title":"fine"}`+"\n")

	r := fixSessionUncommitted(ledger, 2)

	committed, err := runIsolatedGit(t, ledger, "show", "--name-only", "--format=", "HEAD")
	require.NoError(t, err)
	assert.Contains(t, committed, "sessions/2026-11-10T05-00-ana-OxAAAA/meta.json")
	assert.NotContains(t, committed, refused, "a withheld session must never be committed")
	assert.True(t, r.warning, "the left-out session is reported: %+v", r)
	assert.Contains(t, r.message+r.detail, refused)
	staged, err := runIsolatedGit(t, ledger, "diff", "--cached", "--name-only")
	require.NoError(t, err)
	assert.NotContains(t, staged, refused, "the withheld session is not staged either")
}

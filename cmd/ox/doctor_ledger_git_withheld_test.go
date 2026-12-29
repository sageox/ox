package main

import (
	"context"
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

	localTip, err := runIsolatedGit(t, ledger, "rev-parse", "HEAD")
	require.NoError(t, err)
	remoteTip, err := runIsolatedGit(t, ledger, "ls-remote", "origin", "refs/heads/main")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(strings.TrimSpace(remoteTip), strings.TrimSpace(localTip)),
		"safe session commit must reach origin/main: local=%s remote=%s", strings.TrimSpace(localTip), strings.TrimSpace(remoteTip))
}

// TestCommitDoctorLedger_HoldsWithheldSessionsAcrossRepairs: every doctor
// repair commits through commitDoctorLedger. Failure prevented: a held or
// refused session left staged by clean-workdir was committed by a later repair
// (cache untrack, staged session commit) or when a hold landed right before
// commit.
func TestCommitDoctorLedger_HoldsWithheldSessionsAcrossRepairs(t *testing.T) {
	name := "2026-11-10T04-23-642275-coworker-OxoNK4"
	repo := withheldSessionLedger(t, name, func(cacheDir string) {
		require.NoError(t, session.WriteHoldMarker(cacheDir, session.HoldManualPublishing, "test"))
	})

	// simulate another repair staging an unrelated file while the held session's meta.json is staged
	mustRunGit(t, repo, "add", "data/notes.md")

	report, err := commitDoctorLedger(context.Background(), repo, "chore: untrack local-only cache files", allButPlansPathspec...)
	require.NoError(t, err)
	assert.True(t, report.Committed)
	require.Len(t, report.Held, 1)
	assert.Equal(t, "sessions/"+name, report.Held[0].Unit)

	committed, err := runIsolatedGit(t, repo, "show", "--name-only", "--format=", "HEAD")
	require.NoError(t, err)
	assert.Contains(t, committed, "data/notes.md")
	assert.NotContains(t, committed, "sessions/"+name)

	staged, err := runIsolatedGit(t, repo, "diff", "--cached", "--name-only")
	require.NoError(t, err)
	assert.Equal(t, "sessions/"+name+"/meta.json", strings.TrimSpace(staged))
}

// TestTrackedRefusalMarkerDoesNotWithhold: only local cache refusal markers
// withhold a session; a `.publication-refused` file inside the git-tracked
// sessions/<name>/ tree must never disable doctor auto-commits.
func TestTrackedRefusalMarkerDoesNotWithhold(t *testing.T) {
	skipIntegration(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	repo := t.TempDir()
	mustRunGit(t, repo, "init", "--initial-branch=main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README"), []byte("ledger\n"), 0o644))
	mustRunGit(t, repo, "add", "README")
	mustRunGit(t, repo, "commit", "-m", "base")

	name := "2026-11-10T06-00-tracked-OxBBBB"
	sessionDir := filepath.Join(repo, "sessions", name)
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, ".publication-refused"), []byte(""), 0o644))

	assert.False(t, isSessionWithheld(repo, name),
		"a refusal marker in the git-tracked sessions/ tree must not withhold a session")
}

// TestCommitDoctorLedger_HoldsWithheldSessionDeletions: a held session whose
// only staged change is a file deletion must not have that deletion committed
// alongside unrelated Ledger edits.
func TestCommitDoctorLedger_HoldsWithheldSessionDeletions(t *testing.T) {
	skipIntegration(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	repo := t.TempDir()
	mustRunGit(t, repo, "init", "--initial-branch=main")

	name := "2026-11-10T07-00-del-OxCCCC"
	sessionDir := filepath.Join(repo, "sessions", name)
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "summary.md"), []byte("summary\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "data"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "data", "notes.md"), []byte("v1\n"), 0o644))
	mustRunGit(t, repo, "add", ".")
	mustRunGit(t, repo, "commit", "-m", "base")

	cacheDir := filepath.Join(repo, ".sageox", "cache", "sessions", name)
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	require.NoError(t, session.WriteHoldMarker(cacheDir, session.HoldManualPublishing, "test"))

	// stage a deletion of the held session's summary alongside an unrelated edit
	mustRunGit(t, repo, "rm", "sessions/"+name+"/summary.md")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "data", "notes.md"), []byte("v2\n"), 0o644))
	mustRunGit(t, repo, "add", "data/notes.md")

	report, err := commitDoctorLedger(context.Background(), repo, "fix: auto-commit ledger changes", allButPlansPathspec...)
	require.NoError(t, err)
	assert.True(t, report.Committed)
	require.Len(t, report.Held, 1)
	assert.Equal(t, "sessions/"+name, report.Held[0].Unit)
	assert.Equal(t, 1, report.Held[0].Files)

	committed, err := runIsolatedGit(t, repo, "show", "--name-only", "--format=", "HEAD")
	require.NoError(t, err)
	assert.Contains(t, committed, "data/notes.md")
	assert.NotContains(t, committed, "sessions/"+name)

	// summary.md must still exist in HEAD and remain staged for deletion
	tracked, err := runIsolatedGit(t, repo, "ls-tree", "-r", "--name-only", "HEAD", "--", "sessions/"+name)
	require.NoError(t, err)
	assert.Contains(t, tracked, "sessions/"+name+"/summary.md")
	staged, err := runIsolatedGit(t, repo, "diff", "--cached", "--name-only")
	require.NoError(t, err)
	assert.Equal(t, "sessions/"+name+"/summary.md", strings.TrimSpace(staged))
}

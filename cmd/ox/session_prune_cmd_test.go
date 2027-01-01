package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// answerStdin feeds text to the next confirmation prompt.
func answerStdin(t *testing.T, text string) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = io.WriteString(w, text)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	prev := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = prev; _ = r.Close() })
}

type pruneFixture struct {
	ledgerDir                                 string
	localOnly, uploaded, recording, cacheCopy string
}

func newPruneFixture(t *testing.T) *pruneFixture {
	t.Helper()
	cacheHome, project, ledgerDir := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	mustRunGit(t, project, "init", "-q")
	writeFixtureFile(t, filepath.Join(project, ".sageox", "config.json"), `{"config_version":"2","repo_id":"repo_prunefixture"}`)
	require.NoError(t, config.SaveLocalConfig(project, &config.LocalConfig{Ledger: &config.LedgerConfig{Path: ledgerDir}}))
	t.Chdir(project)

	store, err := session.NewStore(session.GetContextPath("repo_prunefixture"))
	require.NoError(t, err)
	f := &pruneFixture{ledgerDir: ledgerDir}
	create := func(name string) string {
		w, err := store.CreateRaw(name)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		return filepath.Join(store.BasePath(), name)
	}
	f.localOnly = create("2026-01-05T10-30-person-Oxaaaa")
	f.uploaded = create("2026-01-05T11-30-person-Oxbbbb")
	writeFixtureFile(t, filepath.Join(ledgerDir, "sessions", "2026-01-05T11-30-person-Oxbbbb", "raw.jsonl"), "{}\n")
	f.cacheCopy = filepath.Join(ledgerDir, ".sageox", "cache", "sessions", "2026-01-05T10-30-person-Oxaaaa")
	writeFixtureFile(t, filepath.Join(f.cacheCopy, "raw.jsonl"), "{}\n")

	state, err := session.StartRecording(project, session.StartRecordingOptions{
		AgentID: "OxRec1", AdapterName: "generic", Username: "person", ParentPID: os.Getpid(),
	})
	require.NoError(t, err)
	f.recording = state.SessionPath
	return f
}

func runPrune(t *testing.T, all, dryRun, force bool) (string, error) {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.Flags().Bool("all", all, "")
	cmd.Flags().Bool("dry-run", dryRun, "")
	cmd.Flags().Bool("force", force, "")
	var err error
	out := captureStdoutForPlanCLI(t, func() { err = runSessionPrune(cmd, nil) })
	return out, err
}

// Failure prevented: prune deletes recordings without the user's say-so (dry
// run, unanswered or declined prompt), or deletes uploaded or live sessions.
func TestPruneCmd_DeletesOnlyConfirmedLocalOnlySessions(t *testing.T) {
	tests := []struct {
		name        string
		dryRun      bool
		force       bool
		stdin       string
		wantErr     error
		wantDeleted bool
	}{
		{name: "dry run", dryRun: true, force: true},
		{name: "nobody answers", wantErr: cli.ErrConfirmationRequired},
		{name: "declined", stdin: "n\n"},
		{name: "confirmed", stdin: "y\n", wantDeleted: true},
		{name: "forced", force: true, wantDeleted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newPruneFixture(t)
			answerStdin(t, tt.stdin)

			out, err := runPrune(t, true, tt.dryRun, tt.force)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Contains(t, out, filepath.Base(f.localOnly))
			assert.NotContains(t, out, filepath.Base(f.uploaded))
			for _, doomed := range []string{f.localOnly, f.cacheCopy} {
				if tt.wantDeleted {
					assert.NoDirExists(t, doomed)
				} else {
					assert.DirExists(t, doomed)
				}
			}
			assert.DirExists(t, f.uploaded, "uploaded sessions are never pruned")
			assert.DirExists(t, f.recording, "active recordings are never pruned")
			assert.DirExists(t, filepath.Join(f.ledgerDir, "sessions", filepath.Base(f.uploaded)))
		})
	}
}

// Failure prevented: with no ledger to check uploads against, prune treats
// every session as local-only and destroys them.
func TestPruneCmd_RefusesWithoutLedger(t *testing.T) {
	f := newPruneFixture(t)
	require.NoError(t, os.RemoveAll(f.ledgerDir))

	_, err := runPrune(t, true, false, true)

	require.ErrorContains(t, err, "refusing to prune")
	assert.DirExists(t, f.localOnly)
}

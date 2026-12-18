package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/session"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// Exact details pin the privacy boundary even when the message contains a name or path.
func checkCommandFailure(t *testing.T, err error, kind errkind.Kind, detail string) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, string(kind), postHogErrorKind(err, 1), err.Error())
	require.Equal(t, detail, postHogErrorDetail(err), err.Error())
}

func TestCommandFailureDetails(t *testing.T) {
	root := setupSessionTestProject(t)
	t.Chdir(root)
	t.Setenv("OX_PROJECT_ROOT", root)
	const private = "OxSecret"
	checkCommandFailure(t, SetConfigValue(private, private, ConfigLevelUser, root), errkind.Usage, "unknown setting: %s")
	checkCommandFailure(t, sessionStartFailure(root, private, session.ErrAlreadyRecording), errkind.Usage, "session already recording")
	checkCommandFailure(t, sessionStartFailure(root, private, session.ErrNoLedger), errkind.NotInitialized, "no ledger configured for this project")
	// Nothing to recover is a healthy no-op, not a failure (sageox/ox#2235).
	require.NoError(t, runAgentSessionRecover(&agentinstance.Instance{AgentID: private}))
	cmd := &cobra.Command{}
	cmd.Flags().Bool("text", true, "")
	cmd.Flags().Bool("json", true, "")
	checkCommandFailure(t, runSessionView(cmd, nil), errkind.Usage, "specify only one of --text or --json")
	require.NoError(t, cmd.Flags().Set("json", "false"))
	checkCommandFailure(t, runSessionView(cmd, []string{private}), errkind.Usage, "session %q not found")
	cmd.Flags().String("file", filepath.Join(root, private), "")
	checkCommandFailure(t, runSessionPushSummary(cmd, nil), errkind.Other, "session push-summary failed")
	_, _, err := resolveTeamRef(cmd, root)
	checkCommandFailure(t, err, errkind.NotInitialized, "no team configured; run 'ox init' or pass --team")
	prior := importFlags.team
	t.Cleanup(func() { importFlags.team = prior })
	importFlags.team = private
	_, err = resolveImportTeam(root, "https://example.invalid")
	checkCommandFailure(t, err, errkind.Usage, "team context not found: %q (use ox agent prime to see available teams)")
}

func TestInitFailureDetails(t *testing.T) {
	t.Chdir(t.TempDir())
	checkCommandFailure(t, runInit(), errkind.Usage, "not a git repository")
	initGitRepo(t, ".")
	force, ep := initForce, initEndpointFlag
	t.Cleanup(func() { initForce, initEndpointFlag = force, ep })
	initForce, initEndpointFlag = true, " "
	checkCommandFailure(t, runInit(), errkind.Usage, "invalid --endpoint value: %q")
}

func TestUploadFailureDetails(t *testing.T) {
	root := setupSessionTestProject(t)
	t.Chdir(root)
	t.Setenv("OX_PROJECT_ROOT", root)
	initGitRepo(t, root)
	ledger := t.TempDir()
	require.NoError(t, config.SaveLocalConfig(root, &config.LocalConfig{Ledger: &config.LedgerConfig{Path: ledger}}))
	const name = "2026-12-01T10-00-private-OxSecret"
	dir := filepath.Join(ledger, "sessions", name)
	upload := func(detail string) {
		t.Helper()
		checkCommandFailure(t, sessionUploadCmd.RunE(sessionUploadCmd, []string{name}), errkind.Usage, detail)
	}
	upload("session not found: %s")
	require.NoError(t, os.MkdirAll(dir, 0755))
	upload("no content files found in session %s")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.md"), []byte("private"), 0600))
	upload("session %s has no readable %s — nothing to upload")
	raw := filepath.Join(dir, ledgerFileRaw)
	require.NoError(t, os.WriteFile(raw, []byte("{\"type\":\"header\"}\n"), 0600))
	upload("session %s holds no conversation entries (only header/footer lines) — nothing to upload")
	stub := "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("a", 64) + "\nsize 123\n"
	require.NoError(t, os.WriteFile(raw, []byte(stub), 0600))
	upload("session %s is already uploaded — its content lives in the ledger content store, not on disk. Run `ox session download %s` if you need a local copy")
}

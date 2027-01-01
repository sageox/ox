package doctor

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: `ox doctor` reporting a ledger healthy while a session's
// manifest names a file that is gone, or failing a repo with no ledger yet.
func TestSessionManifestCheckRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	unconfigured := NewSessionManifestCheck(t.TempDir()).Run(ctx, false)
	assert.Equal(t, StatusSkip, unconfigured.Status)

	root := t.TempDir()
	require.NoError(t, config.SaveProjectConfig(root, &config.ProjectConfig{RepoID: "repo_testmanifestrun"}))
	check := NewSessionManifestCheck(root)
	sessions := filepath.Join(config.DefaultLedgerPath("repo_testmanifestrun", endpoint.GetForProject(root)), "sessions")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(sessions)) })

	res := check.Run(ctx, false)
	assert.Equal(t, StatusPass, res.Status)
	assert.Equal(t, "no sessions yet", res.Message)

	dir := filepath.Join(sessions, "s1")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "meta.json"),
		[]byte(`{"files":{"summary.md":{"storage":"git"}}}`), 0o600))
	artifact := filepath.Join(dir, "summary.md")
	require.NoError(t, os.WriteFile(artifact, []byte("done"), 0o600))

	res = check.Run(ctx, false)
	assert.Equal(t, StatusPass, res.Status)
	assert.Equal(t, "1 sessions, manifests consistent", res.Message)

	require.NoError(t, os.Remove(artifact))
	res = check.Run(ctx, true)
	assert.Equal(t, StatusWarn, res.Status)
	assert.Equal(t, "1 manifest gaps across 1 sessions", res.Message)
	assert.Contains(t, res.Fix, "s1/summary.md (git: file missing)")
	assert.NoFileExists(t, artifact, "the check only reports")
}

// Failure prevented: the recovery note written when a session file cannot be
// found at stop time being lost or never cleared, so doctor cannot recover it.
func TestSessionRecoveryInfoRoundTrip(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	want := SessionRecoveryInfo{
		AgentID: "Ox1234", AdapterName: "codex", WorkspacePath: "/w", Error: "not found",
		StartedAt: time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC), FailedAt: time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC),
	}

	require.Error(t, SetSessionRecoveryInfo(root, want), "must not create .sageox in an uninitialized repo")
	assert.NoDirExists(t, filepath.Join(root, sageoxDir))

	require.NoError(t, os.Mkdir(filepath.Join(root, sageoxDir), 0o755))
	require.NoError(t, SetSessionRecoveryInfo(root, want))
	got := GetSessionRecoveryInfo(root)
	require.NotNil(t, got)
	assert.Equal(t, want, *got)

	require.NoError(t, ClearSessionRecoveryInfo(root))
	assert.Nil(t, GetSessionRecoveryInfo(root))
	require.NoError(t, ClearSessionRecoveryInfo(root), "clearing twice is not an error")
}

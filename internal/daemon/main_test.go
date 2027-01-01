package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/secretguard/secretguardtest"
	"github.com/sageox/ox/internal/testguard"
	"github.com/sageox/ox/internal/testutil/gobuild"
	"github.com/stretchr/testify/require"
)

var (
	codexAdapterOnce   sync.Once
	codexAdapterDir    string
	codexAdapterBinary string
	codexAdapterErr    error

	testAdapterOnce sync.Once
	testAdapterDir  string
	testAdapterErr  error
)

// cachedCodexAdapterBinary builds ./cmd/ox-adapter-codex once per test binary
// so tests that exercise the real Codex adapter do not re-link it repeatedly.
func cachedCodexAdapterBinary(t *testing.T) string {
	t.Helper()
	codexAdapterOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ox-daemon-codex-adapter-*")
		if err != nil {
			codexAdapterErr = err
			return
		}
		codexAdapterDir = dir
		bin := filepath.Join(dir, "ox-adapter-codex")
		if codexAdapterErr = gobuild.Build(bin, "cmd/ox-adapter-codex"); codexAdapterErr != nil {
			return
		}
		codexAdapterBinary = bin
	})
	require.NoError(t, codexAdapterErr)
	return codexAdapterBinary
}

// TestMain serves the publication catalog offline: ledger sync tests push for
// real, and a slow or unreachable upstream otherwise fails them with "current
// rules unavailable; publication pending".
func TestMain(m *testing.M) {
	secretguardtest.InstallOfflineCatalog()

	// Isolate gitserver credentials to an empty read-only temp dir and allow
	// file:// clones once for the entire test binary so parallel tests do not
	// race on these package-level globals. Sequential tests that need custom
	// credentials still override and restore them via isolateCredentialsWithDir.
	emptyCredDir, err := os.MkdirTemp("", "ox-daemon-empty-creds-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create empty cred dir: %v\n", err)
		os.Exit(1)
	}
	prevConfigDir := gitserver.TestSetConfigDirOverride(emptyCredDir)
	prevForceFile := gitserver.TestSetForceFileStorage(true)
	prevAllowFile := gitserver.TestAllowFileTransport
	gitserver.TestAllowFileTransport = true
	prevReprobeDelay := reprobeRetryDelay
	reprobeRetryDelay = 10 * time.Millisecond
	// Tests here ask what the daemon answers; testutil/fault_daemon_test.go
	// covers a daemon too slow to answer, with the real timeout.
	restoreTimeout := SetQuickTimeoutForTest(10 * time.Second)

	code := testguard.RunWithDataSandbox(m)

	restoreTimeout()
	reprobeRetryDelay = prevReprobeDelay
	gitserver.TestSetConfigDirOverride(prevConfigDir)
	gitserver.TestSetForceFileStorage(prevForceFile)
	gitserver.TestAllowFileTransport = prevAllowFile
	_ = os.RemoveAll(emptyCredDir)
	if codexAdapterDir != "" {
		_ = os.RemoveAll(codexAdapterDir)
	}
	if testAdapterDir != "" {
		_ = os.RemoveAll(testAdapterDir)
	}
	os.Exit(code)
}

// Failure prevented: daemon publication tests depend on raw.githubusercontent.com.
func TestPublicationCatalogIsServedOffline(t *testing.T) {
	secretguardtest.RequireOfflineCatalog(t)
}

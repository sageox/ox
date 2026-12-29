package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sageox/ox/internal/secretguard/secretguardtest"
	"github.com/sageox/ox/internal/testguard"
	"github.com/stretchr/testify/require"
)

var (
	codexAdapterOnce   sync.Once
	codexAdapterDir    string
	codexAdapterBinary string
	codexAdapterErr    error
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
		build := exec.Command("go", "build", "-o", bin, "./cmd/ox-adapter-codex")
		build.Dir = supFindRepoRoot(t)
		if out, err := build.CombinedOutput(); err != nil {
			codexAdapterErr = fmt.Errorf("build Codex adapter: %w: %s", err, out)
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
	code := testguard.RunWithDataSandbox(m)
	if codexAdapterDir != "" {
		_ = os.RemoveAll(codexAdapterDir)
	}
	os.Exit(code)
}

// Failure prevented: daemon publication tests depend on raw.githubusercontent.com.
func TestPublicationCatalogIsServedOffline(t *testing.T) {
	secretguardtest.RequireOfflineCatalog(t)
}

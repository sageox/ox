package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/sageox/ox/internal/testguard"
	"github.com/sageox/ox/internal/testutil/gobuild"
	"github.com/stretchr/testify/require"
)

var (
	// testSandboxDir is the temporary directory created and cleaned up by TestMain.
	testSandboxDir string

	oxBinCacheOnce sync.Once
	oxBinCachePath string
	oxBinCacheErr  error

	adapterBinCacheMu    sync.Mutex
	adapterBinCachePaths = map[string]string{}
)

// cachedOxBinary returns a compiled ox binary built at most once per test
// process. When OX_TEST_BINARY is set (e.g. CI acceptance/coverage runs),
// testguard.BuildOxBinary resolves and returns that prebuilt binary instead.
func cachedOxBinary(t *testing.T) string {
	t.Helper()
	if os.Getenv(testguard.TestOxBinaryEnv) != "" {
		return testguard.BuildOxBinary(t, repoPath("..", ".."))
	}
	oxBinCacheOnce.Do(func() {
		binDir := filepath.Join(testSandboxDir, "bin-cache")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			oxBinCacheErr = fmt.Errorf("create ox binary cache dir: %w", err)
			return
		}
		name := "ox"
		if runtime.GOOS == "windows" {
			name = "ox.exe"
		}
		binPath := filepath.Join(binDir, name)
		if oxBinCacheErr = gobuild.Build(binPath, "cmd/ox"); oxBinCacheErr != nil {
			return
		}
		oxBinCachePath = binPath
	})
	require.NoError(t, oxBinCacheErr)
	return oxBinCachePath
}

// cachedAdapterBinary returns a compiled ./cmd/ox-adapter-<name> binary built
// at most once per test process.
func cachedAdapterBinary(t *testing.T, name string) string {
	t.Helper()
	ensureCachedAdapters(t, name)
	adapterBinCacheMu.Lock()
	bin := adapterBinCachePaths[name]
	adapterBinCacheMu.Unlock()
	return bin
}

// cachedAdapterDir returns a per-test directory containing links to only the
// requested cached adapter binaries, preserving OX_ADAPTER_PATH isolation.
func cachedAdapterDir(t *testing.T, names ...string) string {
	t.Helper()
	ensureCachedAdapters(t, names...)
	dir := t.TempDir()
	adapterBinCacheMu.Lock()
	defer adapterBinCacheMu.Unlock()
	for _, name := range names {
		src := adapterBinCachePaths[name]
		dst := filepath.Join(dir, filepath.Base(src))
		if runtime.GOOS == "windows" {
			copyCachedBinary(t, src, dst)
		} else {
			require.NoError(t, os.Symlink(src, dst))
		}
	}
	return dir
}

func ensureCachedAdapters(t *testing.T, names ...string) {
	t.Helper()
	adapterBinCacheMu.Lock()
	defer adapterBinCacheMu.Unlock()

	var missing []string
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		if _, ok := adapterBinCachePaths[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return
	}

	cacheDir := filepath.Join(testSandboxDir, "adapter-cache")
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))

	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	errs := make([]error, len(missing))
	var wg sync.WaitGroup
	for i, name := range missing {
		wg.Go(func() {
			errs[i] = gobuild.Build(filepath.Join(cacheDir, "ox-adapter-"+name+ext), "cmd/ox-adapter-"+name)
		})
	}
	wg.Wait()
	require.NoError(t, errors.Join(errs...))
	for _, name := range missing {
		adapterBinCachePaths[name] = filepath.Join(cacheDir, "ox-adapter-"+name+ext)
	}
}

func copyCachedBinary(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	require.NoError(t, err)
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	require.NoError(t, err)
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	require.NoError(t, copyErr)
	require.NoError(t, closeErr)
}

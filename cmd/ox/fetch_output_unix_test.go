//go:build unix

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/lfs"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// Failure prevented: explicit exports become owner-only regardless of the caller's umask.
func TestFetchOutputRespectsUmask(t *testing.T) {
	oldOutput, oldStdout, oldVerify := fetchOutputFlag, fetchStdoutFlag, fetchVerifyFlag
	t.Cleanup(func() { fetchOutputFlag, fetchStdoutFlag, fetchVerifyFlag = oldOutput, oldStdout, oldVerify })
	fetchStdoutFlag, fetchVerifyFlag = false, true

	content := []byte("shared export payload")
	oid := lfs.ComputeOID(content)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repo.git/info/lfs/objects/batch":
			_ = json.NewEncoder(w).Encode(lfs.BatchResponse{Objects: []lfs.BatchResponseObject{{
				OID: oid, Size: int64(len(content)),
				Actions: &lfs.Actions{Download: &lfs.Action{Href: srv.URL + "/object"}},
			}}})
		case "/object":
			_, _ = w.Write(content)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	setupAuthRenderEnv(t, srv.URL, validTeamToken)
	require.NoError(t, gitserver.SaveCredentialsForEndpoint(srv.URL, gitserver.GitCredentials{
		Token: "test-pat", ExpiresAt: time.Now().Add(24 * time.Hour),
		BearerTokenHash: gitserver.BearerTokenFingerprint(validTeamToken),
	}))

	repo := t.TempDir()
	t.Chdir(repo)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for _, dir := range []string{"objects", "refs"} {
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git", dir), 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\n\turl = "+srv.URL+"/repo.git\n"), 0o644))
	pointer := writeTestPointerFile(t, repo, "frame.bin", oid, int64(len(content)))

	for _, tc := range []struct {
		name string
		mask int
		mode os.FileMode
	}{
		{"shared reads", 0o022, 0o644},
		{"group writes", 0o002, 0o664},
		{"private", 0o077, 0o600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetchOutputFlag = filepath.Join(t.TempDir(), "export.bin")
			// Umask is process-wide; keep this test and its subtests non-parallel.
			oldMask := syscall.Umask(tc.mask)
			defer syscall.Umask(oldMask)

			cmd := &cobra.Command{}
			cmd.SetOut(io.Discard)
			require.NoError(t, runFetch(cmd, []string{pointer}))
			info, err := os.Stat(fetchOutputFlag)
			require.NoError(t, err)
			require.Equal(t, tc.mode, info.Mode().Perm())
			got, err := os.ReadFile(fetchOutputFlag)
			require.NoError(t, err)
			require.Equal(t, content, got)
		})
	}
}

package lfs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storeWith serves the LFS Batch API: OIDs in codes answer with that HTTP error
// status, every other OID is present.
func storeWith(t *testing.T, codes map[string]int) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Objects []struct {
				OID  string `json:"oid"`
				Size int64  `json:"size"`
			} `json:"objects"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var objects []map[string]any
		for _, o := range req.Objects {
			entry := map[string]any{"oid": o.OID, "size": o.Size}
			if code := codes[o.OID]; code != 0 {
				entry["error"] = map[string]any{"code": code, "message": "x"}
			}
			objects = append(objects, entry)
		}
		w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
		_ = json.NewEncoder(w).Encode(map[string]any{"transfer": "basic", "objects": objects})
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "oauth2", "token")
}

func TestPushableVerifier(t *testing.T) {
	present := strings.Repeat("a", 64)
	missing := strings.Repeat("b", 64)
	flaky := strings.Repeat("c", 64)
	ptr := func(path, digit string) gitutil.LedgerPointer {
		return gitutil.LedgerPointer{Path: path, OID: "sha256:" + digit, Size: 7}
	}
	tests := []struct {
		name     string
		pointers []gitutil.LedgerPointer
		unproven []string
		wantErr  string
	}{
		{name: "present object is proven", pointers: []gitutil.LedgerPointer{ptr("sessions/s/raw.jsonl", present)}},
		{name: "404 object is unproven", pointers: []gitutil.LedgerPointer{ptr("sessions/s/raw.jsonl", present), ptr("sessions/s/session.md", missing)}, unproven: []string{"sessions/s/session.md"}},
		{name: "5xx is inconclusive, never present", pointers: []gitutil.LedgerPointer{ptr("sessions/s/raw.jsonl", flaky)}, wantErr: "inconclusive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := storeWith(t, map[string]int{missing: 404, flaky: 503})
			verify := pushableVerifier(func(context.Context, string) (*Client, error) { return client, nil })
			unproven, err := verify(context.Background(), t.TempDir(), tt.pointers)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			var got []string
			for path := range unproven {
				got = append(got, path)
			}
			assert.ElementsMatch(t, tt.unproven, got)
		})
	}
}

// A pointer the upstream already carries was accepted by the server when it was
// pushed, so no store probe (and no credentials) are needed for it.
func TestPushableVerifier_UpstreamPointerNeedsNoProbe(t *testing.T) {
	digit := strings.Repeat("e", 64)
	remote := t.TempDir()
	repo := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	run(remote, "init", "--bare", "-b", "main")
	run(repo, "init", "-b", "main")
	run(repo, "config", "user.name", "Test")
	run(repo, "config", "user.email", "test@example.com")
	path := "sessions/s/raw.jsonl"
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "sessions", "s"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, path), []byte(FormatPointer("sha256:"+digit, 7)), 0o644))
	run(repo, "add", "--sparse", ".")
	run(repo, "commit", "-m", "pushed")
	run(repo, "remote", "add", "origin", remote)
	run(repo, "push", "-u", "origin", "main")

	verify := pushableVerifier(func(context.Context, string) (*Client, error) {
		t.Fatal("store probe must not run for a pointer the upstream already holds")
		return nil, nil
	})
	unproven, err := verify(context.Background(), repo, []gitutil.LedgerPointer{{Path: path, OID: "sha256:" + digit, Size: 7}})
	require.NoError(t, err)
	assert.Empty(t, unproven)
}

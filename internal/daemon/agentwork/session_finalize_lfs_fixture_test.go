package agentwork

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/lfs"
	"github.com/stretchr/testify/require"
)

type localFinalizeLFS struct {
	batchUnavailable atomic.Bool
	blobUnavailable  atomic.Bool
	// refuseRepeatOf names one object whose second upload (only the second) the
	// store refuses, which is what an LFS repair that re-uploads from the recovery
	// cache runs into when the store rejects the blob. Other objects, including
	// identical artifacts uploaded under several names, and later sessions that
	// upload the same bytes afresh, are unaffected.
	refuseRepeatOf atomic.Pointer[string]
	batchCalls     atomic.Int32
	blobUploads    sync.Map // OID -> *atomic.Int32
	blobs          sync.Map // OID -> []byte, the accepted bytes
}

func newLocalFinalizeLFSServer(t *testing.T, missingOIDs ...string) (*localFinalizeLFS, string) {
	t.Helper()
	service := &localFinalizeLFS{}
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/objects/batch"):
			service.batchCalls.Add(1)
			if service.batchUnavailable.Load() {
				http.Error(w, "LFS batch unavailable", http.StatusServiceUnavailable)
				return
			}
			var request struct {
				Objects   []lfs.BatchObject `json:"objects"`
				Operation string            `json:"operation"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			response := lfs.BatchResponse{Transfer: "basic"}
			for _, object := range request.Objects {
				if request.Operation == "download" && slices.Contains(missingOIDs, object.OID) {
					response.Objects = append(response.Objects, lfs.BatchResponseObject{OID: object.OID, Size: object.Size, Error: &lfs.ObjectError{Code: http.StatusNotFound, Message: "missing test blob"}})
					continue
				}
				if _, stored := service.blobs.Load(object.OID); stored && request.Operation == "download" {
					response.Objects = append(response.Objects, lfs.BatchResponseObject{OID: object.OID, Size: object.Size, Actions: &lfs.Actions{Download: &lfs.Action{Href: serverURL + "/objects/" + object.OID}}})
					continue
				}
				response.Objects = append(response.Objects, lfs.BatchResponseObject{OID: object.OID, Size: object.Size, Actions: &lfs.Actions{Upload: &lfs.Action{Href: serverURL + "/objects/" + object.OID}}})
			}
			w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
			_ = json.NewEncoder(w).Encode(response)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/objects/"):
			if service.blobUnavailable.Load() {
				http.Error(w, "LFS blob upload unavailable", http.StatusServiceUnavailable)
				return
			}
			data, err := io.ReadAll(r.Body)
			if err != nil || lfs.ComputeOID(data) != filepath.Base(r.URL.Path) {
				http.Error(w, "invalid content", http.StatusBadRequest)
				return
			}
			counter, _ := service.blobUploads.LoadOrStore(filepath.Base(r.URL.Path), new(atomic.Int32))
			if refused := service.refuseRepeatOf.Load(); refused != nil && *refused == filepath.Base(r.URL.Path) && counter.(*atomic.Int32).Add(1) == 2 {
				http.Error(w, "LFS store refuses this blob again", http.StatusServiceUnavailable)
				return
			}
			service.blobs.Store(filepath.Base(r.URL.Path), data)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/objects/"):
			data, ok := service.blobs.Load(filepath.Base(r.URL.Path))
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data.([]byte))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	serverURL = server.URL
	return service, serverURL
}

// enableLocalFinalizeLFS keeps git-behavior fixtures on the real publication
// path. Skipping LFS would test a raw-content fallback the commit guard forbids.
// Only LFS HTTP is mocked; pointer preparation and git commits remain real.
func enableLocalFinalizeLFS(t *testing.T, handler *SessionFinalizeHandler, ledgerPath string, missingOIDs ...string) *localFinalizeLFS {
	t.Helper()
	previousConfig := gitserver.TestSetConfigDirOverride(t.TempDir())
	t.Cleanup(func() { gitserver.TestSetConfigDirOverride(previousConfig) })
	previousFileStorage := gitserver.TestSetForceFileStorage(true)
	t.Cleanup(func() { gitserver.TestSetForceFileStorage(previousFileStorage) })
	service, serverURL := newLocalFinalizeLFSServer(t, missingOIDs...)
	t.Setenv("SAGEOX_ENDPOINT", serverURL)
	require.NoError(t, gitserver.SaveCredentialsForEndpoint(serverURL, gitserver.GitCredentials{Username: "test", Token: "test-token", ServerURL: serverURL, ExpiresAt: time.Now().Add(time.Hour)}))
	pushURL := gitOutput(t, ledgerPath, "remote", "get-url", "--push", "origin")
	runGitCmd(t, ledgerPath, "remote", "set-url", "origin", serverURL+"/ledger.git")
	runGitCmd(t, ledgerPath, "remote", "set-url", "--push", "origin", pushURL)
	handler.skipLFS = false
	handler.projectRoot = t.TempDir()
	if handler.pushRetryBackoff == 0 {
		handler.pushRetryBackoff = time.Millisecond
	}
	return service
}

// enableParallelLocalFinalizeLFS wires the same local LFS HTTP server as
// enableLocalFinalizeLFS without mutating process-global env or credential
// overrides, so callers can safely run under t.Parallel().
func enableParallelLocalFinalizeLFS(t *testing.T, handler *SessionFinalizeHandler, ledgerPath string, missingOIDs ...string) *localFinalizeLFS {
	t.Helper()
	service, serverURL := newLocalFinalizeLFSServer(t, missingOIDs...)
	pushURL := gitOutput(t, ledgerPath, "remote", "get-url", "--push", "origin")
	runGitCmd(t, ledgerPath, "remote", "set-url", "origin", serverURL+"/ledger.git")
	runGitCmd(t, ledgerPath, "remote", "set-url", "--push", "origin", pushURL)
	handler.skipLFS = false
	handler.projectRoot = t.TempDir()
	handler.lfsClientFactory = func(_ context.Context, _, _ string) (*lfs.Client, error) {
		return lfs.NewClient(serverURL+"/ledger.git", "test", "test-token"), nil
	}
	if handler.pushRetryBackoff == 0 {
		handler.pushRetryBackoff = time.Millisecond
	}
	return service
}

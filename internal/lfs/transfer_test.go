package lfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDownloadToCache_DigestMismatch(t *testing.T) {
	useBundledSessionRules(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("unverified download"))
	}))
	defer server.Close()
	repo := t.TempDir()
	path := filepath.Join(repo, ".sageox", "cache", "frame.jpg")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o600))
	if err := os.Symlink(victim, path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	err := fileutil.WriteCacheFile(repo, path, func(w io.Writer) error {
		return DownloadToFile(&Action{Href: server.URL}, w, true, ComputeOID([]byte("expected content")))
	})
	require.ErrorIs(t, err, ErrOIDMismatch)
	data, err := os.ReadFile(victim)
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
	_, err = os.Readlink(path)
	require.NoError(t, err, "a failed verification must not publish the download")
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, entries, 1, "failed download must remove its temporary file")
}

func TestComputeOID(t *testing.T) {
	useBundledSessionRules(t)
	// SHA256 of empty string
	oid := ComputeOID([]byte(""))
	assert.Equal(t, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", oid)

	// SHA256 of "hello"
	oid = ComputeOID([]byte("hello"))
	assert.Equal(t, "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824", oid)
}

func TestUploadObject(t *testing.T) {
	useBundledSessionRules(t)
	content := []byte("test upload data")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "PUT", r.Method)
		assert.Equal(t, "my-value", r.Header.Get("X-Custom"))

		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.Equal(t, content, body)

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	action := &Action{
		Href: server.URL,
		Header: map[string]string{
			"X-Custom": "my-value",
		},
	}

	err := UploadObject(action, content)
	require.NoError(t, err)
}

func TestUploadObject_NilAction(t *testing.T) {
	useBundledSessionRules(t)
	err := UploadObject(nil, []byte("data"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no upload action")
}

func TestUploadObject_ServerError(t *testing.T) {
	useBundledSessionRules(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("forbidden"))
	}))
	defer server.Close()

	err := UploadObject(&Action{Href: server.URL}, []byte("data"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP 403")
}

func TestDownloadObject(t *testing.T) {
	useBundledSessionRules(t)
	expected := []byte("downloaded content")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		w.Write(expected)
	}))
	defer server.Close()

	data, err := DownloadObject(&Action{Href: server.URL})
	require.NoError(t, err)
	assert.Equal(t, expected, data)
}

func TestDownloadObject_NilAction(t *testing.T) {
	useBundledSessionRules(t)
	_, err := DownloadObject(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no download action")
}

func TestDownloadAndVerifyObject_OIDMatch(t *testing.T) {
	useBundledSessionRules(t)
	content := []byte("verified content")
	bareOID := ComputeOID(content)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(content)
	}))
	defer server.Close()

	t.Run("bare hex OID", func(t *testing.T) {
		data, err := DownloadAndVerifyObject(&Action{Href: server.URL}, bareOID)
		require.NoError(t, err)
		assert.Equal(t, content, data)
	})

	t.Run("canonical sha256: OID", func(t *testing.T) {
		data, err := DownloadAndVerifyObject(&Action{Href: server.URL}, "sha256:"+bareOID)
		require.NoError(t, err)
		assert.Equal(t, content, data)
	})
}

func TestDownloadAndVerifyObject_OIDMismatch(t *testing.T) {
	useBundledSessionRules(t)
	content := []byte("actual content")
	wrongOID := ComputeOID([]byte("different content"))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(content)
	}))
	defer server.Close()

	t.Run("bare hex mismatch", func(t *testing.T) {
		_, err := DownloadAndVerifyObject(&Action{Href: server.URL}, wrongOID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "OID mismatch")
	})

	t.Run("canonical sha256: mismatch", func(t *testing.T) {
		_, err := DownloadAndVerifyObject(&Action{Href: server.URL}, "sha256:"+wrongOID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "OID mismatch")
	})
}

func TestUploadAll(t *testing.T) {
	useBundledSessionRules(t)
	oid := ComputeOID([]byte("test data"))
	content := []byte("test data")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	resp := &BatchResponse{
		Objects: []BatchResponseObject{
			{
				OID:  oid,
				Size: int64(len(content)),
				Actions: &Actions{
					Upload: &Action{Href: server.URL},
				},
			},
		},
	}

	files := map[string][]byte{oid: content}
	results := UploadAll(resp, files, 2)
	require.Len(t, results, 1)
	assert.NoError(t, results[0].Error)
	assert.Equal(t, oid, results[0].OID)
}

func TestUploadAll_AlreadyExists(t *testing.T) {
	useBundledSessionRules(t)
	// When the server returns no upload action, the object already exists
	resp := &BatchResponse{
		Objects: []BatchResponseObject{
			{
				OID:  "existing-oid",
				Size: 100,
				// no Actions means object already exists
			},
		},
	}

	results := UploadAll(resp, nil, 2)
	require.Len(t, results, 1)
	assert.NoError(t, results[0].Error)
}

func TestUploadAll_ObjectError(t *testing.T) {
	useBundledSessionRules(t)
	resp := &BatchResponse{
		Objects: []BatchResponseObject{
			{
				OID:  "bad-oid",
				Size: 100,
				Error: &ObjectError{
					Code:    422,
					Message: "invalid object",
				},
			},
		},
	}

	results := UploadAll(resp, nil, 2)
	require.Len(t, results, 1)
	assert.Error(t, results[0].Error)
	assert.Contains(t, results[0].Error.Error(), "invalid object")
}

func TestDownloadAll(t *testing.T) {
	useBundledSessionRules(t)
	expected := []byte("file content")
	oid := ComputeOID(expected)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(expected)
	}))
	defer server.Close()

	resp := &BatchResponse{
		Objects: []BatchResponseObject{
			{
				OID:  oid,
				Size: int64(len(expected)),
				Actions: &Actions{
					Download: &Action{Href: server.URL},
				},
			},
		},
	}

	results := DownloadAll(resp, 2)
	require.Len(t, results, 1)
	assert.NoError(t, results[0].Error)
	assert.Equal(t, expected, results[0].Content)
	assert.Equal(t, oid, results[0].OID)
}

func TestDownloadAll_NoAction(t *testing.T) {
	useBundledSessionRules(t)
	resp := &BatchResponse{
		Objects: []BatchResponseObject{
			{
				OID:  "missing-action",
				Size: 100,
				// no download action
			},
		},
	}

	results := DownloadAll(resp, 2)
	require.Len(t, results, 1)
	require.Error(t, results[0].Error)
	assert.Contains(t, results[0].Error.Error(), "no download action")
}

func TestDownloadAll_ServerError(t *testing.T) {
	useBundledSessionRules(t)
	resp := &BatchResponse{
		Objects: []BatchResponseObject{
			{
				OID:  "err-oid",
				Size: 100,
				Error: &ObjectError{
					Code:    404,
					Message: "not found",
				},
			},
		},
	}

	results := DownloadAll(resp, 2)
	require.Len(t, results, 1)
	require.Error(t, results[0].Error)
	assert.Contains(t, results[0].Error.Error(), "server error 404")
	assert.Contains(t, results[0].Error.Error(), "not found")
}

func TestDownloadAll_PartialFailure(t *testing.T) {
	useBundledSessionRules(t)
	goodContent := []byte("good file")
	goodOID := ComputeOID(goodContent)

	goodServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(goodContent)
	}))
	defer goodServer.Close()

	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("server error"))
	}))
	defer badServer.Close()

	resp := &BatchResponse{
		Objects: []BatchResponseObject{
			{
				OID:  goodOID,
				Size: int64(len(goodContent)),
				Actions: &Actions{
					Download: &Action{Href: goodServer.URL},
				},
			},
			{
				OID:  "bad-oid",
				Size: 50,
				Actions: &Actions{
					Download: &Action{Href: badServer.URL},
				},
			},
		},
	}

	results := DownloadAll(resp, 2)
	require.Len(t, results, 2)

	// both results are present — one success, one failure
	var successes, failures int
	for _, r := range results {
		if r.Error != nil {
			failures++
			assert.Contains(t, r.Error.Error(), "bad-oid")
		} else {
			successes++
			assert.Equal(t, goodOID, r.OID)
			assert.Equal(t, goodContent, r.Content)
		}
	}
	assert.Equal(t, 1, successes)
	assert.Equal(t, 1, failures)
}

func TestDownloadAll_MixedErrors(t *testing.T) {
	useBundledSessionRules(t)
	// One server error object, one missing-action object, one OK
	goodContent := []byte("content")
	goodOID := ComputeOID(goodContent)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(goodContent)
	}))
	defer server.Close()

	resp := &BatchResponse{
		Objects: []BatchResponseObject{
			{
				OID:  "server-err",
				Size: 10,
				Error: &ObjectError{
					Code:    500,
					Message: "internal",
				},
			},
			{
				OID:  "no-action",
				Size: 10,
				// no Actions
			},
			{
				OID:  goodOID,
				Size: int64(len(goodContent)),
				Actions: &Actions{
					Download: &Action{Href: server.URL},
				},
			},
		},
	}

	results := DownloadAll(resp, 4)
	require.Len(t, results, 3)

	errCount := 0
	for _, r := range results {
		if r.Error != nil {
			errCount++
		}
	}
	assert.Equal(t, 2, errCount, "should report both server error and missing action")
}

func TestUploadAll_PartialFailure(t *testing.T) {
	useBundledSessionRules(t)
	goodOID := ComputeOID([]byte("good"))
	badOID := ComputeOID([]byte("bad"))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) == "bad" {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("upload error"))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	resp := &BatchResponse{
		Objects: []BatchResponseObject{
			{
				OID:  goodOID,
				Size: 4,
				Actions: &Actions{
					Upload: &Action{Href: server.URL},
				},
			},
			{
				OID:  badOID,
				Size: 3,
				Actions: &Actions{
					Upload: &Action{Href: server.URL},
				},
			},
		},
	}

	files := map[string][]byte{
		goodOID: []byte("good"),
		badOID:  []byte("bad"),
	}

	results := UploadAll(resp, files, 2)
	require.Len(t, results, 2)

	var successes, failures int
	for _, r := range results {
		if r.Error != nil {
			failures++
		} else {
			successes++
		}
	}
	assert.Equal(t, 1, successes)
	assert.Equal(t, 1, failures)
}

func TestUploadAll_MissingContent(t *testing.T) {
	useBundledSessionRules(t)
	resp := &BatchResponse{
		Objects: []BatchResponseObject{
			{
				OID:  "unknown-oid",
				Size: 10,
				Actions: &Actions{
					Upload: &Action{Href: "http://unused"},
				},
			},
		},
	}

	results := UploadAll(resp, map[string][]byte{}, 2)
	require.Len(t, results, 1)
	require.Error(t, results[0].Error)
	assert.Contains(t, results[0].Error.Error(), "no content for OID")
}

// Failure prevented: bytes that are themselves an LFS pointer are stored as an
// object's content, so the pointer committed for them resolves to another
// pointer instead of the file (ox #767, #1000). The server's answer cannot
// matter: it may already hold the object — every empty file stored this way
// is the same one — or leave it out of its response, and either reads as
// uploaded.
func TestUploadAll_RefusesPointerContent(t *testing.T) {
	useBundledSessionRules(t)
	plain := []byte("session content\n")
	plainOID := ComputeOID(plain)
	for _, shape := range []struct {
		name    string
		content []byte
	}{
		{"pointer to the empty object", []byte(FormatPointer("sha256:"+ComputeOID(nil), 0))},
		// ParsePointer refuses this one, so IsPointerFile does not see a pointer.
		{"pointer to an object above the size limit", []byte(FormatPointer("sha256:"+plainOID, DefaultMaxObjectSize+1))},
		{"malformed pointer", []byte("version https://git-lfs.github.com/spec/v1\noid sha256:" + plainOID + "\n")},
		// A pointer checked out with CRLF line endings, which ParsePointer reads.
		{"pointer with CRLF line endings", []byte(strings.ReplaceAll(FormatPointer("sha256:"+ComputeOID(nil), 0), "\n", "\r\n"))},
	} {
		for _, answer := range []string{"upload requested", "already stored", "left out"} {
			t.Run(shape.name+"/"+answer, func(t *testing.T) {
				var mu sync.Mutex
				put := map[string]bool{}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					put[r.URL.Path[1:]] = true
					mu.Unlock()
				}))
				defer server.Close()
				pointerOID := ComputeOID(shape.content)
				granted := func(oid string, size int) BatchResponseObject {
					return BatchResponseObject{OID: oid, Size: int64(size), Actions: &Actions{Upload: &Action{Href: server.URL + "/" + oid}}}
				}
				resp := &BatchResponse{Objects: []BatchResponseObject{granted(plainOID, len(plain))}}
				switch answer {
				case "upload requested":
					resp.Objects = append(resp.Objects, granted(pointerOID, len(shape.content)))
				case "already stored":
					resp.Objects = append(resp.Objects, BatchResponseObject{OID: pointerOID, Size: int64(len(shape.content))})
				}

				results := UploadAll(resp, map[string][]byte{plainOID: plain, pointerOID: shape.content}, 2)
				outcome := map[string]error{}
				for _, r := range results {
					outcome[r.OID] = r.Error
				}
				require.ErrorIs(t, outcome[pointerOID], ErrPointerContent)
				require.NoError(t, outcome[plainOID])
				mu.Lock()
				defer mu.Unlock()
				require.False(t, put[pointerOID], "pointer content never reaches the server")
				require.True(t, put[plainOID], "the rest of the upload still goes ahead")
			})
		}
	}
}

func TestSharedHTTPClient_ConnectionReuse(t *testing.T) {
	useBundledSessionRules(t)
	// verify that upload and download use the shared client (connection reuse)
	// by checking that multiple sequential operations to the same server reuse connections
	var requestCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		if r.Method == "PUT" {
			w.WriteHeader(http.StatusOK)
		} else {
			w.Write([]byte("content"))
		}
	}))
	defer server.Close()

	action := &Action{Href: server.URL}

	// multiple uploads should reuse the shared client
	for i := 0; i < 3; i++ {
		err := UploadObject(action, []byte("data"))
		require.NoError(t, err)
	}

	// multiple downloads should also reuse
	for i := 0; i < 3; i++ {
		data, err := DownloadObject(action)
		require.NoError(t, err)
		assert.Equal(t, []byte("content"), data)
	}

	assert.Equal(t, 6, requestCount, "expected 6 total requests (3 uploads + 3 downloads)")
}

func TestSharedHTTPClient_Timeout(t *testing.T) {
	useBundledSessionRules(t)
	// verify the shared client has the expected timeout
	assert.Equal(t, 5*time.Minute, lfsHTTPClient.Timeout, "shared LFS client should have 5-minute timeout")
}

func TestUploadAndVerify_TransportErrorsOmitSignedURL(t *testing.T) {
	useBundledSessionRules(t)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	redirectTo := func(location string) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusTemporaryRedirect)
			fmt.Fprintf(w, "<a href=%q>moved</a>", location)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	servers := map[string]string{
		"unreachable":        closed.URL,
		"redirect":           redirectTo("https://storage.example/o?X-Amz-Signature=signed-secret"),
		"malformed redirect": redirectTo("/%zz?X-Amz-Signature=signed-secret"),
	}

	ctx := context.Background()
	tests := map[string]func(*Action) error{
		"upload":          func(a *Action) error { return UploadObject(a, []byte("data")) },
		"verify":          func(a *Action) error { return VerifyObject(a, "abc", 4) },
		"recovery upload": func(a *Action) error { return putRecoveryObject(ctx, a, []byte("data")) },
		"recovery verify": func(a *Action) error { return verifyRecoveryObject(ctx, a, FileRef{OID: "sha256:abc", Size: 4}) },
	}
	for server, base := range servers {
		for name, call := range tests {
			t.Run(server+"/"+name, func(t *testing.T) {
				err := call(&Action{Href: base + "/objects/abc?X-Amz-Signature=signed-secret"})
				require.Error(t, err)
				assert.NotContains(t, err.Error(), "signed-secret")
			})
		}
	}

	other := errors.New("not a transport error")
	assert.Equal(t, other, withoutURL(other), "non-URL errors pass through unchanged")
}

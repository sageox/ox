package lfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/secretguard"
	"github.com/sageox/ox/internal/useragent"
)

// lfsHTTPClient is shared across LFS operations for connection reuse.
//
// CheckRedirect returns http.ErrUseLastResponse so that redirects on
// action URLs are never followed. Per ox-90gh: a compromised batch API
// can return action.Href that 302s to an attacker-controlled host,
// where the Authorization or action-supplied bearer header would be
// forwarded. By refusing to follow redirects at all, we eliminate that
// exfiltration vector — and pre-signed cloud-storage URLs (the
// legitimate use case for action.Href) never 302 anyway.
var lfsHTTPClient = &http.Client{
	Timeout:   5 * time.Minute,
	Transport: dropRedirect{},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// dropRedirect strips a 3xx response's Location and body, both of which
// can carry a signed URL. Redirects are never followed, and net/http
// quotes a malformed Location in its error before CheckRedirect runs.
// http.DefaultTransport is read per request, as a nil Transport would.
type dropRedirect struct{}

func (dropRedirect) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if resp != nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Header.Del("Location")
		resp.Body.Close()
		resp.Body = http.NoBody
	}
	return resp, err
}

// validateActionHref enforces the ox-90gh trust contract on an action:
//   - https scheme outside of loopback (http allowed for 127.0.0.1/::1
//     so tests can use httptest servers without TLS plumbing).
//   - host matches the TrustedHost stamped by doBatch when the action
//     came from a real batch response. When TrustedHost is empty the
//     check defaults to "no constraint" — used by tests that build
//     actions in-band without going through the client.
//
// Returns an error that callers wrap with the operation context.
func validateActionHref(action *Action) error {
	if action == nil || action.Href == "" {
		return fmt.Errorf("validate action: empty href")
	}
	u, err := url.Parse(action.Href)
	if err != nil {
		if action.readClient != nil {
			return fmt.Errorf("validate read action: invalid URL")
		}
		return fmt.Errorf("validate action: parse href: %w", err)
	}
	if c := action.readClient; c != nil {
		if u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
			return fmt.Errorf("validate read action: HTTPS URL without userinfo or fragment required")
		}
		if strings.EqualFold(u.Host, action.TrustedHost) {
			if err := gitserver.ValidateReadRequestURL(c.readEndpoint, c.readRepoID, c.readURL, action.Href); err != nil {
				return err
			}
			if action.Href != c.readURL+"/info/lfs/objects/"+action.readOID {
				return fmt.Errorf("validate read action: object URL does not match requested object")
			}
		}
		// External HTTPS actions carry only their storage signature, never headers
		// from the batch response. The server bounds the signature's actual expiry.
		return nil
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("validate action: scheme %q is not allowed (https required outside loopback)", scheme)
	}
	if action.TrustedHost == "" {
		// no stamp from doBatch — caller is bypassing the client (tests).
		// Accept; the kernel-level threats this guards against don't
		// apply when there's no batch response to begin with.
		return nil
	}
	if !strings.EqualFold(u.Host, action.TrustedHost) {
		return fmt.Errorf("validate action: href host %q does not match trusted host %q from batch response",
			u.Host, action.TrustedHost)
	}
	return nil
}

// setRequestHeaders keeps direct-Git headers compatible while confining the
// selected TAT to authenticated object URLs beneath the discovered resource.
func (action *Action) setRequestHeaders(req *http.Request) error {
	if c := action.readClient; c != nil {
		if req.Method != http.MethodGet {
			return fmt.Errorf("read-only LFS action cannot upload or verify")
		}
		token, err := auth.CurrentReadToken(c.readEndpoint)
		if err != nil {
			return err
		}
		href, err := url.QueryUnescape(req.URL.String())
		if err != nil {
			return fmt.Errorf("validate read action: invalid URL encoding")
		}
		if strings.Contains(href, token) || strings.Contains(href, base64.StdEncoding.EncodeToString([]byte("ox:"+token))) {
			return fmt.Errorf("validate read action: credential-bearing URL refused")
		}
		if strings.EqualFold(req.URL.Host, action.TrustedHost) {
			req.SetBasicAuth("ox", token)
		}
		return nil
	}
	for k, v := range action.Header {
		req.Header.Set(k, v)
	}
	return nil
}

// isLoopbackHost delegates to the shared definition so LFS and the git
// credential helper agree on where plain http is allowed.
func isLoopbackHost(h string) bool { return gitserver.IsLoopbackHost(h) }

// ComputeOID computes the SHA256 hex digest of content (the LFS OID).
func ComputeOID(content []byte) string {
	h := sha256.Sum256(content)
	return hex.EncodeToString(h[:])
}

// ErrOIDMismatch reports content whose SHA-256 is not the identity it was
// requested under. Callers tell it apart from a transport failure because the
// same request returns the same bytes: retrying cannot change the answer.
var ErrOIDMismatch = errors.New("OID mismatch")

// ErrPointerContent reports content that is itself an LFS pointer. Stored as an
// object, it makes the pointer committed for it resolve to another pointer
// instead of the file it stands for.
var ErrPointerContent = errors.New("content is an LFS pointer, not the file it points to")

// UploadResult tracks the outcome of a single upload.
type UploadResult struct {
	OID   string
	Error error
}

// UploadObject uploads a single blob using the action href from the batch response.
//
// The body is the in-memory bytes behind a bytes.Reader, so the request always
// carries Content-Length and is never sent chunked: object stores behind a WAF
// or proxy reject chunked PUTs. A connection reset or unexpected EOF is retried
// once with a fresh request, since the reset says nothing about the object.
func UploadObject(action *Action, content []byte) error {
	if action == nil || action.Href == "" {
		return fmt.Errorf("no upload action provided")
	}
	if err := validateActionHref(action); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	proof, err := prepareUpload(context.Background(), "blob", content)
	if err != nil {
		return err
	}
	return uploadGuardedObject(action, proof)
}

// guardedUpload owns the immutable bytes that passed both mandatory catalogs.
// Transport functions accept this proof, never caller-owned raw bytes, so a new
// upload path cannot accidentally bypass validation or mutate a scanned slice.
type guardedUpload struct{ content []byte }

// ValidatePublicationContent applies the same mandatory bundled and current
// credential rules as LFS uploads to content published through another transport.
// Callers must publish these exact bytes without further mutation.
func ValidatePublicationContent(ctx context.Context, name string, content []byte) error {
	_, err := prepareUpload(ctx, name, content)
	return err
}

func prepareUpload(ctx context.Context, name string, content []byte) (guardedUpload, error) {
	proofs, err := prepareUploads(ctx, map[string][]byte{name: content})
	if err != nil {
		return guardedUpload{}, err
	}
	return proofs[name], nil
}
func prepareUploads(ctx context.Context, files map[string][]byte) (map[string]guardedUpload, error) {
	return prepareUploadsForContext(ctx, files, false)
}

func prepareUploadsForContext(ctx context.Context, files map[string][]byte, traceArtifact bool) (map[string]guardedUpload, error) {
	validate := func(rules *secretguard.RuleSet, name string, content []byte) error {
		if traceArtifact {
			return rules.ValidateTraceContent(name, content)
		}
		return rules.ValidateContent(name, content)
	}
	// Copy before validation; hashing, network requests and retries all use these
	// exact private buffers, independent of subsequent caller slice mutation.
	proofs := make(map[string]guardedUpload, len(files))
	for name, data := range files {
		content := bytes.Clone(data)
		if pointerShaped(content) {
			return nil, ErrPointerContent
		}
		if err := validate(secretguard.Bundled(), name, content); err != nil {
			return nil, refusedUpload(name, err)
		}
		proofs[name] = guardedUpload{content: content}
	}
	rules, err := currentSessionRules(ctx)
	if err != nil {
		return nil, fmt.Errorf("LFS publication pending: %w", err)
	}
	// The bundled rules already passed these exact bytes; only the rules the
	// bundled catalog lacks can still refuse them.
	rules = rules.Delta(secretguard.Bundled())
	for name, proof := range proofs {
		if err := validate(rules, name, proof.content); err != nil {
			return nil, refusedUpload(name, err)
		}
	}
	return proofs, nil
}

// refusedUpload names the file the secret guard refused (never its bytes).
// Without the name, a refusal during LFS reconcile wedges every Ledger push
// and leaves the coworker no way to find the session to redact.
func refusedUpload(name string, err error) error {
	return fmt.Errorf("LFS publication refused for %s: %w", name, err)
}
func uploadGuardedObject(action *Action, proof guardedUpload) error {
	if action == nil || action.Href == "" {
		return fmt.Errorf("no upload action provided")
	}
	if err := validateActionHref(action); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	err := putObject(action, proof)
	if err != nil && isConnectionReset(err) {
		err = putObject(action, proof)
	}
	return err
}

// putObject sends one PUT with an explicit Content-Length.
func putObject(action *Action, proof guardedUpload) error {
	content := proof.content
	req, err := http.NewRequest(http.MethodPut, action.Href, bytes.NewReader(content))
	if err != nil {
		return fmt.Errorf("create upload request: %w", err)
	}
	req.ContentLength = int64(len(content))

	// only User-Agent for external Git host; no X-Orchestrator
	req.Header.Set("User-Agent", useragent.String())
	if err := action.setRequestHeaders(req); err != nil {
		return err
	}

	resp, err := lfsHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("upload failed: %w", withoutURL(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("upload returned HTTP %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

// withoutURL drops the request URL from a transport error: action hrefs
// can carry signed credentials in their query string.
func withoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// isConnectionReset reports a transport failure that happened mid-request
// (reset, broken pipe, premature EOF, or a connection the peer closed while the body was still being written, which Linux surfaces as net.ErrClosed) rather than a server verdict on the object.
func isConnectionReset(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, net.ErrClosed) ||
		strings.Contains(err.Error(), "connection reset") ||
		strings.Contains(err.Error(), "broken pipe")
}

// VerifyObject confirms a blob was received by the server by POSTing to the
// verify action href per the Git LFS batch API spec. The server responds 200
// if the object exists with matching OID and size.
func VerifyObject(action *Action, oid string, size int64) error {
	if action == nil || action.Href == "" {
		return nil // no verify action = server doesn't require verification
	}
	if err := validateActionHref(action); err != nil {
		return fmt.Errorf("verify: %w", err)
	}

	body := fmt.Sprintf(`{"oid":"%s","size":%d}`, oid, size)

	req, err := http.NewRequest("POST", action.Href, strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("create verify request: %w", err)
	}

	req.Header.Set("Content-Type", "application/vnd.git-lfs+json")
	req.Header.Set("User-Agent", useragent.String())

	if err := action.setRequestHeaders(req); err != nil {
		return err
	}

	resp, err := lfsHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("verify request failed: %w", withoutURL(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("verify returned HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	return nil
}

// DownloadObject downloads a single blob using the action href.
func DownloadObject(action *Action) ([]byte, error) {
	if action == nil || action.Href == "" {
		return nil, fmt.Errorf("no download action provided")
	}
	if err := validateActionHref(action); err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}

	client := lfsHTTPClient

	req, err := http.NewRequest("GET", action.Href, nil)
	if err != nil {
		return nil, fmt.Errorf("create download request: %w", err)
	}

	// only User-Agent for external Git host; no X-Orchestrator
	req.Header.Set("User-Agent", useragent.String())

	// set headers from action
	if err := action.setRequestHeaders(req); err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		if action.readClient != nil {
			err = withoutURL(err) // signed storage URLs are credentials too
		}
		return nil, fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if action.readClient != nil {
			return nil, newHTTPError(resp)
		}
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("download returned HTTP %d: %s", resp.StatusCode, string(body))
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read download body: %w", err)
	}
	if action.readClient != nil && ComputeOID(data) != action.readOID {
		return nil, fmt.Errorf("download %w", ErrOIDMismatch)
	}

	return data, nil
}

// DownloadAndVerifyObject downloads a blob and verifies its SHA256 matches the expected OID.
// Accepts both bare hex and canonical "sha256:<hex>" OID formats.
func DownloadAndVerifyObject(action *Action, expectedOID string) ([]byte, error) {
	data, err := DownloadObject(action)
	if err != nil {
		return nil, err
	}
	actualOID := ComputeOID(data)
	expectedHex := strings.TrimPrefix(expectedOID, "sha256:")
	if actualOID != expectedHex {
		return nil, fmt.Errorf("%w: expected %s, got %s", ErrOIDMismatch, expectedOID, actualOID)
	}
	return data, nil
}

// DownloadToFile streams a blob directly to dst, hashing incrementally when
// verify is true. Avoids buffering the entire object in memory.
func DownloadToFile(action *Action, dst io.Writer, verify bool, expectedOID string) error {
	return DownloadToFileContext(context.Background(), action, dst, verify, expectedOID)
}

// DownloadToFileContext streams and verifies an object within the caller's deadline.
// The destination is only verified after success; callers publish a staged file then.
func DownloadToFileContext(ctx context.Context, action *Action, dst io.Writer, verify bool, expectedOID string) error {
	if dst == nil {
		return fmt.Errorf("invalid destination writer")
	}
	if action == nil || action.Href == "" {
		return fmt.Errorf("no download action provided")
	}
	if err := validateActionHref(action); err != nil {
		return fmt.Errorf("download: %w", err)
	}

	if action.readClient != nil {
		verify = true
		if expectedOID != "" && strings.TrimPrefix(expectedOID, "sha256:") != action.readOID {
			return fmt.Errorf("download action does not match expected OID")
		}
		expectedOID = action.readOID
	}
	req, err := http.NewRequestWithContext(ctx, "GET", action.Href, nil)
	if err != nil {
		return fmt.Errorf("create download request: %w", err)
	}
	req.Header.Set("User-Agent", useragent.String())
	if err := action.setRequestHeaders(req); err != nil {
		return err
	}

	resp, err := lfsHTTPClient.Do(req)
	if err != nil {
		if action.readClient != nil {
			err = withoutURL(err) // signed storage URLs are credentials too
		}
		return fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if action.readClient != nil {
			return newHTTPError(resp)
		}
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("download returned HTTP %d: %s", resp.StatusCode, string(body))
	}

	var h hash.Hash
	w := dst
	if verify {
		h = sha256.New()
		w = io.MultiWriter(dst, h)
	}

	maxBytes := MaxObjectSize()
	if resp.ContentLength > 0 && resp.ContentLength <= maxBytes {
		maxBytes = resp.ContentLength
	}
	limitedBody := io.LimitReader(resp.Body, maxBytes+1)
	n, err := io.Copy(w, limitedBody)
	if err != nil {
		return fmt.Errorf("stream download: %w", err)
	}
	if n > maxBytes {
		return fmt.Errorf("download exceeded maximum size (%d bytes)", maxBytes)
	}

	if verify && h != nil {
		actualOID := hex.EncodeToString(h.Sum(nil))
		expectedHex := strings.TrimPrefix(expectedOID, "sha256:")
		if actualOID != expectedHex {
			return fmt.Errorf("%w: expected %s, got %s", ErrOIDMismatch, expectedOID, actualOID)
		}
	}

	return nil
}

// UploadAll uploads multiple blobs in parallel.
// files maps OID -> content. Uses objects from the batch response to find upload actions.
func UploadAll(resp *BatchResponse, files map[string][]byte, maxConcurrent int) []UploadResult {
	if resp == nil {
		return []UploadResult{{Error: fmt.Errorf("missing upload batch response")}}
	}
	// Preserve independent pointer refusal while scanning all actual content
	// before any object, including an already-present object, is accepted.
	var refused []UploadResult
	safeFiles := make(map[string][]byte, len(files))
	refusedOIDs := map[string]bool{}
	for oid, data := range files {
		if pointerShaped(data) {
			refused = append(refused, UploadResult{OID: oid, Error: ErrPointerContent})
			refusedOIDs[oid] = true
		} else {
			safeFiles[oid] = data
		}
	}
	filtered := *resp
	filtered.Objects = nil
	for _, obj := range resp.Objects {
		if !refusedOIDs[obj.OID] {
			filtered.Objects = append(filtered.Objects, obj)
		}
	}
	resp = &filtered

	proofs, err := prepareUploads(context.Background(), safeFiles)
	if err != nil {
		results := make([]UploadResult, 0, len(safeFiles)+len(resp.Objects))
		seen := map[string]bool{}
		for oid := range safeFiles {
			results = append(results, UploadResult{OID: oid, Error: err})
			seen[oid] = true
		}
		for _, obj := range resp.Objects {
			if !seen[obj.OID] {
				results = append(results, UploadResult{OID: obj.OID, Error: err})
				seen[obj.OID] = true
			}
		}
		if len(results) == 0 {
			results = append(results, UploadResult{Error: err})
		}
		return append(refused, results...)
	}
	return append(refused, uploadAllGuarded(resp, proofs, maxConcurrent)...)
}
func uploadAllGuarded(resp *BatchResponse, proofs map[string]guardedUpload, maxConcurrent int) []UploadResult {

	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}

	var results []UploadResult
	var mu sync.Mutex
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for _, obj := range resp.Objects {
		if obj.Error != nil {
			mu.Lock()
			results = append(results, UploadResult{
				OID:   obj.OID,
				Error: fmt.Errorf("server error %d: %s", obj.Error.Code, obj.Error.Message),
			})
			mu.Unlock()
			continue
		}

		if obj.Actions == nil || obj.Actions.Upload == nil {
			// object already exists on server (no upload needed)
			mu.Lock()
			results = append(results, UploadResult{OID: obj.OID})
			mu.Unlock()
			continue
		}

		proof, ok := proofs[obj.OID]
		if !ok {
			mu.Lock()
			results = append(results, UploadResult{
				OID:   obj.OID,
				Error: fmt.Errorf("no content for OID %s", obj.OID),
			})
			mu.Unlock()
			continue
		}

		wg.Add(1)
		sem <- struct{}{} // acquire semaphore

		go func(obj BatchResponseObject, proof guardedUpload) {
			defer wg.Done()
			defer func() { <-sem }() // release semaphore

			err := uploadGuardedObject(obj.Actions.Upload, proof)
			if err == nil && obj.Actions.Verify != nil {
				err = VerifyObject(obj.Actions.Verify, obj.OID, obj.Size)
			}

			mu.Lock()
			results = append(results, UploadResult{OID: obj.OID, Error: err})
			mu.Unlock()
		}(obj, proof)
	}

	wg.Wait()
	return results
}

// DownloadResult tracks the outcome of a single download.
type DownloadResult struct {
	OID     string
	Content []byte
	Error   error
}

// DownloadAll downloads multiple blobs in parallel.
// Returns results for every object so callers can see all errors, not just the first.
func DownloadAll(resp *BatchResponse, maxConcurrent int) []DownloadResult {
	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}

	var results []DownloadResult
	var mu sync.Mutex
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for _, obj := range resp.Objects {
		if obj.Error != nil {
			mu.Lock()
			results = append(results, DownloadResult{
				OID:   obj.OID,
				Error: fmt.Errorf("server error %d: %s", obj.Error.Code, obj.Error.Message),
			})
			mu.Unlock()
			continue
		}

		if obj.Actions == nil || obj.Actions.Download == nil {
			mu.Lock()
			results = append(results, DownloadResult{
				OID:   obj.OID,
				Error: fmt.Errorf("no download action for OID %s", obj.OID),
			})
			mu.Unlock()
			continue
		}

		wg.Add(1)
		sem <- struct{}{}

		go func(obj BatchResponseObject) {
			defer wg.Done()
			defer func() { <-sem }()

			data, err := DownloadObject(obj.Actions.Download)

			mu.Lock()
			defer mu.Unlock()

			if err != nil {
				results = append(results, DownloadResult{
					OID:   obj.OID,
					Error: fmt.Errorf("download %s: %w", obj.OID, err),
				})
				return
			}
			results = append(results, DownloadResult{OID: obj.OID, Content: data})
		}(obj)
	}

	wg.Wait()
	return results
}

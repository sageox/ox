package lfs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/sageox/ox/internal/secretguard"
	"github.com/sageox/ox/internal/session/pipeline"
)

var currentSessionRules = secretguard.LatestRules

// ContentFiles lists the session content files eligible for LFS upload.
// These are the files that get uploaded to LFS blob storage and replaced
// with pointer files in the git commit.
//
// Derived from pipeline.LedgerContentFiles — the canonical source of
// truth for "what counts as a session artifact." Adding a new artifact
// there automatically makes it eligible for LFS upload; the two call
// sites cannot drift out of sync.
var ContentFiles = pipeline.LedgerContentFiles

// UploadSessionFiles uploads session content files to LFS and returns
// the filename->FileRef manifest for inclusion in meta.json.
//
// The caller provides the LFS client (credential resolution is caller's
// responsibility — CLI and daemon resolve credentials differently).
//
// Flow:
//  1. Read all content files from session dir
//  2. Compute SHA256 OIDs + sizes
//  3. Call LFS batch API to get upload actions
//  4. Upload all blobs in parallel
//  5. Return filename->FileRef map for meta.json
//
// The returned manifest is a filename->FileRef map (not UploadedRef) because it
// flows straight into meta.json merge logic that is FileRef-shaped. Its blobs
// ARE uploaded on a nil-error return, so callers wrap it in AssertUploadedManifest
// at the WritePointerFiles boundary — the one audited place upload is asserted.
func UploadSessionFiles(client *Client, sessionPath string, logger *slog.Logger) (map[string]FileRef, error) {
	return UploadSessionFilesContext(context.Background(), client, sessionPath, logger)
}

// UploadSessionFilesContext honors the caller's cancellation during batch setup
// and any Git credential refresh caused by a rejected PAT.
// A nonempty filenames selection restricts eligible ContentFiles to that set.
func UploadSessionFilesContext(ctx context.Context, client *Client, sessionPath string, logger *slog.Logger, filenames ...string) (map[string]FileRef, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if logger == nil {
		logger = slog.Default()
	}

	// read all content files that exist
	files := make(map[string][]byte)     // bareOID -> content
	fileRefs := make(map[string]FileRef) // filename -> ref
	var batchObjects []BatchObject

	for _, name := range ContentFiles {
		if len(filenames) > 0 && !slices.Contains(filenames, name) {
			continue
		}
		filePath := filepath.Join(sessionPath, name)

		// if file is already an LFS pointer, extract its ref directly —
		// don't re-upload the pointer text as content
		if IsPointerFile(filePath) {
			ref, err := ReadPointerFile(filePath)
			if err != nil {
				return nil, fmt.Errorf("read pointer %s: %w", name, err)
			}
			fileRefs[name] = ref
			continue
		}
		// Trace artifacts have a stricter cache-only path. Never upload an
		// accidental real trace file from the tracked session directory.
		if pipeline.IsTraceFile(name) {
			continue
		}

		content, err := os.ReadFile(filePath)
		if err != nil {
			if os.IsNotExist(err) {
				continue // skip files that don't exist
			}
			return nil, fmt.Errorf("read %s: %w", name, err)
		}

		ref := NewFileRef(content)
		fileRefs[name] = ref
		files[ref.BareOID()] = content
		batchObjects = append(batchObjects, BatchObject{
			OID:  ref.BareOID(),
			Size: ref.Size,
		})
	}

	if len(batchObjects) == 0 {
		return fileRefs, nil // nothing to upload
	}

	// Validate the same immutable buffers that UploadAll receives, before even
	// requesting upload actions. Import, daemon repair and CLI capture all use
	// this boundary; a worktree scan alone has a check/use race and can be skipped.

	proofs, err := prepareUploads(ctx, files)
	if err != nil {
		return nil, fmt.Errorf("session publication pending: %w", err)
	}

	logger.Info("uploading session to LFS", "path", sessionPath, "files", len(batchObjects))

	// request upload URLs from LFS batch API
	resp, err := client.BatchUploadContext(ctx, batchObjects)
	if err != nil {
		logger.Info("LFS batch API failed", "error", err, "path", sessionPath, "files", len(batchObjects))
		return nil, fmt.Errorf("LFS batch upload: %w", err)
	}

	// upload blobs in parallel (up to 4 concurrent)
	results := uploadAllGuarded(resp, proofs, 4)

	// collect all errors so devs can see everything that failed, and callers
	// can still match each one with errors.Is
	var uploadErrors []error
	for _, r := range results {
		if r.Error != nil {
			logger.Info("LFS blob upload failed", "oid", r.OID, "error", r.Error)
			uploadErrors = append(uploadErrors, fmt.Errorf("OID %s: %w", r.OID, r.Error))
		}
	}
	if len(uploadErrors) > 0 {
		return nil, fmt.Errorf("LFS upload failed (%d/%d files): %w",
			len(uploadErrors), len(results), errors.Join(uploadErrors...))
	}

	logger.Info("LFS upload complete", "path", sessionPath, "files", len(fileRefs))
	return fileRefs, nil
}

// FindPointerStubsWithMissingBlobs checks which content files in sessionPath are
// LFS pointer stubs whose backing blobs do NOT exist in the remote LFS store.
// Returns the filenames of files whose blobs are missing. Returns nil if all
// blobs exist or if no pointer stubs are present.
//
// Use this before committing pointer stubs to the ledger — committing stubs with
// missing remote blobs causes GitLab's pre-receive hook to reject the entire push,
// blocking all sessions until the bad commits are removed.
func FindPointerStubsWithMissingBlobs(client *Client, sessionPath string, logger *slog.Logger) []string {
	type pointerInfo struct {
		filename string
		obj      BatchObject
	}
	var toCheck []pointerInfo

	for _, name := range ContentFiles {
		filePath := filepath.Join(sessionPath, name)
		if !IsPointerFile(filePath) {
			continue
		}
		ref, err := ReadPointerFile(filePath)
		if err != nil {
			if logger != nil {
				logger.Debug("FindPointerStubsWithMissingBlobs: skip unreadable pointer", "file", name, "err", err)
			}
			continue
		}
		toCheck = append(toCheck, pointerInfo{filename: name, obj: BatchObject{OID: ref.BareOID(), Size: ref.Size}})
	}

	if len(toCheck) == 0 {
		return nil // no pointer stubs — nothing to verify
	}

	objects := make([]BatchObject, len(toCheck))
	for i, p := range toCheck {
		objects[i] = p.obj
	}

	resp, err := client.BatchDownload(objects)
	if err != nil {
		// can't verify — optimistically allow the commit rather than blocking
		if logger != nil {
			logger.Debug("FindPointerStubsWithMissingBlobs: batch check failed, assuming blobs exist", "err", err)
		}
		return nil
	}

	// Multiple artifact names may reference the same missing object. Report
	// every name so an optional trace cannot hide a missing ordinary artifact.
	oidToFiles := make(map[string][]string, len(toCheck))
	for _, p := range toCheck {
		oidToFiles[p.obj.OID] = append(oidToFiles[p.obj.OID], p.filename)
	}

	var missing []string
	for _, obj := range resp.Objects {
		if obj.Error != nil {
			missing = append(missing, oidToFiles[obj.OID]...)
		}
	}
	return missing
}

// EnsureSessionsGitignore ensures the sessions/.gitignore exists in the ledger.
// LFS pointer files and meta.json are committed to git; pointer files (~130 bytes)
// reference uploaded LFS objects by OID to prevent garbage collection.
// Overwrites legacy .gitignore that excluded content file extensions.
//
// It also excludes .needs-summary. That marker is machine-local scheduling
// state whose payload is ABSOLUTE local paths (cache_dir, raw_path under the
// writer's home directory), so its content can never agree between two
// machines — committing it leaks local usernames into a shared repo AND
// guarantees a perpetual merge conflict. Worse, the cloud summarizer deletes
// the marker when it finishes while a local writer modifies it, producing a
// modify/delete conflict that resolves in favor of the local modification and
// resurrects a marker the cloud already retired. Excluding it deletes the whole
// conflict class rather than merging it forever.
//
// It also excludes .recording.json for a stronger reason than tidiness. That
// marker is machine-local live-recording state (absolute paths, a local PID),
// and committing one into a git-tracked session directory arms a kill chain:
// the daemon's anti-entropy treats a stale .recording.json beside a missing
// raw.jsonl as a recovery opportunity and writes REAL transcript bytes to the
// git-tracked <ledger>/sessions/<name>/raw.jsonl — which breaks LFS linkage and
// makes the ledger reject every subsequent push, team-wide. Draft placeholders
// make that directory a live working area for the first time, so the marker
// only has to land there once. Excluding it removes the whole chain.
func EnsureSessionsGitignore(sessionsDir string) error {
	gitignorePath := filepath.Join(sessionsDir, ".gitignore")

	newContent := "# LFS pointer files and meta.json are committed to git.\n" +
		"# Content is stored in LFS; pointer files (~130 bytes) reference\n" +
		"# uploaded objects by OID to prevent garbage collection.\n" +
		"\n" +
		"# Machine-local summarization marker: holds absolute local paths and is\n" +
		"# deleted by the cloud summarizer, so it can never merge cleanly.\n" +
		".needs-summary\n" +
		"\n" +
		"# Machine-local recording state (absolute paths, local PID). Committing one\n" +
		"# into a tracked session dir lets daemon anti-entropy recover real transcript\n" +
		"# bytes onto the tracked raw.jsonl, breaking LFS linkage for the whole team.\n" +
		".recording.json\n"

	existing, _ := os.ReadFile(gitignorePath)
	if string(existing) == newContent {
		return nil // already up to date
	}

	return os.WriteFile(gitignorePath, []byte(newContent), 0644)
}

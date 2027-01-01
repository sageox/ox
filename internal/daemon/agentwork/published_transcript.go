package agentwork

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
)

// usePublishedTranscript replaces a cached raw.jsonl with the redacted version
// the Ledger already publishes for this recording. The cache keeps the capture
// as it was, so finalizing from it would summarize and re-publish what the
// redaction removed; the secret guard refuses what it recognizes, and then the
// session never gets its summary. The replaced copy is set aside in the cache.
//
// A cached transcript with more lines than the published one holds turns the
// Ledger lacks, and is left alone: the guard decides whether it can go out.
func (h *SessionFinalizeHandler) usePublishedTranscript(payload *SessionFinalizePayload) error {
	if h.skipLFS || h.projectRoot == "" || !isInLedgerCacheDir(payload.SessionDir, payload.LedgerPath) {
		return nil
	}
	name := filepath.Base(payload.SessionDir)
	publishedDir := filepath.Join(payload.LedgerPath, "sessions", name)
	// An unreadable or absent record is for the staging checks to judge.
	meta, err := lfs.ReadSessionMeta(publishedDir)
	if err != nil || meta.IsDraft() || len(meta.Redactions) == 0 {
		return nil
	}
	cachedRaw := filepath.Join(payload.SessionDir, artifactRaw)
	ref, ok := meta.Files[artifactRaw]
	if !ok || !ref.IsLFS() || ref.OID == "" || lfs.IsPointerFile(cachedRaw) || rawMatchesRef(cachedRaw, ref) {
		return nil
	}
	if id := session.ReadHeaderSessionID(cachedRaw); id != "" && id != meta.EffectiveSessionID() {
		return nil // another recording under the same name; staging refuses it
	}

	published, err := h.downloadLedgerObject(payload.LedgerPath, ref)
	if err != nil {
		return fmt.Errorf("read the published redacted transcript of %s: %w", name, err)
	}
	return fileutil.WithFileLockTimeout(h.rootContext(), cachedRaw, h.captureLockWait, func() error {
		cached, err := os.ReadFile(cachedRaw)
		if err != nil {
			return fmt.Errorf("read cached transcript: %w", err)
		}
		if bytes.Count(cached, []byte("\n")) > bytes.Count(published, []byte("\n")) {
			h.logger.Warn("cached transcript is longer than the redacted one in the Ledger; not replacing it", "session", name)
			return nil
		}
		aside := session.StaleRawName(cachedRaw, lfs.ComputeOID(cached))
		if err := fileutil.AtomicWriteBytes(aside, cached, 0o600); err != nil {
			return fmt.Errorf("set aside cached transcript: %w", err)
		}
		if err := fileutil.AtomicWriteBytes(cachedRaw, published, 0o600); err != nil {
			return fmt.Errorf("install published transcript: %w", err)
		}
		h.logger.Info("finalizing from the redacted transcript in the Ledger", "session", name, "kept", aside)
		return nil
	})
}

func (h *SessionFinalizeHandler) downloadLedgerObject(ledgerPath string, ref lfs.FileRef) ([]byte, error) {
	client, err := h.newLFSClient(h.rootContext(), ledgerPath, endpoint.GetForProject(h.projectRoot))
	if err != nil {
		return nil, err
	}
	resp, err := client.BatchDownloadContext(h.rootContext(), []lfs.BatchObject{{OID: ref.BareOID(), Size: ref.Size}})
	if err != nil {
		return nil, err
	}
	if len(resp.Objects) != 1 {
		return nil, fmt.Errorf("LFS batch returned %d objects, want 1", len(resp.Objects))
	}
	object := resp.Objects[0]
	if object.Error != nil {
		return nil, fmt.Errorf("LFS object %s: %s", ref.BareOID(), object.Error.Message)
	}
	if object.Actions == nil || object.Actions.Download == nil {
		return nil, errors.New("LFS batch returned no download action")
	}
	var content bytes.Buffer
	if err := lfs.DownloadToFileContext(h.rootContext(), object.Actions.Download, &content, true, ref.BareOID()); err != nil {
		return nil, err
	}
	return content.Bytes(), nil
}

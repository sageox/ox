package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/pipeline"
)

func init() {
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSessionUploadRetry,
		Name:        "session upload retry",
		Category:    "Sessions",
		FixLevel:    FixLevelAuto,
		Description: "Retries failed session uploads from cache to ledger",
		Run:         func(_ bool) checkResult { return checkSessionUploadRetry() },
	})
}

// orphanedSession represents a completed session in cache that never reached the ledger.
type orphanedSession struct {
	SessionName string
	CachePath   string             // full path to cache session dir
	Meta        *session.StoreMeta // from raw.jsonl header
	EntryCount  int                // footer count, or recovered valid turns after a crash
}

const (
	rawJSONLInitialScanBuffer = 1024 * 1024
	rawJSONLMaxLineBytes      = 10 * 1024 * 1024
)

// checkSessionUploadRetry finds sessions in cache that failed to upload and retries them.
func checkSessionUploadRetry() checkResult {
	const name = "session upload retry"

	gitRoot := findGitRoot()
	if gitRoot == "" {
		return SkippedCheck(name, "no git root", "")
	}

	if !config.IsInitialized(gitRoot) {
		return SkippedCheck(name, "not initialized", "")
	}

	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck(name, "no ledger", "")
	}

	orphans, err := findOrphanedSessions(gitRoot, ledgerPath)
	if err != nil {
		slog.Debug("session upload retry: scan error", "error", err)
		return SkippedCheck(name, "scan error", err.Error())
	}

	if len(orphans) == 0 {
		return PassedCheck(name, "no pending uploads")
	}

	// retry each orphaned session
	var succeeded, failed int
	for _, orphan := range orphans {
		if err := retrySessionUpload(gitRoot, ledgerPath, orphan); err != nil {
			slog.Warn("session upload retry failed", "session", orphan.SessionName, "error", err)
			failed++
		} else {
			// all files copied and committed to ledger — prune local cache; an
			// unfinished live stream keeps its files for the daemon to close,
			// and unpublished trace sidecars stay in the private cache.
			pruneRetriedSessionCache(orphan.CachePath, filepath.Join(ledgerPath, "sessions", orphan.SessionName))
			succeeded++
		}
	}

	if failed > 0 && succeeded == 0 {
		return WarningCheck(name,
			fmt.Sprintf("%d/%d retry failed", failed, len(orphans)),
			"check auth and network, then run ox doctor again")
	}

	if failed > 0 {
		return WarningCheck(name,
			fmt.Sprintf("retried %d, %d failed", succeeded, failed),
			"run ox doctor again to retry remaining")
	}

	return PassedCheck(name, fmt.Sprintf("retried %d session(s)", succeeded))
}

func pruneRetriedSessionCache(cacheDir, ledgerSessionDir string) {
	if hasUnpublishedTraces(cacheDir, ledgerSessionDir) {
		agentwork.PruneSessionCacheKeepTraces(slog.Default(), cacheDir)
		return
	}
	agentwork.PruneSessionCache(slog.Default(), cacheDir)
}

func hasUnpublishedTraces(cacheDir, ledgerSessionDir string) bool {
	present := false
	for _, name := range []string{pipeline.LedgerFileTraceSpans, pipeline.LedgerFileTraceEvents} {
		if _, err := os.Lstat(filepath.Join(cacheDir, name)); err == nil {
			present = true
			break
		}
	}
	if !present {
		return false
	}
	meta, err := lfs.ReadSessionMeta(ledgerSessionDir)
	if err != nil || meta == nil {
		return true
	}
	for _, name := range []string{pipeline.LedgerFileTraceSpans, pipeline.LedgerFileTraceEvents} {
		if _, err := os.Lstat(filepath.Join(cacheDir, name)); err != nil {
			continue
		}
		if _, ok := meta.Files[name]; !ok {
			return true
		}
	}
	return false
}

// findOrphanedSessions scans the session cache for completed sessions missing from the ledger.
func findOrphanedSessions(projectRoot, ledgerPath string) ([]orphanedSession, error) {
	projCfg, err := config.LoadProjectConfig(projectRoot)
	if err != nil {
		return nil, err
	}
	repoID := projCfg.RepoID
	if repoID == "" {
		repoID = "default"
	}
	contextPath := session.GetContextPath(repoID)
	if contextPath == "" {
		return nil, nil
	}

	cacheSessionsDir := filepath.Join(contextPath, "sessions")
	orphans, err := findOrphanedSessionsInDir(cacheSessionsDir, ledgerPath)
	if err != nil || config.GetSessionPublishing(projectRoot) != config.SessionPublishingManual {
		return orphans, err
	}
	return keepPublishedOrphans(ledgerPath, orphans), nil
}

// keepPublishedOrphans is the manual-mode filter on doctor's upload retry: it
// finishes publications already in the Ledger and never publishes a session
// that is only in the cache. That is 'ox session upload <name>', even when the
// hold that should keep the session here could not be written (GH #1093).
func keepPublishedOrphans(ledgerPath string, orphans []orphanedSession) []orphanedSession {
	var kept []orphanedSession
	for _, o := range orphans {
		meta, err := lfs.ReadSessionMeta(filepath.Join(ledgerPath, "sessions", o.SessionName))
		if err == nil && !meta.IsDraft() {
			kept = append(kept, o)
			continue
		}
		if holdErr := writeSessionHold(o.CachePath, session.HoldManualPublishing, "doctor_upload_retry"); holdErr != nil {
			slog.Warn("session upload retry: could not hold a cache-only session", "session", o.SessionName, "error", holdErr)
		}
		slog.Info("session upload retry: left for 'ox session upload' (session_publishing: manual)", "session", o.SessionName)
	}
	return kept
}

// findOrphanedSessionsInDir contains the filesystem scan after project path
// resolution. Keeping this as production code lets tests exercise the exact
// stale-recording and uploaded-session decisions used by doctor.
func findOrphanedSessionsInDir(cacheSessionsDir, ledgerPath string) ([]orphanedSession, error) {
	entries, err := os.ReadDir(cacheSessionsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read cache sessions: %w", err)
	}

	var orphans []orphanedSession
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		sessionName := entry.Name()
		sessionDir := filepath.Join(cacheSessionsDir, sessionName)

		// skip legacy subdirectories
		if sessionName == "raw" || sessionName == "events" {
			continue
		}

		// Held on this machine: not an orphan, never uploaded by doctor (GH #1093).
		// By name, so an unheld copy here cannot be published for a held one.
		if session.IsHeld(sessionDir) || session.IsHeldInLedger(ledgerPath, sessionName) {
			continue
		}

		// check if still recording (.recording.json present)
		recordingPath := filepath.Join(sessionDir, ".recording.json")
		if _, err := os.Stat(recordingPath); err == nil {
			// read recording state to check for StopIncomplete or staleness
			recData, readErr := os.ReadFile(recordingPath)
			if readErr != nil {
				continue // can't read, skip
			}
			var recState session.RecordingState
			if json.Unmarshal(recData, &recState) != nil {
				continue // corrupt, skip
			}
			// Held for ownership review. Reclaiming it below would delete the
			// marker that says so and publish the transcript. This scan runs on
			// every `ox doctor`, whose own quarantine notice sends users here.
			if recState.SourceRejected {
				continue
			}

			// determine if this recording is stale (older than threshold)
			isStale := !recState.StartedAt.IsZero() && time.Since(recState.StartedAt) > session.StaleRecordingThreshold

			if recState.StopIncomplete {
				// StopIncomplete: stop was attempted but session file was empty.
				slog.Info("clearing stop-incomplete recording for retry", "session", sessionName, "agent_id", recState.AgentID)
			} else if isStale {
				// stale recording with content — agent exited without calling stop.
				// clear recording state so session can be recovered.
				slog.Info("clearing stale recording for retry", "session", sessionName, "agent_id", recState.AgentID, "age", time.Since(recState.StartedAt))
			} else {
				continue // genuinely active recording, skip
			}

			recState.SessionPath = sessionDir
			// A matching pending upload already finalized this carrier before
			// writing its marker. Appending again would invalidate that binding.
			if session.PendingUploadID(sessionDir) == "" {
				rawPath := filepath.Join(sessionDir, ledgerFileRaw)
				stoppedAt := session.ResolveStoppedAt(recState.StoppedAt, rawPath, time.Now())
				// A reclaim-time timestamp cannot identify the trace spool EOF.
				// Preserve only trace boundaries captured while the source was live.
				if err := session.StampRawCarrier(rawPath, session.CarrierStamp{
					NativeSessions: recState.NativeSessions,
					StoppedAt:      stoppedAt,
					TraceCapture:   recState.Trace,
				}); err != nil && recState.Trace != nil {
					slog.Warn("trace recovery carrier not persisted", "session", sessionName, "error", err)
					continue
				}
			}
			// A manual-mode recording is held before its marker goes: this scan
			// runs on every `ox doctor` and would otherwise upload it below.
			if err := session.HoldRecordedManual(&recState, "doctor_upload_retry"); err != nil {
				continue
			}
			_ = os.Remove(recordingPath)
			// also clean up lock files
			lockFiles, _ := filepath.Glob(filepath.Join(sessionDir, "*.lock"))
			for _, lf := range lockFiles {
				_ = os.Remove(lf)
			}
		}

		if session.IsHeld(sessionDir) {
			continue // just held from its recorded mode
		}

		// skip if no raw.jsonl (corrupt/empty)
		rawPath := filepath.Join(sessionDir, ledgerFileRaw)
		if _, err := os.Stat(rawPath); os.IsNotExist(err) {
			continue
		}

		// Skip if already uploaded (meta.json exists in ledger), unless this
		// retry recorded that post-publication work is still pending.
		//
		// A DRAFT placeholder does not count as uploaded. It is a
		// meta.json-only marker published mid-recording (ADR-029) and carries
		// no turn data, so treating it as "already uploaded" would make this
		// orphan sweep skip the session permanently — and this check runs at
		// FixLevelAuto, so a session whose upload failed after a draft was
		// published would silently never be retried and its only copy would
		// rot in the cache until pruned.
		//
		// Fail-safe direction: an UNREADABLE ledger meta.json is treated as
		// "uploaded" (skip), matching the pre-draft behavior. Retrying an
		// upload we cannot classify risks clobbering a finalized session;
		// skipping it only defers recovery to a human running `ox doctor`.
		if moved, err := session.LeaveTakenName(sessionDir, ledgerPath); err != nil {
			slog.Warn("session upload retry: could not rename a session whose name is taken", "session", sessionName, "error", err)
			continue
		} else if moved != sessionDir {
			slog.Info("session upload retry: name was taken by another session", "session", sessionName, "renamed_to", filepath.Base(moved))
			sessionDir, sessionName = moved, filepath.Base(moved)
			rawPath = filepath.Join(sessionDir, ledgerFileRaw)
		}
		ledgerSessionDir := filepath.Join(ledgerPath, "sessions", sessionName)
		if _, err := os.Stat(filepath.Join(ledgerSessionDir, "meta.json")); err == nil {
			ledgerMeta, metaErr := lfs.ReadSessionMeta(ledgerSessionDir)
			_, pendingErr := os.Stat(filepath.Join(sessionDir, session.UploadRetryPendingFile))
			pendingRetry := pendingErr == nil
			if metaErr != nil || (!ledgerMeta.IsDraft() && !pendingRetry) {
				continue
			}
		}

		// parse header metadata
		meta, entryCount, err := readCacheSessionMeta(rawPath)
		if err != nil {
			slog.Debug("skip orphan: bad header", "session", sessionName, "error", err)
			continue
		}

		orphans = append(orphans, orphanedSession{
			SessionName: sessionName,
			CachePath:   sessionDir,
			Meta:        meta,
			EntryCount:  entryCount,
		})
	}

	return orphans, nil
}

// readCacheSessionMeta reads durable metadata and counts recoverable entries
// from raw.jsonl. A clean stop writes a footer with entry_count, but a crashed
// process may leave a perfectly usable stream without one. In that case the
// valid entry lines are authoritative; treating the missing footer as zero
// made doctor discard the only copy instead of recovering it.
func readCacheSessionMeta(rawPath string) (*session.StoreMeta, int, error) {
	f, err := os.Open(rawPath)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("failed to stat file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("not a regular file: %s", rawPath)
	}

	scanner := newRawJSONLScanner(f)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return nil, 0, fmt.Errorf("read header: %w", err)
		}
		return nil, 0, fmt.Errorf("empty file")
	}

	var header map[string]any
	if err := json.Unmarshal(scanner.Bytes(), &header); err != nil {
		return nil, 0, fmt.Errorf("parse header: %w", err)
	}
	metaMap, ok := rawHeaderMetadata(header)
	if !ok {
		return nil, 0, fmt.Errorf("no metadata in header")
	}
	meta := session.ParseStoreMeta(metaMap)

	entryCount := 0
	footerCount := -1
	for scanner.Scan() {
		var line map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			// Crash recovery follows ReadSessionFromPath semantics: an incomplete
			// trailing append must not hide the valid turns already fsynced.
			continue
		}
		if line["type"] == "footer" {
			carrier := session.ParseStoreMeta(line)
			if carrier.TraceCapture != nil {
				meta.TraceCapture = carrier.TraceCapture
			}
			if carrier.NativeSessions != nil {
				meta.NativeSessions = carrier.NativeSessions
			}
			if carrier.StoppedAt != nil {
				meta.StoppedAt = carrier.StoppedAt
			}
		}
		if v, ok := line["entry_count"].(float64); ok && v >= 0 {
			footerCount = int(v)
			continue
		}
		if entryType, _ := line["type"].(string); entryType != "" && entryType != "footer" && entryType != "header" {
			entryCount++
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, 0, fmt.Errorf("read session: %w", err)
	}
	if footerCount > entryCount {
		entryCount = footerCount
	}
	return meta, entryCount, nil
}

// resolveOrphanSessionID picks the durable ses_ ID for a retried orphan
// upload. Precedence, via the shared session.ResolveOrMintSessionID
// resolver: a preserved meta.json ID (a prior retry attempt already wrote
// meta.json to sessionDir before crashing on push) beats the ID already
// carried in the orphan's raw.jsonl header (orphan.Meta.SessionID, parsed
// by findOrphanedSessions); a fresh ID is minted only when neither exists
// (legacy recordings with no session_id anywhere).
//
// This must never be bypassed in favor of an inline mint: doing so is
// exactly the bug this function fixes (ox-5n8e) — every retry of a still-
// failing orphan silently rotated to a brand new SessionID because the
// header-carried one was never consulted, so a later successful push could
// commit a different ID than a locally stranded prior attempt, producing
// two meta.json states for the same session.
//
// Non-NotExist meta.json read errors are fatal — see PreservedSessionID doc.
func resolveOrphanSessionID(sessionDir string, orphan orphanedSession, draftPreservedID string) (string, error) {
	preservedID, err := lfs.PreservedSessionID(sessionDir)
	if err != nil {
		return "", fmt.Errorf("preserve existing SessionID: %w", err)
	}
	// A draft placeholder that was just purged held the id; the file it lived in
	// is gone by now, so the caller had to read it beforehand and hand it in.
	//
	// It slots in at PRESERVED precedence, not below the raw-header carrier, and
	// that ordering is deliberate: ResolveSessionID's contract is
	// preserved-beats-start-minted because preserved means "already written to
	// meta.json", and a draft's meta.json has additionally been PUSHED — it is
	// the id teammates' /c/ links and any commit trailers already reference.
	// The header id is start-minted. On the rare occasion they disagree, the
	// published one is the one that must survive.
	if preservedID == "" {
		preservedID = draftPreservedID
	}
	return session.ResolveOrMintSessionID(preservedID, orphanUploadIdentity(orphan)), nil
}

func orphanUploadIdentity(orphan orphanedSession) string {
	if orphan.CachePath != "" {
		if id := session.PendingUploadID(orphan.CachePath); id != "" {
			return id
		}
		if id := session.ReadHeaderSessionID(filepath.Join(orphan.CachePath, ledgerFileRaw)); id != "" {
			return id
		}
	}
	if orphan.Meta != nil {
		return orphan.Meta.SessionID
	}
	return ""
}

// retrySessionUpload copies session files from cache to ledger, uploads to LFS,
// writes meta.json, and commits+pushes. This is the recovery path for sessions
// where phase 2 (ledger upload) failed during session stop. The cache always has
// the authoritative copy; raw.jsonl is the critical file from which all others
// can be regenerated.
func retrySessionUpload(projectRoot, ledgerPath string, orphan orphanedSession) error {
	return retrySessionUploadWithEffects(projectRoot, ledgerPath, orphan, productionSessionUploadEffects())
}

func retrySessionUploadWithEffects(projectRoot, ledgerPath string, orphan orphanedSession, effects sessionUploadEffects) error {
	// guard: never upload a session with zero substantive entries
	if orphan.EntryCount == 0 {
		slog.Info("skipping retry upload: zero entries", "session", orphan.SessionName)
		return nil
	}
	// the publication boundary (C3): a session deleted on SageOx while it
	// streamed is never published, by doctor or by 'ox session upload'
	if err := refuseDeletedOnServer(orphan.CachePath); err != nil {
		return err
	}

	sessionsDir := filepath.Join(ledgerPath, "sessions")
	sessionDir := filepath.Join(sessionsDir, orphan.SessionName)

	// Validate BEFORE mutating the ledger. Purging first and then bailing on a
	// corrupt raw.jsonl would leave a staged deletion in the shared index that
	// nothing commits — and the next unrelated bare `git commit` sweeps it up
	// under the wrong message.
	rawSrc := filepath.Join(orphan.CachePath, ledgerFileRaw)
	if err := validateRawJSONLHeader(rawSrc); err != nil {
		return fmt.Errorf("%s validation failed (skipping corrupt session): %w", ledgerFileRaw, err)
	}
	if err := session.CheckFinalizedLedgerSessionDestination(sessionDir, orphan.SessionName, orphanUploadIdentity(orphan)); err != nil {
		return err
	}

	traceCache, traceMeta := prepareRetryTraces(ledgerPath, orphan)

	// Supersede a draft placeholder if one was published before the agent died,
	// capturing its ses_ id first — the draft meta.json is a durable carrier of
	// that id, and for a recording whose raw.jsonl header predates the SessionID
	// field it is the ONLY carrier. Losing it here mints a fresh id and 404s a
	// /c/ link already published in a PR body.
	sessionID, err := resolveOrphanSessionID(sessionDir, orphan, "")
	if err != nil {
		return fmt.Errorf("classify existing ledger meta for %s: %w", orphan.SessionName, err)
	}
	// Keep retry ownership and identity in the authoritative cache before
	// replacing draft metadata or writing any finalized Ledger content.
	if err := session.WriteUploadRetryPending(orphan.CachePath, sessionID); err != nil {
		return fmt.Errorf("record pending session upload retry: %w", err)
	}
	if _, _, err := supersedeDraftForFinalize(ledgerPath, orphan.SessionName); err != nil {
		return fmt.Errorf("supersede draft for %s: %w", orphan.SessionName, err)
	}

	if err := os.MkdirAll(sessionDir, 0755); err != nil {
		return fmt.Errorf("create session dir: %w", err)
	}

	// raw.jsonl is the critical source of truth — copy it first and fail fast if missing.
	// All other artifacts can be regenerated from raw.jsonl.
	rawDst := filepath.Join(sessionDir, ledgerFileRaw)
	if err := copyFile(rawSrc, rawDst); err != nil {
		return fmt.Errorf("copy %s (critical): %w", ledgerFileRaw, err)
	}

	// copy secondary artifacts (best-effort — skip missing files, don't abort on failure).
	// Every content file the upload knows, not a hand-kept subset: the cache is
	// pruned after a successful retry, and a file left out of this copy (as
	// context-trace.jsonl once was) is lost with it. Traces go through
	// prepareRetryTraces.
	for _, name := range retrySecondaryFiles() {
		src := filepath.Join(orphan.CachePath, name)
		dst := filepath.Join(sessionDir, name)
		if err := copyFile(src, dst); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			slog.Warn("skip secondary artifact in retry", "file", name, "error", err)
			continue
		}
	}

	// Redaction records need durable metadata before the upload. The later
	// read-modify-write preserves that audit when it installs the uploaded refs.
	if _, err := writeRetryUploadMeta(sessionDir, projectRoot, orphan, sessionID, nil); err != nil {
		return err
	}
	if err := prepareSessionUpload(context.Background(), ledgerPath, orphan.SessionName); err != nil {
		return fmt.Errorf("prepare session upload: %w", err)
	}

	// upload to LFS
	fileRefs, err := effects.uploadLFS(projectRoot, sessionDir)
	if err != nil {
		return fmt.Errorf("LFS upload: %w", err)
	}

	if traceMeta != nil && effects.uploadTraces != nil {
		traceRefs, traceErr := effects.uploadTraces(projectRoot, traceCache, sessionDir)
		if traceErr != nil {
			slog.Warn("trace retry upload skipped", "error", traceErr)
		}
		if traceErr == nil && len(traceRefs) == 2 {
			if fileRefs == nil {
				fileRefs = make(map[string]lfs.FileRef)
			}
			for name, ref := range traceRefs {
				fileRefs[name] = ref
			}
		} else {
			traceMeta = nil
		}
	} else {
		traceMeta = nil
	}

	meta, err := writeRetryUploadMeta(sessionDir, projectRoot, orphan, sessionID, fileRefs)
	if err != nil {
		return err
	}

	if traceMeta != nil {
		if err := lfs.MutateSessionMeta(context.Background(), sessionDir, func(current *lfs.SessionMeta) (*lfs.SessionMeta, error) {
			current.Trace = traceMeta
			meta = current
			return current, nil
		}); err != nil {
			return fmt.Errorf("write trace retry metadata: %w", err)
		}
	}

	// ensure .gitignore
	if err := ensureSessionsGitignore(sessionsDir); err != nil {
		return fmt.Errorf("ensure .gitignore: %w", err)
	}

	// stage summary.json alongside meta.json if it was copied (small file, git-tracked, not LFS)
	summaryPath := filepath.Join(sessionDir, "summary.json")
	hasSummary := false
	if _, err := os.Stat(summaryPath); err == nil {
		hasSummary = true
	}

	store, err := session.NewStore(ledgerPath)
	if err != nil {
		return fmt.Errorf("open session recovery store: %w", err)
	}
	recoveryCacheDir, err := store.PreserveSessionCache(sessionDir, orphan.CachePath)
	if err != nil {
		return err
	}

	// AssertUploaded: uploadLFS succeeded above. Keep the source cache for retry,
	// and publish the pointers with metadata in the first commit so GitLab GC
	// cannot run between a raw-content push and a later pointer rewrite.
	if _, err := lfs.WritePointerFiles(sessionDir, lfs.AssertUploadedManifest(meta.Files)); err != nil {
		return fmt.Errorf("write LFS pointer files: %w", err)
	}

	// commit and push (pointers, meta.json, and optional summary.json)
	if err := commitUploadedSession(sessionDir, orphan.CachePath, true, meta, func() error {
		return effects.commitRetry(ledgerPath, orphan.SessionName, hasSummary)
	}); err != nil {
		return fmt.Errorf("commit and push: %w", err)
	}
	if err := nameTakenDuringPush(sessionDir, sessionID); err != nil {
		return err
	}
	// Register the original URL after publication. Keep retry state in the cache:
	// editing metadata after push makes session wait report an unpushed recording.
	if _, notified := effects.notifyUploaded(projectRoot, meta, orphan.SessionName); !notified {
		return fmt.Errorf("lifecycle notification failed for %s; session uploaded and recovery retained", orphan.SessionName)
	}
	if recoveryCacheDir != "" {
		if err := os.RemoveAll(recoveryCacheDir); err != nil {
			slog.Debug("prune session recovery copy", "dir", recoveryCacheDir, "error", err)
		}
	}

	return nil
}

// retrySecondaryFiles lists the artifacts a retry copies from the cache after
// raw.jsonl: every committed content file except raw.jsonl and the traces,
// plus summary.json, which is git-stored.
func retrySecondaryFiles() []string {
	names := []string{"summary.json"}
	for _, name := range pipeline.LedgerContentFiles {
		if name != ledgerFileRaw && !pipeline.IsTraceFile(name) {
			names = append(names, name)
		}
	}
	return names
}

// writeRetryUploadMeta records a retry-upload's results into meta.json,
// updating only the fields this path owns and preserving everything else.
//
// Uses WriteSessionMetaOnly semantics (via MutateSessionMeta); the caller
// prepares pointers only after the upload and metadata write succeed.
//
// # Why read-modify-write and not a fresh builder (GH #710)
//
// This used to rebuild meta.json from sessionMetaBase(...).Build(), which
// never sets summary_status, validation_error or summary_attempts. All
// three are `omitempty`, so they did not merely go stale — they vanished
// from the file. `ox doctor: auto-commit ledger changes` then committed
// the stripped version while origin still carried the fields, and both
// sides had edited the same lines. That is the exact conflict hunk the
// #710 reporter pasted, reproducing on the same 6 files on every single
// rebase until their ledger could no longer push at all.
//
// The same applies to redactions (an audit record), produced_commits,
// produced_plans, linked_prs, linked_issues and linkage_status.
func writeRetryUploadMeta(
	sessionDir, projectRoot string,
	orphan orphanedSession,
	sessionID string,
	fileRefs map[string]lfs.FileRef,
) (*lfs.SessionMeta, error) {
	// Meta carries the raw.jsonl header fields this function reads.
	// findOrphanedSessions never produces a nil one, but the guard belongs
	// here rather than at the top of retrySessionUpload: an earlier check
	// would preempt the more specific "raw.jsonl validation failed"
	// diagnostic for a corrupt session, which is the case that actually
	// produces a nil Meta.
	if orphan.Meta == nil {
		return nil, fmt.Errorf("session %s has no header metadata; cannot rebuild meta.json", orphan.SessionName)
	}

	var meta *lfs.SessionMeta
	if err := lfs.MutateSessionMeta(context.Background(), sessionDir, func(current *lfs.SessionMeta) (*lfs.SessionMeta, error) {
		next := current
		if next == nil {
			// first write for this session — nothing on disk to preserve.
			next = sessionMetaBase(orphan.SessionName, orphan.Meta.Username,
				orphan.Meta.AgentID, orphan.Meta.AgentType, orphan.Meta.CreatedAt,
				projectRoot, sessionID).Build()
		} else {
			// identity fields are backfilled only when absent: a value
			// already on disk was resolved when more context was available
			// than a doctor sweep has.
			if next.UserID == "" {
				next.UserID = auth.GetUserID(endpoint.GetForProject(projectRoot))
			}
			if next.RepoID == "" {
				next.RepoID = getRepoIDOrDefault(projectRoot)
			}
		}
		// sessionID is already resolved by resolveOrphanSessionID, which
		// prefers a preserved meta.json id over minting a new one — so it
		// is authoritative and never rotates across retries.
		next.SessionID = sessionID
		if orphan.Meta.ContinuedFromSessionID != "" {
			next.ContinuedFromSessionID = orphan.Meta.ContinuedFromSessionID
		}

		// fields this retry actually owns
		next.Model = orphan.Meta.Model
		next.EntryCount = orphan.EntryCount
		// A nil manifest is the pre-upload metadata pass. Retain the prior
		// uploaded refs until a successful upload supplies their replacement.
		if fileRefs != nil {
			next.Files = fileRefs
		}
		// preserve-if-set: don't stomp a real terminal stop reason with the
		// generic "recovered" just because doctor re-uploaded the content.
		if next.StopReason == "" {
			next.StopReason = session.StopReasonRecovered
		}

		meta = next
		return next, nil
	}); err != nil {
		return nil, fmt.Errorf("write meta.json: %w", err)
	}
	return meta, nil
}

// validateRawJSONLHeader checks that raw.jsonl has a valid header line with a metadata key.
// This catches truncated or corrupted files before we waste time uploading them.
func validateRawJSONLHeader(rawPath string) error {
	f, err := os.Open(rawPath)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", rawPath)
	}

	scanner := newRawJSONLScanner(f)

	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return fmt.Errorf("read header: %w", err)
		}
		return fmt.Errorf("empty file")
	}

	var header map[string]any
	if err := json.Unmarshal(scanner.Bytes(), &header); err != nil {
		return fmt.Errorf("invalid JSON on first line: %w", err)
	}

	if _, ok := rawHeaderMetadata(header); !ok {
		return fmt.Errorf("first line missing 'metadata' key (not a valid session header)")
	}

	return nil
}

// rawHeaderMetadata returns a raw.jsonl header's metadata in either format the
// session reader accepts: {"type":"header","metadata":{...}} from recording,
// or {"_meta":{...}}, which daemon recovery writes when it rebuilds a header.
func rawHeaderMetadata(header map[string]any) (map[string]any, bool) {
	if m, ok := header["metadata"].(map[string]any); ok {
		return m, true
	}
	m, ok := header["_meta"].(map[string]any)
	return m, ok
}

func newRawJSONLScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, rawJSONLInitialScanBuffer), rawJSONLMaxLineBytes)
	return scanner
}

// copyFile copies a file from src to dst.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	info, err := in.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", src)
	}

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}

	return out.Sync()
}

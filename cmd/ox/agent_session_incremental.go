package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/doctor"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/livesession"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/sageox/ox/internal/version"
	"github.com/sageox/ox/pkg/adapterruntime"
)

// writeRawHeader writes the metadata header line to raw.jsonl so that
// incremental hooks can append entries after it. Called at session start.
func writeRawHeader(projectRoot string, state *session.RecordingState) error {
	return writeRawHeaderWithAttribution(projectRoot, state, nil)
}

// Cursor prepares attribution before prompt admission's lock: resolving the
// local Git identity can run a subprocess, while header publication must stay
// within the native prompt hook's short deadline.
func writeRawHeaderWithAttribution(projectRoot string, state *session.RecordingState, attribution *identity.Attribution) error {
	if state.SessionPath == "" {
		return fmt.Errorf("session path is empty")
	}
	if err := session.CheckNativeSourceBinding(state); err != nil {
		return err
	}

	rawPath := filepath.Join(state.SessionPath, "raw.jsonl")

	projectEndpoint := endpoint.GetForProject(projectRoot)
	repoID := getRepoIDOrDefault(projectRoot)
	username := ""
	if attribution != nil {
		username = attribution.DisplayName
	} else {
		username = identity.AttributionDisplayName(projectEndpoint, config.GetDisplayName())
	}

	agentTypeForMeta := adapters.CanonicalAdapterName(state.AgentType)
	if agentTypeForMeta == "" {
		agentTypeForMeta = adapters.CanonicalAdapterName(state.AdapterName)
	}

	meta := &session.StoreMeta{
		Version:                "1.0",
		CreatedAt:              state.StartedAt,
		AgentID:                state.AgentID,
		SessionID:              state.SessionID,
		ContinuedFromSessionID: state.ContinuedFromSessionID,
		AgentType:              agentTypeForMeta,
		Model:                  state.Model,
		Username:               username,
		RepoID:                 repoID,
		OxVersion:              version.Version,
		NativeSessions:         state.NativeSessions,
		TraceCapture:           state.Trace,
	}

	// Cursor's supported JSONL export has no model/version metadata. Its
	// external ReadMetadata only parses the source and returns empty fields;
	// spawning it here can exceed prompt admission's deadline for no metadata.
	// Cursor startup already validates its native source before publication.
	if state.SessionFile != "" && adapters.CanonicalAdapterName(state.AdapterName) != "cursor" {
		adapter, err := adapters.GetAdapter(state.AdapterName)
		if err == nil {
			if sessionMeta, _ := adapter.ReadMetadata(state.SessionFile); sessionMeta != nil {
				meta.AgentVersion = sessionMeta.AgentVersion
				if sessionMeta.Model != "" {
					meta.Model = sessionMeta.Model
				}
			}
		}
	}

	header := map[string]any{
		"type":     "header",
		"metadata": meta,
	}

	if err := os.MkdirAll(filepath.Dir(rawPath), 0755); err != nil {
		return fmt.Errorf("create raw.jsonl dir: %w", err)
	}

	// route the header through the RawWriter chokepoint so every byte in
	// raw.jsonl — including this metadata line — passes the redaction
	// stack. Truncate because the header is always the first line written
	// at session start.
	w, err := session.NewRawWriterTruncate(rawPath, projectRoot)
	if err != nil {
		return fmt.Errorf("open raw.jsonl: %w", err)
	}
	if err := w.WriteRaw(header); err != nil {
		_ = w.Close()
		return fmt.Errorf("write raw.jsonl header: %w", err)
	}
	if err := w.CloseAndSync(); err != nil {
		return fmt.Errorf("sync raw.jsonl header: %w", err)
	}

	// real-time streaming: spool exactly the header bytes just written. Local
	// only and best-effort; it can never fail the start.
	if liveHeader, readErr := os.ReadFile(rawPath); readErr == nil {
		liveSessionBegin(projectRoot, state, liveHeader)
	}

	return nil
}

// finalRecordWait bounds how long a final drain waits for Claude Code to
// finish writing the transcript's last record. Claude Code can fire Stop
// before its final answer is fully on disk, and a final drain is the last
// read: TailJSONL leaves an unterminated record unread, so it would be lost.
// A record flushes in milliseconds, so 2 s is generous for a live writer while
// keeping stop prompt when the agent died mid-write and it never completes.
const finalRecordWait = 2 * time.Second

// awaitFinalTranscriptRecord gives a final drain of sourceFile up to
// finalRecordWait for its last record to complete. It does not wait for
// records the agent has not started: no read can see those.
func awaitFinalTranscriptRecord(agentID, sourceFile string) {
	if sourceFile == "" {
		return
	}
	start := time.Now()
	if !adapterruntime.WaitForCompleteRecord(context.Background(), sourceFile, finalRecordWait) {
		slog.Warn("final drain: transcript still ends mid-record; that record is left unread", "agent_id", agentID, "source", sourceFile, "waited_ms", time.Since(start).Milliseconds())
	}
}

// finalizeIncrementalSession completes a session that was incrementally recorded
// by hooks. Does a final drain from the source file, then generates events,
// and summary artifacts from the already-written raw.jsonl.
func finalizeIncrementalSession(projectRoot string, state *session.RecordingState, rawPath string, adapter adapters.Adapter, result *agentSessionResult) (*agentSessionResult, error) {
	if err := session.CheckNativeSourceBinding(state); err != nil {
		return nil, err
	}
	if state.AdapterName == "cursor" {
		reader, ok := adapter.(adapters.IncrementalReader)
		if !ok {
			return nil, fmt.Errorf("adapter-missing: Cursor incremental reader is unavailable")
		}
		// The stop path owns these in-memory values. Its best-effort marker
		// checkpoint may have failed, while FinalizeCursorCapture necessarily
		// reloads the older marker to advance Cursor's durable source cursor.
		// Keep the authoritative stop boundary across that refresh.
		stopTrace := state.Trace
		stopRequestedAt := state.StoppedAt
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		latest, finalBatch, err := session.FinalizeCursorCapture(context.Background(), projectRoot, state.SessionPath, home, reader)
		// the final drain's bytes are committed even when finalization must wait
		// for Cursor's export, and no later drain reads them again (C8); the
		// step declares and logs a batch the stream could not take
		_ = liveSessionSpool(projectRoot, state, finalBatch)
		if err != nil {
			return nil, err
		}
		latest.Trace = stopTrace
		latest.StoppedAt = stopRequestedAt
		state = latest
	}
	// final drain: read any remaining entries since last hook
	if reader, ok := adapter.(adapters.IncrementalReader); ok && state.SessionFile != "" && state.AdapterName != "cursor" {
		// use StartOffset as minimum read position to skip pre-session content
		readOffset := state.SourceOffset
		if state.StartOffset > 0 && readOffset < state.StartOffset {
			readOffset = state.StartOffset
		}

		// diagnostic: log source file state for debugging truncation issues
		if fi, statErr := os.Stat(state.SessionFile); statErr == nil {
			slog.Info("finalize: final drain", "source", state.SessionFile, "file_size", fi.Size(), "read_offset", readOffset, "start_offset", state.StartOffset)
		}

		if state.AdapterName == "claude-code" {
			awaitFinalTranscriptRecord(state.AgentID, state.SessionFile)
		}

		// A native transcript or workspace that no longer exists cannot be
		// drained or rechecked, but raw.jsonl was ownership-checked batch by
		// batch as it was written. Finalize that capture rather than fail
		// every stop and recover on a source that will never come back.
		skipDrain := false
		if state.AdapterName == "claude-code" {
			if _, snapshotErr := claudesource.Snapshot(state.SessionFile); errors.Is(snapshotErr, fs.ErrNotExist) {
				slog.Warn("finalize: native session is gone; finalizing the captured recording", "source", state.SessionFile)
				skipDrain = true
			} else if snapshotErr != nil {
				return nil, fmt.Errorf("stat native session before final drain: %w", snapshotErr)
			}
		}
		// A transcript that changes while the drain reads it defers the batch
		// (session.ErrCaptureDeferred): nothing was written and the cursor did
		// not move. An agent's last writes settle within moments of a stop, so
		// the drain reads again, finalDrainAttempts times in all, waiting
		// finalDrainBackoff longer before each retry: about 0.6s past the first
		// try, short enough that a stop stays responsive. Still unsettled, the
		// stop fails and the recording stays: a stop persists no StoppedAt, so
		// recovery drains the tail (a hook that persisted one set
		// FinalDrainPending with it unless its own drain finished).
		from, err := finalDrainStart(state, rawPath, readOffset, skipDrain)
		if err != nil {
			return nil, err
		}
		for attempt := 1; ; attempt++ {
			err := drainFinalTail(projectRoot, state, rawPath, reader, from, skipDrain)
			if err == nil {
				break
			}
			if !errors.Is(err, session.ErrCaptureDeferred) || attempt == finalDrainAttempts {
				// a drain that did not finish leaves the recording as it found it
				revertPauseClose(state)
				return nil, err
			}
			slog.Info("finalize: final drain deferred; reading again", "attempt", attempt, "error", err)
			time.Sleep(time.Duration(attempt) * finalDrainBackoff)
		}
	}

	// Cursor already masks its native capture. Other adapters keep paused
	// entries locally, so mask the raw file itself before deriving or publishing
	// anything from it (not just the in-memory summary input).
	if state.AdapterName != "cursor" {
		if err := maskCachedRecordingForPublication(rawPath, projectRoot, state); err != nil {
			return nil, err
		}
	}

	// The header was written at start, before any /clear or resume could add
	// a native session id and before the stop time existed. Append both now
	// as the footer so the ledger copy of raw.jsonl is self-describing on its
	// own (a daemon retry of this upload has no .recording.json to consult).
	// Appended rather than rewritten: a parallel PostToolUse hook may still
	// hold the file open. Best-effort: meta.json gets the same values from
	// state regardless.
	stoppedAt := session.ResolveStoppedAt(state.StoppedAt, rawPath, time.Now())
	if err := session.StampRawCarrier(rawPath, session.CarrierStamp{
		NativeSessions: state.NativeSessions,
		TraceCapture:   state.Trace,
		StoppedAt:      stoppedAt,
	}); err != nil {
		slog.Warn("finalize: could not stamp raw.jsonl carrier", "session", state.SessionPath, "error", err)
	}

	// read back the completed raw.jsonl to generate artifacts
	storedSession, err := session.ReadSessionFromPath(rawPath)
	if err != nil {
		return nil, fmt.Errorf("read incremental raw.jsonl: %w", err)
	}

	result.RawPath = rawPath
	result.EntryCount = len(storedSession.Entries)

	if result.EntryCount == 0 {
		// no close runs below, yet a refused batch may already have set the
		// flag (a first batch that is not a JSON line keeps no entry), and the
		// stream may still withhold one: settle the notice here too
		collectLiveSecretWithheldNotices(result, state)
		return result, nil
	}

	// Deterministic knowledge-flow tagging (epic ox-bcgb, tier 1): tag the turns
	// where the agent consulted SageOx knowledge — reads of ledger/team-context
	// files, and `ox` retrieval commands. Strictly best-effort against the LOCAL
	// raw.jsonl (real content, per the cache-only rule); it appends to the
	// session's context-trace and NEVER affects the recording result.
	tagSessionConsults(projectRoot, state.SessionPath, rawPath)

	// reconstruct session entries from stored raw for event generation and summary
	sessionEntries := make([]session.Entry, 0, len(storedSession.Entries))
	for _, rawMap := range storedSession.Entries {
		entry := session.Entry{}
		if ts, ok := rawMap["timestamp"]; ok {
			if tsStr, ok := ts.(string); ok {
				if parsed, valid := session.ParseTimestamp(tsStr); valid {
					entry.Timestamp = parsed
				}
			}
		}
		if content, ok := rawMap["content"].(string); ok {
			entry.Content = content
		}
		if entryType, ok := rawMap["type"].(string); ok {
			entry.Type = session.SessionEntryType(entryType)
		}
		if toolName, ok := rawMap["tool_name"].(string); ok {
			entry.ToolName = toolName
		}
		if toolInput, ok := rawMap["tool_input"].(string); ok {
			entry.ToolInput = toolInput
		}
		if toolOutput, ok := rawMap["tool_output"].(string); ok {
			entry.ToolOutput = toolOutput
		}
		if callID, ok := rawMap["call_id"].(string); ok {
			entry.CallID = callID
		}
		if isError, ok := rawMap["is_error"].(bool); ok {
			entry.IsError = isError
		}
		sessionEntries = append(sessionEntries, entry)
	}

	// extract metadata from header and adapter
	if storedSession.Meta != nil {
		if storedSession.Meta.AgentVersion != "" {
			result.AgentVersion = storedSession.Meta.AgentVersion
		}
		if storedSession.Meta.Model != "" {
			result.Model = storedSession.Meta.Model
		}
	}
	sessionMeta, _ := adapter.ReadMetadata(state.SessionFile)
	if sessionMeta != nil {
		if sessionMeta.AgentVersion != "" {
			result.AgentVersion = sessionMeta.AgentVersion
		}
		if sessionMeta.Model != "" {
			result.Model = sessionMeta.Model
		}
	}
	if result.Model == "" && state.Model != "" {
		result.Model = state.Model
	}

	sessionName := session.GetSessionName(state.SessionPath)
	result.SessionName = sessionName

	// generate summary
	localSummary := session.LocalSummary(sessionEntries)
	summaryResp := &session.SummarizeResponse{
		Summary: localSummary,
	}
	result.Summary = publishableSummary(localSummary)

	// real-time streaming: the final drain above is spooled, so finish the live
	// stream now, before the v1 upload below may prune this cache dir. Bounded by
	// livesession.CloseBudget; a held (manual) session is deleted from the server
	// instead, since nothing about it may leave the machine (C1).
	liveFin := liveSessionFinish(projectRoot, state, func() string {
		return liveCloseSummary(state, storedSession.Entries)
	}, livesession.CloseBudget)

	ledgerPath, ledgerErr := resolveLedgerPath()
	if ledgerErr == nil {
		result.LedgerSessionDir = filepath.Join(ledgerPath, "sessions", sessionName)
	}

	// A held session gets its hold before anything the daemon reacts to, and
	// no summary prompt: push-summary publishes (GH #1093). If the hold cannot
	// be recorded, the stop fails and the recording state is kept. A session
	// deleted on SageOx while it streamed (the close above may be what learned
	// it) is held the same way, for its own reason.
	sessionCacheDir := filepath.Dir(result.RawPath)
	deletedOnServer := liveDeletedOnServer(state.SessionPath)
	// after the close above, which may be what withheld a batch
	collectLiveSecretWithheldNotices(result, state)
	held := stopHoldsSession(projectRoot, state)
	switch {
	case deletedOnServer:
		if err := holdDeletedOnServer(result, state.SessionPath, "session_stop"); err != nil {
			return nil, err
		}
	case held:
		if err := holdStoppedSession(result, state, sessionCacheDir, "session_stop"); err != nil {
			return nil, err
		}
	default:
		result.SummaryPrompt = session.BuildSummaryPrompt(sessionEntries, result.RawPath, result.LedgerSessionDir)
		_ = session.WriteNeedsSummaryMarker(sessionCacheDir, result.RawPath, result.LedgerSessionDir)
	}

	// generate all session artifacts via shared path
	artifactPaths, artifactErr := session.WriteSessionArtifacts(filepath.Dir(result.RawPath), storedSession, summaryResp)
	if artifactErr != nil {
		_ = doctor.SetNeedsDoctorAgent(projectRoot)
		slog.Debug("artifact generation failed", "error", artifactErr)
	} else {
		result.SummaryMDPath = artifactPaths.SummaryMD
		result.SessionMDPath = artifactPaths.SessionMD
	}

	// check for plan.md saved during session
	planSrcPath := filepath.Join(state.SessionPath, ledgerFilePlan)
	if _, statErr := os.Stat(planSrcPath); statErr == nil {
		cacheDir := filepath.Dir(result.RawPath)
		planDstPath := filepath.Join(cacheDir, ledgerFilePlan)
		data, readErr := os.ReadFile(planSrcPath)
		if readErr != nil {
			slog.Warn("plan.md read failed", "path", planSrcPath, "error", readErr)
		} else if writeErr := os.WriteFile(planDstPath, data, 0644); writeErr != nil {
			slog.Warn("plan.md copy failed", "dst", planDstPath, "error", writeErr)
		} else {
			result.PlanPath = planDstPath
		}
	}

	// ledger upload
	if deletedOnServer {
		slog.Info("session deleted on SageOx while streaming, skipping upload", "session", sessionName)
		result.LedgerSessionDir = ""
		result.UploadWarning = deletedOnServerWarning
		return result, nil
	}
	if held {
		slog.Info("session held on this machine, skipping upload", "session", sessionName, "live_copy_removed", liveFin.Removed)
		result.LedgerSessionDir = ""
		result.UploadWarning = heldLiveWarning(heldSessionWarning(sessionName), liveFin)
		return result, nil
	}

	if ledgerErr != nil {
		_ = doctor.SetNeedsDoctorAgent(projectRoot)
		fmt.Fprintf(os.Stderr, "warning: LFS upload skipped (no ledger): %v\n", ledgerErr)
		result.LedgerSessionDir = ""
		result.UploadWarning = "Session saved locally but ledger upload skipped (no ledger). Run 'ox doctor' to retry."
	} else {
		uploadStart := time.Now()
		uploadErr := uploadSessionBeforeHostEnds(sessionName, daemonOutlivesSession(), func() error {
			return uploadSessionToLedger(projectRoot, result, state, ledgerPath, sessionName)
		}, time.Sleep)
		result.UploadMs = time.Since(uploadStart).Milliseconds()
		if errors.Is(uploadErr, errSessionDeletedOnServer) {
			// the stream heard of a delete after the checks above (C3)
			return holdRefusedAsDeleted(result, state.SessionPath, sessionCacheDir)
		}
		if uploadErr != nil {
			if errors.Is(uploadErr, api.ErrReadOnly) {
				fmt.Fprintln(os.Stderr, "\nUpload skipped — you have read-only access to this public repo.")
				fmt.Fprintln(os.Stderr, "To upload sessions, request team membership from an admin.")
			} else {
				_ = doctor.SetNeedsDoctorAgent(projectRoot)
				fmt.Fprintf(os.Stderr, "warning: LFS upload failed (session saved locally): %v\n", uploadErr)
				result.UploadWarning = "Session saved locally but ledger upload failed. Run 'ox doctor' to retry."
			}
			result.LedgerSessionDir = ""
		} else {
			// keep cache alive — raw.jsonl in ledger becomes an LFS stub after push,
			// but push-summary needs to read it. Cache is pruned later by
			// clearNeedsSummaryMarkerForSession after push-summary completes.

			if result.LedgerSessionDir != "" {
				// rewrite secondary artifact paths to ledger (small git-tracked files, not LFS)
				// but keep RawPath and SummaryPrompt pointing to cache so agents can read raw.jsonl
				rewriteIfExists := func(field *string, name string) {
					if *field == "" {
						return
					}
					p := filepath.Join(result.LedgerSessionDir, name)
					if _, err := os.Stat(p); err == nil {
						*field = p
					} else {
						*field = ""
					}
				}
				rewriteIfExists(&result.SummaryMDPath, ledgerFileSummaryMD)
				rewriteIfExists(&result.SessionMDPath, ledgerFileSessionMD)
				rewriteIfExists(&result.PlanPath, ledgerFilePlan)
			}
		}
	}

	return result, nil
}

// finalDrainAttempts and finalDrainBackoff bound how long a stop waits for a
// transcript that changes while its final drain reads it
// (finalizeIncrementalSession).
const (
	finalDrainAttempts = 3
	finalDrainBackoff  = 200 * time.Millisecond
)

// drainFinalTail reads what the agent wrote past the last capture and commits
// it, once. state's cursor and count advance only when the batch commits; a
// transcript that changed while it was read commits nothing
// (session.ErrCaptureDeferred).
// finalDrainFrom is where a stop's final drain reads, decided once as the stop
// begins and held for every attempt.
type finalDrainFrom struct {
	offset int64 // the capture cursor, or the start boundary before it
	// boundary is the captured prefix the cursor ends, as the stop first
	// found it (Claude Code): a replacement that moves it defers the drain.
	boundary session.CursorPin
	// reconcileAfter is set when the cursor was already past the transcript's
	// end as the stop began, to the newest captured turn's time: the transcript
	// was compacted or rewritten since the capture, so the cursor names no
	// place in it. It is read whole and reconciled instead
	// (RawWriter.ReconcileCompactedTail), never read from that cursor.
	reconcileAfter *time.Time
	// reconcileReason is why (session.ReasonCursorMoved, ReasonCursorBeyondSource).
	reconcileReason string
}

// finalDrainStart decides where the final drain reads from: the cursor, pinned
// while it ends the captured prefix, or the whole transcript reconciled
// against the capture when the cursor no longer names a place in it. The
// persisted cursor mark decides when there is one (session.CursorMark): bytes
// that moved before the cursor, or a shorter file, reconcile; unreadable
// defers the stop. With none (an older recording, or an adapter whose cursor
// is not a byte offset), only a file shorter than the cursor reconciles, and
// Claude Code's cursor is pinned as the stop first finds it. A cursor that
// moves between attempts is a replacement under way, and defers.
func finalDrainStart(state *session.RecordingState, rawPath string, readOffset int64, skipDrain bool) (finalDrainFrom, error) {
	from := finalDrainFrom{offset: readOffset}
	if skipDrain {
		return from, nil
	}
	// a read that starts at the start boundary, not the cursor, has no cursor
	// to check
	check := session.CursorUnpinned
	if readOffset == state.SourceOffset {
		var err error
		if check, err = state.CheckCursor(); err != nil {
			return from, err
		}
	}
	if reason := state.StaleCursorReason(check, readOffset); reason != "" {
		if reason == session.ReasonCursorMoved && state.IsSuspended() {
			// The recovered turns would land inside the pause's line range,
			// which publication masks by position. The stop closes that range
			// where it stands, as a resume would, and the reconcile then
			// places each turn by time: pause-time turns are masked, pre-pause
			// turns land after the closed range and publish.
			if err := closePauseForStop(state); err != nil {
				return from, fmt.Errorf("close the pause for the stop: %w", err)
			}
		}
		newest, err := session.ReconcileCutoff(state, rawPath)
		if err != nil {
			return from, err
		}
		from.reconcileAfter, from.reconcileReason = &newest, reason
		return from, nil
	}
	if state.AdapterName == "claude-code" {
		if check == session.CursorHeld {
			from.boundary = state.PersistedCursorPin()
		} else {
			from.boundary = session.PinCursor(state.SessionFile, readOffset)
		}
	}
	return from, nil
}

func drainFinalTail(projectRoot string, state *session.RecordingState, rawPath string, reader adapters.IncrementalReader, from finalDrainFrom, skipDrain bool) error {
	var entries []adapters.RawEntry
	var newOffset int64
	var atRead session.TranscriptCheck
	// Each attempt checks against what it saw just before its own read: the
	// file's identity, and the transcript check. A replacement at the same
	// path between attempts is then the file this attempt read, not a change.
	var sourceSnapshot os.FileInfo
	if state.AdapterName == "claude-code" && !skipDrain {
		var snapshotErr error
		sourceSnapshot, snapshotErr = claudesource.Snapshot(state.SessionFile)
		if errors.Is(snapshotErr, fs.ErrNotExist) {
			// gone between attempts: nothing more can be read or vouched for,
			// so the validated capture stands, as when it was gone at the start
			slog.Warn("finalize: native session is gone; finalizing the captured recording", "source", state.SessionFile)
			return nil
		} else if snapshotErr != nil {
			return fmt.Errorf("stat native session before final drain: %w", snapshotErr)
		}
		// A replacement keeps the session and its owner but can shift every
		// record: read from the cursor only while it still ends the captured
		// prefix, or the reader starts over and appends captured turns again.
		// Nothing is reconciled here; the recording stays intact for later.
		if held, err := from.boundary.Held(); err != nil || !held {
			return fmt.Errorf("final drain cursor no longer ends the captured prefix: %w", errors.Join(session.ErrCaptureDeferred, err))
		}
	}
	// a reconciled drain reads, pins and checks ownership of the whole
	// compacted transcript: none of it lies past a cursor that names nothing
	readOffset, startOffset, checked := from.offset, state.StartOffset, state
	if from.reconcileAfter != nil {
		rebased := *state
		rebased.SourceOffset, rebased.StartOffset = 0, 0
		readOffset, startOffset, checked = 0, 0, &rebased
	}
	if !skipDrain {
		var readErr error
		atRead = session.CheckTranscript(checked) // compared at commit: a rewrite during the read places nothing
		entries, newOffset, readErr = reader.ReadFromOffset(state.SessionFile, readOffset)
		if readErr != nil {
			return fmt.Errorf("read final session entries: %w", readErr)
		}
		if err := session.CheckNativeSourceBinding(state); err != nil {
			return err
		}
	}

	if state.AdapterName == "claude-code" && !skipDrain {
		repoRoot := state.WorkspacePath
		if repoRoot == "" {
			repoRoot = projectRoot
		}
		if err := claudesource.ValidateRecorded(state.SessionFile, repoRoot, state.AgentSessionID, startOffset, sourceSnapshot); errors.Is(err, claudesource.ErrSourceGone) {
			// the transcript itself vanished mid-check: nothing read can be
			// vouched for, and nothing more can be read
			slog.Warn("finalize: native session cannot be rechecked; finalizing the captured recording", "source", state.SessionFile, "error", err)
			return nil
		} else if errors.Is(err, claudesource.ErrSourceChanged) {
			// owned, and the same session, but replaced or rewritten while this
			// attempt read it: read it again once it settles
			return fmt.Errorf("claude source changed during final drain: %w: %w", session.ErrCaptureDeferred, err)
		} else if err != nil {
			return fmt.Errorf("claude source changed repository during final drain: %w", err)
		}
	}
	allEntries := entries // every call of the read, before the start filter
	if len(entries) > 0 {
		slog.Info("finalize: drain result", "entries_read", len(entries), "new_offset", newOffset)

		// filter entries by timestamp — strict After() to prevent boundary leaks
		if !state.StartedAt.IsZero() {
			filtered := make([]adapters.RawEntry, 0, len(entries))
			fromBoundary := session.RecordingStartedBoundary(state) && from.reconcileAfter == nil
			for _, e := range entries {
				if session.CapturedAfterStart(e, state.StartedAt, fromBoundary) {
					filtered = append(filtered, e)
				}
			}
			entries = filtered
		}

		if len(entries) > 0 {
			// Per ox-h20u: redaction is enforced by the RawWriter
			// chokepoint that appendRedactedEntries delegates to.
			// Callers no longer pre-redact — the writer guarantees
			// every byte passes through cmd-allowlist + builtin +
			// gitleaks layers in order before encoding.
			drainEntries := session.ConvertRawEntries(entries)

			writer, err := session.NewRawWriter(rawPath, projectRoot)
			if err != nil {
				return err
			}
			if from.reconcileAfter != nil {
				writer.ReconcileCompactedTail(*from.reconcileAfter)
				writer.SetReconcileContext(allEntries)
			}
			batch, appendErr := writer.AppendRecordingBatch(filepath.Join(state.SessionPath, ".recording.json"), drainEntries, newOffset, atRead)
			closeErr := writer.Close()
			if appendErr != nil {
				return appendErr
			}
			if closeErr != nil {
				return closeErr
			}
			// the step declares and logs a batch the stream could not take
			_ = liveSessionSpool(projectRoot, state, batch)
			state.SourceOffset = newOffset
			// what the writer wrote, which the pause mask counts against:
			// a repeated or paused title writes no line
			state.EntryCount += batch.Entries
			if from.reconcileAfter != nil {
				// as the batch rebased them in the recording state
				state.TranscriptEpoch++
				state.StartOffset, state.StartOffsetKnown = 0, false
				logFinalDrainReconciled(state, from, len(entries), batch.Entries)
			}
			return nil
		}
	}
	// Nothing appended, so no commit checked the transcript: a read that
	// returned nothing (an unfinished last record, say) while it was rewritten
	// is not a settled end. Check it now, or the stop finalizes without it.
	if !skipDrain {
		if err := atRead.Unchanged(state); err != nil {
			return fmt.Errorf("final drain read nothing: %w", err)
		}
		if from.reconcileAfter != nil {
			logFinalDrainReconciled(state, from, len(entries), 0)
		}
	}
	return nil
}

// logFinalDrainReconciled records a final drain that read a compacted
// transcript whole (finalDrainFrom.reconcileAfter): ids and counts only.
func logFinalDrainReconciled(state *session.RecordingState, from finalDrainFrom, read, appended int) {
	slog.Info("final_drain_reconciled", "reason", from.reconcileReason, "session_id", state.SessionID, "agent_id", state.AgentID,
		"cursor", from.offset, "entries_read", read, "entries_appended", appended)
}

// pauseClosedByStop marks the lifecycle event a stop closes an open pause with
// (session.LifecycleEvent.Reason).
const pauseClosedByStop = "pause_closed_by_stop"

// pausedStopUndo is everything a paused stop's reconcile changes, as it stood
// before: the recording's cursor, epoch, pin, count and lifecycle, and the
// size of raw.jsonl. A stop that does not finish restores all of it, so
// nothing the reconcile appended (a turn from before the pause, now outside a
// closed range) is left under the reopened pause's range, where publication
// would mask it by position.
type pausedStopUndo struct {
	rawPath                  string
	rawSize                  int64
	sourceOffset             int64
	transcriptEpoch          int
	cursorMark               *session.CursorMark
	entryCount               int
	lifecycle                []session.LifecycleEvent
	suspendedAt              *time.Time
	startOffset              int64
	startOffsetKnown         bool
	lastTitleSHA256          string
	commandRedactionVersion  int
	pendingCommandRedactions map[string]string
}

// pausedStopUndos holds a paused stop's undo until it finishes or is taken
// back, by recording: a stop runs in one process.
var pausedStopUndos sync.Map

func pausedStopKey(state *session.RecordingState) string {
	return state.SessionPath + "|" + state.SessionID
}

func snapshotPausedStop(s *session.RecordingState) *pausedStopUndo {
	undo := &pausedStopUndo{
		rawPath: filepath.Join(s.SessionPath, "raw.jsonl"), sourceOffset: s.SourceOffset, transcriptEpoch: s.TranscriptEpoch,
		entryCount: s.EntryCount, lifecycle: slices.Clone(s.Lifecycle), startOffset: s.StartOffset, startOffsetKnown: s.StartOffsetKnown,
		lastTitleSHA256: s.LastTitleSHA256, commandRedactionVersion: s.CommandRedactionVersion,
		pendingCommandRedactions: maps.Clone(s.PendingCommandRedactions),
	}
	if s.CursorMark != nil {
		mark := *s.CursorMark
		undo.cursorMark = &mark
	}
	if s.SuspendedAt != nil {
		at := *s.SuspendedAt
		undo.suspendedAt = &at
	}
	if info, err := os.Stat(undo.rawPath); err == nil {
		undo.rawSize = info.Size()
	} else {
		undo.rawSize = -1
	}
	return undo
}

// closePauseForStop closes state's open pause at the current entry count, as
// a resume would, but as a stop event: what was written during the pause stays
// inside the closed range (masked at publication), and what the stop then
// reconciles is appended after it. The recording is persisted and state updated
// to match; the undo of all of it is kept for a stop that does not finish
// (revertPauseClose).
func closePauseForStop(state *session.RecordingState) error {
	at := time.Now().UTC()
	if state.StoppedAt != nil {
		at = *state.StoppedAt
	}
	var closed *session.RecordingState
	var undo *pausedStopUndo
	if err := session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *session.RecordingState) {
		if s.SuspendedAt == nil {
			return
		}
		undo = snapshotPausedStop(s)
		s.SuspendedAt = nil
		s.Lifecycle = append(s.Lifecycle, session.LifecycleEvent{
			Action: session.LifecycleActionStop, At: at, Seq: s.EntryCount, Epoch: s.TranscriptEpoch, Reason: pauseClosedByStop,
		})
		closed = s
	}); err != nil {
		return err
	}
	if closed != nil {
		pausedStopUndos.Store(pausedStopKey(state), undo)
		state.SuspendedAt, state.Lifecycle = closed.SuspendedAt, closed.Lifecycle
		slog.Info("session_stop_closed_pause", "session_id", state.SessionID, "agent_id", state.AgentID, "seq", closed.EntryCount)
	}
	return nil
}

// revertPauseClose takes back a paused stop that did not finish: the recording
// is restored to what it was before the stop closed the pause and reconciled
// (cursor, epoch, pin, count, lifecycle, pause), and raw.jsonl is cut back to
// its size then, so capture goes on as if the stop had not been asked and no
// reconciled turn is left under the reopened pause's range. The state goes
// back first: should the cut fail, the cursor is behind raw.jsonl (a re-read,
// never a loss).
func revertPauseClose(state *session.RecordingState) {
	if state == nil || state.SessionPath == "" {
		return
	}
	value, ok := pausedStopUndos.LoadAndDelete(pausedStopKey(state))
	if !ok {
		return
	}
	undo := value.(*pausedStopUndo)
	if err := session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *session.RecordingState) {
		s.SourceOffset, s.TranscriptEpoch, s.CursorMark, s.EntryCount = undo.sourceOffset, undo.transcriptEpoch, undo.cursorMark, undo.entryCount
		s.Lifecycle, s.SuspendedAt = undo.lifecycle, undo.suspendedAt
		s.StartOffset, s.StartOffsetKnown, s.LastTitleSHA256 = undo.startOffset, undo.startOffsetKnown, undo.lastTitleSHA256
		s.CommandRedactionVersion, s.PendingCommandRedactions = undo.commandRedactionVersion, undo.pendingCommandRedactions
	}); err != nil {
		slog.Warn("session_stop_pause_not_restored", "session_id", state.SessionID, "agent_id", state.AgentID, "error", err)
		return
	}
	if undo.rawSize >= 0 {
		if err := session.TruncateRawTo(undo.rawPath, undo.rawSize); err != nil {
			slog.Warn("session_stop_raw_not_restored", "session_id", state.SessionID, "agent_id", state.AgentID, "error", err)
		}
	}
	state.SourceOffset, state.TranscriptEpoch, state.SuspendedAt, state.Lifecycle = undo.sourceOffset, undo.transcriptEpoch, undo.suspendedAt, undo.lifecycle
}

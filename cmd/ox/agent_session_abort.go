package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/livesession"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/session"
	"github.com/spf13/cobra"
)

// sessionAbortOutput is the JSON output format for session abort.
type sessionAbortOutput struct {
	Success     bool   `json:"success"`
	Type        string `json:"type"`
	AgentID     string `json:"agent_id"`
	SessionName string `json:"session_name,omitempty"`
	Message     string `json:"message"`
	Guidance    string `json:"guidance,omitempty"`

	// LedgerDraftDeleted reports that a published draft placeholder was
	// removed from the ledger, so the session's /c/ page stops advertising it.
	LedgerDraftDeleted bool `json:"ledger_draft_deleted,omitempty"`
	// Warning is set when the abort succeeded locally but a ledger operation
	// did not fully land (typically a push failure). Surfaced so the user
	// knows the placeholder may still be visible to teammates until the next
	// push, rather than discovering it later.
	Warning string `json:"warning,omitempty"`
}

// runAgentSessionAbort discards a session without uploading to ledger.
// This is a destructive operation — all local session data is permanently deleted.
//
// Two modes:
//   - No args: abort this agent's active recording (requires .recording.json)
//   - With session name: abort any session by name (orphaned, ghost, non-recording)
//
// Confirmation behavior:
//   - Interactive terminal: prompts user with y/N confirmation
//   - Non-interactive (agent/pipe): requires --force flag
//
// Usage:
//
//	ox agent <id> session abort [--force]
//	ox agent <id> session abort <session-name> [--force]
func runAgentSessionAbort(inst *agentinstance.Instance, cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return runAgentSessionAbortByName(inst, cmd, args[0])
	}
	return runAgentSessionAbortActive(inst, cmd)
}

// runAgentSessionAbortActive aborts the calling agent's own active recording.
// This is the original behavior when no session name argument is provided.
func runAgentSessionAbortActive(inst *agentinstance.Instance, cmd *cobra.Command) error {
	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("could not find project root: %w", err)
	}

	state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	if err != nil {
		return fmt.Errorf("failed to load recording state: %w", err)
	}
	if state == nil {
		if held, heldErr := session.LoadQuarantinedRecordingsForAgent(projectRoot, inst.AgentID); heldErr == nil && len(held) > 0 {
			return fmt.Errorf("no active session to abort; a quarantined recording is kept for review\ndiscard it with: ox agent %s session abort %s", inst.AgentID, sessionNameArg(session.GetSessionName(held[0].SessionPath)))
		}
		return fmt.Errorf("no active session to abort\nRun 'ox agent %s session start' to begin recording", inst.AgentID)
	}

	if err := confirmAbort(inst, cmd, ""); err != nil {
		return err
	}

	sessionName := session.GetSessionName(state.SessionPath)

	// Remember the recording and the native sessions it covered while the
	// state that names them still exists, so neither `ox session import` nor
	// a resumed conversation's prime brings them back.
	importWarning, undoAbortRecord := rememberAbort(projectRoot, sessionName, state.SessionID, nativeSessionsOfRecording(state.SessionPath, state))

	// Remove any published draft placeholder from the ledger FIRST, while the
	// local state that identifies it still exists. Doing this after
	// os.RemoveAll would mean a failure here leaves the user's data already
	// deleted with a live placeholder still advertising the session.
	draftDeleted, draftWarning := removeLedgerDraftForAbort(sessionName)

	// real-time streaming: delete the live copy on SageOx while the stream state
	// that names it exists, and before .recording.json goes (C2). Until the
	// delete is confirmed or recorded outside this folder, the folder is the
	// only record of it; and a folder without its recording state is an orphan
	// the daemon would publish. So a delete that was neither stops the abort here.
	liveRes, liveErr := liveSessionAbort(projectRoot, state.SessionPath, livesession.AbortBudget)
	if liveErr != nil {
		undoAbortRecord()
		return fmt.Errorf("session not aborted, nothing was removed: %w; run the abort again", liveErr)
	}

	// clear .recording.json so future session start works. Until it is gone
	// the recording can still upload at stop, so a failure here takes the
	// abort record back; after it, the session stays discarded.
	if err := session.ClearRecordingStateForAgent(projectRoot, inst.AgentID); err != nil {
		undoAbortRecord()
		return fmt.Errorf("failed to clear recording state: %w", err)
	}
	// an abort is asked for; the next prompt must not call it a silent stop
	session.ClearRecordingLive(projectRoot, inst.AgentID)

	// remove entire session cache folder (raw.jsonl, plan.md, the live spool and
	// stream state, etc.); the live delete above is already safe (C10)
	// guard against empty path — os.RemoveAll("") would delete cwd
	if state.SessionPath != "" {
		if err := os.RemoveAll(state.SessionPath); err != nil {
			return fmt.Errorf("recording cleared but failed to remove session data at %s: %w", state.SessionPath, err)
		}
	}

	// intentionally do NOT set doctor.SetNeedsDoctorAgent() — user chose to discard

	// flip the registered /c/ page to "discarded" and drop pending PR-link
	// repair tasks server-side (fire-and-forget)
	notifySessionAbortedAsync(projectRoot, state.SessionID, state.LifecycleRegistrationState != "deferred")

	return emitAbortOutput(cmd.OutOrStdout(), inst.AgentID, sessionName, draftDeleted, joinWarnings(draftWarning, importWarning, liveDeleteRefusedWarning(liveRes)))
}

// runAgentSessionAbortByName aborts a session by name. Only allows discarding
// orphan, ghost, or local-only sessions — not uploaded or actively recording ones.
// This handles the gap where orphaned sessions have no clean discard path.
// everRegisteredFromRecording reports whether the server was ever told this
// session exists, read from the session's .recording.json.
//
// It decides whether aborting may contact the server at all. A session whose
// registration is still "deferred" was never announced — under
// `session_publishing: manual` it never will be — so an abort request would be
// the FIRST thing the server learns about it. Discarding a session must not be
// what finally announces it.
//
// Unreadable or absent state returns true, deliberately. We cannot prove a
// session was never registered, and failing to tombstone one that WAS leaves an
// "in progress" page up forever for a session the user explicitly discarded —
// a worse privacy outcome than the two opaque ids an abort call carries.
func everRegisteredFromRecording(recPath string) bool {
	data, err := os.ReadFile(recPath)
	if err != nil {
		return true
	}
	var rs session.RecordingState
	if json.Unmarshal(data, &rs) != nil {
		return true
	}
	return rs.LifecycleRegistrationState != "deferred"
}

func runAgentSessionAbortByName(inst *agentinstance.Instance, cmd *cobra.Command, nameArg string) error {
	// ".." resolves to the Ledger root, which reads as a finalized session, so
	// the kill would `git rm -r --force .` and push it to the team.
	if err := session.ValidateDraftSessionName(nameArg); err != nil {
		return err
	}

	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("could not find project root: %w", err)
	}

	// resolve session name and path in local cache
	sessionName, sessionPath, err := resolveSessionForAbort(projectRoot, nameArg)
	if errors.Is(err, errDraftOnlySession) {
		// Nothing left locally — the session exists only as a published draft
		// placeholder advertising it on the /c/ page. Removing that IS the
		// abort, and there is no local data to classify or delete.
		return abortDraftOnlySession(inst, cmd, projectRoot, sessionName)
	}
	if err != nil {
		return err
	}

	// classify the session to guard against aborting uploaded or recording sessions
	info := buildSessionInfo(sessionName, sessionPath)
	isUploaded := isSessionInLedger(sessionName)
	status := session.ClassifySession(info, isUploaded)
	// A hold never shields a published copy: the Ledger copy is what the team
	// sees, so removing the session by name removes that copy too.
	if status == session.StatusHeld && isUploaded {
		status = session.StatusUploaded
	}

	switch status {
	case session.StatusOrphan, session.StatusGhost, session.StatusLocal:
		// safe to discard
	case session.StatusRecording:
		return fmt.Errorf("session %q is actively recording — use 'ox agent %s session abort' (without a name) to abort your own session", sessionName, inst.AgentID)
	case session.StatusUploaded:
		ledgerPath, _ := resolveLedgerPath()
		if err := refuseLedgerDeleteForTeamToken(projectRoot, ledgerPath, sessionName); err != nil {
			return err
		}
		// Total kill: abort deletes a finalized/persisted session too, along with
		// all of its summarized data — not just drafts and local recordings.
		//
		// Guard against a PARTIAL name silently colliding with a teammate's
		// finalized session pulled from the shared ledger. A finalized kill
		// requires the EXACT session name — the same contract
		// `ox agent session delete` enforces. `nameArg != sessionName` means the
		// user typed a suffix that resolved to this session, which is exactly the
		// case that must not be allowed to destroy someone else's work.
		if nameArg != sessionName {
			return fmt.Errorf("session %q is finalized in the ledger; pass its exact name to abort it — a partial name is refused so a teammate's session is never deleted by collision: ox agent %s session abort %s --force", sessionName, inst.AgentID, sessionNameArg(sessionName))
		}
		if err := confirmAbort(inst, cmd, sessionName); err != nil {
			return err
		}
		return killFinalizedSession(inst, cmd, projectRoot, sessionName, sessionPath)
	case session.StatusPaused, session.StatusHeld:
		// stopped but not uploaded (held: kept on this machine by choice);
		// discarding by name is the coworker's explicit call
	case session.StatusCanceled:
		// already canceled — just clean up if folder somehow remains
	default:
		return fmt.Errorf("session %q has unexpected status %q", sessionName, status)
	}

	if err := confirmAbort(inst, cmd, sessionName); err != nil {
		return err
	}

	// capture the ses_ ID before the folder is destroyed so the server-side
	// /c/ page can flip from "in progress" to "discarded": recording state
	// first, raw-header carrier as fallback
	abortedSessionID, abortedAgentID := "", ""
	recPath := filepath.Join(sessionPath, ".recording.json")
	abortedEverRegistered := everRegisteredFromRecording(recPath)
	if data, err := os.ReadFile(recPath); err == nil {
		var rs session.RecordingState
		if json.Unmarshal(data, &rs) == nil {
			abortedSessionID, abortedAgentID = rs.SessionID, rs.AgentID
		}
	}
	if abortedSessionID == "" {
		abortedSessionID = session.ReadHeaderSessionID(filepath.Join(sessionPath, "raw.jsonl"))
	}
	importWarning, undoAbortRecord := rememberAbort(projectRoot, sessionName, abortedSessionID, nativeSessionsOfRecording(sessionPath, nil))

	// Remove any published draft placeholder from the ledger before touching
	// local data, so a git failure cannot leave the session deleted locally
	// while a placeholder still advertises it.
	draftDeleted, draftWarning := removeLedgerDraftForAbort(sessionName)

	// delete the live copy on SageOx first, as for an active abort (C2): an
	// unrecorded delete keeps the folder, the only record of what to delete
	liveRes, liveErr := liveSessionAbort(projectRoot, sessionPath, livesession.AbortBudget)
	if liveErr != nil {
		undoAbortRecord()
		return fmt.Errorf("session not aborted, nothing was removed: %w; run the abort again", liveErr)
	}

	// remove .recording.json if present (unconditional — no agent ownership
	// check). As above, a recording still armed takes the abort record back.
	if err := os.Remove(recPath); err != nil && !os.IsNotExist(err) {
		undoAbortRecord()
		return fmt.Errorf("failed to clear recording state: %w", err)
	}

	// remove entire session folder, live files included (C10)
	if err := os.RemoveAll(sessionPath); err != nil {
		return fmt.Errorf("failed to remove session data at %s: %w", sessionPath, err)
	}

	// discarded on purpose: its owner's next prompt must not report it as
	// stopped by nobody
	session.ClearRecordingLiveFor(projectRoot, abortedAgentID, abortedSessionID)
	notifySessionAbortedAsync(projectRoot, abortedSessionID, abortedEverRegistered)

	return emitAbortOutput(cmd.OutOrStdout(), inst.AgentID, sessionName, draftDeleted, joinWarnings(draftWarning, importWarning, liveDeleteRefusedWarning(liveRes)))
}

// buildSessionInfo constructs a SessionInfo from a session folder on disk.
// Reads .recording.json if present; checks raw.jsonl for data presence.
func buildSessionInfo(sessionName, sessionPath string) session.SessionInfo {
	info := session.SessionInfo{
		SessionName: sessionName,
	}

	// check for .recording.json
	recPath := filepath.Join(sessionPath, ".recording.json")
	if data, err := os.ReadFile(recPath); err == nil {
		var state session.RecordingState
		if jsonErr := json.Unmarshal(data, &state); jsonErr == nil {
			// a quarantined recording is held for review, not recording: it is
			// safe to discard and must not read as an active session
			info.Recording = !state.SourceRejected
			info.AgentID = state.AgentID
			info.EntryCount = state.EntryCount
			info.ParentPID = state.ParentPID
			info.ParentStartTime = state.ParentStartTime
			info.CreatedAt = state.StartedAt
		}
	}

	// check for raw.jsonl data
	info.HasRawData = session.RawJSONLHasData(sessionPath)
	info.Held = session.IsHeld(sessionPath)

	return info
}

// isSessionInLedger reports whether a session has real, finalized content in
// the ledger.
//
// A directory holding only a DRAFT placeholder does NOT count. A draft is a
// meta.json-only marker published mid-recording (ADR-029) and carries no turn
// data. Counting it made ClassifySession return StatusUploaded for a live
// recording, which made abort refuse outright with "already uploaded — use
// session delete" — i.e. it broke the privacy escape hatch for exactly the
// sessions a user is most likely to want discarded.
func isSessionInLedger(sessionName string) bool {
	ledgerPath, err := resolveLedgerPath()
	if err != nil {
		return false
	}
	ledgerSessionDir := filepath.Join(ledgerPath, "sessions", sessionName)
	info, statErr := os.Stat(ledgerSessionDir)
	if statErr != nil || !info.IsDir() {
		return false
	}
	// An unreadable meta.json is treated as finalized (the conservative
	// direction): abort then refuses, and the user is pointed at
	// `session delete`, rather than us deleting a directory we cannot classify.
	if meta, metaErr := lfs.ReadSessionMeta(ledgerSessionDir); metaErr == nil && meta.IsDraft() {
		return false
	}
	return true
}

// resolveSessionForAbort finds a session by name across all known session locations.
// Supports partial name resolution (e.g., agent ID suffix like "OxKMZN").
// Returns the resolved session name and full path to the session folder.
//
// Search order, most-authoritative-first:
//  1. XDG cache (active/recent recordings)
//  2. Ledger cache (in-progress sessions before upload), then the other
//     caches session.HeldSessionDirs lists (held sessions)
//  3. Ledger sessions directory (uploaded sessions)
//
// The ledger cache is searched BEFORE the git-tracked ledger sessions dir
// because that is where live recordings actually live. Before draft
// placeholders existed the order did not matter — a session was in one place
// or the other. Now a live recording has a git-tracked draft directory of the
// same name, and resolving to that one would point the caller's os.RemoveAll
// at a tracked directory (deleting it from the worktree with no `git rm`, so
// the next pull restores it) while leaving the real recording untouched.
func resolveSessionForAbort(projectRoot, nameArg string) (string, string, error) {
	// build list of stores to search, in priority order
	var stores []*session.Store
	seen := map[string]bool{}
	addStore := func(base string) {
		if base == "" || seen[filepath.Clean(base)] {
			return
		}
		seen[filepath.Clean(base)] = true
		if s, err := session.NewStore(base); err == nil {
			stores = append(stores, s)
		}
	}

	// 1. XDG cache (primary location for active recordings)
	repoID := getRepoIDOrDefault(projectRoot)
	addStore(session.GetContextPath(repoID))

	// The Ledger session cache recordings are written to, which 'ox doctor'
	// tells the coworker to discard from by name even when no Ledger resolves.
	if projectCfg, err := config.LoadProjectConfig(projectRoot); err == nil && projectCfg != nil {
		addStore(paths.LedgerSessionCacheBase(config.GetRepoID(projectRoot), projectCfg.Endpoint))
	}

	// 2. Ledger cache, then the other caches a held session can live in
	// (anything 'ox session list' shows as held can be aborted by name)
	ledgerPath, ledgerErr := resolveLedgerPath()
	if ledgerErr == nil {
		for _, dir := range session.HeldSessionDirs(ledgerPath) {
			addStore(filepath.Dir(dir))
		}
	}
	// A process with another cache root (a GUI app does not inherit the shell's
	// XDG_CACHE_HOME) may have saved the recording, and the quarantine lookup
	// that names it for 'ox doctor' reads those caches without a Ledger too.
	// Searched after the Ledger cache so a partial name cannot resolve here
	// first and discard a different session.
	for _, dir := range paths.AlternateSessionCacheDirs(repoID) {
		addStore(dir)
	}
	// 3. Ledger sessions
	if ledgerErr == nil {
		addStore(ledgerPath)
	}

	draftOnlyName := ""
	for _, s := range stores {
		resolved, resolveErr := s.ResolveSessionName(nameArg)
		if resolveErr != nil {
			// ambiguous match: surface the error immediately
			return "", "", resolveErr
		}
		sessionPath := s.GetSessionPath(resolved)
		info, statErr := os.Stat(sessionPath)
		if statErr != nil || !info.IsDir() {
			continue
		}
		// Never hand a git-tracked ledger directory back as an os.RemoveAll
		// target.
		//
		// The fail-safe direction is load-bearing: an UNREADABLE meta.json here
		// must also be refused, not optimistically treated as not-a-draft.
		// Returning it would have the caller delete a tracked directory from
		// the worktree with no `git rm` — the next pull restores it, the real
		// recording is never touched, and the user is told the session was
		// discarded. For a privacy escape hatch, silently failing to delete is
		// the catastrophic direction, so ambiguity resolves to "refuse".
		if ledgerErr == nil && sessionPath == draftLedgerSessionDir(ledgerPath, resolved) {
			meta, metaErr := lfs.ReadSessionMeta(sessionPath)
			// A MISSING meta.json is not ambiguity — it is a legacy or
			// partially-uploaded session with no placeholder, which has always
			// been resolvable here. Only a meta.json that exists and cannot be
			// parsed is ambiguous, and that is what must be refused.
			if metaErr != nil && !errors.Is(metaErr, fs.ErrNotExist) {
				continue
			}
			if meta.IsDraft() {
				// Remember it: if nothing else matches, this session exists
				// ONLY as a published placeholder and must still be abortable.
				draftOnlyName = resolved
				continue
			}
		}
		return resolved, sessionPath, nil
	}

	// A session whose only remaining presence is a draft placeholder — local
	// cache pruned, agent died, or an earlier abort removed local data but its
	// git removal never landed. Without this branch the placeholder advertises
	// the session forever with no CLI path to remove it.
	if draftOnlyName != "" {
		return draftOnlyName, "", errDraftOnlySession
	}

	return "", "", fmt.Errorf("session not found: %s\nRun 'ox session list' to see available sessions", nameArg)
}

// errDraftOnlySession signals that a name resolved to nothing but a published
// draft placeholder in the ledger. A sentinel rather than a bool so the by-name
// abort path can branch without repeating the lookup.
var errDraftOnlySession = errors.New("session exists only as a published draft placeholder")

// abortDraftOnlySession handles a session whose only remaining presence is a
// published draft placeholder in the ledger.
//
// This is the recovery path for a placeholder that outlived its recording: the
// local cache was pruned, the agent died, or a previous abort deleted local
// data but its git removal never reached the remote. Without it, that
// placeholder advertises an "in progress" session forever with no way to remove
// it — and since the daemon's anti-entropy deliberately skips drafts, nothing
// else will ever clean it up either.
//
// The ses_ id is read from the placeholder BEFORE removing it, so the server
// notification can flip the right /c/ page to discarded.
func abortDraftOnlySession(inst *agentinstance.Instance, cmd *cobra.Command, projectRoot, sessionName string) error {
	if err := confirmAbort(inst, cmd, sessionName); err != nil {
		return err
	}

	abortedSessionID := ""
	if ledgerPath, err := resolveLedgerPath(); err == nil {
		if meta, metaErr := lfs.ReadSessionMeta(draftLedgerSessionDir(ledgerPath, sessionName)); metaErr == nil {
			abortedSessionID = meta.EffectiveSessionID()
		}
	}

	// A draft names no native session (ADR-029), but its ses_ id is the link
	// prime wrote into the native transcript, which is enough for import.
	importWarning, _ := rememberAbort(projectRoot, sessionName, abortedSessionID, nil)
	deleted, warning := removeLedgerDraftForAbort(sessionName)
	notifySessionAbortedAsync(projectRoot, abortedSessionID, true)
	return emitAbortOutput(cmd.OutOrStdout(), inst.AgentID, sessionName, deleted, joinWarnings(warning, importWarning))
}

// removeLedgerDraftForAbort git-removes a session's draft placeholder from the
// ledger, if one was published. Returns a human-readable warning when the
// removal landed locally but could not be pushed.
//
// Deliberately tolerant. Abort's contract to the user is "this session is
// discarded", and the local recording data is what actually matters for that.
// A ledger failure here is reported, never fatal: the local delete commit is
// durable and the next push carries it, and notifySessionAbortedAsync
// independently flips the /c/ page to discarded.
func removeLedgerDraftForAbort(sessionName string) (bool, string) {
	if sessionName == "" {
		return false, ""
	}
	ledgerPath, err := resolveLedgerPath()
	if err != nil {
		return false, ""
	}
	res, err := deleteDraftFromLedger(ledgerPath, sessionName)
	if err != nil {
		slog.Warn("draft removal during abort failed", "session", sessionName, "error", err)
		return false, fmt.Sprintf("could not remove the published draft placeholder from the ledger: %v", err)
	}
	return res.Deleted, res.PushWarning
}

func dropReopenStashOfDiscard(projectRoot, sessionName, sessionID, stashID string) {
	if err := livesession.DropReopenStash(liveConfig(projectRoot), sessionID, stashID); err != nil {
		slog.Warn("failed to remove the reopen copy of a discarded session", "session", sessionName, "error", err)
	}
}

// killFinalizedSession removes a finalized/persisted session and ALL of the
// summarized data around it: the git-tracked ledger directory (meta.json,
// summary.md, summary.json, session.md, plan.md, context-trace.jsonl, and the
// raw.jsonl LFS pointer), the local recording cache, and the ledger hydration
// cache. It then notifies the server so the /c/ page flips to discarded.
//
// This is what makes abort a total kill. `ox agent session delete` already
// removes a finalized session by exact name, so we reuse its removal
// (deleteSessionFromLedger + store.DeleteSession) rather than reimplementing
// it, and add the abort-only steps delete omits: the hydration-cache purge and
// the server notification. The caller has already confirmed and verified the
// name is exact; sessionPath is where it resolved the session.
func killFinalizedSession(inst *agentinstance.Instance, cmd *cobra.Command, projectRoot, sessionName, sessionPath string) error {
	ledgerPath, err := resolveLedgerPath()
	if err != nil {
		return fmt.Errorf("could not resolve ledger to delete finalized session %q: %w", sessionName, err)
	}
	ledgerSessionDir := filepath.Join(ledgerPath, "sessions", sessionName)
	repoID := getRepoIDOrDefault(projectRoot)
	hydrationCache := filepath.Join(ledgerPath, ".sageox", "cache", "sessions", sessionName)

	// Read the ses_ id and native sessions before removal so the server /c/
	// page can flip to discarded and `ox session import` never offers the
	// session again — the meta.json that carries them is about to be git-rm'd.
	abortedSessionID := ""
	stashID := "" // the id the reopen copy is tagged with, when meta.json could not name it
	importWarning := ""
	var undoAbortRecord func()
	if meta, metaErr := lfs.ReadSessionMeta(ledgerSessionDir); metaErr == nil {
		abortedSessionID = meta.EffectiveSessionID()
		importWarning, undoAbortRecord = rememberAbort(projectRoot, sessionName, abortedSessionID, nativeSessionsOfMeta(meta))
	} else {
		// isSessionInLedger reads an unreadable meta.json as finalized, so only
		// a local copy of the recording can still say what it covered.
		sessionID, natives := localIdentityOfSession(sessionPath,
			filepath.Join(session.GetContextPath(repoID), "sessions", sessionName), hydrationCache)
		importWarning, undoAbortRecord = rememberAbort(projectRoot, sessionName, sessionID, natives)
		stashID = sessionID
		if sessionID == "" && len(natives) == 0 {
			importWarning = "could not read the session's meta.json, so the abort was not recorded for 'ox session import', which may offer this session again"
		}
	}

	// Remove the git-tracked ledger directory: git rm -r + commit + push. A
	// failure that leaves the directory in place killed nothing, so take the
	// record back; once git rm ran, a later push still carries the kill.
	if err := deleteSessionFromLedger(ledgerPath, sessionName, ledgerSessionDir); err != nil {
		switch _, statErr := os.Stat(ledgerSessionDir); {
		case statErr == nil:
			// nothing was killed, so the reopen copy stays: the person can
			// still resume a session that was not discarded
			undoAbortRecord()
		case errors.Is(statErr, fs.ErrNotExist):
			// git rm ran and only the push failed: the kill stands
			dropReopenStashOfDiscard(projectRoot, sessionName, abortedSessionID, stashID)
		default:
			// cannot tell whether the session is gone: the reopen copy is the
			// person's only way back to it, so it stays
			slog.Warn("reopen copy kept after a failed discard", "session", sessionName, "reason", "ledger_dir_unknown", "error", statErr)
		}
		return fmt.Errorf("failed to remove finalized session %q from the ledger: %w", sessionName, err)
	}
	// A discard leaves no reopen copy of the transcript behind, even when the
	// session's cache folder was pruned and only the stash remains. It goes
	// only once the ledger copy is gone, so a failed delete keeps the resume.
	dropReopenStashOfDiscard(projectRoot, sessionName, abortedSessionID, stashID)

	// A pushed session's cache can still hold its live stream until the daemon
	// closes it (agentwork.PruneSessionCache). A kill deletes that copy on
	// SageOx too, and keeps a folder whose delete could not be recorded (C2).
	var liveWarnings []string
	keepCache := map[string]bool{}
	cacheCopies := []string{hydrationCache}
	if contextPath := session.GetContextPath(repoID); contextPath != "" {
		cacheCopies = append(cacheCopies, filepath.Join(contextPath, "sessions", sessionName))
	}
	for _, dir := range cacheCopies {
		res, err := liveSessionAbort(projectRoot, dir, livesession.AbortBudget)
		if err != nil {
			keepCache[dir] = true
			liveWarnings = append(liveWarnings, fmt.Sprintf("kept %s: %v", dir, err))
			continue
		}
		liveWarnings = append(liveWarnings, liveDeleteRefusedWarning(res))
	}

	// Remove the local recording cache copy, if one exists. ErrSessionNotFound
	// is expected and fine — a finalized session may have no local copy left.
	if contextPath := session.GetContextPath(repoID); contextPath != "" && !keepCache[filepath.Join(contextPath, "sessions", sessionName)] {
		if store, storeErr := session.NewStore(contextPath); storeErr == nil {
			if delErr := store.DeleteSession(sessionName); delErr != nil && !errors.Is(delErr, session.ErrSessionNotFound) {
				slog.Warn("failed to remove local session cache during finalized abort", "session", sessionName, "error", delErr)
			}
		}
	}

	// Remove the ledger hydration cache. git rm never touches it — it is
	// gitignored and lives outside the tracked sessions/ tree — so without this
	// the hydrated summary/transcript bytes would survive the kill.
	if keepCache[hydrationCache] {
		slog.Warn("ledger hydration cache kept: its live copy's delete was not recorded", "session", sessionName)
	} else if err := os.RemoveAll(hydrationCache); err != nil {
		slog.Warn("failed to remove ledger hydration cache during finalized abort", "session", sessionName, "error", err)
	}

	notifySessionAbortedAsync(projectRoot, abortedSessionID, true)

	return emitAbortOutput(cmd.OutOrStdout(), inst.AgentID, sessionName, false, joinWarnings(append([]string{importWarning}, liveWarnings...)...))
}

// confirmAbort checks --force flag or prompts for interactive confirmation.
// Returns nil if confirmed, error if denied or missing --force. sessionName is
// the session the caller named, "" for the caller's active recording: the
// --force command it prints names the same session, because the command without
// a name aborts the active recording instead.
func confirmAbort(inst *agentinstance.Instance, cmd *cobra.Command, sessionName string) error {
	forceFlag := cmd.Flag("force") != nil && cmd.Flag("force").Value.String() == "true"
	if forceFlag {
		return nil
	}
	if cli.IsInteractive() {
		if !cli.ConfirmYesNo("Abort and discard session? This cannot be undone", false) {
			fmt.Println("Canceled.")
			return fmt.Errorf("canceled")
		}
		return nil
	}
	return fmt.Errorf("session abort is destructive and cannot be undone\nPass --force to confirm: %s", abortForceCommand(inst.AgentID, sessionName))
}

// abortForceCommand is the abort command confirmAbort tells the caller to run.
func abortForceCommand(agentID, sessionName string) string {
	if sessionName == "" {
		return fmt.Sprintf("ox agent %s session abort --force", agentID)
	}
	return fmt.Sprintf("ox agent %s session abort %s --force", agentID, sessionNameArg(sessionName))
}

// sessionNameArg makes a session name safe to print inside a command someone
// will paste into a shell. A name can come from the Ledger, which anyone with
// push access writes, and session name validation allows ; # $ and spaces, so
// such a name is single-quoted. An ordinary name prints as it is.
func sessionNameArg(name string) string {
	safe := name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return !strings.ContainsRune(".-_+,@", r) &&
			(r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	})
	if safe {
		return name
	}
	return shellQuote(name)
}

// emitAbortOutput writes the JSON (and optional text) output for a successful abort.
func emitAbortOutput(w io.Writer, agentID, sessionName string, draftDeleted bool, warning string) error {
	message := "session aborted and discarded"
	guidance := "Session aborted and discarded. No further action needed. The recording no longer exists: do not add SageOx-Session trailers or session links referencing it to any future commits or PR bodies, and remove the line from any unsubmitted PR drafts. Continue with your current task."
	if draftDeleted {
		// Be accurate rather than reassuring. A published placeholder was
		// committed and pushed to a SHARED repo, so its identity record — the
		// session id, the agent, the timestamp — remains reachable in git
		// history even after the deletion commit. Telling the user "the
		// recording no longer exists" would be false about the part that is
		// irreversible. No transcript content was ever committed.
		message = "session aborted and discarded; published draft placeholder removed from the ledger"
		// The anchor phrase "do not add SageOx-Session" is kept byte-identical
		// (including case) with the non-draft wording: agents match on it, and
		// a capitalized variant is a different string to a substring match.
		guidance = "Session aborted and discarded, and its published placeholder was removed from the ledger. No conversation content was ever published — a placeholder carries only the session id, agent, and timestamps — but that identity record remains in the ledger's git history. As with any aborted session: do not add SageOx-Session trailers or session links referencing it to any future commits or PR bodies, and remove the line from any unsubmitted PR drafts. Continue with your current task."
	}
	output := sessionAbortOutput{
		Success:            true,
		Type:               "session_abort",
		AgentID:            agentID,
		SessionName:        sessionName,
		Message:            message,
		Guidance:           guidance,
		LedgerDraftDeleted: draftDeleted,
		Warning:            warning,
	}

	if cfg.Text || cfg.Review {
		fmt.Fprintf(w, "Session %q aborted and discarded.\n", sessionName)
		if warning != "" {
			fmt.Fprintf(w, "Warning: %s\n", warning)
		}
		if cfg.Review {
			fmt.Fprintln(w)
			fmt.Fprintln(w, "--- Machine Output ---")
		} else {
			return nil
		}
	}

	return cli.PrintJSONTo(w, output)
}

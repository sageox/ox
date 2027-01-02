package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/doctor"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/spf13/cobra"
)

// sessionRecoverOutput is the JSON output format for session recover.
type sessionRecoverOutput struct {
	Success          bool   `json:"success"`
	Type             string `json:"type"`
	AgentID          string `json:"agent_id"`
	SessionName      string `json:"session_name,omitempty"`
	RawPath          string `json:"raw_path,omitempty"`
	EntryCount       int    `json:"entry_count,omitempty"`
	Uploaded         bool   `json:"uploaded"`
	SummaryPrompt    string `json:"summary_prompt,omitempty"`
	Message          string `json:"message"`
	LedgerSessionDir string `json:"ledger_session_dir,omitempty"`
}

// recoverPromptsEnabled and recoverConfirm are the cache-recovery prompts, as
// variables so a test can answer them: a test process has no terminal.
var (
	recoverPromptsEnabled = cli.IsInteractive
	recoverConfirm        = cli.ConfirmYesNo
)

// abandonUnreadTail is `session recover --abandon-unread-tail`: the coworker's
// explicit choice to publish what was captured and give up the turns of the
// native transcript a stop could not read.
var abandonUnreadTail bool

// refuseOwedTail is the check cache-only recovery makes under the capture lock,
// on the recording it reloaded: a stop that could not read the native transcript
// left its tail owed (FinalDrainPending), and the cache holds only the prefix.
// Finalizing it and clearing the marker would leave the daemon no checkpoint to
// recover the tail from when the transcript is readable again, so the recording
// is kept, unless the coworker chose to abandon the tail.
func refuseOwedTail(latest *session.RecordingState) error {
	if !latest.FinalDrainPending {
		return nil
	}
	if abandonUnreadTail {
		slog.Warn("session_recover_abandoned_unread_tail", "session_id", latest.SessionID, "agent_id", latest.AgentID)
		return nil
	}
	return fmt.Errorf("the native transcript still owes turns; recovery will finish when it's readable (the recording is kept). To publish what was captured and give up the unread turns, run 'ox agent %s session recover --abandon-unread-tail'", latest.AgentID)
}

// recoverForRelease is the recovery a release attempts once its re-check passes.
var recoverForRelease = func(inst *agentinstance.Instance, projectRoot string, state *session.RecordingState) error {
	return recoverViaNormalStopWithRelease(inst, projectRoot, state, true, false)
}

// quarantineHeldMessage tells a coworker why a recording was not recovered and
// how to get it back.
func quarantineHeldMessage(agentID string) string {
	return fmt.Sprintf("claude source has untrusted repository ownership; recording and cache preserved for manual review\nto re-check ownership, run 'ox agent %s session recover --release-quarantine'", agentID)
}

// recheckQuarantinedSource re-runs the ownership check a quarantine stands on. A
// release must never go further than this check does: with the native file
// gone there is nothing left to check, and recovery would fall back to
// publishing the cache without any check at all.
func recheckQuarantinedSource(projectRoot string, state *session.RecordingState) error {
	if state.SessionFile == "" {
		return fmt.Errorf("cannot re-check: the recording names no native session file; it stays quarantined, discard it with 'ox agent %s session abort %s'", state.AgentID, session.GetSessionName(state.SessionPath))
	}
	snapshot, err := claudesource.Snapshot(state.SessionFile)
	if err != nil {
		return fmt.Errorf("cannot re-check: the native session file cannot be read (%w); it stays quarantined, discard it with 'ox agent %s session abort %s'", err, state.AgentID, session.GetSessionName(state.SessionPath))
	}
	repoRoot := state.WorkspacePath
	if repoRoot == "" {
		repoRoot = projectRoot
	}
	// a person asked for this release, so a clone nested in the repo counts
	err = claudesource.ValidateRecordedForRelease(state.SessionFile, repoRoot, state.AgentSessionID, state.StartOffset, snapshot)
	switch {
	case errors.Is(err, claudesource.ErrUntrustedSource):
		return fmt.Errorf("the native session still crosses repositories; it stays quarantined: %w", err)
	case err != nil:
		return fmt.Errorf("cannot re-check ownership right now; it stays quarantined: %w", err)
	}
	return nil
}

// validateRecordedSource is the ownership check a stop or a recovery publishes
// under. Only a person's explicit release uses the release rule, which counts a
// clone nested in the repository as the repository's own.
func validateRecordedSource(state *session.RecordingState, repoRoot string, startOffset int64, before os.FileInfo) error {
	if state.ReleasedByCoworker {
		return claudesource.ValidateRecordedForRelease(state.SessionFile, repoRoot, state.AgentSessionID, startOffset, before)
	}
	// the proof live capture kept on the recording: a transcript truncated since
	// may open on a turn outside the repo that capture already counted as its own
	rec := claudesource.Recording{Start: startOffset, StoodInRepo: state.StoodInRepo}
	return claudesource.ValidateRecorded(state.SessionFile, repoRoot, state.AgentSessionID, rec, before)
}

// loadQuarantinedForAgent lists an agent's quarantined recordings; tests
// replace it to change what is on disk between two reads.
var loadQuarantinedForAgent = session.LoadQuarantinedRecordingsForAgent

// releaseAndRecover re-checks a quarantined recording and, only if the check
// passes, recovers that recording. Its persisted quarantine stays in place
// until recovery clears the recording, keeping it out of active lookups.
//
// A session name picks the recording whichever AI coworker made it; without
// one, the agent's newest quarantined recording is released.
func releaseAndRecover(inst *agentinstance.Instance, projectRoot, sessionName string) error {
	var state *session.RecordingState
	if sessionName != "" {
		named, err := quarantinedRecordingNamed(projectRoot, sessionName)
		if err != nil {
			return err
		}
		state = named
	} else {
		held, err := loadQuarantinedForAgent(projectRoot, inst.AgentID)
		if err != nil {
			return fmt.Errorf("no recording state found: %w", err)
		}
		if len(held) == 0 {
			return fmt.Errorf("no quarantined recording to release for agent %s", inst.AgentID)
		}
		state = held[0] // newest; 'ox doctor' lists every one
	}
	return releaseRecording(inst, projectRoot, state)
}

// releaseRecording re-checks and recovers the quarantined recording state, the
// one its caller selected, under the agent that made it.
func releaseRecording(inst *agentinstance.Instance, projectRoot string, state *session.RecordingState) error {
	if state.AgentID != inst.AgentID {
		inst = &agentinstance.Instance{AgentID: state.AgentID}
	}
	if err := recheckQuarantinedSource(projectRoot, state); err != nil {
		return err
	}
	return recoverForRelease(inst, projectRoot, state)
}

// quarantinedRecordingNamed returns the quarantined recording whose folder is
// sessionName, as 'ox doctor' lists it.
func quarantinedRecordingNamed(projectRoot, sessionName string) (*session.RecordingState, error) {
	state, err := session.LoadQuarantinedRecordingNamed(projectRoot, sessionName)
	if err != nil {
		return nil, fmt.Errorf("no recording state found: %w", err)
	}
	if state != nil {
		return state, nil
	}
	return nil, fmt.Errorf("no quarantined recording named %s\nRun 'ox doctor' to list quarantined recordings", sessionName)
}

// runForExpiredQuarantineOwner runs the two commands 'ox doctor' prints for a
// quarantined recording, release and discard by name, when the recording's AI
// coworker instance has expired. An instance expires a day after its process
// exits, while a quarantined recording waits for review indefinitely. It
// reports handled=false, leaving lookupErr to stand, for any other command or
// an agent ID with no quarantined recording.
func runForExpiredQuarantineOwner(cmd *cobra.Command, agentID string, args []string, lookupErr error) (handled bool, err error) {
	if !errors.Is(lookupErr, agentinstance.ErrInstanceNotFound) && !errors.Is(lookupErr, agentinstance.ErrInstanceExpired) {
		return false, nil
	}
	if len(args) < 2 || args[0] != "session" {
		return false, nil
	}
	release, _ := cmd.Flags().GetBool("release-quarantine")
	sessionName := firstPositional(args[2:])
	switch {
	case args[1] == "recover" && release:
	case args[1] == "abort" && sessionName != "":
	default:
		return false, nil
	}
	projectRoot, err := findProjectRoot()
	if err != nil {
		return false, nil
	}
	inst := &agentinstance.Instance{AgentID: agentID}
	if sessionName == "" {
		held, err := loadQuarantinedForAgent(projectRoot, agentID)
		if err != nil || len(held) == 0 {
			return false, nil
		}
		if len(held) > 1 {
			return true, fmt.Errorf("agent %s has %d quarantined recordings; name the one to release: ox agent %s session recover --release-quarantine <session>\nRun 'ox doctor' to list them", agentID, len(held), agentID)
		}
		return true, releaseRecording(inst, projectRoot, held[0])
	}
	// only the agent's own quarantined recording, never another session that
	// shares the name
	named, err := quarantinedRecordingNamed(projectRoot, sessionName)
	if err != nil || named.AgentID != agentID {
		return false, nil
	}
	if args[1] == "abort" {
		if err := abortResolvesTo(projectRoot, sessionName, named.SessionPath); err != nil {
			return true, err
		}
		return true, runAgentSessionAbort(inst, cmd, []string{sessionName})
	}
	return true, releaseAndRecover(inst, projectRoot, sessionName)
}

// abortResolvesTo refuses a discard by name unless the name resolves to the
// quarantined recording at want, so another folder sharing the name in a
// higher-priority store is never deleted under the expired owner's check.
func abortResolvesTo(projectRoot, sessionName, want string) error {
	_, got, err := resolveSessionForAbort(projectRoot, sessionName)
	if err == nil && sameDir(got, want) {
		return nil
	}
	if got == "" {
		got = "nothing on this machine"
	}
	return fmt.Errorf("session %s resolves to %s, not the quarantined recording at %s; nothing was removed", sessionName, got, want)
}

// firstPositional returns args' leading positional argument, or "" when it is
// absent or a flag.
func firstPositional(args []string) string {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return ""
	}
	return args[0]
}

// runAgentSessionRecover recovers a stale/crashed session.
//
// When an AI coworker crashes or loses context, it may leave behind a stale
// .recording.json without properly running session stop. This command recovers
// whatever session data is available and uploads it to the ledger.
//
// Recovery strategy:
//  1. If the adapter session file still exists -> delegate to normal processAgentSession
//  2. If only cache raw.jsonl exists -> upload that directly to ledger
//  3. If no data exists -> clear stale state and warn
func runAgentSessionRecover(inst *agentinstance.Instance) error {
	return recoverAgentSession(inst, false)
}

// recoverAgentSession is runAgentSessionRecover, optionally releasing a
// quarantined recording first (see releaseAndRecover).
func recoverAgentSession(inst *agentinstance.Instance, releaseQuarantine bool) error {
	return recoverAgentSessionNamed(inst, releaseQuarantine, "")
}

// recoverAgentSessionNamed is recoverAgentSession; a release acts on the
// quarantined recording sessionName names, when given.
func recoverAgentSessionNamed(inst *agentinstance.Instance, releaseQuarantine bool, sessionName string) error {
	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("could not find project root: %w", err)
	}
	if releaseQuarantine {
		return releaseAndRecover(inst, projectRoot, sessionName)
	}

	// load stale recording state
	state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	if err != nil {
		return fmt.Errorf("no recording state found: %w", err)
	}

	if state == nil {
		held, err := session.LoadQuarantinedRecordingsForAgent(projectRoot, inst.AgentID)
		if err != nil {
			return fmt.Errorf("check for held recordings: %w", err)
		}
		if len(held) > 0 {
			return errors.New(quarantineHeldMessage(inst.AgentID))
		}
		const message = "No stale recording to recover"
		if cfg != nil && cfg.Text && !cfg.Review {
			_, err := fmt.Fprintln(os.Stdout, message)
			return err
		}
		return outputRecoverJSON(&sessionRecoverOutput{
			Success: true,
			Type:    "session_recover",
			AgentID: inst.AgentID,
			Message: message,
		})
	}
	return recoverRecording(inst, projectRoot, state)
}

// errNothingRecovered means a just-discovered transcript held no turns to publish.
var errNothingRecovered = errors.New("no turns to recover")

// recoverRecording recovers one recording, named by its state rather than
// looked up by agent.
func recoverRecording(inst *agentinstance.Instance, projectRoot string, state *session.RecordingState) error {
	// Cursor caches may still contain paused rows and pending native turns.
	// Its finalizer must prove the drain and mask before any recovery publishes
	// or clears the marker, including when the native file has not appeared.
	if state.AdapterName == "cursor" {
		// The PIDless watcher can still own raw.jsonl. Stop this exact recording
		// before waiting for ownership; its poll observes the durable marker
		// even when daemon IPC is unavailable. Pending sources stay recoverable.
		held := stopHoldsSession(projectRoot, state)
		now := time.Now().UTC()
		if err := session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(current *session.RecordingState) {
			if current.StoppedAt == nil {
				current.StoppedAt = &now
			}
			current.CursorFinalDrainPending = true
			if held {
				current.PublishingMode = config.SessionPublishingManual
			}
		}); err != nil {
			return fmt.Errorf("preserve pending Cursor recovery: %w", err)
		}
		if err := session.MarkExplicitStop(projectRoot, state.AgentID); err != nil {
			return fmt.Errorf("mark Cursor recovery stopped: %w", err)
		}
		stopSessionWatch(state)
		return recoverViaNormalStop(inst, projectRoot, state)
	}
	// An undiscovered source does not prove a header-only recording empty, so it
	// waits for retry. A cache that already holds captured turns is another
	// matter: each batch was ownership-checked as it was appended, so it
	// recovers from the cache like any other recording.
	discovered := false
	if state.AdapterName == "claude-code" && state.SessionFile == "" && state.WatchMode != "tail" &&
		(state.SessionPath == "" || !session.HasSubstantiveEntries(filepath.Join(state.SessionPath, ledgerFileRaw))) {
		sf, findErr := discoverNativeSessionFile(projectRoot, state)
		if findErr != nil {
			return fmt.Errorf("claude session file not found or not accepted for %s (%w); nothing was published.\n%s",
				firstNonEmpty(state.WorkspacePath, projectRoot), findErr, undiscoveredSessionNextSteps(state, findErr))
		}
		state.SessionFile = sf
		discovered = true
	}

	slog.Info("recovering stale session", "agent_id", state.AgentID, "session_path", state.SessionPath)

	// strategy 1: adapter session file still exists -- use normal processing
	if state.SessionFile != "" {
		_, err := os.Stat(state.SessionFile)
		if err == nil {
			slog.Info("adapter session file found, using normal stop flow")
			if discovered {
				return recoverDiscoveredViaNormalStop(inst, projectRoot, state)
			}
			return recoverViaNormalStop(inst, projectRoot, state)
		}
		if discovered {
			// the cache holds no turns, so it cannot stand in for a transcript
			// that vanished after discovery
			return fmt.Errorf("claude session file %s cannot be read (%w); nothing was published.\n%s",
				state.SessionFile, err, undiscoveredSessionNextSteps(state, nil))
		}
	}

	// strategy 2: cache raw.jsonl exists -- upload directly
	if state.SessionPath != "" {
		rawPath := filepath.Join(state.SessionPath, ledgerFileRaw)
		if _, err := os.Stat(rawPath); err == nil {
			slog.Info("cache raw.jsonl found, recovering from cache")
			return recoverFromCache(inst, projectRoot, state, rawPath)
		}
	}

	// strategy 3: no recoverable data -- clear state and warn
	_ = session.ClearRecordingStateAt(state.SessionPath, state.SessionID)

	output := &sessionRecoverOutput{
		Success: true,
		Type:    "session_recover",
		AgentID: inst.AgentID,
		Message: "stale recording cleared (no recoverable session data found)",
	}
	return outputRecoverJSON(output)
}

// recoverViaNormalStop uses the adapter's normal finalization and session stop flow.
func recoverViaNormalStop(inst *agentinstance.Instance, projectRoot string, state *session.RecordingState) error {
	return recoverViaNormalStopWithRelease(inst, projectRoot, state, false, false)
}

// recoverDiscoveredViaNormalStop is recoverViaNormalStop for a transcript found
// only now. Discovery by session ID does not compare turn times with the
// recording's start, so a transcript that yields no turns keeps the recording.
func recoverDiscoveredViaNormalStop(inst *agentinstance.Instance, projectRoot string, state *session.RecordingState) error {
	return recoverViaNormalStopWithRelease(inst, projectRoot, state, false, true)
}

func recoverViaNormalStopWithRelease(inst *agentinstance.Instance, projectRoot string, state *session.RecordingState, releaseQuarantine, requireEntries bool) error {
	// process session through the normal pipeline. Hold the raw.jsonl writer's
	// file lock so this never races a hook or watcher still appending a batch
	// under the same lock -- the recording may not actually be dead.
	//
	// The state handed in was loaded BEFORE the wait. A writer that held the
	// lock may have committed a batch and advanced the cursor in the meantime;
	// reconciling its journal against the stale cursor would truncate a
	// committed batch, or re-import it and drop its redaction checkpoint.
	// Reload under the lock, exactly as the stop path does.
	var result *agentSessionResult
	err := fileutil.WithFileLock(context.Background(), filepath.Join(state.SessionPath, "raw.jsonl"), func() error {
		latest, reloadErr := reloadRecordingForFinalDrain(projectRoot, state)
		if reloadErr != nil {
			return reloadErr
		}
		if releaseQuarantine {
			if err := recheckQuarantinedSource(projectRoot, latest); err != nil {
				return err
			}
			latest.SourceRejected = false
			latest.ReleasedByCoworker = true // in memory only: the publish rechecks under the same rule
		}
		var processErr error
		if result, processErr = processAgentSession(projectRoot, latest); processErr != nil {
			return processErr
		}
		if requireEntries && result.EntryCount == 0 {
			return errNothingRecovered
		}
		// Clear before releasing the lock, and clear THIS recording. A hook
		// queued on the lock re-reads the state once it gets in; if the state
		// were still there it would append a batch that nothing will ever
		// finalize, and recovery would then delete the evidence it exists.
		if clearErr := session.ClearRecordingStateAt(latest.SessionPath, latest.SessionID); clearErr != nil {
			return fmt.Errorf("clear recovered recording state: %w", clearErr)
		}
		return nil
	})
	if errors.Is(err, errNothingRecovered) {
		return fmt.Errorf("claude session file %s has no turns since the recording started; nothing was published.\n%s",
			state.SessionFile, undiscoveredSessionNextSteps(state, nil))
	}
	if err != nil {
		if errors.Is(err, claudesource.ErrUntrustedSource) {
			if markErr := session.QuarantineSourceAt(state.SessionPath, state.SessionID, err.Error()); markErr != nil {
				return fmt.Errorf("quarantine untrusted recovery source: %w", errors.Join(err, markErr))
			}
		}
		_ = doctor.SetNeedsDoctorAgent(projectRoot)
		return fmt.Errorf("failed to process session: %w", err)
	}

	output := &sessionRecoverOutput{
		Success:          true,
		Type:             "session_recover",
		AgentID:          inst.AgentID,
		SessionName:      result.SessionName,
		RawPath:          result.RawPath,
		EntryCount:       result.EntryCount,
		Uploaded:         result.LedgerSessionDir != "",
		SummaryPrompt:    result.SummaryPrompt,
		Message:          "session recovered via normal processing",
		LedgerSessionDir: result.LedgerSessionDir,
	}
	return outputRecoverJSON(output)
}

// withCachedRecordingForRecovery runs fn on the recording as it stands once the
// capture lock is ours, with any pending append journal already settled against
// its current cursor. Everything that reads, publishes, discards, or clears the
// cached recording runs inside it: "recover" is pointed at recordings that only
// LOOK dead, and a capture that slipped in after the read would be left out of
// the upload and then orphaned by the clear.
func withCachedRecordingForRecovery(projectRoot string, state *session.RecordingState, rawPath string, fn func(latest *session.RecordingState) error) error {
	return fileutil.WithFileLock(context.Background(), rawPath, func() error {
		latest, err := reloadRecordingForFinalDrain(projectRoot, state)
		if err == nil {
			if latest.SourceRejected {
				// quarantined after the caller's check: nothing may read,
				// publish, or discard the cache until a coworker reviews it
				return fmt.Errorf("claude source has untrusted repository ownership; cache preserved for manual review")
			}
			err = session.RecoverRawAppendAt(rawPath, latest.SourceOffset, latest.TranscriptEpoch)
		}
		if err != nil {
			// Fail closed and keep the recording: an unprovable journal must not
			// be uploaded, and clearing state would discard the only cursor that
			// can later prove it.
			_ = doctor.SetNeedsDoctorAgent(projectRoot)
			return fmt.Errorf("failed to reconcile cached session before recovery: %w", err)
		}
		return fn(latest)
	})
}

// withCachedRecordingForPublication is withCachedRecordingForRecovery for what
// publishes (or holds) the cache: on the recording as reloaded under the lock, it
// first refuses one whose stop left its tail owed (refuseOwedTail). Discarding
// the cache does not publish it, and does not ask.
func withCachedRecordingForPublication(projectRoot string, state *session.RecordingState, rawPath string, fn func(latest *session.RecordingState) error) error {
	return withCachedRecordingForRecovery(projectRoot, state, rawPath, func(latest *session.RecordingState) error {
		if err := refuseOwedTail(latest); err != nil {
			return err
		}
		return fn(latest)
	})
}

// clearRecoveredRecording clears a held recovery's recording state. A variable
// so tests can make it fail.
var clearRecoveredRecording = session.ClearRecordingStateAt

// recoverFromCache uploads raw.jsonl from cache when the adapter file is gone.
// raw.jsonl is the source of truth -- all other artifacts (events, summary)
// can be regenerated from it. This ensures no session data is lost even when
// the AI coworker's original session file has been cleaned up.
//
// Interactive terminals get a confirmation prompt before uploading.
// Non-interactive contexts (agents) auto-upload for backward compatibility.
func recoverFromCache(inst *agentinstance.Instance, projectRoot string, state *session.RecordingState, rawPath string) error {
	if state.SourceRejected {
		return fmt.Errorf("claude source has untrusted repository ownership; cache preserved for manual review")
	}
	// Recordings persisted by older discovery code may name a foreign source
	// whose native file is gone; the binding still decides what may publish.
	if err := session.CheckNativeSourceBinding(state); err != nil {
		return fmt.Errorf("%w; cache preserved for manual review", err)
	}
	// A crash between a batch write and its cursor commit leaves unacknowledged
	// bytes on raw.jsonl, possibly holding credential output whose redaction
	// checkpoint never landed. Nothing reads the file before that is settled:
	// what is read here is what gets published.
	//
	// The lock is NOT held across the prompt below -- a human decision can take
	// minutes and a live hook gives up on the lock after seconds. So this first
	// pass only sizes the prompt; publishing re-takes the lock and re-reads.
	var entryCount int
	var held bool
	err := withCachedRecordingForPublication(projectRoot, state, rawPath, func(latest *session.RecordingState) error {
		stored, readErr := session.ReadSessionFromPath(rawPath)
		if readErr != nil {
			return unreadableCachedSessionError(projectRoot, latest, readErr)
		}
		entryCount = len(stored.Entries)
		// Held on this machine (session_publishing: manual, now or at start):
		// recovered locally, never uploaded. The hold goes on before the
		// recording is cleared, and both happen under the capture lock, so a
		// queued hook never sees a finalized recording as live (GH #1093).
		if !stopHoldsSession(projectRoot, latest) {
			return nil
		}
		name := session.GetSessionName(latest.SessionPath)
		// 'ox session upload' later publishes from raw.jsonl alone, so the
		// native session IDs and trace boundaries the recording collected
		// after start go onto it before the recording state is cleared.
		if err := session.StampRawCarrier(rawPath, session.CarrierStamp{
			NativeSessions: latest.NativeSessions,
			StoppedAt:      session.ResolveStoppedAt(latest.StoppedAt, rawPath, time.Now()),
			TraceCapture:   latest.Trace,
		}); err != nil {
			return fmt.Errorf("record recovered session %s details before holding it: %w", name, err)
		}
		if err := session.WriteHoldMarker(latest.SessionPath, session.HoldManualPublishing, "recover"); err != nil {
			return fmt.Errorf("hold recovered session %s: %w", name, err)
		}
		held = true
		if err := clearRecoveredRecording(latest.SessionPath, latest.SessionID); err != nil {
			return fmt.Errorf("held recovered session %s, but could not clear its recording state: %w", name, err)
		}
		return nil
	})
	if err != nil {
		return err
	}

	if held {
		name := session.GetSessionName(state.SessionPath)
		return outputRecoverJSON(&sessionRecoverOutput{
			Success:     true,
			Type:        "session_recover",
			AgentID:     inst.AgentID,
			RawPath:     rawPath,
			EntryCount:  entryCount,
			SessionName: name,
			Message:     heldSessionWarning(name),
		})
	}

	// interactive confirmation: prompt human users before uploading orphaned sessions
	if recoverPromptsEnabled() {
		prompt := fmt.Sprintf("Found orphaned session from %s (%d entries). Upload to ledger?",
			state.StartedAt.Format("2006-01-02 15:04"), entryCount)
		if !recoverConfirm(prompt, false) {
			// user declined -- offer to discard
			if recoverConfirm("Discard the orphaned session data?", false) {
				if err := discardCachedRecording(projectRoot, state, rawPath); err != nil {
					return err
				}
				output := &sessionRecoverOutput{
					Success: true,
					Type:    "session_recover",
					AgentID: inst.AgentID,
					Message: "orphaned session discarded",
				}
				return outputRecoverJSON(output)
			}
			// user declined both upload and discard -- leave data in place
			output := &sessionRecoverOutput{
				Success:     true,
				Type:        "session_recover",
				AgentID:     inst.AgentID,
				RawPath:     rawPath,
				EntryCount:  entryCount,
				SessionName: session.GetSessionName(state.SessionPath),
				Message:     "recovery skipped (session data preserved locally)",
			}
			return outputRecoverJSON(output)
		}
	}

	var output *sessionRecoverOutput
	err = withCachedRecordingForPublication(projectRoot, state, rawPath, func(latest *session.RecordingState) error {
		var publishErr error
		output, publishErr = publishCachedRecording(inst, projectRoot, latest, rawPath)
		return publishErr
	})
	if err != nil {
		return err
	}
	// The recording is cleared and no stop will close its live stream: left
	// open, SageOx showed it live until the server's 72 h auto-finish.
	// Requested after the clear, so a hook still capturing cannot spool behind it.
	liveSessionCloseEnded(state)
	return outputRecoverJSON(output)
}

// discardCachedRecording drops the recording the coworker chose to discard, and
// only that one: the prompt it answers to was shown without the lock held.
func discardCachedRecording(projectRoot string, state *session.RecordingState, rawPath string) error {
	return withCachedRecordingForRecovery(projectRoot, state, rawPath, func(latest *session.RecordingState) error {
		// The coworker asked for this transcript to be gone, so a removal that
		// fails is an error, never "discarded": RemoveAll deletes what it can
		// and reports the first entry it could not, which names what is left.
		// The state file lives inside SessionPath and goes with it; the clear
		// below only matters if a concurrent state update wrote it back.
		if err := os.RemoveAll(latest.SessionPath); err != nil {
			return fmt.Errorf("remove cached recording: %w", err)
		}
		return session.ClearRecordingStateAt(latest.SessionPath, latest.SessionID)
	})
}

// unreadableCachedSessionError reports a cached transcript that could not be
// read, and deliberately leaves the recording in place. The read can fail for
// reasons that pass (permissions, a filesystem hiccup); clearing the state would
// orphan the transcript for good, and nothing else points at it. Discarding it is
// the coworker's call, so the error says how.
func unreadableCachedSessionError(projectRoot string, state *session.RecordingState, readErr error) error {
	_ = doctor.SetNeedsDoctorAgent(projectRoot)
	return fmt.Errorf("failed to read cached session: %w\nrecording state preserved; retry 'ox agent %s session recover', or discard it with 'ox agent %s session abort'",
		readErr, state.AgentID, state.AgentID)
}

// ownRecoveredUpload marks the cached recording as an owed upload. The marker
// tells every retry that the transcript already carries what only the recording
// state knew, so that goes onto it first: a retry would drop the traces.
func ownRecoveredUpload(rawPath, sessionID string, state *session.RecordingState) error {
	if err := session.StampRawCarrier(rawPath, session.CarrierStamp{
		NativeSessions: state.NativeSessions,
		StoppedAt:      session.ResolveStoppedAt(state.StoppedAt, rawPath, time.Now()),
		TraceCapture:   state.Trace,
	}); err != nil {
		return fmt.Errorf("record recovered session details: %w", err)
	}
	if err := session.WriteUploadRetryPending(filepath.Dir(rawPath), sessionID); err != nil {
		return fmt.Errorf("record pending session upload: %w", err)
	}
	return nil
}

// publishCachedRecording uploads the cached raw.jsonl and clears the recording.
// The caller holds the capture lock with the journal settled, and keeps holding
// it until this returns: the bytes read here are the bytes published, and the
// recording cleared is the one they came from.
func publishCachedRecording(inst *agentinstance.Instance, projectRoot string, state *session.RecordingState, rawPath string) (*sessionRecoverOutput, error) {
	if err := maskCachedRecordingForPublication(rawPath, projectRoot, state); err != nil {
		return nil, err
	}
	stored, err := session.ReadSessionFromPath(rawPath)
	if err != nil {
		return nil, unreadableCachedSessionError(projectRoot, state, err)
	}
	entryCount := len(stored.Entries)
	entries := convertStoredMapEntries(stored.Entries)
	// Legacy cache bytes may predate redaction. Returned summary prompts must
	// follow the same policy as the persisted copy, including offline recovery.
	preview, err := session.NewRawStreamWriter(io.Discard, projectRoot)
	if err != nil {
		return nil, fmt.Errorf("validate cached recording policy: %w", err)
	}
	if err := preview.WriteEntries(entries); err != nil {
		return nil, fmt.Errorf("redact cached recording entries: %w", err)
	}

	// resolve ledger path for upload
	ledgerPath, ledgerErr := resolveLedgerPath()

	sessionName := session.GetSessionName(state.SessionPath)
	startMinted := state.SessionID
	if startMinted == "" {
		startMinted = session.ReadHeaderSessionID(rawPath)
	}
	var ledgerSessionDir string
	var uploaded bool
	nameTaken := false // another session had the name on the remote

	if ledgerErr == nil {
		ledgerSessionDir = filepath.Join(ledgerPath, "sessions", sessionName)
		if err := session.CheckLedgerSessionDestination(ledgerSessionDir, sessionName, startMinted); err != nil {
			_ = doctor.SetNeedsDoctorAgent(projectRoot)
			return nil, err
		}
		if err := os.MkdirAll(ledgerSessionDir, 0755); err != nil {
			slog.Warn("create ledger session dir failed", "error", err)
		} else {
			// Re-run legacy content through the canonical boundary; copying bytes
			// assumes an older writer enforced protections that may not have existed.
			dstPath := filepath.Join(ledgerSessionDir, ledgerFileRaw)
			if err := copyRecoveredRawSession(rawPath, dstPath, projectRoot); err != nil {
				_ = doctor.SetNeedsDoctorAgent(projectRoot)
				return nil, fmt.Errorf("persist guarded recovered recording: %w", err)
			}

			// copy other artifacts if they exist in cache. A paused recording's
			// artifacts are copied only when written after its mask, and stale
			// ones in a reused Ledger directory are removed so none can publish.
			cacheDir := filepath.Dir(rawPath)
			paused := recordingHasPause(state)
			for _, name := range []string{ledgerFileSummaryMD, ledgerFileSessionMD, "summary.json"} {
				src := filepath.Join(cacheDir, name)
				dst := filepath.Join(ledgerSessionDir, name)
				if paused && !artifactPostdatesMask(rawPath, src) {
					_ = os.Remove(dst)
					continue
				}
				if srcData, err := os.ReadFile(src); err == nil {
					_ = os.WriteFile(dst, srcData, 0644)
				}
			}

			// LFS upload + meta.json + commit+push
			fileRefs, uploadErr := uploadSessionLFS(projectRoot, ledgerSessionDir)
			if uploadErr != nil {
				slog.Warn("LFS upload failed during recovery", "error", uploadErr)
				_ = doctor.SetNeedsDoctorAgent(projectRoot)
			} else {
				// preserve any pre-existing ses_<UUIDv7> on retry: if a prior
				// recovery attempt already wrote meta.json (or an earlier
				// publish stamped one and crashed mid-push), reuse that
				// SessionID rather than minting a fresh one. Non-NotExist
				// read errors are fatal — see PreservedSessionID doc.
				// Also supersedes a draft placeholder if one was published
				// for this session before the agent died: the recovered
				// upload is authoritative, and a surviving draft-era artifact
				// (e.g. a server-authored summary of the zero-turn draft)
				// must not ride along. Reads the id before purging.
				preservedID, _, preserveErr := supersedeDraftForFinalize(ledgerPath, sessionName)
				if preserveErr != nil {
					slog.Warn("read existing meta.json failed during recovery; skipping write to avoid SessionID rotation", "error", preserveErr)
					_ = doctor.SetNeedsDoctorAgent(projectRoot)
				} else {
					// durable ID via the shared resolver: preserved meta.json ID
					// wins; start-minted comes from state, falling back to the
					// raw-header carrier (state may predate the SessionID field
					// after a mid-recording binary upgrade). Only mints fresh
					// when neither source has one. Resolved before the builder
					// is constructed so sessionMetaBase always receives the
					// final ID.
					sessionID := session.ResolveOrMintSessionID(preservedID, startMinted)

					// before anything is published, as at stop: a push can move
					// the session to another folder, and only this marker then
					// gets the local copy retried. The recording stays as it is.
					if err := ownRecoveredUpload(rawPath, sessionID, state); err != nil {
						_ = doctor.SetNeedsDoctorAgent(projectRoot)
						return nil, err
					}

					displayName := identity.AttributionDisplayName(endpoint.GetForProject(projectRoot), config.GetDisplayName())
					metaBuilder := sessionMetaBase(sessionName, displayName, state.AgentID, state.AdapterName, state.StartedAt, projectRoot, sessionID).
						EntryCount(entryCount).
						StopReason(session.StopReasonRecovered).
						ContinuedFromSessionID(state.ContinuedFromSessionID).
						ProducedCommits(state.ProducedCommits).
						ProducedPlans(state.ProducedPlans).
						NativeSessions(state.NativeSessions).
						StoppedAt(session.ResolveStoppedAt(state.StoppedAt, rawPath, time.Now())).
						WithFiles(fileRefs)
					meta := metaBuilder.Build()
					if err := lfs.WriteSessionMeta(ledgerSessionDir, meta); err != nil {
						slog.Warn("write meta.json failed", "error", err)
						_ = doctor.SetNeedsDoctorAgent(projectRoot)
					} else {
						sessionsDir := filepath.Join(ledgerPath, "sessions")
						_ = ensureSessionsGitignore(sessionsDir)
						if err := commitAndPushLedger(ledgerPath, sessionName); err != nil {
							slog.Warn("commit+push failed during recovery", "error", err)
							// its rebase may have separated the sessions before it failed
							nameTaken = nameTakenDuringPush(ledgerSessionDir, sessionID) != nil
							_ = doctor.SetNeedsDoctorAgent(projectRoot)
						} else if err := nameTakenDuringPush(ledgerSessionDir, sessionID); err != nil {
							nameTaken = true
							slog.Warn("recovered session needs one more retry", "error", err)
							_ = doctor.SetNeedsDoctorAgent(projectRoot)
						} else {
							uploaded = true
							_ = os.Remove(filepath.Join(filepath.Dir(rawPath), session.UploadRetryPendingFile))
							// same uploaded-notify as the stop path: without it a
							// registered session recovers into a /c/ page stuck
							// "in progress" forever. Misses are logged, not
							// surfaced — recover has no live agent to task.
							if misses := finalizeLinkageAfterPush(projectRoot, ledgerSessionDir, meta, sessionName); len(misses) > 0 {
								slog.Info("recovered session has PR-link misses", "session", sessionName, "count", len(misses))
							}
						}
					}
				}
			}
		}
	} else {
		_ = doctor.SetNeedsDoctorAgent(projectRoot)
		slog.Warn("no ledger available for recovery upload", "error", ledgerErr)
	}

	// build summary prompt for the agent to generate summary.json
	var summaryPrompt string
	if len(entries) > 0 && !nameTaken { // the folder it would name is another session's
		summaryPrompt = session.BuildSummaryPrompt(entries, rawPath, ledgerSessionDir)

		// write needs-summary marker
		cacheDir := filepath.Dir(rawPath)
		_ = session.WriteNeedsSummaryMarker(cacheDir, rawPath, ledgerSessionDir)
	}

	// clear stale recording state -- this recording, while the lock is still
	// held. A clear that fails is not a recovery: the recording is still live, so
	// a later hook would append to a published session and the next recover
	// would publish it again.
	if err := session.ClearRecordingStateAt(state.SessionPath, state.SessionID); err != nil {
		_ = doctor.SetNeedsDoctorAgent(projectRoot)
		return nil, fmt.Errorf("clear recovered recording state: %w", err)
	}

	// keep cache alive — raw.jsonl in ledger becomes an LFS stub after push,
	// but push-summary needs to read it. Cache is pruned later by
	// clearNeedsSummaryMarkerForSession after push-summary completes.

	if !uploaded {
		ledgerSessionDir = ""
	}

	output := &sessionRecoverOutput{
		Success:          true,
		Type:             "session_recover",
		AgentID:          inst.AgentID,
		SessionName:      sessionName,
		RawPath:          rawPath,
		EntryCount:       entryCount,
		Uploaded:         uploaded,
		SummaryPrompt:    summaryPrompt,
		Message:          "session recovered from cache",
		LedgerSessionDir: ledgerSessionDir,
	}
	return output, nil
}

// maskCachedRecordingForPublication is shared by incremental stop and cache-only
// recovery. Lifecycle seqs count entries, not header/footer records or a native
// record's optional seq field. Refuse a shortened or malformed cache rather than
// apply those boundaries to a different entry sequence. The atomic replacement
// leaves the cache intact on parsing, policy, or lifecycle validation failure.
func maskCachedRecordingForPublication(rawPath, projectRoot string, state *session.RecordingState) error {
	if state.AdapterName == "cursor" {
		return nil // Cursor's native finalizer already applied the lifecycle.
	}
	if !recordingHasPause(state) {
		return nil
	}
	return copyRawSessionForPublication(rawPath, rawPath, projectRoot, state)
}

// stagePublicationMask writes the masked form of the recording beside raw.jsonl,
// as a snapshot, and leaves raw.jsonl as it is: the append-only cache and its
// checkpoint stay consistent for recovery for as long as a step that can still
// fail has not succeeded. "" when there is nothing to stage (no pause, Cursor,
// or a cache an earlier attempt already masked). Hand it off with
// publishStagedMask only once every fatal step is behind.
func stagePublicationMask(cachePath, projectRoot string, state *session.RecordingState) (snapshot string, mask publicationMask, err error) {
	if state.AdapterName == "cursor" || !recordingHasPause(state) {
		return "", mask, nil
	}
	original, err := countCachedEntries(cachePath)
	if err != nil {
		return "", mask, err
	}
	if original != state.EntryCount && alreadyMasked(cachePath, state.EntryCount, original) {
		return "", mask, nil // a mask an earlier attempt already published
	}
	snapshot = cachePath + ".publication"
	if err := copyRawSessionForPublication(cachePath, snapshot, projectRoot, state); err != nil {
		_ = os.Remove(snapshot)
		return "", mask, err
	}
	retained, _ := countCachedEntries(snapshot) // the copy above just wrote it, and validated it
	return snapshot, publicationMask{Original: original, Retained: retained}, nil
}

// publishStagedMask makes the staged snapshot the cache: the mask is recorded
// (a retry can tell its own masked cache), then the snapshot replaces the cache
// in one rename.
func publishStagedMask(cachePath, snapshot string, mask publicationMask) error {
	data, _ := json.Marshal(mask)
	if err := os.WriteFile(publicationMaskPath(cachePath), data, 0o600); err != nil {
		return fmt.Errorf("record publication mask: %w", err)
	}
	if err := os.Rename(snapshot, cachePath); err != nil {
		return fmt.Errorf("publish masked recording: %w", err)
	}
	return nil
}

// countCachedEntries is how many entries a cached recording holds: every record
// but its header, footers and metadata.
func countCachedEntries(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("open cached recording: %w", err)
	}
	defer f.Close()
	decoder := json.NewDecoder(f)
	count := 0
	for {
		var record map[string]any
		if err := decoder.Decode(&record); err == io.EOF {
			return count, nil
		} else if err != nil {
			return 0, fmt.Errorf("cached recording is not valid JSONL")
		}
		if _, meta := record["_meta"].(map[string]any); meta || record["type"] == "header" || record["type"] == "footer" {
			continue
		}
		count++
	}
}

func recordingHasPause(state *session.RecordingState) bool {
	for _, event := range state.Lifecycle {
		if event.Action == session.LifecycleActionPause {
			return true
		}
	}
	return false
}

// publicationMask records an in-place mask of raw.jsonl, so a retry after a
// failed upload can tell its own masked cache from an unrelated shortened one.
type publicationMask struct {
	Original int `json:"original"`
	Retained int `json:"retained"`
}

func publicationMaskPath(rawPath string) string { return rawPath + ".publication-mask" }

// artifactPostdatesMask reports whether a cached artifact was written after
// raw.jsonl was masked, and so derives from retained entries only.
func artifactPostdatesMask(rawPath, artifactPath string) bool {
	mask, err := os.Stat(publicationMaskPath(rawPath))
	if err != nil {
		return false
	}
	artifact, err := os.Stat(artifactPath)
	return err == nil && artifact.ModTime().After(mask.ModTime())
}

func alreadyMasked(rawPath string, checkpoint, current int) bool {
	data, err := os.ReadFile(publicationMaskPath(rawPath))
	if err != nil {
		return false
	}
	var m publicationMask
	return json.Unmarshal(data, &m) == nil && m.Original == checkpoint && m.Retained == current
}

// copyRecoveredRawSession preserves every native record and framing field while
// applying current policy. Lifecycle masking happens before any recovery preview
// or copy. Parse/policy failures leave the destination intact.
func copyRecoveredRawSession(sourcePath, destinationPath, projectRoot string) error {
	return copyRawSessionForPublication(sourcePath, destinationPath, projectRoot, nil)
}

func copyRawSessionForPublication(sourcePath, destinationPath, projectRoot string, state *session.RecordingState) error {
	source, err := os.Open(sourcePath)
	if err != nil {
		return fmt.Errorf("open cached recording: %w", err)
	}
	defer source.Close()
	temporary, err := os.CreateTemp(filepath.Dir(destinationPath), ".recovered-*.jsonl")
	if err != nil {
		return fmt.Errorf("create guarded recovery temporary: %w", err)
	}
	defer os.Remove(temporary.Name())
	defer temporary.Close()
	writer, err := session.NewRawStreamWriter(temporary, projectRoot)
	if err != nil {
		return fmt.Errorf("validate recovered recording policy: %w", err)
	}
	decoder := json.NewDecoder(source)
	decoder.UseNumber()
	var records []map[string]any
	var entryPositions []int
	for {
		var record map[string]any
		if err := decoder.Decode(&record); err == io.EOF {
			break
		} else if err != nil {
			// Decoder errors may quote source bytes. A malformed recording is
			// repairable local data, never safe content for a terminal diagnostic.
			return fmt.Errorf("cached recording is not valid JSONL")
		}
		if record == nil {
			return fmt.Errorf("cached recording is not a JSONL object")
		}
		if state == nil {
			if err := writer.WriteRaw(record); err != nil {
				return fmt.Errorf("redact recovered recording: %w", err)
			}
			continue
		}
		records = append(records, record)
		if record["type"] == "header" || record["type"] == "footer" {
			continue
		}
		if _, ok := record["_meta"].(map[string]any); ok {
			continue
		}
		// Track record positions separately from lifecycle entry positions,
		// preserving native fields and integer precision in the original maps.
		entryPositions = append(entryPositions, len(records)-1)
	}

	originalCount := len(entryPositions)
	retained := make(map[int]bool, originalCount)
	if state != nil {
		if sourcePath == destinationPath && originalCount != state.EntryCount && alreadyMasked(sourcePath, state.EntryCount, originalCount) {
			return nil
		}
		if originalCount != state.EntryCount {
			return fmt.Errorf("publication aborted: cached entry count does not match lifecycle checkpoint")
		}
		previousSeq := 0
		for _, event := range state.Lifecycle {
			if event.Seq < previousSeq || event.Seq > originalCount {
				return fmt.Errorf("publication aborted: invalid lifecycle sequence")
			}
			previousSeq = event.Seq
		}
		ranges := session.BuildSegmentRanges(state.Lifecycle)
		for entryIndex, recordIndex := range entryPositions {
			if !session.IsSeqExcluded(entryIndex, ranges) {
				retained[recordIndex] = true
			}
		}
		if msg := validateMaskInvariant(originalCount, len(retained), state.Lifecycle); msg != "" {
			return fmt.Errorf("publication aborted: %s", msg)
		}
		published := make([]bool, originalCount)
		for entryIndex, recordIndex := range entryPositions {
			published[entryIndex] = retained[recordIndex]
		}
		if msg := validateMaskPositions(published, state.Lifecycle); msg != "" {
			return fmt.Errorf("publication aborted: %s", msg)
		}
	}

	// Headers and carrier footers are not part of the lifecycle sequence.
	// Keep their relative order, but replace the entry stream with the mask's
	// retained maps. Never serialize an excluded entry, even as a placeholder.
	for i, record := range records {
		_, meta := record["_meta"].(map[string]any)
		if record["type"] != "header" && record["type"] != "footer" && !meta && !retained[i] {
			continue
		}
		if state != nil && record["type"] == "footer" {
			if _, ok := record["entry_count"]; ok {
				record["entry_count"] = len(retained)
			}
		}
		if err := writer.WriteRaw(record); err != nil {
			return fmt.Errorf("redact recovered recording: %w", err)
		}
	}
	if err := temporary.Sync(); err != nil {
		return fmt.Errorf("sync recovered recording: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close recovered recording: %w", err)
	}
	if state != nil && sourcePath == destinationPath {
		// Written before the rename: a crash in between leaves the unmasked
		// cache, whose count still matches the checkpoint, so it is masked again.
		mask, _ := json.Marshal(publicationMask{Original: originalCount, Retained: len(retained)})
		if err := os.WriteFile(publicationMaskPath(destinationPath), mask, 0o600); err != nil {
			return fmt.Errorf("record publication mask: %w", err)
		}
	}
	if err := os.Rename(temporary.Name(), destinationPath); err != nil {
		return fmt.Errorf("publish recovered recording snapshot: %w", err)
	}
	return nil
}

func outputRecoverJSON(output *sessionRecoverOutput) error {
	return cli.PrintJSONTo(os.Stdout, output)
}

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/doctor"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/plan"
	"github.com/sageox/ox/internal/proc"
	"github.com/sageox/ox/internal/repotools"
	"github.com/sageox/ox/internal/runtime"
	"github.com/sageox/ox/internal/selfexec"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/sageox/ox/internal/session/pipeline"
	"github.com/sageox/ox/internal/telemetry"
	"github.com/sageox/ox/internal/useragent"
	"github.com/sageox/ox/internal/version"
	"github.com/sageox/ox/pkg/adapterprotocol"
)

// Agent UX Decision: JSON is the default output format for session commands.
//
// Why: Session commands are typically called by agents to get file paths and
// metadata. Text output was verbose and required parsing. Agents are the primary
// consumers of these commands.
//
// Flag behavior:
//
//	--text:   Human-readable output for developers reviewing session results
//	--review: Security audit mode showing both human summary and machine output
//	--json:   Explicit JSON (same as default, for clarity)
//
// Priority (highest to lowest):
//  1. --review: outputs both human summary and JSON
//  2. --text: outputs human-readable text only
//  3. default: outputs full JSON

// sessionStartGuidance is behavioral guidance for agents during a recorded session.
// Returned in the session start JSON so all coding agents (not just Claude Code) receive it.
const sessionStartGuidance = `During this recorded session:
1. Plan capture: After creating or revising a plan, immediately save it with: cat <plan-file> | ox agent <id> session plan
2. After stopping: Check the session stop output for plan_path. If empty and you created a plan, save it now with: cat <plan-file> | ox agent <id> session plan
3. Session boundaries: One plan per session. If work shifts to an unrelated feature, suggest stopping this session and starting a new one.
Troubleshooting: If 'session already active' error, run session stop first. If agent ID missing, run 'ox agent prime'. If not initialized, run 'ox init'.`

// sessionStopGuidance is behavioral guidance returned in the session stop JSON output.
const sessionStopGuidance = `Session stopped and saved. Check the summary_prompt field — if present, follow its instructions to generate and push a rich summary. If summary generation fails, the session data is safe; run 'ox agent <id> doctor' to recover.`

// ledger artifact filenames — aliases for backward compat within package main.
// Canonical definitions live in internal/session/pipeline.
const (
	ledgerFileRaw       = pipeline.LedgerFileRaw
	ledgerFileSummaryMD = pipeline.LedgerFileSummaryMD
	ledgerFileSessionMD = pipeline.LedgerFileSessionMD
	ledgerFilePlan      = pipeline.LedgerFilePlan
)

// genericFormatHint shows the expected JSONL format for generic adapter session files.
const genericFormatHint = `{"type":"user","content":"Fix the login bug","timestamp":"2026-03-05T19:32:01Z"}
{"type":"assistant","content":"I'll investigate the auth flow...","timestamp":"2026-03-05T19:32:05Z"}
{"type":"tool","content":"PASS","tool_name":"bash","tool_input":"go test ./...","timestamp":"2026-03-05T19:32:10Z"}`

// sessionStartOutput aliases pipeline.StartOutput for backward compat within package main.
type sessionStartOutput = pipeline.StartOutput

// runAgentSessionStart starts recording a session for the agent.
// Usage: ox agent <id> session start [--title "..."]
func runAgentSessionStart(inst *agentinstance.Instance, args []string) error {
	// verify redaction signature before starting - warn if tampered
	warnIfRedactionSignatureInvalid()

	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("could not find project root: %w", err)
	}

	// verify SageOx is initialized in this project
	if !config.IsInitialized(projectRoot) {
		return errkind.Errorf(errkind.NotInitialized, "SageOx not initialized in this project\nRun 'ox init' first to set up session recording")
	}

	// NOTE: No OAuth gate here. Session recording only needs a Git PAT for upload
	// (LFS + git push). OAuth is used for identity enrichment but is not required.
	// The PAT is what actually enforces access control at push time.
	// See docs/specs/session-auth-model.md for the full auth model.

	// ensure prime has run — team context and agent identity are critical for sessions.
	// detection: check session marker (written by prime on success).
	// if missing, run prime as subprocess so its output reaches the agent's context.
	ensurePrimeBeforeSession(inst.AgentID)

	// explicit start re-enables recording — clear any stop breadcrumb
	session.ConsumeExplicitStop(projectRoot, inst.AgentID)

	// one-time session recording notice (returned to caller via JSON)
	notice := getSessionTermsNotice()

	// Ghost session handling and conflict resolution is delegated to
	// StartRecording() which is the single authority for recording state.
	// It handles: same-agent StopIncomplete, same-agent duplicate, and
	// different-agent ghost sessions.

	// parse optional title from args (simple parsing: --title "value" or --title=value)
	title := parseTitle(args)

	agentType := canonicalAgentType(inst.AgentType)
	var agentSessionID string
	if agent, ok := agentx.DefaultRegistry.Get(agentx.AgentType(agentType)); ok && agent.SupportsSession() {
		agentSessionID = agent.SessionID(agentx.NewSystemEnvironment())
	}
	adapterName := ""          // canonical adapter name for GetAdapter() lookup
	agentTypeName := agentType // original type for metadata
	sessionFile := ""
	var startOffset int64
	var startOffsetKnown bool
	var sourcePrefixSHA256 string

	if agentType == string(agentx.AgentTypeCursor) {
		// Cursor does not expose its native conversation ID through environment
		// variables. Resolve only the marker belonging to this exact AI coworker;
		// never infer a chat from Cursor's shared desktop PID.
		marker := FindUnambiguousSessionMarkerByAgentID(inst.AgentID)
		if marker == nil || marker.AgentSessionID == "" {
			return fmt.Errorf("missing-native-identity: Cursor manual recording requires a completed Cursor prime for this AI coworker")
		}
		if marker.CursorSourceBoundary == nil {
			return session.ErrCursorBoundaryUnavailable
		}
		workspace, workspaceErr := canonicalCursorWorkspace(projectRoot)
		if workspaceErr != nil {
			return workspaceErr
		}
		markerWorkspace, workspaceErr := canonicalCursorWorkspace(marker.CursorSourceBoundary.WorkspacePath)
		if workspaceErr != nil || markerWorkspace != workspace {
			return fmt.Errorf("workspace-mismatch: Cursor conversation is bound to another workspace")
		}
		agentSessionID = marker.AgentSessionID
		if _, adapterErr := adapters.GetAdapter(string(agentx.AgentTypeCursor)); adapterErr != nil {
			return fmt.Errorf("adapter-missing: Cursor adapter unavailable: %w", adapterErr)
		}
		var boundaryErr error
		sessionFile, startOffset, sourcePrefixSHA256, boundaryErr = cursorManualStartBoundary(projectRoot, agentSessionID)
		if boundaryErr != nil {
			return boundaryErr
		}
		if marker.CursorSourceBoundary.SourcePath != sessionFile {
			return fmt.Errorf("invalid-source-path: Cursor marker does not match the conversation export")
		}
		startOffsetKnown = true
		adapterName = string(agentx.AgentTypeCursor)
	} else if isManualSessionAgent(agentType) {
		// Codex: use the codex adapter to find its session file.
		// Codex stores plans inline in session files (no separate plan.md).
		adapterName = string(agentx.AgentTypeCodex)
		codexAdapter, adapterErr := adapters.GetAdapter(string(agentx.AgentTypeCodex))
		if adapterErr != nil {
			return fmt.Errorf("codex adapter unavailable: %w", adapterErr)
		}
		since := time.Now().Add(-5 * time.Minute)
		sf, findErr := codexAdapter.FindSessionFile(adapters.SessionLookup{
			RepoRoot:       projectRoot,
			AgentID:        inst.AgentID,
			AgentSessionID: agentSessionID,
			Since:          since,
		})
		if findErr != nil {
			if errors.Is(findErr, adapters.ErrSessionNotFound) {
				return fmt.Errorf("no active codex session found\nStart a Codex conversation in this repo, then run 'ox agent %s session start'", inst.AgentID)
			}
			return fmt.Errorf("failed to find Codex session file: %w", findErr)
		}
		sessionFile = sf
	} else {
		// Deep adapter resolution: only for Claude Code or unknown agents.
		// For known non-Claude agents, skip it to avoid false positives
		// (the claude-code adapter's Detect() returns true if ~/.claude exists,
		// which is common on machines where multiple agents are installed).
		if agentType == string(agentx.AgentTypeClaudeCode) || agentType == "" {
			if adapter, detectErr := resolveSessionAdapter(agentType); detectErr == nil {
				adapterName = adapter.Name()
				since := time.Now().Add(-5 * time.Minute)
				sf, findErr := adapter.FindSessionFile(adapters.SessionLookup{
					RepoRoot: projectRoot,
					AgentID:  inst.AgentID,
					Since:    since,
				})
				if findErr != nil {
					slog.Info("session file not found at start (will retry at stop)", "adapter", adapterName, "error", findErr)
				} else {
					sessionFile = sf
				}
			}
		}
	}

	// Non-Claude agent, or deep detection failed -> use generic adapter
	if adapterName == "" {
		adapterName = "generic"
		if agentTypeName == "" {
			agentTypeName = "generic"
		}
	}

	// For generic adapters, create the drop file for the agent to write to.
	// Must happen BEFORE StartRecording because it validates SessionFile exists.
	if needsGenericDropFile(sessionFile, adapterName) {
		username := identity.AttributionUsername(endpoint.GetForProject(projectRoot), config.GetDisplayName())
		sessionName := session.GenerateSessionName(inst.AgentID, username)

		repoID := getRepoIDOrDefault(projectRoot)
		contextPath := session.GetContextPath(repoID)
		if contextPath == "" {
			return fmt.Errorf("no ledger configured for this project\n\nTo enable session recording:\n  1. Run 'ox init' to set up this repository\n  2. This creates a ledger to store session history")
		}
		sessionsBase := filepath.Join(contextPath, "sessions")
		sessionPath := filepath.Join(sessionsBase, sessionName)
		// never write into, or clean up, a held session's folder
		if session.IsHeld(sessionPath) {
			return fmt.Errorf("%w: %s", session.ErrHeldSessionPath, sessionPath)
		}

		if err := os.MkdirAll(sessionPath, 0755); err != nil {
			return fmt.Errorf("create session dir: %w", err)
		}
		dropFile := filepath.Join(sessionPath, "input.jsonl")
		if err := os.WriteFile(dropFile, []byte{}, 0600); err != nil {
			_ = os.RemoveAll(sessionPath) // clean up orphan dir
			return fmt.Errorf("create session drop file: %w", err)
		}
		sessionFile = dropFile
	}

	useragent.SetAgentType(adapterName)

	// capture file size before recording starts — entries before this offset are pre-session
	// (e.g., buffered messages from before ox agent session start was called)
	if sessionFile != "" && !startOffsetKnown {
		if fi, err := os.Stat(sessionFile); err == nil {
			startOffset = fi.Size()
			startOffsetKnown = true
		}
	}

	// determine parent PID for liveness detection.
	// prefer OX_PARENT_PID env (set by prime, stable) over FindAgentAncestorPID()
	// which can return a transient shell PID if the process tree walk fails.
	parentPID := 0
	if agentType != "cursor" {
		parentPID = proc.FindAgentAncestorPID()
		if envPID := os.Getenv("OX_PARENT_PID"); envPID != "" {
			if parsed, parseErr := strconv.Atoi(envPID); parseErr == nil && parsed > 0 {
				parentPID = parsed
			}
		}
	}

	// start recording with agent ID from session
	attribution := identity.ResolveAttribution(endpoint.GetForProject(projectRoot), config.GetDisplayName())
	opts := session.StartRecordingOptions{
		OwnerStillRunning:  ownerStillRunning(projectRoot, parentPID),
		AgentID:            inst.AgentID,
		AgentSessionID:     agentSessionID,
		AdapterName:        adapterName,
		AgentType:          agentTypeName,
		SessionFile:        sessionFile,
		Title:              title,
		Username:           attribution.Username,
		WorkspacePath:      projectRoot,
		Branch:             repotools.GetCurrentBranch(projectRoot),
		ParentPID:          parentPID,
		StartOffset:        startOffset,
		StartOffsetKnown:   startOffsetKnown,
		SourcePrefixSHA256: sourcePrefixSHA256,
		WatchMode:          sessionWatchMode(adapterName, agentSessionID),
	}

	var state *session.RecordingState
	if adapterName == "cursor" {
		opts.PreparedIdentity, err = session.PrepareRecordingIdentity(projectRoot)
		if err != nil {
			return fmt.Errorf("prepare Cursor recording identity: %w", err)
		}
		opts.BeforePublish = func(s *session.RecordingState) error {
			return writeRawHeaderWithAttribution(projectRoot, s, &attribution)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err = fileutil.WithFileLock(ctx, markerPath(agentSessionID)+".recording-start", func() error {
			var startErr error
			state, startErr = session.StartRecording(projectRoot, opts)
			return startErr
		})
	} else {
		state, err = session.StartRecording(projectRoot, opts)
	}
	if err != nil {
		return sessionStartFailure(projectRoot, inst.AgentID, err)
	}
	// an earlier recording's stream may owe its person the withheld notice;
	// its mark is cleared only once this start's output is written
	noticeDirs := writeStartHeaderAndCollectOwedNotices(projectRoot, state, adapterName)
	if len(noticeDirs) > 0 {
		notice = strings.TrimSpace(notice + "\n\n" + liveSecretWithheldEarlierWarning)
	}

	// register-at-start so /c/<session_id> resolves from t=0 (fire-and-forget)
	notifySessionStartedAsync(projectRoot, state)
	if state.WatchMode == "tail" {
		sendSessionWatchStart(state, projectRoot)
	}

	// build output once, render based on mode
	output := buildSessionStartOutput(inst.AgentID, adapterName, sessionFile, title, notice, state.StartedAt)

	// output format selection (priority: review > text > json default)
	if cfg.Review || cfg.Text {
		if err := printSessionStartText(os.Stdout, inst.AgentID, adapterName, title, notice, state.StartedAt, cfg.Review); err != nil {
			return fmt.Errorf("write start output: %w", err)
		}
		if !cfg.Review {
			confirmLiveSecretWithheldNotices(noticeDirs)
			return nil
		}
	}

	jsonOut, err := cli.MarshalJSONIndent(output)
	if err != nil {
		return fmt.Errorf("format start JSON: %w", err)
	}
	trackContextBytes(int64(len(jsonOut)))
	if err := cli.WriteJSONBytes(os.Stdout, jsonOut); err != nil {
		return err
	}
	confirmLiveSecretWithheldNotices(noticeDirs)
	return nil
}

// writeStartHeaderAndCollectOwedNotices writes a just-started recording's
// raw.jsonl header, so incremental hooks can append entries (Cursor's is
// written inside StartRecording), then returns the folders of earlier streams
// that owe their person the withheld notice. The order matters: a start in a
// reused folder moves the stream there, owed mark and all, to .live-<id>, and
// a mark is cleared only where it is now.
func writeStartHeaderAndCollectOwedNotices(projectRoot string, state *session.RecordingState, adapterName string) []string {
	if adapterName != "cursor" {
		if err := writeRawHeader(projectRoot, state); err != nil {
			slog.Warn("failed to write raw.jsonl header at start", "error", err)
			// non-fatal: processAgentSession will write header at stop time as fallback
		}
	}
	return earlierLiveSecretWithheld(state.SessionPath, state.SessionID)
}

// buildSessionStartOutput constructs the JSON output for session start.
func buildSessionStartOutput(agentID, adapterName, sessionFile, title, notice string, startedAt time.Time) sessionStartOutput {
	output := sessionStartOutput{
		Success:  true,
		Type:     "session_start",
		AgentID:  agentID,
		Title:    title,
		Adapter:  adapterName,
		Started:  startedAt.Format(time.RFC3339),
		Hint:     "Run ox agent session stop to end recording",
		Notice:   notice,
		Guidance: sessionStartGuidance,
	}
	if pipeline.IsGenericAdapter(adapterName) {
		output.SessionFile = sessionFile
		output.FormatHint = genericFormatHint
		output.NextActions = []string{
			fmt.Sprintf("Use 'ox agent %s session log --role user --content \"...\"' to record conversation turns", agentID),
			"Or write JSONL directly to session_file (see format_hint)",
			"Run ox agent session stop when done",
		}
	}
	return output
}

// printSessionStartText renders the human-readable text summary for session
// start to w, followed in review mode by the machine output's heading. It is
// one write, so its error says whether the notice in it reached the person.
func printSessionStartText(w io.Writer, agentID, adapterName, title, notice string, startedAt time.Time, review bool) error {
	var b bytes.Buffer
	if notice != "" {
		fmt.Fprintf(&b, "\n  %s\n\n", notice)
	}
	if title != "" {
		cli.PrintSuccessTo(&b, fmt.Sprintf("%s session recording started: %q", cli.Wordmark(), title))
	} else {
		cli.PrintSuccessTo(&b, cli.Wordmark()+" session recording started")
	}
	fmt.Fprintf(&b, "  Agent: %s (%s)\n", agentID, adapterName)
	fmt.Fprintf(&b, "  Started: %s\n", startedAt.Format("15:04:05"))
	fmt.Fprintf(&b, "  Run %s to end recording\n", cli.StyleCommand.Render("ox agent session stop"))
	if review {
		b.WriteString("\n--- Machine Output ---\n")
	}
	_, err := w.Write(b.Bytes())
	return err
}

// isManualSessionAgent returns true for agent types that require explicit
// adapter selection instead of generic/deep autodetection.
func isManualSessionAgent(agentType string) bool {
	canonical := canonicalAgentType(agentType)
	return canonical == string(agentx.AgentTypeCodex) || canonical == string(agentx.AgentTypeCursor)
}

// ensurePrimeBeforeSession checks if `ox agent prime` has run for the current
// agent session and runs it inline if not. Prime provides team context and
// creates the session marker — both critical for meaningful sessions.
//
// Detection: session markers are written by prime, keyed by the agent's native
// session ID (e.g., CLAUDE_CODE_SESSION_ID). No marker = prime hasn't run.
//
// If prime hasn't run, we exec it as a subprocess (same pattern as hooks).
// Its output goes directly to stdout so the agent receives team context.
// Failure is non-fatal — session recording proceeds regardless.
func ensurePrimeBeforeSession(agentID string) {
	// get agent session ID from env var (same detection as prime itself)
	var agentSessionID string
	if agent := currentSessionAgent(); agent != nil && agent.SupportsSession() {
		agentSessionID = agent.SessionID(agentx.NewSystemEnvironment())
	}

	if agentSessionID == "" {
		// no session ID available — can't check marker, skip
		slog.Debug("session start: no agent session ID, skipping prime check")
		return
	}

	// check if prime already ran for this session
	marker, _ := ReadSessionMarker(agentSessionID)
	if marker != nil {
		slog.Debug("session start: prime already ran", "agent_id", marker.AgentID, "primed_at", marker.PrimedAt)
		return
	}

	// prime hasn't run — execute it inline
	//
	// Guard against test binaries: os.Executable() below resolves to the
	// compiled `go test` binary when this runs inside a test process, not
	// the real ox CLI. exec'ing it with args "agent prime" doesn't hit any
	// -test.* flag, so the test binary just reruns its entire suite from
	// scratch — which reaches this same code path again, recursing without
	// bound until the package's test deadline kills it. See #846.
	if testing.Testing() {
		slog.Debug("session start: skipping inline prime (running under go test)")
		return
	}

	slog.Info("session start: prime not detected, running inline", "agent_session_id", agentSessionID)

	oxPath, err := selfexec.Path()
	if err != nil {
		slog.Warn("session start: cannot find ox executable for inline prime", "error", err)
		return
	}

	cmd := exec.Command(oxPath, "agent", "prime")
	cmd.Env = os.Environ()
	// prime output goes to stderr to avoid corrupting session start JSON on stdout.
	// agents read both stdout and stderr, so prime context still reaches the agent.
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		slog.Warn("session start: inline prime failed", "error", err)
		// non-fatal: proceed with session start anyway
	}
}

// A tail watcher owns the raw file lock until it exits. Ask it to
// release the file before a stop tries to read the final entries.
func stopSessionWatch(state *session.RecordingState) {
	if state.WatchMode == "tail" {
		if client := daemon.TryConnect(); client != nil {
			_ = client.SessionWatchStop(daemon.SessionWatchStopPayload{
				SessionName: filepath.Base(state.SessionPath),
			})
		}
	}
}

// runAgentSessionStop stops recording and saves the session.
// Usage: ox agent <id> session stop
func runAgentSessionStop(inst *agentinstance.Instance) error {
	stopStart := time.Now()
	stopRequestedAt := stopStart.UTC() // the recording's stop time, folded into meta.json
	timing := make(map[string]int64)

	// verify redaction signature before stopping - warn if tampered
	// this is critical as secrets are about to be redacted and saved
	warnIfRedactionSignatureInvalid()

	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("could not find project root: %w", err)
	}

	// check if actually recording. A quarantined recording is held for review,
	// not recording: stop never finalizes it, since that would publish a session
	// already known to span repositories.
	if !session.IsRecordingForAgent(projectRoot, inst.AgentID) {
		if held, heldErr := session.LoadQuarantinedRecordingsForAgent(projectRoot, inst.AgentID); heldErr == nil && len(held) > 0 {
			return fmt.Errorf("not currently recording; a recording is held back for ownership review and was not finalized\nrun 'ox doctor' to see how to release or discard it")
		}
		return fmt.Errorf("not currently recording\nRun 'ox agent %s session start' to begin recording", inst.AgentID)
	}

	// For generic adapters: check if the drop file has content BEFORE clearing state.
	// If empty, mark as incomplete and return retry guidance instead of processing.
	// This must happen before clearing recording state.
	state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	if err != nil {
		return fmt.Errorf("failed to load recording state: %w", err)
	}
	if state == nil {
		return fmt.Errorf("not currently recording\nRun 'ox agent %s session start' to begin recording", inst.AgentID)
	}
	if isGenericDropFileEmpty(state) {
		// mark recording as incomplete (allows restart without "already recording" error)
		_ = session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) {
			s.StopIncomplete = true
		})

		type retryOutput struct {
			Success       bool     `json:"success"`
			Type          string   `json:"type"`
			AgentID       string   `json:"agent_id"`
			SessionFile   string   `json:"session_file,omitempty"`
			RetryGuidance string   `json:"retry_guidance,omitempty"`
			NextActions   []string `json:"next_actions,omitempty"`
		}
		retry := retryOutput{
			Success:       false,
			Type:          "session_stop_retry",
			AgentID:       inst.AgentID,
			SessionFile:   state.SessionFile,
			RetryGuidance: fmt.Sprintf("No session data captured. Record your conversation with 'ox agent %s session log --role user --content \"...\"' (one entry per call) or pipe a JSON array of entries to 'ox agent %s session record', then re-run this command.", inst.AgentID, inst.AgentID),
			NextActions: []string{
				// session log requires --role and writes ONE entry per call; the
				// batch form is session record, which takes a JSON array.
				fmt.Sprintf("Record many entries at once: echo '[{\"type\":\"user\",\"content\":\"...\"}]' | ox agent %s session record", inst.AgentID),
				fmt.Sprintf("Re-run: ox agent %s session stop", inst.AgentID),
			},
		}
		jsonOut, _ := cli.MarshalJSONIndent(retry)
		trackContextBytes(int64(len(jsonOut)))
		return cli.WriteJSONBytes(os.Stdout, jsonOut)
	}

	// mark explicit stop BEFORE daemon RPC so anti-entropy cannot restart
	// the watcher in the window between RPC and mark
	if state.Trace != nil {
		if err := session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) {
			s.RecordTraceBoundary("stop", stopRequestedAt)
			state.Trace = s.Trace
		}); err != nil {
			slog.Warn("persist trace stop boundary failed", "error", err)
			state.Trace = nil // uncertainty must omit traces, never broaden their window
		}
	}
	traceAtStop := state.Trace
	if state.AdapterName == "cursor" {
		held := stopHoldsSession(projectRoot, state)
		now := time.Now().UTC()
		if err := session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(current *session.RecordingState) {
			if current.StoppedAt == nil {
				current.StoppedAt = &now
			}
			current.CursorFinalDrainPending = true
			if held {
				current.PublishingMode = config.SessionPublishingManual
			}
		}); err != nil {
			return fmt.Errorf("preserve pending Cursor final drain: %w", err)
		}
	}
	if err := session.MarkExplicitStop(projectRoot, inst.AgentID); err != nil {
		return fmt.Errorf("mark session stopped: %w", err)
	}

	stopSessionWatch(state)

	// where the transcript ends as this stop begins: the boundary a stop that
	// recovery has to finish drains up to (RecordingState.StopMark)
	stopMark := markStop(state, stopRequestedAt)

	duration := formatDurationHuman(state.Duration())

	// re-discover session file if it was empty at start time
	// (Claude Code session JSONL may not have existed yet when recording started)
	cacheHasEntries := state.SessionPath != "" && session.HasSubstantiveEntries(filepath.Join(state.SessionPath, "raw.jsonl"))
	var discoveryErr error
	if state.SessionFile == "" && state.AdapterName != "" && state.AdapterName != "generic" && state.AdapterName != "cursor" {
		if sf, findErr := discoverNativeSessionFile(projectRoot, state); findErr == nil {
			state.SessionFile = sf
		} else {
			discoveryErr = findErr
			repoRoot := state.WorkspacePath
			if repoRoot == "" {
				repoRoot = projectRoot
			}
			if cacheHasEntries {
				fmt.Fprintf(os.Stderr, "\nThe %s session file was not found for this repo; saving the turns already captured instead.\n  %v\n", state.AdapterName, findErr)
			} else {
				fmt.Fprintf(os.Stderr, "\nThe %s session file was not found for this repo, so nothing from it was uploaded yet.\n  %v\n%s\n", state.AdapterName, findErr, undiscoveredSessionNextSteps(state, findErr))
			}
			_ = doctor.SetSessionRecoveryInfo(projectRoot, doctor.SessionRecoveryInfo{
				AgentID:       state.AgentID,
				AdapterName:   state.AdapterName,
				StartedAt:     state.StartedAt,
				WorkspacePath: repoRoot,
				FailedAt:      time.Now(),
				Error:         "session file not found at stop time",
			})
			_ = doctor.SetNeedsDoctorAgent(projectRoot)
		}
	}

	// process session: read, redact secrets, extract events, save. With no
	// native file to read, what the cache already holds (hook batches,
	// capture-prior, session log) is still the session: finalize it, as recover
	// would, rather than leave the recording live for 'ox session upload' to
	// refuse. An empty cache keeps the recording: an undiscovered source does
	// not prove the session empty, and a later stop can still find it.
	var processResult *agentSessionResult
	if state.SessionFile != "" || state.AdapterName == "cursor" || cacheHasEntries {
		processStart := time.Now()
		// Serialize with the raw.jsonl writer's file lock so processAgentSession
		// (RecoverRawAppend + drain) never runs concurrently with a hook or
		// watcher still appending a batch under the same lock — stop is
		// advisory and a capture can be in flight when it fires. Every capture
		// mode appends under this lock, so every mode waits for it here. A lock
		// failure preserves the recording for retry.
		err = fileutil.WithFileLock(context.Background(), filepath.Join(state.SessionPath, "raw.jsonl"), func() error {
			latest, loadErr := reloadRecordingForFinalDrain(projectRoot, state)
			if loadErr != nil {
				return loadErr
			}
			state = latest
			state.Trace = traceAtStop
			// in-memory only: the stop was requested at stopStart, and every
			// meta.json/header writer below reads state.StoppedAt through
			// session.ResolveStoppedAt. Never persisted — a saved StoppedAt
			// is the daemon's "owner gone, reclaim me" signal.
			state.StoppedAt = &stopRequestedAt
			var processErr error
			if processResult, processErr = processAgentSession(projectRoot, state); processErr != nil {
				return processErr
			}
			// Clear before releasing the lock, and clear THIS recording: a hook
			// queued on the lock re-reads the state once it gets in. Left in
			// place, it would append a batch after the final drain that nothing
			// will ever upload. See ClearRecordingStateAt.
			if clearErr := session.ClearRecordingStateAt(state.SessionPath, state.SessionID); clearErr != nil {
				return fmt.Errorf("finalize recording stop: %w", clearErr)
			}
			return nil
		})
		timing["process_ms"] = time.Since(processStart).Milliseconds()
		if err != nil {
			if errors.Is(err, claudesource.ErrUntrustedSource) {
				if markErr := session.QuarantineSourceAt(state.SessionPath, state.SessionID, err.Error()); markErr != nil {
					return fmt.Errorf("quarantine untrusted source: %w", errors.Join(err, markErr))
				}
				return fmt.Errorf("claude source has untrusted repository ownership; recording preserved for manual review: %w", err)
			}
			// set marker so future ox agent prime knows doctor is needed
			_ = doctor.SetNeedsDoctorAgent(projectRoot) // best effort
			return deferStopToRecovery(projectRoot, state, stopRequestedAt, stopMark, fmt.Errorf("failed to process session: %w", err))
		}
	} else {
		slog.Warn("no session file — session data not uploaded", "agent_id", state.AgentID, "adapter", state.AdapterName, "started_at", state.StartedAt.Format(time.RFC3339), "session_path", state.SessionPath)
	}

	// capture upload timing from processResult
	if processResult != nil && processResult.UploadMs > 0 {
		timing["upload_ms"] = processResult.UploadMs
	}

	// clean up the drop file after successful processing.
	// it contains pre-redaction content that should not be committed to the ledger.
	if pipeline.IsGenericAdapter(state.AdapterName) && state.SessionFile != "" {
		_ = os.Remove(state.SessionFile) // best-effort
	}

	// only clear recording state when processing succeeded or session was explicitly stopped
	// with no data. Preserve state when session file discovery failed — it contains
	// breadcrumbs (WorkspacePath, AdapterName, StartedAt) needed for recovery.
	if processResult != nil || state.SessionFile == "" && state.AdapterName == "" {
		// A processed recording was already cleared under the capture lock
		// above; only the explicit no-data stop still has state to clear here.
		if processResult == nil {
			if err := session.ClearRecordingStateAt(state.SessionPath, state.SessionID); err != nil {
				_ = doctor.SetNeedsDoctorAgent(projectRoot)
				return deferStopToRecovery(projectRoot, state, stopRequestedAt, stopMark, fmt.Errorf("failed to finalize recording stop: %w", err))
			}
		}
		convergeAfterSessionBoundary(projectRoot)
	} else if state.SessionFile == "" {
		// session file not found — recording state preserved for recovery
		slog.Info("recording state preserved for recovery", "agent_id", inst.AgentID, "adapter", state.AdapterName)
	}
	// finalize timing
	timing["total_ms"] = time.Since(stopStart).Milliseconds()

	// emit session stop latency telemetry
	if cliCtx != nil && cliCtx.TelemetryClient != nil {
		uploadSuccess := processResult != nil && processResult.UploadWarning == ""
		meta := map[string]string{
			"process_ms": strconv.FormatInt(timing["process_ms"], 10),
			"upload_ms":  strconv.FormatInt(timing["upload_ms"], 10),
			"total_ms":   strconv.FormatInt(timing["total_ms"], 10),
		}
		if processResult != nil {
			meta["entry_count"] = strconv.Itoa(processResult.EntryCount)
		}
		cliCtx.TelemetryClient.TrackAsync(telemetry.Event{
			Type:     telemetry.EventSessionEnd,
			AgentID:  inst.AgentID,
			Duration: timing["total_ms"],
			Success:  uploadSuccess,
			Metadata: meta,
		})
	}

	return emitSessionStop(projectRoot, inst, state, duration, processResult, discoveryErr, timing)
}

// deferStopToRecovery makes a stop that could not finish durable, and hands it
// to recovery. A stop is one-way: capture is never given back (the stop marker
// stays, the watcher is not restarted), because whatever the agent writes after
// the stop must not be captured and published by a later pass. In one state
// write it records the stop (StoppedAt and its mark, taken as the stop began)
// and that its transcript's tail is still owed (FinalDrainPending, with its
// token), exactly as a SessionEnd whose drain deferred does. The recording
// stays; recovery drains the tail up to the stop and finalizes it. Returns the
// stop's error, saying so.
func deferStopToRecovery(projectRoot string, state *session.RecordingState, stoppedAt time.Time, mark *session.LifecycleEvent, cause error) error {
	// A failure after the capture was complete (a one-pass adapter wrote the
	// whole session, then the hold could not be saved) owes no tail: recovery
	// has only the finalization left, and a debt would send it to read a
	// source it cannot read incrementally.
	var captured *captureCompleteError
	tailOwed := !errors.As(cause, &captured)
	held := stopHoldsSession(projectRoot, state)
	token := rand.Text()
	saved := true
	if err := session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *session.RecordingState) {
		if s.StoppedAt == nil {
			s.StoppedAt = &stoppedAt
			s.StopMark = mark
		}
		// an open pause is closed here, in the same write as the stop: what
		// the tail holds from before it is placed by recovery against the pause
		// and the stop, not masked by a range that runs to the end
		closeOpenPause(s, stoppedAt)
		if tailOwed {
			s.FinalDrainPending, s.FinalDrainToken = true, token
		}
		if held {
			s.PublishingMode = config.SessionPublishingManual
		}
		state.StoppedAt, state.StopMark, state.SuspendedAt, state.Lifecycle = s.StoppedAt, s.StopMark, s.SuspendedAt, s.Lifecycle
	}); err != nil {
		saved = false
		slog.Warn("session_stop_not_saved", "session_id", state.SessionID, "agent_id", state.AgentID, "error", err)
	}
	// the daemon finalizes this recording from its own state: hand it the
	// native session ids and the stop time on a footer, as a hook stop does
	_ = stampRecordingCarrierAtStop(state, stoppedAt)
	_ = doctor.SetNeedsDoctorAgent(projectRoot)
	slog.Info("session_stop_deferred_to_recovery", "session_id", state.SessionID, "agent_id", state.AgentID, "saved", saved, "tail_owed", tailOwed)
	if !saved {
		return fmt.Errorf("%w\nrecording state preserved, but this stop could not be saved; run 'ox agent %s session recover'", cause, state.AgentID)
	}
	return fmt.Errorf("%w\nrecording state preserved: this stop is saved and recovery will finish it (nothing written after it is captured). Run 'ox agent %s session start' to record again", cause, state.AgentID)
}

// captureCompleteError marks a finalization failure that came after the
// recording's capture was complete: a one-pass adapter had already written the
// whole session. The stop's recovery has nothing left to read.
type captureCompleteError struct{ err error }

func (e *captureCompleteError) Error() string { return e.err.Error() }
func (e *captureCompleteError) Unwrap() error { return e.err }

// emitSessionStop writes the stop's output, then clears the owed marks of the
// withheld notices it gave: only an output actually written has said them.
func emitSessionStop(projectRoot string, inst *agentinstance.Instance, state *session.RecordingState, duration string, processResult *agentSessionResult, discoveryErr error, timing map[string]int64) error {
	var err error
	// output format selection (priority: review > text > json default)
	switch {
	case cfg.Review:
		// security audit mode: human summary first, then JSON
		err = outputTextSummary(os.Stdout, projectRoot, state, duration, processResult, true)
		if err == nil {
			err = outputSessionStopJSON(projectRoot, inst, state, duration, processResult, discoveryErr, timing)
		}
	case cfg.Text:
		// human-readable text output
		err = outputTextSummary(os.Stdout, projectRoot, state, duration, processResult, false)
	default:
		err = outputSessionStopJSON(projectRoot, inst, state, duration, processResult, discoveryErr, timing)
	}
	if err == nil && processResult != nil {
		confirmLiveSecretWithheldNotices(processResult.LiveNoticeDirs)
	}
	return err
}

// sessionPathVariants returns alternate path forms that may produce different
// project hashes in Claude Code. Each variant is only included if it differs
// from the original path. Covers: symlink resolution, trailing slash.
func sessionPathVariants(repoRoot string) []string {
	seen := map[string]bool{repoRoot: true}
	var variants []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			variants = append(variants, p)
		}
	}

	// symlink-resolved path (e.g., /var → /private/var on macOS)
	if resolved, err := filepath.EvalSymlinks(repoRoot); err == nil {
		add(resolved)
	}

	// trailing slash variant: Claude Code may have stored the path with or without
	add(strings.TrimSuffix(repoRoot, "/"))
	if !strings.HasSuffix(repoRoot, "/") {
		add(repoRoot + "/")
	}

	return variants
}

// discoverNativeSessionFile finds a recording's native session file when none
// was known at start. The recorded workspace is the source of truth; its other
// spellings, and the checkout this command runs in (a linked worktree, where
// Claude Code desktop runs a session whose hooks ran in the main checkout), are
// retried. Each lookup keeps the adapter's own session ID and ownership checks;
// other project buckets are never scanned by time or agent ID here. The error
// is the recorded workspace's, which says why its transcript was not accepted.
func discoverNativeSessionFile(projectRoot string, state *session.RecordingState) (string, error) {
	adapter, err := adapters.GetAdapter(state.AdapterName)
	if err != nil {
		return "", err
	}
	repoRoot := state.WorkspacePath
	if repoRoot == "" {
		repoRoot = projectRoot // fallback for legacy states without WorkspacePath
	}
	lookup := func(root string) (string, error) {
		return adapter.FindSessionFile(adapters.SessionLookup{
			RepoRoot:       root,
			AgentID:        state.AgentID,
			AgentSessionID: state.AgentSessionID,
			Since:          state.StartedAt.Add(-5 * time.Minute),
			StartedAt:      state.StartedAt,
		})
	}
	sf, findErr := lookup(repoRoot)
	if findErr == nil {
		slog.Info("session file discovered", "file", sf, "adapter", state.AdapterName)
		return sf, nil
	}
	slog.Warn("session file not found at stop time", "agent_id", state.AgentID, "adapter", state.AdapterName, "started_at", state.StartedAt.Format(time.RFC3339), "error", findErr, "repo_root", repoRoot)
	variants := sessionPathVariants(repoRoot)
	if projectRoot != "" && projectRoot != repoRoot {
		variants = append(variants, projectRoot)
	}
	for _, variant := range variants {
		if sf, retryErr := lookup(variant); retryErr == nil {
			slog.Info("session file discovered via path variant", "file", sf, "original_root", repoRoot, "variant", variant)
			return sf, nil
		}
	}
	return "", findErr
}

// undiscoveredSessionNextSteps says what to do with a recording whose native
// session file was not found: the recording and cache stay, so a retry can
// still publish it once the transcript is accepted. cause is why it was not
// found; a transcript refused for working in a folder outside the repo is
// refused by recover and import alike, so neither is offered for it. That holds
// for a folder that is gone too: it is judged by where it stood.
func undiscoveredSessionNextSteps(state *session.RecordingState, cause error) string {
	if cause != nil && strings.Contains(cause.Error(), claudesource.ForeignCwdReason) {
		return fmt.Sprintf("The transcript also worked in the folder named above, which may hold another project's work, "+
			"so ox does not upload it to this repo's Ledger, and recovering or importing it is refused too. "+
			"It is kept on this machine. To end the recording: ox agent %s session abort", state.AgentID)
	}
	steps := fmt.Sprintf("The recording is kept. Next steps:\n"+
		"  - retry once the cause above is fixed: ox agent %s session recover\n"+
		"  - or upload the transcript itself: ox agent %s session abort, then ox session import", state.AgentID, state.AgentID)
	if state.AgentSessionID != "" {
		steps += fmt.Sprintf(" --session %s --include-aborted", shellQuote(state.AgentSessionID))
	} else {
		steps += " (pick the session, then add --include-aborted)"
	}
	return steps
}

// outputTextSummary renders the human-readable text summary for session stop
// to w, followed in review mode by the machine output's heading. It is one
// write, so its error says whether the notices in it reached the person.
func outputTextSummary(w io.Writer, projectRoot string, state *session.RecordingState, duration string, processResult *agentSessionResult, review bool) error {
	var b bytes.Buffer
	if state.Title != "" {
		cli.PrintSuccessTo(&b, fmt.Sprintf("Recording stopped: %q", state.Title))
	} else {
		cli.PrintSuccessTo(&b, "Recording stopped")
	}

	fmt.Fprintf(&b, "  Duration: %s\n", duration)
	fmt.Fprintf(&b, "  Agent: %s (%s)\n", state.AgentID, state.AdapterName)

	if processResult != nil {
		if processResult.Model != "" {
			fmt.Fprintf(&b, "  Model: %s\n", processResult.Model)
		}
		if processResult.Held {
			fmt.Fprintf(&b, "  %s\n", processResult.UploadWarning)
		}
		if processResult.LiveSecretWithheld && !processResult.DeletedOnServer {
			fmt.Fprintf(&b, "  %s\n", liveSecretWithheldWarning)
		}
		if processResult.EarlierLiveSecretWithheld {
			fmt.Fprintf(&b, "  %s\n", liveSecretWithheldEarlierWarning)
		}

		// show generated files with descriptions
		if processResult.RawPath != "" || processResult.SummaryMDPath != "" {
			b.WriteString("\n  Generated files:\n")
			if processResult.RawPath != "" {
				fmt.Fprintf(&b, "    Raw session:     %s\n", processResult.RawPath)
			}
			if processResult.SummaryMDPath != "" {
				fmt.Fprintf(&b, "    Summary:         %s\n", processResult.SummaryMDPath)
			}
			if processResult.SessionMDPath != "" {
				fmt.Fprintf(&b, "    Full session:    %s\n", processResult.SessionMDPath)
			}
			if processResult.PlanPath != "" {
				fmt.Fprintf(&b, "    Plan:            %s\n", processResult.PlanPath)
			}
		}

		// Where did this session go? Without this, a coworker who recorded
		// successfully has no way to discover a wrong-team mismatch or find
		// the session's durable URL — see sessionStopLocation.
		loc := sessionStopLocation(projectRoot, state)
		if loc.TeamName != "" || loc.TeamID != "" {
			teamLabel := loc.TeamName
			if teamLabel == "" {
				teamLabel = loc.TeamID
			}
			fmt.Fprintf(&b, "  %-13s%s / %s\n", "Recorded to", teamLabel, loc.RepoDisplayName)
		}
		if loc.SessionURL != "" {
			fmt.Fprintf(&b, "  %-13s%s\n", "View at", loc.SessionURL)
		}

		if processResult.SecretsRedacted > 0 {
			fmt.Fprintf(&b, "\n  Redacted: %d secrets\n", processResult.SecretsRedacted)
		}
		if processResult.Summary != "" {
			fmt.Fprintf(&b, "\n  Summary: %s\n", processResult.Summary)
		}
	}
	if review {
		b.WriteString("\n--- Machine Output ---\n")
	}
	_, err := w.Write(b.Bytes())
	return err
}

// sessionStopLocationInfo carries where a stopped session landed, for
// rendering in both the human text summary and the JSON StopOutput
// (contract D8). Fields are independently optional: a caller must check
// each before using it rather than assuming they arrive together.
type sessionStopLocationInfo struct {
	TeamID          string
	TeamName        string
	RepoID          string
	RepoDisplayName string
	SessionURL      string // durable <endpoint>/c/<ses_id> link; "" when unavailable
}

// sessionStopLocation resolves the team/repo/URL a session was recorded
// under. SessionURL is "" when attribution is off or the session's
// server-side registration is still pending (see sessionLinkOutputs) —
// callers must omit rather than print an empty or half-built URL.
func sessionStopLocation(projectRoot string, state *session.RecordingState) sessionStopLocationInfo {
	var info sessionStopLocationInfo
	info.RepoDisplayName = filepath.Base(projectRoot)

	projCfg, _ := config.LoadProjectConfig(projectRoot)
	if projCfg != nil {
		info.TeamID = projCfg.TeamID
		info.TeamName = projCfg.TeamName
		info.RepoID = projCfg.RepoID
	}

	attribution := loadResolvedAttributionFor(projectRoot)
	info.SessionURL, _ = sessionLinkOutputs(projectRoot, projCfg, state, attribution.Session)
	return info
}

// outputSessionStopJSON renders JSON output for session stop.
// discoveryErr is why the native session file was not found, when it was not.
func outputSessionStopJSON(projectRoot string, inst *agentinstance.Instance, state *session.RecordingState, duration string, processResult *agentSessionResult, discoveryErr error, timing map[string]int64) error {
	confirmMediaNotice := func() {}
	output := sessionStopOutput{
		Success:  true,
		Type:     "session_stop",
		AgentID:  inst.AgentID,
		Duration: duration,
		Guidance: sessionStopGuidance,
		TotalMs:  timing["total_ms"],
		Timing:   timing,
	}
	if state.Title != "" {
		output.Title = state.Title
	}
	loc := sessionStopLocation(projectRoot, state)
	output.SessionURL = loc.SessionURL
	output.TeamID = loc.TeamID
	output.TeamName = loc.TeamName
	output.RepoID = loc.RepoID
	if processResult != nil {
		output.RawPath = processResult.RawPath
		output.SummaryMDPath = processResult.SummaryMDPath
		output.SessionMDPath = processResult.SessionMDPath
		output.PlanPath = processResult.PlanPath
		output.EntryCount = processResult.EntryCount
		output.SecretsRedacted = processResult.SecretsRedacted
		output.Summary = processResult.Summary
		output.SummaryPrompt = processResult.SummaryPrompt
		output.Model = processResult.Model
		output.AgentVersion = processResult.AgentVersion
		output.LedgerSessionDir = processResult.LedgerSessionDir
		output.UploadWarning = processResult.UploadWarning
		output.DataWarnings = processResult.DataWarnings
		output.PRLinkMisses = processResult.PRLinkMisses
		if len(processResult.PRLinkMisses) > 0 {
			// repair task while the agent is still alive — it just ran stop
			output.Guidance += " REPAIR REQUIRED: " + strings.Join(processResult.PRLinkMisses, " ")
		}
		output.StopReason = processResult.StopReason
		output.StopDetail = processResult.StopDetail
		output.StopSource = processResult.StopSource
		output.StopPatternID = processResult.StopPatternID
		output.StopResetsAtRaw = processResult.StopResetsAtRaw
		output.StopResetsAt = processResult.StopResetsAt
		// async mode: summary_prompt is empty, update guidance
		if processResult.SummaryPrompt == "" {
			output.Guidance = "Session stopped and saved. Upload and summary generation happen automatically in the background."
		}
		output.Held = processResult.Held
		if processResult.Held {
			output.Guidance = heldSessionGuidance
		}
		if processResult.DeletedOnServer {
			output.Guidance = deletedOnServerGuidance
		}
		addLiveSecretWithheldNotice(&output, processResult)
		confirmMediaNotice = addLiveMediaNotice(&output)
	} else {
		// nothing was saved or uploaded, and the recording is kept for a retry:
		// report failure so no caller reads this as a saved session
		output.Success = false
		output.UploadWarning = "no session file found — session data was not uploaded to ledger"
		if discoveryErr != nil {
			output.UploadWarning += ": " + discoveryErr.Error()
		}
		output.Guidance = "Session not saved: no conversation data was found for this recording. " + strings.ReplaceAll(undiscoveredSessionNextSteps(state, discoveryErr), "\n", " ")
	}
	jsonOut, err := cli.MarshalJSONIndent(output)
	if err != nil {
		return fmt.Errorf("format stop JSON: %w", err)
	}
	trackContextBytes(int64(len(jsonOut)))
	if err := cli.WriteJSONBytes(os.Stdout, jsonOut); err != nil {
		return err
	}
	confirmMediaNotice() // delivered: only now is it given
	return nil
}

// sessionStopOutput aliases pipeline.StopOutput for backward compat within package main.
type sessionStopOutput = pipeline.StopOutput

// parseTitle extracts --title value from args
func parseTitle(args []string) string {
	for i, arg := range args {
		if arg == "--title" && i+1 < len(args) {
			return args[i+1]
		}
		if len(arg) > 8 && arg[:8] == "--title=" {
			return arg[8:]
		}
	}
	return ""
}

// agentSessionResult aliases pipeline.Result for backward compat within package main.
type agentSessionResult = pipeline.Result

// processAgentSession reads, redacts secrets, and saves the session.
// Processes the agent session data into stored artifacts (raw, markdown).
//
// Architecture: cache -> ledger two-phase design
//
// Session data is written to a local cache first (fast, never fails), then copied
// to the ledger git repo and uploaded to LFS (network-dependent, can retry).
// This ensures session stop never fails due to network issues.
//
//	Phase 1 (cache): redact secrets -> write raw.jsonl, markdown
//	Phase 2 (ledger): copy files -> LFS upload -> write meta.json -> git commit+push
//	Cleanup: on phase 2 success, prune the local cache (ledger is source of truth)
//
// raw.jsonl is the critical source of truth -- all other artifacts (summary,
// summary, markdown) can be regenerated from it. If phase 2 fails, doctor's
// retrySessionUpload() recovers by re-copying from cache to ledger.
//
// Summary generation is agent-driven (via summary_prompt in session stop output),
// and push-summary writes it to the ledger. Doctor detects missing summaries
// by scanning the ledger directly.
// filterReconstructedEntries drops what a reconstruction read holds from
// before the recording began. Turns go by their time, as always. A title,
// which borrows a neighbor's time, is kept when the read began at the
// recording's start boundary: the writer places it by position instead
// (RawWriter.DecideTitlesFor).
func filterReconstructedEntries(entries []adapters.RawEntry, state *session.RecordingState) []adapters.RawEntry {
	byPosition := session.RecordingStartedBoundary(state)
	kept := make([]adapters.RawEntry, 0, len(entries))
	for _, e := range entries {
		if byPosition && e.Role == adapterprotocol.RoleTitle {
			kept = append(kept, e)
			continue
		}
		if e.Timestamp.IsZero() || !e.Timestamp.Before(state.StartedAt) {
			kept = append(kept, e)
		}
	}
	return kept
}

// rawEntryMap is the flat WriteRaw shape for one reconstructed entry. Shared by
// the two reconstruct paths (processAgentSession, processSession) so a field
// added to SessionEntry cannot reach one file and not the other — call_id was
// exactly such a drop before this helper existed. A title is not a turn: it
// is written by SessionWriter.WriteTitle.
func rawEntryMap(entry session.Entry) map[string]any {
	data := map[string]any{
		"type":      string(entry.Type),
		"content":   entry.Content,
		"timestamp": entry.Timestamp,
	}
	if entry.ToolName != "" {
		data["tool_name"] = entry.ToolName
	}
	if entry.ToolInput != "" {
		data["tool_input"] = entry.ToolInput
	}
	if entry.ToolOutput != "" {
		data["tool_output"] = entry.ToolOutput
	}
	if entry.IsError {
		data["is_error"] = true
	}
	if entry.CallID != "" {
		data["call_id"] = entry.CallID
	}
	return data
}

func sessionStartFailure(projectRoot, agentID string, err error) error {
	if errors.Is(err, session.ErrAlreadyRecording) {
		existing, _ := session.LoadRecordingStateForAgent(projectRoot, agentID)
		return errkind.WithDetail(errkind.Usage, "session already recording", errors.New(alreadyRecordingMessage(agentID, existing)))
	}
	if errors.Is(err, session.ErrNoLedger) {
		return errkind.Errorf(errkind.NotInitialized, "no ledger configured for this project\n\nTo enable session recording:\n  1. Run 'ox init' to set up this repository\n  2. This creates a ledger to store session history\n\nSee 'ox init --help' for options")
	}
	return fmt.Errorf("failed to start recording: %w", err)
}

// alreadyRecordingMessage refuses a start while the agent's recording stands:
// it names who holds the recording, says so when that agent process has
// exited, and gives the command that frees it. existing is nil when the
// recording cannot be read.
func alreadyRecordingMessage(agentID string, existing *session.RecordingState) string {
	var sb strings.Builder
	sb.WriteString("a session is already being recorded")
	if existing != nil {
		// the marker may come from a folder a repository writer controls
		fmt.Fprintf(&sb, " by %s agent %s since %s", oneLine(existing.AdapterName), oneLine(existing.AgentID), existing.StartedAt.Local().Format("2006-01-02 15:04"))
		if existing.ParentPID > 0 && !existing.IsAgentAlive() {
			sb.WriteString(" (its process has exited)")
		}
	}
	fmt.Fprintf(&sb, "\nRun 'ox agent %s session stop' first, then start a new session", agentID)
	return sb.String()
}

func processAgentSession(projectRoot string, state *session.RecordingState) (*agentSessionResult, error) {
	// Stop reloads state under the capture lock; a watcher can quarantine the
	// source after the caller's initial check. Never process that newer state.
	if state.SourceRejected {
		return nil, fmt.Errorf("claude source has untrusted repository ownership; recording preserved for manual review")
	}
	if err := session.CheckNativeSourceBinding(state); err != nil {
		return nil, err
	}
	result := &agentSessionResult{}

	// resolve project endpoint for auth lookups
	projectEndpoint := endpoint.GetForProject(projectRoot)

	// get adapter
	adapter, err := adapters.GetAdapter(state.AdapterName)
	if err != nil {
		return nil, fmt.Errorf("adapter not found: %w", err)
	}
	if state.AdapterName == "cursor" {
		// Even a header-only pending session uses its saved byte boundary.
		// Full Read plus timestamp filtering would replay old JSONL and drop
		// Cursor's entries, whose timestamps are explicitly unknown.
		return finalizeIncrementalSession(projectRoot, state, filepath.Join(state.SessionPath, "raw.jsonl"), adapter, result)
	}

	// read session metadata (agent version, model)
	sessionMeta, _ := adapter.ReadMetadata(state.SessionFile)
	if sessionMeta != nil {
		result.AgentVersion = sessionMeta.AgentVersion
		result.Model = sessionMeta.Model
	}

	// CACHE-ONLY DESIGN — recording-time invariant.
	//
	// state.SessionPath is the user's local recording cache (xdg / project
	// .sageox/cache/sessions/), NOT the ledger's git-tracked path. The
	// recording lifecycle:
	//
	//   1. session start    → mkdir state.SessionPath, write header into
	//                         state.SessionPath/raw.jsonl (full content, local).
	//   2. agent activity   → append entries to that local raw.jsonl.
	//   3. session stop     → upload raw.jsonl bytes to LFS via Batch API,
	//                         then commit an LFS POINTER (not the bytes) to
	//                         <ledger>/sessions/<name>/raw.jsonl. Local full
	//                         content stays in the recording cache only.
	//
	// The git-tracked ledger path NEVER receives the full content. Future
	// readers (other team members, regenerate, view, etc.) must hydrate via
	// the LFS Batch API into a separate .sageox/cache/ location — see
	// openSessionContent in cmd/ox/session_content.go.
	//
	// If a future change starts writing recording content directly to
	// <ledger>/sessions/<name>/raw.jsonl, every push that includes the
	// resulting commit will break LFS linkage and the daemon's anti-entropy
	// will start clobbering. See the 2026-04-25 post-mortem (bd ox-4ncz).
	rawPath := filepath.Join(state.SessionPath, "raw.jsonl")
	if err := session.RecoverRawAppendAt(rawPath, state.SourceOffset, state.TranscriptEpoch); err != nil {
		return nil, err
	}
	// A transcript the recording has read nothing of yet, such as one stop just
	// discovered, is read and checked from where the recording began in it. The
	// start is kept on disk first: the drain commits its cursor there.
	began, err := session.DeriveStartBoundary(projectRoot, state)
	if err != nil {
		return nil, fmt.Errorf("find where the recording began in its transcript: %w", err)
	}
	if began {
		if err := session.KeepStartBoundary(state); err != nil {
			return nil, fmt.Errorf("keep where the recording began in its transcript: %w", err)
		}
	}
	hasIncrementalEntries := session.HasSubstantiveEntries(rawPath)
	for _, event := range state.Lifecycle {
		if event.Action == session.LifecycleActionPause {
			// Never fall back to unmasked native reconstruction for a paused
			// cache, even if an earlier attempt excluded every entry.
			hasIncrementalEntries = true
			break
		}
	}

	if hasIncrementalEntries {
		// incremental hooks already wrote entries -- do final drain, write footer, and generate artifacts
		return finalizeIncrementalSession(projectRoot, state, rawPath, adapter, result)
	}

	// Snapshot before the adapter opens the path: validation must apply to
	// the same file whose entries we are about to import.
	var sourceSnapshot os.FileInfo
	if state.AdapterName == "claude-code" {
		sourceSnapshot, err = claudesource.Snapshot(state.SessionFile)
		if err != nil {
			return nil, fmt.Errorf("stat native session before read: %w", err)
		}
	}
	// read entries from session file. A Claude source is read from the same
	// offset it is validated from: entries before it are never imported, so a
	// foreign turn in that window can neither condemn nor ride along.
	var rawEntries []adapters.RawEntry
	reader, incremental := adapter.(adapters.IncrementalReader)
	// An Amp recording's offset is the line of the prompt that began it, which
	// ox-bridge.ts wrote before the prime: the offset alone bounds it.
	startsAtPrompt := incremental && state.AmpStartsAtPrompt()
	atRead := session.CheckTranscript(state) // compared when placed: a rewrite during the read places nothing
	if incremental && (startsAtPrompt || (state.AdapterName == "claude-code" && state.StartOffset > 0)) {
		rawEntries, _, err = reader.ReadFromOffset(state.SessionFile, state.StartOffset)
	} else {
		rawEntries, err = adapter.Read(state.SessionFile)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read session: %w", err)
	}
	if err := session.CheckNativeSourceBinding(state); err != nil {
		return nil, err
	}
	if state.AdapterName == "claude-code" {
		repoRoot := state.WorkspacePath
		if repoRoot == "" {
			repoRoot = projectRoot
		}
		// A native turn can be appended while Read runs. Check everything this
		// recording could import before using any returned entries, even when
		// it read none. Turns from before the recording began are filtered out
		// below and never published, so they do not decide ownership.
		if err := validateRecordedSource(state, repoRoot, state.StartOffset, sourceSnapshot); err != nil {
			if errors.Is(err, claudesource.ErrUntrustedSource) {
				return nil, fmt.Errorf("claude source no longer belongs to repository: %w", err)
			}
			return nil, fmt.Errorf("cannot verify claude source ownership right now: %w", err)
		}
	}

	// filter out entries from before session recording started.
	// the adapter reads ALL entries from the JSONL file, but we only want
	// entries created after ox session start was called.
	if !state.StartedAt.IsZero() && !startsAtPrompt {
		rawEntries = filterReconstructedEntries(rawEntries, state)
	}

	if len(rawEntries) == 0 {
		// prompts were sent and none were read back: say so before the
		// empty-session return, as incremental finalize does
		notePromptCapture(context.Background(), state, result, 0)
		return result, nil // nothing to process
	}

	// get repo ID for context path
	repoID := getRepoIDOrDefault(projectRoot)

	// create store
	contextPath := session.GetContextPath(repoID)
	if contextPath == "" {
		return nil, fmt.Errorf("failed to get context path")
	}

	store, err := session.NewStore(contextPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create store: %w", err)
	}

	// use session name from recording state (created at start time)
	// instead of generating a new name, which would have a different timestamp and
	// potentially different username, causing path mismatches
	filename := session.GetSessionName(state.SessionPath)

	// create redactor for secret scrubbing
	redactor, parseErrs := session.NewRedactorWithCustomRules(projectRoot)
	if len(parseErrs) > 0 {
		// A partial policy cannot authorize publishing any reconstructed session.
		return nil, fmt.Errorf("invalid redaction policy (%d errors)", len(parseErrs))
	}

	// convert raw entries to session entries and redact secrets
	entries := session.ConvertRawEntries(rawEntries)

	// redact secrets from entries (modifies in place)
	result.SecretsRedacted = redactor.RedactEntries(entries)

	// also redact the raw JSON if present
	for i := range rawEntries {
		if len(rawEntries[i].Raw) > 0 {
			var rawData map[string]any
			if json.Unmarshal(rawEntries[i].Raw, &rawData) == nil {
				if redactor.RedactMap(rawData) {
					if redactedJSON, err := json.Marshal(rawData); err == nil {
						rawEntries[i].Raw = redactedJSON
					}
				}
			}
		}
	}

	// validate processed entries for data quality issues
	if validation := validateEntries(entries); validation.hasIssues() {
		result.DataWarnings = append(result.DataWarnings, validation.Errors...)
		result.DataWarnings = append(result.DataWarnings, validation.Warnings...)
		for _, e := range validation.Errors {
			slog.Warn("session data error", "issue", e, "session", state.AgentID)
		}
		for _, w := range validation.Warnings {
			slog.Info("session data warning", "issue", w, "session", state.AgentID)
		}
	}

	// write raw session (with secrets redacted)
	rawWriter, err := store.CreateRawForProject(filename, projectRoot)
	if err != nil {
		return nil, fmt.Errorf("failed to create raw session: %w", err)
	}

	// use AgentType from recording state if set, fall back to AdapterName
	// canonicalize to prevent drift ("claude" vs "claude-code")
	agentTypeForMeta := adapters.CanonicalAdapterName(state.AgentType)
	if agentTypeForMeta == "" {
		agentTypeForMeta = adapters.CanonicalAdapterName(state.AdapterName)
	}

	// fall back to recording state model for generic adapters
	if result.Model == "" && state.Model != "" {
		result.Model = state.Model
	}

	// write header with metadata; SessionID keeps the raw header a crash-safe
	// carrier of the start-minted ID on the reconstruct path too (daemon
	// orphan-finalize recovers it from here when meta.json was never written)
	meta := &session.StoreMeta{
		Version:                "1.0",
		SessionID:              state.SessionID,
		ContinuedFromSessionID: state.ContinuedFromSessionID,
		CreatedAt:              state.StartedAt,
		AgentID:                state.AgentID,
		AgentType:              agentTypeForMeta,
		AgentVersion:           result.AgentVersion,
		Model:                  result.Model,
		Username:               identity.AttributionDisplayName(projectEndpoint, config.GetDisplayName()),
		RepoID:                 repoID,
		OxVersion:              version.Version,
		NativeSessions:         state.NativeSessions,
		StoppedAt:              state.StoppedAt,
		TraceCapture:           state.Trace,
	}
	if err := rawWriter.WriteHeader(meta); err != nil {
		rawWriter.Close()
		return nil, fmt.Errorf("failed to write header: %w", err)
	}

	// write entries; titles are decided as the live recording would decide
	// them (its seed, its start and resume positions)
	if err := rawWriter.DecideEntriesFor(state, session.StartTitleSeed(projectRoot, state), entries, atRead); err != nil { // a replay from the start
		rawWriter.Close()
		return nil, fmt.Errorf("decide entries: %w", err)
	}
	// kept is the turns written: the summary and the prompt count below are
	// published to the Ledger, so they must never be drawn from a turn the
	// writer passed over (another project's), as the incremental path draws
	// them from raw.jsonl read back
	kept := make([]session.Entry, 0, len(entries))
	for _, entry := range entries {
		var err error
		if entry.Type == session.EntryTypeTitle {
			err = rawWriter.WriteTitle(entry)
		} else {
			// another project's turn is passed over here as live capture passes it
			var wrote bool
			if wrote, err = rawWriter.WriteReplayed(entry, rawEntryMap(entry)); wrote {
				kept = append(kept, entry)
			}
		}
		if err != nil {
			rawWriter.Close()
			return nil, fmt.Errorf("failed to write entry: %w", err)
		}
	}
	// what was written, not what was read: a title can be decided into no line
	result.EntryCount = rawWriter.Count()

	if err := rawWriter.Close(); err != nil {
		return nil, fmt.Errorf("failed to close raw session: %w", err)
	}
	result.RawPath = rawWriter.FilePath()
	notePromptCapture(context.Background(), state, result, session.CountUserTurns(kept))

	// generate local summary (no server API call - the calling agent will summarize via prompt)
	localSummary := session.LocalSummary(kept)
	summaryResp := &session.SummarizeResponse{
		Summary: localSummary,
	}

	result.Summary = publishableSummary(localSummary)

	// use the session name from recording state (generated at start time)
	// to ensure cache and ledger directories always match
	sessionName := session.GetSessionName(state.SessionPath)
	result.SessionName = sessionName

	// resolve ledger path early so we can compute the session dir for the summary prompt
	ledgerPath, ledgerErr := resolveLedgerPath()
	if ledgerErr == nil {
		result.LedgerSessionDir = filepath.Join(ledgerPath, "sessions", sessionName)
	}

	// Resolve summarizer mode early so the `off` case can skip both the
	// SummaryPrompt construction and the needs-summary marker — otherwise
	// `off` falls through to the inline path: the calling agent receives a
	// non-empty summary_prompt, the doctor sees a needs-summary marker, and
	// the user's explicit "don't summarize" choice is silently ignored.
	// See PR #583 review thread on cmd/ox/agent_session.go:1166.
	summarizerMode := config.GetAgentSummarizer(projectRoot)
	summarizerOff := summarizerMode == config.AgentSummarizerOff

	// A held session gets its hold before anything the daemon reacts to, and
	// no summary prompt: push-summary publishes (GH #1093). If the hold cannot
	// be recorded, the stop fails and the recording state is kept. A session
	// deleted on SageOx while it streamed is held the same way, for its own reason.
	deletedOnServer := liveDeletedOnServer(state.SessionPath)
	collectLiveSecretWithheldNotices(result, state)
	held := deletedOnServer || stopHoldsSession(projectRoot, state)
	switch {
	case deletedOnServer:
		if err := holdDeletedOnServer(result, state.SessionPath, "session_stop"); err != nil {
			return nil, &captureCompleteError{err}
		}
	case held:
		if err := holdStoppedSession(result, state, filepath.Dir(result.RawPath), "session_stop"); err != nil {
			return nil, &captureCompleteError{err}
		}
	}

	// Compress raw.jsonl into the ledger cache (.sageox/cache/summary-input/)
	// before the summarizer reads it. ConversationOnly mode keeps user+assistant
	// turns verbatim, tool entries become compact markers, system entries are
	// dropped. Typically 50-80% smaller on real sessions. Local-only derived
	// data per .claude/rules/ledger-cache.md; never committed, never LFS-uploaded.
	// Falls back to raw.jsonl if compression (or ledger path resolution) fails.
	//
	// Skip compression entirely when summarizer is off — no summarizer will
	// ever read the optimized file, so the work is pure waste.
	if !summarizerOff && !held {
		summaryInputPath := writeOptimizedJSONLForSummary(result.RawPath, ledgerPath, sessionName)
		if summaryInputPath == "" {
			summaryInputPath = result.RawPath
		}
		result.SummaryPrompt = session.BuildSummaryPrompt(kept, summaryInputPath, result.LedgerSessionDir)

		// mark that this session needs summary generation (cleared when push-summary succeeds)
		sessionCacheDir := filepath.Dir(result.RawPath)
		_ = session.WriteNeedsSummaryMarker(sessionCacheDir, result.RawPath, result.LedgerSessionDir)
	}

	// generate all session artifacts via shared path
	if result.RawPath != "" {
		rawSession, readErr := store.ReadSession(filename)
		if readErr == nil && rawSession != nil {
			artifactPaths, artifactErr := session.WriteSessionArtifacts(filepath.Dir(result.RawPath), rawSession, summaryResp)
			if artifactErr != nil {
				_ = doctor.SetNeedsDoctorAgent(projectRoot)
				slog.Debug("artifact generation failed", "error", artifactErr)
			} else {
				result.SummaryMDPath = artifactPaths.SummaryMD
				result.SessionMDPath = artifactPaths.SessionMD
			}
		}
	}

	// check for plan.md saved during session (via `ox agent <id> session plan`)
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

	if held {
		slog.Info("session held on this machine, skipping upload", "session", sessionName, "deleted_on_server", deletedOnServer)
		result.LedgerSessionDir = ""
		result.UploadWarning = heldSessionWarning(sessionName)
		if deletedOnServer {
			result.UploadWarning = deletedOnServerWarning
		}
		return result, nil
	}
	// the publication boundary (C3): both upload modes below publish, the async
	// one through the daemon, so a delete heard since the check above stops here
	if errors.Is(refuseDeletedOnServer(state.SessionPath), errSessionDeletedOnServer) {
		return holdRefusedAsDeleted(result, state.SessionPath, filepath.Dir(result.RawPath))
	}

	// LFS upload pipeline: upload content files to LFS blob storage,
	// write meta.json to ledger, commit and push.
	// This is best-effort -- session processing already succeeded.
	// No spinner here -- bubbletea conflicts with Claude Code's own epoll on stdin.
	//
	// SESSION SUMMARIZATION — see ADR-016 for full rationale.
	//
	// Three modes are recognized; only the first two are implemented:
	//
	//   inline    — the CLI drives summarization. SummaryPrompt is returned
	//               to the calling agent, which runs the LLM in its existing
	//               warm conversation context and pipes the result to
	//               `ox session push-summary`. Cheap (input tokens are mostly
	//               cache-reads from the agent's existing context); blocks
	//               the user in the foreground for 30–120s. **Default.**
	//
	//   delegated — the daemon drives summarization. CLI uploads raw.jsonl +
	//               meta.json synchronously (small, durability-critical),
	//               signals the daemon, and returns immediately. The daemon
	//               (`internal/daemon/agentwork/session_finalize.go`) spawns
	//               the user's configured LLM CLI (claude/codex/gemini)
	//               against the cached raw.jsonl — every call is a *fresh*
	//               cold prompt, ~10× more expensive than inline on the same
	//               session. The only thing this buys the user is getting
	//               their terminal back immediately at session-stop.
	//
	//   off       — no summarization at all. Session uploads to the ledger
	//               but no summary.md / summary.json is produced. Handled
	//               by the `summarizerOff` guard above the prompt-building
	//               block: the SummaryPrompt stays empty and no
	//               needs-summary marker is written. Dispatch below treats
	//               `off` exactly like `inline` — non-async upload — but
	//               with no summary work for the calling agent to do.
	//
	//   cloud     — RESERVED. SageOx cloud-side summarization. Not implemented.
	//
	// Default is `inline` because the cost asymmetry is too large to default
	// to the expensive path. Users who want non-blocking session-stop and are
	// OK paying the token cost can opt into `delegated`. ResolveAgentSummarizer
	// honors (in priority order): the legacy SAGEOX_ASYNC_SESSION_UPLOAD /
	// OX_SESSION_INLINE_SUMMARY env vars (deprecated, one-release shim), the
	// `agent.summarizer` user-config key, and finally the inline default.
	// Route sync-vs-async through the capability-aware dispatcher in
	// internal/session. When the daemon isn't viable (sandbox / ephemeral
	// / OX_NO_DAEMON) or won't outlive the agent (an Amp orb, which pauses
	// once the agent is idle), the dispatcher forces sync even if the user opted
	// into `delegated` — otherwise the daemon RPC silently no-ops and
	// the session sits in the cache until `ox doctor` sweeps it. Prior
	// to this dispatcher, `delegated` + no daemon = lost upload
	// orchestration in every sandbox.
	userPrefersAsync := summarizerMode == config.AgentSummarizerDelegated
	finalizeMode := finalizeModeForSessionStop(userPrefersAsync)
	asyncUpload := finalizeMode == session.FinalizeAsyncDaemon
	if userPrefersAsync && !asyncUpload {
		slog.Info("session finalize: delegated summarizer requested but daemon not viable — falling back to sync upload",
			"session", sessionName)
	}

	if ledgerErr != nil {
		// couldn't resolve ledger path - skip upload
		_ = doctor.SetNeedsDoctorAgent(projectRoot)
		fmt.Fprintf(os.Stderr, "warning: LFS upload skipped (no ledger): %v\n", ledgerErr)
		result.LedgerSessionDir = "" // clear since upload didn't happen
		result.UploadWarning = "Session saved locally but ledger upload skipped (no ledger). Run 'ox doctor' to retry."
	} else if asyncUpload {
		// async mode: copy files to ledger dir locally, signal daemon to upload+finalize
		if result.EntryCount == 0 {
			// nothing to upload — skip copy and daemon signal entirely.
			// the header-only raw.jsonl written at session start (plus any footer a
			// finalize door stamped) is not worth committing.
			slog.Info("async upload skipped: session has no entries", "session", sessionName)
		} else if copyErr := copySessionCacheToLedger(result, state, ledgerPath, sessionName); copyErr != nil {
			slog.Warn("async copy to ledger failed", "error", copyErr)
			_ = doctor.SetNeedsDoctorAgent(projectRoot)
			result.UploadWarning = "Session saved locally but async copy failed. Run 'ox doctor' to retry."
			result.LedgerSessionDir = ""
		} else {
			// signal daemon to finalize (fire-and-forget)
			signalStart := time.Now()
			signalErr := signalDaemonSessionFinalize(sessionName, ledgerPath, filepath.Dir(result.RawPath), projectRoot)
			result.UploadMs = time.Since(signalStart).Milliseconds()
			if signalErr != nil {
				slog.Info("daemon signal failed, doctor will catch it", "error", signalErr)
				_ = doctor.SetNeedsDoctorAgent(projectRoot)
			} else {
				// clear summary prompt — daemon handles summary generation.
				// This is the user-facing payoff of ADR-016: the calling
				// agent sees an empty summary_prompt, knows the daemon owns
				// it, and can return control to the user immediately instead
				// of holding them in the foreground for an inline LLM call.
				result.SummaryPrompt = ""
				result.UploadWarning = ""
			}
		}
	} else {
		uploadStart := time.Now()
		uploadErr := uploadSessionBeforeHostEnds(sessionName, daemonOutlivesSession(), func() error {
			return uploadSessionToLedger(projectRoot, result, state, ledgerPath, sessionName)
		}, time.Sleep)
		result.UploadMs = time.Since(uploadStart).Milliseconds()
		if errors.Is(uploadErr, errSessionDeletedOnServer) {
			return holdRefusedAsDeleted(result, state.SessionPath, filepath.Dir(result.RawPath))
		}
		if uploadErr != nil {
			uploadWarning, markDoctor := reportSessionUploadFailure(os.Stderr, projectRoot, uploadErr, daemonOutlivesSession())
			if markDoctor {
				_ = doctor.SetNeedsDoctorAgent(projectRoot)
			}
			result.UploadWarning = uploadWarning
			result.LedgerSessionDir = "" // clear since upload didn't succeed
		} else {
			// keep cache alive — raw.jsonl in ledger becomes an LFS stub after push,
			// but push-summary needs to read it. Cache is pruned later by
			// clearNeedsSummaryMarkerForSession after push-summary completes.

			// rewrite secondary artifact paths (summary.md, session.md) to ledger
			// but keep RawPath pointing to cache so agents can read raw.jsonl
			pipeline.RewriteSecondaryPaths(pipeline.OSFileSystem{}, result)
		}
	}

	return result, nil
}

// reportSessionUploadFailure writes a user-facing warning for a failed
// session upload to stderr, returns the structured UploadWarning string, and
// reports whether the caller should set the doctor retry marker.
//
// Distinguishes Ledger staging/commit/push failures (after LFS upload already
// succeeded) from actual LFS upload failures, and notes that the daemon retries
// on its own when daemonRetries is true (sageox/ox#2400).
func reportSessionUploadFailure(stderr io.Writer, projectRoot string, uploadErr error, daemonRetries bool) (uploadWarning string, setDoctorMarker bool) {
	if errors.Is(uploadErr, api.ErrReadOnly) {
		fmt.Fprintln(stderr, "\nUpload skipped — you have read-only access to this public repo.")
		fmt.Fprintln(stderr, "To upload sessions, request team membership from an admin.")
		return "", false
	}

	if pipeline.IsAuthRelatedError(uploadErr.Error()) {
		fmt.Fprintf(stderr, "warning: session upload failed — credentials expired or revoked\n")
		warning := "Session saved locally. " + auth.ReauthenticationRemedy(endpoint.GetForProject(projectRoot)) + " Then run 'ox doctor' to retry upload."
		fmt.Fprintf(stderr, "  %s\n", warning)
		return warning, true
	}

	var commitErr *ledgerCommitError
	if errors.As(uploadErr, &commitErr) {
		if daemonRetries {
			fmt.Fprintf(stderr, "warning: ledger commit failed (session saved locally; daemon retries automatically): %v\n", uploadErr)
			fmt.Fprintf(stderr, "  troubleshoot: ox status, ox doctor, ox daemon logs\n")
			return "Session saved locally; ledger commit failed and the daemon will retry automatically. Run 'ox doctor' to retry sooner.", true
		}
		fmt.Fprintf(stderr, "warning: ledger commit failed (session saved locally): %v\n", uploadErr)
		fmt.Fprintf(stderr, "  troubleshoot: ox status, ox doctor, ox daemon logs\n")
		return "Session saved locally; ledger commit failed. Run 'ox doctor' to retry.", true
	}

	if daemonRetries {
		fmt.Fprintf(stderr, "warning: LFS upload failed (session saved locally; daemon retries automatically): %v\n", uploadErr)
		fmt.Fprintf(stderr, "  troubleshoot: ox status, ox doctor, ox daemon logs\n")
		return "Session saved locally; ledger upload failed and the daemon will retry automatically. Run 'ox doctor' to retry sooner.", true
	}
	fmt.Fprintf(stderr, "warning: LFS upload failed (session saved locally): %v\n", uploadErr)
	fmt.Fprintf(stderr, "  troubleshoot: ox status, ox doctor, ox daemon logs\n")
	return "Session saved locally but ledger upload failed. Run 'ox doctor' to retry.", true
}

// finalizeModeForSessionStop resolves the session-stop dispatch mode using
// the same daemon availability contract the rest of the CLI obeys. The
// runtime capability probe catches sandboxes / OX_NO_DAEMON, while the
// historical SAGEOX_DAEMON=false off-switch is enforced in daemon.IsDaemonDisabled.
func finalizeModeForSessionStop(userPrefersAsync bool) session.FinalizeDispatchMode {
	return session.ChooseFinalizeMode(daemonOutlivesSession(), userPrefersAsync)
}

// daemonOutlivesSession reports whether work handed to the daemon at session
// end gets to run: the daemon must be enabled, and the machine must keep
// running after the coding agent finishes. An Amp orb passes the first test
// and fails the second — its daemon is frozen when the orb pauses, minutes
// after the agent goes idle — so session end there uploads before returning
// (sageox/ox#1314).
func daemonOutlivesSession() bool {
	return !daemon.IsDaemonDisabled() && !runtime.Caps().HostEndsWithAgent
}

// publishableSummary drops a local summary that is only a stats line. With no
// user message to name a topic, session.LocalSummary returns just "0 user
// messages, 1 assistant responses. ...", which meta.json's writer rejects as
// a leaked failure stub (ox-qqka). That failed every upload of an Amp orb
// session, whose recording starts after the thread's first prompt
// (sageox/ox#1318, #1425). The stop result carries the normalized value, so
// the stop's JSON doesn't repeat the stub either. An empty summary is legal,
// and the summarizer fills it later.
func publishableSummary(summary string) string {
	if lfs.IsLeakySummaryString(summary) {
		return ""
	}
	return summary
}

// uploadSessionToLedger uploads cached blobs to LFS, then commits and pushes
// their pointers together with session metadata.
// If this fails, the session data is safe in the local cache and doctor can retry.
// ledgerPath and sessionName are pre-computed by the caller.
func uploadSessionToLedger(projectRoot string, result *agentSessionResult, state *session.RecordingState, ledgerPath, sessionName string) error {
	return uploadSessionToLedgerWithEffects(projectRoot, result, state, ledgerPath, sessionName, productionSessionUploadEffects())
}

func uploadSessionToLedgerWithEffects(projectRoot string, result *agentSessionResult, state *session.RecordingState, ledgerPath, sessionName string, effects sessionUploadEffects) error {
	if err := session.CheckNativeSourceBinding(state); err != nil {
		return err
	}
	// the publication boundary (C3): read now, before the first Ledger write,
	// never from a value the stop read before generating artifacts
	if err := refuseDeletedOnServer(state.SessionPath); err != nil {
		return err
	}
	sessionsDir := filepath.Join(ledgerPath, "sessions")
	sessionDir := filepath.Join(sessionsDir, sessionName)
	sourceCacheDir := filepath.Dir(result.RawPath)
	recordingID := stopRecordingID(result, state)
	publicationID := session.PendingUploadID(sourceCacheDir)
	if publicationID == "" {
		publicationID = recordingID
	}
	if err := session.CheckFinalizedLedgerSessionDestination(sessionDir, sessionName, publicationID); err != nil {
		return err
	}

	// durable ID precedence via the shared resolver: a preserved meta.json
	// ID (prior stop attempt, e.g. LFS upload failed and we're retrying)
	// beats the start-minted state ID; only mints fresh when neither exists
	// (recordings started under an older binary). Non-NotExist read errors
	// are fatal — see PreservedSessionID doc. Resolved before the builder is
	// constructed so sessionMetaBase always receives the final ID.
	//
	// Read BEFORE the draft purge below, and before CopySessionToLedger: a
	// draft placeholder is an extra durable carrier of the ses_ id (it
	// survives .recording.json being cleared), and the purge deletes the very
	// meta.json that carries it. Reading in the wrong order would rotate an id
	// already circulating in PR bodies and commit trailers.
	// Supersede any draft placeholder wholesale (ADR-029). While meta.draft is
	// true every file in that directory is provisional — including a
	// summary.json/summary.md the SageOx server may have authored against the
	// zero-turn draft and pushed, which a finalize-time `git pull --rebase`
	// folds into our working tree. Those describe nothing and must never
	// survive into the finalized session as if an LLM had read the transcript.
	// A zero-entry stop produces no finalize commit, so any draft placeholder
	// must be retracted and pushed explicitly. For non-empty sessions, clear
	// only the draft worktree here and commit the git deletion atomically
	// alongside the finalized files inside commitAndPushLedgerWithMeta, so no
	// standalone `session-draft: supersede` commit sits in HEAD for a daemon
	// rebase to replay over meta.json mid-finalize (sageox/ox#2400).
	if result.EntryCount == 0 {
		_, wasDraft, err := supersedeDraftForFinalize(ledgerPath, sessionName)
		if err != nil {
			return fmt.Errorf("preserve existing SessionID for %s: %w", sessionName, err)
		}
		if wasDraft {
			if retractErr := commitDraftRetraction(ledgerPath, sessionName); retractErr != nil {
				slog.Warn("draft retraction failed", "session", sessionName, "error", retractErr)
			}
		}
		return nil
	}

	preservedID, _, err := prepareDraftForFinalize(ledgerPath, sessionName)
	if err != nil {
		return fmt.Errorf("preserve existing SessionID for %s: %w", sessionName, err)
	}

	// copy raw.jsonl + secondary artifacts to ledger dir
	if err := pipeline.CopySessionToLedger(pipeline.OSFileSystem{}, result, ledgerPath, sessionName); err != nil {
		return err
	}

	sessionID := session.ResolveOrMintSessionID(preservedID, recordingID)
	traceCache, traceMeta, traceErr := session.MaterializeTraces(ledgerPath, state.SessionPath, state.Trace)
	if traceErr != nil {
		slog.Warn("trace materialization skipped", "error", traceErr)
		traceMeta = nil
	}

	// write meta.json first (before LFS upload) to preserve session metadata even if LFS fails
	projectEndpoint := endpoint.GetForProject(projectRoot)
	displayName := identity.AttributionDisplayName(projectEndpoint, config.GetDisplayName())
	metaBuilder := sessionMetaBase(sessionName, displayName, state.AgentID, state.AdapterName, state.StartedAt, projectRoot, sessionID).
		Model(result.Model).
		Title(state.Title).
		EntryCount(result.EntryCount).
		PromptCapture(state.PromptsSeen, result.PromptsCaptured).
		Summary(result.Summary).
		StopReason(session.StopReasonStopped).
		ContinuedFromSessionID(state.ContinuedFromSessionID).
		ProducedCommits(state.ProducedCommits).
		ProducedPlans(state.ProducedPlans).
		LinkedPRs(state.LinkedPRs).
		LinkedIssues(state.LinkedIssues).
		NativeSessions(state.NativeSessions).
		StoppedAt(session.ResolveStoppedAt(requestedStopTime(state, sessionDir), result.RawPath, time.Now())).
		// staged: meta.json is being written here, BEFORE the LFS upload +
		// git push below. The transition to uploaded (and the notify) happens
		// only after commitAndPushLedger succeeds — see the M5 block at the
		// end of this function. Setting uploaded here would lie about a
		// session that may never reach the remote.
		LinkageStatus(lfs.LinkageStatusStaged)

	// Record retry ownership before the ledger gains a final meta.json: once
	// that file exists, findOrphanedSessionsInDir skips this session unless
	// the marker is present, so every failure below must leave it behind.
	if err := session.WriteUploadRetryPending(sourceCacheDir, sessionID); err != nil {
		return fmt.Errorf("record pending session upload: %w", err)
	}

	meta, err := writeInitialSessionMeta(sessionDir, state.AgentID, metaBuilder, contextUseSource{
		// the trace lives beside the LOCAL raw.jsonl (recording cache), which
		// still holds real bytes here — the ledger copy becomes a pointer stub
		// after upload and can never be read for this.
		TraceDir:        sourceCacheDir,
		ProducedCommits: len(state.ProducedCommits),
		AllowJudged:     allowJudgedEvidenceForProject(projectRoot),
	})
	if err != nil {
		return fmt.Errorf("write meta.json: %w", err)
	}

	if err := prepareSessionUpload(context.Background(), ledgerPath, sessionName); err != nil {
		return fmt.Errorf("prepare session upload: %w", err)
	}
	// Retain any redaction audit prepareSessionUpload persisted to meta.json
	// so an in-memory restore below never loses redaction records.
	if prepared, readErr := lfs.ReadSessionMeta(sessionDir); readErr == nil && prepared != nil && !prepared.IsDraft() {
		meta = prepared
	}

	// upload content files to LFS blob storage
	fileRefs, err := effects.uploadLFS(projectRoot, sessionDir)
	if err != nil {
		if errors.Is(err, api.ErrReadOnly) {
			// Read-only access is not retryable; a marker would only hand doctor
			// a retry that fails the same way.
			_ = os.Remove(filepath.Join(sourceCacheDir, session.UploadRetryPendingFile))
			return err // don't wrap, don't set doctor marker
		}
		return fmt.Errorf("LFS upload: %w", err)
	}
	if traceMeta != nil && effects.uploadTraces != nil {
		traceRefs, traceErr := effects.uploadTraces(projectRoot, traceCache, sessionDir)
		if traceErr != nil {
			slog.Warn("trace upload skipped", "error", traceErr)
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

	// Persist the uploaded refs before preparing the ledger copy for git.
	// The source cache retains the real content through any push failure.
	// If a concurrent daemon rebase removed meta.json or reverted it to a
	// draft placeholder during uploadLFS, restore from our in-memory meta.
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return fmt.Errorf("ensure session dir for meta.json: %w", err)
	}
	if err := lfs.MutateSessionMeta(context.Background(), sessionDir, func(current *lfs.SessionMeta) (*lfs.SessionMeta, error) {
		if current == nil || current.IsDraft() {
			if meta == nil {
				return nil, fmt.Errorf("session metadata disappeared during upload")
			}
			restored := *meta
			current = &restored
		}
		current.Files = fileRefs
		if traceMeta != nil {
			current.Trace = traceMeta
		}
		meta = current // retain the redaction audit written before upload
		return current, nil
	}); err != nil {
		return fmt.Errorf("update meta.json with LFS refs: %w", err)
	}

	// ensure sessions/.gitignore exists
	if err := ensureSessionsGitignore(sessionsDir); err != nil {
		return fmt.Errorf("ensure .gitignore: %w", err)
	}

	store, err := session.NewStore(ledgerPath)
	if err != nil {
		return fmt.Errorf("open session recovery store: %w", err)
	}
	recoveryCacheDir, err := store.PreserveSessionCache(sessionDir, sourceCacheDir)
	if err != nil {
		return err
	}

	// Publish pointers in the first commit. A raw-only intermediate push can
	// trigger GitLab GC before the pointers arrive, unlinking uploaded objects.
	// AssertUploaded: uploadLFS succeeded above; the source cache is untouched.
	if _, err := lfs.WritePointerFiles(sessionDir, lfs.AssertUploadedManifest(fileRefs)); err != nil {
		return fmt.Errorf("write LFS pointer files: %w", err)
	}

	// commit the pointers, meta.json, and .gitignore together and push
	if err := effects.runCommitInitial(ledgerPath, sessionName, meta); err != nil {
		// set marker - session saved locally but not synced to remote
		_ = doctor.SetNeedsDoctorAgent(projectRoot)
		return &ledgerCommitError{err: err}
	}
	if recoveryCacheDir != "" {
		if err := os.RemoveAll(recoveryCacheDir); err != nil {
			slog.Debug("prune session recovery copy", "dir", recoveryCacheDir, "error", err)
		}
	}
	_ = os.Remove(filepath.Join(sourceCacheDir, session.UploadRetryPendingFile))

	// reverse-link reconciliation: the session is committed, so record its
	// ses_ id + outcome=stopped in the meta.json of every plan it produced
	// (slugs in hand — no directory scan), then commit those plan dirs.
	// Best-effort; see reconcileProducedPlansAtStop.
	effects.reconcilePlans(projectRoot, state.ProducedPlans, meta.EffectiveSessionID())

	// M5: the push succeeded — the session URL is now viewable. Transition
	// LinkageStatus to uploaded and best-effort notify the SageOx server so
	// the (v2) GitHub App reconciler can refresh any PR sticky comment. The
	// notify is fire-and-forget: a failure leaves the session in
	// notify_failed for `ox doctor` to retry, and never affects the
	// already-successful upload. Server-reported PR-link misses become
	// repair tasks in the stop output — the agent still holds the session
	// context and can fix the PR bodies with its own tooling.
	for _, miss := range effects.finalizeLinkage(projectRoot, sessionDir, meta, sessionName) {
		result.PRLinkMisses = append(result.PRLinkMisses, fmt.Sprintf(
			"PR %s is missing its session link — append this exact final line to its body: %s",
			miss.PRURL, miss.ExpectedLine))
	}

	return nil
}

// writeInitialSessionMeta persists the first durable metadata snapshot before
// consuming the per-agent contribution score. If the write fails, the score
// remains available for a retry instead of being silently lost alongside the
// failed meta.json write.
//
// ctxUse names the directory holding the session's real context-trace.jsonl;
// when it carries at least one event the derived context-use rollup is stamped
// on the meta (lfs.ContextUseRollupFromDir), otherwise the field is omitted.
func writeInitialSessionMeta(sessionDir, agentID string, builder *lfs.SessionMetaBuilder, ctxUse contextUseSource) (*lfs.SessionMeta, error) {
	scoreFile, err := session.ReadSageoxScore(agentID)
	if err != nil {
		return nil, fmt.Errorf("read SageOx score: %w", err)
	}
	if scoreFile != nil {
		builder.SageoxScore(scoreFile.Score, string(scoreFile.Category), scoreFile.Reason).
			SageoxScoreSource(lfs.SageoxScoreSourceSelfReported)
	} else {
		// A prior attempt may have persisted metadata and consumed the score
		// carrier before a later LFS/push failure. Preserve that durable score on
		// retry instead of overwriting meta.json with an unscored rebuild.
		existing, readErr := lfs.ReadSessionMeta(sessionDir)
		if readErr == nil && existing.SageoxScore != nil {
			builder.SageoxScore(*existing.SageoxScore, existing.SageoxScoreCategory, existing.SageoxScoreReason).
				SageoxScoreSource(existing.SageoxScoreSource)
		} else if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return nil, fmt.Errorf("read existing session metadata: %w", readErr)
		}
	}

	if rollup := lfs.ContextUseRollupFromDir(ctxUse.TraceDir, ctxUse.ProducedCommits, ctxUse.AllowJudged); rollup != nil {
		builder.ContextUse(rollup)
	}

	meta := builder.Build()
	if err := lfs.WriteSessionMeta(sessionDir, meta); err != nil {
		return nil, err
	}

	// Cleanup remains best-effort, but only after a successfully read score has
	// a durable carrier. Missing scores need no cleanup; unreadable scores are
	// preserved above for diagnosis and retry rather than silently discarded.
	if scoreFile != nil {
		_ = session.CleanupSageoxScore(agentID)
	}
	return meta, nil
}

// contextUseSource tells writeInitialSessionMeta where the recording's
// context-trace.jsonl lives and the inputs contextuse.Build needs.
type contextUseSource struct {
	TraceDir        string // directory holding the REAL trace bytes; "" = no rollup
	ProducedCommits int
	AllowJudged     bool // attribution.allow_judged_evidence
}

// allowJudgedEvidenceForProject resolves attribution.allow_judged_evidence
// through the same project-over-user merge as every other attribution knob.
// An unreadable project config resolves to the default (false).
func allowJudgedEvidenceForProject(projectRoot string) bool {
	projCfg, _ := config.LoadProjectConfig(projectRoot)
	if projCfg == nil {
		projCfg = &config.ProjectConfig{}
	}
	return resolveProjectAttribution(projCfg).AllowJudgedEvidence
}

// reconcileProducedPlansAtStop records the session id + a "stopped" outcome
// in the meta.json Provenance of every plan a just-stopped session produced
// (plan.ReconcileSessionOutcome), then commits each plan's events.jsonl and
// meta.json, never the rest of its dir (commitPlanToLedger; data/plans/ is not
// covered by the session commit). It leaves events.jsonl alone: those lines
// are never edited (internal/plan/events.go). Slug-driven — no directory scan
// — and best-effort: a meta.json write that fails is logged at debug and
// skipped; a commit that fails is retried by the next `ox agent prime`.
func reconcileProducedPlansAtStop(projectRoot string, slugs []string, sessionID string) {
	for _, slug := range slugs {
		if err := plan.ReconcileSessionOutcome(projectRoot, slug, sessionID, plan.SessionOutcomeStopped); err != nil {
			slog.Debug("plan reconcile at stop failed", "slug", slug, "error", err)
			continue
		}
		_, _, info, err := plan.Load(projectRoot, slug)
		if err != nil {
			slog.Debug("plan reconcile load failed", "slug", slug, "error", err)
			continue
		}
		if cerr := commitPlanToLedger(projectRoot, info.Dir); cerr != nil {
			slog.Debug("plan reconcile commit failed", "slug", slug, "error", cerr)
		}
	}
}

func stopRecordingID(result *agentSessionResult, state *session.RecordingState) string {
	if state.SessionID != "" {
		return state.SessionID
	}
	return session.ReadHeaderSessionID(result.RawPath)
}

// Delegated stop can write into the Ledger before the daemon sees the session.
// Protect that write with the same ownership check and lock as daemon staging.
func copySessionCacheToLedger(result *agentSessionResult, state *session.RecordingState, ledgerPath, sessionName string) error {
	waitForGCSwap(ledgerPath)
	return gitutil.WithRepoLock(context.Background(), ledgerPath, func() error {
		sessionDir := filepath.Join(ledgerPath, "sessions", sessionName)
		if err := session.CheckFinalizedLedgerSessionDestination(sessionDir, sessionName, stopRecordingID(result, state)); err != nil {
			return err
		}
		return pipeline.CopySessionToLedger(pipeline.OSFileSystem{}, result, ledgerPath, sessionName)
	})
}

// signalDaemonSessionFinalize sends a fire-and-forget IPC message to the daemon
// to upload and finalize a session asynchronously. Returns an error if the daemon
// is unreachable or the IPC message fails (caller should flag for doctor).
func signalDaemonSessionFinalize(sessionName, ledgerPath, cachePath, projectRoot string) error {
	client := daemon.NewClientForCurrentRepoWithTimeout(100 * time.Millisecond)
	return client.SessionFinalize(daemon.SessionFinalizeIPCPayload{
		SessionName: sessionName,
		LedgerPath:  ledgerPath,
		CachePath:   cachePath,
		ProjectRoot: projectRoot,
	})
}

// Note: getAuthenticatedUsername is defined in session_helpers.go

// sessionRemindOutput aliases pipeline.RemindOutput for backward compat within package main.
type sessionRemindOutput = pipeline.RemindOutput

// runAgentSessionRemind emits reminder info for the agent.
// Usage: ox agent <id> session remind
func runAgentSessionRemind(inst *agentinstance.Instance) error {
	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("could not find project root: %w", err)
	}

	// check if recording is active
	if !session.IsRecordingForAgent(projectRoot, inst.AgentID) {
		return fmt.Errorf("not currently recording\nRun 'ox agent %s session start' to begin recording", inst.AgentID)
	}

	state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	if err != nil {
		return fmt.Errorf("failed to load recording state: %w", err)
	}

	// update last reminder sequence
	if err := session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) {
		s.LastReminderSeq = s.EntryCount
	}); err != nil {
		// non-fatal - continue with reminder
		fmt.Fprintf(os.Stderr, "warning: could not update reminder state: %v\n", err)
	}

	message := fmt.Sprintf("Recording active for %s", formatDurationHuman(state.Duration()))

	// output format selection (priority: review > text > json default)
	if cfg.Review {
		// security audit mode: human summary + JSON
		fmt.Printf("Recording active: %s (%s)\n", formatDurationHuman(state.Duration()), state.AdapterName)
		fmt.Println()
		fmt.Println("--- Machine Output ---")
		output := sessionRemindOutput{
			Success: true,
			Type:    "session_remind",
			AgentID: inst.AgentID,
			Message: message,
		}
		jsonOut, err := cli.MarshalJSONIndent(output)
		if err != nil {
			return fmt.Errorf("format remind JSON: %w", err)
		}
		trackContextBytes(int64(len(jsonOut)))
		return cli.WriteJSONBytes(os.Stdout, jsonOut)
	}

	if cfg.Text {
		// human-readable text output
		fmt.Printf("Recording active: %s (%s)\n", formatDurationHuman(state.Duration()), state.AdapterName)
		return nil
	}

	// default: JSON output
	output := sessionRemindOutput{
		Success: true,
		Type:    "session_remind",
		AgentID: inst.AgentID,
		Message: message,
	}
	jsonOut, err := cli.MarshalJSONIndent(output)
	if err != nil {
		return fmt.Errorf("format remind JSON: %w", err)
	}
	trackContextBytes(int64(len(jsonOut)))
	return cli.WriteJSONBytes(os.Stdout, jsonOut)
}

// sessionSummarizeOutput aliases pipeline.SummarizeOutput for backward compat within package main.
type sessionSummarizeOutput = pipeline.SummarizeOutput

// runAgentSessionSummarize generates a summary of the session.
// Usage: ox agent <id> session summarize [--file <path>]
func runAgentSessionSummarize(inst *agentinstance.Instance, args []string) error {
	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("could not find project root: %w", err)
	}

	// parse optional --file argument and positional session name
	var filePath string
	var sessionName string
	for i, arg := range args {
		if arg == "--file" && i+1 < len(args) {
			filePath = args[i+1]
		}
		if len(arg) > 7 && arg[:7] == "--file=" {
			filePath = arg[7:]
		}
	}
	// first positional arg (not a flag) is the session name
	for _, arg := range args {
		if !strings.HasPrefix(arg, "--") {
			sessionName = arg
			break
		}
	}

	var entries []session.Entry
	var entryCount int

	if filePath != "" {
		// read from specified file
		entries, err = readEntriesFromFile(filePath)
		if err != nil {
			return fmt.Errorf("failed to read session file: %w", err)
		}
		entryCount = len(entries)
	} else if sessionName != "" {
		// read from named session in the store
		repoID := getRepoIDOrDefault(projectRoot)
		contextPath := session.GetContextPath(repoID)
		if contextPath == "" {
			return fmt.Errorf("no session store found")
		}
		store, err := session.NewStore(contextPath)
		if err != nil {
			return fmt.Errorf("failed to open session store: %w", err)
		}
		stored, err := store.ReadSession(sessionName)
		if err != nil {
			return fmt.Errorf("session not found: %s\nRun 'ox session list' to see available sessions", sessionName)
		}
		filePath = stored.Info.FilePath
		entries = convertStoredEntries(stored.Entries)
		entryCount = len(entries)
	} else {
		// get from current recording or latest session
		state, _ := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
		if state != nil && state.SessionFile != "" {
			// read from active recording
			adapter, err := adapters.GetAdapter(state.AdapterName)
			if err != nil {
				return fmt.Errorf("adapter not found: %w", err)
			}
			// an Amp recording reads from its prompt's line, as the stop does
			var rawEntries []adapters.RawEntry
			reader, incremental := adapter.(adapters.IncrementalReader)
			startsAtPrompt := incremental && state.AmpStartsAtPrompt()
			if startsAtPrompt {
				rawEntries, _, err = reader.ReadFromOffset(state.SessionFile, state.StartOffset)
			} else {
				rawEntries, err = adapter.Read(state.SessionFile)
			}
			if err != nil {
				return fmt.Errorf("failed to read session: %w", err)
			}
			// filter out entries from before session recording started
			if !state.StartedAt.IsZero() && !startsAtPrompt {
				rawEntries = pipeline.FilterEntriesAfterStart(rawEntries, state.StartedAt)
			}
			entries = convertRawEntries(rawEntries)
			entryCount = len(entries)
		} else {
			// try to get latest session from store
			repoID := getRepoIDOrDefault(projectRoot)
			contextPath := session.GetContextPath(repoID)
			if contextPath == "" {
				return fmt.Errorf("no active recording and no session file specified")
			}
			store, err := session.NewStore(contextPath)
			if err != nil {
				return fmt.Errorf("failed to open session store: %w", err)
			}
			latest, err := store.GetLatestRaw()
			if err != nil {
				return fmt.Errorf("no sessions found: %w", err)
			}
			filePath = latest.FilePath
			stored, err := store.ReadRawSession(latest.Filename)
			if err != nil {
				return fmt.Errorf("failed to read session: %w", err)
			}
			entries = convertStoredEntries(stored.Entries)
			entryCount = len(entries)
		}
	}

	if len(entries) == 0 {
		return fmt.Errorf("no entries found in session")
	}

	// generate local summary (no server API call)
	localSummary := session.LocalSummary(entries)
	summaryResp := &session.SummarizeResponse{
		Summary: localSummary,
		Outcome: "local",
	}

	// build prompt for calling agent to generate full summary
	summaryPrompt := session.BuildSummaryPrompt(entries, filePath, "")

	// output format selection (priority: review > text > json default)
	if cfg.Review {
		// security audit mode: human summary + JSON
		cli.PrintSuccess("Session Summary")
		fmt.Printf("  Entries: %d\n", entryCount)
		fmt.Printf("  Summary: %s\n", summaryResp.Summary)
		fmt.Println()
		fmt.Println("--- Machine Output ---")
		output := sessionSummarizeOutput{
			Success:       true,
			Type:          "session_summary",
			AgentID:       inst.AgentID,
			Summary:       summaryResp.Summary,
			KeyActions:    summaryResp.KeyActions,
			Outcome:       summaryResp.Outcome,
			TopicsFound:   summaryResp.TopicsFound,
			EntryCount:    entryCount,
			FilePath:      filePath,
			SummaryPrompt: summaryPrompt,
		}
		jsonOut, err := cli.MarshalJSONIndent(output)
		if err != nil {
			return fmt.Errorf("format summarize JSON: %w", err)
		}
		trackContextBytes(int64(len(jsonOut)))
		return cli.WriteJSONBytes(os.Stdout, jsonOut)
	}

	if cfg.Text {
		// human-readable text output
		cli.PrintSuccess("Session Summary")
		fmt.Printf("  Entries: %d\n", entryCount)
		fmt.Printf("  Summary: %s\n", summaryResp.Summary)
		return nil
	}

	// default: JSON output
	output := sessionSummarizeOutput{
		Success:       true,
		Type:          "session_summary",
		AgentID:       inst.AgentID,
		Summary:       summaryResp.Summary,
		KeyActions:    summaryResp.KeyActions,
		Outcome:       summaryResp.Outcome,
		TopicsFound:   summaryResp.TopicsFound,
		EntryCount:    entryCount,
		FilePath:      filePath,
		SummaryPrompt: summaryPrompt,
	}
	jsonOut, err := cli.MarshalJSONIndent(output)
	if err != nil {
		return fmt.Errorf("format summarize JSON: %w", err)
	}
	trackContextBytes(int64(len(jsonOut)))
	return cli.WriteJSONBytes(os.Stdout, jsonOut)
}

// mapRoleToEntryType delegates to session.MapRoleToEntryType.
func mapRoleToEntryType(role string) session.EntryType {
	return session.MapRoleToEntryType(role)
}

// convertRawEntries delegates to session.ConvertRawEntries.
func convertRawEntries(rawEntries []adapters.RawEntry) []session.Entry {
	return session.ConvertRawEntries(rawEntries)
}

// convertStoredEntries converts stored session entries to session.Entry.
func convertStoredEntries(stored []map[string]any) []session.Entry {
	entries := make([]session.Entry, 0, len(stored))
	for _, entry := range stored {
		e := session.Entry{}
		if t, ok := entry["type"].(string); ok {
			e.Type = session.EntryType(t)
		}
		if c, ok := entry["content"].(string); ok {
			e.Content = c
		}
		if tn, ok := entry["tool_name"].(string); ok {
			e.ToolName = tn
		}
		if ti, ok := entry["tool_input"].(string); ok {
			e.ToolInput = ti
		}
		// extract timestamp
		if ts, ok := entry["timestamp"].(string); ok && ts != "" {
			if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
				e.Timestamp = parsed
			}
		}
		entries = append(entries, e)
	}
	return entries
}

// sessionRecordInput represents a single entry in the batch record input.
type sessionRecordInput struct {
	Type       string `json:"type"`                  // user, assistant, system, tool
	Content    string `json:"content"`               // message content
	Timestamp  string `json:"ts,omitempty"`          // optional timestamp (RFC3339)
	ToolName   string `json:"tool_name,omitempty"`   // for tool entries
	ToolInput  string `json:"tool_input,omitempty"`  // for tool entries
	ToolOutput string `json:"tool_output,omitempty"` // for tool entries
}

// sessionRecordOutput is the JSON output format for session record.
type sessionRecordOutput struct {
	Success    bool   `json:"success"`
	Type       string `json:"type"`
	AgentID    string `json:"agent_id"`
	Recorded   int    `json:"recorded"`
	TotalCount int    `json:"total_count"`
	SessionID  string `json:"session_id,omitempty"`
}

// runAgentSessionRecord records session entries from batch JSON input.
// Usage: ox agent <id> session record [--entries '<json>'] or via stdin
//
// Batch JSON format (array of entries):
//
//	[
//	  {"type": "user", "content": "Hello"},
//	  {"type": "assistant", "content": "Hi there!"},
//	  {"type": "tool", "tool_name": "bash", "tool_input": "ls", "tool_output": "..."}
//	]
//
// This allows agents to record many events in a single call instead of N calls.
func runAgentSessionRecord(inst *agentinstance.Instance, args []string) error {
	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("could not find project root: %w", err)
	}

	// check if recording is active
	if !session.IsRecordingForAgent(projectRoot, inst.AgentID) {
		return fmt.Errorf("not currently recording\nRun 'ox agent %s session start' to begin recording", inst.AgentID)
	}

	state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	if err != nil {
		return fmt.Errorf("failed to load recording state: %w", err)
	}

	// parse entries from --entries flag or stdin
	entries, err := parseRecordEntries(args)
	if err != nil {
		return fmt.Errorf("failed to parse entries: %w", err)
	}

	if len(entries) == 0 {
		return fmt.Errorf("no entries provided\nProvide entries via --entries '<json>' or stdin")
	}

	// record entries to session file
	recorded, err := recordEntriesToSession(projectRoot, state, entries)
	if err != nil {
		return fmt.Errorf("failed to record entries: %w", err)
	}

	// update entry count in recording state
	if err := session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) {
		s.EntryCount += recorded
	}); err != nil {
		// non-fatal - entries were recorded
		fmt.Fprintf(os.Stderr, "warning: could not update entry count: %v\n", err)
	}

	// reload state for updated count
	state, _ = session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	totalCount := 0
	if state != nil {
		totalCount = state.EntryCount
	}

	// output format selection (priority: review > text > json default)
	if cfg.Review {
		// security audit mode: human summary + JSON
		cli.PrintSuccess(fmt.Sprintf("Recorded %d entries", recorded))
		fmt.Printf("  Total entries: %d\n", totalCount)
		fmt.Println()
		fmt.Println("--- Machine Output ---")
		output := sessionRecordOutput{
			Success:    true,
			Type:       "session_record",
			AgentID:    inst.AgentID,
			Recorded:   recorded,
			TotalCount: totalCount,
			SessionID:  session.GetSessionName(state.SessionPath),
		}
		jsonOut, err := cli.MarshalJSONIndent(output)
		if err != nil {
			return fmt.Errorf("format record JSON: %w", err)
		}
		trackContextBytes(int64(len(jsonOut)))
		return cli.WriteJSONBytes(os.Stdout, jsonOut)
	}

	if cfg.Text {
		// human-readable text output
		cli.PrintSuccess(fmt.Sprintf("Recorded %d entries", recorded))
		fmt.Printf("  Total entries: %d\n", totalCount)
		return nil
	}

	// default: JSON output
	output := sessionRecordOutput{
		Success:    true,
		Type:       "session_record",
		AgentID:    inst.AgentID,
		Recorded:   recorded,
		TotalCount: totalCount,
		SessionID:  session.GetSessionName(state.SessionPath),
	}
	jsonOut, err := cli.MarshalJSONIndent(output)
	if err != nil {
		return fmt.Errorf("format record JSON: %w", err)
	}
	trackContextBytes(int64(len(jsonOut)))
	return cli.WriteJSONBytes(os.Stdout, jsonOut)
}

// sessionPlanOutput is the JSON output for the plan command.
type sessionPlanOutput struct {
	Success      bool     `json:"success"`
	Type         string   `json:"type"` // always "session_plan"
	AgentID      string   `json:"agent_id"`
	PlanPath     string   `json:"plan_path"`
	SessionID    string   `json:"session_id,omitempty"`
	DiagramCount int      `json:"diagram_count"`
	Diagrams     []string `json:"diagrams,omitempty"` // extracted mermaid diagrams
	Message      string   `json:"message,omitempty"`
}

// runAgentSessionPlan saves a plan document for the current session.
// Reads plan content from stdin (pipe-friendly for agents).
// Usage: echo '## Plan...' | ox agent <id> session plan
func runAgentSessionPlan(inst *agentinstance.Instance) error {
	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("could not find project root: %w", err)
	}

	// read plan content from stdin
	planContent, err := readPlanFromStdin()
	if err != nil {
		return fmt.Errorf("failed to read plan from stdin: %w", err)
	}

	if strings.TrimSpace(planContent) == "" {
		return fmt.Errorf("no plan content provided\nUsage: echo '## Plan...' | ox agent %s session plan", inst.AgentID)
	}

	// extract mermaid diagrams
	diagrams := session.ExtractMermaidBlocks(planContent)

	// determine where to save the plan
	var planPath string
	var sessionID string

	// check if there's an active recording - save to that session folder
	if session.IsRecordingForAgent(projectRoot, inst.AgentID) {
		state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
		if err == nil && state.SessionPath != "" {
			planPath = filepath.Join(state.SessionPath, ledgerFilePlan)
			sessionID = session.GetSessionName(state.SessionPath)
		}
	}

	// if no active recording, create a new session folder
	if planPath == "" {
		store, _, err := newSessionStore()
		if err != nil {
			return fmt.Errorf("failed to access session store: %w", err)
		}

		planProjectRoot, _ := findProjectRoot()
		planEndpoint := endpoint.GetForProject(planProjectRoot)
		username := identity.AttributionUsername(planEndpoint, config.GetDisplayName())

		sessionName := session.GenerateSessionName(inst.AgentID, username)
		sessionID = sessionName

		// create session directory
		sessionPath := filepath.Join(store.BasePath(), sessionName)
		if err := os.MkdirAll(sessionPath, 0755); err != nil {
			return fmt.Errorf("create session dir: %w", err)
		}

		planPath = filepath.Join(sessionPath, ledgerFilePlan)
	}

	// write plan to file
	if err := os.WriteFile(planPath, []byte(planContent), 0644); err != nil {
		return fmt.Errorf("write plan file: %w", err)
	}

	// output format selection
	if cfg.Review {
		cli.PrintSuccess("Plan saved")
		fmt.Printf("  Path: %s\n", planPath)
		fmt.Printf("  Diagrams: %d\n", len(diagrams))
		fmt.Println()
		fmt.Println("--- Machine Output ---")
		output := sessionPlanOutput{
			Success:      true,
			Type:         "session_plan",
			AgentID:      inst.AgentID,
			PlanPath:     planPath,
			SessionID:    sessionID,
			DiagramCount: len(diagrams),
			Diagrams:     diagrams,
		}
		jsonOut, _ := cli.MarshalJSONIndent(output)
		trackContextBytes(int64(len(jsonOut)))
		return cli.WriteJSONBytes(os.Stdout, jsonOut)
	}

	if cfg.Text {
		cli.PrintSuccess("Plan saved")
		fmt.Printf("  Path: %s\n", planPath)
		fmt.Printf("  Diagrams: %d\n", len(diagrams))
		return nil
	}

	// default: JSON output
	output := sessionPlanOutput{
		Success:      true,
		Type:         "session_plan",
		AgentID:      inst.AgentID,
		PlanPath:     planPath,
		SessionID:    sessionID,
		DiagramCount: len(diagrams),
		Diagrams:     diagrams,
	}
	jsonOut, _ := cli.MarshalJSONIndent(output)
	trackContextBytes(int64(len(jsonOut)))
	return cli.WriteJSONBytes(os.Stdout, jsonOut)
}

// readPlanFromStdin reads all content from stdin.
func readPlanFromStdin() (string, error) {
	// check if stdin has data (non-interactive mode)
	stat, _ := os.Stdin.Stat()
	if (stat.Mode() & os.ModeCharDevice) != 0 {
		// stdin is a terminal, no piped input
		return "", fmt.Errorf("no input piped to stdin")
	}

	var buf strings.Builder
	scanner := bufio.NewScanner(os.Stdin)
	// increase buffer size for large plans
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	for scanner.Scan() {
		buf.WriteString(scanner.Text())
		buf.WriteString("\n")
	}

	if err := scanner.Err(); err != nil {
		return "", err
	}

	return buf.String(), nil
}

// parseRecordEntries parses entries from --entries flag or stdin.
func parseRecordEntries(args []string) ([]sessionRecordInput, error) {
	var jsonData string

	// check for --entries flag
	for i, arg := range args {
		if arg == "--entries" && i+1 < len(args) {
			jsonData = args[i+1]
			break
		}
		if len(arg) > 10 && arg[:10] == "--entries=" {
			jsonData = arg[10:]
			break
		}
	}

	// if no --entries flag, read from stdin
	if jsonData == "" {
		// check if stdin has data (non-blocking check)
		stat, err := os.Stdin.Stat()
		if err != nil {
			return nil, fmt.Errorf("check stdin: %w", err)
		}

		// only read from stdin if it's a pipe or has data
		if (stat.Mode() & os.ModeCharDevice) == 0 {
			data, err := os.ReadFile("/dev/stdin")
			if err != nil {
				return nil, fmt.Errorf("read stdin: %w", err)
			}
			jsonData = string(data)
		}
	}

	if jsonData == "" {
		return nil, nil
	}

	// trim whitespace
	jsonData = strings.TrimSpace(jsonData)

	// parse JSON - support both array and single object
	var entries []sessionRecordInput

	if strings.HasPrefix(jsonData, "[") {
		// array of entries
		if err := json.Unmarshal([]byte(jsonData), &entries); err != nil {
			return nil, fmt.Errorf("parse JSON array: %w", err)
		}
	} else if strings.HasPrefix(jsonData, "{") {
		// single entry
		var entry sessionRecordInput
		if err := json.Unmarshal([]byte(jsonData), &entry); err != nil {
			return nil, fmt.Errorf("parse JSON object: %w", err)
		}
		entries = []sessionRecordInput{entry}
	} else {
		return nil, fmt.Errorf("invalid JSON: expected array or object")
	}

	return entries, nil
}

// recordEntriesToSession appends entries to the raw session file.
//
// All writes go through session.RawWriter — the single chokepoint that
// gates every byte landing in raw.jsonl through the three-layer redaction
// stack (command-allowlist, built-in regex Redactor, gitleaks extras).
// Writing content/tool_input/tool_output verbatim here would let secrets
// reach the team-visible LFS ledger unredacted. state.SessionPath is the
// LOCAL recording cache (not the ledger), so routing through RawWriter is
// consistent with cache-only design.
//
// WriteRaw (not WriteEntry) is used because SessionEntry carries no seq
// field; the seq numbering (state.EntryCount + i) must survive into the
// JSON, so we hand RawWriter the same map the legacy encoder wrote.
func recordEntriesToSession(projectRoot string, state *session.RecordingState, entries []sessionRecordInput) (int, error) {
	if state == nil || state.SessionPath == "" {
		return 0, fmt.Errorf("invalid recording state")
	}
	if state.AdapterName == "cursor" {
		return 0, fmt.Errorf("unsupported-scope: session record cannot add entries to a native Cursor recording")
	}

	rawPath := filepath.Join(state.SessionPath, ledgerFileRaw)
	w, err := session.NewRawWriter(rawPath, projectRoot)
	if err != nil {
		return 0, fmt.Errorf("open raw session: %w", err)
	}

	recorded := 0
	for i, entry := range entries {
		// parse timestamp or use current time
		ts := time.Now()
		if entry.Timestamp != "" {
			if parsed, err := time.Parse(time.RFC3339, entry.Timestamp); err == nil {
				ts = parsed
			}
		}

		// build entry data
		data := map[string]any{
			"type":      entry.Type,
			"content":   entry.Content,
			"timestamp": ts,
			"seq":       state.EntryCount + i,
		}

		if entry.ToolName != "" {
			data["tool_name"] = entry.ToolName
		}
		if entry.ToolInput != "" {
			data["tool_input"] = entry.ToolInput
		}
		if entry.ToolOutput != "" {
			data["tool_output"] = entry.ToolOutput
		}

		if err := w.WriteRaw(data); err != nil {
			_ = w.Close()
			return recorded, fmt.Errorf("write entry %d: %w", i, err)
		}
		recorded = w.Lines() // the lines written, as every persisted count is
	}

	// CloseAndSync flushes and fsyncs in one shot (RawWriter owns durability).
	if err := w.CloseAndSync(); err != nil {
		return recorded, fmt.Errorf("sync session: %w", err)
	}

	return recorded, nil
}

// readEntriesFromFile reads session entries from a JSONL file.
func readEntriesFromFile(filePath string) ([]session.Entry, error) {
	// walk up from filePath to find the sessions directory
	dir := filepath.Dir(filePath)
	sessionName := ""
	for dir != "/" && dir != "." {
		parent := filepath.Dir(dir)
		if filepath.Base(parent) == "sessions" {
			// dir is the session folder, parent's parent is the context dir
			sessionName = filepath.Base(dir)
			dir = filepath.Dir(parent) // context dir (parent of sessions/)
			break
		}
		dir = parent
	}

	store, err := session.NewStore(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to create store: %w", err)
	}

	stored, err := store.ReadSession(sessionName)
	if err != nil {
		return nil, fmt.Errorf("failed to read session: %w", err)
	}

	return convertStoredEntries(stored.Entries), nil
}

// sessionTermsNotice is the one-time transparency notice about session recording.
const sessionTermsNotice = "When you record a session, the full conversation between you and " +
	"your AI coworker is saved to your team's ledger and processed by " +
	"SageOx. This helps your team learn from each other's work.\n\n" +
	"Avoid sharing credentials, API keys, or secrets during recorded " +
	"sessions \u2014 the full conversation content is stored."

// getSessionTermsNotice returns the notice text if it hasn't been shown yet,
// and marks it as shown. Returns empty string if already seen.
// Best-effort: config load/save errors return empty (don't block session start).
func getSessionTermsNotice() string {
	userCfg, err := config.LoadUserConfig()
	if err != nil {
		return ""
	}
	if userCfg.HasSeenSessionTerms() {
		return ""
	}

	userCfg.SetSessionTermsShown(true)
	_ = config.SaveUserConfig(userCfg)

	return sessionTermsNotice
}

// needsGenericDropFile returns true when a generic adapter session needs a drop
// file created (no session file provided and adapter is generic).
func needsGenericDropFile(sessionFile, adapterName string) bool {
	return sessionFile == "" && pipeline.IsGenericAdapter(adapterName)
}

// resolveSessionAdapter picks the deep adapter for a starting session.
//
// A known agent type is looked up by name; detection is only a guess and is
// used solely when the type is unknown. An adapter's Detect() reports that its
// agent is INSTALLED on this machine, not that it produced this session, so on
// a machine with several agents installed multiple adapters answer true and
// DetectAdapter has to break the tie arbitrarily. Detecting for an agent we
// have already identified could therefore bind a Claude Code session to, say,
// the aider adapter — FindSessionFile then fails, the failure is only logged at
// Info, and because adapterName is already set the generic fallback below does
// not fire. The recording ends up registered under the wrong adapter with no
// session file, which is the header-only raw.jsonl shape of issue #519.
func resolveSessionAdapter(agentType string) (adapters.Adapter, error) {
	if agentType != "" {
		return adapters.GetAdapter(agentType)
	}
	return adapters.DetectAdapter()
}

// isGenericDropFileEmpty returns true when a generic adapter's drop file is
// missing or empty (0 bytes). Non-generic adapters always return false.
func isGenericDropFileEmpty(state *session.RecordingState) bool {
	if !pipeline.IsGenericAdapter(state.AdapterName) || state.SessionFile == "" {
		return false
	}
	info, err := os.Stat(state.SessionFile)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return info.Size() == 0
}

// reloadRecordingForFinalDrain must run under the expected session's raw lock.
// Hooks, like watchers, may commit a batch while stop waits for that lock.
//
// The recording is read from its own folder, not found by agent: an agent can
// hold a newer active recording beside a quarantined one it is finalizing, and
// an agent lookup would answer with the wrong one.
func reloadRecordingForFinalDrain(projectRoot string, expected *session.RecordingState) (*session.RecordingState, error) {
	var latest *session.RecordingState
	var err error
	if expected.SessionPath != "" {
		latest, err = session.ReadRecordingStateFile(expected.SessionPath)
	} else {
		latest, err = session.LoadRecordingStateForAgent(projectRoot, expected.AgentID)
	}
	if err != nil {
		return nil, err
	}
	if latest == nil {
		return nil, session.ErrNotRecording
	}
	if latest.SessionPath != expected.SessionPath || latest.SessionID != expected.SessionID {
		return nil, fmt.Errorf("recording changed while waiting to finalize")
	}
	// Stop may just have discovered a file that did not exist at recording
	// start; nothing is persisted for it yet, so carry it over. A PERSISTED file
	// is different: SourceOffset is a byte cursor into it, and a hook that
	// rediscovered the source while we waited committed the two together.
	// Overwriting only the file would aim that cursor at the wrong transcript
	// and the drain would skip or tear entries -- the persisted pair wins.
	if latest.SessionFile == "" {
		latest.SessionFile = expected.SessionFile
	}
	return latest, nil
}

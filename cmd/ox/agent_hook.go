package main

import (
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
	"strings"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/logger"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/prime"
	"github.com/sageox/ox/internal/proc"
	"github.com/sageox/ox/internal/selfexec"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/contexttrace"
	"github.com/sageox/ox/internal/session/contextuse"
)

// ReadHookInput reads hook input from stdin.
// Delegates to agentx.ReadHookInputFromStdin for the actual implementation.
// Kept as a package-level function for backward compatibility.
var ReadHookInput = agentx.ReadHookInputFromStdin

// Phase aliases for local use — canonical definitions live in pkg/agentx.
const (
	phaseStart      = string(agentx.PhaseStart)
	phaseEnd        = string(agentx.PhaseEnd)
	phaseBeforeTool = string(agentx.PhaseBeforeTool)
	phaseAfterTool  = string(agentx.PhaseAfterTool)
	phasePrompt     = string(agentx.PhasePrompt)
	phaseStop       = string(agentx.PhaseStop)
	phaseCompact    = string(agentx.PhaseCompact)
)

// activePhaseBehavior tracks which phases currently have behavior.
// Phases not in this set return immediately (fast-path noop).
//
// Whisper delivery findings (tested empirically via TestWhisperDelivery_ChannelExperiment):
//
//	Hook event          │ stdout injected into model context?
//	────────────────────┼────────────────────────────────────
//	UserPromptSubmit    │ YES — only reliable channel for Claude Code
//	PreToolUse          │ NO  — stdout discarded, same as PostToolUse
//	PostToolUse         │ NO  — stdout is COMPLETELY DISCARDED by Claude Code
//	Stop                │ NO  — fires after session ends, model never sees it
//	SessionStart        │ YES — but only fires once at session start
//	PreCompact          │ YES — but only fires on /clear or /compact
//
// phasePrompt (UserPromptSubmit) is the PRIMARY whisper delivery channel.
// phaseAfterTool (PostToolUse) is kept as a FALLBACK for non-Claude agents
// whose PostToolUse stdout may be injected. The cursor-based dedup in
// WhisperStore prevents double delivery across channels.
var activePhaseBehavior = map[string]bool{
	phaseStart:     true,
	phaseCompact:   true,
	phaseAfterTool: true,
	phaseStop:      true,
	phasePrompt:    true,
	phaseEnd:       true,
}

// HookContext carries everything a phase handler needs.
type HookContext struct {
	Phase       string            // resolved lifecycle phase
	AgentType   string            // from AGENT_ENV: "claude-code", "gemini", etc.
	Input       *agentx.HookInput // parsed stdin JSON
	Marker      *SessionMarker    // nil if not yet primed
	ProjectRoot string            // git root with .sageox/
	Out         io.Writer         // hook stdout sink; nil defaults to os.Stdout

	// ClearNotice carries finalized-prior-session info from stopSessionForClear
	// to the prime subprocess so prime can emit a user-facing notice. See ADR-019.
	ClearNotice *ClearNoticeInfo
}

func (c *HookContext) out() io.Writer {
	if c != nil && c.Out != nil {
		return c.Out
	}
	return os.Stdout
}

// runAgentHook is the entry point for `ox agent hook <event>`.
// It maps the agent's native event to a lifecycle phase and dispatches to the handler.
func runAgentHook(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: ox agent hook <event>")
	}
	eventName := args[0]

	// hook stdout is injected into the coworker's context and the hook
	// templates run us with 2>&1 — keep WARN-level diagnostics off stderr.
	logger.InitPayloadMode(false, paths.AgentPayloadLogFile())

	// Antigravity hooks run with cwd set to the hooks.json directory (e.g.
	// ~/.gemini/config for user-level hooks), pass camelCase stdin JSON, and
	// require a JSON object on stdout even when a repo is uninitialized.
	agentType := os.Getenv("AGENT_ENV")
	if canonicalAgentType(agentType) == string(prime.AgentTypeAntigravity) {
		input := ReadHookInput()
		return runAntigravityAgentHook(eventName, input, os.Stdout)
	}

	// 1. fast check: is ox initialized?
	projectRoot, err := findProjectRoot()
	if err != nil {
		slog.Debug("hook: project not initialized", "event", eventName)
		return nil // silent noop
	}
	if !config.IsInitialized(projectRoot) {
		slog.Debug("hook: sageox not initialized", "event", eventName)
		return nil
	}

	// 2. read AGENT_ENV
	if agentType == "" {
		agentType = "claude-code" // default for backward compatibility
	}

	// 3. read stdin
	input := ReadHookInput()
	if input != nil {
		noteWrapSession(input.SessionID) // no-op outside `ox statusline --wrap`
	}
	if agentType == "cursor" {
		return runCursorAgentHook(eventName, input, projectRoot)
	}

	// 4. map event to phase
	phase := resolvePhase(agentType, eventName)
	if phase == "" {
		slog.Debug("hook: unknown event", "agent", agentType, "event", eventName)
		return nil // silent noop
	}

	// 4b. the pre-tool phase does one thing, and only for an ox call that
	// moves team data: note its start, so the flow lane can show it running
	// and say how long it took (flow_lanes.go). Every other tool call returns
	// after classification, with no marker read, heartbeat or output.
	if phase == phaseBeforeTool {
		recordFlowStart(projectRoot, input, time.Now())
		return nil
	}

	// 5. fast-path: phase has no behavior?
	if !activePhaseBehavior[phase] {
		slog.Debug("hook: noop phase", "phase", phase)
		return nil
	}

	// 6. read session marker
	var marker *SessionMarker
	if input != nil && input.SessionID != "" {
		marker, _ = ReadSessionMarker(input.SessionID)
	}

	// 7. dispatch to handler
	ctx := &HookContext{
		Phase:       phase,
		AgentType:   agentType,
		Input:       input,
		Marker:      marker,
		ProjectRoot: projectRoot,
	}

	return dispatchPhase(ctx)
}

// localEventPhases supplements the agentx registry with phase mappings for
// agents whose agentx definition does not implement LifecycleEventMapper yet,
// or maps only some of the events ox delivers. Without an entry here such an
// agent resolves through the "try all maps" fallback in resolvePhase, which
// works only while every agent spells its events the same way.
var localEventPhases = map[string]map[agentx.HookEvent]agentx.Phase{
	// Amp has no session-end event of its own. The ox-bridge plugin sends
	// SessionEnd once a thread in an orb goes idle (sageox/ox#1314); agentx
	// maps only Amp's tool events.
	"amp": {
		"SessionEnd": agentx.PhaseEnd,
	},
	"gemini": {
		"SessionStart": agentx.PhaseStart,
		"BeforeAgent":  agentx.PhasePrompt,
		"AfterTool":    agentx.PhaseAfterTool,
		"SessionEnd":   agentx.PhaseEnd,
	},
	// the six events cmd/ox-adapter-codex installs (codexHookEvents)
	"codex": {
		"SessionStart":     agentx.PhaseStart,
		"PreToolUse":       agentx.PhaseBeforeTool,
		"PostToolUse":      agentx.PhaseAfterTool,
		"UserPromptSubmit": agentx.PhasePrompt,
		"Stop":             agentx.PhaseStop,
		"SessionEnd":       agentx.PhaseEnd,
	},
	"antigravity": {
		"SessionStart":  agentx.PhaseStart,
		"PreInvocation": agentx.PhasePrompt,
		"PostToolUse":   agentx.PhaseAfterTool,
		"Stop":          agentx.PhaseStop,
	},
}

// resolvePhase maps an agent's native event name to a canonical lifecycle phase.
// Uses agentx registry to discover event mappings from each agent's definition,
// with local supplements for events agentx does not map.
// Returns empty string for unknown events.
func resolvePhase(agentType, eventName string) string {
	event := agentx.HookEvent(eventName)
	eventPhases := agentx.BuildEventPhaseMap()

	agentMap, known := eventPhases[agentType]
	if phase, ok := agentMap[event]; ok {
		return string(phase)
	}
	if phase, ok := localEventPhases[agentType][event]; ok {
		return string(phase)
	}
	if known {
		return ""
	}
	// unknown agent type — try all maps as fallback
	for _, m := range eventPhases {
		if phase, ok := m[event]; ok {
			return string(phase)
		}
	}
	return ""
}

// hookAgentID returns the agent ID for heartbeat purposes.
// Priority: session marker (set by prime) > SAGEOX_AGENT_ID env fallback.
// Returns "" if neither source has an ID — heartbeat is skipped in that case.
func hookAgentID(ctx *HookContext) string {
	if ctx.Marker != nil && ctx.Marker.AgentID != "" {
		return ctx.Marker.AgentID
	}
	return os.Getenv("SAGEOX_AGENT_ID")
}

// dispatchPhase routes to the appropriate handler based on the resolved phase.
// Only phases listed in activePhaseBehavior reach here (others are fast-path nooped).
func dispatchPhase(ctx *HookContext) error {
	// emit heartbeat on every hook so the daemon tracks this agent as active —
	// required for murmur nudge delivery during long sessions with no explicit ox commands.
	if agentID := hookAgentID(ctx); agentID != "" {
		Heartbeat(ctx.ProjectRoot, nil, agentID)
	}

	switch ctx.Phase {
	case phaseStart:
		return handleStart(ctx)
	case phaseCompact:
		return handleCompact(ctx)
	case phasePrompt:
		return handlePrompt(ctx)
	case phaseAfterTool:
		return handleAfterTool(ctx)
	case phaseStop:
		return handleStop(ctx)
	case phaseEnd:
		return handleEnd(ctx)
	default:
		return nil
	}
}

// emitStartupBanner writes a systemMessage JSON line to w for agents
// that support the systemMessage protocol (Claude Code, Gemini CLI): the
// banner when the session started, or what a failed prime left it without.
// Production callers pass os.Stdout; tests pass a buffer.
func emitStartupBanner(w io.Writer, ctx *HookContext, started bool) {
	switch ctx.AgentType {
	case "claude-code", "gemini":
		// these agents inject hook stdout into model context
	default:
		return
	}
	recording := config.ResolveSessionRecording(ctx.ProjectRoot)
	var msg string
	if started {
		canonicalType := agentx.ResolveAgentENV(ctx.AgentType)
		if canonicalType == agentx.AgentTypeUnknown {
			canonicalType = agentx.AgentType(ctx.AgentType)
		}
		msg = fmt.Sprintf("%s is being enhanced by team context from SageOx.", agentDisplayName(canonicalType))
		if recording.IsAuto() {
			msg += "\nThis session is being recorded and shared with your team."
		}
	} else {
		msg = "Run `ox agent prime` again: it failed, so this session has no team context from SageOx"
		// Not "is not recorded": runAgentPrime starts the recording before it
		// stores the agent instance, so a prime that fails there leaves one running.
		if recording.IsAuto() {
			msg += " and may or may not be recorded"
		}
		msg += "."
	}
	data, err := json.Marshal(map[string]string{"systemMessage": msg})
	if err != nil {
		slog.Debug("hook: failed to marshal startup banner", "error", err)
		return
	}
	fmt.Fprintln(w, string(data))
}

// handleStart handles the session start phase.
// Ensures primed and optionally starts session recording.
//
// Auto-recording uses belt-and-suspenders: prime already auto-starts recording
// (covering agents without hooks), and we call it again here as a safety net.
// startSessionRecording is idempotent (checks session.IsRecording first).
func handleStart(ctx *HookContext) (err error) {
	startTraceReceiverForHook(ctx)
	// The banner says whether the session started, so it is written once that
	// is known. It still goes ahead of prime's output, which is held until then.
	var primeOut bytes.Buffer
	defer func() {
		out := ctx.out()
		emitStartupBanner(out, ctx, err == nil)
		_, _ = out.Write(primeOut.Bytes())
	}()

	source := ""
	if ctx.Input != nil {
		source = ctx.Input.Source
	}
	// prime.IsForceReprimeSource is the single source of truth for this
	// gate — agent_prime.go's compact-re-prime decision (ShouldCompactReprime)
	// re-derives the identical boolean from the same source value so the
	// two call sites can never disagree about what counts as "context was
	// just wiped." See bd ox-32f6.
	forceReprime := prime.IsForceReprimeSource(source)

	if ctx.Marker != nil && !forceReprime {
		// already primed — ensure recording is started (idempotent)
		startSessionRecordingIfConfigured(ctx)
		return nil
	}

	if ctx.Input != nil && ctx.Input.SessionID != "" {
		release, handled := claimSessionStart(ctx.Input.SessionID, ctx.Marker)
		defer release()
		if handled {
			// a duplicate SessionStart hook primed while this one waited
			ctx.Marker, _ = ReadSessionMarker(ctx.Input.SessionID)
			startSessionRecordingIfConfigured(ctx)
			return nil
		}
	}

	agentID := ""
	if ctx.Marker != nil {
		agentID = ctx.Marker.AgentID
	}

	if forceReprime && agentID != "" {
		// /clear starts a new session linked to the old one: stop it so it is
		// finalized and its live stream closed, and prime starts the next. A
		// /compact continues the same session, recording and live stream alike.
		if source == clearSource {
			stopSessionForClear(ctx, agentID)
		}
		// the model's context window was wiped but the on-disk task cursor
		// survives — reset it so pending tasks re-surface in the fresh context.
		resetTaskCursor(ctx.ProjectRoot, agentID)
	}

	// prime auto-starts recording internally; call again as safety net
	if err := primeForHook(agentID, ctx, &primeOut); err != nil {
		return err
	}

	// reload marker after prime — prime runs as a subprocess and writes the
	// marker to disk, but ctx.Marker is still nil from before prime ran.
	// Without this reload, the safety-net recording call below uses agentID=""
	// which fails with "path cannot be empty: agent ID".
	if ctx.Marker == nil && ctx.Input != nil && ctx.Input.SessionID != "" {
		ctx.Marker, _ = ReadSessionMarker(ctx.Input.SessionID)
	}

	startSessionRecordingIfConfigured(ctx)
	return nil
}

// clearSource is the SessionStart source after /clear, the one context reset
// that ends the recording; /compact ("compact") continues it.
const clearSource = "clear"

// stopSessionForClear stops the current session recording during /clear.
// This finalizes the old session so it gets uploaded, then prime starts a fresh one.
// Drains the transcript's tail, sets StoppedAt, sends fire-and-forget IPC
// finalization to the daemon, and clears recording state so prime can start a
// fresh session. A tail it could not drain keeps the recording for recovery,
// and prime starts the fresh session beside it.
//
// As a side effect, populates ctx.ClearNotice with finalized-session info so the
// downstream prime subprocess can render a user-facing notice describing the
// boundary transition (see ADR-019).
func stopSessionForClear(ctx *HookContext, agentID string) {
	state, err := session.LoadRecordingStateForAgent(ctx.ProjectRoot, agentID)
	if err != nil || state == nil {
		return // not recording, nothing to stop
	}

	// capture finalized-session info for the post-clear notice (ADR-019).
	// done before we mutate state so SessionPath is still accurate.
	ctx.ClearNotice = buildClearNoticeFromState(state)

	// The same order as SessionEnd: owe the tail, read it, then stop. This
	// hook's input names the conversation /clear just started, so the drain
	// takes none of it: it reads the stopped recording's own transcript.
	token := oweFinalDrain(agentID, state)
	drained := drainAtEnd(&HookContext{Phase: ctx.Phase, AgentType: ctx.AgentType, ProjectRoot: ctx.ProjectRoot, Marker: ctx.Marker}, agentID, state)

	// set StoppedAt to signal this session is complete. A held stop saves
	// the manual choice in the same write: StoppedAt is what daemon recovery
	// reclaims, and it must never find a stopped recording that says auto.
	held := stopHoldsSession(ctx.ProjectRoot, state)
	now := time.Now()
	owed, quarantined := true, false
	if updateErr := session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *session.RecordingState) {
		if s.SourceRejected {
			quarantined = true // the drain found it crossed repositories: kept for review
			return
		}
		stopOnce(s, now)
		settleFinalDrain(s, token, drained)
		owed = s.FinalDrainPending
		if held {
			s.PublishingMode = config.SessionPublishingManual
		}
		state = s
	}); updateErr != nil || quarantined {
		// changed or gone under the drain, or quarantined: left as it stands
		ctx.ClearNotice = nil
		slog.Info("hook: clear left the recording untouched", "agent_id", agentID, "session_id", state.SessionID, "quarantined", quarantined, "error", updateErr)
		return
	}
	// /clear ended this recording on purpose: the next prompt must not report
	// it as stopped by nobody, which manual mode would otherwise do
	session.ClearRecordingLiveFor(ctx.ProjectRoot, agentID, state.SessionID)

	// the daemon finalizes this recording after the state file below is
	// gone; hand it the native session ids and the stop time on a footer
	_ = stampRecordingCarrierAtStop(state, now)

	if owed {
		// The tail is still unread: the marker stays for recovery, which
		// drains it before it finalizes and clears the recording. The next
		// recording starts beside it (session.OwesTailToRecovery). A held
		// stop records its hold now, as SessionEnd's does.
		ctx.ClearNotice = nil // the previous session is not finalized yet
		if held {
			recordErr := recordManualPublishing(state)
			if err := writeSessionHold(state.SessionPath, session.HoldManualPublishing, "hook_clear"); err != nil {
				slog.Warn("hook: clear could not hold the recording it kept for recovery", "agent_id", agentID, "session_id", state.SessionID, "error", errors.Join(err, recordErr))
			}
		}
		slog.Warn("hook: clear drain did not finish; the recording is kept for recovery to drain", "agent_id", agentID, "session_id", state.SessionID, "session", filepath.Base(state.SessionPath))
		return
	}

	// fire-and-forget IPC to daemon to finalize the stopped session, or hold it.
	// A hold that could not be recorded keeps .recording.json: StoppedAt ends
	// capture, and daemon recovery re-holds a recording started in manual mode.
	// Cleared, the folder would look like an orphan the daemon publishes.
	if holdErr := finalizeOrHoldOnHookStop(ctx, state, "clear"); holdErr != nil {
		ctx.ClearNotice = nil // the previous session was not finalized
		slog.Warn("hook: clear kept the recording, its hold could not be recorded", "agent_id", agentID, "error", holdErr)
		return
	}

	// clear recording state so prime starts a fresh session; by identity, as
	// the agent can have another recording beside this one
	if clearErr := session.ClearRecordingStateAt(state.SessionPath, state.SessionID); clearErr != nil {
		slog.Debug("hook: clear could not remove recording state", "agent_id", agentID, "error", clearErr)
	}

	slog.Debug("hook: stopped session for clear", "agent_id", agentID)
}

// drainAtEnd is drainTranscriptAtEnd; a variable so tests can run another stop
// in the middle of this one, as a repeated SessionEnd can.
var drainAtEnd = drainTranscriptAtEnd

// oweFinalDrain marks state's recording as owing its transcript's tail before
// a stop's drain reads it, and returns the token that stop settles the debt
// with (settleFinalDrain). A hook that dies mid-drain leaves the debt for
// recovery. A token that could not be written settles nothing it did not set.
func oweFinalDrain(agentID string, state *session.RecordingState) string {
	token := rand.Text()
	if err := session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *session.RecordingState) {
		s.FinalDrainPending = true
		s.FinalDrainToken = token
	}); err != nil {
		slog.Debug("hook: stop could not mark the final drain pending", "agent_id", agentID, "error", err)
	}
	return token
}

// settleFinalDrain settles a stop's drain debt, in the stop's state write. A
// drain that did not finish keeps it owed. One that finished clears it only
// while the debt is still the one it took on: a stop running beside it may
// have taken it on since, and only that stop's drain can settle it.
func settleFinalDrain(s *session.RecordingState, token string, drained bool) {
	switch {
	case !drained:
		s.FinalDrainPending = true
	case s.FinalDrainToken == token:
		s.FinalDrainPending = false
		s.FinalDrainToken = ""
	}
}

// stopOnce stops s at now, unless a stop running beside this one stopped it
// first: the first stop, and where the transcript ended then, stand.
func stopOnce(s *session.RecordingState, now time.Time) {
	if s.StoppedAt != nil {
		return
	}
	s.RecordTraceBoundary("stop", now)
	s.StoppedAt = &now
	s.StopMark = markStop(s, now)
}

// markStop is where s's transcript ends as a hook stops it, the boundary an
// owed tail is drained up to (RecordingState.StopMark). One that cannot be
// measured is nil: the drain places by time instead, and an entry with no time
// becomes a gap.
func markStop(s *session.RecordingState, at time.Time) *session.LifecycleEvent {
	offset, fingerprint, err := session.MeasureTranscript(s)
	if err != nil {
		slog.Warn("session_stop_position_unknown", "session_id", s.SessionID, "agent_id", s.AgentID, "error", err)
		return nil
	}
	return &session.LifecycleEvent{Action: session.LifecycleActionStop, At: at, Offset: offset, Epoch: s.TranscriptEpoch, Fingerprint: fingerprint}
}

// handleEnd handles the SessionEnd phase — fires when the calling agent
// (Claude Code, Gemini CLI, etc.) is exiting. Auto-finalizes the active
// recording so the user doesn't have to remember to run `ox session stop`.
//
// Without this handler, sessions only finalize via:
//   - manual `ox agent <id> session stop` (most users never run it)
//   - the daemon's 24h stale-recording sweep
//
// Most users just close their agent and walk away — leaving the recording
// stranded in the cache for up to a day. handleEnd closes that gap.
//
// SessionEnd MUST use the `delegated` mode regardless of the user's
// `agent.summarizer` setting: at this point the calling agent process is
// being torn down, so `inline` (which whispers a prompt back to the agent
// for it to run the LLM in its warm cache) has no agent left to whisper to.
// The daemon IPC dispatch below is the only viable path in this window —
// unless the daemon will not outlive the agent (an Amp orb, Claude Code
// Cloud, Devin, or no daemon at all). Then the hook uploads the session
// itself before returning; see session_end_sync.go.
//
// Idempotency: SessionEnd can fire multiple times (window close, debugger
// reattach, IDE reload). The handler is safe to call repeatedly — the
// first call sets StoppedAt and clears recording state; subsequent calls
// see no state and return immediately.
func handleEnd(ctx *HookContext) error {
	agentID := sessionEndAgentID(ctx)
	if agentID == "" {
		slog.Debug("hook: end skipped, no agent ID")
		return nil
	}
	// the agent's own exit ends its recording on purpose: a resumed
	// conversation must not hear that it stopped unannounced
	session.ClearRecordingLive(ctx.ProjectRoot, agentID)

	state, err := session.LoadRecordingStateForAgent(ctx.ProjectRoot, agentID)
	if err != nil || state == nil {
		slog.Debug("hook: end no recording state", "agent_id", agentID)
		return nil
	}

	if state.StoppedAt != nil {
		slog.Debug("hook: end already finalized", "agent_id", agentID, "stopped_at", *state.StoppedAt)
		return nil
	}

	if !daemonOutlivesSession() {
		err := finishRecordingAtEnd(ctx.ProjectRoot, agentID)
		switch {
		case err == nil:
			slog.Info("hook: uploaded session at agent end", "agent_id", agentID)
			return nil
		case errors.Is(err, errSessionHeld):
			// session_publishing: manual — the stop kept it on this machine
			slog.Info("hook: held session kept on this machine at agent end", "agent_id", agentID)
			return nil
		case errors.Is(err, errSessionUploadFailed):
			// the stop kept the session and flagged it for `ox doctor`
			slog.Warn("hook: session upload at agent end failed, kept for ox doctor", "agent_id", agentID, "error", err)
			return nil
		case !stopLeftRecordingUntouched(err, ctx.ProjectRoot, agentID):
			slog.Warn("hook: session stop at agent end did not finish", "agent_id", agentID, "error", err)
			return nil
		}
		slog.Debug("hook: session stop at agent end did not run, handing off to the daemon", "agent_id", agentID, "error", err)
	}

	// The stop above drains on its own; the daemon reads only raw.jsonl. The
	// drain is owed before it runs: a hook that dies or defers mid-drain leaves
	// FinalDrainPending set, and recovery drains the tail. StoppedAt cannot
	// share this write: a capture refuses a recording already stopped, so it
	// is written after the drain, and keeps the flag unless the drain finished.
	token := oweFinalDrain(agentID, state)
	drained := drainAtEnd(ctx, agentID, state)

	// a held stop saves the manual choice with StoppedAt (see stopSessionForClear)
	held := stopHoldsSession(ctx.ProjectRoot, state)
	now := time.Now()
	// The drain waited for the agent's last record, and the agent's recording
	// can change meanwhile: a restarted agent replaces a StopIncomplete one
	// (StartRecording mints a new SessionID, maybe in this same folder), and
	// the drain can quarantine it. Stop, finalize and clear only the recording
	// loaded above, and only while it is still the agent's active one.
	quarantined := false
	owed := true
	updateErr := session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *session.RecordingState) {
		if s.SourceRejected {
			quarantined = true // kept as it stands for ownership review
			return
		}
		stopOnce(s, now)
		settleFinalDrain(s, token, drained)
		owed = s.FinalDrainPending
		if held {
			s.PublishingMode = config.SessionPublishingManual
		}
		state = s
	})
	switch {
	case quarantined, errors.Is(updateErr, session.ErrRecordingChanged), errors.Is(updateErr, os.ErrNotExist):
		slog.Info("hook: end left the recording untouched, it changed during the final drain", "agent_id", agentID, "session_id", state.SessionID, "session", filepath.Base(state.SessionPath), "quarantined", quarantined, "error", updateErr)
		return nil
	case updateErr != nil:
		slog.Debug("hook: end could not set StoppedAt", "agent_id", agentID, "error", updateErr)
	}

	// the daemon finalizes this recording after the state file below is
	// gone; hand it the native session ids and the stop time on a footer
	_ = stampRecordingCarrierAtStop(state, now)

	if owed {
		// The tail is still unread: keep the recording for recovery, which
		// drains it (FinalDrainPending) before it finalizes and clears it.
		// Only publication waits. A held stop records its hold now, durably,
		// so the manual choice outlives this hook whatever recovery reads.
		if held {
			recordErr := recordManualPublishing(state)
			if err := writeSessionHold(state.SessionPath, session.HoldManualPublishing, "hook_end"); err != nil {
				return fmt.Errorf("session end: hold session on this machine: %w", errors.Join(err, recordErr))
			}
		}
		slog.Warn("hook: end drain did not finish; the recording is kept for recovery to drain", "agent_id", agentID, "session_id", state.SessionID, "session", filepath.Base(state.SessionPath))
		return nil
	}

	// dispatch delegated finalization via daemon IPC. Best-effort: if the
	// daemon is unreachable, the daemon's anti-entropy sweep will still
	// pick up the StoppedAt-marked recording within the 24h stale window.
	// A hold that could not be recorded keeps .recording.json for recovery
	// (see stopSessionForClear) and fails the hook so the coworker hears of it.
	if holdErr := finalizeOrHoldOnHookStop(ctx, state, "end"); holdErr != nil {
		return fmt.Errorf("session end: %w", holdErr)
	}

	// by identity: an agent lookup can find a recording that replaced this one
	if clearErr := session.ClearRecordingStateAt(state.SessionPath, state.SessionID); clearErr != nil {
		slog.Debug("hook: end could not remove recording state", "agent_id", agentID, "error", clearErr)
	}

	slog.Info("hook: finalized session on agent end", "agent_id", agentID)
	return nil
}

// awaitFinalRecordAtEnd is the wait drainTranscriptAtEnd makes for the agent's
// last record. A variable so tests can change the recording during it, as a
// restarting agent can.
var awaitFinalRecordAtEnd = awaitFinalTranscriptRecord

// drainTranscriptAtEnd copies what the agent wrote since the last hook into
// raw.jsonl before the recording goes to the daemon. A session killed mid-turn gets
// SessionEnd but neither Stop nor the in-flight call's PostToolUse, so
// without this its last turn — or, killed during the first tool call, the
// whole session — is lost (ox#1825). Same locked capture as handleAfterTool;
// best-effort, since a failed drain must not keep the recording open.
// drainTranscriptAtEnd reads what the agent wrote since the last capture,
// and reports whether it left nothing it could have read (HookCapture.Drained).
func drainTranscriptAtEnd(ctx *HookContext, agentID string, state *session.RecordingState) bool {
	// This is the last read of the transcript (the daemon finalizes from
	// raw.jsonl alone). Wait outside the lock, so hooks are not held up.
	if state.AdapterName == "claude-code" {
		awaitFinalRecordAtEnd(agentID, state.SessionFile)
	}
	stopSessionWatch(state)
	// A missed watch-stop request must leave time for SessionEnd to
	// hand the unread tail to recovery before the host kills the hook.
	timeout := fileutil.LockTimeout
	if state.WatchMode == "tail" {
		timeout = 500 * time.Millisecond
	}
	var capture session.HookCapture
	err := fileutil.WithFileLockTimeout(context.Background(), filepath.Join(state.SessionPath, "raw.jsonl"), timeout, func() error {
		var err error
		capture, err = captureHookEntriesFor(ctx, agentID, state.SessionPath, state.SessionID)
		return err
	})
	if err != nil {
		slog.Debug("hook: end drain failed", "agent_id", agentID, "error", err)
		return false
	}
	return capture.Drained()
}

// handlePrompt handles the user prompt submission phase.
// Emits pending whispers to stdout — this is the PRIMARY whisper delivery channel.
//
// Why UserPromptSubmit and not PostToolUse?
// Claude Code's hook stdout handling differs by event:
//   - UserPromptSubmit: stdout IS injected as a <system-reminder> into the model's
//     context window before the user's prompt is processed. The model sees it.
//   - PostToolUse: stdout is COMPLETELY DISCARDED. We confirmed this empirically —
//     content written to PostToolUse stdout never reaches the model, regardless of
//     XML format used (<new-context>, <system-reminder>, or plain text).
//
// What did NOT work (tested in TestWhisperDelivery_ChannelExperiment):
//  1. PostToolUse + <new-context> XML  → discarded by Claude Code, never seen
//  2. PostToolUse + <system-reminder>  → discarded by Claude Code, never seen
//  3. PostToolUse + plain text         → discarded by Claude Code, never seen
//  4. Stop hook stdout                 → fires after session ends, model never sees it
//
// What DOES work:
//  1. UserPromptSubmit + <system-reminder> → injected into model context (this handler)
//  2. UserPromptSubmit + plain text        → also injected, but <system-reminder>
//     tags are preferred because Claude treats them as trusted system-level context
//  3. `ox agent <id> whisper` via Bash     → active pull, model reads command output
//
// The cursor mechanism in WhisperStore (per-agentID last_seen timestamp) ensures
// whispers are delivered exactly once across all channels. If handlePrompt delivers
// a whisper, the PostToolUse fallback and active pull get 0 entries — no duplication.
func handlePrompt(ctx *HookContext) error {
	agentID := ""
	if ctx.Marker != nil {
		agentID = ctx.Marker.AgentID
	}

	out := ctx.out()

	// Local-recall preamble runs BEFORE whispers so the model sees prior
	// ledger context first. Strictly additive: any failure / timeout /
	// no-match leaves the existing whisper path completely untouched.
	if ctx.Input != nil {
		if prompt := extractPromptText(ctx.Input.RawBytes); prompt != "" {
			emitLocalRecallPreamble(out, ctx.ProjectRoot, agentID, prompt)

			// Cloud-query gate (opt-in only; default off). Wired here so the
			// policy + redaction layer is exercised on every prompt — even
			// though the cloud-side runner that consumes the decision is a
			// follow-up (epic ox-r9mq). Today this is a no-op on the default
			// config; under opt-in it logs the decision and produces the
			// redacted prompt the future runner will transmit. Keeping the
			// gate hot means a future runner cannot accidentally skip the
			// redaction step — the only way to get a transmittable prompt
			// is through PrepareCloudQuery.
			cqCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			decision := PrepareCloudQuery(cqCtx, ctx.ProjectRoot, prompt)
			cancel()
			if decision.ShouldQuery {
				slog.Info("hook: cloud-query gate open", "redacted_tokens", decision.RedactedTokens)
				// cloud runner dispatch lives in a follow-up; until it lands
				// the decision is computed (and tested) but no bytes leave
				// the machine.
			}
		}
	}

	if agentID == "" {
		return nil
	}
	touchRecordingOnPrompt(ctx, agentID)
	continueIdleEndedRecording(ctx, agentID)
	emitRecordingStoppedNotice(out, ctx.ProjectRoot, agentID)

	// ADR-020: emit a per-prompt nudge while the session is suspended. This
	// fires on every UserPromptSubmit so the user cannot silently forget that
	// recording is paused. Scoped to the current agent's suspended session
	// only — other agents' paused sessions in this repo do not bleed into
	// this terminal's nudge.
	emitSuspendedNudge(out, ctx.ProjectRoot, agentID)

	// Say once when the session is held back on this machine and why; the
	// capture hook that held it back has no way to speak to the coworker.
	emitHeldBackNotice(out, ctx.ProjectRoot, agentID)

	// Deliver a pending plan-exit enrichment nudge (stashed by handleAfterTool
	// on ExitPlanMode). UserPromptSubmit is the only Claude Code channel whose
	// stdout reaches the model, so delivery happens here — on the turn that
	// begins right after the plan was approved.
	emitPlanNudge(out, ctx.ProjectRoot, agentID)

	// Tell the agent, once, when a plan was enriched this session and never
	// saved. Covers every route the ExitPlanMode nudge above cannot see: Codex
	// plan mode (which leaves no artifact ox can find) and any session where
	// plan mode was never entered. Fail-open.
	emitUnsavedPlanNudge(out, ctx.ProjectRoot, agentID)
	// The plan nudge above only fires when `ox plan enrich` armed it. An agent
	// that authored a page without ever running enrich arms nothing, so the
	// artifact itself is the second, independent signal.
	emitUnsavedArtifactNudge(out, ctx.ProjectRoot, agentID, ctx.Marker.PrimedAt)
	// Once per session, ask the agent to credit (or explicitly disclaim) the
	// team context surfaced to it. Fail-open.
	emitContextUseNudge(out, ctx.ProjectRoot, agentID)

	// Steer the agent toward `ox plan enrich`/`ox plan render` at the planning
	// moment — fired when the agent is in plan mode (permission_mode == "plan")
	// OR the prompt asks to render an HTML plan, once per planning episode.
	// Complements the plan-EXIT nudge above. Fail-open.
	var rawPrompt []byte
	if ctx.Input != nil {
		rawPrompt = ctx.Input.RawBytes
	}
	emitPlanHint(out, ctx.ProjectRoot, agentID, rawPrompt)
	// Codex never runs `ox plan enrich` on its own and has no ExitPlanMode, so
	// the enrich-armed unsaved-plan stamp is never set for it. Arm it from the
	// planning prompt itself; the Stop-hook capture clears it if the plan is
	// saved. Armed AFTER emitUnsavedPlanNudge above, so it speaks on a later
	// prompt — once the plan exists — never on the request that armed it.
	if ctx.AgentType == "codex" {
		armUnsavedPlanFromPrompt(ctx.ProjectRoot, agentID, rawPrompt)
	}

	emitWhispersForProject(out, ctx.ProjectRoot, agentID)

	// Surface any scheduled agent tasks (throttled). This is the sole channel
	// into the model's context for the task queue — see agent_tasks_surface.go.
	// Pass the resolved agent type (ctx.AgentType is defaulted to claude-code
	// when AGENT_ENV is unset) so target-scoped tasks still surface.
	emitAgentTasks(out, ctx.ProjectRoot, agentID, ctx.AgentType)
	return nil
}

// emitSuspendedNudge writes a single-line system reminder to stdout when
// the current agent's recording is suspended. No-op when not suspended.
func emitSuspendedNudge(w io.Writer, projectRoot, agentID string) {
	if projectRoot == "" || agentID == "" {
		return
	}
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	if err != nil || !state.IsSuspended() {
		return
	}
	dur := formatPausedDuration(time.Since(*state.SuspendedAt))
	fmt.Fprintf(w, "<system-reminder>[ox] ⏸ Recording SUSPENDED (%s ago). Resume: ox agent session resume · Stop: ox agent session stop</system-reminder>\n", dur)
}

// handleCompact handles the compact phase.
// Always force re-prime to ensure context survives compaction.
func handleCompact(ctx *HookContext) error {
	agentID := ""
	if ctx.Marker != nil {
		agentID = ctx.Marker.AgentID
	}
	// compaction wipes the context window; reset the task cursor so pending
	// tasks re-surface afterward (the on-disk cursor outlives the context).
	resetTaskCursor(ctx.ProjectRoot, agentID)
	return runPrimeForHook(agentID, ctx, os.Stdout)
}

// handleAfterTool incrementally drains new entries from the source JSONL
// into raw.jsonl. Called on PostToolUse and Stop hooks.
//
// Whisper delivery here is a FALLBACK only. For Claude Code, PostToolUse stdout
// is discarded — whispers emitted here never reach the model. This call exists
// for non-Claude agents (Cursor, Windsurf, etc.) whose PostToolUse stdout MAY
// be injected into context. The cursor-based dedup in WhisperStore ensures that
// if handlePrompt (UserPromptSubmit) already delivered the whispers, this call
// returns 0 entries and emits nothing.
func handleAfterTool(ctx *HookContext) error {
	agentID := ""
	if ctx.Marker != nil {
		agentID = ctx.Marker.AgentID
	}

	// Load recording state for this specific agent only — never fall back to repo-wide
	// lookup, which could return a different agent's state in multi-agent repos
	if agentID == "" {
		slog.Debug("hook: afterTool skipped, no agent ID available")
		return nil
	}

	recordOxToolCall(ctx.ProjectRoot, agentID, ctx.Input)
	recordTeamFileRead(ctx.ProjectRoot, agentID, ctx.Input)

	// Plan-exit nudge (Gold tier): the closest plan-exit signal Claude Code
	// exposes is this PostToolUse firing after ExitPlanMode. Strictly gated on
	// the tool name so it is a no-op for every other tool — NOT a noisy hook.
	// Enriches the approved plan and stashes a one-line nudge that the next
	// UserPromptSubmit (handlePrompt) delivers. Independent of recording state,
	// so it runs before the recording-state checks below.
	if ctx.Input != nil && ctx.Input.ToolName == exitPlanModeToolName {
		handlePlanExit(ctx, agentID)
	}

	// Same-turn nudge for an authored page the agent just wrote. Claude Code
	// only: it is the agent whose PostToolUse honors the JSON additionalContext
	// envelope. When it fires, stdout must be that JSON alone, so the plain-text
	// whisper fallback is skipped for this call — for Claude Code that fallback
	// is discarded anyway, and handlePrompt remains its primary delivery.
	pageNudged := ctx.AgentType == "claude-code" && ctx.Input != nil &&
		emitWrittenPageNudge(os.Stdout, ctx.ProjectRoot, agentID, ctx.Input.ToolName, ctx.Input.ToolInput)
	deferredWhispers := false
	switch {
	case ctx.AgentType == string(prime.AgentTypeAntigravity):
		// Antigravity PostToolUse/Stop cannot inject systemMessages; keep
		// whispers pending for PreInvocation where injectSteps delivers them.
	case ctx.AgentType == "codex":
		// Whispers must ride in Codex's PostToolUse JSON envelope. handleStop
		// drains through here too, and Codex's Stop schema rejects that
		// envelope, so at Stop they stay pending for the next prompt.
		if ctx.Phase != phaseStop {
			// recordOxToolCall above has traced this call, so its flow lane
			// is ready to show under it.
			emitCodexAfterTool(os.Stdout, agentID, codexFlowNotice(ctx))
		}
	case ctx.Phase == phaseStop && stopDigestEnabled(ctx):
		// Stop's stdout is the digest's one JSON document: plain whisper
		// text ahead of it would make the host drop both. Claude Code's
		// model never reads Stop stdout anyway, so whispers stay pending
		// for the next prompt.
	case !pageNudged && teammateNotesApply(ctx):
		// Claude Code's PostToolUse may carry teammate notes as its one JSON
		// document, and that decision needs the post-capture entry count, so
		// the plain-text fallback waits until the capture below has run.
		deferredWhispers = true
	case !pageNudged:
		// emit pending whispers (fallback — primary delivery is handlePrompt)
		emitWhispers(os.Stdout, agentID)
	}
	flushDeferredWhispers := func(notesDelivered bool) {
		// stdout must be ONE document when notes were delivered: plain text
		// beside the envelope makes the host drop both
		if deferredWhispers && !notesDelivered {
			emitWhispers(os.Stdout, agentID)
		}
	}

	state, err := session.LoadRecordingStateForAgent(ctx.ProjectRoot, agentID)
	if err != nil || state == nil {
		slog.Debug("hook: afterTool no recording state", "agentID", agentID, "err", err)
		flushDeferredWhispers(false)
		return nil // not recording for this agent, silent noop
	}

	// Serialize the read cursor and append transaction with the watcher and
	// recovery. Reload after locking so concurrent hooks cannot replay a batch.
	rawPath := filepath.Join(state.SessionPath, "raw.jsonl")
	capture := func() error {
		return captureHookEntries(ctx, agentID, state.SessionPath, state.SessionID)
	}
	if state.WatchMode == "tail" && state.AdapterName == "codex" {
		// The daemon holds this lock throughout the watch. Capture here
		// only if it is absent, so Stop can still count the turn.
		_, err := fileutil.TryWithFileLock(rawPath, capture)
		return err
	}
	captureErr := fileutil.WithFileLock(context.Background(), rawPath, capture)
	// A teammate note is acked with the entry count the capture just reached,
	// so it is taken only after a capture that succeeded.
	notes := deferredWhispers && captureErr == nil && emitTeammateNotes(os.Stdout, ctx.ProjectRoot, agentID)
	flushDeferredWhispers(notes)
	return captureErr
}

// teammateNotesApply reports whether this hook call may deliver teammate notes:
// Claude Code's PostToolUse only. Stop's stdout cannot carry the envelope, and
// Codex's notes stay pending (see emitCodexAfterTool).
func teammateNotesApply(ctx *HookContext) bool {
	return ctx.AgentType == "claude-code" && ctx.Phase != phaseStop && ctx.Input != nil && config.TeammateNotesEnabled(ctx.ProjectRoot)
}

// captureHookEntries drains new entries under the raw.jsonl lock acquired by
// the caller for expectedSessionPath. The transaction itself is
// session.CaptureHookEntries, which the daemon's catch-up runs too; what only
// a hook has is passed in: the tool error from its stdin, the header writer,
// the live spool that kicks the daemon, and the hook counters.
func captureHookEntries(ctx *HookContext, agentID, expectedSessionPath, expectedSessionID string) error {
	_, err := captureHookEntriesFor(ctx, agentID, expectedSessionPath, expectedSessionID)
	return err
}

// captureHookEntriesFor is captureHookEntries, with what the capture did.
func captureHookEntriesFor(ctx *HookContext, agentID, expectedSessionPath, expectedSessionID string) (session.HookCapture, error) {
	toolError := ""
	if ctx.Input != nil {
		toolError = ctx.Input.ToolError
	}
	return session.CaptureHookEntries(context.Background(), ctx.ProjectRoot, agentID, expectedSessionPath, expectedSessionID, session.HookCaptureOptions{
		ToolError: toolError,
		WriteHeader: func(state *session.RecordingState) error {
			return writeRawHeader(ctx.ProjectRoot, state)
		},
		Spool: func(state *session.RecordingState, batch session.AppendedBatch) error {
			return liveSessionSpool(ctx.ProjectRoot, state, batch)
		},
		MarkStatus: markHookStatus,
		// the transcript Claude Code names here is the only one the daemon
		// catches up for this recording
		Transcript: hookTranscript(ctx.Input),
	})
}

// touchRecordingOnPrompt marks a Claude recording active as its prompt lands,
// and counts the prompt (RecordingState.CountPrompt). It holds the capture
// lock the daemon's idle recheck takes, so the daemon either sees this turn
// and keeps the recording, or has already ended it and left the marker
// continueIdleEndedRecording reads next.
func touchRecordingOnPrompt(ctx *HookContext, agentID string) {
	if ctx.AgentType != "claude-code" {
		return
	}
	// only this machine's own recording: a marker a repository or Ledger
	// writer controls never names where the prompt writes
	state, local, err := session.LoadAgentRecording(ctx.ProjectRoot, agentID)
	if err != nil || state == nil || !local {
		return
	}
	// the prompt is counted (never kept) so finalize can tell a reader that
	// dropped prompts from a quiet session. Its time is taken before the lock:
	// a second copy of this hook starts at the same moment however long either
	// waits, and CountPrompt tells the two apart by it.
	prompt, submittedAt := "", time.Now().UTC()
	if ctx.Input != nil {
		prompt = extractPromptText(ctx.Input.RawBytes)
	}
	err = fileutil.WithFileLock(context.Background(), filepath.Join(state.SessionPath, "raw.jsonl"), func() error {
		return session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *session.RecordingState) {
			now := time.Now().UTC()
			s.LastHookAt = &now
			s.CountPrompt(prompt, submittedAt)
		})
	})
	if err != nil {
		slog.Debug("hook: prompt did not mark the recording active", "agentID", agentID, "error", err)
	}
}

// continueIdleEndedRecording starts the recording that continues one the
// daemon finalized while its owner sat open and idle (sageox/ox#2115). The
// desktop app sends no new SessionStart when such a conversation resumes, so
// its first prompt is the only signal; without this every later turn is lost.
func continueIdleEndedRecording(ctx *HookContext, agentID string) {
	end, ok := session.IdleEnded(ctx.ProjectRoot, agentID)
	if !ok {
		return
	}
	// a coworker's stop outranks any marker: never restart what they stopped
	if session.HasExplicitStop(ctx.ProjectRoot, agentID) {
		session.ClearIdleEnded(ctx.ProjectRoot, agentID)
		return
	}
	// a marker this machine never started is not a recording here
	if state, local, err := session.LoadAgentRecording(ctx.ProjectRoot, agentID); err != nil || (state != nil && local) {
		// the daemon writes the marker before it clears the ended recording:
		// only another recording makes the marker moot
		if state != nil && state.SessionID != end.SessionID {
			session.ClearIdleEnded(ctx.ProjectRoot, agentID)
		}
		return
	}
	if !config.ResolveSessionRecording(ctx.ProjectRoot).IsAuto() {
		return
	}
	agentSessionID := ""
	if ctx.Marker != nil {
		agentSessionID = ctx.Marker.AgentSessionID
	}
	if ctx.Input != nil && ctx.Input.SessionID != "" {
		agentSessionID = ctx.Input.SessionID
	}
	status := startSessionRecording(ctx.ProjectRoot, agentID, ctx.AgentType, inheritedParentOf(ctx.ProjectRoot, agentID, ctx.AgentType, agentSessionID), end.ContinuesFrom(), agentSessionID)
	if status == nil || !status.Recording {
		return
	}
	session.ClearIdleEnded(ctx.ProjectRoot, agentID)
	bindContinuationStart(ctx, agentID, end)
	// the prompt that opened the continuation found no recording to be
	// counted on (touchRecordingOnPrompt ran first): count it on this one
	touchRecordingOnPrompt(ctx, agentID)
	slog.Info("hook: continued an idle-finalized recording", "agentID", agentID, "continued_from", end.SessionID)
}

// bindContinuationStart starts the continuation where the ended recording
// stopped reading, so the turns it already holds are not recorded twice. Only
// the transcript this hook names is bound: the idle end marker is a file in
// the sessions folder, never proof of which transcript is this conversation's.
func bindContinuationStart(ctx *HookContext, agentID string, end session.IdleEnd) {
	named := hookTranscript(ctx.Input).Path
	if named == "" || !sameTranscript(named, end.SessionFile) || end.SourceOffset <= 0 {
		return
	}
	if info, err := os.Stat(named); err != nil || info.Size() < end.SourceOffset {
		return
	}
	err := session.UpdateRecordingStateForAgent(ctx.ProjectRoot, agentID, func(s *session.RecordingState) {
		if s.SessionFile == "" {
			s.SessionFile = named
		}
		if !sameTranscript(s.SessionFile, named) || s.SourceOffset > 0 {
			return
		}
		s.StartOffset, s.StartOffsetKnown, s.SourceOffset = end.SourceOffset, true, end.SourceOffset
		// a title Claude gave the session before the boundary, off the record
		// or in the ended recording, is not new to this one
		session.SeedTitle(ctx.ProjectRoot, s)
	})
	if err != nil {
		slog.Warn("hook: continuation start not bound; earlier turns are told apart by time", "agentID", agentID, "error", err)
	}
}

// sameTranscript reports whether two transcript paths name the same file. The
// hook's path and the recorded one can spell one file two ways (a symlinked
// home or ~/.claude, macOS's /var for /private/var), and a plain string compare
// then drops the byte boundary, so earlier turns are told apart only by time.
func sameTranscript(a, b string) bool {
	if a == b {
		return a != ""
	}
	if a == "" || b == "" {
		return false
	}
	ai, aErr := os.Stat(a)
	bi, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && os.SameFile(ai, bi)
}

// hookTranscript is the transcript the agent named on this hook's stdin.
// agentx.HookInput does not parse transcript_path, so it is read from the raw
// payload. A hook with no stdin still names none (an empty Path).
func hookTranscript(in *agentx.HookInput) *session.HookTranscript {
	t := &session.HookTranscript{}
	if in == nil {
		return t
	}
	t.SessionID = in.SessionID
	var stdin struct {
		TranscriptPath string `json:"transcript_path"`
	}
	if json.Unmarshal(in.RawBytes, &stdin) == nil {
		t.Path = stdin.TranscriptPath
	}
	return t
}

// markHookStatus records one hook invocation and how its capture ended, so
// `ox session status` can tell a healthy idle session from a broken one.
func markHookStatus(s *session.RecordingState, status string) {
	s.HookInvocations++
	s.LastHookStatus = status
	now := time.Now().UTC()
	s.LastHookAt = &now
	if status != session.HookStatusOK {
		return
	}
	// Refresh parent_pid only if the stored PID is dead — each hook call runs in a
	// new transient shell, so blindly overwriting with os.Getppid() would store a dead
	// PID. FindAgentAncestorPID walks the tree to find the long-lived agent process.
	if !proc.IsAlive(s.ParentPID) || proc.IsReused(s.ParentPID, s.ParentStartTime) {
		if agentPID := proc.FindAgentAncestorPID(); agentPID > 0 {
			s.ParentPID = agentPID
			s.ParentStartTime = session.ParentStartTimeOf(agentPID)
		}
	}
}

// handleStop handles the session stop phase.
// Drain-only: flushes remaining entries to raw.jsonl (same as afterTool).
//
// IMPORTANT: This hook fires on EVERY response turn (PhaseStop = "agent finished
// responding"), NOT only at session end. Setting StoppedAt or sending SessionFinalize
// IPC here would mark active sessions as stopped after every turn and trigger
// premature finalization. Those operations belong in the explicit CLI command
// `ox agent <id> session stop` only.
func handleStop(ctx *HookContext) error {
	if err := handleAfterTool(ctx); err != nil {
		slog.Debug("hook: stop drain failed", "error", err)
	}
	// The reply just drained is where use evidence lands: count it on the
	// status line now, before the digest below reads the counts.
	if ctx.Marker != nil {
		recordTurnUses(ctx.ProjectRoot, ctx.Marker.AgentID)
	}
	// Turn counting and the early draft placeholder live HERE and nowhere
	// else. PhaseStop fires once per completed response turn; handleAfterTool
	// also fires on PostToolUse, so incrementing there would count tool calls.
	// Best-effort by contract — it never returns an error and never fails the
	// turn.
	maybePublishSessionDraft(ctx)
	// Codex's only plan-exit signal is a <proposed_plan> block at turn end.
	if ctx.AgentType == "codex" && ctx.Marker != nil {
		maybeCaptureCodexPlan(ctx, ctx.Marker.AgentID)
	}
	// Claude Code inside Conductor has no status bar and shows the ox line
	// and the turn's flow lanes here. Codex shows each lane under its call
	// (handleAfterTool), so its Stop is silent unless one was missed.
	if stopDigestEnabled(ctx) {
		emitStopDigest(os.Stdout, ctx)
	}
	return nil
}

// deriveLedgerPath attempts to extract the ledger root from a session path.
// Session paths follow patterns like:
//   - <ledger>/.sageox/cache/sessions/<name>
//   - <ledger>/sessions/<name>
func deriveLedgerPath(sessionPath string) string {
	// check for .sageox/cache/sessions pattern
	if idx := strings.Index(sessionPath, "/.sageox/cache/sessions/"); idx >= 0 {
		return sessionPath[:idx]
	}
	// check for /sessions/ pattern (direct ledger path)
	dir := filepath.Dir(sessionPath)
	if filepath.Base(dir) == "sessions" {
		return filepath.Dir(dir)
	}
	return ""
}

// appendRedactedEntries appends session entries to a raw.jsonl file via
// the canonical session.RawWriter chokepoint. Per ox-h20u: the writer
// guarantees the three-layer redaction stack (CommandRedactor →
// built-in Redactor → gitleaks extras) runs before any byte reaches
// disk. Callers no longer need to remember to invoke redactors —
// WriteEntry is the only way to land bytes in raw.jsonl.
//
// ox is the sole writer to raw.jsonl, so no file locking is needed.
// Uses fsync for durability so entries survive process crashes.
func appendRedactedEntries(rawPath string, entries []session.Entry) error {
	rw, err := session.NewRawWriter(rawPath, "")
	if err != nil {
		return fmt.Errorf("open raw.jsonl: %w", err)
	}
	for i := range entries {
		if err := rw.WriteEntry(&entries[i]); err != nil {
			_ = rw.Close()
			return fmt.Errorf("encode entry: %w", err)
		}
	}
	return rw.CloseAndSync()
}

// runPrimeForHook runs ox agent prime as a subprocess and writes prime's stdout to stdout.
// Reuses all existing prime logic cleanly via subprocess invocation.
// Passes the original raw stdin bytes to prime to preserve unknown/agent-specific fields.
// primeForHook is the prime handleStart runs; tests replace it to count runs.
var primeForHook = runPrimeForHook

func runPrimeForHook(agentID string, ctx *HookContext, stdout io.Writer) error {
	oxPath, err := selfexec.Path()
	if errors.Is(err, selfexec.ErrUnderTest) {
		// Not a failure: selfexec refuses to hand out the test binary's path
		// (see internal/selfexec). Skipping the subprocess is the whole point,
		// so the hook phases that call this — start and compact — must carry on
		// rather than surface an error the coworker can do nothing about.
		slog.Debug("hook: skipping prime subprocess under go test", "agent_id", agentID)
		return nil
	}
	if err != nil {
		return fmt.Errorf("hook: cannot find ox executable: %w", err)
	}

	args := []string{"agent", "prime"}
	if ctx.AgentType == "codex" && ctx.Input != nil && ctx.Input.SessionID != "" {
		// A native hook already identifies the host and the thread.
		args = append(args, "--agent", "codex")
	}

	slog.Debug("hook: running prime", "agent_id", agentID, "phase", ctx.Phase)

	cmd := exec.Command(oxPath, args...)
	env := buildPrimeEnv(agentID)
	if ctx.ProjectRoot != "" {
		cmd.Dir = ctx.ProjectRoot
		// Override any ambient OX_PROJECT_ROOT so user-scope hooks (whose
		// validated repo comes from the payload) cannot be redirected to a
		// different repository.
		env = replaceEnvVar(env, "OX_PROJECT_ROOT", ctx.ProjectRoot)
	}
	if pair := serializeClearNoticeEnv(ctx.ClearNotice); pair != "" {
		env = append(env, pair)
	}
	cmd.Env = env
	// pass original raw bytes to preserve unknown fields (not re-serialized)
	if ctx.Input != nil && len(ctx.Input.RawBytes) > 0 {
		cmd.Stdin = strings.NewReader(string(ctx.Input.RawBytes))
	}
	cmd.Stdout = stdout
	cmd.Stderr = os.Stderr

	if err := runPrimeChild(cmd); err != nil {
		return fmt.Errorf("hook: prime failed: %w", err)
	}
	return nil
}

// buildPrimeEnv constructs the environment for the prime subprocess.
// Passes OX_PARENT_PID for stable PID tracking and SAGEOX_AGENT_ID for
// agent ID reuse (critical for /clear where marker lookup may fail).
func buildPrimeEnv(agentID string) []string {
	env := append(os.Environ(),
		// Pass the long-lived agent PID (e.g., claude) to prime for session recording.
		// Hooks run inside a transient bash shell, so os.Getppid() returns the shell PID
		// which dies immediately. FindAgentAncestorPID walks the tree to find the agent.
		fmt.Sprintf("OX_PARENT_PID=%d", proc.FindAgentAncestorPID()),
	)
	if agentID != "" {
		env = append(env, fmt.Sprintf("SAGEOX_AGENT_ID=%s", agentID))
	}
	return env
}

// startSessionRecordingIfConfigured attempts to start session recording
// if the configuration enables auto-recording.
func startSessionRecordingIfConfigured(ctx *HookContext) {
	resolved := config.ResolveSessionRecording(ctx.ProjectRoot)
	if !resolved.IsAuto() {
		return
	}

	agentID := ""
	agentSessionID := ""
	if ctx.Marker != nil {
		agentID = ctx.Marker.AgentID
		agentSessionID = ctx.Marker.AgentSessionID
	}
	source := ""
	if ctx.Input != nil {
		if ctx.Input.SessionID != "" {
			agentSessionID = ctx.Input.SessionID
		}
		source = ctx.Input.Source
	}

	var boundary *CursorSourceBoundary
	if ctx.Marker != nil {
		boundary = ctx.Marker.CursorSourceBoundary
	}
	// the same parent prime records, so a recording this safety net starts
	// still knows which session's shell launched this agent
	var parent inheritedParent
	if agentID != "" {
		parent = inheritedParentOf(ctx.ProjectRoot, agentID, ctx.AgentType, agentSessionID)
	}
	startSessionRecording(ctx.ProjectRoot, agentID, ctx.AgentType, parent, recordingSessionIDFromMarker(ctx.Marker), agentSessionID, boundary)

	// Preserve native-session provenance for every observed startup.
	recordNativeSessionForRecording(ctx.ProjectRoot, agentID, agentSessionID, source)
}

// contextUseNudgeMinEntries is how many recorded entries a session needs before
// the context-use nudge may fire: enough work that "did any of it matter" is a
// real question, not a reflex on the first prompt.
const contextUseNudgeMinEntries = 8

// contextUseNudgeCacheSubdir holds the per-agent once-per-session stamp.
const contextUseNudgeCacheSubdir = "context-use-nudge"

// contextUseNudgePath is the stamp file for agentID. It stores the identity of
// the recording the nudge last fired for, so a new recording re-arms it.
func contextUseNudgePath(projectRoot, agentID string) string {
	if projectRoot == "" || agentID == "" {
		return ""
	}
	return filepath.Join(projectRoot, ".sageox", "cache", contextUseNudgeCacheSubdir, filepath.Base(agentID)+".stamp")
}

// emitContextUseNudge asks the model, once per recorded session, to report
// whether surfaced team context changed what it did. Fires only when the trace
// shows at least one surfaced item, the recording has real work in it, and
// nothing has been reported yet (no used event, no score file). Fail-open:
// any read error means no nudge.
func emitContextUseNudge(w io.Writer, projectRoot, agentID string) {
	defer func() {
		if r := recover(); r != nil {
			slog.Debug("hook: context-use nudge panic recovered", "panic", fmt.Sprint(r))
		}
	}()
	stampPath := contextUseNudgePath(projectRoot, agentID)
	if stampPath == "" {
		return
	}
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	if err != nil || state == nil || state.SessionPath == "" {
		return
	}
	if state.EntryCount < contextUseNudgeMinEntries {
		return
	}
	// the durable ses_ id; the path alone can repeat across recordings
	stampKey := state.SessionID + "\x00" + state.SessionPath
	if prev, readErr := os.ReadFile(stampPath); readErr == nil && string(prev) == stampKey {
		return // already nudged this session
	}
	events, err := contexttrace.ReadEvents(contexttrace.NewWriter(state.SessionPath).Path())
	if err != nil {
		return
	}
	surfaced := contextuse.Surfaced(events)
	if len(surfaced) == 0 {
		return
	}
	for _, ev := range events {
		// a legacy influenced event is an earlier form of the same report
		if ev.Type == contexttrace.EventUsed || ev.Type == contexttrace.EventInfluenced {
			return
		}
	}
	if score, scoreErr := session.ReadSageoxScore(agentID); scoreErr != nil || score != nil {
		return // reported already, or unreadable — never nag on doubt
	}

	// Stamp BEFORE writing: a failed stamp means silence, not a nag that
	// repeats on every prompt.
	if err := os.MkdirAll(filepath.Dir(stampPath), 0o755); err != nil {
		return
	}
	if err := os.WriteFile(stampPath, []byte(stampKey), 0o600); err != nil {
		slog.Debug("hook: could not stamp context-use nudge", "err", err)
		return
	}
	fmt.Fprintf(w,
		"<system-reminder>[ox] %d team context items surfaced this session. If one changed what you did: ox agent %s context used <ref> --why \"...\"; if none did: ox agent %s context used --none</system-reminder>\n",
		len(surfaced), agentID, agentID)
}

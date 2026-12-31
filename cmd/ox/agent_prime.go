package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/doctor"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/ephemeral"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/flags"
	gh "github.com/sageox/ox/internal/github"
	"github.com/sageox/ox/internal/githubmirror"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/kb"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/logger"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/prime"
	"github.com/sageox/ox/internal/proc"
	"github.com/sageox/ox/internal/repotools"
	"github.com/sageox/ox/internal/runtime"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/sessionid"
	"github.com/sageox/ox/internal/teamrules"
	"github.com/sageox/ox/internal/telemetry"
	"github.com/sageox/ox/internal/tips"
	"github.com/sageox/ox/internal/tokens"
	"github.com/sageox/ox/internal/ui"
	"github.com/sageox/ox/internal/updatenotice"
	"github.com/sageox/ox/internal/useragent"
	whisperstore "github.com/sageox/ox/internal/whisper/store"
	"github.com/spf13/cobra"
)

// type aliases for backward compatibility within this package
type agentPrimeOutput = prime.Output
type sessionStatus = prime.SessionStatus
type ledgerInfo = prime.LedgerInfo
type capturePriorGuidance = prime.CapturePriorGuidance
type teamContextInfo = prime.TeamContextInfo
type otherTeams = prime.OtherTeams
type otherTeamEntry = prime.OtherTeamEntry
type teamCoworkerInstructions = prime.TeamCoworkerInstructions
type ProjectGuidance = prime.ProjectGuidance
type TeamInstructions = prime.TeamInstructions
type intentCommand = prime.IntentCommand
type agentGuidance = prime.Guidance
type UserNotice = prime.UserNotice

// uniqueNonEmpty returns deduplicated, non-empty strings preserving input order.
func uniqueNonEmpty(vals ...string) []string {
	seen := make(map[string]struct{}, len(vals))
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// currentUserIdentity returns the name, aliases and kind prime reports as you=,
// you_aliases= and you_kind=. A person's aliases collect ALL name forms from
// ALL sources (OAuth, git config, derived) because sessions use DisplayName,
// murmurs use Username, discussions use full Name, and git commits use git
// config user.name/user.email — each may differ. The AI coworker a team token
// acts as goes by its name and slug only: the git identity on its machine is
// not its own. kind is "ai" for that coworker and "" for a person.
func currentUserIdentity(ep string) (name string, aliases []string, kind string) {
	attr := identity.ResolveAttribution(ep, config.GetDisplayName())
	if attr.AI {
		return attr.DisplayName, uniqueNonEmpty(attr.DisplayName, attr.Username), "ai"
	}
	aliasInputs := []string{
		attr.DisplayName,
		attr.Name,
		attr.Username,
		attr.Email,
		identity.FirstNameFromSlug(attr.Username),
	}
	if gitIdent, err := repotools.DetectGitIdentity(); err == nil && gitIdent != nil {
		aliasInputs = append(aliasInputs, gitIdent.Name, gitIdent.Email)
	}
	if ep != "" {
		if token, err := auth.GetTokenForEndpoint(ep); err == nil && token != nil {
			aliasInputs = append(aliasInputs, token.UserInfo.Name, token.UserInfo.Email)
		}
	}
	return attr.DisplayName, uniqueNonEmpty(aliasInputs...), ""
}

// withAttributionGuidance delegates to prime.WithAttributionGuidance.
func withAttributionGuidance(content string, loggedIn bool, attr config.ResolvedAttribution) string {
	return prime.WithAttributionGuidance(content, loggedIn, attr)
}

// buildAttributionTextSection delegates to prime.BuildAttributionTextSection.
func buildAttributionTextSection(attr config.ResolvedAttribution) string {
	return prime.BuildAttributionTextSection(attr)
}

// agentPrimeCmd registers a new agent instance and starts a session
var agentPrimeCmd = &cobra.Command{
	Use:   "prime",
	Short: "Bootstrap agent session with team context",
	Long: `Bootstrap an AI coding agent session with team context and project configuration.

Returns an agent_id and team context information for the current project.
Agents use this to load team norms, conventions, and architectural decisions.

This command is designed for fail-fast operation - it will never block
coding agents for extended periods.`,
	RunE: runAgentPrime,
}

func initAgentPrimeCmd() {
	// Agent UX Decision: JSON is the default output format.
	//
	// Why: Agents are the primary consumers of ox commands. Text output wastes
	// tokens and requires parsing. JSON is machine-readable by default.
	//
	// --text: For humans who want readable output
	// --review: For security engineers to audit what agents receive (shows both)
	agentPrimeCmd.Flags().Bool("text", false, "Output human-readable text instead of JSON")
	agentPrimeCmd.Flags().Bool("review", false, "Security audit mode: show English summary + JSON")
	agentPrimeCmd.Flags().String("format", "", "Output format: xml (default) or json")

	// Future optimization: agent/model can be used to tune output for specific agent/model combinations.
	agentPrimeCmd.Flags().String("agent", "", "Agent identifier (claude-code, cursor, droid, windsurf) (default: none)")
	agentPrimeCmd.Flags().String("model", "", "Model identifier (claude-opus-4-5, gpt-4o) (default: none)")
	agentPrimeCmd.Flags().String("agent-ver", "", "Agent version (e.g., 1.0.42) (default: none)")

	// Idempotent mode: skip priming if session already primed (token optimization).
	// Uses marker files in /tmp/<user>/sageox/sessions/{agent_session_id}.json to track primed sessions.
	// When true and marker exists: outputs nothing, exits 0 (saves ~1k tokens).
	// When false (default): always outputs context (safe, may waste tokens on duplicate calls).
	agentPrimeCmd.Flags().Bool("idempotent", false, "Skip priming if session already primed (token optimization)")

	// DEPRECATED: --ephemeral is retained for one release as a hidden flag.
	// Operators have moved to setting OX_EPHEMERAL=1 in their hook env
	// file (e.g. $CLAUDE_ENV_FILE), which is the only form that survives
	// across multiple ox invocations in the same shell session. os.Setenv
	// only writes the current process's env per POSIX — so the flag, set
	// on `ox agent prime` alone, gave the first command ephemeral
	// behavior and let subsequent commands silently drift back to
	// non-ephemeral. False sense of security.
	//
	// runAgentPrime emits a stderr deprecation warning when the flag is
	// passed; removal is tracked as a follow-up issue.
	agentPrimeCmd.Flags().Bool("ephemeral", false, "DEPRECATED: set OX_EPHEMERAL=1 in your environment instead")
	_ = agentPrimeCmd.Flags().MarkHidden("ephemeral")
}

// runAgentPrime bootstraps a new agent instance with team context.
//
// IMPORTANT: `ox agent prime` is special - it CREATES the agent ID.
// Unlike other agent commands (`ox agent <id> review`),
// prime cannot have an agent ID parameter because the ID doesn't exist yet.
// Do NOT refactor this to require an agent ID - that would break the bootstrap flow.
//
// Idempotent behavior:
// - Reads agent session_id from stdin (hook JSON context)
// - Uses session markers at /tmp/<user>/sageox/sessions/{agent_session_id}.json
// - With --idempotent: skips priming if marker exists (saves ~1k tokens)
// - Without --idempotent: always outputs but reuses agent_id from marker if exists
//
// LIMITATION: Running `claude "prompt"` executes the prompt BEFORE any hooks fire,
// so ox cannot intercept this invocation. Users must run `claude` without a prompt
// argument to allow the session-start hook to run `ox agent prime` first.
// requireDetectedOrExplicitAgent gates `ox agent prime` on running inside a
// coding agent. An explicit, recognized --agent is authoritative and satisfies
// the gate without ambient detection: the caller has named the agent, and some
// agents (e.g. OMP / Oh My Pi) export no environment marker ox can detect from
// its own process — `_` is the ox binary, not the parent agent. agentx knows
// OMP natively as of v0.1.14, so it is no longer special-cased here.
func requireDetectedOrExplicitAgent(explicitAgent string) error {
	if prime.IsAgentSupported(explicitAgent) {
		return nil
	}
	if errMsg := agentx.RequireAgent("ox agent prime"); errMsg != "" {
		return errkind.WithDetail(errkind.Usage, "no supported AI coworker detected", errors.New(errMsg))
	}
	return nil
}

func runAgentPrime(cmd *cobra.Command, args []string) error {
	// Deprecation handling for --ephemeral: warn loudly and propagate the
	// env var so the in-process subsystems still behave correctly for
	// this one invocation. The warning calls out the actual fix
	// (write to the env file) so the operator doesn't reach for the
	// same flag next time.
	if ephemeralFlag, _ := cmd.Flags().GetBool("ephemeral"); ephemeralFlag {
		fmt.Fprintln(os.Stderr, "warning: --ephemeral is deprecated and will be removed in a future release.")
		fmt.Fprintln(os.Stderr, "  Set OX_EPHEMERAL=1 in your environment instead (e.g. write it to $CLAUDE_ENV_FILE before running ox).")
		fmt.Fprintln(os.Stderr, "  Reason: a flag on a single command only affects that process; subsequent ox invocations in the same shell would silently drift back to non-ephemeral.")
		if os.Getenv(ephemeral.EnvEphemeral) == "" {
			_ = os.Setenv(ephemeral.EnvEphemeral, "1")
		}
	}

	// Unconditional propagation: whenever auto-detection identifies a
	// constrained environment OR the operator set OX_EPHEMERAL
	// explicitly, ensure the canonical env var is visible to any
	// subprocess `prime` spawns (Claude Code, sub-`ox` calls). Single
	// write site, CQS preserved — ephemeral.Reason() stays a query.
	if reason := ephemeral.Reason(); reason != "" && os.Getenv(ephemeral.EnvEphemeral) == "" {
		_ = os.Setenv(ephemeral.EnvEphemeral, "1")
	}

	agentType, _ := cmd.Flags().GetString("agent")
	if err := requireDetectedOrExplicitAgent(agentType); err != nil {
		return err
	}

	// stdout is the coworker's context and hooks pipe stderr into it too:
	// fence WARN-level diagnostics off to a file (ERROR still surfaces).
	verbose, _ := cmd.Flags().GetBool("verbose")
	logger.InitPayloadMode(verbose, paths.AgentPayloadLogFile())

	primeStart := time.Now()
	timing := make(map[string]int64)

	// quick health check - non-blocking if daemon unavailable
	// Note: called here because prime doesn't go through runWithAgentID
	phaseStart := time.Now()
	emitDaemonIssueWarnings()
	timing["daemon_health"] = time.Since(phaseStart).Milliseconds()

	textMode, _ := cmd.Flags().GetBool("text")
	reviewMode, _ := cmd.Flags().GetBool("review")
	model, _ := cmd.Flags().GetString("model")
	agentVer, _ := cmd.Flags().GetString("agent-ver")
	idempotent, _ := cmd.Flags().GetBool("idempotent")

	// read agent hook input from stdin (session_id for marker keying)
	// this is non-blocking and returns nil if not in hook context
	hookInput := ReadAgentHookInput()
	var agentSessionID string
	var hookSource string // "" when invoked directly (no piped hook stdin), else startup/resume/clear/compact
	// The EVENT name as well as the source field: agentx documents Source as
	// populated "only for session start/end", so a PreCompact payload carries an
	// empty Source and the compact-vs-full decision cannot be made from it alone.
	var hookEventName string
	if hookInput != nil {
		agentSessionID = hookInput.SessionID
		hookSource = hookInput.Source
		hookEventName = hookInput.HookEventName
	}

	// Resolve the type before marker lookup. Cursor's native conversation ID is
	// required to key markers, and a GUI process can host several chats, so its
	// PID is never a safe identity fallback.
	var agent agentx.Agent
	agentType = canonicalAgentType(agentType)
	if agentType == "" {
		agent = currentSessionAgent()
		if agent != nil {
			agentType = string(agent.Type())
		}
	} else {
		agent, _ = agentx.DefaultRegistry.Get(agentx.AgentType(agentType))
	}
	isCursor := agentType == string(agentx.AgentTypeCursor)

	var projectRoot string
	var err error
	if isCursor {
		projectRoot, err = findProjectRoot()
		if err != nil {
			return fmt.Errorf("could not find project root: %w", err)
		}
	}

	var cursorInput *cursorNativeInput
	if isCursor && hookInput != nil {
		homeDir, homeErr := os.UserHomeDir()
		if homeErr != nil {
			return fmt.Errorf("missing-native-identity: resolve Cursor home directory")
		}
		cursorInput, err = normalizeCursorHookInput(hookInput.RawBytes, projectRoot, homeDir)
		if err != nil {
			return err
		}
		agentSessionID = cursorInput.ConversationID
		hookInput.SessionID = cursorInput.ConversationID
		hookInput.RawBytes = cursorInput.NormalizedRaw
	}

	// fallback: if no session ID from hook stdin, try agent's native env var
	// (e.g., CODEX_THREAD_ID, AMP_THREAD_URL, CLAUDE_CODE_SESSION_ID)
	if agentSessionID == "" {
		if agent != nil && agent.SupportsSession() {
			agentSessionID = agent.SessionID(agentx.NewSystemEnvironment())
		}
	}

	// check session marker for idempotent behavior
	var existingMarker *SessionMarker
	if agentSessionID != "" {
		existingMarker, _ = ReadSessionMarker(agentSessionID)
	}
	if cursorInput != nil && (hookEventName == string(agentx.CursorEventBeforeSubmitPrompt) || hookEventName == string(agentx.CursorEventSessionStart)) {
		existingMarker, err = prepareCursorHookBoundary(cursorInput, hookEventName)
		if err != nil {
			return fmt.Errorf("persist Cursor source boundary: %w", err)
		}
		if hookEventName == string(agentx.CursorEventBeforeSubmitPrompt) {
			return nil // this native channel cannot deliver prime context
		}
	}
	// PID-based fallback: a second prime inside the same agent process
	// (e.g. CLAUDE.md BLOCKING instruction running after the SessionStart
	// hook already primed) typically has no hook stdin JSON, so the
	// session-id-keyed lookup above misses. Walk to the agent ancestor PID
	// and find a marker that references it. See #527/#529.
	//
	// SAFETY: only trust the PID when agentx actually detected a coding
	// agent. proc.FindAgentAncestorPID falls back to os.Getppid() when
	// no known agent binary is found in the ancestor chain — in a plain
	// shell that would be the shell PID, which could coincidentally
	// match a stale marker from an unrelated prior session and silently
	// cross-link identities. Requiring a live agent detection keeps the
	// fallback limited to the scenario it was designed for.
	//
	// Only a call with no native session ID of its own may borrow a marker by
	// PID. A known session ID that has no marker is a new native session, not a
	// repeat: the Codex desktop app runs every chat under one long-lived
	// app-server process, so matching by PID would hand chat B chat A's AI
	// coworker identity and merge their recordings (#1385).
	pidFallbackAllowed := !isCursor && agentSessionID == "" && agentx.CurrentAgent() != nil
	if existingMarker == nil && pidFallbackAllowed {
		if agentPID := proc.FindAgentAncestorPID(); agentPID > 0 {
			existingMarker = FindSessionMarkerByPID(agentPID)
			if existingMarker != nil {
				// promote the marker's native session ID so downstream
				// marker writes reuse the same key
				agentSessionID = existingMarker.AgentSessionID
			}
		}
	}
	markerIsThisSession := existingMarker != nil
	if existingMarker != nil && existingMarker.IsPrimed() && idempotent {
		// idempotent mode: session already primed, output nothing
		// this saves ~1k tokens on redundant prime calls. The project's commit
		// author still follows SAGEOX_TOKEN, which can change mid-session, but
		// from cached metadata only: this return must stay instant offline.
		reconcileProjectCoworker(projectRoot, true)
		return nil
	}

	// Keep legacy idempotent primes outside a repository working as before.
	// Cursor resolved its root above because native workspace validation needs it.
	if projectRoot == "" {
		projectRoot, err = findProjectRoot()
		if err != nil {
			return fmt.Errorf("could not find project root: %w", err)
		}
	}

	// enrich User-Agent for all subsequent API calls in this process
	if agentType != "" {
		useragent.SetAgentType(agentType)
	}
	if agentVer != "" {
		useragent.SetAgentVersion(agentVer)
	} else if agentType != "" {
		// auto-detect agent version: try agentx first, then flexible fallback
		if agent != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if ver := agent.DetectVersion(ctx, agentx.NewSystemEnvironment()); ver != "" {
				agentVer = ver
				useragent.SetAgentVersion(ver)
			}
		}
		// fallback: flexible regex for CLIs with non-standard version output
		if agentVer == "" {
			if ver := detectAgentVersionFallback(agentType); ver != "" {
				agentVer = ver
				useragent.SetAgentVersion(ver)
			}
		}
	}
	if orchType := agentx.OrchestratorType(); orchType != "" {
		useragent.SetOrchestratorType(orchType)
	}

	// load attribution from user and project configs
	attribution := loadResolvedAttributionFor(projectRoot)

	// check if project is initialized (config.json or config.yaml exists, not just
	// .sageox/ dir: doctor can leave .sageox/cache and config.local.toml behind)
	if !config.IsInitialized(projectRoot) {
		// a clone of an open-source project that is public on SageOx primes
		// read-only from its public thinking, member or not
		if handled, err := emitPublicPrime(cmd, projectRoot, textMode || reviewMode); handled {
			return err
		}
		// project not initialized - tell the agent to ask user to run ox init
		output := agentPrimeOutput{
			Status:  "unavailable",
			Message: "Project not initialized. The user needs to run 'ox init' to initialize SageOx in this repository before using agent commands.",
		}
		return outputAgentPrime(cmd, textMode, reviewMode, output)
	}

	// An outside contributor's clone of an initialized open-source project has
	// no Team Context for them (non-members are not given one), so it primes
	// from the project's public slice instead, before any repair writes into
	// a repo that is not theirs.
	// Cursor's hook requires the prime to register an AI coworker, which the
	// read-only public prime never does, so Cursor keeps the ordinary prime.
	if canonicalAgentType(agentType) != "cursor" {
		if handled, err := emitPublicPrimeForNonMember(cmd, projectRoot, textMode || reviewMode); handled {
			return err
		}
	}

	// anti-entropy: ensure ox:prime marker exists in AGENTS.md/CLAUDE.md
	// only run on properly initialized projects (config.json exists, not just .sageox/ dir)
	if config.IsInitialized(projectRoot) {
		if _, err := EnsureOxPrimeMarker(projectRoot); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to repair ox:prime markers: %v\n", err)
		}
	}

	// anti-entropy: ensure Claude Code hooks are installed
	hooksInstalled := ensureClaudeHooks(projectRoot)

	// anti-entropy: retry plan commits/pushes a review session could not land
	// (detached; a no-op ReadDir when nothing is pending — plan_push_pending.go)
	if config.IsInitialized(projectRoot) {
		kickPendingPlanPushes(projectRoot)
	}

	// get project-specific endpoint (single source of truth)
	projectEndpoint := endpoint.GetForProject(projectRoot)

	// anti-entropy: an AI coworker commits its work as itself
	reconcileProjectCoworker(projectRoot, false)

	// resolve current user's identity early so all output paths (fresh, degraded, unavailable)
	// can include it. Agents use this to distinguish self vs teammate in attribution.
	currentUserName, currentUserAliases, currentUserKind := currentUserIdentity(projectEndpoint)

	// generate agentID and start recording BEFORE auth check — recording is local,
	// auth is only needed for upload and cloud features
	store, err := getInstanceStore(projectRoot)
	if err != nil {
		return fmt.Errorf("failed to initialize instance store: %w", err)
	}

	// determine agent_id: reuse from marker if exists, otherwise generate new
	var agentID string
	if existingMarker != nil && existingMarker.AgentID != "" {
		// reuse agent_id from marker (preserves identity across re-primes)
		agentID = existingMarker.AgentID
	} else {
		// fallback: if a hook already started recording for the same agent process,
		// reuse that recording's agent ID so prime stays idempotent.
		// This handles the case where CLAUDE.md's BLOCKING instruction triggers
		// a second prime call after the SessionStart hook already created a session.
		// Like the marker lookup above, it is closed to a call that carries its
		// own native session ID (#1385).
		if !isCursor && agentSessionID == "" {
			if currentPID := proc.FindAgentAncestorPID(); currentPID > 0 {
				// recordings this machine started: a marker a repository or
				// Ledger writer controls can claim any agent process
				if states, loadErr := session.LoadLocalRecordingStates(projectRoot); loadErr == nil {
					for _, s := range states {
						if s.IsAgentAlive() && s.ParentPID > 0 && s.ParentPID == currentPID {
							agentID = s.AgentID
							slog.Debug("prime: reusing agent ID from active recording", "agent_id", agentID, "parent_pid", currentPID)
							break
						}
					}
				}
			}
		}
	}

	// fallback: reuse agent_id from SAGEOX_AGENT_ID if it matches an alive recording.
	// Covers: (a) prime called from CLAUDE.md BLOCKING instruction after /clear
	// (CLAUDE_ENV_FILE persists the var), (b) prime subprocess called from hook
	// with the env var passed explicitly by runPrimeForHook.
	// An agent launched from a recorded session's shell inherits the same
	// variable, so it is not reused when it names another agent process.
	// A Codex app-server can pass the same ID to a different thread under
	// the same PID. A known thread must use its own marker, as above.
	codexThread := agentType == "codex" && agentSessionID != ""
	if agentID == "" && !isCursor && !codexThread {
		if states, loadErr := session.LoadLocalRecordingStates(projectRoot); loadErr == nil {
			envID := os.Getenv("SAGEOX_AGENT_ID")
			if !launchedByAnotherAgent(states, envID, agentSessionID, agentProcessPID()) {
				agentID = resolveAgentIDFromStates(states, envID)
			}
		}
	}

	if agentID == "" {
		// collect existing IDs to avoid collision during generation
		existingInstances, err := store.List()
		if err != nil {
			existingInstances = []*agentinstance.Instance{}
		}
		existingIDs := make([]string, len(existingInstances))
		for i, inst := range existingInstances {
			existingIDs[i] = inst.AgentID
		}

		agentID, err = agentinstance.GenerateAgentID(existingIDs)
		if err != nil {
			return fmt.Errorf("failed to generate agent ID: %w", err)
		}
	}
	if isCursor && agentSessionID != "" {
		// Reserve identity before recording or network work. A bounded hook
		// can kill prime before context delivery; its retry must reuse the
		// first recording even though PrimedAt is still unset.
		existingMarker, err = UpdateSessionMarker(agentSessionID, func(marker *SessionMarker) error {
			if marker.AgentID == "" {
				marker.AgentID = agentID
			}
			agentID = marker.AgentID
			marker.ParentPID = 0
			return nil
		})
		if err != nil {
			return fmt.Errorf("persist Cursor prime identity: %w", err)
		}
	}
	if canonicalAgentType(agentType) == string(agentx.AgentTypeAmp) && agentSessionID != "" {
		// The ox-bridge plugin and the model can prime a thread at the same
		// time (sageox/ox#2247). Reserve the thread's AI coworker under the
		// marker lock so both primes record as one coworker, and so one
		// recording.
		// A marker that cannot be written (a thread URL's colon on Windows)
		// leaves the prime as it was before: it still records and delivers
		// context, only without the reservation.
		if reserved, marker, rerr := reserveAmpAgentID(agentSessionID, agentID); rerr != nil {
			slog.Warn("amp prime identity not reserved", "agent_id", agentID, "error", rerr)
		} else {
			agentID, existingMarker = reserved, marker
		}
	}

	// detect parent agent early: if SAGEOX_AGENT_ID is already set, this is a subagent
	// and the existing value identifies the parent (orchestrator inherits env vars).
	// Must happen before startSessionRecording so parent info is recorded in session state.
	// Only trust the env value if it maps to a currently-alive recording — a stale
	// SAGEOX_AGENT_ID from a previous, unrelated session would otherwise cross-link
	// this session as a child of a dead parent (#528).
	parent := inheritedParentOf(projectRoot, agentID, agentType, agentSessionID)
	parentAgentID := parent.AgentID

	// Reconcile before exposing session context. Approval-only changes must retire
	// revoked executable content, and unreadable policy must not be ignored. This
	// runs before recording starts, so a refusal never strands a recording without
	// its session marker, and before the auth check, so degraded sessions are
	// reconciled too.
	skillReconcileStart := time.Now()
	reconciled, withheldDecisions, err := reconcileSkillInventoryForPrime(projectRoot)
	if err != nil {
		return fmt.Errorf("cannot prime with an unverified skill inventory: %w", err)
	}
	if reconciled > 0 {
		timing["skills_reconciled"] = int64(reconciled)
	}
	withheldTeamSkills := make([]prime.WithheldSkill, 0, len(withheldDecisions))
	for _, d := range withheldDecisions {
		withheldTeamSkills = append(withheldTeamSkills, prime.WithheldSkill{Name: d.Name, Reason: d.Reason})
	}
	timing["skills_reconcile"] = time.Since(skillReconcileStart).Milliseconds()

	// attempt to start session recording if enabled (local, no auth needed)
	phaseStart = time.Now()
	continuedFromSessionID := recordingSessionIDFromMarker(existingMarker)
	var cursorBoundary *CursorSourceBoundary
	if existingMarker != nil {
		cursorBoundary = existingMarker.CursorSourceBoundary
	}
	sessionStat := startSessionRecording(projectRoot, agentID, agentType, parent, continuedFromSessionID, agentSessionID, cursorBoundary)
	recordNativeSessionForRecording(projectRoot, agentID, agentSessionID, hookSource)
	recordingSessionID := recordingSessionIDForMarker(projectRoot, agentID, continuedFromSessionID)
	timing["session_start"] = time.Since(phaseStart).Milliseconds()

	// check if user is authenticated — degraded mode if not (recording continues locally)
	if auth.IsAuthRequired() {
		authenticated, authErr := auth.IsAuthCredentialValidForEndpoint(projectEndpoint)
		if !authenticated {
			endpointSlug := endpoint.NormalizeSlug(projectEndpoint)

			// write session marker so hooks can discover session file and continue recording
			if agentSessionID != "" {
				marker := &SessionMarker{
					AgentID:            agentID,
					RecordingSessionID: recordingSessionID,
					AgentSessionID:     agentSessionID,
					PrimedAt:           time.Now(),
					ParentPID:          proc.FindAgentAncestorPID(),
				}
				if isCursor && hookInput != nil {
					marker.PrimedAt = time.Time{} // completed by the successful hook parent
					marker.ParentPID = 0
				}
				if writeErr := WriteSessionMarker(marker); writeErr != nil {
					slog.Warn("failed to write session marker in degraded mode", "error", writeErr)
				}
			}

			// Distinguish "never logged in" from "token expired/refresh failed"
			// from "SAGEOX_TOKEN is set but unusable". The third case must NOT
			// advise `ox login`: an env token wins over any disk credential, so
			// the login would succeed and every command after it would fail the
			// same way, with nothing connecting the two.
			msg := fmt.Sprintf("Not logged in. Run 'ox login' to authenticate with %s.", endpointSlug)
			switch {
			case errors.Is(authErr, auth.ErrEnvTokenMalformed):
				msg = fmt.Sprintf("SAGEOX_TOKEN was refused for %s. %s", endpointSlug, malformedEnvTokenRemedy(projectEndpoint))
			case auth.EnvTokenIsTeamFamily(projectEndpoint):
				msg = "Authentication failed. " + auth.ReauthenticationRemedy(projectEndpoint)
			case authErr != nil:
				msg = fmt.Sprintf("Authentication expired. Run 'ox login' to authenticate with %s.", endpointSlug)
			}
			// claim local recording only when it started: a failed start
			// carries its own notice, and both at once contradict each other
			if sessionStat != nil && sessionStat.Suspended {
				msg += " " + suspendedRecordingNotice(agentID)
			} else if sessionStat != nil && sessionStat.Recording {
				msg += " Session recording is active locally — data will be uploaded after authentication."
			}
			output := agentPrimeOutput{
				Status:             "degraded",
				AgentID:            agentID,
				Session:            sessionStat,
				CurrentUserName:    currentUserName,
				CurrentUserAliases: currentUserAliases,
				CurrentUserKind:    currentUserKind,
				Message:            msg,
			}
			if sessionStat != nil && sessionStat.UserNotification != "" {
				output.UserNotification = sessionStat.UserNotification
				// --text prints UserNotices, not UserNotification: lift a
				// failed or skipped start there as the signed-in path does
				if !sessionStat.Recording {
					output.UserNotices = append(output.UserNotices, UserNotice{Type: "session-skipped", Message: sessionStat.UserNotification})
				}
			}
			return outputAgentPrime(cmd, textMode, reviewMode, output)
		}
	}

	// discover team context if configured
	phaseStart = time.Now()
	repoSlug := repoSlugFromRemoteOrDir(projectRoot)
	// The directory-name fallback is useful display context, but it is not an
	// authoritative identity for repos: filters. With no canonical origin, pass
	// an unknown slug so targeted rules stay out instead of being misclassified
	// against an unrelated local directory name.
	ruleRepoSlug, _ := repotools.RepoSlugFromRemote(projectRoot)
	teamCtx := discoverTeamContext(projectRoot, ruleRepoSlug)
	if teamCtx != nil {
		// A rule current in this agent's native rule root is omitted here; every
		// other rule retains its prime fallback. This is the exactly-once seam
		// between background projection and session-start delivery.
		teamCtx.TeamRules = teamrules.ForPrime(projectRoot, agentType, teamCtx.TeamRules)
	}

	// check team context staleness
	checkTeamContextStaleness(teamCtx, projectRoot)

	// load team instruction files (AGENTS.md / CLAUDE.md from team context root)
	var teamInstructions *TeamInstructions
	if teamCtx != nil {
		teamInstructions = loadTeamInstructions(teamCtx.Path, teamCtx.TeamName)
	}
	timing["team_context"] = time.Since(phaseStart).Milliseconds()

	// discover ledger for team session guidance (after team context so hint can include discussions path)
	phaseStart = time.Now()
	ledgerStatus := discoverLedger(teamCtx)

	// fetch the caller's bubbles from the KB API (the only source of bubble
	// rows under ox ADR-028) and build the KB envelope. The fetch
	// owns dedup and per-source error handling; failures don't fail prime —
	// at worst the KB array is empty and the deprecated mirrors carry the
	// session through.
	kbInfos, _ := buildPrimeKBEnvelope(cmd.Context(), projectRoot)
	kbGuidance := ""
	if len(kbInfos) > 0 {
		kbGuidance = prime.KBGuidanceText
	}

	// load project guidance from AGENTS.md
	projectGuidance := loadProjectGuidance(projectRoot, agentType)

	// build capture-prior guidance with current agent ID
	capturePrior := buildCapturePriorGuidance(agentID)

	// check auth status for attribution warning
	isLoggedIn, _ := auth.IsAuthCredentialValidForEndpoint(projectEndpoint)

	// check for .needs-doctor-agent marker
	needsDoctorAgent := doctor.NeedsDoctorAgent(projectRoot)
	var doctorHint string
	if needsDoctorAgent {
		doctorHint = "Run 'ox agent doctor' to finalize incomplete sessions" // quote command names in prose for scannability
	}

	// Surface scheduled agent tasks at prime — the universal delivery channel
	// (every adapter runs prime at session start). Best-effort and gated on the
	// queue existing so a read never materializes the directory.
	agentTasksReady := countReadyAgentTasks(projectRoot, agentType)

	// Surface plans with open human review feedback (the PULL discovery path) so
	// ANY new session learns feedback is waiting — independent of the push task,
	// which can miss (wrong agent type, queue write failed, unlinked plan).
	openPlanFeedback := countOpenPlanFeedback(projectRoot)

	// build intent-to-command guidance for agent consumption
	guidance := buildGuidance(agentID, projectRoot, teamCtx, ledgerStatus, agentType, len(kbInfos) > 0)
	timing["guidance_build"] = time.Since(phaseStart).Milliseconds()

	// register or update agent instance locally (bootstrap completes without cloud API)
	var inst *agentinstance.Instance
	var primeCallCount int

	// Try the re-prime path whenever we already have an agent_id from any
	// source — session marker, PID-based fallback, or SAGEOX_AGENT_ID env.
	// IncrementPrimeCallCount is the authoritative "is this agent already
	// registered?" check; it returns ErrInstanceNotFound iff the store has
	// no row for this agent_id, so using it here avoids duplicate inserts
	// when marker lookup missed but the agent_id already exists (#527/#529).
	if agentID != "" {
		updated, isExcessive, err := store.IncrementPrimeCallCount(agentID)
		if err == nil {
			inst = updated
			primeCallCount = updated.PrimeCallCount
			if isExcessive {
				trackPrimeExcessive(updated)
			}
			// agent_type freeze: a re-prime that claims a different agent_type
			// than the originally-registered one is almost always a bug
			// (typically #527's symlink-driven adapter mis-routing). Keep the
			// stored value; surface the mismatch as a warning + telemetry so
			// bad adapter configs become visible instead of silently rewriting
			// the session's identity mid-flight.
			//
			// Note on the AgentType == "" case: instances registered by earlier
			// ox versions may have an empty stored AgentType. We intentionally
			// do NOT treat this as a mismatch — upgrading an unknown type into
			// whatever the current prime claims would give silent identity
			// promotion, exactly what this freeze is designed to prevent.
			// The claimed type is used for this call's output / User-Agent but
			// telemetry (via trackInstanceStart below) keeps using inst.AgentType.
			if agentType != "" && updated.AgentType != "" && agentType != updated.AgentType {
				slog.Warn("prime: agent_type mismatch on re-prime; keeping stored value",
					"agent_id", agentID,
					"stored_agent_type", updated.AgentType,
					"claimed_agent_type", agentType)
				trackPrimeTypeMismatch(updated, agentType)
				// Honor the frozen type for the rest of this prime call,
				// including the outbound User-Agent — an earlier call at
				// the top of runAgentPrime primed the UA with the claimed
				// (wrong) value before we knew about the conflict. Re-apply
				// the authoritative stored type so any API calls this prime
				// makes from here on carry the correct identity.
				agentType = updated.AgentType
				useragent.SetAgentType(agentType)
			}
		} else if !errors.Is(err, agentinstance.ErrInstanceNotFound) {
			return fmt.Errorf("failed to update instance: %w", err)
		}
	}

	if inst == nil {
		// fresh prime: no prior instance for this agent_id. Create new.
		serverSessionID := auth.NewServerSessionID()
		inst = &agentinstance.Instance{
			AgentID:         agentID,
			ServerSessionID: serverSessionID,
			CreatedAt:       time.Now(),
			ExpiresAt:       time.Now().Add(24 * time.Hour),
			AgentType:       agentType,
			AgentVer:        agentVer,
			Model:           model,
			ParentPID:       proc.FindAgentAncestorPID(),
			ParentAgentID:   parentAgentID,
			PrimeCallCount:  1,
		}
		// another prime of this coworker may have registered it since the
		// lookup above (the ox-bridge plugin and the model, sageox/ox#2247)
		stored, _, err := store.AddOrReprime(inst)
		if err != nil {
			return fmt.Errorf("failed to store instance: %w", err)
		}
		inst = stored
		primeCallCount = stored.PrimeCallCount
	}
	trackInstanceStart(inst)

	// Compact re-prime tier (bd ox-32f6): a routine re-invocation of `ox
	// agent prime` within the SAME context window the agent already primed
	// in this session gets the compact delta instead of the full preamble.
	// hookSource is "" for a direct re-invocation with no piped hook stdin
	// (e.g. the CLAUDE.md BLOCKING instruction) — correctly not a force
	// signal, since that IS the redundant same-window case this tier
	// targets. A genuine SessionStart(source=clear|compact) hook
	// re-invocation, or the agent's first prime for this identity
	// (primeCallCount==1, set above), always yields compactReprime=false
	// (full preamble). See prime.ShouldCompactReprime for the full
	// belt-and-suspenders rationale.
	//
	// Compact additionally requires proof that THIS native session already
	// received a full prime through its hook. primeCallCount counts invocations
	// per shared agent identity, not deliveries: a bare prime piped through
	// head, or a second Claude Code session under the same parent process, would
	// otherwise be told "you were already primed" and never see team knowledge.
	fullPrimeDelivered := existingMarker != nil && markerIsThisSession && existingMarker.FullPrimeViaHook
	compactReprime := fullPrimeDelivered && prime.ShouldCompactReprimeForEvent(primeCallCount, hookEventName, hookSource)

	contentWithAttribution := withAttributionGuidance("", isLoggedIn, attribution)

	output := agentPrimeOutput{
		Status:             "fresh",
		AgentID:            agentID,
		WithheldTeamSkills: withheldTeamSkills,
		Guidance:           guidance,
		SessionID:          inst.ServerSessionID,
		AgentType:          agentType,
		AgentSupported:     isAgentSupported(agentType),
		SupportNotice:      getAgentSupportNotice(agentType),
		Content:            contentWithAttribution,
		TokenEstimate:      tokens.EstimateTokens(contentWithAttribution),
		ContentLength:      len(contentWithAttribution),
		Attribution:        attribution,
		PlanFooter:         config.DefaultPlanFooterAttribution(),
		ProjectGuidance:    projectGuidance,
		TeamInstructions:   teamInstructions,
		CapturePrior:       capturePrior,
		Session:            sessionStat,
		KB:                 kbInfos,
		KBGuidance:         kbGuidance,
		Ledger:             ledgerStatus,
		TeamContext:        teamCtx,
		PrimeCallCount:     primeCallCount,
		CompactReprime:     compactReprime,
		NeedsDoctorAgent:   needsDoctorAgent,
		DoctorHint:         doctorHint,
		AgentTasksReady:    agentTasksReady,
		OpenPlanFeedback:   openPlanFeedback,
		HooksInstalled:     hooksInstalled,
		CurrentUserName:    currentUserName,
		CurrentUserAliases: currentUserAliases,
		CurrentUserKind:    currentUserKind,
	}

	// Hook cap: Claude Code injects at most claudeHookOutputCap characters
	// of hook output; anything longer is persisted to a file and the model
	// sees a 2 KB preview. Only hook-driven primes (stdin carried the hook
	// payload) are capped — a prime the agent ran itself lands in a tool
	// result with its own, larger limit. Other hosts are not known to cap.
	if hookInput != nil && canonicalAgentType(agentType) == string(agentx.AgentTypeClaudeCode) {
		output.HookOutputBudget = primeHookBudget
		output.HookFullBundlePath = primeFullBundlePath(agentID)
	}

	// MCP routing hint: emit the cloud MCP endpoint + suggested tools
	// unconditionally — the cloud MCP server is a valid context source
	// on a dev laptop too, it just isn't preferred there. The hint
	// builder flips Active=true / Recommendation only when the runtime
	// cannot satisfy context queries locally (no persistent disk OR no
	// daemon). See cmd/ox/agent_prime_ephemeral_hint.go.
	output.EphemeralHint = buildEphemeralHint(teamCtx, projectRoot)

	// populate cumulative context stats from daemon (best-effort).
	// read BEFORE sending this command's heartbeat — intentional: these report
	// "consumed so far", not including the prime output about to be emitted.
	// heartbeats are async fire-and-forget, so ordering wouldn't be guaranteed anyway.
	if daemonClient := daemon.TryConnect(); daemonClient != nil {
		if instances, err := daemonClient.Instances(); err == nil {
			for _, di := range instances {
				if di.AgentID == agentID {
					output.CumulativeContextTokens = di.CumulativeContextTokens
					output.CumulativeContextTokensBySource = di.CumulativeContextTokensBySource
					output.CommandCount = di.CommandCount
					// Per-bubble Tokens sourced from THIS agent's instance only —
					// previously we rolled CumulativeContextTokensByKBType across
					// every Instance on the machine, which over-attributed to the
					// current agent when sibling sessions were running.
					output.KB = enrichKBTokensFromInstance(output.KB, di.CumulativeContextTokensByKBType)
					break
				}
			}
		}
	}

	// populate excessive prime notice if applicable
	if inst.IsPrimeExcessive() {
		output.PrimeExcessiveNotice = fmt.Sprintf(
			"Prime called %d times (threshold: %d). This may indicate context compaction issues or agent misconfiguration. Each prime injects ~%d bytes into your context window.",
			primeCallCount, agentinstance.ExcessivePrimeThreshold, output.ContentLength)
	}

	// populate session URL if recording, gated on the session-attribution
	// toggle so attribution.session: "" disables every session-link surface
	// (commit trailer, prime URL, PR directive) consistently
	// for subagents: use parent session URL so PRs/commits link to the main session
	if output.Session != nil && output.Session.Recording {
		if projCfg, cfgErr := config.LoadProjectConfig(projectRoot); cfgErr == nil {
			lookupAgentID := agentID
			if parentAgentID != "" {
				lookupAgentID = parentAgentID
			}
			state, _ := session.LoadRecordingStateForAgent(projectRoot, lookupAgentID)
			if state == nil && parentAgentID != "" {
				// parent session not found; fall back to own session
				state, _ = session.LoadRecordingStateForAgent(projectRoot, agentID)
			}
			if state != nil && (state.LifecycleRegistrationState == "pending" || state.LifecycleRegistrationState == "deferred") {
				// Prime is the first reliable post-start interaction for many
				// short-lived CLI invocations. Retrying here makes an expired or
				// offline start recover without ever blocking the local recorder.
				// "deferred" means start-time registration was withheld until a
				// user turn existed; a re-prime after compaction/clear is exactly
				// when that turn has since landed, so registration fires here too.
				notifySessionStartedAsync(projectRoot, state)
			}
			output.Session.SessionURL, output.Session.PRDirective = sessionLinkOutputs(projectRoot, projCfg, state, attribution.Session)
		}
	}

	// emit provided context-trace events (best-effort, never blocks prime)
	if teamCtx != nil || teamInstructions != nil {
		var traceDir string
		if sessionStat != nil && sessionStat.Recording {
			if recordingState, stateErr := session.LoadRecordingStateForAgent(projectRoot, agentID); stateErr == nil && recordingState != nil {
				traceDir = recordingState.SessionPath
			}
		}
		// fallback: write to .sageox/cache/context-trace/ when not recording
		if traceDir == "" {
			traceDir = filepath.Join(projectRoot, ".sageox", "cache", "context-trace")
			_ = os.MkdirAll(traceDir, 0o755)
		}
		emitProvidedContextTrace(traceDir, teamCtx, teamInstructions)
	}

	// always-present disambiguation of knowledge sources
	// quote command names in prose for scannability
	output.Important = "SageOx has two SEPARATE knowledge sources. " +
		"(1) TEAM CONTEXT: team-wide meetings, architecture decisions, and conventions shared across ALL repos. Read with: 'ox agent team-ctx'. " +
		"(2) SESSIONS/LEDGER: repo-specific archive of prior AI coworker coding sessions for THIS repo only. Browse with: 'ox session list'. " +
		"These are unrelated — sessions are NOT discussions, and the ledger is NOT team context."

	// discover other team contexts (non-primary)
	primaryTeamID := ""
	if teamCtx != nil {
		primaryTeamID = teamCtx.TeamID
	} else if projCfg, _ := config.LoadProjectConfig(projectRoot); projCfg != nil {
		primaryTeamID = projCfg.TeamID
	}
	output.OtherTeams = discoverOtherTeamContexts(projectRoot, primaryTeamID)

	// update Important text when multiple teams are available
	totalTeams := 1 // primary
	if output.OtherTeams != nil {
		totalTeams += len(output.OtherTeams.Teams)
	}
	if totalTeams > 1 {
		output.Important = fmt.Sprintf("SageOx has two SEPARATE knowledge sources. "+
			"(1) TEAM CONTEXT: team-wide meetings, architecture decisions, and conventions shared across ALL repos. "+
			"You have access to %d team contexts. Read with: 'ox agent team-ctx [slug]'. "+
			"(2) SESSIONS/LEDGER: repo-specific archive of prior AI coworker coding sessions for THIS repo only. "+
			"Browse with: 'ox session list'. "+
			"These are unrelated — sessions are NOT discussions, and the ledger is NOT team context.", totalTeams)
	}

	// set team context status hint for agents when team context hasn't synced yet
	if output.TeamContext == nil {
		// check if we have a team ID configured (team context expected but not yet synced)
		projCfg, _ := config.LoadProjectConfig(projectRoot)
		if projCfg != nil && projCfg.TeamID != "" {
			output.TeamContextStatus = "syncing"
		}
	}

	// murmur directive — when to publish WIP, or not to
	output.MurmurDirective = murmurDirective(projectRoot, agentID)

	// orchestrator directive — Buzz (block/buzz) spawns the agent through its
	// buzz-acp ACP harness, which does not fire the lifecycle hooks SageOx uses
	// to PUSH whispers into a turn. So under Buzz the agent must PULL them, and
	// publish its own status, by hand. Gated on the detected orchestrator; a
	// clean no-op for every other environment.
	if useragent.OrchestratorType() == string(agentx.AgentTypeBuzz) {
		output.OrchestratorDirective = "Running under Buzz (buzz-acp): SageOx push-whispers rely on agent lifecycle hooks that Buzz does not fire, so teammates' signals will NOT arrive automatically here. Stay in sync by hand:\n" +
			fmt.Sprintf("  • Pull teammates' murmurs yourself — run `ox agent %s whisper` periodically (e.g. every ~20 tool calls)\n", agentID)
		// opted-out sessions still pull signals, but are not asked to publish
		if config.MurmuringEnabled(projectRoot) {
			output.OrchestratorDirective += "  • Publish your own WIP so teammates see it — ox murmur --topic=wip \"concise description (≤500 bytes)\""
		}
	}

	// build pre-assembled notification for JSON-consuming agents.
	// this duplicates the logic in outputAgentPrimeText so JSON consumers
	// don't have to assemble the notification from individual fields.
	var notifParts []string
	if output.TeamContext != nil {
		teamName := output.TeamContext.TeamName
		if teamName == "" {
			teamName = output.TeamContext.TeamID
		}
		if output.TeamContext.HasAgentContext {
			notifParts = append(notifParts, fmt.Sprintf("Team context: %s (synced — team-wide meetings/decisions)", teamName))
		} else {
			notifParts = append(notifParts, fmt.Sprintf("Team context: %s (synced — team-wide)", teamName))
		}
	} else if output.TeamContextStatus != "" {
		notifParts = append(notifParts, "Team context: "+output.TeamContextStatus)
	}
	if output.Session != nil && output.Session.Suspended {
		notifParts = append(notifParts, strings.TrimSuffix(suspendedRecordingNotice(agentID), "."))
	} else if output.Session != nil && output.Session.Recording {
		notifParts = append(notifParts, "Session recording: active — discussions may be shared with teammates")
	} else if recordingStartFailed(output.Session) {
		// never "available" right after a failed start: the coworker relays
		// this line, and "available" reads as "nothing went wrong"
		notifParts = append(notifParts, "Session recording: failed to start")
	} else {
		notifParts = append(notifParts, "Session recording: available (ox agent session start)")
	}
	if len(notifParts) > 0 {
		output.UserNotification = "This session is enhanced by team context via SageOx. " + strings.Join(notifParts, ". ") + "."
	}
	if codexNote := codexLifecycleNotification(agentType); codexNote != "" {
		if output.UserNotification != "" {
			output.UserNotification += " " + codexNote
		} else {
			output.UserNotification = codexNote
		}
	}

	// ADR-020: surface the paused-parent subagent skip notice at the top level.
	// startSessionRecording returns a sessionStatus with UserNotification set
	// when a subagent's parent was paused; without this, the message lives only
	// in the nested Session struct and the top-level prime output derives its
	// "Session recording" hint from Session.Recording alone, so the agent ends
	// up advertising "Session recording: available (ox agent session start)" while
	// the recording was just intentionally skipped. Lift the message into the
	// canonical UserNotices channel so both --json and --text consumers see it.
	if sessionStat != nil && !sessionStat.Recording && sessionStat.UserNotification != "" {
		output.UserNotices = append(output.UserNotices, UserNotice{
			Type:    "session-skipped",
			Message: sessionStat.UserNotification,
		})
		if output.UserNotification == "" {
			output.UserNotification = sessionStat.UserNotification
		} else {
			output.UserNotification = sessionStat.UserNotification + " " + output.UserNotification
		}
	}

	// Held-back sessions wait for the person's review (sageox/ox#2083). Prime
	// says so every time it runs while any remain, and goes quiet once none do.
	if notice := heldSessionsReminder(projectRoot); notice != "" {
		output.UserNotices = append(output.UserNotices, UserNotice{
			Type:    "held-sessions",
			Message: notice,
		})
	}

	// ADR-019: /clear is a session boundary. When this prime invocation follows
	// a /clear that finalized a prior session, surface the transition to the
	// user. The stopSessionForClear handoff is via OX_CLEAR_PRIOR_SESSION env.
	if clearInfo := parseClearNoticeEnv(); clearInfo != nil {
		recordingOn := output.Session != nil && output.Session.Recording
		notice := renderClearNotice(clearInfo, agentID, recordingOn)
		if notice != "" {
			output.UserNotices = append(output.UserNotices, UserNotice{
				Type:    "clear-boundary",
				Message: notice,
			})
			// also prepend to the pre-assembled UserNotification so JSON
			// consumers without UserNotices support still see it.
			if output.UserNotification == "" {
				output.UserNotification = notice
			} else {
				output.UserNotification = notice + " " + output.UserNotification
			}
		}
	}

	if hooksInstalled {
		output.HooksRestartNotice = "SageOx hooks were just installed. Tell the user to exit this session and start a new one so the hooks take effect."
		output.UserNotices = append(output.UserNotices, UserNotice{
			Type:    "restart",
			Message: "SageOx hooks were just installed. Exit this session and start a new one so the hooks take effect.",
		})
	}

	// Check for version updates from the daemon cache (pure file read, ~0ms).
	//
	// UpdateAvailable/LatestVersion are DATA — always present, because anything
	// parsing prime's output asked for them. UpdateHint and the UserNotices
	// entry are the NOTICE: they instruct the AI coworker to raise the upgrade
	// with the human out loud, so they go through the same ledger that caps the
	// terminal tiers. Prime is where the calm tier lands when stderr belongs to
	// an agent, so it carries the fact once per release line per day instead of
	// on every prime.
	if vResult := checkVersionFromCache(); vResult != nil {
		output.UpdateAvailable = true
		output.LatestVersion = vResult.LatestVersion

		now := time.Now()
		if line, due := updateNoticeDue(now); due {
			output.UpdateHint = fmt.Sprintf(
				"ox v%s -> v%s is available. Offer to run 'ox upgrade' for the coworker — "+
					"it upgrades in place for Homebrew, go install, and direct (install.sh) installs.",
				vResult.CurrentVersion, vResult.LatestVersion,
			)
			output.UserNotices = append(output.UserNotices, UserNotice{
				Type:    "upgrade",
				Message: output.UpdateHint,
			})
			updatenotice.RecordNotified(line, now)
		}
	}

	// add support notice to user notices if present
	if output.SupportNotice != "" {
		output.UserNotices = append(output.UserNotices, UserNotice{
			Type:    "support",
			Message: output.SupportNotice,
		})
	}

	// write session marker for idempotent behavior (graceful failure)
	if agentSessionID != "" {
		marker := &SessionMarker{
			AgentID:            agentID,
			SessionID:          inst.ServerSessionID,
			RecordingSessionID: recordingSessionID,
			AgentSessionID:     agentSessionID,
			PrimedAt:           time.Now(),
			ParentPID:          proc.FindAgentAncestorPID(),
			FullPrimeViaHook:   fullPrimeDelivered || (hookInput != nil && !compactReprime),
		}
		if isCursor && hookInput != nil {
			marker.PrimedAt = time.Time{} // completed by the successful hook parent
			marker.ParentPID = 0
		}
		if err := WriteSessionMarker(marker); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to write session marker: %v\n", err)
		}
	}

	// always write SAGEOX_AGENT_ID to the env file so /clear in Claude Code
	// picks up the new agent ID rather than inheriting a stale one from the
	// previous session (CLAUDE_ENV_FILE persists across /clear)
	{
		envVars := map[string]string{
			"SAGEOX_AGENT_ID":   agentID,
			"SAGEOX_SESSION_ID": inst.ServerSessionID,
		}
		if agentType != "" {
			envVars["AGENT_ENV"] = agentType
		}
		if agentVer != "" {
			envVars["AGENT_VERSION"] = agentVer
		}
		_ = WriteToAgentEnvFile(envVars)
	}

	// append code search tip to AgentTip based on index availability
	// (repoSlug already computed above for team-rules discovery)
	codeDBDir := resolveCodeDBDir(projectRoot)
	if _, statErr := os.Stat(codeDBDir); statErr == nil {
		output.CodeDBAvailable = true
		teamLabel := ""
		if teamCtx != nil {
			tn := teamCtx.TeamName
			if tn == "" {
				tn = teamCtx.TeamID
			}
			teamLabel = tn + " "
		}
		output.CodeSearchTip = fmt.Sprintf("'ox code search' is indexed for %s — DSL filters (type:symbol, calls:, calledby:, type:pr, type:comment, before:/after:) unlock things grep cannot do. Use 'ox query' for %steam context (discussions) and ledger session recordings.", repoSlug, teamLabel)
	} else {
		output.CodeSearchTip = fmt.Sprintf("Run 'ox code index' to enable CodeDB (symbols, resolved call graph, diffs, git history, indexed PRs/issues/comments) for %s.", repoSlug)
	}

	output.ElapsedMs = time.Since(primeStart).Milliseconds()
	output.Timing = timing

	// A capped hook prime reaches the model as a trimmed preview with sections
	// deferred to a file, so it must not license a later compact prime. The
	// marker above optimistically records delivery; revoke it unless the output
	// path confirms the full prime went out untrimmed.
	var emitted bytes.Buffer
	revokeCandidate := agentSessionID != "" && hookInput != nil && output.HookOutputBudget > 0
	if revokeCandidate {
		origOut := cmd.OutOrStdout()
		cmd.SetOut(io.MultiWriter(origOut, &emitted))
		defer cmd.SetOut(origOut)
	}

	err = outputAgentPrime(cmd, textMode, reviewMode, output)

	if revokeCandidate && (err != nil || strings.Contains(emitted.String(), hookCapDeferredOpen)) {
		_, revokeErr := UpdateSessionMarker(agentSessionID, func(m *SessionMarker) error {
			m.FullPrimeViaHook = false
			return nil
		})
		if revokeErr != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to update session marker: %v\n", revokeErr)
		}
	}

	// Emit PAT expiry warning to stderr (post-output so structured stdout is
	// never polluted). Internally skipped in ephemeral mode and when stderr
	// isn't a TTY — so cloud agents and JSON-only consumers never see it.
	_ = auth.CheckAndWarnExpiry(cmd.Context(), projectEndpoint, os.Stderr)

	// eagerly create whisper.db if not yet present (daemon may take time to start)
	if projCfg, cfgErr := config.LoadProjectConfig(projectRoot); cfgErr == nil && projCfg != nil {
		repoID := projCfg.RepoID
		ep := endpoint.GetForProject(projectRoot)
		if repoID != "" && ep != "" {
			whisperDir := paths.WhisperDBDir(repoID, ep)
			if whisperDir != "" {
				whisperDBPath := filepath.Join(whisperDir, "whisper.db")
				if _, statErr := os.Stat(whisperDBPath); os.IsNotExist(statErr) {
					_ = os.MkdirAll(whisperDir, 0o755)
					if ws, wsErr := whisperstore.Open(whisperDBPath); wsErr == nil {
						ws.Close()
					}
				}
			}
		}
	}

	// Start daemon if not already running.
	// Daemon self-exits via inactivity timeout when heartbeats stop.
	// Runs after output so agent gets its bootstrap response immediately.
	if config.IsInitialized(projectRoot) {
		_ = daemon.EnsureDaemonAttached()
	}

	return err
}

// hookCapDeferredOpen is the start of the pointer fitPrimeToHookCap appends when
// it trims a hook prime; its presence in emitted output means the model got a
// partial prime.
const hookCapDeferredOpen = `<deferred path="`

// resolveAgentIDFromStates returns envID if it matches an alive recording, otherwise "".
// Intentionally does not fall back to a sole active recording: two concurrent Claude Code
// sessions in different worktrees must not collide on agent_id (#528).
func resolveAgentIDFromStates(states []*session.RecordingState, envID string) string {
	if envID == "" {
		return ""
	}
	if hasAliveRecordingForID(states, envID) {
		slog.Debug("prime: reusing agent ID from SAGEOX_AGENT_ID env", "agent_id", envID)
		return envID
	}
	return ""
}

// launchedByAnotherAgent reports whether an inherited SAGEOX_AGENT_ID names a
// different, still-recording agent process: this agent was launched from that
// one's shell, so it is that session's child, not the same AI coworker. It is
// false whenever the processes cannot be told apart (no native session id of
// its own, or a PID unknown on either side), which keeps the /clear and
// repeat-prime reuse that the variable exists for.
func launchedByAnotherAgent(states []*session.RecordingState, envID, agentSessionID string, agentPID int) bool {
	if envID == "" || agentSessionID == "" || agentPID <= 0 {
		return false
	}
	for _, s := range states {
		if s.AgentID == envID && s.IsAgentAlive() {
			return s.ParentPID > 0 && s.ParentPID != agentPID
		}
	}
	return false
}

// inheritedParent is what an agent inherits from the agent whose shell
// launched it (SAGEOX_AGENT_ID), read in one look at the recording states.
type inheritedParent struct {
	// AgentID, SessionID and SessionPath name the parent's recording as it was
	// when the parent was chosen. Recording startup uses them as captured and
	// never reloads them: by then the parent may have ended, or /clear may have
	// replaced its recording.
	AgentID     string
	SessionID   string
	SessionPath string
	// PausedLauncher is set when the launching agent records nothing because a
	// pause reached it from its own launcher (an inherited pause whose agent
	// process still runs), so the pause reaches this agent too.
	PausedLauncher string
	// PauseAnchor is what a pause reaching this agent lasts for, as the
	// launcher passes it on (session.LaunchedPauseAnchor).
	PauseAnchor session.PauseAnchor
}

// inheritedParentOf is what agentID inherits from the agent whose shell
// launched its process: that agent's recording, when SAGEOX_AGENT_ID names
// another agent that is still recording, or a pause it still holds. A stale
// value from an unrelated, ended session names nothing (#528).
func inheritedParentOf(projectRoot, agentID, agentType, nativeID string) inheritedParent {
	launcher := os.Getenv("SAGEOX_AGENT_ID")
	if launcher == "" || launcher == agentID {
		return inheritedParent{}
	}
	if states, err := session.LoadLocalRecordingStates(projectRoot); err == nil {
		for _, s := range states {
			// a recording kept only for recovery to drain its tail is not the
			// launcher's: its live one, beside it, is
			if s.AgentID == launcher && s.IsAgentAlive() && !s.OwesTailToRecovery() {
				// Two Codex chats hosted by one app-server are siblings.
				// A separate launcher process still passes on its pause.
				if agentType == "codex" && s.AdapterName == "codex" && nativeID != "" &&
					s.AgentSessionID != "" && s.AgentSessionID != nativeID && s.ParentPID == agentProcessPID() {
					return inheritedParent{}
				}
				return inheritedParent{AgentID: launcher, SessionID: s.SessionID, SessionPath: s.SessionPath,
					PauseAnchor: session.LaunchedPauseAnchor(projectRoot, launcher, s.ParentPID)}
			}
		}
	}
	// No recording: the launcher may be a paused agent's skipped child, whose
	// pause holds while the root recording a person paused still is (or, for a
	// marker naming no root, while a process up the chain runs). This
	// process's own PID is never its anchor.
	if session.InheritedPauseHeld(projectRoot, launcher, agentProcessPID()) {
		return inheritedParent{PausedLauncher: launcher, PauseAnchor: session.LaunchedPauseAnchor(projectRoot, launcher, 0)}
	}
	// A person-paused launcher whose recording /clear has just removed still
	// runs: it is a live paused root, so this agent is paused too.
	if root, ok := session.PausedRootAnchor(projectRoot, launcher); ok {
		return inheritedParent{PausedLauncher: launcher, PauseAnchor: session.LaunchedPauseAnchorFrom(projectRoot, launcher, root)}
	}
	return inheritedParent{}
}

// parentRecordingPaused reports whether the parent's recording is paused: its
// pause marker, or an in-flight pause that has no marker yet (defensive).
func parentRecordingPaused(projectRoot, parentAgentID string) bool {
	if _, _, paused := session.PeekExplicitPause(projectRoot, parentAgentID); paused {
		return true
	}
	parentState, _ := session.LoadRecordingStateForAgent(projectRoot, parentAgentID)
	return parentState != nil && parentState.SuspendedAt != nil
}

// agentProcessPID is the long-lived coding-agent process this ox runs under.
// Hooks run inside a transient shell, so os.Getppid() names a shell that dies
// right after the hook; the hook passes the agent's PID in OX_PARENT_PID, and a
// direct invocation walks the process tree itself.
func agentProcessPID() int {
	if envPID := os.Getenv("OX_PARENT_PID"); envPID != "" {
		if parsed, err := strconv.Atoi(envPID); err == nil && parsed > 0 {
			return parsed
		}
	}
	return proc.FindAgentAncestorPID()
}

// hasAliveRecordingForID reports whether agentID corresponds to a currently-alive
// recording in states. Used by callers that need to distinguish a real, live
// agent reference from a stale SAGEOX_AGENT_ID left over in the environment.
func hasAliveRecordingForID(states []*session.RecordingState, agentID string) bool {
	if agentID == "" {
		return false
	}
	for _, s := range states {
		if s.AgentID == agentID && s.IsAgentAlive() {
			return true
		}
	}
	return false
}

// loadResolvedAttributionFor loads and merges attribution from the user config
// and projectRoot's project config. Project config takes precedence over user
// config, which takes precedence over defaults.
//
// It takes the project the caller already resolved rather than finding one from
// the working directory: that is another repo when OX_PROJECT_ROOT selects one,
// so a gate decided for projectRoot must read projectRoot's setting.
func loadResolvedAttributionFor(projectRoot string) config.ResolvedAttribution {
	// load project config (ignore errors, use defaults)
	projectCfg, _ := config.LoadProjectConfig(projectRoot)

	// load user config (ignore errors, use defaults)
	userCfg, _ := config.LoadUserConfig()
	var userAttr *config.Attribution
	if userCfg != nil {
		userAttr = userCfg.Attribution
	}

	var projectAttr *config.Attribution
	if projectCfg != nil {
		projectAttr = projectCfg.Attribution
	}

	return config.MergeAttribution(projectAttr, userAttr)
}

// loadProjectGuidance is intentionally a no-op.
// The project's AGENTS.md / CLAUDE.md are already loaded natively by AI coding tools
// (Claude Code reads CLAUDE.md, Codex reads AGENTS.md, etc.), so ox agent prime
// must NOT re-inject them — that would waste tokens on duplicate content.
// Only team-context-level instructions (loaded via loadTeamInstructions) are emitted.
func loadProjectGuidance(projectRoot string, agentType string) *ProjectGuidance {
	return nil // project guidance loaded natively by the AI tool, not by prime
}

// isAutoGeneratedAgentsMD returns true if the content is the auto-generated
// boilerplate from CreateAgentsMD(), not team-authored instructions.
func isAutoGeneratedAgentsMD(content string) bool {
	return strings.Contains(content, "*Generated by SageOx CLI")
}

// loadTeamInstructions loads AGENTS.md and/or CLAUDE.md from the team context root.
// Returns nil if no instruction files exist (or AGENTS.md is only auto-generated boilerplate).
func loadTeamInstructions(teamCtxPath, teamName string) *TeamInstructions {
	if teamCtxPath == "" {
		return nil
	}

	var parts []string
	var files []string

	// check AGENTS.md (skip auto-generated boilerplate)
	agentsPath := filepath.Join(teamCtxPath, "AGENTS.md")
	if data, err := os.ReadFile(agentsPath); err == nil {
		content := string(data)
		if !isAutoGeneratedAgentsMD(content) {
			parts = append(parts, content)
			files = append(files, "AGENTS.md")
		}
	}

	// check CLAUDE.md (no auto-generated version exists)
	claudePath := filepath.Join(teamCtxPath, "CLAUDE.md")
	if data, err := os.ReadFile(claudePath); err == nil {
		parts = append(parts, string(data))
		files = append(files, "CLAUDE.md")
	}

	if len(parts) == 0 {
		return nil
	}

	combined := strings.Join(parts, "\n\n---\n\n")
	source := strings.Join(files, " + ")

	return &TeamInstructions{
		Source:   source,
		Content:  combined,
		TeamName: teamName,
		Size:     len(combined),
		Tokens:   tokens.EstimateTokens(combined),
		Files:    files,
	}
}

// buildCapturePriorGuidance delegates to prime.BuildCapturePriorGuidance.
func buildCapturePriorGuidance(agentID string) *capturePriorGuidance {
	return prime.BuildCapturePriorGuidance(agentID)
}

// buildGuidance constructs state-aware command guidance for agent consumption.
// Performs I/O (os.Stat, exec.Command) to resolve repo slug and code DB availability,
// then delegates to pure prime.BuildGuidance.
func buildGuidance(agentID, projectRoot string, teamCtx *teamContextInfo, ledgerStatus *ledgerInfo, agentType string, hasKB bool) *agentGuidance {
	repoSlug := repoSlugFromRemoteOrDir(projectRoot)
	codeDBDir := resolveCodeDBDir(projectRoot)
	_, statErr := os.Stat(codeDBDir)

	return prime.BuildGuidance(prime.GuidanceParams{
		AgentID:          agentID,
		RepoSlug:         repoSlug,
		TeamCtx:          teamCtx,
		Ledger:           ledgerStatus,
		CodeDBExists:     statErr == nil,
		MurmuringEnabled: config.MurmuringEnabled(projectRoot),
		BulletinEnabled:  flags.Get().BulletinEnabled,
		AgentType:        agentType,
		HasKB:            hasKB,
	})
}

// repoSlugFromRemoteOrDir extracts "owner/repo" from git remote origin URL,
// falling back to the directory name if the remote is unavailable.
// Examples: "sageox/ox", "my-project"
// offline-safe: falls back to directory name for local-only repos
//
// The implementation moved to repotools so the skill reconciler resolves the
// slug the same way prime does — both feed it to the same `repos:` frontmatter
// filter, and a second implementation would let a team document apply to rules
// but not to skills.
func repoSlugFromRemoteOrDir(projectRoot string) string {
	return repotools.RepoSlug(projectRoot)
}

// Conductor may have all six Codex hooks installed without ever invoking
// them. Tail only the identified thread, never a sibling.
func conductorCodexThread(agentType, nativeID string) bool {
	return agentType == "codex" && nativeID != "" && detectOrchestrator() == string(agentx.AgentTypeConductor)
}

// sessionWatchMode chooses between hook capture and the daemon watcher.
func sessionWatchMode(agentType, nativeID string) string {
	if conductorCodexThread(agentType, nativeID) {
		return "tail"
	}
	if canonicalAgentType(agentType) == string(agentx.AgentTypeCursor) {
		// Cursor's hook channels deliver model context, while daemon polling owns
		// JSONL capture and final drains.
		return "tail"
	}
	if canonicalAgentType(agentType) == string(agentx.AgentTypeAmp) {
		// Amp sends ox no hooks while a thread runs. HasHooks below only says
		// the ox-bridge plugin is installed, and that plugin writes a sidecar
		// for the daemon to follow.
		return "tail"
	}
	agent := GetAgent(agentType)
	if agent == nil {
		return "hook"
	}
	if !agent.SupportsHooks() || (!agent.HasHooks(false) && !agent.HasHooks(true)) {
		return "tail"
	}
	return "hook"
}

// recordingSessionIDFromMarker returns the prior durable recording identity
// carried by a native coding-agent session marker. Marker files are local,
// long-lived inputs, so only a structurally valid ses_ ID is trusted.
func recordingSessionIDFromMarker(marker *SessionMarker) string {
	if marker == nil || !sessionid.IsValidSessionID(marker.RecordingSessionID) {
		return ""
	}
	return marker.RecordingSessionID
}

// recordingSessionIDForMarker prefers the active recording's identity and
// otherwise preserves the prior valid identity. The fallback matters when a
// resume cannot start recording immediately (for example, before its ledger
// clone arrives): a later prime can still establish the continuation link.
func recordingSessionIDForMarker(projectRoot, agentID, prior string) string {
	if state, err := session.LoadRecordingStateForAgent(projectRoot, agentID); err == nil && state != nil && sessionid.IsValidSessionID(state.SessionID) {
		return state.SessionID
	}
	if sessionid.IsValidSessionID(prior) {
		return prior
	}
	return ""
}

func startSessionRecording(projectRoot, agentID, agentType string, parent inheritedParent, continuedFromSessionID, agentSessionID string, cursorBoundaries ...*CursorSourceBoundary) *sessionStatus {
	if canonicalAgentType(agentType) == string(agentx.AgentTypeAmp) && agentSessionID != "" {
		// Two primes of one thread check for a live recording and start one
		// in turn, so the second finds the first's (sageox/ox#2247).
		var status *sessionStatus
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := fileutil.WithFileLock(ctx, markerPath(agentSessionID)+".recording-start", func() error {
			status = startSessionRecordingUnlocked(projectRoot, agentID, agentType, parent, continuedFromSessionID, agentSessionID, nil, cursorBoundaries...)
			// Finding an existing recording does not claim a prompt queued
			// behind its idle stop. Only the new recording owns that line.
			if status != nil && (status.AutoStarted || status.Declined) {
				clearAmpPromptBoundary(projectRoot, agentID, agentSessionID)
			}
			return nil
		})
		if err != nil {
			slog.Warn("amp recording start lock unavailable", "agent_id", agentID, "error", err)
			return nil
		}
		return status
	}
	if canonicalAgentType(agentType) != "cursor" {
		return startSessionRecordingUnlocked(projectRoot, agentID, agentType, parent, continuedFromSessionID, agentSessionID, nil, cursorBoundaries...)
	}
	if agentSessionID == "" {
		return startSessionRecordingUnlocked(projectRoot, agentID, agentType, parent, continuedFromSessionID, agentSessionID, nil, cursorBoundaries...)
	}
	return startCursorSessionRecording(projectRoot, agentID, agentType, parent, continuedFromSessionID, agentSessionID, nil, cursorBoundaries...)
}

type cursorRecordingStartup struct {
	username         string
	branch           string
	ledgerExists     bool
	preparedIdentity *session.PreparedRecordingIdentity
	writeHeader      func(string, *session.RecordingState) error
	startedState     *session.RecordingState
	watchState       *session.RecordingState
	// A successful header is the last fallible step before marker publication.
	// Preserve its identity when a later save error may leave a visible marker.
	publicationCandidate *session.RecordingState
	publicationErr       error
}

func startCursorSessionRecording(projectRoot, agentID, agentType string, parent inheritedParent, continuedFromSessionID, agentSessionID string, writeHeader func(string, *session.RecordingState) error, cursorBoundaries ...*CursorSourceBoundary) *sessionStatus {
	// These best-effort metadata lookups can run Git commands. Resolve them
	// before taking prompt admission's lock; only local publication belongs in
	// that transaction. Header injection is per-call for publication tests.
	preparedIdentity, err := session.PrepareRecordingIdentity(projectRoot)
	if err != nil {
		slog.Warn("Cursor recording startup deferred", "error", err)
		return nil
	}
	attribution := identity.ResolveAttribution(endpoint.GetForProject(projectRoot), config.GetDisplayName())
	startup := &cursorRecordingStartup{
		username: attribution.Username, branch: repotools.GetCurrentBranch(projectRoot),
		ledgerExists: ledger.Exists(""), preparedIdentity: preparedIdentity, writeHeader: writeHeader,
	}
	if startup.writeHeader == nil {
		startup.writeHeader = func(root string, state *session.RecordingState) error {
			return writeRawHeaderWithAttribution(root, state, &attribution)
		}
	}
	var status *sessionStatus
	publicationPossible := false
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = fileutil.WithFileLock(ctx, markerPath(agentSessionID)+".recording-start", func() error {
		// Reload after acquiring prompt admission's lock: the caller's copy
		// may predate one or more queued beforeSubmitPrompt hooks. Hold the
		// marker through publication so that handoff cannot split again.
		_, err := UpdateSessionMarker(agentSessionID, func(marker *SessionMarker) error {
			if marker.AgentID != "" && marker.AgentID != agentID {
				return fmt.Errorf("identity-conflict: Cursor startup belongs to another AI coworker")
			}
			if marker.CursorSourceBoundary == nil && len(cursorBoundaries) > 0 && cursorBoundaries[0] != nil {
				boundary := *cursorBoundaries[0]
				boundary.PromptGenerations = slices.Clone(boundary.PromptGenerations)
				marker.CursorSourceBoundary = &boundary
			}
			marker.AgentID = agentID
			status = startSessionRecordingUnlocked(projectRoot, agentID, agentType, parent, continuedFromSessionID, agentSessionID, startup, marker.CursorSourceBoundary)
			publicationPossible = (status != nil && status.Recording) || startup.publicationErr != nil
			if publicationPossible && marker.CursorSourceBoundary != nil {
				return associateCursorStartupRecording(projectRoot, agentID, agentSessionID, startup, marker)
			}
			if startup.publicationErr != nil {
				return startup.publicationErr
			}
			return nil
		})
		if err != nil && publicationPossible {
			// The recording can finish before another prompt repairs its source
			// association. Block automatic restart before releasing admission's
			// lock so that an unconsumed boundary cannot replay completed rows.
			if stopErr := session.MarkExplicitStop(projectRoot, agentID); stopErr != nil {
				return fmt.Errorf("cursor recording association failed (%w); could not block automatic restart: %w", err, stopErr)
			}
			return fmt.Errorf("cursor recording association failed; automatic recording stopped, run 'ox agent %s session start' after recovery: %w", agentID, err)
		}
		return err
	})
	if err != nil {
		// Publication may already have succeeded; surface any recovery guard
		// failure as well as the association error instead of reporting success.
		slog.Warn("Cursor recording startup deferred", "error", err)
		return nil
	}
	// Notifications and daemon IPC are optional and can outlive admission's
	// two-second deadline. The complete recording is already visible here.
	if startup.startedState != nil {
		notifySessionStartedAsync(projectRoot, startup.startedState)
	}
	if startup.watchState != nil {
		sendSessionWatchStart(startup.watchState, projectRoot)
	}
	return status
}

// associateCursorStartupRecording consumes the source boundary while admission
// is locked. A daemon can finish and clear a recording before this runs, so a
// successful start's known identity is stronger evidence than a later reload.
func associateCursorStartupRecording(projectRoot, agentID, agentSessionID string, startup *cursorRecordingStartup, marker *SessionMarker) error {
	state := startup.startedState
	if state == nil {
		var err error
		state, err = session.LoadRecordingStateForAgent(projectRoot, agentID)
		if err != nil {
			return err
		}
	}
	if state != nil && state.AgentID == agentID && state.AdapterName == "cursor" && state.AgentSessionID == agentSessionID &&
		(startup.publicationErr == nil || state.SessionID == startup.publicationCandidate.SessionID) {
		marker.CursorSourceBoundary.RecordingSessionID = state.SessionID
		marker.RecordingSessionID = state.SessionID
		return nil
	}
	// Missing state cannot prove a post-header save never landed. Preserve its
	// error so the outer transaction installs the automatic-restart guard.
	if startup.publicationErr != nil {
		return startup.publicationErr
	}
	return fmt.Errorf("published Cursor recording is unavailable for source association")
}

// recordBeforeLedgerClone reports whether recording may start before the
// Ledger is cloned. On a host that ends with the agent (an Amp orb), the first
// prime always runs before the clone: prime starts the daemon only after its
// output, and that daemon does the cloning. The agent usually primes once per
// thread, so waiting for a later prime records nothing (seen in a real orb,
// sageox/ox#1425). Starting now is safe: the recording lives under the
// Ledger's .sageox/cache, which the clone adopts (gitserver.AdoptCacheOnlyTarget),
// and the upload at session end comes minutes later, after the clone. With the
// daemon disabled nothing would ever clone, so keep the old answer there.
func recordBeforeLedgerClone() bool {
	return runtime.Caps().HostEndsWithAgent && !daemon.IsDaemonDisabled()
}

func startSessionRecordingUnlocked(projectRoot, agentID, agentType string, parent inheritedParent, continuedFromSessionID, agentSessionID string, cursorStartup *cursorRecordingStartup, cursorBoundaries ...*CursorSourceBoundary) *sessionStatus {
	var cursorBoundary *CursorSourceBoundary
	if len(cursorBoundaries) > 0 {
		cursorBoundary = cursorBoundaries[0]
	}
	// resolve session mode from the config hierarchy. Sessions record into
	// the project ledger; Knowledge Bubbles play no part (ox ADR-028).
	resolved := config.ResolveSessionRecording(projectRoot)

	// only auto-start recording when config is explicitly set to "auto"
	// "manual" mode requires the user to run `ox session start` themselves
	// "disabled" mode means no recording at all
	if !resolved.IsAuto() {
		if canonicalAgentType(agentType) == string(agentx.AgentTypeAmp) {
			return &sessionStatus{Declined: true}
		}
		return nil
	}
	if canonicalAgentType(agentType) == string(agentx.AgentTypeCursor) && agentSessionID == "" {
		return &sessionStatus{
			Recording:        false,
			Mode:             resolved.Mode,
			Source:           string(resolved.Source),
			UserNotification: "[ox] Cursor recording needs a native conversation identity. Run from the Cursor Agents Window hook.",
		}
	}

	if canonicalAgentType(agentType) == string(agentx.AgentTypeAmp) && agentSessionID == "" {
		// A recording of an unknown thread has no sidecar to read, and it would
		// sit beside the one the ox-bridge plugin starts for the same thread.
		return &sessionStatus{
			Recording:        false,
			Mode:             resolved.Mode,
			Source:           string(resolved.Source),
			UserNotification: "[ox] This prime did not start a recording, because Amp did not say which thread it runs in. The ox-bridge plugin records the thread; if it is missing, run 'ox integrate install --amp'.",
		}
	}

	// check if ledger is provisioned and cloned (required for session storage)
	ledgerExists := false
	if cursorStartup != nil {
		ledgerExists = cursorStartup.ledgerExists
	} else {
		ledgerExists = ledger.Exists("")
	}
	if !ledgerExists && !recordBeforeLedgerClone() {
		// return status indicating ledger needed
		return &sessionStatus{
			Recording:    false,
			Mode:         resolved.Mode,
			Source:       string(resolved.Source),
			LedgerNeeded: true,
		}
	}

	// respect explicit session stop — user ran ox agent session stop, don't auto-restart
	if session.HasExplicitStop(projectRoot, agentID) {
		// A stop in progress or awaiting retry still owns the recording.
		// Keep its signal until processing clears the state.
		state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
		if agentType != "cursor" && err == nil && state == nil {
			consumed := session.ConsumeExplicitStop(projectRoot, agentID)
			session.ClearIdleEnded(projectRoot, agentID)
			if consumed && canonicalAgentType(agentType) == string(agentx.AgentTypeAmp) {
				return &sessionStatus{Declined: true}
			}
		}
		// A completed stop returns nothing: the marker is consumed, and the
		// SessionStart hook starts recording again right after this prime, so
		// "not recording" would be false by the next turn. Cursor and the Amp
		// bridge read nil as "not started, retry later" and keep that contract:
		// the bridge keeps the follow-up's line until the stop finishes.
		if state == nil || canonicalAgentType(agentType) == string(agentx.AgentTypeCursor) || canonicalAgentType(agentType) == string(agentx.AgentTypeAmp) {
			return nil
		}
		// A stop still in progress owns the recording and blocks a restart:
		// say so instead of returning nothing, which reads as healthy and
		// leaves the coworker working unrecorded with no hint (sageox/ox#1066).
		return &sessionStatus{
			Recording:        false,
			Mode:             resolved.Mode,
			Source:           string(resolved.Source),
			UserNotification: fmt.Sprintf("[ox] Not recording: recording was stopped for this AI coworker. To record again, run 'ox agent %s session start'.", agentID),
		}
	}

	// ADR-020: subagent inheritance. When this prime call is for a subagent
	// (parent.AgentID set) and the parent's recording is currently suspended,
	// the subagent skips recording entirely. Subagents are atomic units of
	// work spawned within the parent's context window; if the parent has
	// paused, the user's intent is "no recording" for this scope.
	if parent.PausedLauncher != "" || (parent.AgentID != "" && parentRecordingPaused(projectRoot, parent.AgentID)) {
		// The skip must outlive this prime: the child's id is now in its env
		// file, so a later re-prime finds no parent and would otherwise record
		// unsuspended. Its own pause marker makes that recording start paused,
		// and carries the chain's anchors, so an agent it launches in turn is
		// paused too while the root's pause holds (inheritedParentOf). The process anchor is
		// the nearest known up the chain, else this agent's own; Cursor names
		// none, since its GUI process is shared by every conversation.
		anchor := parent.PauseAnchor
		if anchor.PID <= 0 && agentType != "cursor" {
			own := session.ProcessAnchorOf(agentProcessPID())
			anchor.PID, anchor.Start = own.PID, own.Start
		}
		if anchor.PID <= 0 && anchor.RootAgentID == "" {
			// no anchor known: anchor on the launcher's recording as the root
			anchor.RootAgentID = parent.AgentID
			if anchor.RootAgentID == "" {
				anchor.RootAgentID = parent.PausedLauncher
			}
		}
		if err := session.MarkInheritedPause(projectRoot, agentID, anchor); err != nil {
			slog.Warn("paused parent: failed to keep the child paused", "agent_id", agentID,
				"parent_agent_id", parent.AgentID, "paused_launcher", parent.PausedLauncher, "error", err)
		}
		return &sessionStatus{
			Recording:        false,
			Mode:             resolved.Mode,
			Source:           string(resolved.Source),
			UserNotification: "[ox] Parent session suspended. Recording skipped for this subagent.",
		}
	}

	// check if already recording; one kept only for recovery to drain its
	// tail is not recording, and the next one starts beside it. Only a
	// recording this machine started says so: a marker a repository or Ledger
	// writer controls never stands in for this agent's own. Nor does one whose
	// owner has exited, asked for by another conversation: StartRecording below
	// keeps it for finalization and starts the new conversation's own
	// (sageox/ox#2084).
	if existing, local, err := session.LoadAgentRecording(projectRoot, agentID); err == nil && existing != nil && local && !existing.OwesTailToRecovery() &&
		(!existing.SupersededBy(agentSessionID) || ownerStillRunning(projectRoot, agentProcessPID())(existing.AgentID)) {
		if agentType == "cursor" && (existing.AgentSessionID != agentSessionID || existing.AdapterName != "cursor" || existing.StoppedAt != nil) {
			return nil
		}
		// Repair a recording started before Conductor used the watcher.
		// Keep the original boundary and cursor, even on a resumed thread.
		if existing.WatchMode == "hook" && existing.StoppedAt == nil && !existing.SourceRejected &&
			existing.AdapterName == "codex" && existing.AgentSessionID == agentSessionID && conductorCodexThread(agentType, agentSessionID) {
			err := session.UpdateRecordingStateAt(existing.SessionPath, existing.SessionID, func(s *session.RecordingState) {
				if s.StoppedAt == nil && !s.SourceRejected && s.AgentSessionID == agentSessionID {
					s.WatchMode = "tail"
					existing = s
				}
			})
			if err != nil {
				slog.Warn("failed to enable Codex watcher", "agent_id", agentID, "error", err)
			} else if existing.WatchMode == "tail" {
				sendSessionWatchStart(existing, projectRoot)
			}
		} else if canonicalAgentType(agentType) == string(agentx.AgentTypeAmp) && existing.StoppedAt == nil && !existing.SourceRejected &&
			existing.AgentSessionID == agentSessionID && !existing.IsAgentAlive() {
			// The coworker went on with the thread in a new Amp. The daemon stops
			// following a recording whose owner exited and soon finalizes it, and
			// no Amp hook refreshes the owner, so this prime takes it over. One
			// that an older ox started waits for hooks, so it changes mode too.
			// Never under the raw.jsonl lock: the daemon's watcher holds it for
			// as long as it follows the thread.
			pid := agentProcessPID()
			err := session.UpdateRecordingStateAt(existing.SessionPath, existing.SessionID, func(s *session.RecordingState) {
				if s.StoppedAt == nil && !s.SourceRejected && pid > 0 {
					s.ParentPID = pid
					s.ParentStartTime = session.ParentStartTimeOf(pid)
					s.WatchMode = "tail"
					existing = s
				}
			})
			if err != nil {
				// The daemon finalized it first. Not recording and not declined:
				// the plugin primes again and gets a continued session.
				slog.Warn("failed to take over the Amp thread's recording", "agent_id", agentID, "error", err)
				return &sessionStatus{Recording: false, Mode: existing.FilterMode, Source: string(resolved.Source)}
			} else if existing.WatchMode == "tail" {
				sendSessionWatchStart(existing, projectRoot)
			}
		} else if existing.WatchMode == "tail" && existing.SessionFile == "" {
			if canonicalAgentType(agentType) == string(agentx.AgentTypeCursor) {
				if existing.AgentSessionID != agentSessionID {
					slog.Warn("Cursor recording identity conflict", "agent_id", agentID)
					return &sessionStatus{Recording: true, Mode: existing.FilterMode, Source: string(resolved.Source)}
				}
				if cursorBoundary != nil && !cursorBoundary.SourcePending {
					bound, bindErr := session.BindInitialRecordingSource(projectRoot, agentID, session.InitialSourceBinding{
						AgentSessionID:     agentSessionID,
						SessionFile:        cursorBoundary.SourcePath,
						StartOffset:        cursorBoundary.Offset,
						StartOffsetKnown:   true,
						SourcePrefixSHA256: cursorBoundary.SourcePrefixSHA256,
					})
					if bindErr != nil {
						slog.Warn("failed to bind Cursor source boundary", "agent_id", agentID, "error", bindErr)
					} else {
						existing = bound
					}
				}
			} else if agentSessionID != "" && existing.AgentSessionID != agentSessionID {
				if err := session.UpdateRecordingStateForAgent(projectRoot, agentID, func(s *session.RecordingState) {
					s.AgentSessionID = agentSessionID
				}); err != nil {
					slog.Warn("failed to persist native session identity", "agent_id", agentID, "error", err)
				}
				existing.AgentSessionID = agentSessionID
			}
			if cursorStartup != nil {
				cursorStartup.watchState = existing
			} else {
				sendSessionWatchStart(existing, projectRoot)
			}
		}
		return &sessionStatus{
			Recording: true,
			Suspended: existing.IsSuspended(),
			File:      existing.SessionFile,
			Mode:      existing.FilterMode,
			Source:    string(resolved.Source),
		}
	}
	if agentType == "cursor" && cursorBoundary == nil {
		return &sessionStatus{Recording: false, Mode: resolved.Mode, Source: string(resolved.Source),
			UserNotification: "[ox] Cursor recording is waiting for the next prompt to establish its source boundary."}
	}

	// A coworker who aborted ox's recording of this native conversation
	// discarded it; resuming the conversation must not quietly record and
	// publish it again. An explicit session start still can. An unreadable
	// record fails closed, as import does.
	if aborted, ok, err := abortedNativeSession(projectRoot, agentSessionID); err != nil || ok {
		notice := "[ox] Not recording: the record of conversations you aborted cannot be read. Run 'ox doctor' to repair it."
		if err == nil {
			notice = fmt.Sprintf("[ox] Not recording: you aborted ox's recording of this conversation on %s. To record it anyway, run 'ox agent %s session start'.",
				aborted.AbortedAt.Local().Format("2006-01-02"), agentID)
		}
		return &sessionStatus{Recording: false, Mode: resolved.Mode, Source: string(resolved.Source), UserNotification: notice}
	}

	// generate session file path
	timestamp := time.Now().Format("2006-01-02-150405")
	outputFile := filepath.Join(projectRoot, ".sageox", "sessions", fmt.Sprintf("%s-%s.md", timestamp, agentID))

	// The long-lived agent PID, for liveness detection.
	parentPID := 0
	if agentType != "cursor" {
		parentPID = agentProcessPID()
	}
	// A transient Cursor hook shell is not the native conversation owner.

	watchMode := sessionWatchMode(agentType, agentSessionID)
	username, branch := "", ""
	if cursorStartup != nil {
		username, branch = cursorStartup.username, cursorStartup.branch
	} else {
		username = identity.AttributionUsername(endpoint.GetForProject(projectRoot), config.GetDisplayName())
		branch = repotools.GetCurrentBranch(projectRoot)
	}

	opts := session.StartRecordingOptions{
		OwnerStillRunning:      ownerStillRunning(projectRoot, agentProcessPID()),
		AgentID:                agentID,
		AgentSessionID:         agentSessionID,
		AdapterName:            agentType,
		OutputFile:             outputFile,
		FilterMode:             resolved.Mode,
		ParentPID:              parentPID,
		Username:               username,
		WorkspacePath:          projectRoot,
		Branch:                 branch,
		WatchMode:              watchMode,
		ContinuedFromSessionID: continuedFromSessionID,
	}
	if cursorStartup != nil {
		opts.PreparedIdentity = cursorStartup.preparedIdentity
	}
	if canonicalAgentType(agentType) == string(agentx.AgentTypeAmp) {
		if sidecar, offset, ok := ampRecordingStart(projectRoot, agentID, agentSessionID); ok {
			opts.SessionFile = sidecar
			opts.StartOffset = offset
			opts.StartOffsetKnown = true
		}
	}
	if canonicalAgentType(agentType) == string(agentx.AgentTypeCursor) && cursorBoundary != nil {
		opts.StartOffset = cursorBoundary.Offset
		opts.StartOffsetKnown = true
		opts.SourcePrefixSHA256 = cursorBoundary.SourcePrefixSHA256
		if !cursorBoundary.SourcePending {
			opts.SessionFile = cursorBoundary.SourcePath
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		candidate := &session.RecordingState{AdapterName: "cursor", AgentSessionID: agentSessionID, WorkspacePath: projectRoot,
			SessionFile: opts.SessionFile, StartOffset: opts.StartOffset, SourceOffset: opts.StartOffset,
			StartOffsetKnown: true, SourcePrefixSHA256: opts.SourcePrefixSHA256}
		if expected, err := session.ValidateCursorRecordingSource(home, candidate); err != nil || expected != cursorBoundary.SourcePath {
			slog.Warn("Cursor startup source refused", "error", err)
			return nil
		}
	}

	// propagate parent agent info so the recording state knows this is a subagent
	// as captured when the parent was chosen, never reloaded here
	opts.ParentAgentID = parent.AgentID
	opts.ParentSessionPath = parent.SessionPath
	opts.ParentSessionID = parent.SessionID

	// ADR-020: per-agent pause stickiness. If a .session_paused.<agentID> marker
	// exists for this agent (from a prior /clear or pause), the new session
	// inherits the suspended state. We snapshot the existence here so the
	// marker can outlive the StartRecording call; the marker itself is only
	// cleared by explicit resume/stop/abort or daemon expiration.
	inheritedPauseSeq, inheritedPauseAt, inheritedPause := session.PeekExplicitPause(projectRoot, agentID)
	if agentType == "cursor" {
		opts.BeforePublish = func(state *session.RecordingState) error {
			if cursorBoundary != nil {
				if err := session.InitializeCursorTurnBoundary(state, cursorBoundary.SourcePath, cursorBoundary.GenerationID); err != nil {
					return err
				}
				for _, generation := range cursorBoundary.PromptGenerations {
					if generation == "" || slices.Contains(state.CursorPromptGenerations, generation) {
						continue
					}
					if len(state.CursorPromptGenerations) > 0 {
						state.CursorExpectedTurns++
					}
					state.CursorPromptGenerations = append(state.CursorPromptGenerations, generation)
				}
			}
			if inheritedPause {
				now := time.Now().UTC()
				state.SuspendedAt = &now
				state.InheritedPause = true
				state.PauseCount++
				reason := "inherited"
				if clearInfo := parseClearNoticeEnv(); clearInfo != nil {
					state.InheritedFromSession = clearInfo.SessionName
					reason = "inherited-from-clear"
				}
				state.Lifecycle = append(state.Lifecycle, session.LifecycleEvent{Action: session.LifecycleActionPause, At: now, Seq: 0, Reason: reason})
			}
			if err := cursorStartup.writeHeader(projectRoot, state); err != nil {
				return err
			}
			cursorStartup.publicationCandidate = state
			return nil
		}
	}

	state, err := session.StartRecording(projectRoot, opts)
	if err != nil {
		// already recording is not an error
		if errors.Is(err, session.ErrAlreadyRecording) {
			existingState, _ := session.LoadRecordingStateForAgent(projectRoot, agentID)
			if existingState != nil {
				return &sessionStatus{
					Recording: true,
					Suspended: existingState.IsSuspended(),
					File:      existingState.SessionFile,
					Mode:      existingState.FilterMode,
					Source:    string(resolved.Source),
				}
			}
			return &sessionStatus{
				Recording: true,
				Mode:      resolved.Mode,
				Source:    string(resolved.Source),
			}
		}
		if cursorStartup != nil && cursorStartup.publicationCandidate != nil {
			cursorStartup.publicationErr = err
		}
		// non-fatal but visible: prime goes on without a recording, and says why
		// where the agent relays it, not only on stderr
		fmt.Fprintf(os.Stderr, "warning: session recording failed to start: %v\n", err)
		if canonicalAgentType(agentType) == string(agentx.AgentTypeCursor) {
			return nil // Cursor retries its startup on the next prompt and keeps its own contract
		}
		return &sessionStatus{
			Recording:        false,
			Mode:             resolved.Mode,
			Source:           string(resolved.Source),
			UserNotification: notRecordingNotice(err),
			StartError:       recordingStartErrorCode(err),
		}
	}

	// ADR-020: apply inherited pause state when a marker was present at start.
	// Done before writeRawHeader so the header reflects the suspended lifecycle
	// from entry 0. The marker survives — it is cleared only by explicit
	// resume/stop/abort or daemon expiration.
	if inheritedPause && agentType != "cursor" {
		clearInfo := parseClearNoticeEnv()
		priorSession := ""
		// "inherited-from-clear" is only accurate when we actually saw a /clear
		// handoff (OX_CLEAR_PRIOR_SESSION present); a surviving
		// .session_paused.<agentID> marker can also come from a plain agent
		// restart, in which case the persisted timeline should say "inherited"
		// — not lie about the trigger.
		reason := "inherited"
		if clearInfo != nil {
			priorSession = clearInfo.SessionName
			reason = "inherited-from-clear"
		}
		if updateErr := session.UpdateRecordingStateForAgent(projectRoot, agentID, func(s *session.RecordingState) {
			now := time.Now().UTC()
			s.SuspendedAt = &now
			s.InheritedPause = true
			s.InheritedFromSession = priorSession
			s.PauseCount++
			s.RecordTraceBoundary("pause", now)
			s.Lifecycle = append(s.Lifecycle, session.LifecycleEvent{
				Action: session.LifecycleActionPause,
				At:     now,
				Seq:    0,
				Reason: reason,
			})
			_ = inheritedPauseAt // retained for telemetry if future fields need it
			_ = inheritedPauseSeq
		}); updateErr != nil {
			slog.Warn("inherited pause: failed to update recording state", "agent_id", agentID, "error", updateErr)
		}
		// reload so subsequent header write reflects suspended state
		if reloaded, _ := session.LoadRecordingStateForAgent(projectRoot, agentID); reloaded != nil {
			state = reloaded
		}
	}

	// write raw.jsonl header immediately so incremental hooks can append entries
	if agentType != "cursor" {
		if writeErr := writeRawHeader(projectRoot, state); writeErr != nil {
			slog.Warn("failed to write raw.jsonl header at auto-start", "error", writeErr)
		}
	}

	// register-at-start so /c/<session_id> resolves from t=0 (fire-and-forget)
	if cursorStartup != nil {
		cursorStartup.startedState = state
	} else {
		notifySessionStartedAsync(projectRoot, state)
	}

	// for tail-mode sessions: try to find the agent's session file and tell
	// the daemon to start tailing it. If TryConnect returns nil (daemon not
	// yet running), no data is lost: DetectAndRestart reads from
	// SourceOffset=0, catching up from the beginning of the file once the
	// daemon starts and discovers the active recording.
	if state.WatchMode == "tail" {
		if cursorStartup != nil {
			cursorStartup.watchState = state
		} else {
			sendSessionWatchStart(state, projectRoot)
		}
	}

	// build user notification message
	notificationMsg := "Recording session. Discussions may be shared with your team. Run ox agent session stop to end recording."
	if state.IsSuspended() {
		notificationMsg = suspendedRecordingNotice(agentID)
	}
	if resolved.IsAuto() {
		notificationMsg += " (Tip: Disable auto-start with 'ox config set session_recording manual')"
	}
	// say so when an earlier recording from this agent is being held back, so a
	// missing session does not look like a recording that never happened
	if held, heldErr := session.LoadQuarantinedRecordingsForAgent(projectRoot, agentID); heldErr == nil && len(held) > 0 {
		notificationMsg += " An earlier recording from this session is held back because its session file also covers another repository; run 'ox doctor' to review it."
	}

	return &sessionStatus{
		Recording:        true,
		Suspended:        state.IsSuspended(),
		File:             state.SessionFile,
		Mode:             resolved.Mode,
		Source:           string(resolved.Source),
		AutoStarted:      true,
		UserNotification: notificationMsg,
	}
}

func suspendedRecordingNotice(agentID string) string {
	return fmt.Sprintf("Session recording is suspended. New content is excluded from sharing, but may remain in local caches. Resume only at the user's request with 'ox agent %s session resume'.", agentID)
}

// notRecordingNotice words why a recording could not start, for the coworker.
// Prime reports it and carries on: prime never depends on recording state.
func notRecordingNotice(err error) string {
	switch recordingStartErrorCode(err) {
	case prime.StartErrorQuarantinedPath:
		return "[ox] Not recording: an earlier recording held back for review occupies this minute's session folder. Prime again in a minute, or run 'ox doctor' to review it."
	case prime.StartErrorHeldSessionPath:
		return "[ox] Not recording: a session you kept on this machine occupies this minute's session folder. Prime again in a minute, or run 'ox session list' to see it."
	case prime.StartErrorWriteDenied:
		// The usual cause is an AI coworker sandbox (Codex workspace-write)
		// whose writable roots stop at the repository, while the Ledger lives
		// under the user's data folder. 'ox doctor' fails the same way inside
		// the sandbox, so the recovery is to rerun prime outside it. The errno
		// cannot tell a sandbox from a read-only mount or plain permissions
		// (Linux sandboxes report EACCES or EROFS too), so name both remedies.
		return "[ox] Not recording: this process may not write the SageOx session folder (in the Ledger, or in the ox cache under your home folder). This affects recording only, not the rest of this prime. If an AI coworker sandbox blocks the write, run 'ox agent prime' again outside the sandbox (ask the user to approve it). Otherwise make that folder writable (it may be on a read-only mount) and prime again."
	default:
		// fixed words: the error can carry a path read from a marker in a
		// repository-writable folder, and this notice becomes an agent instruction.
		// The detail is on stderr (see the caller) and in `ox doctor`.
		return "[ox] Not recording: session startup failed. Run 'ox doctor' to diagnose."
	}
}

// recordingStartFailed reports whether prime tried to start a recording and
// could not, as opposed to recording being off by configuration.
func recordingStartFailed(s *sessionStatus) bool {
	return s != nil && !s.Recording && s.StartError != ""
}

// recordingStartErrorCode maps a recording start failure to a fixed code.
// EROFS is listed apart because it does not match fs.ErrPermission.
func recordingStartErrorCode(err error) string {
	switch {
	case errors.Is(err, session.ErrQuarantinedSessionPath):
		return prime.StartErrorQuarantinedPath
	case errors.Is(err, session.ErrHeldSessionPath):
		return prime.StartErrorHeldSessionPath
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.EROFS):
		return prime.StartErrorWriteDenied
	default:
		return prime.StartErrorStartupFailed
	}
}

// sendSessionWatchStart attempts to find the agent's session file and tell
// the daemon to start tailing it. Best-effort: if the file doesn't exist yet
// or daemon isn't running, the doctor interval picks it up later.
func sendSessionWatchStart(state *session.RecordingState, projectRoot string) {
	if err := session.CheckNativeSourceBinding(state); err != nil {
		slog.Warn("tail-mode: refusing unbound session source", "error", err)
		return
	}
	// try to discover the agent's native session file
	sessionFile := state.SessionFile
	if state.AdapterName == "cursor" {
		home, err := os.UserHomeDir()
		if err != nil {
			return
		}
		sessionFile, err = session.ValidateCursorRecordingSource(home, state)
		if err != nil {
			return
		}
	} else if sessionFile == "" {
		adapter, err := adapters.GetAdapter(state.AdapterName)
		if err != nil {
			return
		}
		repoRoot := state.WorkspacePath
		if repoRoot == "" {
			repoRoot = projectRoot
		}
		sf, err := adapter.FindSessionFile(adapters.SessionLookup{
			RepoRoot:       repoRoot,
			AgentID:        state.AgentID,
			AgentSessionID: state.AgentSessionID,
			Since:          state.StartedAt.Add(-5 * time.Minute),
		})
		if err != nil {
			slog.Debug("tail-mode: session file not found yet, daemon will discover later",
				"agent_id", state.AgentID, "adapter", state.AdapterName)
			return
		}
		sessionFile = sf
		// persist the discovered session file so daemon can find it via DetectAndRestart
		state.SessionFile = sf
		if err := session.CheckNativeSourceBinding(state); err != nil {
			slog.Warn("tail-mode: refusing unbound session source", "error", err)
			return
		}
		if saveErr := session.UpdateRecordingStateForAgent(projectRoot, state.AgentID, func(s *session.RecordingState) {
			s.SessionFile = sf
		}); saveErr != nil {
			slog.Warn("failed to save session file to recording state", "error", saveErr)
		}
	}

	client := daemon.TryConnect()
	if client == nil {
		return
	}

	_ = client.SessionWatchStart(daemon.SessionWatchStartPayload{
		SessionName: filepath.Base(state.SessionPath),
		SessionFile: sessionFile,
		AdapterName: state.AdapterName,
	})
}

// outputAgentPrime emits bootstrap output based on the selected output mode.
//
// OUTPUT MODE DECISION:
// JSON is the default because agents are the primary consumers of ox commands.
// Text output wastes tokens and requires parsing. JSON is machine-readable by default.
//
// Flag precedence: --review > --text > JSON (default)
//
// --review: Security audit mode for humans to inspect what agents receive.
//
//	Shows both human-readable summary AND the full JSON payload.
//	Useful for security engineers auditing agent context.
//
// --text: Human-readable output for debugging or manual inspection.
//
//	Retains the original hybrid format with markdown.
//
// Output format selection:
// XML is the preferred format for LLM agent consumption (structured, semantic, token-efficient).
// JSON is retained for backward compatibility, debugging, and programmatic consumers.
// XML output is ordered for prompt caching: static content first, per-session content last.
// See: https://platform.claude.com/docs/en/build-with-claude/prompt-engineering/claude-prompting-best-practices#structure-prompts-with-xml-tags
func outputAgentPrime(cmd *cobra.Command, textMode, reviewMode bool, output agentPrimeOutput) error {
	// always include tips: one for the agent, one for the agent to relay to the user
	output.AgentTip = tips.GetTip("prime")
	if output.CodeSearchTip != "" {
		output.AgentTip += " " + output.CodeSearchTip
	}
	if userTip := tips.GetPrimeUserTip(output.AgentType); userTip != "" {
		if output.UserNotification != "" {
			output.UserNotification += "\n\nTip: " + userTip
		} else {
			output.UserNotification = "Tip: " + userTip
		}
	}

	// --review takes precedence: show both human summary and JSON
	if reviewMode {
		humanSummary := buildHumanSummary(output)
		prettyJSON, err := json.MarshalIndent(output, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal JSON: %w", err)
		}

		// build markdown with JSON code block for colorized output
		md := fmt.Sprintf("## Human Summary\n\n%s\n\n## Machine Output\n\n```json\n%s\n```\n",
			humanSummary,
			string(prettyJSON),
		)
		fmt.Fprint(cmd.OutOrStdout(), ui.RenderMarkdown(md))
		return nil
	}

	// --text: human-readable output only
	if textMode {
		return outputAgentPrimeText(cmd, output)
	}

	// determine output format: xml (default) or json
	formatFlag, _ := cmd.Flags().GetString("format")
	if formatFlag == "" {
		formatFlag = "xml" // default for all callers — all consumers are LLMs
	}

	switch formatFlag {
	case "json":
		// legacy JSON output for debugging and programmatic consumers
		jsonOut, err := cli.MarshalJSONIndent(output)
		if err != nil {
			return err
		}
		if err := cli.WriteJSONBytes(cmd.OutOrStdout(), jsonOut); err != nil {
			return err
		}
		// prime is not dispatched via runWithAgentID, send heartbeat directly
		if bytes := int64(len(jsonOut)); bytes > 0 && output.AgentID != "" {
			sendContextHeartbeat(output.AgentID, bytes, "prime")
		}
		return nil
	default:
		// XML: structured tags optimized for LLM consumption and prompt caching
		_, err := outputAgentPrimeXML(cmd, output)
		return err
	}
}

// buildHumanSummary delegates to prime.BuildHumanSummary.
func buildHumanSummary(output agentPrimeOutput) string {
	return prime.BuildHumanSummary(output)
}

// outputAgentPrimeText emits bootstrap output in human-readable text format.
func outputAgentPrimeText(cmd *cobra.Command, output agentPrimeOutput) error {
	// human-readable summary
	fmt.Fprintf(cmd.OutOrStdout(), "Agent: %s\n", output.AgentID)
	if output.SessionID != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "Session: %s\n", output.SessionID)
	}

	// instruct agent to notify user about SageOx.
	// NOTE: all output from this function is consumed by the AI agent, not shown
	// directly to the human. the agent decides how to relay this to the user.
	// "NOTIFY USER NOW" is a behavioral directive — it tells the agent to surface
	// this information immediately rather than silently absorbing it.
	fmt.Fprintln(cmd.OutOrStdout())
	fmt.Fprintln(cmd.OutOrStdout(), "**NOTIFY USER NOW:** Tell the user that SageOx is active on this repo. Include these details:")
	fmt.Fprintln(cmd.OutOrStdout())
	// team context status — give agent concrete lines to relay
	if output.TeamContext != nil {
		teamName := output.TeamContext.TeamName
		if teamName == "" {
			teamName = output.TeamContext.TeamID
		}
		if output.TeamContext.HasAgentContext {
			fmt.Fprintf(cmd.OutOrStdout(), "- Team context: %s (synced, discussions available via `ox agent team-ctx`)\n", teamName)
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "- Team context: %s (synced)\n", teamName)
		}
	} else if output.TeamContextStatus != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "- Team context: %s\n", output.TeamContextStatus)
	}
	// session recording status
	if output.Session != nil && output.Session.Suspended {
		fmt.Fprintln(cmd.OutOrStdout(), "- Session recording: suspended. New content is excluded from sharing, but may remain in local caches.")
	} else if output.Session != nil && output.Session.Recording {
		fmt.Fprintf(cmd.OutOrStdout(), "- Session recording: active\n")
	} else if recordingStartFailed(output.Session) {
		fmt.Fprintln(cmd.OutOrStdout(), "- Session recording: failed to start (see the notice below)")
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "- Session recording: available (`ox agent session start`)")
	}

	// quick reference: intent-to-command lookup
	if output.Guidance != nil && len(output.Guidance.Commands) > 0 {
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), "## Quick Reference")
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), output.Guidance.Hint)
		fmt.Fprintln(cmd.OutOrStdout())
		for _, ic := range output.Guidance.Commands {
			fmt.Fprintf(cmd.OutOrStdout(), "  %-60s  %s\n", ic.Intent, ic.Command)
		}
	}

	// show version update notice
	if output.UpdateAvailable {
		fmt.Fprintln(cmd.OutOrStdout())
		cli.PrintSuggestionBox(
			"Update Available",
			output.UpdateHint,
			"ox upgrade",
		)
	}

	// show hooks restart notice prominently
	if output.HooksInstalled {
		fmt.Fprintln(cmd.OutOrStdout())
		cli.PrintSuggestionBox(
			"Coding Agent Restart Required",
			output.HooksRestartNotice,
			"",
		)
	}

	// show doctor attention needed warning prominently
	if output.NeedsDoctorAgent {
		fmt.Fprintln(cmd.OutOrStdout())
		cli.PrintSuggestionBox(
			"Doctor Attention Needed",
			output.DoctorHint,
			"ox agent doctor",
		)
	}

	// show agent support notice for unsupported agents
	if output.SupportNotice != "" {
		fmt.Fprintln(cmd.OutOrStdout())
		cli.PrintSuggestionBox(
			"Agent Support Notice",
			output.SupportNotice,
			"",
		)
	}

	// show excessive prime warning
	if output.PrimeExcessiveNotice != "" {
		fmt.Fprintln(cmd.OutOrStdout())
		cli.PrintSuggestionBox(
			"Excessive Prime Calls",
			output.PrimeExcessiveNotice,
			"",
		)
	}

	// ADR-019/020: surface UserNotices that have no dedicated text-mode
	// renderer. Without this, the /clear boundary notice and the paused-
	// parent subagent-skipped notice land in output.UserNotices but
	// outputAgentPrimeText was previously rendering only the typed boxes
	// (HooksInstalled / SupportNotice / PrimeExcessiveNotice / upgrade),
	// so --text mode would lose the lifecycle boundary handoff entirely.
	// Skip notice types that are already rendered above to avoid dup.
	renderedTypes := map[string]bool{
		"restart": true, // HooksInstalled box already printed
		"support": true, // SupportNotice box already printed
		"upgrade": true, // UpdateAvailable box already printed
	}
	for _, n := range output.UserNotices {
		if renderedTypes[n.Type] || n.Message == "" {
			continue
		}
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), n.Message)
	}

	// session status section
	if output.Session != nil {
		if output.Session.LedgerNeeded {
			// show suggestion box when ledger not provisioned
			cli.PrintSuggestionBox(
				"Ledger Required for Sessions",
				fmt.Sprintf("Session recording is set to %q (from %s) but the ledger has not been provisioned by cloud.\nRun 'ox doctor --fix' to clone repos from cloud.",
					output.Session.Mode, output.Session.Source),
				"ox doctor --fix",
			)
		} else if output.Session.Recording {
			fmt.Fprintln(cmd.OutOrStdout())
			modeInfo := ""
			if output.Session.Mode != "" {
				modeInfo = fmt.Sprintf(" (mode: %s", output.Session.Mode)
				if output.Session.Source != "" && output.Session.Source != "default" {
					modeInfo += fmt.Sprintf(", from %s", output.Session.Source)
				}
				modeInfo += ")"
			}
			if output.Session.Suspended {
				fmt.Fprintf(cmd.OutOrStdout(), "Session: Suspended%s\n", modeInfo)
				fmt.Fprintln(cmd.OutOrStdout(), suspendedRecordingNotice(output.AgentID))
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "Session: Recording%s\n", modeInfo)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "   Stop: ox agent %s session stop\n", output.AgentID)
			fmt.Fprintln(cmd.OutOrStdout(), "   Change mode: ox config set session_recording <none|infra|all>")
		}
	}

	// without this, a --text agent never hears that murmurs are off
	if output.MurmurDirective != "" {
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), output.MurmurDirective)
	}

	// knowledge sources disambiguation — always shown
	fmt.Fprintln(cmd.OutOrStdout())
	fmt.Fprintln(cmd.OutOrStdout(), "## Knowledge Sources")
	fmt.Fprintln(cmd.OutOrStdout())
	fmt.Fprintln(cmd.OutOrStdout(), "SageOx has two SEPARATE knowledge sources:")
	fmt.Fprintln(cmd.OutOrStdout(), "  1. TEAM CONTEXT — team-wide meetings, decisions, conventions (all repos). Command: ox agent team-ctx [slug]")
	fmt.Fprintln(cmd.OutOrStdout(), "  2. SESSIONS/LEDGER — repo-specific coding session archive (this repo only). Command: ox session list")
	fmt.Fprintln(cmd.OutOrStdout(), "These are unrelated. Sessions are NOT discussions. The ledger is NOT team context.")

	// other team contexts section
	if output.OtherTeams != nil && len(output.OtherTeams.Teams) > 0 {
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintf(cmd.OutOrStdout(), "## Other Team Contexts (%d)\n", len(output.OtherTeams.Teams))
		fmt.Fprintln(cmd.OutOrStdout())
		// column-aligned table
		fmt.Fprintf(cmd.OutOrStdout(), "  %-20s %-30s %s\n", "slug", "name", "age")
		for _, t := range output.OtherTeams.Teams {
			fmt.Fprintf(cmd.OutOrStdout(), "  %-20s %-30s %s\n", t.Slug, t.Name, t.Age)
		}
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), "Read with: ox agent team-ctx <slug>")
	}

	// ledger / repo session history section
	if output.Ledger != nil {
		fmt.Fprintln(cmd.OutOrStdout())
		if output.Ledger.Exists {
			fmt.Fprintln(cmd.OutOrStdout(), "## Ledger (Repo Session History)")
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "The ledger is a repo-specific archive of prior AI coworker coding sessions.")
			fmt.Fprintln(cmd.OutOrStdout(), "It is NOT team context. Do NOT consult the ledger unless explicitly asked")
			fmt.Fprintln(cmd.OutOrStdout(), "to review prior sessions or coding history for this repo.")
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "  List sessions:  ox session list")
			fmt.Fprintln(cmd.OutOrStdout(), "  View a session: ox session view <name> --text")
			fmt.Fprintln(cmd.OutOrStdout(), "  (without --text, opens in browser — not suitable for agents)")
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "Use 'ox session list' and 'ox session view' for sessions.")
			fmt.Fprintln(cmd.OutOrStdout(), "If you encounter a stub file (3-line pointer starting with \"version https://git-lfs\"),")
			fmt.Fprintln(cmd.OutOrStdout(), "fetch real content: ox fetch <path>  (prints local cache path you can Read)")
			fmt.Fprintln(cmd.OutOrStdout(), "  ox fetch <path> -o output.jpg   # explicit output path")
			fmt.Fprintln(cmd.OutOrStdout(), "  ox fetch <path> --stdout | jq . # stream to stdout")
		} else {
			fmt.Fprintln(cmd.OutOrStdout(), "Ledger: not provisioned (sessions unavailable until 'ox doctor --fix' or daemon sync)")
		}
	}

	if output.Status != "fresh" && output.Message != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "\nStatus: %s\n", output.Message)
	}

	if output.Content != "" {
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), output.Content)
	}

	// output project guidance if found
	if output.ProjectGuidance != nil {
		if output.ProjectGuidance.Skipped {
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintf(cmd.OutOrStdout(), "\n## Project Guidance\n\n_Skipped: %s_\n", output.ProjectGuidance.SkipReason)
		} else {
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "---PROJECT_GUIDANCE---")
			fmt.Fprintln(cmd.OutOrStdout(), output.ProjectGuidance.Content)
			fmt.Fprintln(cmd.OutOrStdout(), "---END_PROJECT_GUIDANCE---")
		}
	}

	// output team context if configured
	if output.TeamContext != nil {
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), "---TEAM_CONTEXT---")
		teamJSON, _ := json.Marshal(output.TeamContext)
		// Deliberately NOT themed: this is a compact machine payload between
		// parse markers, read by the adapter, not a document a human scans.
		// Color would buy nothing and risks feeding escape bytes to the parser
		// if this ever runs on a pty. See .claude/rules/json-output.md.
		fmt.Fprintln(cmd.OutOrStdout(), string(teamJSON))
		fmt.Fprintln(cmd.OutOrStdout(), "---END_TEAM_CONTEXT---")

		// emit team instructions directly (AGENTS.md / CLAUDE.md from team context root)
		if output.TeamInstructions != nil {
			fmt.Fprintln(cmd.OutOrStdout())
			header := "## Team Instructions"
			if output.TeamInstructions.TeamName != "" {
				header += fmt.Sprintf(" (%s)", output.TeamInstructions.TeamName)
			}
			fmt.Fprintln(cmd.OutOrStdout(), header)
			if len(output.TeamInstructions.Files) > 1 {
				fmt.Fprintf(cmd.OutOrStdout(), "From %s\n", output.TeamInstructions.Source)
			}
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), output.TeamInstructions.Content)
		}

		// emit the SOUL.md / TEAM.md pointers and the stale-context warning
		emitTeamHintsSection(cmd, output.TeamContext)

		// emit agents-level AGENTS.md if present (team-authored agent instructions)
		if output.TeamContext.AgentsAgentsMDContent != "" {
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), output.TeamContext.AgentsAgentsMDContent)
		}

		// emit coworkers section if any exist
		if len(output.TeamContext.Coworkers) > 0 {
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "## Expert Coworkers")
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "Your team has expert coworkers (specialized subagents) with domain expertise.")
			fmt.Fprintln(cmd.OutOrStdout(), "**When the user's task matches a coworker's description, load it first:**")
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "  ox coworker load <name>")
			fmt.Fprintln(cmd.OutOrStdout())

			// reference the index.md catalog if it exists
			if output.TeamContext.AgentsIndexPath != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Full catalog at `%s`.\n", output.TeamContext.AgentsIndexPath)
				fmt.Fprintln(cmd.OutOrStdout())
			}

			fmt.Fprintln(cmd.OutOrStdout(), "| Coworker | When to Use |")
			fmt.Fprintln(cmd.OutOrStdout(), "|----------|-------------|")
			for _, agent := range output.TeamContext.Coworkers {
				desc := agent.Description
				if desc == "" {
					desc = "(no description)"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "| %s | %s |\n", agent.Name, desc)
			}
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "Loading a coworker outputs its full expertise into your context for the task.")
		}

		// emit team commands table if any exist
		if len(output.TeamContext.CoworkerCommands) > 0 {
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "## Team Commands")
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "| Command | Trigger | Description | Path |")
			fmt.Fprintln(cmd.OutOrStdout(), "|---------|---------|-------------|------|")
			for _, tcmd := range output.TeamContext.CoworkerCommands {
				desc := tcmd.Description
				if desc == "" {
					desc = "(no description)"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "| %s | %s | %s | %s |\n", tcmd.Name, tcmd.Trigger, desc, tcmd.Path)
			}
			fmt.Fprintln(cmd.OutOrStdout())
			// ox installs no host slash command for team commands, so telling the
			// agent to "invoke /deploy" sent it after something that does not
			// exist. The path is the only thing it can actually act on.
			fmt.Fprintln(cmd.OutOrStdout(), "ox does not install these as slash commands — read the file at Path on demand.")
		}

		// emit team docs catalog if any indexed docs exist
		if len(output.TeamContext.TeamDocs) > 0 {
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "## Team Docs (read on demand — not preloaded)")
			fmt.Fprintln(cmd.OutOrStdout())
			for _, doc := range output.TeamContext.TeamDocs {
				title := doc.Title
				if title == "" {
					title = doc.Name
				}
				fmt.Fprintf(cmd.OutOrStdout(), "  %s — \"%s\"\n", doc.Name, title)
				if doc.When != "" {
					fmt.Fprintf(cmd.OutOrStdout(), "    When: %s\n", doc.When)
				}
				if doc.Path != "" {
					fmt.Fprintf(cmd.OutOrStdout(), "    Path: %s\n", doc.Path)
				}
			}
		}

		// team bulletin board — a pointer plus the reading rules. Post bodies
		// are never read or printed here; the coworker lists the directory
		// and opens a post on demand.
		if output.TeamContext.BulletinHint != "" {
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "## Team Bulletin Board (read on demand — not preloaded)")
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintf(cmd.OutOrStdout(), "  Dir: %s\n", output.TeamContext.BulletinHint)
			fmt.Fprintf(cmd.OutOrStdout(), "  %s\n", prime.BulletinReadingHint)
		}

		// github mirror board — only when this repo has live posts. Pointer
		// only, like the general board above.
		if gb := output.TeamContext.GitHubBoard; gb != nil && gb.Live > 0 {
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintln(cmd.OutOrStdout(), "## GitHub Mirror Board (read on demand — not preloaded)")
			fmt.Fprintln(cmd.OutOrStdout())
			fmt.Fprintf(cmd.OutOrStdout(), "  Dir: %s\n", gb.Dir)
			fmt.Fprintf(cmd.OutOrStdout(), "  This repo: %s (%d live)\n", gb.ThisRepo, gb.Live)
			fmt.Fprintf(cmd.OutOrStdout(), "  %s\n", prime.GitHubBoardReadingHint)
		}

		// always emit team context guidance — may sync after prime runs
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), "**Team context available** — team-wide recorded meetings and decisions")
		fmt.Fprintln(cmd.OutOrStdout(), "(architecture, conventions, product direction — shared across all repos, NOT repo session history).")
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), "  Read team context:  ox agent team-ctx")
		fmt.Fprintln(cmd.OutOrStdout())
		if !output.TeamContext.HasAgentContext {
			fmt.Fprintln(cmd.OutOrStdout(), "Not yet synced — may appear shortly as the daemon syncs in the background.")
		}
	}

	// output capture-prior instructions
	if output.CapturePrior != nil {
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), "## Session Capture")
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), "To capture prior conversation from before recording started, generate JSONL and pipe to:")
		fmt.Fprintf(cmd.OutOrStdout(), "  ox agent %s session capture-prior\n", output.AgentID)
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), "Format: {\"seq\":N,\"type\":\"user|assistant\",\"content\":\"...\",\"ts\":\"ISO8601\",\"source\":\"planning_history\"}")
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), "---CAPTURE_PRIOR---")
		capturePriorJSON, _ := json.Marshal(output.CapturePrior)
		fmt.Fprintln(cmd.OutOrStdout(), string(capturePriorJSON))
		fmt.Fprintln(cmd.OutOrStdout(), "---END_CAPTURE_PRIOR---")
	}

	// output attribution settings for ox-guided commits/PRs (config-driven)
	if output.Attribution.Commit != "" || output.Attribution.Plan != "" || output.Attribution.PR != "" {
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), buildAttributionTextSection(output.Attribution))
	}
	fmt.Fprintln(cmd.OutOrStdout(), "---ATTRIBUTION---")
	attrJSON, _ := json.Marshal(output.Attribution)
	fmt.Fprintln(cmd.OutOrStdout(), string(attrJSON))
	fmt.Fprintln(cmd.OutOrStdout(), "---END_ATTRIBUTION---")

	return nil
}

// canonicalAgentType delegates to prime.CanonicalAgentType.
func canonicalAgentType(agentType string) string {
	return prime.CanonicalAgentType(agentType)
}

// isAgentSupported delegates to prime.IsAgentSupported.
func isAgentSupported(agentType string) bool {
	return prime.IsAgentSupported(agentType)
}

// getAgentSupportNotice delegates to prime.GetAgentSupportNotice.
func getAgentSupportNotice(agentType string) string {
	return prime.GetAgentSupportNotice(agentType)
}

// codexLifecycleNotification delegates to prime.CodexLifecycleNotification.
func codexLifecycleNotification(agentType string) string {
	return prime.CodexLifecycleNotification(agentType)
}

// trackInstanceStart tracks an agent instance start event
func trackInstanceStart(inst *agentinstance.Instance) {
	// track telemetry
	if cliCtx != nil && cliCtx.TelemetryClient != nil {
		cliCtx.TelemetryClient.Track(telemetry.Event{
			Type:           telemetry.EventSessionStart,
			AgentID:        inst.AgentID,
			SessionID:      inst.ServerSessionID,
			AgentType:      inst.AgentType,
			Model:          inst.Model,
			PrimeCallCount: inst.PrimeCallCount,
			Success:        true,
		})
	}

}

// trackPrimeExcessive tracks when prime is called excessively
func trackPrimeExcessive(inst *agentinstance.Instance) {
	if cliCtx != nil && cliCtx.TelemetryClient != nil {
		cliCtx.TelemetryClient.Track(telemetry.Event{
			Type:           telemetry.EventPrimeExcessive,
			AgentID:        inst.AgentID,
			SessionID:      inst.ServerSessionID,
			AgentType:      inst.AgentType,
			Model:          inst.Model,
			PrimeCallCount: inst.PrimeCallCount,
			Success:        true,
		})
	}
}

// trackPrimeTypeMismatch tracks when a re-prime claimed a different
// agent_type than the originally-registered instance. The classic #527
// signature is a SessionStart hook registering agent_type=claude-code,
// followed by a CLAUDE.md-driven re-prime that mis-routes as pi/amp/aider
// via a hardcoded AGENT_ENV in a shared instruction file. Surfacing this
// in telemetry makes adapter-block mis-routing visible across the fleet.
func trackPrimeTypeMismatch(inst *agentinstance.Instance, claimedType string) {
	if cliCtx != nil && cliCtx.TelemetryClient != nil {
		cliCtx.TelemetryClient.Track(telemetry.Event{
			Type:      telemetry.EventPrimeTypeMismatch,
			AgentID:   inst.AgentID,
			SessionID: inst.ServerSessionID,
			AgentType: inst.AgentType, // stored / authoritative
			Model:     inst.Model,
			Success:   true,
			Metadata: map[string]string{
				"claimed_agent_type": claimedType,
			},
		})
	}
}

// discoverTeamContext discovers team context from local config and scans for skills/agents.
// Returns nil if no team context is configured.
//
// repoSlug is the current repo's "owner/repo" identifier (or empty if unknown).
// It is used to filter team rules by their repos: frontmatter field — rules
// that specify a repos: list only load when the current repo matches.
//
// In ephemeral mode (no daemon, no clone) this falls through to an HTTP
// fetch of /api/v1/teams/{team_id}/context, writes the response to disk,
// and re-runs the local discovery. See agent_prime_ephemeral_fallback.go.
func discoverTeamContext(projectRoot, repoSlug string) *teamContextInfo {
	return discoverTeamContextWithFallback(projectRoot, repoSlug, true)
}

// discoverTeamContextWithFallback is the real implementation. The
// enableEphemeralFallback flag exists so the HTTP-fallback path can
// re-invoke local-only discovery without recursing into itself.
func discoverTeamContextWithFallback(projectRoot, repoSlug string, enableEphemeralFallback bool) *teamContextInfo {
	if projectRoot == "" {
		return nil
	}

	// In non-persistent environments, refresh team context over HTTP on every
	// prime. These environments do not keep a durable clone warm, so a successful
	// prior fetch should not turn the fallback into a one-shot stale cache.
	//
	// IMPORTANT: gate on PersistDisk, not the broader IsEphemeral() composite.
	// CI runners and OX_NO_DAEMON sandboxes still have durable local state; they
	// should read the existing clone/path directly instead of rewriting it over
	// HTTP on every prime.
	if enableEphemeralFallback && !runtime.Caps().PersistDisk {
		if pc, err := config.LoadProjectConfig(projectRoot); err == nil && pc != nil && pc.TeamID != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if info, ferr := tryHTTPTeamContextFallback(ctx, projectRoot, pc.TeamID); ferr == nil && info != nil {
				return info
			} else if ferr != nil {
				slog.Debug("ephemeral team-context fallback failed", "team_id", pc.TeamID, "err", ferr)
			}
		}
	}

	tc := config.FindRepoTeamContext(projectRoot)
	if tc == nil {
		return nil
	}

	isRepoTeam := config.IsRepoTeamContext(projectRoot, tc.TeamID)

	info := &teamContextInfo{
		TeamID:      tc.TeamID,
		TeamName:    tc.TeamName,
		IsRepoTeam:  isRepoTeam,
		Path:        tc.Path,
		ReadCommand: "ox agent team-ctx", // not quoted: this is a machine-parsed command field
	}

	// Read the team's documents from every source that carries them, checkout
	// first.
	//
	// A mounted SageOx Files drive is a SECOND source, not a replacement. It
	// hydrates from the Drive API on access rather than at the last sync, so it
	// answers where a checkout that missed a pull would be stale — or, on a
	// machine that never cloned, missing entirely. It does not get to overrule
	// the checkout on the way there: where both carry a document, the checkout's
	// copy is the one that ships.
	//
	// Reading both is what keeps either from hiding the other. A stale checkout
	// cannot hide a document the drive has; an unreachable drive cannot hide a
	// document the checkout has, so a mounted read that fails costs nothing that
	// was not already going to be missing.
	//
	// Only reads gain a source. info.Path, sync state, the ledger, and
	// everything that writes stay on the checkout — the mount refuses every
	// write at the OS boundary.
	sources := newTeamReadSources(tc.Path, tc.TeamID)
	mount := sources.mountSource()
	info.Mount = mount

	// if no source carries the team yet, return partial info
	// so agents still see the "team context available" section
	if !sources.anyExists() {
		return info
	}

	// check for human escalation roster
	if _, ok := firstRootWith(sources, filepath.Join("capabilities", "team", "index.md")); ok {
		info.Escalation = "capabilities/team/index.md"
	}

	// discover coworker customizations
	// profiles in agents/profiles/, commands in agents/commands/
	// (legacy coworkers/agents/ and coworkers/commands/ are still read)
	customizations, mountAgents, mountCommands := discoverCustomizationsAcross(sources)
	if mount != nil {
		mount.Agents, mount.Commands = mountAgents, mountCommands
	}
	if customizations != nil && customizations.HasAnyCustomizations() {
		// populate instruction file paths
		if customizations.HasInstructionFiles() {
			info.CoworkerInstructions = &teamCoworkerInstructions{
				ClaudeMDPath: customizations.ClaudeMDPath,
				AgentsMDPath: customizations.AgentsMDPath,
				HasClaudeMD:  customizations.HasClaudeMD,
				HasAgentsMD:  customizations.HasAgentsMD,
			}
		}

		// populate discovered coworker profiles and team commands
		info.Coworkers = customizations.Agents
		info.CoworkerCommands = customizations.Commands

		// populate agents index path if exists
		if customizations.HasAgentsIndex {
			info.AgentsIndexPath = customizations.AgentsIndexPath
		}

		// populate agents-level AGENTS.md content if exists
		if customizations.HasAgentsAgentsMD {
			info.AgentsAgentsMDContent = customizations.AgentsAgentsMDContent
		}

		// build coworker hint when agents are available
		// keep minimal — structured data is in Coworkers[], guidance has the commands
		if len(customizations.Agents) > 0 {
			names := make([]string, 0, len(customizations.Agents))
			for _, a := range customizations.Agents {
				names = append(names, a.Name)
			}
			info.CoworkerHint = fmt.Sprintf(
				"%d expert coworker agents available: %s. Load: 'ox coworker load <name>'",
				len(names), strings.Join(names, ", "))
		}
	}

	// discover team docs from docs/ directory.
	// Only markdown files are indexed — agents read markdown natively,
	// frontmatter is a markdown convention, and token estimation is
	// trivial for text. Non-markdown assets need entirely different
	// disclosure mechanisms and are out of scope for this catalog.
	docs, mountDocs := discoverTeamDocsAcross(sources)
	if len(docs) > 0 {
		info.TeamDocs = docs
	}
	if mount != nil {
		mount.Docs = mountDocs
	}

	// discover team rules from agents/rules/ (preferred) and coworkers/rules/
	// (legacy fallback). Modular per-rule files mirroring .claude/rules/ at
	// team scope. visibility: always rules carry their body inlined for
	// prime emission; visibility: indexed rules carry only metadata for
	// progressive disclosure.
	//
	// TODO(sync-out): a future optimization could write the filtered subset
	// of these rules out to .claude/sageox-team-<slug>/rules/ inside the
	// current repo so Claude's native paths:-scoped lazy loading kicks in
	// for free. See cmd/ox/guides/team-rules.md for the rationale.
	rules, mountRules := discoverTeamRulesAcross(sources, repoSlug)
	if len(rules) > 0 {
		info.TeamRules = rules
	}
	if mount != nil {
		mount.Rules = mountRules
	}

	// SOUL.md, TEAM.md and bulletin pointers: the checkout first, then only
	// what the mounted drive carries and it does not.
	loadTeamHints(info, tc.Path)
	if mount != nil {
		fillTeamHintsFromMount(info, sources)
	}

	// github mirror board — a pointer, only when this repo has live posts
	loadGitHubBoard(info, tc.Path, projectRoot, getLedgerPath, time.Now())

	// sync health: check staleness
	syncState := daemon.LoadSyncState(tc.Path)
	if syncState.IsStale(daemon.DefaultStalenessThreshold) && !syncState.LastSync.IsZero() {
		info.Stale = true
		d := syncState.StaleDuration()
		if d >= 24*time.Hour {
			info.StaleSince = fmt.Sprintf("%dd", int(d.Hours()/24))
		} else {
			info.StaleSince = fmt.Sprintf("%dh", int(d.Hours()))
		}
	}

	// check for agent-context/distilled-discussions.md
	agentContextRelPath := filepath.Join("agent-context", "distilled-discussions.md")
	if root, content, ok := readFileAcross(sources, agentContextRelPath); ok {
		info.HasAgentContext = true
		info.AgentContextPath = filepath.Join(root, agentContextRelPath)
		info.AgentContextRelPath = agentContextRelPath
		// compute hash for context deduplication
		hash := sha256.Sum256(content)
		info.AgentContextHash = fmt.Sprintf("%x", hash[:4])
	}

	return info
}

// loadTeamHints sets the reference pointers prime gives for a Team Context:
// SOUL.md, TEAM.md and the bulletin board. They are pointers only (agents read
// on demand to save tokens). The retired team-memory files (MEMORY.md, memory/)
// are deliberately not read here: they stay on disk, and prime ignores them.
func loadTeamHints(info *teamContextInfo, teamDir string) {
	// SOUL.md — reference pointer only
	soulPath := filepath.Join(teamDir, "SOUL.md")
	if _, err := os.Stat(soulPath); err == nil {
		info.SoulHint = soulPath
	}

	// TEAM.md — reference pointer only
	teamPath := filepath.Join(teamDir, "TEAM.md")
	if _, err := os.Stat(teamPath); err == nil {
		info.TeamHint = teamPath
	}

	// bulletin/<board>/posts — team bulletin board, reference pointer only.
	// Post bodies are teammates' unreviewed, time-limited notes and are never
	// read here. The gate is the board folder itself: the posts dir may be
	// absent after every post expired, and the hint still points there so a
	// coworker knows where the next post will land. Not gated on the publish
	// flag — reads continue when publishing is off.
	if st, err := os.Stat(filepath.Join(teamDir, "bulletin")); err == nil && st.IsDir() {
		info.BulletinHint = filepath.Join(teamDir, filepath.FromSlash(prime.BulletinPostsRelDir(prime.BulletinDefaultBoard)))
	}
}

// loadGitHubBoard sets info.GitHubBoard when the team's github mirror board
// holds at least one unexpired post for the repo at projectRoot.
//
// Prime is a hot path, so the order is cheapest-first: one directory read, and
// only if that finds post metadata one `git remote -v` to learn which repo this
// is, and then one local read of the relay's state file to learn what GitHub
// currently calls it. No network, and post bodies are never opened — only the
// small .meta.json sidecars that carry the expiry. ledgerPath is called at most
// once, and only once the first two steps found something to resolve. Any
// failure leaves the pointer unset: a missing pointer costs the coworker one
// `ls`, a wrong one points it at nothing.
func loadGitHubBoard(info *teamContextInfo, teamDir, projectRoot string, ledgerPath func() string, now time.Time) {
	if info == nil || teamDir == "" || projectRoot == "" {
		return
	}

	postsDir := githubmirror.PostsDir(teamDir)
	entries, err := os.ReadDir(postsDir)
	if err != nil {
		return
	}
	hasMeta := false
	for _, entry := range entries {
		if isGitHubPostMeta(entry) {
			hasMeta = true
			break
		}
	}
	if !hasMeta {
		return // an empty or pruned board: skip the git call too
	}

	owner, name, ok := githubRemoteOf(projectRoot)
	if !ok {
		return
	}

	// The relay publishes under GitHub's current name, which after a rename or
	// transfer is not what the remote says. Posts from before the rename keep
	// the old name until they expire, so both spellings are this repo. The
	// canonical one goes first: it is what new posts are filed under.
	spellings := [][2]string{{owner, name}}
	var ledger string
	if ledgerPath != nil {
		ledger = ledgerPath()
	}
	if canonicalOwner, canonicalName := githubmirror.CanonicalRepo(ledger, owner, name); !strings.EqualFold(canonicalOwner+"/"+canonicalName, owner+"/"+name) {
		spellings = [][2]string{{canonicalOwner, canonicalName}, {owner, name}}
	}

	var slugPrefixes, keyPrefixes []string
	for _, spelling := range spellings {
		slugPrefix := githubmirror.SlugPrefix(spelling[0], spelling[1])
		if slugPrefix == "" {
			continue // nothing slug-worthy: an empty prefix would match every post
		}
		slugPrefixes = append(slugPrefixes, slugPrefix)
		keyPrefixes = append(keyPrefixes, githubRepoKeyPrefix(spelling[0], spelling[1]))
	}
	if len(slugPrefixes) == 0 {
		return
	}

	live, spellingLive := countLiveGitHubPosts(postsDir, entries, slugPrefixes, keyPrefixes, now)
	if live == 0 {
		return
	}
	// one glob per spelling that has live posts, so the pointer reaches every
	// post it counts: after a rename both the new and the old name's posts
	var globs []string
	for i, prefix := range slugPrefixes {
		if spellingLive[i] {
			globs = append(globs, prefix+"*")
		}
	}
	info.GitHubBoard = &prime.GitHubBoardInfo{
		Dir:      postsDir,
		ThisRepo: strings.Join(globs, " "),
		Live:     live,
	}
}

// isGitHubPostMeta reports whether a directory entry is a post's .meta.json.
func isGitHubPostMeta(entry os.DirEntry) bool {
	return !entry.IsDir() && strings.HasSuffix(entry.Name(), ".meta.json")
}

// githubRemoteOf returns the GitHub owner and repo of projectRoot, resolved the
// way the daemon's GitHub sync resolves them so prime and the relay agree on
// which repo "this repo" is.
func githubRemoteOf(projectRoot string) (owner, name string, ok bool) {
	urls, err := repotools.GetRemoteURLsForDir(projectRoot)
	if err != nil {
		return "", "", false
	}
	for _, url := range urls {
		if o, n, found := gh.ParseGitHubRemote(url); found {
			return o, n, true
		}
	}
	return "", "", false
}

// githubRepoKeyPrefix is the part of a post's source_key shared by every item
// of one repo ("github.com/{owner}/{name}/"), derived from the one function that
// builds source keys so the two cannot drift.
func githubRepoKeyPrefix(owner, name string) string {
	itemKey := githubmirror.SourceKey(owner, name, githubmirror.KindPullRequest, 0)
	return path.Dir(path.Dir(itemKey)) + "/"
}

// hasAnyPrefix reports whether s starts with any of prefixes.
func hasAnyPrefix(s string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// countLiveGitHubPosts counts the posts in entries that belong to one repo and
// have not expired. slugPrefixes and keyPrefixes list every spelling of the
// repo (see loadGitHubBoard); a post matching any of them is this repo's.
// spellingLive[i] reports whether any live post was filed under spelling i.
// Everything is read from the server-written sidecar, never from the post. The
// file name is only a cheap prefilter (a post file is <slug>-<sha>.meta.json,
// so a repo's posts all start with its slug prefix). The sidecar's slug and
// expires_at decide — plus its source_key when it has one, because a slug
// prefix cannot tell "acme/api" from "acme/api-gateway" and the source key can.
// A sidecar that cannot be read or decoded is skipped, not counted.
func countLiveGitHubPosts(postsDir string, entries []os.DirEntry, slugPrefixes, keyPrefixes []string, now time.Time) (live int, spellingLive []bool) {
	spellingLive = make([]bool, len(slugPrefixes))
	for _, entry := range entries {
		if !isGitHubPostMeta(entry) || !hasAnyPrefix(entry.Name(), slugPrefixes) {
			continue
		}
		meta, err := githubmirror.ReadPostMeta(filepath.Join(postsDir, entry.Name()))
		if err != nil {
			continue
		}
		if !hasAnyPrefix(meta.Slug, slugPrefixes) || !meta.ExpiresAt.After(now) {
			continue
		}
		spelling := postSpelling(meta, slugPrefixes, keyPrefixes)
		if spelling < 0 {
			continue
		}
		spellingLive[spelling] = true
		live++
	}
	return live, spellingLive
}

// postSpelling returns the index of the repo spelling a post was filed under,
// or -1 when it is another repo's. The source_key decides when the post has
// one; otherwise the slug does, first match winning — spellings are ordered
// canonical first, and a shorter old name ("acme-api-") is also a prefix of a
// longer new one ("acme-api-v2-").
func postSpelling(meta *githubmirror.PostMeta, slugPrefixes, keyPrefixes []string) int {
	for i := range slugPrefixes {
		if meta.SourceKey != "" {
			if strings.HasPrefix(meta.SourceKey, keyPrefixes[i]) {
				return i
			}
			continue
		}
		if strings.HasPrefix(meta.Slug, slugPrefixes[i]) {
			return i
		}
	}
	return -1
}

// emitTeamHintsSection outputs the stale-context warning and the SOUL.md /
// TEAM.md reference pointers. It prints nothing for a fresh checkout with
// neither file.
func emitTeamHintsSection(cmd *cobra.Command, tc *teamContextInfo) {
	if tc == nil || (!tc.Stale && tc.SoulHint == "" && tc.TeamHint == "") {
		return
	}

	out := cmd.OutOrStdout()
	fmt.Fprintln(out)
	fmt.Fprintln(out, "## Team Context")
	fmt.Fprintln(out)

	if tc.Stale {
		fmt.Fprintf(out, "> **Warning:** Team context may be stale (last sync %s ago). Run `ox doctor` to diagnose.\n\n", tc.StaleSince)
	}

	if tc.SoulHint != "" || tc.TeamHint != "" {
		fmt.Fprintln(out, "### Available Context")
		if tc.SoulHint != "" {
			fmt.Fprintf(out, "- SOUL.md: %s (team identity and values — read when needed)\n", tc.SoulHint)
		}
		if tc.TeamHint != "" {
			fmt.Fprintf(out, "- TEAM.md: %s (team members and patterns — read when needed)\n", tc.TeamHint)
		}
		fmt.Fprintln(out)
	}
}

// discoverOtherTeamContexts returns lightweight entries for non-primary team contexts.
// Returns nil when the user only belongs to one team.
func discoverOtherTeamContexts(projectRoot string, primaryTeamID string) *otherTeams {
	teams := discoverAllTeams(projectRoot)
	if len(teams) == 0 {
		return nil
	}

	// get endpoint for root path
	ep := endpoint.GetForProject(projectRoot)
	if ep == "" {
		return nil
	}
	root := paths.TeamsDataDir(ep)

	var entries []otherTeamEntry
	for _, t := range teams {
		if t.Primary {
			continue
		}

		// compute content age from git log
		age := teamContextAge(t.Path)

		// extract dir relative to root
		dir := t.TeamID
		if rel, err := filepath.Rel(root, t.Path); err == nil {
			dir = rel
		}

		entries = append(entries, otherTeamEntry{
			Slug: t.Slug,
			Name: t.Name,
			Dir:  dir,
			Age:  age,
		})
	}

	if len(entries) == 0 {
		return nil
	}

	// sort by content freshness (entries with age come first, newest first)
	sortOtherTeamsByAge(entries)

	return &otherTeams{
		Root:  root,
		Hint:  "Only read when user asks about a specific team by name: 'ox agent team-ctx <slug>'",
		Teams: entries,
	}
}

// teamContextAge returns a human-readable age of the most recent content change
// in a team context directory, based on git log.
func teamContextAge(teamCtxPath string) string {
	if teamCtxPath == "" {
		return ""
	}
	if _, err := os.Stat(teamCtxPath); os.IsNotExist(err) {
		return ""
	}
	cmd := exec.Command("git", "-C", teamCtxPath, "log", "-1", "--format=%ci")
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	dateStr := strings.TrimSpace(string(output))
	if dateStr == "" {
		return ""
	}
	t, err := time.Parse("2006-01-02 15:04:05 -0700", dateStr)
	if err != nil {
		return ""
	}
	return formatAge(time.Since(t))
}

// formatAge delegates to prime.FormatAge.
func formatAge(d time.Duration) string {
	return prime.FormatAge(d)
}

// sortOtherTeamsByAge delegates to prime.SortOtherTeamsByAge.
func sortOtherTeamsByAge(entries []otherTeamEntry) {
	prime.SortOtherTeamsByAge(entries)
}

// checkTeamContextStaleness checks if team context has been synced recently.
// Uses daemon.LoadSyncState for cached sync state, with IPC fallback.
func checkTeamContextStaleness(tc *teamContextInfo, _ string) {
	if tc == nil {
		return
	}

	syncState := daemon.LoadSyncState(tc.Path)
	if syncState.LastSync.IsZero() {
		tc.Stale = true
		tc.StaleSince = "unknown"
		return
	}

	if syncState.IsStale(daemon.DefaultStalenessThreshold) {
		tc.Stale = true
		tc.StaleSince = formatAge(time.Since(syncState.LastSync))
	}
}

// discoverLedger checks whether the ledger exists and returns actionable guidance
// for agents to help users discover prior coding sessions for this repo.
// Reuses getLedgerPath() from doctor_ledger_git.go (same resolution used by session commands).
func discoverLedger(teamCtx *teamContextInfo) *ledgerInfo {
	path := getLedgerPath()
	if path == "" {
		return &ledgerInfo{Exists: false}
	}

	hint := "The ledger is a repo-specific archive of prior AI coworker coding sessions. It is NOT team context. Only consult when explicitly asked to review prior sessions. Use 'ox session list' to browse and 'ox session view <name> --text' to view one. If you encounter stub files, use 'ox fetch <path>' to get real content."

	return &ledgerInfo{
		Exists: true,
		Path:   path,
		Hint:   hint,
	}
}

// buildPrimeKBEnvelope fetches the caller's bubbles and converts the
// result into the prime []KBInfo envelope, enforcing the I2 invariant that
// the caller's personal bubble must always be present when the kb-API
// source is reachable.
//
// Reuses newDefaultKBListSource so the prime envelope and `ox kb list` see
// the exact same view of the world (no chance of one rendering a bubble
// the other can't see). A short timeout caps prime's worst-case latency.
//
// Returns:
//   - the sorted []KBInfo envelope (nil when no rows merged)
//   - kbSourceReachable: true iff the kb API contributed at least one row,
//     used by callers that need to know whether kb-API tokens / counters
//     are real ("kb feature flag on") or absent because the source itself
//     was unavailable.
func buildPrimeKBEnvelope(ctx context.Context, projectRoot string) ([]prime.KBInfo, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	source, ep := newDefaultKBListSource(projectRoot)
	res := kb.FetchBubbles(fetchCtx, source, ep, ambientKBScopes(projectRoot))

	// per-bubble token attribution is filled in by the caller AFTER agentID
	// is resolved — see enrichKBTokensFromInstance below. Building the
	// envelope here without daemon-side counters keeps this function pure
	// and avoids the previous bug where machine-wide aggregation inflated
	// the current agent's KB[].Tokens with other agents' usage.
	infos := prime.BuildKBInfos(res, nil)

	// Path = the local mount when the daemon has cloned the bubble. Only
	// set when the checkout actually exists — an AI coworker following the
	// path must land on files, not an empty dir.
	for i := range infos {
		if infos[i].KBID == "" {
			continue
		}
		dir := kbDirSafe(ep, infos[i].KBID)
		if dir == "" {
			continue
		}
		if _, statErr := os.Stat(filepath.Join(dir, ".git")); statErr == nil {
			infos[i].Path = dir
		}
	}
	reachable := prime.KBSourceReachable(res)
	infos = prime.EnsurePersonalKBPresent(infos, reachable)
	return infos, reachable
}

// kbDirSafe wraps paths.KBDir, which panics when the endpoint is
// empty — prime must degrade, not crash, in that state.
func kbDirSafe(ep, kbID string) (dir string) {
	defer func() {
		if r := recover(); r != nil {
			dir = ""
		}
	}()
	return paths.KBDir(ep, kbID)
}

// enrichKBTokensFromInstance fills KBInfo.Tokens for kbInfos using the
// per-agent token map carried on the daemon Instance. Called once we
// know which Instance corresponds to the current agentID (same lookup
// that populates CumulativeContextTokens). The kb-type totals are split
// evenly across same-type bubbles so the per-bubble sum matches the
// deprecated mirror's per-source rollup; types with no matching bubble
// are dropped (the KB fetch and the heartbeat tag should
// agree, but be defensive).
func enrichKBTokensFromInstance(kbInfos []prime.KBInfo, tokensByType map[string]int64) []prime.KBInfo {
	if len(tokensByType) == 0 || len(kbInfos) == 0 {
		return kbInfos
	}
	counts := make(map[string]int)
	for _, info := range kbInfos {
		counts[info.Type]++
	}
	for i := range kbInfos {
		total, ok := tokensByType[kbInfos[i].Type]
		if !ok {
			continue
		}
		n := counts[kbInfos[i].Type]
		if n == 0 {
			continue
		}
		kbInfos[i].Tokens = int(total / int64(n))
	}
	return kbInfos
}

// ensureClaudeHooks auto-installs Claude Code hooks if Claude Code is detected
// and hooks are missing. Returns true if hooks were newly installed.
// Idempotent: merges with existing hooks, preserves non-ox hooks.
// When hooks are already installed (a teammate's clone of a repo with ox hooks
// committed), it still brings the coworker's status line in line with their
// setting, so they get it on session start without running `ox doctor`.
// Non-fatal: logs warning to stderr on failure.
func ensureClaudeHooks(projectRoot string) bool {
	if !detectClaudeCode() {
		return false
	}
	if HasProjectClaudeHooks(projectRoot) {
		ensureClaudeStatusLine(projectRoot)
		return false // already installed
	}
	if err := InstallProjectClaudeHooks(projectRoot); err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to auto-install Claude Code hooks: %v\n", err)
		return false
	}
	return true
}

// ensureClaudeStatusLine syncs the coworker's status line under the same
// precondition as doctor's status-line check: ox hooks in the shared
// settings.json. It writes nothing when the line is already current. It may
// also move a legacy ox statusLine out of the shared settings.json, as doctor
// does.
// Non-fatal and log-only: hooks pipe prime's stderr into the AI coworker's
// context, so a failure (unreadable or malformed settings) would repeat there
// every session start. `ox doctor` surfaces it instead.
func ensureClaudeStatusLine(projectRoot string) {
	settings, _, err := readSharedClaudeSettings(projectRoot)
	if err != nil || !settingsHaveOxHook(settings) {
		return
	}
	if _, err := syncProjectStatusLine(projectRoot); err != nil {
		slog.Warn("prime: update Claude Code status line failed", "error", err)
	}
}

// murmurDirective says when to publish WIP. It speaks in the manual case too:
// the murmur section in AGENTS.md is committed, so it reaches a teammate who
// turned murmurs off, and only prime knows that they did.
func murmurDirective(projectRoot, agentID string) string {
	if !config.MurmuringEnabled(projectRoot) {
		return "Murmuring is MANUAL here: do not run `ox murmur` unless the user asks, " +
			"even where AGENTS.md, CLAUDE.md or a rule file says to."
	}
	return "Murmuring is ENABLED. Proactively publish WIP to teammates:\n" +
		"  • At START of significant work — say what you're about to do\n" +
		"  • After architectural decisions — what you decided and why\n" +
		// Say WHERE the write lands, not that there isn't one. A murmur is
		// written — to the Ledger or Team Context checkout, which the daemon then
		// commits — so calling it read-only would be false. What matters to an
		// agent deciding whether it may run: your project is untouched. Agents in
		// plan mode classify any unfamiliar command as a mutation and skip it, so
		// the signal goes missing in exactly the sessions that are planning work
		// other people need to know about.
		"  • Command: ox murmur --topic=wip \"concise description (≤500 bytes)\" — the note goes to the Ledger, never your project's files or git history, so it is safe in plan mode\n" +
		fmt.Sprintf("  • Stay in sync: run `ox agent %s heartbeat` every ~20 tool calls during long tasks\n", agentID) +
		"Run your first murmur NOW: describe what the user asked and which code areas you expect to touch."
}

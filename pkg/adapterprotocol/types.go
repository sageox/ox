// Package adapterprotocol defines the wire types for the ox adapter protocol.
//
// External adapter authors import this package to get typed request/response
// structs, the protocol version constant, and standard error codes. This is
// the only ox package external adapters need to import.
//
// The canonical protocol reference is adapter/protocol/spec.md.
package adapterprotocol

import (
	"encoding/json"
	"time"
)

// ProtocolVersion is the current adapter protocol version.
// Adapters return this in their info response. ox refuses adapters
// whose major version is lower than its own minimum supported.
const ProtocolVersion = 1

// ProtocolDate is a human-readable date string identifying the protocol
// revision. Bumped when wire-level changes are made (new event types,
// new HelloResponse fields) without changing the major ProtocolVersion.
// Adapters can use this for fine-grained capability negotiation.
const ProtocolDate = "2026-12-26"

// DeferredCaptureProtocolDate is the first writer revision that enforces
// RawEntry.CaptureFrom. Adapters must withhold deferred entries from older
// consumers; silently ignoring this field can publish paused work.
const DeferredCaptureProtocolDate = "2026-12-26"

// --- Adapter types ---

// AdapterType identifies what subsystem an adapter belongs to.
const (
	TypeSession = "session"
	TypeVCS     = "vcs"
	TypeIndexer = "indexer"
	TypeTest    = "test"
)

// --- Capabilities ---

const (
	CapSessionReader      = "session_reader"
	CapHookInstaller      = "hook_installer"
	CapIncrementalReader  = "incremental_reader"
	CapFileWatcher        = "file_watcher"
	CapSessionImporter    = "session_importer"
	CapServeMode          = "serve_mode"
	CapSubagentController = "subagent_controller"
	// DEPRECATED — scheduled for removal in ox 0.18.0. Announced in ox 0.6.2
	// and superseded in ox 0.17.0 by the declarative InfoResponse.RuleTargets
	// descriptor. No ox-bundled adapter declares it any more; ox honors it for
	// one release so a third-party protocol-v1 adapter written against the
	// 0.6.2 announcement keeps installing its rules while it migrates to
	// rule_targets. The window and the migration path are stated for adapter
	// authors in docs/guides/adapter-authoring.md.
	//
	// The machine-readable "Deprecated:" prefix is deliberately NOT used here:
	// every remaining caller IS the compatibility path this window exists to
	// preserve, so staticcheck SA1019 would fail the build on the very code
	// being kept. Restore the prefix in the same change that deletes the
	// window.
	CapRulesInstaller    = "rules_installer"
	CapCommandsInstaller = "commands_installer"
	// Unlike CapRulesInstaller, this capability is NOT deprecated and carries
	// no removal version: nine of ox's ten bundled adapters still declare it,
	// and ox falls back to the imperative install-skills/check-skills/
	// uninstall-skills RPCs whenever an adapter's InfoResponse.SkillTargets is
	// empty. It becomes a removal candidate only once bundled and third-party
	// adapters alike stop declaring it — see docs/guides/adapter-authoring.md.
	CapSkillsInstaller = "skills_installer"
	CapCapturePrior    = "capture_prior"
)

// Native project inventory target vocabulary.
const (
	SkillFormatAgentSkillsV1 = "agent-skills/v1"
	RuleFormatMarkdownV1     = "markdown-rules/v1"
	SkillScopeProject        = "project"
	SkillLinkPolicyReject    = "reject"
)

// --- Entry roles ---

// Role constants for RawEntry.Role field.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleSystem    = "system"
	RoleTool      = "tool"
	// RoleMedia marks an entry carrying a pasted image (RawEntry.Media). It has
	// no Content: the bytes travel out of band, never in the text stream.
	RoleMedia = "media"
	// RoleTitle carries the title the coding agent itself gave the session, in
	// Content, as RawTitle shapes it: trimmed only, never empty. It is not a
	// turn: an agent revises it as the work changes, and readers keep only the
	// newest. Emit one only when the title changes.
	RoleTitle = "title"
)

// --- One-shot response types ---

// InfoResponse is returned by the `info` subcommand.
type InfoResponse struct {
	ProtocolVersion int             `json:"protocol_version"`
	Name            string          `json:"name"`
	DisplayName     string          `json:"display_name"`
	Version         string          `json:"version"`
	Type            string          `json:"type"` // "session", "vcs", "indexer", "test"
	Capabilities    []string        `json:"capabilities"`
	HookEnvValues   []string        `json:"hook_env_values,omitempty"`
	RequiredEnv     []string        `json:"required_env,omitempty"`
	ServeMode       bool            `json:"serve_mode"`
	SubagentConfig  *SubagentConfig `json:"subagent_config,omitempty"`
	// SkillTargets describes native, project-scoped skill discovery roots. The
	// ox CLI canonicalizes and deduplicates these descriptors before planning,
	// so multiple adapters may safely advertise the same shared target.
	SkillTargets []SkillTarget `json:"skill_targets,omitempty"`
	// RuleTargets describes native, project-scoped rule roots. Rules use the
	// same target descriptor and central inventory as skills; adapters only
	// declare location and format, never install catalog content themselves.
	RuleTargets []SkillTarget `json:"rule_targets,omitempty"`
}

// SkillTarget describes a native asset projection owned by the host. The name
// is retained for protocol-v1 compatibility; Format distinguishes Agent Skills
// trees from flat Markdown rule catalogs. Root is repository-relative;
// absolute and escaping paths are rejected.
type SkillTarget struct {
	Key        string `json:"key"`
	Root       string `json:"root"`
	Format     string `json:"format"`
	Scope      string `json:"scope"`
	LinkPolicy string `json:"link_policy"`
}

// DetectResponse is returned by the `detect` subcommand.
type DetectResponse struct {
	Detected bool   `json:"detected"`
	Reason   string `json:"reason"`
}

// HookParams are passed to install-hooks, check-hooks, and uninstall-hooks.
type HookParams struct {
	RepoRoot string `json:"repo_root"`
	Scope    string `json:"scope"` // "project" or "user"
}

// InstallHooksResponse is returned by `install-hooks`.
type InstallHooksResponse struct {
	Installed bool `json:"installed"`
	// FilesWritten lists the files this install wrote. Each entry MUST be
	// absolute or relative to RepoRoot — see the contract in
	// fileswritten.go. Entries that don't resolve inside the repo are
	// dropped by ox and never staged.
	FilesWritten []string `json:"files_written"`
	// StageOnly lists unchanged, adapter-owned files from an earlier install.
	// The same path constraints apply. Rollback restores only the Git index.
	StageOnly []string `json:"stage_only,omitempty"`
	Hooks     []string `json:"hooks"`
	// Warning reports a partial failure without losing the installed paths.
	Warning string `json:"warning,omitempty"`
}

// CheckHooksResponse is returned by `check-hooks`.
type CheckHooksResponse struct {
	Installed bool     `json:"installed"`
	Scope     string   `json:"scope"`
	HookFiles []string `json:"hook_files"`
	// HasOwnedHooks reports removable adapter-owned entries, including partial
	// or stale installations that do not satisfy Installed.
	HasOwnedHooks bool `json:"has_owned_hooks,omitempty"`
}

// UninstallHooksResponse is returned by `uninstall-hooks`.
type UninstallHooksResponse struct {
	Uninstalled   bool     `json:"uninstalled"`
	FilesModified []string `json:"files_modified"`
}

// RulesParams are passed to install-rules, check-rules, and uninstall-rules.
//
// DEPRECATED — scheduled for removal in ox 0.18.0. The install-rules /
// check-rules / uninstall-rules RPCs were announced in ox 0.6.2 and superseded
// in ox 0.17.0 by RuleTargets. Under the target model an adapter declares only
// where its rules live and in what format, and ox reconciles the content
// centrally from its own catalog — adapters no longer write rule files
// themselves. Declare rule_targets instead. See CapRulesInstaller for the
// compatibility window and why the "Deprecated:" prefix is withheld.
type RulesParams struct {
	RepoRoot string `json:"repo_root"`
	Version  string `json:"version"` // ox version for stamped content
}

// InstallRulesResponse is returned by `install-rules`.
//
// DEPRECATED — scheduled for removal in ox 0.18.0; declare rule_targets
// instead. See RulesParams.
type InstallRulesResponse struct {
	Installed bool `json:"installed"`
	// FilesWritten lists the files this install wrote. Each entry MUST be
	// absolute or relative to RepoRoot — see the contract in
	// fileswritten.go. Entries that don't resolve inside the repo are
	// dropped by ox and never staged.
	FilesWritten []string `json:"files_written"`
}

// CheckRulesResponse is returned by `check-rules`.
//
// DEPRECATED — scheduled for removal in ox 0.18.0; declare rule_targets
// instead. See RulesParams.
type CheckRulesResponse struct {
	Installed bool     `json:"installed"`
	Missing   []string `json:"missing,omitempty"`
	Stale     []string `json:"stale,omitempty"`
	RulesDir  string   `json:"rules_dir"`
}

// UninstallRulesResponse is returned by `uninstall-rules`.
//
// DEPRECATED — scheduled for removal in ox 0.18.0; declare rule_targets
// instead. See RulesParams.
type UninstallRulesResponse struct {
	Uninstalled  bool     `json:"uninstalled"`
	FilesRemoved []string `json:"files_removed"`
}

// CommandsParams are passed to install-commands, check-commands, and uninstall-commands.
type CommandsParams struct {
	RepoRoot string `json:"repo_root"`
	Version  string `json:"version"` // ox version for stamped content
}

// InstallCommandsResponse is returned by `install-commands`.
type InstallCommandsResponse struct {
	Installed bool `json:"installed"`
	// FilesWritten lists the files this install wrote. Each entry MUST be
	// absolute or relative to RepoRoot — see the contract in
	// fileswritten.go. Entries that don't resolve inside the repo are
	// dropped by ox and never staged.
	FilesWritten []string `json:"files_written"`
}

// CheckCommandsResponse is returned by `check-commands`.
type CheckCommandsResponse struct {
	Installed   bool     `json:"installed"`
	Missing     []string `json:"missing,omitempty"`
	Stale       []string `json:"stale,omitempty"`
	CommandsDir string   `json:"commands_dir"`
	Total       int      `json:"total"`
}

// UninstallCommandsResponse is returned by `uninstall-commands`.
type UninstallCommandsResponse struct {
	Uninstalled  bool     `json:"uninstalled"`
	FilesRemoved []string `json:"files_removed"`
}

// SkillsParams are passed to install-skills, check-skills, and uninstall-skills.
type SkillsParams struct {
	RepoRoot string `json:"repo_root"`
	Version  string `json:"version"` // ox version for stamped content
	// Names narrows an install/check operation to explicit skill IDs. Empty
	// selects the adapter's default skill set, so capability-specific playbooks
	// stay opt-in instead of silently arriving in every initialized repository.
	Names []string `json:"names,omitempty"`
	// Bundles selects curated capability groups such as "core". Bundles are
	// the stable user/team-facing install contract; Names remains for repair.
	Bundles []string `json:"bundles,omitempty"`
}

// InstallSkillsResponse is returned by `install-skills`.
type InstallSkillsResponse struct {
	Installed bool `json:"installed"`
	// FilesWritten lists the files this install wrote. Each entry MUST be
	// absolute or relative to RepoRoot — see the contract in
	// fileswritten.go. Entries that don't resolve inside the repo are
	// dropped by ox and never staged.
	FilesWritten []string `json:"files_written"`
	Conflicts    []string `json:"conflicts,omitempty"`
}

// CheckSkillsResponse is returned by `check-skills`.
type CheckSkillsResponse struct {
	Installed bool     `json:"installed"`
	Missing   []string `json:"missing,omitempty"`
	Stale     []string `json:"stale,omitempty"`
	// Conflicts are skill IDs occupied by an unstamped, user-owned SKILL.md.
	// They are deliberately not auto-fixed: overwriting them would destroy a
	// local override. Callers should surface a manual resolution instead.
	Conflicts []string `json:"conflicts,omitempty"`
	SkillsDir string   `json:"skills_dir"`
	Total     int      `json:"total"`
}

// UninstallSkillsResponse is returned by `uninstall-skills`.
type UninstallSkillsResponse struct {
	Uninstalled  bool     `json:"uninstalled"`
	FilesRemoved []string `json:"files_removed"`
	Conflicts    []string `json:"conflicts,omitempty"`
}

// ReadParams are passed to `read` and `read-metadata`.
type ReadParams struct {
	SessionFile string `json:"session_file"`
}

// ReadResult is returned by `read`.
type ReadResult struct {
	Entries  []RawEntry       `json:"entries"`
	Metadata *SessionMetadata `json:"metadata,omitempty"`

	// Skipped counts source records the adapter understood and deliberately
	// did not emit — reasoning blocks, binary payloads, agent bookkeeping.
	//
	// Without it, "this transcript contains nothing worth recording" and "this
	// parser matched nothing in the transcript" produce identical output: zero
	// entries and no error. That ambiguity is what let six adapters ship
	// readers for formats their agent never wrote. A session that reports
	// read 38, emitted 34, skipped 4 is healthy; one reporting emitted 0,
	// skipped 0 against a non-empty transcript is broken, and now says so.
	Skipped int `json:"skipped,omitempty"`
}

// ReadMetadataResult is returned by `read-metadata`.
type ReadMetadataResult struct {
	AgentVersion string `json:"agent_version,omitempty"`
	Model        string `json:"model,omitempty"`
}

// DiagnoseParams are passed to `diagnose`.
type DiagnoseParams struct {
	RepoRoot string `json:"repo_root"`
	Scope    string `json:"scope"`   // "project" or "user"
	Version  string `json:"version"` // ox version for stale-rules detection
}

// DiagnoseResult is returned by `diagnose`.
type DiagnoseResult struct {
	OK     bool            `json:"ok"`
	Issues []DiagnoseIssue `json:"issues"`
}

// DiagnoseIssue is a single diagnostic finding.
//
// Auto-execution policy (per ox-saoy):
//
//   - FixArgv is the structured form preferred for auto-run. Each element
//     is one argv slot; ox calls exec.Command(argv[0], argv[1:]...) without
//     shell interpretation, so spaces and quotes inside arguments survive.
//
//   - Fix is the legacy free-form string form. It remains in the protocol
//     for display purposes (the human-readable instruction shown to the
//     user) but ox will NOT auto-execute it — the lossy strings.Fields
//     splitter mis-parsed quoted arguments and a hijacked PATH plus an
//     arbitrary argv[0] amounted to RCE on `ox doctor --fix --yes`.
//
//   - FixSafe gates auto-execution. Even FixArgv requires FixSafe=true to
//     run; FixSafe=false issues are surfaced as manual instructions only.
//
//   - argv[0] is allowlisted to {"git", "ox"}. Anything else is refused
//     even when FixSafe=true — adapters that need to run other binaries
//     return a display string in Fix instead and rely on the user to run
//     it manually.
//
// Migration: adapters that previously shipped Fix="git checkout main"
// should now ship FixArgv=["git","checkout","main"] AND keep Fix as the
// human-readable display string. Bundled ox adapters (claude-code, codex,
// gemini, opencode, amp, pi, aider, droid) are migrated in the same PR
// as this protocol change.
type DiagnoseIssue struct {
	Slug     string `json:"slug"`
	Severity string `json:"severity"` // "error", "warning", "info"
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	// Fix is a human-readable display string. Not auto-executed.
	Fix string `json:"fix,omitempty"`
	// FixArgv is the structured argv for auto-execution. If empty,
	// the issue is treated as display-only regardless of FixSafe.
	FixArgv []string `json:"fix_argv,omitempty"`
	// FixSafe is true when auto-execution would not surprise the user
	// (e.g. idempotent, reversible). Required for auto-run.
	FixSafe bool `json:"fix_safe"`
}

// --- Session data types ---

// RawEntry represents a single conversation entry from any agent.
type RawEntry struct {
	Timestamp  string `json:"timestamp"` // RFC3339 UTC
	Role       string `json:"role"`      // "user" | "assistant" | "system" | "tool"
	Content    string `json:"content"`
	EID        string `json:"eid,omitempty"` // 5-char alphanumeric entry identifier
	ToolName   string `json:"tool_name,omitempty"`
	ToolInput  string `json:"tool_input,omitempty"`
	ToolOutput string `json:"tool_output,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
	CallID     string `json:"call_id,omitempty"`
	// Media is set only on RoleMedia entries.
	Media *MediaRef `json:"media,omitempty"`
	// Start and End bound the transcript record the entry was written in, when
	// the adapter knows them: Start is the byte offset where the record begins
	// (nil when unknown, since a record can begin at 0), End the offset just
	// past it (0 when unknown). ox places an entry by them: one written before
	// a recording's start, or begun while it was paused, is outside what the
	// recording captures, whatever time it carries.
	Start *int64 `json:"start,omitempty"`
	End   int64  `json:"end,omitempty"`
	// CaptureFrom bounds deferred content whose exact creation position is
	// unknown: the whole interval [CaptureFrom, End) must be on the record.
	// A negative value means the origin is unknown and capture must be held.
	CaptureFrom *int64 `json:"capture_from,omitempty"`
}

// SessionMetadata contains metadata extracted from agent session files.
type SessionMetadata struct {
	AgentVersion string `json:"agent_version,omitempty"`
	Model        string `json:"model,omitempty"`
}

// --- Serve mode wire types ---

// Request is a daemon-to-adapter request in serve mode.
type Request struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// Response is an adapter-to-daemon response in serve mode.
type Response struct {
	ID     int       `json:"id"`
	Result any       `json:"result,omitempty"`
	Error  *RPCError `json:"error,omitempty"`
}

// RPCError is a structured error in serve-mode responses.
type RPCError struct {
	Code    string `json:"code"` // "method_not_found", "invalid_params", "internal_error"
	Message string `json:"message"`
}

// Standard error codes for RPCError.Code.
const (
	ErrCodeMethodNotFound = "method_not_found"
	ErrCodeInvalidParams  = "invalid_params"
	ErrCodeInternalError  = "internal_error"
)

// Event is an adapter-initiated push message (no request ID).
type Event struct {
	Event   string          `json:"event"` // "entries", "terminal_error", "subagent.*"
	AgentID string          `json:"agent_id"`
	Data    json.RawMessage `json:"data"`
}

// EntriesEventData is the data payload for "entries" events.
//
// Seq is a per-session monotonically increasing batch sequence number.
// Daemons use it to gate downstream actions (e.g. terminal_error
// finalize) on "entries up to seq N have been persisted" — defeats the
// race where a terminal_error event arrives before its co-batch
// entries are durable. Adapters older than ProtocolDate=2026-05-01
// emit seq=0; daemons MUST treat 0 as "unknown / don't gate".
type EntriesEventData struct {
	Entries   []RawEntry `json:"entries"`
	NewOffset int64      `json:"new_offset"`
	Seq       int64      `json:"seq,omitempty"`
}

// Event names emitted by adapters.
const (
	EventEntries       = "entries"
	EventTerminalError = "terminal_error"
)

// TerminalErrorSource identifies how a terminal condition was detected.
const (
	TerminalSourceStructured = "structured" // matched a structured JSON field (preferred)
	TerminalSourceRegex      = "regex"      // matched a regex over free text (fallback)
	TerminalSourceExitCode   = "exit_code"  // underlying agent process exited
)

// TerminalErrorData is the data payload for "terminal_error" events.
// Emitted by an adapter when it detects the agent has entered a
// non-recoverable terminal condition (rate limit, quota exceeded,
// banned content, etc.) AND the detection has survived the silence-
// window confirmation. The daemon's terminal-error handler reacts by
// finalizing the session cleanly with a structured StopReason.
//
// EntrySeq matches the Seq of the entries-event batch that contained
// the matched entry; the daemon MUST gate finalize on "entries with
// Seq <= EntrySeq have been persisted" to avoid losing the trailing
// content. EntrySeq=0 means the adapter did not track sequencing
// (older protocol) — daemon falls back to immediate finalize.
//
// ResetsAtRaw is the matched substring verbatim (e.g. "in 3h", "3pm
// local"). ResetsAt is a best-effort parsed absolute timestamp. When
// parsing is ambiguous (no timezone, locale-sensitive AM/PM) the
// adapter MUST leave ResetsAt nil rather than emit a wrong absolute
// time — the UI falls back to ResetsAtRaw verbatim. Both may be empty
// when no reset hint was present in the matched text.
type TerminalErrorData struct {
	Reason      string     `json:"reason"`
	Source      string     `json:"source"` // see TerminalSource* constants
	PatternID   string     `json:"pattern_id,omitempty"`
	RawMessage  string     `json:"raw_message"` // capped at 512 bytes
	ResetsAtRaw string     `json:"resets_at_raw,omitempty"`
	ResetsAt    *time.Time `json:"resets_at,omitempty"`
	EntrySeq    int64      `json:"entry_seq,omitempty"`
	DetectedAt  time.Time  `json:"detected_at"`
	ConfirmedAt time.Time  `json:"confirmed_at"`
}

// --- Serve mode method names ---

const (
	MethodFindSession    = "find-session"
	MethodReadFromOffset = "read-from-offset"
	MethodEndSession     = "end-session"
	MethodShutdown       = "shutdown"
)

// --- Subagent serve mode method names ---

const (
	MethodSpawnSubagent  = "spawn-subagent"
	MethodSubagentStatus = "subagent-status"
	MethodCancelSubagent = "cancel-subagent"
)

// --- Subagent event names ---

const (
	EventSubagentProgress  = "subagent.progress"
	EventSubagentCompleted = "subagent.completed"
	EventSubagentFailed    = "subagent.failed"
)

// --- Subagent worker statuses ---

const (
	WorkerStatusStarting  = "starting"
	WorkerStatusRunning   = "running"
	WorkerStatusCompleted = "completed"
	WorkerStatusFailed    = "failed"
	WorkerStatusCanceled  = "canceled"
	WorkerStatusTimedOut  = "timed_out"
	WorkerStatusCanceling = "canceling"
)

// --- Subagent capability config ---

// SubagentConfig describes the adapter's subagent controller capabilities.
// Returned in InfoResponse when the adapter declares CapSubagentController.
type SubagentConfig struct {
	MaxConcurrent  int      `json:"max_concurrent"`
	Models         []string `json:"models,omitempty"`
	DefaultModel   string   `json:"default_model,omitempty"`
	CredentialHint string   `json:"credential_hint,omitempty"`
}

// --- Subagent serve mode param/result types ---

// SpawnSubagentParams are the params for the spawn-subagent serve method.
type SpawnSubagentParams struct {
	WorkerID   string         `json:"worker_id"`
	AgentID    string         `json:"agent_id"`
	RepoID     string         `json:"repo_id"`
	TeamID     string         `json:"team_id,omitempty"`
	RepoRoot   string         `json:"repo_root"`
	Model      string         `json:"model,omitempty"`
	Task       string         `json:"task"`
	Context    map[string]any `json:"context,omitempty"`
	TimeoutSec int            `json:"timeout_sec,omitempty"`
}

// SpawnSubagentResult is the result for the spawn-subagent serve method.
type SpawnSubagentResult struct {
	WorkerID string `json:"worker_id"`
	Status   string `json:"status"` // "starting"
}

// SubagentStatusParams are the params for the subagent-status serve method.
type SubagentStatusParams struct {
	WorkerID string `json:"worker_id"`
}

// SubagentStatusResult is the result for the subagent-status serve method.
type SubagentStatusResult struct {
	WorkerID     string `json:"worker_id"`
	Status       string `json:"status"`
	StartedAt    string `json:"started_at,omitempty"`
	ElapsedSec   int    `json:"elapsed_sec,omitempty"`
	OutputLines  int    `json:"output_lines,omitempty"`
	LastActivity string `json:"last_activity,omitempty"`
}

// CancelSubagentParams are the params for the cancel-subagent serve method.
type CancelSubagentParams struct {
	WorkerID string `json:"worker_id"`
	Reason   string `json:"reason,omitempty"`
}

// CancelSubagentResult is the result for the cancel-subagent serve method.
type CancelSubagentResult struct {
	WorkerID string `json:"worker_id"`
	Status   string `json:"status"` // "canceling"
}

// --- Subagent event data types ---

// SubagentProgressData is the data payload for "subagent.progress" events.
type SubagentProgressData struct {
	WorkerID    string `json:"worker_id"`
	OutputType  string `json:"output_type"` // "tool_use", "message", "thinking", "error"
	Tool        string `json:"tool,omitempty"`
	Description string `json:"description,omitempty"`
	Offset      int64  `json:"offset,omitempty"`
}

// SubagentCompletedData is the data payload for "subagent.completed" events.
type SubagentCompletedData struct {
	WorkerID      string   `json:"worker_id"`
	ExitCode      int      `json:"exit_code"`
	DurationSec   int      `json:"duration_sec"`
	FilesModified []string `json:"files_modified,omitempty"`
	Summary       string   `json:"summary,omitempty"`
	SessionFile   string   `json:"session_file,omitempty"`
	FinalOffset   int64    `json:"final_offset,omitempty"`
}

// SubagentFailedData is the data payload for "subagent.failed" events.
type SubagentFailedData struct {
	WorkerID    string `json:"worker_id"`
	ExitReason  string `json:"exit_reason"` // "error", "canceled", "timed_out", "adapter_crash"
	ExitCode    int    `json:"exit_code"`
	DurationSec int    `json:"duration_sec"`
	Error       string `json:"error,omitempty"`
	SessionFile string `json:"session_file,omitempty"`
}

// --- Serve mode param/result types ---

// FindSessionParams are the params for the find-session serve method.
type FindSessionParams struct {
	AgentID        string `json:"agent_id"`
	RepoID         string `json:"repo_id"`
	TeamID         string `json:"team_id,omitempty"`
	RepoRoot       string `json:"repo_root"`
	Since          string `json:"since"`                      // RFC3339
	AgentSessionID string `json:"agent_session_id,omitempty"` // native session ID from agent, enables direct file lookup
	// StartedAt is when the recording began (RFC3339 with fraction), for an
	// adapter that judges a transcript by what the recording can capture: the
	// records before the first one stamped after it predate the recording.
	// Empty judges the whole transcript.
	StartedAt string `json:"started_at,omitempty"`
}

// FindSessionResult is the result for the find-session serve method.
type FindSessionResult struct {
	SessionFile string `json:"session_file"`
	Offset      int64  `json:"offset"`
}

// ReadFromOffsetParams are the params for read-from-offset.
type ReadFromOffsetParams struct {
	// RecordingStart keeps Codex from joining a result to an earlier, private call.
	RecordingStart string `json:"recording_start,omitempty"`
	AgentID        string `json:"agent_id"`
	RepoID         string `json:"repo_id"`
	SessionFile    string `json:"session_file"`
	Offset         int64  `json:"offset"`
}

// ReadFromOffsetResult is the result for read-from-offset.
type ReadFromOffsetResult struct {
	Entries   []RawEntry `json:"entries"`
	NewOffset int64      `json:"new_offset"`
}

// ImportSessionParams are the params for the import-session one-shot command.
// It reads an entire session by its native agent session identifier.
type ImportSessionParams struct {
	SessionID string `json:"session_id"` // native session identifier (agent-specific)
	RepoRoot  string `json:"repo_root"`  // project root for context
}

// ImportSessionResult is the result for import-session.
type ImportSessionResult struct {
	Metadata *SessionMetadata `json:"metadata,omitempty"`
	Entries  []RawEntry       `json:"entries"`
}

// CapturePriorParams are the params for the capture-prior one-shot command.
// Each adapter implements its own logic to find and parse the most recent
// (or specified) session from the agent's native storage format.
type CapturePriorParams struct {
	SessionID string `json:"session_id,omitempty"` // native session ID (optional; adapter finds most recent if empty)
	RepoRoot  string `json:"repo_root"`            // project root for session discovery
	AgentID   string `json:"agent_id"`             // ox agent ID for metadata
	Title     string `json:"title,omitempty"`      // optional session title
}

// CapturePriorResult is the result for capture-prior.
type CapturePriorResult struct {
	Entries   []RawEntry       `json:"entries"`
	Metadata  *SessionMetadata `json:"metadata,omitempty"`
	AgentType string           `json:"agent_type"`           // adapter name (e.g., "claude-code")
	SessionID string           `json:"session_id,omitempty"` // resolved native session ID
}

// EndSessionParams are the params for end-session.
type EndSessionParams struct {
	AgentID string `json:"agent_id"`
	RepoID  string `json:"repo_id"`
}

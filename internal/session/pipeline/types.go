// Package pipeline defines types and constants for the session upload pipeline.
//
// The session upload pipeline processes agent session data through these phases:
//
//	Phase 1 (cache): redact secrets -> write raw.jsonl, markdown
//	Phase 2 (ledger): copy files -> LFS upload -> write meta.json -> git commit+push
//
// This package contains the shared types, constants, and pure functions used across
// both phases. It does NOT contain cobra commands, LFS upload logic, or git operations.
package pipeline

import "time"

// Ledger artifact filenames — single source of truth used by both
// the upload path (write) and post-prune path rewrite (read-back).
const (
	LedgerFileRaw          = "raw.jsonl"
	LedgerFileSummaryMD    = "summary.md"
	LedgerFileSessionMD    = "session.md"
	LedgerFilePlan         = "plan.md"             // may contain multiple plans as separate Markdown sections
	LedgerFileContextTrace = "context-trace.jsonl" // context influence trace (what context was provided and what influenced decisions)
	LedgerFileTraceSpans   = "trace-spans.jsonl.gz"
	LedgerFileTraceEvents  = "trace-events.jsonl.gz"
)

// LedgerContentFiles is the canonical ordered list of session artifact
// filenames that are part of a committed session: copied from cache to
// ledger (CopySessionToLedger + SecondaryArtifacts) AND uploaded to LFS
// (internal/lfs.ContentFiles derives from this list).
//
// Previously this list was duplicated across internal/lfs and the copy
// path — a silent drift hazard: adding a new artifact to one location
// and not the other would cause the file to land in the ledger dir but
// never upload to LFS, surfacing days later as a GitLab LFS-objects-
// missing error on an unrelated push.
//
// To add a new session artifact: add its const above and append its
// filename here. Both call sites pick it up automatically.
var LedgerContentFiles = []string{
	LedgerFileRaw,
	LedgerFileSummaryMD,
	LedgerFileSessionMD,
	LedgerFilePlan,
	LedgerFileContextTrace,
	LedgerFileTraceSpans,
	LedgerFileTraceEvents,
}

// IsTraceFile identifies cache-only artifacts. They must be uploaded before a
// pointer is written to the Ledger; generic content-copy paths must skip them.
func IsTraceFile(name string) bool {
	return name == LedgerFileTraceSpans || name == LedgerFileTraceEvents
}

// Result contains outcomes from session processing.
// Populated incrementally: first by processAgentSession (phase 1),
// then by uploadSessionToLedger (phase 2).
type Result struct {
	RawPath          string
	SummaryMDPath    string
	SessionMDPath    string
	EntryCount       int
	PromptsCaptured  int // user turns the recording holds, compared with RecordingState.PromptsSeen
	SecretsRedacted  int
	AgentVersion     string
	Model            string
	Summary          string   // local summary text
	SummaryPrompt    string   // prompt for calling agent to generate full summary
	PlanPath         string   // path to plan.md (empty if no plan captured)
	ContextTracePath string   // path to context-trace.jsonl (empty if no context trace captured)
	SessionName      string   // ledger session folder name (e.g. 2026-02-06T14-32-ryan-Ox7f3a)
	LedgerSessionDir string   // full path to session dir in ledger (empty if upload failed)
	UploadWarning    string   // non-empty when ledger upload failed (explains recovery)
	Held             bool     // held on this machine (session_publishing: manual): never summarized, uploaded, or deleted automatically
	DeletedOnServer  bool     // held because it was deleted on SageOx while it streamed live (implies Held)
	DataWarnings     []string // data quality warnings from validation (reported to agent)
	PRLinkMisses     []string // server-reported repair tasks: linked PRs missing the SageOx-Session trailer, pre-formatted for the agent
	UploadMs         int64    // time spent on LFS upload + git push (ms)

	// LiveSecretWithheld: the live stream left out a part of the session the
	// publication secret scan refused (a secret_withheld gap). Stop says so once.
	LiveSecretWithheld bool
	// EarlierLiveSecretWithheld: an earlier recording's live stream in this
	// project withheld a part and its person was not told yet (its close was
	// left to the daemon, a hook stopped it, or its stop failed).
	EarlierLiveSecretWithheld bool
	// LiveNoticeDirs are the session folders whose owed withheld notices this
	// stop gives. Their marks are cleared only once the stop's output is
	// written, so a stop that fails or prints nothing leaves them owed.
	LiveNoticeDirs []string

	// Adapter-detected terminal-stop metadata, populated by the daemon's
	// terminal-error handler when finalizing a session that the adapter
	// declared dead (rate limit / quota / agent error). All fields are
	// zero when the session ended via normal user-initiated stop.
	StopReason      string
	StopDetail      string
	StopSource      string
	StopPatternID   string
	StopResetsAtRaw string
	StopResetsAt    *time.Time
}

// StartOutput is the JSON output format for session start.
type StartOutput struct {
	Success  bool   `json:"success"`
	Type     string `json:"type"`
	AgentID  string `json:"agent_id"`
	Title    string `json:"title,omitempty"`
	Adapter  string `json:"adapter"`
	Started  string `json:"started"`
	Hint     string `json:"hint,omitempty"`     // suggests how to end recording
	Notice   string `json:"notice,omitempty"`   // one-time notice the agent MUST show to the user
	Guidance string `json:"guidance,omitempty"` // behavioral guidance for the agent during the session
	// Generic adapter fields (omitted for deep adapters)
	SessionFile string   `json:"session_file,omitempty"`
	FormatHint  string   `json:"format_hint,omitempty"`
	NextActions []string `json:"next_actions,omitempty"`
}

// StopOutput is the JSON output format for session stop.
type StopOutput struct {
	Success          bool             `json:"success"`
	Type             string           `json:"type"`
	AgentID          string           `json:"agent_id"`
	Title            string           `json:"title,omitempty"`
	Duration         string           `json:"duration"`
	RawPath          string           `json:"raw_path,omitempty"`
	SummaryMDPath    string           `json:"summary_md_path,omitempty"`
	SessionMDPath    string           `json:"session_md_path,omitempty"`
	PlanPath         string           `json:"plan_path,omitempty"`
	ContextTracePath string           `json:"context_trace_path,omitempty"`
	EntryCount       int              `json:"entry_count,omitempty"`
	SecretsRedacted  int              `json:"secrets_redacted,omitempty"`
	Summary          string           `json:"summary,omitempty"`
	SummaryPrompt    string           `json:"summary_prompt,omitempty"`
	Model            string           `json:"model,omitempty"`
	AgentVersion     string           `json:"agent_version,omitempty"`
	LedgerSessionDir string           `json:"ledger_session_dir,omitempty"` // path to session dir in ledger
	UploadWarning    string           `json:"upload_warning,omitempty"`     // set when ledger upload failed
	Held             bool             `json:"held,omitempty"`               // held on this machine until 'ox session upload'
	DataWarnings     []string         `json:"data_warnings,omitempty"`      // data quality warnings from validation
	PRLinkMisses     []string         `json:"pr_link_misses,omitempty"`     // repair tasks: linked PRs missing the SageOx-Session trailer
	Guidance         string           `json:"guidance,omitempty"`           // behavioral guidance for the agent
	TotalMs          int64            `json:"total_ms,omitempty"`           // wall clock for entire session stop
	Timing           map[string]int64 `json:"timing,omitempty"`             // per-phase breakdown (ms)

	// Where the session landed — without these, a JSON consumer has no way
	// to learn which team/repo a session was recorded under, or its durable
	// view URL. SessionURL is empty when attribution is off or the session's
	// server-side registration is still pending (see sessionLinkOutputs).
	SessionURL string `json:"session_url,omitempty"`
	TeamID     string `json:"team_id,omitempty"`
	TeamName   string `json:"team_name,omitempty"`
	RepoID     string `json:"repo_id,omitempty"`

	// Terminal-stop metadata. Populated only when the session was
	// finalized by the adapter terminal-error path (rate limit etc.),
	// not by a user-initiated stop. StopReason mirrors session.StopReason*
	// constants; StopResetsAt may be nil even when StopResetsAtRaw is set
	// (parsing was ambiguous — UI should fall back to the raw string).
	StopReason      string     `json:"stop_reason,omitempty"`
	StopDetail      string     `json:"stop_detail,omitempty"`
	StopSource      string     `json:"stop_source,omitempty"`
	StopPatternID   string     `json:"stop_pattern_id,omitempty"`
	StopResetsAtRaw string     `json:"stop_resets_at_raw,omitempty"`
	StopResetsAt    *time.Time `json:"stop_resets_at,omitempty"`
}

// RemindOutput is the JSON output format for session remind.
type RemindOutput struct {
	Success bool   `json:"success"`
	Type    string `json:"type"`
	AgentID string `json:"agent_id"`
	Message string `json:"message"`
}

// SummarizeOutput is the JSON output format for session summarize.
type SummarizeOutput struct {
	Success       bool     `json:"success"`
	Type          string   `json:"type"`
	AgentID       string   `json:"agent_id"`
	Summary       string   `json:"summary"`
	KeyActions    []string `json:"key_actions,omitempty"`
	Outcome       string   `json:"outcome,omitempty"`
	TopicsFound   []string `json:"topics_found,omitempty"`
	EntryCount    int      `json:"entry_count"`
	FilePath      string   `json:"file_path,omitempty"`
	SummaryPrompt string   `json:"summary_prompt,omitempty"`
}

// SecondaryArtifacts returns the mapping of ledger filenames to source paths
// from a Result. Used by upload and copy logic to iterate over non-critical files.
func (r *Result) SecondaryArtifacts() map[string]string {
	return map[string]string{
		LedgerFileSummaryMD:    r.SummaryMDPath,
		LedgerFileSessionMD:    r.SessionMDPath,
		LedgerFilePlan:         r.PlanPath,
		LedgerFileContextTrace: r.ContextTracePath,
	}
}

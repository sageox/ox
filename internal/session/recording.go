package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/proc"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/sageox/ox/internal/sessionid"
	"github.com/sageox/ox/internal/trace/model"
)

var (
	// ErrNotRecording is returned when stop is called but no recording is active
	ErrNotRecording = errors.New("not currently recording")

	// ErrAlreadyRecording is returned when start is called but already recording
	ErrAlreadyRecording = errors.New("already recording a session")

	// ErrQuarantinedSessionPath is returned when a new recording would land in
	// the session folder of a quarantined one (session names are minute-granular).
	// The quarantined recording is left untouched and the start is refused.
	ErrQuarantinedSessionPath = errors.New("a quarantined recording occupies this session folder")

	// ErrHeldSessionPath is returned when a new recording would land in the
	// folder of a session held on this machine (session_publishing: manual;
	// names are minute-granular, so a /clear in the same minute collides).
	// Starting there would truncate the held transcript and publish the result.
	ErrHeldSessionPath = errors.New("a held session occupies this session folder")

	// ErrNoLedger is returned when session recording is attempted but no ledger is configured
	ErrNoLedger = errors.New("no ledger configured for this project")

	// ErrRecordingChanged is returned when the recording at a session path is no
	// longer the one the caller loaded. Session names are minute-granular, so a
	// recording restarted within the minute reuses the path of the one it replaced.
	ErrRecordingChanged = errors.New("recording changed")
)

const recordingFile = ".recording.json"

// writeRecordingStateAtomically is a seam for the state persistence failure
// contract. It is deliberately kept beside the state writer rather than the
// callers: a failed checkpoint must be observable by every capture path.
var writeRecordingStateAtomically = fileutil.AtomicWriteJSON

// syncRecordingStateDirectory makes a renamed Cursor checkpoint durable before
// its raw append journal can be removed. Keep errors observable to capture.
var syncRecordingStateDirectory = func(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func syncCursorRecordingDirectory(state *RecordingState) error {
	if state.AdapterName == "cursor" {
		if err := syncRecordingStateDirectory(state.SessionPath); err != nil {
			return fmt.Errorf("sync Cursor recording directory: %w", err)
		}
	}
	return nil
}

// LifecycleAction is the durable timeline action recorded in RecordingState.Lifecycle.
// See ADR-019 (session entity lifecycle).
type LifecycleAction string

const (
	LifecycleActionStart         LifecycleAction = "start"
	LifecycleActionPause         LifecycleAction = "pause"
	LifecycleActionResume        LifecycleAction = "resume"
	LifecycleActionStop          LifecycleAction = "stop"
	LifecycleActionClearFinalize LifecycleAction = "clear-finalize"
	LifecycleActionExpired       LifecycleAction = "expired"
)

// LifecycleEvent is one entry in the durable session-entity timeline. The
// timeline is the single source of truth for what regions of raw.jsonl are
// excluded from upload (see ADR-020). At upload time, paired
// (pause, resume) ranges become redaction rules.
//
// Seq is the raw.jsonl entry sequence number at the moment of the event. It
// is the universal cursor — every adapter writes entries in monotonic seq
// order regardless of its native cursor type (byte offset, entry count, ULID).
//
// Offset is where the agent's transcript ended at a pause or resume, in the
// transcript of Epoch (RecordingState.TranscriptEpoch); 0 when unknown. A
// capture reads what the agent wrote, not what it wrote since the last read,
// so a pause and its resume bound, by position, what was written while paused
// even when it is read only after the resume (OutsideRecording). Fingerprint
// identifies the bytes before Offset, so a transcript rewritten in place
// since is not placed against (checkTranscriptMarks); nil for a position
// recorded before fingerprints existed.
type LifecycleEvent struct {
	Action      LifecycleAction        `json:"action"`
	At          time.Time              `json:"at"`
	Seq         int                    `json:"seq,omitempty"`
	Offset      int64                  `json:"offset,omitempty"`
	Epoch       int                    `json:"epoch,omitempty"`
	Fingerprint *TranscriptFingerprint `json:"fingerprint,omitempty"`
	Reason      string                 `json:"reason,omitempty"`

	// intact is set by checkTranscriptMarks when Fingerprint still names the
	// transcript's bytes. In memory only.
	intact bool
}

// trusted reports whether the event's position may place entries: it has no
// fingerprint to check, or its fingerprint held when last checked.
func (ev LifecycleEvent) trusted() bool {
	return ev.Fingerprint == nil || ev.intact
}

// RecordingState tracks an active recording session.
// Stored in sessions/<session-name>/.recording.json
type RecordingState struct {
	// Trace freezes consent and byte windows at recording start; nil preserves
	// legacy and non-Claude sessions without opting them into trace uploads.
	Trace   *model.Capture `json:"trace_capture,omitempty"`
	AgentID string         `json:"agent_id"`
	// AgentSessionID identifies the native session independently of its file's
	// modification time, including when the daemon retries discovery later.
	// It is the CURRENT native id (the one adapters look up by); the full
	// history of ids this recording has seen lives in NativeSessions.
	AgentSessionID string `json:"agent_session_id,omitempty"`
	// NativeSessions is every native coding-agent session id this recording
	// has observed, appended on each SessionStart via RecordNativeSession and
	// folded into meta.json at finalize. See lfs.SessionMeta.NativeSessions
	// for why it is a list. omitempty so older .recording.json files
	// round-trip unchanged.
	NativeSessions []NativeSession `json:"native_sessions,omitempty"`
	// SessionID is the durable ses_<UUIDv7> recording identity, minted once at
	// StartRecording and reused verbatim by every finalize path (stop, recover,
	// daemon). It exists from t=0 so conversation URLs (/c/<ses_id>) circulated
	// during the live session — commit trailers, PR bodies, plan footers —
	// keep resolving after upload. omitempty: recordings started under an
	// older binary round-trip with an empty ID and fall back to name-based
	// URLs.
	SessionID string `json:"session_id,omitempty"`
	// ContinuedFromSessionID links this recording to the prior recording made
	// for the same native coding-agent session after SessionEnd finalized it.
	// It is a durable ses_<UUID> identity, not a path or agent-instance ID.
	ContinuedFromSessionID string    `json:"continued_from_session_id,omitempty"`
	StartedAt              time.Time `json:"started_at"`
	AdapterName            string    `json:"adapter_name"`
	SessionFile            string    `json:"session_file"` // source file from adapter (Claude Code JSONL)
	OutputFile             string    `json:"output_file"`  // output file being recorded
	SessionPath            string    `json:"session_path"` // path to session folder
	Title                  string    `json:"title,omitempty"`
	EntryCount             int       `json:"entry_count"`
	LastReminderSeq        int       `json:"last_reminder_seq"`
	ReminderInterval       int       `json:"reminder_interval"`
	FilterMode             string    `json:"filter_mode,omitempty"`    // "infra" or "all" - controls event filtering
	WorkspacePath          string    `json:"workspace_path,omitempty"` // git root / project directory
	Branch                 string    `json:"branch,omitempty"`         // git branch at recording start

	// Parent-child session tracking for subagent workflows
	// When a parent spawns subagents, each subagent can report its session
	// back to the parent session for aggregation.
	ParentSessionPath string `json:"parent_session_path,omitempty"` // path to parent's session folder
	ParentAgentID     string `json:"parent_agent_id,omitempty"`     // parent's agent ID (e.g., "Oxa7b3")
	// ParentSessionID is the parent recording's ses_ id, captured when the
	// parent was chosen. The live stream sends it later, by which time the
	// parent may have ended or /clear may have replaced its recording, so it
	// is never looked up again.
	ParentSessionID string `json:"parent_session_id,omitempty"`

	AgentType      string `json:"agent_type,omitempty"`      // original agent type for metadata: "codex", "amp", etc. Falls back to AdapterName if empty.
	StopIncomplete bool   `json:"stop_incomplete,omitempty"` // set when stop returned retry guidance (empty file)
	Model          string `json:"model,omitempty"`           // LLM model for generic adapters where ReadMetadata returns nil
	ParentPID      int    `json:"parent_pid,omitempty"`      // parent agent process ID for liveness detection
	// ParentStartTime is proc.StartTime(ParentPID), stored only under the
	// disposable_machine setting (see ParentStartTimeOf); 0 otherwise. This
	// file outlives the machine, and on the next one ParentPID can name an
	// unrelated process.
	ParentStartTime int64 `json:"parent_start_time,omitempty"`
	SourceOffset    int64 `json:"source_offset,omitempty"` // byte offset in source file for incremental reading
	// Preserve a rejected native source and captured prefix for manual ownership
	// review, but do not keep retrying or publish a mixed-repository session.
	SourceRejected bool `json:"source_rejected,omitempty"`
	// SourceRejectedReason is why the source was rejected, in words a coworker
	// can act on; empty for a quarantine that predates it. SourceRejectedNoticed
	// is set once the agent has been told, so the warning is given once.
	SourceRejectedReason  string `json:"source_rejected_reason,omitempty"`
	SourceRejectedNoticed bool   `json:"source_rejected_noticed,omitempty"`
	// StoodInRepo is committed with the cursor once a capture's ownership
	// check has shown one of the recording's own turns standing in the repo
	// (claudesource.Report). Ownership is decided where the recording began,
	// and this keeps that decision when no byte left can show it: a transcript
	// truncated or replaced since holds none of those turns, and a later turn
	// in /tmp is still this session's. It widens nothing else: another
	// project's turns are passed over one by one whatever it says, and a
	// person's release ignores it.
	StoodInRepo bool `json:"stood_in_repo,omitempty"`
	// Superseded marks a recording whose owner exited and whose agent ID a
	// later conversation took over. It stays on disk for finalization but is no
	// longer the agent's active recording, whatever the started-here registry
	// says about it.
	Superseded bool `json:"superseded,omitempty"`
	// ReleasedByCoworker is set in memory, and never written, while a coworker's
	// explicit 'session recover --release-quarantine' publishes this recording;
	// its ownership checks then use claudesource.ValidateRecordedForRelease. No
	// file can claim it, so a marker cannot widen what capture shares.
	ReleasedByCoworker bool `json:"-"`
	// Committed with SourceOffset, so crash replay restores the same privacy state.
	CommandRedactionVersion  int               `json:"command_redaction_version,omitempty"`
	PendingCommandRedactions map[string]string `json:"pending_command_redactions,omitempty"`
	StartOffset              int64             `json:"start_offset,omitempty"` // source file byte offset when recording started (entries before this are pre-session)
	// StartOffsetKnown distinguishes an intentional byte-zero boundary from
	// older recordings whose zero offset was never bound to a source.
	StartOffsetKnown bool `json:"start_offset_known,omitempty"`
	// LastTitleSHA256 is the digest of the last agent title this recording has
	// seen (written, read while paused, or in effect when it started),
	// committed with SourceOffset: every adapter read resends the title it ends
	// on, and the stream wants one title line per change.
	LastTitleSHA256 string `json:"last_title_sha256,omitempty"`
	// StartTitleSHA256 is the digest of the title already in effect when the
	// recording began (the newest ai-title before StartOffset): the seed a
	// replay from StartOffset starts from, where LastTitleSHA256 has moved on.
	StartTitleSHA256 string `json:"start_title_sha256,omitempty"`
	// TranscriptEpoch counts the transcripts this recording has read: it moves
	// when a vanished or shrunk transcript is replaced by another. Positions in
	// the lifecycle (LifecycleEvent.Offset) are positions in the transcript of
	// their own epoch, and place nothing read from a later one.
	TranscriptEpoch int `json:"transcript_epoch,omitempty"`
	// SourcePrefixSHA256 is the caller-validated hash of source bytes through
	// SourceOffset. A known-zero pending source carries SHA-256 of empty bytes.
	SourcePrefixSHA256 string `json:"source_prefix_sha256,omitempty"`
	// CursorMark pins SourceOffset to the transcript bytes it ends, committed
	// with it (CursorMark).
	CursorMark *CursorMark `json:"cursor_mark,omitempty"`
	Origin     string      `json:"origin,omitempty"`    // session origin: "human", "subagent", "agent" (from agentx.DetectOrigin)
	CacheDir   string      `json:"cache_dir,omitempty"` // cache directory when recording was created (diagnostic breadcrumb)

	// PublishingMode is session_publishing as the CLI resolved it at start
	// (env > user > project > team, contract D13). Crash recovery reads it to
	// hold a manual-mode session, because the process that recovers it — the
	// daemon, doctor, or a later recover — cannot see the CLI's environment.
	PublishingMode string `json:"publishing_mode,omitempty"`

	WatchMode string     `json:"watch_mode,omitempty"` // how entries are captured: "hook" (CLI-driven) or "tail" (daemon-driven)
	StoppedAt *time.Time `json:"stopped_at,omitempty"` // set by ox session stop to signal daemon to finalize
	// StopMark is where the transcript ended when a hook persisted StoppedAt
	// (Offset, Epoch, Fingerprint, as a pause or resume records them; Action
	// is stop). A drain owed after that stop (FinalDrainPending) keeps only
	// what began before it, by position wherever the mark still holds
	// (Place). It is not a lifecycle event: a stop there would close an open
	// pause, unmasking an owed tail written while paused. nil for a stop
	// recorded before stop marks existed, or one that could not measure.
	StopMark *LifecycleEvent `json:"stop_mark,omitempty"`
	// FinalDrainPending says the transcript's tail past the last capture is
	// still owed a read. A hook that persists StoppedAt sets it with StoppedAt
	// unless its own final drain finished (SessionEnd and /clear mark it
	// before the drain, so a hook that dies mid-drain leaves it set). Recovery
	// skips the tail only for StoppedAt without it; otherwise the tail is
	// drained, up to the stop, before the marker is cleared. A CLI stop
	// persists no StoppedAt and needs no flag: recovery never skips a
	// recording it alone stopped.
	FinalDrainPending bool `json:"final_drain_pending,omitempty"`
	// FinalDrainToken names the stop whose drain took on FinalDrainPending
	// last. Two stops can run at once (SessionEnd fires more than once): only
	// the one holding the token may clear the flag, so a stop that drained
	// can never clear a debt a later stop took on and has not settled.
	FinalDrainToken string `json:"final_drain_token,omitempty"`
	// CursorFinalDrainPending keeps an ended native recording recoverable until
	// its exported final turn is complete. It never permits automatic restart.
	CursorFinalDrainPending bool `json:"cursor_final_drain_pending,omitempty"`
	// Cursor prompt hooks can precede JSONL export. Count unique submissions
	// against native terminal rows so an older terminal cannot finalize them.
	CursorPromptGenerations []string `json:"cursor_prompt_generations,omitempty"`
	CursorExpectedTurns     int      `json:"cursor_expected_turns,omitempty"`

	// ADR-020 session pause/resume fields. Lifecycle is the durable timeline of
	// session-entity transitions and is the source of truth for which raw.jsonl
	// seq ranges are excluded from upload. SuspendedAt is the hot-path "is the
	// session currently paused" check; cleared on resume/stop/abort. PauseCount
	// is a monotonic counter for observability. InheritedPause + InheritedFromSession
	// trace a pause that was carried across a /clear boundary.
	Lifecycle            []LifecycleEvent `json:"lifecycle,omitempty"`
	SuspendedAt          *time.Time       `json:"suspended_at,omitempty"`
	PauseCount           int              `json:"pause_count,omitempty"`
	InheritedPause       bool             `json:"inherited_pause,omitempty"`
	InheritedFromSession string           `json:"inherited_from_session,omitempty"`

	// ProducedCommits is the reverse-direction index of commit SHAs authored
	// during this recording. Appended by the post-commit hook; rewritten
	// in place by the post-rewrite hook on amend/rebase. Folded into
	// SessionMeta.ProducedCommits at session stop / finalize. omitempty so
	// older .recording.json files round-trip unchanged.
	ProducedCommits []string `json:"produced_commits,omitempty"`

	// ProducedPlans is the reverse-direction index of plan slugs captured
	// during this recording (e.g. by `ox plan` auto-save). Appended at
	// plan-save time, folded into SessionMeta.ProducedPlans at session stop /
	// finalize — mirrors ProducedCommits. omitempty so older .recording.json
	// files round-trip unchanged.
	ProducedPlans []string `json:"produced_plans,omitempty"`

	// LinkedPRs / LinkedIssues are the GitHub PR and issue references this
	// recording is associated with. Appended by the pre-push hook from the
	// pushed commit range, folded into SessionMeta at stop. omitempty for
	// round-trip with older .recording.json files.
	LinkedPRs    []string `json:"linked_prs,omitempty"`
	LinkedIssues []string `json:"linked_issues,omitempty"`

	// LinkageStatus tracks the upload/notify lifecycle for PR/issue linkage
	// during the active recording. Mirrors lfs.LinkageStatus* values; folded
	// into SessionMeta.LinkageStatus at stop. omitempty for round-trip.
	LinkageStatus string `json:"linkage_status,omitempty"`

	// LifecycleRegistrationState distinguishes a server-confirmed /c link from
	// a locally minted identifier. Recording remains local-first, but callers
	// must not circulate a link the server rejected or never observed.
	LifecycleRegistrationState string `json:"lifecycle_registration_state,omitempty"` // confirmed | pending
	LifecycleRegistrationError string `json:"lifecycle_registration_error,omitempty"`

	// Hook observability: lets `ox session status` show whether hooks are firing
	// and why they're skipping. Without these, a broken recording path (e.g.
	// adapter binary missing, session file not discoverable) looks identical to
	// a healthy idle session — both show EntryCount=0 with no signal of cause.
	HookInvocations int        `json:"hook_invocations,omitempty"` // total afterTool hook calls since recording started
	LastHookStatus  string     `json:"last_hook_status,omitempty"` // stable reason code from last afterTool: "ok", "session-file-not-found", "read-error", etc.
	LastHookAt      *time.Time `json:"last_hook_at,omitempty"`     // timestamp of last afterTool invocation

	// TurnCount is the number of agent response turns observed for this
	// recording. Incremented exactly once per Stop-hook invocation: the Stop
	// phase means "the agent finished responding" and fires once per completed
	// turn, which makes it the only real turn signal ox has.
	//
	// It is NOT EntryCount. EntryCount counts raw.jsonl JSONL entries, of which
	// a single turn can produce dozens. It is also NOT HookInvocations, which
	// counts afterTool calls (i.e. tool uses). Conflating any two of these
	// three produces a draft that publishes on the wrong turn.
	//
	// The increment MUST live in the Stop handler and never in the afterTool
	// handler: afterTool also runs on PostToolUse, so counting there counts
	// tool calls. omitempty so .recording.json files written by older binaries
	// round-trip unchanged.
	TurnCount int `json:"turn_count,omitempty"`

	// PromptsSeen counts the prompts a person sent while this recording ran
	// unpaused, as the agent's own prompt hook reported them (CountPrompt).
	// Finalize compares it with the user turns the recording holds: a reader
	// that drops a record shape writes a smaller session, not an error, and
	// this count is the only thing that knows how many there should be.
	// Counts only, never prompt text or hashes. LastPromptAt and
	// LastPromptSize (the last counted prompt's byte length) let CountPrompt
	// skip a second copy of the same hook. omitempty so older .recording.json
	// files round-trip unchanged.
	PromptsSeen    int        `json:"prompts_seen,omitempty"`
	LastPromptAt   *time.Time `json:"last_prompt_at,omitempty"`
	LastPromptSize int        `json:"last_prompt_size,omitempty"`

	// DraftPublishedAt is set only after a draft placeholder has actually been
	// handed off — the daemon accepted the IPC, or the local commit landed.
	// Nil alongside a non-zero DraftPublishedTurn is the "we tried and it
	// failed" signal that `ox doctor` reports; without the pair, a silently
	// failed publish is indistinguishable from a server that is merely behind.
	DraftPublishedAt *time.Time `json:"draft_published_at,omitempty"`

	// DraftPublishedTurn is the TurnCount at the last SUCCESSFUL publish or
	// refresh. The refresh cadence is measured from it, so a failed refresh
	// does not reset the interval.
	DraftPublishedTurn int `json:"draft_published_turn,omitempty"`

	// DraftAttemptTurn is the TurnCount at the last publish or refresh ATTEMPT,
	// successful or not. Kept separate from DraftPublishedTurn because the two
	// answer different questions and conflating them hid a real failure:
	// DraftPublishedAt is only ever set, never cleared, so a session whose
	// first publish succeeded and whose every later refresh fails would report
	// itself as healthy forever. AttemptTurn > PublishedTurn is the durable
	// "the most recent attempt did not land" signal that `ox doctor` and
	// `ox session status` report.
	DraftAttemptTurn int `json:"draft_attempt_turn,omitempty"`

	// Only an import writes these. The rename of that exact stage commits
	// the prefix. Reading the marker settles it before any caller sees it.
	HistoryStage   int64 `json:"history_stage,omitempty"`
	HistoryEntries int   `json:"history_entries,omitempty"`
}

// UnmarshalJSON reads a recording state, spelling its adapter the way the
// Claude-only checks do (see canonicalRecordingAdapter), so a recording saved
// before that spelling was fixed is checked like any other.
func (r *RecordingState) UnmarshalJSON(data []byte) error {
	type plain RecordingState
	wire := struct {
		*plain
		ResumeOffset int64 `json:"resume_offset"` // written by an older ox
	}{plain: (*plain)(r)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.AdapterName = canonicalRecordingAdapter(r.AdapterName)
	r.migrateResumeOffset(wire.ResumeOffset)
	if r.HistoryStage != 0 {
		if r.HistoryEntries <= 0 || r.HistoryEntries > r.EntryCount {
			return fmt.Errorf("invalid history import checkpoint")
		}
		if _, err := os.Lstat(historyStagePath(r.SessionPath, r.HistoryStage)); err == nil {
			// The importer exited before replacing raw.jsonl. The original
			// positions still govern appends, pauses, retries and publication.
			r.shiftHistoryPositions(-r.HistoryEntries)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("check history import: %w", err)
		}
		r.HistoryStage, r.HistoryEntries = 0, 0
	}
	return nil
}

// migrateResumeOffset moves the one position an older ox saved, the
// transcript's size at the last resume (resume_offset), onto that resume, the
// lifecycle event that carries it now. It bounded titles only: a title
// written before it is still held back (pauseSpan.titleBound). Its pause saved
// no position, so turns are still placed by their time, and a turn written
// before the pause but still unread is captured. Older resumes carried no
// position, so one that has a position was not written by it.
func (r *RecordingState) migrateResumeOffset(resumeOffset int64) {
	if resumeOffset <= 0 {
		return
	}
	for i := len(r.Lifecycle) - 1; i >= 0; i-- {
		if ev := &r.Lifecycle[i]; ev.Action == LifecycleActionResume {
			if ev.Offset == 0 {
				ev.Offset, ev.Epoch = resumeOffset, r.TranscriptEpoch
			}
			return
		}
	}
}

// canonicalRecordingAdapter spells every Claude Code alias "claude-code", the
// name the adapter registry and the Claude-only ownership checks use.
// `ox agent prime` records the agent type, "claude", and every check written
// against "claude-code" silently skipped those recordings. Other adapters keep
// the name their checks were written against.
func canonicalRecordingAdapter(name string) string {
	if canonical := adapters.CanonicalAdapterName(name); canonical == "claude-code" {
		return canonical
	}
	return name
}

// Duration returns how long the recording has been running.
func (r *RecordingState) Duration() time.Duration {
	if r == nil || r.StartedAt.IsZero() {
		return 0
	}
	return time.Since(r.StartedAt)
}

// IsAgentAlive checks if the recording agent's parent process is still running.
// Uses kill(pid, 0) for instant liveness detection.
// Returns true if no PID is recorded (assume alive for backward compat).
//
// This is the OPTIMISTIC predicate — when it cannot tell, it assumes alive.
// isAbandoned (classify.go) is its pessimistic twin: a PID-less marker older
// than ghostHeuristicAge counts as abandoned. Reach for isAbandoned anywhere
// treating a crash tombstone as live would disable a repair forever; reach for
// IsAgentAlive where acting on a session that is actually alive costs more than
// waiting one more cycle.
func (r *RecordingState) IsAgentAlive() bool {
	if r == nil || r.ParentPID <= 0 {
		return true // no PID recorded — assume alive
	}
	return isPIDAlive(r.ParentPID) && !proc.IsReused(r.ParentPID, r.ParentStartTime)
}

// SupersededBy reports whether this recording is one a new conversation need
// not honor: its owner process has exited, and nativeSessionID names a
// conversation that is not the one it records. A recording that outlives its
// agent (after /exit) would otherwise be refused as "already recording" to the
// next conversation under the same agent ID. When the owner is unknown (no PID
// recorded) or either conversation is unknown, nothing can be told, so the
// recording stands; so it does for the same conversation coming back (a resume).
func (r *RecordingState) SupersededBy(nativeSessionID string) bool {
	if r == nil || r.Superseded || r.ParentPID <= 0 || r.IsAgentAlive() {
		return false
	}
	// A recording's PID can be a hook shell that was gone in seconds while its
	// agent runs on (hooks refresh it with each capture). Only one that has also
	// been quiet for the ghost grace period can be taken for abandoned.
	lastSeen := r.StartedAt
	if r.LastHookAt != nil && r.LastHookAt.After(lastSeen) {
		lastSeen = *r.LastHookAt
	}
	if time.Since(lastSeen) < GhostGracePeriod {
		return false
	}
	if nativeSessionID == "" || r.AgentSessionID == "" || nativeSessionID == r.AgentSessionID {
		return false
	}
	for _, native := range r.NativeSessions {
		if native.ID == nativeSessionID {
			return false
		}
	}
	return true
}

// ownerRunning asks the caller's second source whether the agent still runs.
func ownerRunning(opts StartRecordingOptions, existing *RecordingState) bool {
	return opts.OwnerStillRunning != nil && opts.OwnerStillRunning(existing.AgentID)
}

// errNoLongerStale means the recording an eligibility check found abandoned is
// not any more: its owner showed signs of life before it could be retired.
var errNoLongerStale = errors.New("recording is no longer stale")

// retireSupersededRecording takes the exited owner's recording out of the
// agent's active slot. Its transcript is captured first, from the same cursor
// a hook would use: the last answer an agent wrote before it exited may not
// have reached a hook yet, and once the new recording is active nothing else
// captures the old one. The capture is best effort; what it misses stays in the
// native transcript. The marker stays for the daemon or `ox doctor`.
//
// Eligibility is decided again under the state lock that writes the mark: a
// hook can have refreshed the recording since the caller's check, and a live
// agent's recording must stay the agent's own (ErrAlreadyRecording).
func retireSupersededRecording(projectRoot string, old *RecordingState, successorNative string, ownerStillRunning func(string) bool) error {
	drainSupersededTranscript(projectRoot, old)
	err := MutateRecordingStateFile(recordingStatePath(old.SessionPath), func(s *RecordingState) error {
		if s.SessionID != old.SessionID {
			return ErrRecordingChanged
		}
		if !s.SupersededBy(successorNative) || (ownerStillRunning != nil && ownerStillRunning(s.AgentID)) {
			return errNoLongerStale
		}
		s.Superseded = true
		return nil
	})
	switch {
	case errors.Is(err, errNoLongerStale):
		return fmt.Errorf("%w: agent_id=%s started_at=%s", ErrAlreadyRecording, old.AgentID, old.StartedAt.Format(time.RFC3339))
	case err != nil:
		return fmt.Errorf("retire the exited owner's recording: %w", err)
	}
	return nil
}

// drainSupersededTranscript captures what the exited owner's transcript holds
// past its cursor, under the raw.jsonl lock a hook capture also takes. Only a
// recording this machine started is read, and only a transcript that is not
// just what its marker claims: the marker sits in a folder anyone with Ledger
// access can rewrite. See drainableSource.
func drainSupersededTranscript(projectRoot string, old *RecordingState) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// no MarkStatus: a hook refreshes a dead parent_pid with its own agent's,
	// which would make the exited owner look alive again
	err := fileutil.WithFileLock(ctx, filepath.Join(old.SessionPath, "raw.jsonl"), func() error {
		// judged under the lock, on what is on disk now: a capture that held it
		// first may have bound a different transcript
		cur, err := LoadRecordingStateForAgent(projectRoot, old.AgentID)
		if err != nil || cur == nil || cur.SessionID != old.SessionID {
			return nil
		}
		if !drainableSource(cur) {
			slog.Debug("exited owner's transcript not captured: no trusted local binding", "agent_id", cur.AgentID, "session_id", cur.SessionID)
			return nil
		}
		// Settled pins the read to the file just judged: were it gone or shorter
		// than the cursor, the capture would go looking for another transcript
		// for this agent and append that to a recording it does not belong to.
		info, err := os.Stat(cur.SessionFile)
		if err != nil {
			return nil
		}
		_, err = CaptureHookEntries(ctx, projectRoot, old.AgentID, old.SessionPath, old.SessionID, HookCaptureOptions{
			Transcript: &HookTranscript{},
			Settled:    SettledSource{Path: cur.SessionFile, Size: info.Size()},
		})
		return err
	})
	if err != nil {
		slog.Warn("could not capture the exited owner's last records before replacing its recording",
			"agent_id", old.AgentID, "session_id", old.SessionID, "error", err)
	}
}

// drainableSource reports whether st's transcript may be read for a recording
// that is being retired: a recording this machine started, whose transcript a
// local hook bound (bindHookTranscript). Only the binding is trusted. The
// marker's transcript path, workspace and conversation ID can all be edited by
// a Ledger writer, so checking a file against them proves nothing: a rewritten
// marker could name another project's conversation. A recording no hook bound
// is left undrained for the daemon or 'ox doctor' to finalize.
func drainableSource(st *RecordingState) bool {
	if adapters.CanonicalAdapterName(st.AdapterName) != "claude-code" || st.SessionFile == "" {
		return false
	}
	entry, registered, err := lookupStartedRecording(st.SessionPath, st.SessionID)
	if err != nil || !registered {
		return false
	}
	return entry.Source != "" && entry.Source == canonicalPath(st.SessionFile)
}

// IsSuspended reports whether the recording is paused (ADR-020). Capture
// continues locally while suspended, but the paused range is excluded from
// upload, so surfaces must not present a paused session as recording.
func (r *RecordingState) IsSuspended() bool {
	return r != nil && r.SuspendedAt != nil
}

// ParentStartTimeOf returns the value to store as ParentStartTime for pid: its
// start time under the disposable_machine setting, otherwise 0, which leaves
// liveness checks on the PID alone.
func ParentStartTimeOf(pid int) int64 {
	if !config.DisposableMachineEnabled() {
		return 0
	}
	start, _ := proc.StartTime(pid)
	return start
}

// AmpStartsAtPrompt reports whether an Amp recording starts at the sidecar
// line of the prompt that began it (sageox/ox#1318). The ox-bridge plugin
// writes that prompt before the model runs `ox agent prime`, so StartOffset
// alone bounds such a recording: dropping its entries older than StartedAt
// would drop the prompt. Amp recordings from before prime set the boundary
// keep the StartedAt filter.
func (r *RecordingState) AmpStartsAtPrompt() bool {
	return r.AdapterName == "amp" && r.StartOffsetKnown && r.SessionFile != ""
}

// IsSubagent returns true if this session was spawned by a parent agent.
// Checks both explicit parent tracking and environment-detected origin.
func (r *RecordingState) IsSubagent() bool {
	if r == nil {
		return false
	}
	return r.ParentSessionPath != "" || r.Origin == "subagent"
}

// NativeSession is the per-recording native session id record. Defined in
// lfs so meta.json and the raw.jsonl header share one type; aliased here so
// recording-side code reads naturally.
type NativeSession = lfs.NativeSession

// RecordNativeSession notes that the agent reported native session id at
// time at (source is the agent's SessionStart reason, or "" when it gave
// none). Dedups by id — a repeat sighting advances LastSeen — and makes id
// the current AgentSessionID so adapter lookups follow the agent across a
// /clear that re-primes into this same recording. Empty ids are a no-op:
// agents without a native id record an empty list, never an error.
func (r *RecordingState) RecordNativeSession(id, source string, at time.Time) {
	if r == nil || id == "" {
		return
	}
	previousCount := len(r.NativeSessions)
	r.NativeSessions = lfs.RecordNativeSession(r.NativeSessions, id, source, at)
	r.AgentSessionID = id
	if len(r.NativeSessions) > previousCount {
		r.recordTraceBoundary("native-session", at, id)
	}
}

// ReadRecordingStateFile reads the .recording.json inside sessionDir. Unlike
// LoadRecordingState* it does not search — it is for callers that already
// hold a session directory (the daemon's finalize path) and want the state
// only if it is still there. Returns nil, nil when the file does not exist.
func ReadRecordingStateFile(sessionDir string) (*RecordingState, error) {
	statePath := recordingStatePath(sessionDir)
	data, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read recording state file=%s: %w", statePath, err)
	}
	state, err := ParseRecordingState(statePath, data)
	if err != nil {
		return nil, fmt.Errorf("parse recording state file=%s: %w", statePath, err)
	}
	return state, nil
}

// recordingRepairLockTimeout bounds how long a reader waits to self-repair a
// marker; repair is best effort, so a busy writer just means the next read retries.
const recordingRepairLockTimeout = 250 * time.Millisecond

// decodeRecordingState decodes the first complete JSON object in data and
// reports whether non-whitespace bytes follow it. Older ox versions overwrote
// the marker in place, leaving the tail of a longer document after a shorter one.
func decodeRecordingState(data []byte) (state *RecordingState, hasTrailing bool, err error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	state = &RecordingState{}
	if err := dec.Decode(state); err != nil {
		return nil, false, err
	}
	return state, len(bytes.TrimSpace(data[dec.InputOffset():])) > 0, nil
}

// ParseRecordingState parses the contents of the .recording.json at path.
// Trailing bytes after the first complete object are ignored, and the file is
// rewritten atomically so the next read is clean. Repair never fails the read.
func ParseRecordingState(path string, data []byte) (*RecordingState, error) {
	state, hasTrailing, err := decodeRecordingState(data)
	if err != nil {
		return nil, err
	}
	if hasTrailing {
		repairRecordingState(path)
	}
	return state, nil
}

// repairRecordingState rewrites a marker that carries a stale tail. It re-reads
// under the state lock so a concurrent writer's newer state is never replaced.
func repairRecordingState(path string) {
	err := fileutil.WithFileLockTimeout(context.Background(), path, recordingRepairLockTimeout, func() error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		state, hasTrailing, err := decodeRecordingState(data)
		if err != nil || !hasTrailing {
			return err
		}
		if err := fileutil.AtomicWriteJSON(path, state, 0600); err != nil {
			return err
		}
		slog.Info("repaired recording state with trailing bytes", "path", path)
		return nil
	})
	if err != nil {
		slog.Debug("could not repair recording state", "path", path, "err", err)
	}
}

// recordingStatePath returns the path to .recording.json for the given session folder.
func recordingStatePath(sessionPath string) string {
	return filepath.Join(sessionPath, recordingFile)
}

// SaveRecordingState persists recording state to the session folder.
//
// This is a whole-file write of the caller's copy and takes no lock, so it is
// for creating a recording or writing a fresh copy under its already-held
// state lock only. Once a recording is live, hooks and the watcher commit the
// capture cursor and the pending credential-redaction checkpoint
// under the state lock; saving a copy loaded before such a commit silently
// reverts both -- the cursor regresses and a pending redaction is forgotten, so
// the matching credential output is written unredacted. Change a live recording
// through UpdateRecordingStateAt / UpdateRecordingStateForAgent instead.
func SaveRecordingState(projectRoot string, state *RecordingState) error {
	if projectRoot == "" {
		return fmt.Errorf("%w: project root", ErrEmptyPath)
	}
	if state == nil {
		return ErrNilState
	}
	if state.SessionPath == "" {
		return fmt.Errorf("%w: session path", ErrEmptyPath)
	}

	// ensure session directory exists
	if err := os.MkdirAll(state.SessionPath, 0755); err != nil {
		return fmt.Errorf("create session dir=%s: %w", state.SessionPath, err)
	}

	// TODO(server-side): move to server-side for MVP+1; client should not write to ledger directly.
	statePath := recordingStatePath(state.SessionPath)
	// Publish a complete snapshot on a new inode. Concurrent in-place writes
	// can otherwise leave the tail of a longer JSON object after a shorter one.
	if err := writeRecordingStateAtomically(statePath, state, 0600); err != nil {
		return fmt.Errorf("write recording state file=%s: %w", statePath, err)
	}

	return syncCursorRecordingDirectory(state)
}

// LoadRecordingState loads active recording state by searching for .recording.json
// in session folders under the sessions directory.
// Returns nil, nil if no recording state exists.
func LoadRecordingState(projectRoot string) (*RecordingState, error) {
	if projectRoot == "" {
		return nil, fmt.Errorf("%w: project root", ErrEmptyPath)
	}

	for _, sessionsDir := range sessionsSearchPaths(projectRoot) {
		entries, err := os.ReadDir(sessionsDir)
		if err != nil {
			continue // directory doesn't exist, try next
		}

		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}

			recordingPath := filepath.Join(sessionsDir, entry.Name(), recordingFile)
			data, err := os.ReadFile(recordingPath)
			if err != nil {
				continue // no .recording.json in this session folder
			}

			state, err := ParseRecordingState(recordingPath, data)
			if err != nil {
				continue // invalid JSON, skip
			}
			if state.SourceRejected || state.Superseded {
				continue // held for review or retired, not recording
			}

			return state, nil
		}
	}

	return nil, nil // no recording state found
}

// walkRecordingStates decodes every .recording.json under the project's session
// search paths, deduplicating by canonical file path, and hands each decoded
// state to visit. Returning false from visit stops the walk immediately.
func walkRecordingStates(projectRoot string, strict bool, visit func(*RecordingState) bool) error {
	return walkRecordingMarkers(projectRoot, strict, func(_ string, state *RecordingState) bool { return visit(state) })
}

// walkRecordingMarkers is walkRecordingStates, also handing visit the folder
// each marker was found in.
//
// strict decides what an unreadable or unparseable marker means, and the two
// answers are both correct for their caller. A lenient walk is enumerating
// sessions to report on, so one corrupt file must never hide every other
// recording. A strict walk is answering "does a live coworker own this
// repository right now", and has to fail closed: a marker it cannot read might
// belong to a session that is reading these very files, and converging
// underneath one is the exact failure the question exists to prevent.
func walkRecordingMarkers(projectRoot string, strict bool, visit func(dir string, state *RecordingState) bool) error {
	if projectRoot == "" {
		return fmt.Errorf("%w: project root", ErrEmptyPath)
	}

	seen := make(map[string]struct{}) // deduplicate by canonical recording file path

	for _, sessionsDir := range sessionsSearchPaths(projectRoot) {
		entries, err := os.ReadDir(sessionsDir)
		if err != nil {
			if strict && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("inspect recording directory %s: %w", sessionsDir, err)
			}
			continue
		}

		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}

			recordingPath := filepath.Join(sessionsDir, entry.Name(), recordingFile)
			canonicalKey := recordingPath
			if resolved, resolveErr := filepath.EvalSymlinks(recordingPath); resolveErr == nil {
				canonicalKey = resolved
			}
			if _, ok := seen[canonicalKey]; ok {
				continue
			}

			data, readErr := os.ReadFile(recordingPath)
			if readErr != nil {
				if strict && !errors.Is(readErr, os.ErrNotExist) {
					return fmt.Errorf("read recording state %s: %w", recordingPath, readErr)
				}
				continue
			}

			state, unmarshalErr := ParseRecordingState(recordingPath, data)
			if unmarshalErr != nil {
				if strict {
					return fmt.Errorf("parse recording state %s: %w", recordingPath, unmarshalErr)
				}
				continue
			}

			seen[canonicalKey] = struct{}{}
			if !visit(filepath.Join(sessionsDir, entry.Name()), state) {
				return nil
			}
		}
	}

	return nil
}

// LoadAllRecordingStates returns all active recording states by searching for
// .recording.json in session folders. Unlike LoadRecordingState which returns
// only the first match, this returns all concurrent recordings (e.g., from
// multiple worktrees or agents). Markers it cannot read or parse are skipped.
func LoadAllRecordingStates(projectRoot string) ([]*RecordingState, error) {
	var states []*RecordingState
	if err := walkRecordingStates(projectRoot, false, func(state *RecordingState) bool {
		states = append(states, state)
		return true
	}); err != nil {
		return nil, err
	}
	return states, nil
}

// LoadRecordingStateForAgent loads recording state for a specific agent.
// Returns nil, nil if no recording for that agent exists.
// Use this instead of LoadRecordingState when you have an agent ID to avoid
// accidentally operating on another concurrent agent's recording.
//
// A quarantined recording (SourceRejected) is quarantined for ownership review and is
// not the agent's active recording: it neither captures nor blocks a new one,
// so the agent's next recording can start while it waits. Use
// LoadQuarantinedRecordingsForAgent to find it.
//
// A marker in a folder a repository writer controls (the Ledger checkout, the
// legacy sessions/ folder) can reuse an active agent's ID, and even its
// recording's folder and session ID. When more than one marker names the agent,
// the one ox started here (started_recordings.go) is the agent's recording;
// among those, a live one before one kept for recovery (preferLive), then the
// newest, so a held recording that recovery is releasing never takes the
// active slot from the recording that replaced it.
func LoadRecordingStateForAgent(projectRoot, agentID string) (*RecordingState, error) {
	state, _, err := LoadAgentRecording(projectRoot, agentID)
	return state, err
}

// LoadAgentRecording is LoadRecordingStateForAgent, also reporting whether
// that recording is this machine's own (isLocalMarker). Only such a recording
// decides that the agent is recording: a marker a repository or Ledger writer
// controls is never live for StartRecording or prime, whatever it claims, and
// never displaces one of this machine's own. With the registry unreadable,
// only a marker in a folder only ox writes counts as this machine's own.
func LoadAgentRecording(projectRoot, agentID string) (state *RecordingState, local bool, err error) {
	if agentID == "" {
		return nil, false, fmt.Errorf("%w: agent ID", ErrEmptyPath)
	}
	var dirs []string
	var candidates []*RecordingState
	if err := walkRecordingMarkers(projectRoot, false, func(dir string, s *RecordingState) bool {
		if s.AgentID == agentID && !s.SourceRejected && !s.Superseded {
			dirs = append(dirs, dir)
			candidates = append(candidates, s)
		}
		return true
	}); err != nil {
		return nil, false, err
	}
	if len(candidates) == 0 {
		return nil, false, nil
	}
	s := candidates[0]
	known, regErr := loadStartedRecordings()
	if regErr != nil {
		// Fail closed toward the folders a writer controls: with nothing to
		// show what ox started here, only a marker in a folder only ox writes
		// is this machine's own (isLocalMarker with no registry).
		warnRegistryUnreadable(agentID)
		known = nil
	}
	var ownDirs []string
	var own []*RecordingState
	for i, c := range candidates {
		if isLocalMarker(projectRoot, known, dirs[i], c) {
			ownDirs, own = append(ownDirs, dirs[i]), append(own, c)
		}
	}
	local = len(own) > 0
	if local {
		// a marker this machine never started cannot displace one it did,
		// live or not: it is preferred among this machine's own alone
		_, own = preferLive(ownDirs, own)
		s = own[0]
		for _, c := range own[1:] {
			if c.StartedAt.After(s.StartedAt) {
				s = c
			}
		}
	}
	if s.CacheDir != "" && s.CacheDir != paths.CacheDir() {
		slog.Debug("recording found in different cache dir",
			"agent_id", agentID,
			"recording_cache_dir", s.CacheDir,
			"current_cache_dir", paths.CacheDir(),
		)
	}
	return s, local, nil
}

// preferLive drops the stopped recordings from candidates when one is still
// live. A stop that could not drain its tail keeps its marker for recovery
// (FinalDrainPending), and the agent can start its next recording beside it
// (a /clear continues in a recording of its own): every lookup by agent then
// means the live one. Only stopped ones left, they stand as they are.
func preferLive(dirs []string, candidates []*RecordingState) ([]string, []*RecordingState) {
	var liveDirs []string
	var live []*RecordingState
	for i, c := range candidates {
		if c.StoppedAt == nil {
			liveDirs, live = append(liveDirs, dirs[i]), append(live, c)
		}
	}
	if len(live) == 0 {
		return dirs, candidates
	}
	return liveDirs, live
}

// LoadLocalRecordingStates is LoadAllRecordingStates limited to this
// machine's own recordings (isLocalMarker): what decides whether a recording
// is live for an agent. A marker a repository or Ledger writer controls that
// ox never started here is not one of them. With the registry unreadable,
// only markers in folders only ox writes are returned.
func LoadLocalRecordingStates(projectRoot string) ([]*RecordingState, error) {
	if _, err := loadStartedRecordings(); err != nil {
		warnRegistryUnreadable("")
		var local []*RecordingState
		if err := walkRecordingMarkers(projectRoot, false, func(dir string, s *RecordingState) bool {
			if !inWriterControlledDir(projectRoot, dir) {
				local = append(local, s)
			}
			return true
		}); err != nil {
			return nil, err
		}
		return local, nil
	}
	markers, err := LoadRecordingMarkers(projectRoot)
	if err != nil {
		return nil, err
	}
	var local []*RecordingState
	for _, m := range markers {
		if m.Started || !inWriterControlledDir(projectRoot, m.Dir) {
			local = append(local, m.State)
		}
	}
	return local, nil
}

// registryUnreadableOnce keeps the registry's degradation to one log line per
// process: every lookup by agent meets it while it lasts.
var registryUnreadableOnce sync.Once

// warnRegistryUnreadable logs, once, that ox cannot read which recordings it
// started here (started_recordings.go), so only markers in folders only ox
// writes count as this machine's own until it can.
func warnRegistryUnreadable(agentID string) {
	registryUnreadableOnce.Do(func() {
		slog.Warn("recording_registry_unreadable", "agent_id", agentID)
	})
}

// isLocalMarker reports whether the marker found in dir is this machine's
// own: one ox started here (known, nil when the registry cannot be read), or
// one in a folder no repository or Ledger writer controls (an ox cache only ox
// writes, as for a recording an older ox started before the registry existed).
func isLocalMarker(projectRoot string, known map[startedKey]startedRecording, dir string, st *RecordingState) bool {
	if _, ok := startedHere(known, dir, st); ok {
		return true
	}
	return !inWriterControlledDir(projectRoot, dir)
}

// inWriterControlledDir reports whether the session folder dir sits where a
// repository or Ledger writer can put markers (started_recordings.go): the
// Ledger checkout's session cache, or the legacy sessions/ folder.
func inWriterControlledDir(projectRoot, dir string) bool {
	return slices.Contains(writerControlledSessionsDirs(projectRoot), canonicalPath(filepath.Dir(dir)))
}

// writerControlledSessionsDirs are the canonical sessions folders a repository
// or Ledger writer can put files in: the legacy sessions/ folder and the
// Ledger checkout's session cache.
func writerControlledSessionsDirs(projectRoot string) []string {
	controlled := []string{canonicalPath(filepath.Join(projectRoot, "sessions"))}
	if repoID := getRepoIDFromProject(projectRoot); repoID != "" {
		if ep := getProjectEndpoint(projectRoot); ep != "" {
			if base := paths.LedgerSessionCacheBase(repoID, ep); base != "" {
				controlled = append(controlled, canonicalPath(filepath.Join(base, "sessions")))
			}
		}
	}
	return controlled
}

// OwesTailToRecovery reports a recording a stop kept only so recovery can
// drain its transcript's tail: stopped, and still owing that read. It no
// longer captures, so it does not keep the agent from recording again.
func (r *RecordingState) OwesTailToRecovery() bool {
	return r != nil && r.StoppedAt != nil && r.FinalDrainPending
}

// LoadQuarantinedRecordingsForAgent returns the agent's recordings held back for
// ownership review, newest first. They keep their captured data and marker.
func LoadQuarantinedRecordingsForAgent(projectRoot, agentID string) ([]*RecordingState, error) {
	if agentID == "" {
		return nil, fmt.Errorf("%w: agent ID", ErrEmptyPath)
	}
	var held []*RecordingState
	if err := walkRecordingMarkers(projectRoot, false, func(dir string, s *RecordingState) bool {
		if s.AgentID == agentID && s.SourceRejected && trustedQuarantineMarker(projectRoot, dir, s) {
			held = append(held, s)
		}
		return true
	}); err != nil {
		return nil, err
	}
	sort.SliceStable(held, func(i, j int) bool { return held[i].StartedAt.After(held[j].StartedAt) })
	return held, nil
}

// CountHeldBackRecordings returns how many recordings in projectRoot are held
// back for ownership review: the ones 'ox doctor' lists and a release by name
// can act on, whichever AI coworker made them and whichever ox version held
// them back.
func CountHeldBackRecordings(projectRoot string) (int, error) {
	held := 0
	err := walkRecordingMarkers(projectRoot, false, func(dir string, s *RecordingState) bool {
		if s.SourceRejected && trustedQuarantineMarker(projectRoot, dir, s) {
			held++
		}
		return true
	})
	return held, err
}

// LoadQuarantinedRecordingNamed returns the quarantined recording in the session
// folder named name, or nil when there is none. It reads only the caches ox
// writes recordings to: markers in the in-repo legacy sessions/ folder are
// skipped, since anyone who can commit to the repository controls them and ox
// never quarantines there. A marker whose SessionPath names a folder other than
// the one it was found in is skipped too.
func LoadQuarantinedRecordingNamed(projectRoot, name string) (*RecordingState, error) {
	if name == "" {
		return nil, fmt.Errorf("%w: session name", ErrEmptyPath)
	}
	var found *RecordingState
	err := walkRecordingMarkers(projectRoot, false, func(dir string, state *RecordingState) bool {
		if !state.SourceRejected || filepath.Base(dir) != name || !trustedQuarantineMarker(projectRoot, dir, state) {
			return true
		}
		found = state
		return false
	})
	return found, err
}

// trustedQuarantineMarker reports whether a quarantined marker found in dir
// may be released or discarded: it lives in a cache ox writes, not the in-repo
// legacy sessions/ folder anyone who can commit controls, and its SessionPath
// names dir itself.
func trustedQuarantineMarker(projectRoot, dir string, state *RecordingState) bool {
	if filepath.Clean(filepath.Dir(dir)) == filepath.Clean(filepath.Join(projectRoot, "sessions")) {
		return false
	}
	return samePath(dir, state.SessionPath)
}

// samePath reports whether a and b name the same existing file or directory.
func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ai, aErr := os.Stat(a)
	bi, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && os.SameFile(ai, bi)
}

// LoadRecordingStateForWorkspace finds the recording whose WorkspacePath
// matches the given workspace. Returns nil, nil if no match.
// Use this for human (non-agent) commits where SAGEOX_AGENT_ID is not set —
// it avoids picking a random session from a different worktree.
// Resolves symlinks before comparing to handle macOS /tmp→/private/tmp
// and git worktree symlink differences.
func LoadRecordingStateForWorkspace(projectRoot, workspace string) (*RecordingState, error) {
	if workspace == "" {
		return nil, fmt.Errorf("%w: workspace", ErrEmptyPath)
	}
	// resolve symlinks for the lookup key (macOS: /tmp → /private/tmp)
	resolvedWorkspace := workspace
	if r, err := filepath.EvalSymlinks(workspace); err == nil {
		resolvedWorkspace = r
	}
	states, err := LoadAllRecordingStates(projectRoot)
	if err != nil {
		return nil, err
	}
	// a stopped recording kept for recovery is never the workspace's recording
	// while a live one is (preferLive)
	sort.SliceStable(states, func(i, j int) bool { return states[i].StoppedAt == nil && states[j].StoppedAt != nil })
	for _, s := range states {
		if s.SourceRejected || s.Superseded {
			continue // held for review or retired, not recording
		}
		candidate := s.WorkspacePath
		if r, err := filepath.EvalSymlinks(candidate); err == nil {
			candidate = r
		}
		if candidate == resolvedWorkspace {
			return s, nil
		}
	}
	return nil, nil
}

// IsRecordingForAgent checks if a specific agent has an active recording.
func IsRecordingForAgent(projectRoot, agentID string) bool {
	state, _ := LoadRecordingStateForAgent(projectRoot, agentID)
	return state != nil
}

// ClearRecordingStateForAgent removes recording state for a specific agent only.
// Safe for concurrent use: only touches this agent's .recording.json.
func ClearRecordingStateForAgent(projectRoot, agentID string) error {
	state, err := LoadRecordingStateForAgent(projectRoot, agentID)
	if err != nil {
		return err
	}
	if state == nil {
		return nil // idempotent: nothing to clear
	}
	return ClearRecordingStateAt(state.SessionPath, state.SessionID)
}

// ClearRecordingStateAt removes the recording sessionID stored under sessionPath
// and no other. Finalizers call it while still holding the capture lock, naming
// the recording they just processed: an agent lookup made after the lock is
// released can find -- and delete -- a recording that replaced it in the
// meantime. The path alone is not an identity either: session names are
// minute-granular, so a recording restarted within the minute reuses it.
//
// The remove runs under the state lock so it cannot land between a concurrent
// updater's read and its atomic write, which would bring the file straight back
// as a ghost recording. Idempotent.
func ClearRecordingStateAt(sessionPath, sessionID string) error {
	if sessionPath == "" {
		return fmt.Errorf("%w: session path", ErrEmptyPath)
	}
	statePath := recordingStatePath(sessionPath)
	err := fileutil.WithFileLock(context.Background(), statePath, func() error {
		data, err := os.ReadFile(statePath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read recording state file=%s: %w", statePath, err)
		}
		// An unparseable state identifies nothing and is cleared as before; a
		// readable one naming another recording is not ours to remove.
		var current RecordingState
		if json.Unmarshal(data, &current) == nil && current.SessionID != sessionID {
			return nil
		}
		if err := os.Remove(statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove recording state file=%s: %w", statePath, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// the folder no longer holds sessionID either way; best effort, since a
	// stale entry names a marker that is gone and so matches nothing
	if err := forgetStartedRecording(sessionPath, sessionID); err != nil {
		slog.Debug("could not prune started recording", "session_id", sessionID, "session", filepath.Base(sessionPath), "error", err)
	}
	return nil
}

// AppendProducedPlan records a plan slug on the recording at sessionPath — the
// reverse-direction index folded into SessionMeta.ProducedPlans at stop. Dedups
// by slug. Best-effort by contract: a session whose recording has already been
// stopped is a no-op, not an error.
//
// Keyed on sessionPath rather than an agent id so a caller that resolved its
// recording by workspace (no SAGEOX_AGENT_ID) can still record the link, and so
// the forward and reverse links always name the same session.
//
// The load happens HERE, immediately before the write, and that placement is
// load-bearing twice over:
//
//   - Resurrection. SaveRecordingState does an unconditional MkdirAll+write, so
//     handing it a state captured earlier RECREATES a .recording.json that
//     `ox session stop` deleted in the meantime. The revived recording is
//     permanent — ghost cleanup skips sessions whose raw.jsonl is an LFS
//     pointer, which is exactly what a finalized session has — and StartRecording
//     then refuses that agent forever with ErrAlreadyRecording. Reading the file
//     first and treating "not there" as done makes that unrepresentable.
//   - Lost update. .recording.json is a whole-file JSON rewrite shared with the
//     hook path (EntryCount, SourceOffset, TurnCount, ProducedCommits, LinkedPRs).
//     Writing back a struct loaded before an intervening plan save reverts every
//     field a concurrent hook touched, and because the ledger auto-resolves
//     sessions/ conflicts to the local side, that stripping propagates to origin
//     and erases the fields for the whole team — the failure `make
//     check-session-meta-rmw` already guards against on sessions/*/meta.json
//     (ox-q42i, GH #710). Reload-then-write keeps the window at ~0, matching
//     UpdateRecordingStateForAgent and every other writer in the codebase.
func AppendProducedPlan(projectRoot, sessionPath, slug string) error {
	if projectRoot == "" {
		return fmt.Errorf("%w: project root", ErrEmptyPath)
	}
	if sessionPath == "" || slug == "" {
		return nil
	}

	// Read-modify-write under the state lock. "Reload right before writing"
	// only narrows the window; a capture batch that commits its cursor and
	// redaction checkpoint inside it would still be reverted.
	statePath := recordingStatePath(sessionPath)
	err := MutateRecordingStateFile(statePath, func(state *RecordingState) error {
		for _, existing := range state.ProducedPlans {
			if existing == slug {
				return nil // already recorded
			}
		}
		state.ProducedPlans = append(state.ProducedPlans, slug)
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil // recording already stopped — do NOT recreate it
	}
	if err != nil {
		return fmt.Errorf("update recording state file=%s: %w", statePath, err)
	}
	return nil
}

// ClearRecordingState removes the recording state file from the session folder.
// Note: returns first-match state. Use ClearRecordingStateForAgent in agent-context
// code to avoid clearing another concurrent agent's recording.
func ClearRecordingState(projectRoot string) error {
	if projectRoot == "" {
		return fmt.Errorf("%w: project root", ErrEmptyPath)
	}

	// load the state to find the session path
	state, err := LoadRecordingState(projectRoot)
	if err != nil {
		return fmt.Errorf("load recording state: %w", err)
	}
	if state == nil {
		return nil // no state to clear
	}

	// remove .recording.json from session folder
	if state.SessionPath != "" {
		statePath := recordingStatePath(state.SessionPath)
		if err := WithRecordingStateLock(context.Background(), state.SessionPath, func() error {
			if err := os.Remove(statePath); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove recording state file=%s: %w", statePath, err)
			}
			return nil
		}); err != nil {
			return err
		}

		// clean up any stale .lock files left by crashed session log processes
		lockFiles, _ := filepath.Glob(filepath.Join(state.SessionPath, "*.lock"))
		for _, lockFile := range lockFiles {
			_ = os.Remove(lockFile)
		}
		if err := forgetStartedRecording(state.SessionPath, state.SessionID); err != nil {
			slog.Debug("could not prune started recording", "session_id", state.SessionID, "session", filepath.Base(state.SessionPath), "error", err)
		}
	}

	return nil
}

// IsRecording checks if a recording is active for the given project root.
func IsRecording(projectRoot string) bool {
	state, err := LoadRecordingState(projectRoot)
	return err == nil && state != nil
}

// HasLiveRecording reports whether any active recording for the repository is
// still owned by a live AI coworker process. A stale recording marker is not a
// live session and must not defer convergence forever.
func HasLiveRecording(projectRoot string) (bool, error) {
	live := false
	if err := walkRecordingStates(projectRoot, true, func(state *RecordingState) bool {
		live = !isAbandoned(state.ParentPID, state.ParentStartTime, state.StartedAt)
		return !live // the first live owner answers the question
	}); err != nil {
		return false, err
	}
	return live, nil
}

// resolveSessionsWritePath returns the single canonical directory for writing
// session data (markers, recording state). Prefers ledger cache, falls back to
// XDG cache. Returns "" if no writable path can be resolved.
//
// This must NEVER return a path inside the user's repository.
func resolveSessionsWritePath(projectRoot string) string {
	repoID := getRepoIDFromProject(projectRoot)
	if repoID != "" {
		ep := getProjectEndpoint(projectRoot)
		if ep != "" {
			ledgerBase := paths.LedgerSessionCacheBase(repoID, ep)
			if ledgerBase != "" {
				return filepath.Join(ledgerBase, "sessions")
			}
		}
		contextPath := GetContextPath(repoID)
		if contextPath != "" {
			return filepath.Join(contextPath, "sessions")
		}
	}
	return ""
}

const explicitStopMarker = ".session_stopped"

// HasExplicitStop checks the stop breadcrumb without consuming it. Tail watchers
// use it to stop even when the CLI cannot reach the daemon over IPC.
func HasExplicitStop(projectRoot, agentID string) bool {
	if projectRoot == "" || agentID == "" {
		return false
	}
	for _, dir := range sessionsSearchPaths(projectRoot) {
		if _, err := os.Stat(filepath.Join(dir, explicitStopMarker+"."+agentID)); !os.IsNotExist(err) {
			return true
		}
	}
	return false
}

// MarkExplicitStop writes a per-agent breadcrumb indicating the user explicitly
// stopped recording. This prevents the next auto-start cycle (e.g. from /clear
// hook re-prime) from silently restarting the session for this specific agent.
//
// Writes to the canonical sessions directory (ledger cache or XDG cache),
// never into the user's repository.
func MarkExplicitStop(projectRoot, agentID string) error {
	if projectRoot == "" {
		return fmt.Errorf("%w: project root", ErrEmptyPath)
	}
	if agentID == "" {
		return fmt.Errorf("agentID must not be empty")
	}

	// Resolve canonical write path — same logic as StartRecording.
	dir := resolveSessionsWritePath(projectRoot)
	if dir == "" {
		return fmt.Errorf("could not write explicit stop marker for project=%s agent=%s: no sessions directory", projectRoot, agentID)
	}

	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create sessions dir for marker: %w", err)
	}

	marker := explicitStopMarker + "." + agentID
	markerPath := filepath.Join(dir, marker)
	if err := os.WriteFile(markerPath, []byte(time.Now().UTC().Format(time.RFC3339)), 0600); err != nil {
		return fmt.Errorf("write explicit stop marker: %w", err)
	}
	// a stopped recording is never continued on the next prompt, and its end
	// was asked for, so it is not announced as a silent stop either
	ClearIdleEnded(projectRoot, agentID)
	ClearRecordingLive(projectRoot, agentID)
	return nil
}

// ConsumeExplicitStop checks for and removes the per-agent explicit-stop marker.
// Returns true if the marker existed (meaning an auto-start should be skipped).
// Also cleans up any legacy global marker (without agent suffix) as a migration path.
func ConsumeExplicitStop(projectRoot, agentID string) bool {
	if projectRoot == "" {
		return false
	}
	if agentID == "" {
		return false
	}
	found := false
	marker := explicitStopMarker + "." + agentID
	for _, dir := range sessionsSearchPaths(projectRoot) {
		// check per-agent marker
		markerPath := filepath.Join(dir, marker)
		if err := os.Remove(markerPath); err == nil {
			found = true
		}
		// clean up legacy global marker (backward compat migration)
		legacyPath := filepath.Join(dir, explicitStopMarker)
		_ = os.Remove(legacyPath)
	}
	return found
}

const idleEndedMarker = ".session_idle_ended"

// IdleEnd is what an idle finalize leaves for the owner's next prompt: the
// recording it ended and where that recording stopped reading its transcript.
type IdleEnd struct {
	SessionID    string `json:"session_id"`
	SessionFile  string `json:"session_file,omitempty"`
	SourceOffset int64  `json:"source_offset,omitempty"`
	// NothingSaved is set when the ended recording had no turns to save.
	NothingSaved bool `json:"nothing_saved,omitempty"`
}

// ContinuesFrom is the saved session a continuation links to, if any.
func (e IdleEnd) ContinuesFrom() string {
	if e.NothingSaved {
		return ""
	}
	return e.SessionID
}

// MarkIdleEnded records that the daemon finalized this agent's recording
// because its owner stayed open but idle (sageox/ox#2115). The owner's next
// prompt reads it to start a recording that continues the ended one.
func MarkIdleEnded(projectRoot, agentID string, end IdleEnd) error {
	name, ok := idleEndedMarkerName(agentID)
	if projectRoot == "" || !ok {
		return fmt.Errorf("idle end marker needs a project and agent (project=%q agent=%q)", projectRoot, agentID)
	}
	dirs := idleEndedWritePaths(projectRoot)
	if len(dirs) == 0 {
		return fmt.Errorf("could not write idle end marker for project=%s agent=%s: no sessions directory", projectRoot, agentID)
	}
	data, err := json.Marshal(end)
	if err != nil {
		return fmt.Errorf("encode idle end marker: %w", err)
	}
	// this process's cache, then the XDG default where a hook that resolved
	// another cache root still finds it
	if err := writeIdleEndedMarker(dirs[0], name, data); err != nil {
		return err
	}
	for _, dir := range dirs[1:] {
		err := writeIdleEndedMarker(dir, name, data)
		if err == nil {
			continue
		}
		// an unwritable default cache holds no copy to read; a stale copy
		// left there would name the wrong predecessor
		if rmErr := os.Remove(filepath.Join(dir, name)); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) && !errors.Is(rmErr, syscall.ENOTDIR) {
			return errors.Join(err, fmt.Errorf("remove stale idle end marker copy: %w", rmErr))
		}
		slog.Warn("idle end marker not copied to the default session cache", "agent", agentID, "dir", dir, "err", err)
	}
	return nil
}

func writeIdleEndedMarker(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create sessions dir for idle end marker: %w", err)
	}
	// confined to dir: a planted link never redirects the write
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open sessions dir for idle end marker: %w", err)
	}
	defer root.Close()
	if err := fileutil.AtomicWriteBytesInRoot(root, name, data, 0600); err != nil {
		return fmt.Errorf("write idle end marker: %w", err)
	}
	return nil
}

// IdleEnded reports whether an idle finalize ended this agent's recording.
func IdleEnded(projectRoot, agentID string) (IdleEnd, bool) {
	name, ok := idleEndedMarkerName(agentID)
	if projectRoot == "" || !ok {
		return IdleEnd{}, false
	}
	for _, dir := range oxOwnedSessionsPaths(projectRoot) {
		data, err := readIdleEndedMarker(dir, name)
		if err != nil {
			continue
		}
		var end IdleEnd
		_ = json.Unmarshal(data, &end) // an unreadable one still says the recording ended
		return end, true
	}
	return IdleEnd{}, false
}

// readIdleEndedMarker reads only a regular marker file, never a link.
func readIdleEndedMarker(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("idle end marker %s is not a regular file", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 64<<10))
}

// ClearIdleEnded removes the idle end marker once a continuation started.
func ClearIdleEnded(projectRoot, agentID string) {
	name, ok := idleEndedMarkerName(agentID)
	if projectRoot == "" || !ok {
		return
	}
	for _, dir := range oxOwnedSessionsPaths(projectRoot) {
		_ = os.Remove(filepath.Join(dir, name))
	}
}

// idleEndedMarkerName is the agent's idle end marker file name.
func idleEndedMarkerName(agentID string) (string, bool) {
	return agentMarkerName(idleEndedMarker, agentID)
}

// agentMarkerName is a per-agent marker file name; an agent ID that is not a
// plain name could point it outside the sessions directory.
func agentMarkerName(prefix, agentID string) (string, bool) {
	if agentID == "" || agentID == "." || agentID == ".." || filepath.Base(agentID) != agentID {
		return "", false
	}
	return prefix + "." + agentID, true
}

const liveMarker = ".session_live"

// MarkRecordingLive notes which recording this agent started. Every way ox
// ends a recording on purpose clears it (an explicit stop, an abort, the
// agent's own exit) or marks it (an idle end), so the owner's next prompt can tell a recording
// that went away unannounced from one that was never started (sageox/ox#1066).
// Best effort: a missing note costs only that notice.
func MarkRecordingLive(projectRoot, agentID, sessionID string) error {
	name, ok := agentMarkerName(liveMarker, agentID)
	if projectRoot == "" || !ok || sessionID == "" {
		return fmt.Errorf("live recording marker needs a project, agent and session (project=%q agent=%q session=%q)", projectRoot, agentID, sessionID)
	}
	dirs := idleEndedWritePaths(projectRoot)
	if len(dirs) == 0 {
		return fmt.Errorf("could not write live recording marker for project=%s agent=%s: no sessions directory", projectRoot, agentID)
	}
	// ox-owned folders only: this marker makes the hook speak to the model.
	// Every copy, as for the idle end marker: a hook that resolved another
	// cache root (a custom XDG_CACHE_HOME) still finds the default one.
	var errs []error
	for _, dir := range dirs {
		if err := writeIdleEndedMarker(dir, name, []byte(sessionID)); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == len(dirs) {
		return errors.Join(errs...)
	}
	return nil
}

// RecordingLive returns the session ID MarkRecordingLive noted for the agent.
func RecordingLive(projectRoot, agentID string) (string, bool) {
	name, ok := agentMarkerName(liveMarker, agentID)
	if projectRoot == "" || !ok {
		return "", false
	}
	for _, dir := range oxOwnedSessionsPaths(projectRoot) {
		data, err := readIdleEndedMarker(dir, name)
		if err != nil {
			continue
		}
		return strings.TrimSpace(string(data)), true
	}
	return "", false
}

// ClearRecordingLive removes the agent's live recording note from every
// folder a hook may read it from, so no stale copy outlives the recording.
func ClearRecordingLive(projectRoot, agentID string) {
	name, ok := agentMarkerName(liveMarker, agentID)
	if projectRoot == "" || !ok {
		return
	}
	for _, dir := range oxOwnedSessionsPaths(projectRoot) {
		_ = os.Remove(filepath.Join(dir, name))
	}
}

// ClearRecordingLiveFor removes the agent's live note only when it names
// sessionID: a recording ended on purpose disarms its own note and never a
// newer recording's.
// Each cache is checked on its own: a custom cache root can hold an older
// recording's copy while the default holds a newer one's.
func ClearRecordingLiveFor(projectRoot, agentID, sessionID string) {
	name, ok := agentMarkerName(liveMarker, agentID)
	if projectRoot == "" || !ok || sessionID == "" {
		return
	}
	for _, dir := range oxOwnedSessionsPaths(projectRoot) {
		data, err := readIdleEndedMarker(dir, name)
		if err == nil && strings.TrimSpace(string(data)) == sessionID {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// idleEndedWritePaths are this machine's own session caches, never where a
// repository or Ledger writer can put files: this process's cache, then the
// XDG default, which every process searches whatever cache root it resolved.
func idleEndedWritePaths(projectRoot string) []string {
	repoID := getRepoIDFromProject(projectRoot)
	if repoID == "" {
		return nil
	}
	var dirs []string
	for _, base := range []string{GetContextPath(repoID), paths.DefaultSessionCacheDir(repoID)} {
		if base == "" {
			continue
		}
		dir := filepath.Join(base, "sessions")
		if !slices.ContainsFunc(dirs, func(d string) bool { return canonicalPath(d) == canonicalPath(dir) }) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// oxOwnedSessionsPaths is sessionsSearchPaths without the folders a repository
// or Ledger writer controls: a marker that restarts capture, and names the
// session it continues, must come from this machine.
func oxOwnedSessionsPaths(projectRoot string) []string {
	controlled := writerControlledSessionsDirs(projectRoot)
	var owned []string
	for _, dir := range sessionsSearchPaths(projectRoot) {
		if !slices.Contains(controlled, canonicalPath(dir)) {
			owned = append(owned, dir)
		}
	}
	return owned
}

// sessionsSearchPaths returns the sessions directory paths to search for reads.
// Used by LoadRecordingState, ConsumeExplicitStop, and cleanup functions.
//
// IMPORTANT: This function is for READ paths only. Write operations (StartRecording,
// MarkExplicitStop) must resolve their own canonical write path — never iterate
// these search paths to find a writable location, as that was the source of the
// bug where session files leaked into the user's repository at projectRoot/sessions/.
//
// Includes alternate cache locations because processes with different
// XDG_CACHE_HOME values (e.g., Conductor GUI vs terminal shell) may
// create recording states in different directories.
func sessionsSearchPaths(projectRoot string) []string {
	var searchPaths []string
	repoID := getRepoIDFromProject(projectRoot)
	if repoID != "" {
		// ledger cache — canonical location, environment-independent.
		// Only include when project has an explicit endpoint configured
		// (avoids using default endpoint for test projects or uninitialized repos).
		ep := getProjectEndpoint(projectRoot)
		if ep != "" {
			ledgerBase := paths.LedgerSessionCacheBase(repoID, ep)
			if ledgerBase != "" {
				searchPaths = append(searchPaths, filepath.Join(ledgerBase, "sessions"))
			}
		}
		// XDG cache — current process's resolved path
		contextPath := GetContextPath(repoID)
		if contextPath != "" {
			searchPaths = append(searchPaths, filepath.Join(contextPath, "sessions"))
		}
		// alternate XDG cache dirs — other processes may have used different paths
		for _, altDir := range paths.AlternateSessionCacheDirs(repoID) {
			searchPaths = append(searchPaths, filepath.Join(altDir, "sessions"))
		}
	}

	// Legacy fallback: older ox versions wrote session data into the user's repo
	// at projectRoot/sessions/. Include as a read-only fallback so in-flight
	// sessions started on older versions can still be found and finalized.
	// This path must NEVER be used for writes — see MarkExplicitStop, StartRecording.
	legacyPath := filepath.Join(projectRoot, "sessions")
	if _, err := os.Stat(legacyPath); err == nil {
		searchPaths = append(searchPaths, legacyPath)
	}

	return searchPaths
}

// GetRecordingDuration returns how long the current recording has been running.
// Returns 0 if no recording is active.
func GetRecordingDuration(projectRoot string) time.Duration {
	state, err := LoadRecordingState(projectRoot)
	if err != nil || state == nil {
		return 0
	}
	return time.Since(state.StartedAt)
}

// staleEmptyThreshold defines how long an empty recording stub must exist
// before it's eligible for automatic cleanup. Set to 48 hours because coding
// sessions can run 12+ hours and raw.jsonl isn't written until session stop.
const staleEmptyThreshold = 48 * time.Hour

// GhostGracePeriod is the minimum recording age before ghost cleanup will remove it,
// even with a dead PID. Handles the race where FindAgentAncestorPID() returns
// a transient shell PID that dies immediately after session start.
const GhostGracePeriod = 10 * time.Minute

// OwnerIdleFinalizeAfter is how long a Claude recording whose owner process
// stays open may go without a hook before the daemon finalizes it. The desktop
// app keeps every sidebar session's process alive and sends no SessionEnd;
// the owner's next prompt continues the recording (sageox/ox#2115).
const OwnerIdleFinalizeAfter = 24 * time.Hour

// OwnerIdleFinalizes reports whether an idle Claude recording in projectRoot
// is finalized while its owner lives. Only auto mode continues it on the next
// prompt; a recording started by hand would end with nothing to resume it.
func OwnerIdleFinalizes(projectRoot string) bool {
	return projectRoot != "" && config.ResolveSessionRecording(projectRoot).IsAuto()
}

// IdleFor is how long the recording has gone without a hook: since its last
// one, else since it started.
func (r *RecordingState) IdleFor() time.Duration {
	if r.LastHookAt != nil {
		return time.Since(*r.LastHookAt)
	}
	return time.Since(r.StartedAt)
}

// orphanStubGracePeriod is how long a header-only session dir must exist before
// the marker-independent orphan sweep (CleanupOrphanedStubsInDir) will remove
// it. Longer than GhostGracePeriod because the sweep runs WITHOUT a live
// .recording.json marker to consult — the dir age is the only guard against
// reaping a session that was just primed and has not yet captured its first
// turn. One hour is comfortably longer than the gap between prime and the first
// user prompt, while still reclaiming abandoned stubs the same day.
const orphanStubGracePeriod = 1 * time.Hour

// cleanupStaleEmptyRecordings removes stale recording stubs that have no session
// content (no raw.jsonl). These accumulate when agents start sessions but exit
// without calling session stop. Best-effort: errors are logged but not returned.
func cleanupStaleEmptyRecordings(projectRoot string) {
	for _, dir := range cacheSessionsDirs(projectRoot) {
		cleanupRecordingStatesInDir(dir, func(state *RecordingState, sessionDir *os.Root) bool {
			if state.SourceRejected || time.Since(state.StartedAt) < staleEmptyThreshold {
				return false
			}
			if _, err := sessionDir.Lstat(HeldMarkerFile); !errors.Is(err, os.ErrNotExist) {
				return false // a held session is the coworker's to remove, by name
			}
			// A native log can hold the session even when the watcher never wrote
			// an entry. Claude hook discovery can fail with an unverifiable cwd,
			// leaving SessionFile empty despite a real native conversation.
			if state.AdapterName != "" && (state.SessionFile != "" || state.WatchMode == "tail" || state.AdapterName == "claude-code") {
				return false
			}
			return true
		})
	}
}

// GhostCleanupResult reports what was cleaned up.
type GhostCleanupResult struct {
	Removed int      // number of ghost sessions removed
	Names   []string // session folder names that were removed
}

// CleanupGhostSessions removes abandoned recording stubs where the parent process
// is dead and no meaningful data was captured. Uses PID liveness for instant
// detection — no time threshold needed.
//
// Ghost = .recording.json exists + parent PID dead + no substantive raw.jsonl.
// Sessions with real data (raw.jsonl with entries) are NOT removed — those are
// orphans that need recovery, not cleanup.
//
// Safe to call from daemon anti-entropy, doctor --fix, or session start.
// Only scans local caches; the legacy in-repository fallback is read-only.
func CleanupGhostSessions(projectRoot string) GhostCleanupResult {
	var result GhostCleanupResult
	for _, dir := range cacheSessionsDirs(projectRoot) {
		r := CleanupGhostSessionsInDir(dir)
		result.Removed += r.Removed
		result.Names = append(result.Names, r.Names...)
	}
	return result
}

// CleanupGhostSessionsInDir removes ghost sessions from a specific sessions directory.
// Used by the daemon which has a ledgerPath rather than a projectRoot.
func CleanupGhostSessionsInDir(sessionsDir string) GhostCleanupResult {
	return cleanupRecordingStatesInDir(sessionsDir, func(state *RecordingState, _ *os.Root) bool {
		if state.SourceRejected {
			return false
		}

		// skip if parent PID is unknown — can't determine liveness
		if state.ParentPID <= 0 {
			return false
		}

		// skip if parent process is alive — still recording
		if state.IsAgentAlive() {
			return false
		}

		// grace period: don't remove young recordings even with dead PIDs.
		// FindAgentAncestorPID() can return a transient shell PID that dies
		// immediately; give the recording time to establish before cleanup.
		if !state.StartedAt.IsZero() && time.Since(state.StartedAt) < GhostGracePeriod {
			return false
		}
		if state.AdapterName != "" && (state.SessionFile != "" || state.WatchMode == "tail" || state.AdapterName == "claude-code") {
			return false // native source may exist even before hook discovery succeeds
		}
		return true
	})
}

// CleanupOrphanedStubs sweeps a project's LOCAL CACHE session dirs for
// header-only phantom stubs and removes them. It resolves cache paths from repo
// identity and deliberately excludes the legacy in-repo sessions dir, so it can
// never RemoveAll from the user's own project tree.
func CleanupOrphanedStubs(projectRoot string) GhostCleanupResult {
	var result GhostCleanupResult
	for _, dir := range cacheSessionsDirs(projectRoot) {
		r := CleanupOrphanedStubsInDir(dir)
		result.Removed += r.Removed
		result.Names = append(result.Names, r.Names...)
	}
	return result
}

// cacheSessionsDirs returns the LOCAL CACHE session directories for a project —
// the ledger cache and XDG cache locations — excluding the legacy in-repo
// sessions dir (projectRoot/sessions). The exclusion is load-bearing:
// Recursive cleanup must never reap the user's own repository.
func cacheSessionsDirs(projectRoot string) []string {
	if projectRoot == "" {
		return nil
	}
	legacy := filepath.Join(projectRoot, "sessions")
	var out []string
	for _, p := range sessionsSearchPaths(projectRoot) {
		if p == legacy {
			continue
		}
		out = append(out, p)
	}
	return out
}

// CleanupOrphanedStubsInDir removes header-only / empty phantom session stubs
// from a LOCAL CACHE sessions directory, whether or not they still carry a
// .recording.json marker. This is the reclaimer for the accumulation that the
// marker-based ghost cleanup structurally cannot see: once a header-only
// session's marker is removed at finalize, marker-based cleanup skips the
// dir forever, and removeEmptyDir cannot delete it because the dir still holds
// raw.jsonl (the header) plus context-trace.jsonl.
//
// MUST be called only with a cache sessions dir
// (<ledger>/.sageox/cache/sessions or an XDG cache path), NEVER the git-tracked
// <ledger>/sessions dir: a draft placeholder there is meta.json-only (classified
// RawMissing), and deleting it would destroy a shared /c/ link and a session
// another machine may still finalize. See .claude/rules/cache-only-design.md.
//
// A dir is removed only when ALL hold:
//   - no meta.json present (a finalized or draft session is never a phantom);
//   - raw.jsonl classifies RawHeaderOnly or RawMissing (never RawSubstantive,
//     a recoverable orphan; never RawPointerStub, whose transcript is in the
//     content store);
//   - no live recording: .recording.json absent, or present with a dead PID;
//   - the dir is older than orphanStubGracePeriod, so a just-primed session that
//     has not yet captured its first turn survives.
func CleanupOrphanedStubsInDir(cacheSessionsDir string) GhostCleanupResult {
	var result GhostCleanupResult

	entries, err := os.ReadDir(cacheSessionsDir)
	if err != nil {
		return result
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sessionPath := filepath.Join(cacheSessionsDir, entry.Name())

		// a finalized or draft session (meta.json present) is never a phantom,
		// and a held one is the coworker's to remove, by name.
		if _, statErr := os.Stat(filepath.Join(sessionPath, "meta.json")); statErr == nil || IsHeld(sessionPath) {
			continue
		}
		// a live stream still owed an open, a drain or a close keeps its folder:
		// the prune after publishing leaves only those files, and the daemon's
		// live tick finds the stream nowhere else
		if liveStreamUnfinished(sessionPath) {
			continue
		}

		switch ClassifyRawFile(filepath.Join(sessionPath, "raw.jsonl")) {
		case RawSubstantive, RawPointerStub:
			continue // real or content-store-backed data
		case RawMissing, RawHeaderOnly:
			// phantom candidate — fall through
		}

		// A live OR unverifiable recording is never a phantom. Fail CLOSED when a
		// .recording.json marker exists but cannot be read or parsed: an
		// incomplete/concurrent write is exactly what an ACTIVE recording looks
		// like mid-flight, and deleting it would destroy a live session's
		// identity and recovery data. Only reap when the marker is ABSENT, or
		// present-parseable-and-PID-dead.
		if data, readErr := os.ReadFile(recordingStatePath(sessionPath)); readErr == nil {
			state, parseErr := ParseRecordingState(recordingStatePath(sessionPath), data)
			if parseErr != nil || state.IsAgentAlive() || state.SourceRejected {
				continue // unreadable-as-JSON, still alive, or quarantined for ownership review → keep
			}
			if state.AdapterName != "" && (state.SessionFile != "" || state.WatchMode == "tail") {
				continue // native source must be checked by finalization first
			}
			// parsed cleanly and the PID is dead → eligible; fall through.
		} else if !os.IsNotExist(readErr) {
			// marker present but the read itself failed (permission/transient) → keep.
			continue
		}

		// age guard: only reap dirs older than the grace period, so a session
		// primed moments ago that has not captured its first turn is spared.
		info, statErr := os.Stat(sessionPath)
		if statErr != nil || time.Since(info.ModTime()) < orphanStubGracePeriod {
			continue
		}

		if rmErr := os.RemoveAll(sessionPath); rmErr != nil {
			slog.Debug("orphan stub cleanup: remove failed", "session", entry.Name(), "error", rmErr)
			continue
		}
		result.Removed++
		result.Names = append(result.Names, entry.Name())
		slog.Debug("orphan stub cleanup: removed", "session", entry.Name())
	}

	return result
}

// liveStreamUnfinished reports whether dir holds a live stream (ADR-247) that
// still owes the server an open, a drain or a close. It reads the stream state
// itself because livesession imports this package; the file names and status
// values mirror internal/livesession (stream-state.json, delete-requested,
// pending/streaming/closing). An unreadable state counts as unfinished: keeping
// a few small files beats stranding a stream. A delete-requested marker means
// an abort queued the server delete outside the folder, so nothing is owed here.
func liveStreamUnfinished(dir string) bool {
	raw, err := os.ReadFile(filepath.Join(dir, "stream-state.json"))
	if os.IsNotExist(err) {
		return false
	}
	if err != nil {
		return true
	}
	if _, err := os.Lstat(filepath.Join(dir, "delete-requested")); err == nil {
		return false
	}
	var st struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(raw, &st) != nil {
		return true
	}
	switch st.Status {
	case "pending", "streaming", "closing":
		return true
	}
	return false
}

// cleanupRecordingStatesInDir only removes immediate, scanned children of the
// supplied session root. Serialized SessionPath values are never filesystem
// authority. Root-scoped reads and removal prevent symlinks (including changes
// during cleanup) from redirecting classification or deletion outside the root.
func cleanupRecordingStatesInDir(sessionsDir string, eligible func(*RecordingState, *os.Root) bool) GhostCleanupResult {
	var result GhostCleanupResult
	info, err := os.Lstat(sessionsDir)
	if err != nil || !info.IsDir() {
		return result // do not follow a symlinked sessions root
	}
	root, err := os.OpenRoot(sessionsDir)
	if err != nil {
		return result
	}
	defer root.Close()
	openedInfo, err := root.Stat(".")
	if err != nil || !os.SameFile(info, openedInfo) {
		return result
	}
	dir, err := root.Open(".")
	if err != nil {
		return result
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return result
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		// A directory entry name cannot be the root, an absolute path or a
		// traversal. Recheck its type before opening; RemoveAll never follows
		// a final symlink even if the entry changes after this check.
		if info, err := root.Lstat(entry.Name()); err != nil || !info.IsDir() {
			continue
		}
		sessionDir, err := root.OpenRoot(entry.Name())
		if err != nil {
			continue
		}
		remove := false
		if data, err := sessionDir.ReadFile(recordingFile); err == nil {
			// Cleanup only reads markers; do not repair untrusted files.
			if state, _, err := decodeRecordingState(data); err == nil && eligible(state, sessionDir) {
				switch classifyRawContent(sessionDir.Open("raw.jsonl")) {
				case RawMissing, RawHeaderOnly:
					// an open live stream still needs this folder to be closed
					remove = !liveStreamUnfinished(filepath.Join(sessionsDir, entry.Name()))
				}
			}
		}
		sessionDir.Close()
		if !remove {
			continue // real, pointer-backed, unreadable or ineligible recording
		}
		// Remove the whole stub, not just its marker: eager recording writes
		// leave header and context files even when no turns were captured.
		if err := root.RemoveAll(entry.Name()); err != nil {
			slog.Debug("recording cleanup: failed to remove stub dir", "session", entry.Name(), "error", err)
			continue
		}
		result.Removed++
		result.Names = append(result.Names, entry.Name())
		slog.Debug("recording cleanup: removed", "session", entry.Name())
	}
	return result
}

// PreparedRecordingIdentity holds a project-scoped identity check performed
// before acquiring a recording startup lock. Its zero value is not valid.
type PreparedRecordingIdentity struct {
	projectRoot string
	coworker    *auth.Coworker
}

// PrepareRecordingIdentity resolves the canonical team-token identity before
// startup enters a critical section. The result is only for the ensuing start
// in this project, and does not depend on the auth cache being writable.
func PrepareRecordingIdentity(projectRoot string) (*PreparedRecordingIdentity, error) {
	if projectRoot == "" {
		return nil, fmt.Errorf("%w: project root", ErrEmptyPath)
	}
	coworker, err := auth.TeamCoworker(endpoint.GetForProject(projectRoot))
	if err != nil {
		return nil, err
	}
	return &PreparedRecordingIdentity{projectRoot: projectRoot, coworker: coworker}, nil
}

// StartRecordingOptions contains options for starting a recording.
type StartRecordingOptions struct {
	// PreparedIdentity avoids repeating network identity lookup under a caller's
	// startup lock. Obtain it through PrepareRecordingIdentity for this project.
	PreparedIdentity *PreparedRecordingIdentity
	// BeforePublish initializes adapter metadata before capture can discover the marker.
	BeforePublish func(*RecordingState) error
	// OwnerStillRunning, when set, is asked before an exited-looking owner's
	// recording is replaced. The recorded PID can be a hook shell that is gone
	// while its agent idles, so a true answer from another source (the agent
	// instance store, the daemon's heartbeats) keeps the recording the agent's.
	OwnerStillRunning func(agentID string) bool
	AgentID           string
	AgentSessionID    string
	// AgentSessionSource is the agent's reason for the SessionStart that
	// supplied AgentSessionID (Claude Code: startup, resume, clear, compact).
	// Recorded alongside the id in NativeSessions; "" when unknown.
	AgentSessionSource string
	AdapterName        string
	SessionFile        string // source file from adapter (Claude Code JSONL)
	OutputFile         string // output file being recorded
	Title              string
	Username           string // attribution slug for paths — via identity.AttributionUsername(). NOT an email.
	RepoContextPath    string // path to repo context directory (for storing sessions)
	ReminderInterval   int    // defaults to DefaultReminderInterval if 0
	FilterMode         string // "infra" or "all" - controls event filtering on stop
	WorkspacePath      string // git root / project directory
	Branch             string // git branch at recording start

	// Parent session tracking for subagent workflows
	ParentSessionPath string // path to parent's session folder (optional)
	ParentAgentID     string // parent's agent ID (optional)
	ParentSessionID   string // parent recording's ses_ id (optional)

	AgentType   string // original agent type for metadata (e.g., "codex", "amp")
	Model       string // LLM model for generic adapters
	ParentPID   int    // parent agent process ID for liveness detection
	Origin      string // session origin: "human", "subagent", "agent" (from agentx.DetectOrigin)
	StartOffset int64  // byte offset of SessionFile at recording start; entries before this are pre-session
	// StartOffsetKnown distinguishes an intentional zero start from legacy,
	// unbound state. SourcePrefixSHA256 is calculated by the source validator.
	StartOffsetKnown   bool
	SourcePrefixSHA256 string
	WatchMode          string // "hook" or "tail" — how entries are captured

	// ContinuedFromSessionID is the prior durable recording identity when a
	// native coding-agent session is reopened after its previous recording was
	// finalized. Invalid values are ignored rather than persisted.
	ContinuedFromSessionID string
}

// StartRecording begins a new recording session.
// Returns ErrAlreadyRecording if a recording is already in progress.
func StartRecording(projectRoot string, opts StartRecordingOptions) (*RecordingState, error) {
	if projectRoot == "" {
		return nil, fmt.Errorf("%w: project root", ErrEmptyPath)
	}
	if opts.AgentID == "" {
		return startRecordingLocked(projectRoot, opts)
	}
	// Two SessionStart hooks of one conversation (a user-level and a repo-level
	// entry) run at once. Without one lock over "is this agent recording?" and
	// "publish the state", both see nothing, and the loser's folder or ID is
	// orphaned while a later continued_from_session_id still names it. Held per
	// agent, so unrelated agents never wait on each other; the loser then finds
	// the winner's recording and returns ErrAlreadyRecording, which callers
	// treat as "attached".
	var state *RecordingState
	lockKey := filepath.Join(projectRoot, ".sageox", "recording-start", opts.AgentID)
	err := fileutil.WithFileLock(context.Background(), lockKey, func() error {
		var startErr error
		state, startErr = startRecordingLocked(projectRoot, opts)
		return startErr
	})
	return state, err
}

// startRecordingLocked is StartRecording's body; the caller holds the agent's
// start lock.
func startRecordingLocked(projectRoot string, opts StartRecordingOptions) (*RecordingState, error) {
	if projectRoot == "" {
		return nil, fmt.Errorf("%w: project root", ErrEmptyPath)
	}
	if opts.StartOffsetKnown && opts.StartOffset < 0 {
		return nil, fmt.Errorf("known start offset must not be negative")
	}

	// A team token with no AI coworker attached would record the session under
	// the git identity of the machine running it. Cursor prepares this check
	// outside its startup lock so auth cannot block prompt admission.
	prepared := opts.PreparedIdentity
	if prepared == nil {
		var err error
		prepared, err = PrepareRecordingIdentity(projectRoot)
		if err != nil {
			return nil, err
		}
	} else if prepared.projectRoot != projectRoot {
		return nil, fmt.Errorf("prepared recording identity belongs to another project")
	}
	coworker := prepared.coworker

	// clean up stale empty recording stubs to prevent accumulation
	cleanupStaleEmptyRecordings(projectRoot)

	// check if THIS agent already has a recording; other agents' recordings are valid
	// only a recording this machine started can say the agent is recording
	existing, local, err := LoadAgentRecording(projectRoot, opts.AgentID)
	if err != nil {
		return nil, fmt.Errorf("check recording state project=%s: %w", projectRoot, err)
	}
	supersedesStale := false
	if existing != nil && local && !existing.OwesTailToRecovery() {
		if existing.StopIncomplete {
			// previous stop returned retry but agent restarted — clear stale state
			slog.Info("clearing incomplete stop state", "agent_id", existing.AgentID)
			if err := ClearRecordingStateForAgent(projectRoot, opts.AgentID); err != nil {
				return nil, fmt.Errorf("clear incomplete recording state: %w", err)
			}
		} else if existing.SupersededBy(opts.AgentSessionID) && !ownerRunning(opts, existing) {
			// Its owner exited and this is another conversation. The old
			// recording keeps its own folder and marker, so the daemon or
			// `ox doctor` finalizes it; this one gets a folder of its own.
			slog.Info("recording owner exited, starting the next conversation's recording",
				"agent_id", existing.AgentID, "stale_session_id", existing.SessionID, "owner_pid", existing.ParentPID)
			supersedesStale = true
		} else {
			return nil, fmt.Errorf("%w: agent_id=%s started_at=%s", ErrAlreadyRecording, existing.AgentID, existing.StartedAt.Format(time.RFC3339))
		}
	}

	reminderInterval := opts.ReminderInterval
	if reminderInterval <= 0 {
		reminderInterval = DefaultReminderInterval
	}

	// determine username for session name
	username := opts.Username
	if username == "" {
		username = "user"
	}

	recordingID := sessionid.GenerateSessionID()
	continuedFromSessionID := opts.ContinuedFromSessionID
	var nameID string
	if sessionid.IsValidSessionID(continuedFromSessionID) {
		// A continuation can start in the same minute under the same agent.
		// Reserve its own cache and Ledger folder before any recording writes.
		nameID = recordingID
	} else {
		continuedFromSessionID = ""
		if supersedesStale {
			// the exited owner's recording may hold this minute's folder
			nameID = recordingID
		}
	}
	sessionName := generateSessionName(opts.AgentID, username, nameID)

	// determine sessions base path — prefer ledger cache (environment-independent),
	// fall back to explicit RepoContextPath, then XDG cache.
	// Only use ledger cache when the project has an explicit endpoint configured
	// (not the global default) — this ensures test projects and uninitialized
	// repos fall through to XDG cache.
	var sessionsBasePath string
	repoID := getRepoIDFromProject(projectRoot)
	if repoID != "" {
		ep := getProjectEndpoint(projectRoot)
		if ep != "" {
			ledgerBase := paths.LedgerSessionCacheBase(repoID, ep)
			if ledgerBase != "" {
				sessionsBasePath = filepath.Join(ledgerBase, "sessions")
			}
		}
	}
	if sessionsBasePath == "" && opts.RepoContextPath != "" {
		sessionsBasePath = filepath.Join(opts.RepoContextPath, "sessions")
	}
	if sessionsBasePath == "" && repoID != "" {
		contextPath := GetContextPath(repoID)
		if contextPath != "" {
			sessionsBasePath = filepath.Join(contextPath, "sessions")
		}
	}

	if sessionsBasePath == "" {
		// sessions must go in the ledger or XDG cache, never inside the project
		return nil, ErrNoLedger
	}

	// validate session file is a regular file (not a directory) before creating dirs
	if opts.SessionFile != "" {
		info, err := os.Stat(opts.SessionFile)
		if err != nil {
			return nil, fmt.Errorf("session file not accessible: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("session file is not a regular file: %s", opts.SessionFile)
		}
	}

	// create session folder path
	sessionPath := filepath.Join(sessionsBasePath, sessionName)
	// A stop kept this minute's folder for recovery to drain its tail: the
	// new recording takes a folder of its own, never that marker.
	if data, readErr := os.ReadFile(recordingStatePath(sessionPath)); readErr == nil {
		var occupant RecordingState
		if json.Unmarshal(data, &occupant) == nil && occupant.OwesTailToRecovery() && !occupant.SourceRejected {
			sessionName = generateSessionName(opts.AgentID, username, recordingID)
			sessionPath = filepath.Join(sessionsBasePath, sessionName)
		}
	}

	// A quarantined recording is evidence for manual review. If it holds this
	// minute's folder, writing a new state there would overwrite the quarantine.
	if data, readErr := os.ReadFile(recordingStatePath(sessionPath)); readErr == nil {
		var occupant RecordingState
		if json.Unmarshal(data, &occupant) == nil && occupant.SourceRejected {
			return nil, fmt.Errorf("%w: agent_id=%s path=%s", ErrQuarantinedSessionPath, opts.AgentID, sessionPath)
		}
	}
	if IsHeld(sessionPath) {
		return nil, fmt.Errorf("%w: agent_id=%s path=%s", ErrHeldSessionPath, opts.AgentID, sessionPath)
	}

	// An earlier session of this agent, stopped within the same minute, keeps
	// its folder and its page: sharing the name would overwrite its transcript
	// here, or leave this one refused at upload.
	if nameTaken(sessionPath) {
		if unique := generateSessionName(opts.AgentID, username, recordingID); unique != sessionName {
			sessionName = unique
			sessionPath = filepath.Join(sessionsBasePath, sessionName)
		}
	}

	if supersedesStale {
		if err := retireSupersededRecording(projectRoot, existing, opts.AgentSessionID, opts.OwnerStillRunning); err != nil {
			return nil, err
		}
	}

	// create the session directory
	if err := os.MkdirAll(sessionPath, 0755); err != nil {
		return nil, fmt.Errorf("create session dir=%s: %w", sessionPath, err)
	}

	// determine session file path (for backward compatibility)
	sessionFile := opts.SessionFile
	if sessionFile == "" {
		sessionFile = filepath.Join(sessionPath, "raw.jsonl")
	}

	// auto-detect session origin if not explicitly provided; an AI coworker's
	// session has no human in the loop
	origin := opts.Origin
	if origin == "" {
		var explicit agentx.SessionOrigin
		if coworker != nil {
			explicit = agentx.OriginAgent
		}
		origin = string(agentx.DetectOriginFromOS(explicit))
	}

	state := &RecordingState{
		AgentID:                opts.AgentID,
		AgentSessionID:         opts.AgentSessionID,
		SessionID:              recordingID,
		ContinuedFromSessionID: continuedFromSessionID,
		AdapterName:            canonicalRecordingAdapter(opts.AdapterName),
		SessionFile:            opts.SessionFile,
		OutputFile:             sessionFile,
		SessionPath:            sessionPath,
		Title:                  opts.Title,
		StartedAt:              time.Now().UTC(),
		EntryCount:             0,
		LastReminderSeq:        0,
		ReminderInterval:       reminderInterval,
		FilterMode:             opts.FilterMode,
		WorkspacePath:          opts.WorkspacePath,
		Branch:                 opts.Branch,
		ParentSessionPath:      opts.ParentSessionPath,
		ParentAgentID:          opts.ParentAgentID,
		ParentSessionID:        opts.ParentSessionID,
		AgentType:              opts.AgentType,
		Model:                  opts.Model,
		ParentPID:              opts.ParentPID,
		Origin:                 origin,
		CacheDir:               paths.CacheDir(),
		SourceOffset:           opts.StartOffset,
		PublishingMode:         config.GetSessionPublishing(projectRoot),
		StartOffset:            opts.StartOffset,
		StartOffsetKnown:       opts.StartOffsetKnown,
		SourcePrefixSHA256:     opts.SourcePrefixSHA256,
		WatchMode:              opts.WatchMode,
	}

	// always capture parent PID for liveness detection and ghost cleanup
	if state.ParentPID <= 0 && state.AdapterName != "cursor" {
		state.ParentPID = os.Getppid()
	}
	state.ParentStartTime = ParentStartTimeOf(state.ParentPID)
	if opts.BeforePublish != nil {
		if err := opts.BeforePublish(state); err != nil {
			return nil, fmt.Errorf("initialize recording before publication: %w", err)
		}
	}

	// the native id that started this recording is its first observed
	// session; later SessionStarts (resume, clear, compact) append via
	// RecordNativeSession in the hook.
	state.RecordNativeSession(opts.AgentSessionID, opts.AgentSessionSource, state.StartedAt)
	state.initializeTraceCapture()
	seedTitle(projectRoot, state)

	// Recorded before the marker is published, so the daemon never sees this
	// marker unregistered. A failure costs the recording its daemon catch-up
	// only (started_recordings.go), never the recording: its hooks capture it.
	if err := registerStartedRecording(state); err != nil {
		slog.Warn("session_start_registry_failed", "session_id", state.SessionID, "agent_id", state.AgentID,
			"session", sessionName, "error", err)
	}
	if err := SaveRecordingState(projectRoot, state); err != nil {
		_ = forgetStartedRecording(state.SessionPath, state.SessionID)
		return nil, err
	}
	if err := MarkRecordingLive(projectRoot, state.AgentID, state.SessionID); err != nil {
		slog.Warn("session_live_marker_failed", "session_id", state.SessionID, "agent_id", state.AgentID, "error", err)
	}

	return state, nil
}

// UpdateRecordingStateAt applies updateFn to the recording sessionID stored under
// sessionPath, as one read-modify-write under the state lock. Use it when the
// caller already holds a loaded state, and pass that state's identity: the caller
// may have been away for a while (a network signal, a prompt), and neither an
// agent lookup nor the path alone says the recording is still the same one.
//
// A recording that has stopped returns an error satisfying
// errors.Is(err, os.ErrNotExist) and is never recreated; one that was replaced
// returns ErrRecordingChanged and is left untouched.
func UpdateRecordingStateAt(sessionPath, sessionID string, updateFn func(*RecordingState)) error {
	if sessionPath == "" {
		return fmt.Errorf("%w: session path", ErrEmptyPath)
	}
	return MutateRecordingStateFile(recordingStatePath(sessionPath), func(current *RecordingState) error {
		if current.SessionID != sessionID {
			return ErrRecordingChanged
		}
		updateFn(current)
		return nil
	})
}

// InitialSourceBinding is the validated native source boundary selected before
// capture begins. It is deliberately small: source authorization and prefix
// hashing belong to the adapter-specific caller, while this helper makes the
// recording-state transition atomic and idempotent.
//
// A known zero boundary is valid. SessionFile must name an existing regular
// source when binding; a pending source is represented by StartRecording with
// an empty SessionFile and is bound only once it appears.
type InitialSourceBinding struct {
	AgentSessionID     string
	SessionFile        string
	StartOffset        int64
	StartOffsetKnown   bool
	SourcePrefixSHA256 string
}

// BindInitialRecordingSource atomically associates an active, as-yet-uncaptured
// recording with its validated native source. Repeating the identical binding
// is harmless; a different identity, path, or boundary is refused so an
// overlapping hook cannot replace the pre-prompt decision with a later EOF.
func BindInitialRecordingSource(projectRoot, agentID string, binding InitialSourceBinding) (*RecordingState, error) {
	if agentID == "" {
		return nil, fmt.Errorf("%w: agent ID", ErrEmptyPath)
	}
	if binding.AgentSessionID == "" {
		return nil, fmt.Errorf("native agent session ID is required")
	}
	if binding.SessionFile == "" {
		return nil, fmt.Errorf("source session file is required")
	}
	if !binding.StartOffsetKnown {
		return nil, fmt.Errorf("source start offset must be known")
	}
	if binding.StartOffset < 0 {
		return nil, fmt.Errorf("source start offset must not be negative")
	}
	info, err := os.Stat(binding.SessionFile)
	if err != nil {
		return nil, fmt.Errorf("source session file not accessible: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("source session file is not a regular file: %s", binding.SessionFile)
	}

	state, err := LoadRecordingStateForAgent(projectRoot, agentID)
	if err != nil {
		return nil, fmt.Errorf("load recording state: %w", err)
	}
	if state == nil {
		return nil, ErrNotRecording
	}

	statePath := recordingStatePath(state.SessionPath)
	var bindingErr error
	if err := updateRecordingStateAtPath(projectRoot, statePath, func(current *RecordingState) {
		if current.AgentSessionID == "" || current.AgentSessionID != binding.AgentSessionID {
			bindingErr = fmt.Errorf("native agent session identity conflict")
			return
		}
		if current.SessionFile != "" {
			if current.SessionFile != binding.SessionFile ||
				current.StartOffset != binding.StartOffset ||
				!current.StartOffsetKnown ||
				current.SourcePrefixSHA256 != binding.SourcePrefixSHA256 {
				bindingErr = fmt.Errorf("source boundary conflict")
			}
			return
		}
		if current.EntryCount != 0 || current.SourceOffset != 0 {
			bindingErr = fmt.Errorf("cannot bind source after capture has begun")
			return
		}
		// A pending known-zero state is already a durable boundary. A later
		// source appearance may attach its path at that exact boundary, but
		// must never replace it with a later EOF. Older states without an
		// explicit boundary retain the legacy initialization path below.
		if current.StartOffsetKnown &&
			(current.StartOffset != binding.StartOffset ||
				current.SourcePrefixSHA256 != binding.SourcePrefixSHA256) {
			bindingErr = fmt.Errorf("source boundary conflict")
			return
		}
		current.SessionFile = binding.SessionFile
		current.StartOffset = binding.StartOffset
		current.StartOffsetKnown = true
		current.SourcePrefixSHA256 = binding.SourcePrefixSHA256
		current.SourceOffset = binding.StartOffset
		seedTitle(projectRoot, current)
	}); err != nil {
		return nil, err
	}
	if bindingErr != nil {
		return nil, bindingErr
	}
	return LoadRecordingStateForAgent(projectRoot, agentID)
}

// seedTitle counts the title Claude Code had already given the session when
// this recording began (the newest ai-title before StartOffset) as sent.
// Without it the first ai-title after the start, nearly always a repeat of
// that one, is published as new: a summary of work outside the recording.
// Failing costs at most that one repeated title, so it is logged, not fatal.
func seedTitle(projectRoot string, state *RecordingState) {
	if state.AdapterName != "claude-code" || state.SessionFile == "" || state.StartOffset <= 0 {
		return
	}
	seed, err := startTitleDigest(projectRoot, state)
	if err != nil {
		slog.Warn("recording_title_seed_failed", "session_id", state.SessionID, "agent_id", state.AgentID, "start_offset", state.StartOffset, "error", err)
		return
	}
	state.LastTitleSHA256, state.StartTitleSHA256 = seed, seed
}

// SeedTitle is seedTitle for a caller that moves a recording's start boundary
// after it began, as a continuation of an idle-ended recording does.
func SeedTitle(projectRoot string, state *RecordingState) {
	seedTitle(projectRoot, state)
}

// startTitleDigest is the digest of the title in effect at state's start
// boundary, as this project's writer would write it; "" when there is none.
func startTitleDigest(projectRoot string, state *RecordingState) (string, error) {
	title, err := claudesource.LastTitle(state.SessionFile, state.StartOffset)
	if err != nil || title == "" {
		return "", err
	}
	return guardedTitleDigest(projectRoot, title)
}

// StartTitleSeed is the seed for a replay of state's recording from its
// start boundary: the title in effect when it began, as live capture seeded
// it. A recording started before that seed was kept has it recomputed from
// the transcript; "" when the recording began with no title.
func StartTitleSeed(projectRoot string, state *RecordingState) string {
	if state.StartTitleSHA256 != "" || state.AdapterName != "claude-code" || state.SessionFile == "" || state.StartOffset <= 0 {
		return state.StartTitleSHA256
	}
	seed, err := startTitleDigest(projectRoot, state)
	if err != nil {
		slog.Warn("recording_title_seed_failed", "session_id", state.SessionID, "agent_id", state.AgentID, "start_offset", state.StartOffset, "error", err)
	}
	return seed
}

// UpdateRecordingStateForAgent updates recording state for a specific agent.
// Safe for concurrent use: only touches this agent's .recording.json.
func UpdateRecordingStateForAgent(projectRoot, agentID string, updateFn func(*RecordingState)) error {
	state, err := LoadRecordingStateForAgent(projectRoot, agentID)
	if err != nil {
		return fmt.Errorf("load recording state: %w", err)
	}
	if state == nil {
		return ErrNotRecording
	}
	return updateRecordingStateAtPath(projectRoot, recordingStatePath(state.SessionPath), updateFn)
}

// MarkSourceRejected quarantines an ambiguous recording without deleting the
// native source or captured prefix. Only a confirmed ownership violation should
// use this; transient discovery failures must remain retryable.
func MarkSourceRejected(projectRoot, agentID string) error {
	return UpdateRecordingStateForAgent(projectRoot, agentID, func(s *RecordingState) {
		s.SourceRejected = true
	})
}

// SetSourceRejectedAt sets or clears the quarantine on the recording sessionID
// stored under sessionPath. Callers that already hold a loaded state use it
// instead of the agent-keyed form: once a quarantined recording leaves the
// agent's active slot, an agent lookup would find a newer recording.
func SetSourceRejectedAt(sessionPath, sessionID string, rejected bool) error {
	return UpdateRecordingStateAt(sessionPath, sessionID, func(s *RecordingState) {
		s.SourceRejected = rejected
		if !rejected {
			s.SourceRejectedReason, s.SourceRejectedNoticed = "", false
		}
	})
}

// QuarantineSourceAt quarantines the recording sessionID stored under
// sessionPath and keeps why, so the coworker can be told and `ox session list`
// can show it. A later quarantine of the same recording replaces the reason
// and is announced again.
func QuarantineSourceAt(sessionPath, sessionID, reason string) error {
	return UpdateRecordingStateAt(sessionPath, sessionID, func(s *RecordingState) {
		s.SourceRejected = true
		if s.SourceRejectedReason != reason {
			s.SourceRejectedReason, s.SourceRejectedNoticed = reason, false
		}
	})
}

// ErrReasonChanged means the reason a notice was built from is no longer the
// recording's: it stays unannounced, so the next prompt tells the new one.
var ErrReasonChanged = errors.New("quarantine reason changed since it was read")

// ErrAlreadyNoticed means another caller gave the held-back notice first, so
// this one must not print it again.
var ErrAlreadyNoticed = errors.New("held-back notice already given")

// MarkSourceRejectedNoticed records that the agent has been told why the
// recording sessionID under sessionPath is held back, when reason is still the
// reason it holds. The check and the mark are one write under the state lock.
func MarkSourceRejectedNoticed(sessionPath, sessionID, reason string) error {
	return MutateRecordingStateFile(recordingStatePath(sessionPath), func(s *RecordingState) error {
		if s.SessionID != sessionID {
			return ErrRecordingChanged
		}
		if s.SourceRejectedReason != reason {
			return ErrReasonChanged
		}
		if s.SourceRejectedNoticed {
			return ErrAlreadyNoticed // another hook gave it first
		}
		s.SourceRejectedNoticed = true
		return nil
	})
}

// UpdateRecordingState updates and persists the recording state.
// Useful for updating entry count or last reminder sequence.
// Note: uses first-match state. Use UpdateRecordingStateForAgent in agent-context code.
func UpdateRecordingState(projectRoot string, updateFn func(*RecordingState)) error {
	state, err := LoadRecordingState(projectRoot)
	if err != nil {
		return fmt.Errorf("load recording state: %w", err)
	}
	if state == nil {
		return ErrNotRecording
	}

	return updateRecordingStateAtPath(projectRoot, recordingStatePath(state.SessionPath), updateFn)
}

// CheckpointRecordingState commits capture progress without replacing any
// concurrent lifecycle state. The source offset is acknowledged only after the
// caller has durably written the corresponding redacted raw entries.
//
// Callers must stop capture when this returns an error. Advancing an in-memory
// cursor after a failed checkpoint would make a restart skip unacknowledged
// source bytes.
func CheckpointRecordingState(projectRoot, sessionPath string, sourceOffset int64, entryDelta int) error {
	if sessionPath == "" {
		return fmt.Errorf("%w: session path", ErrEmptyPath)
	}
	if sourceOffset < 0 {
		return fmt.Errorf("source offset must not be negative")
	}
	if entryDelta < 0 {
		return fmt.Errorf("entry delta must not be negative")
	}
	return updateRecordingStateAtPath(projectRoot, recordingStatePath(sessionPath), func(state *RecordingState) {
		// A stale watcher must never move a good checkpoint backwards. A
		// no-op offset is valid for adapters whose first complete entry ends at
		// byte zero only when no entries are being acknowledged.
		if sourceOffset <= state.SourceOffset {
			return
		}
		state.SourceOffset = sourceOffset
		state.EntryCount += entryDelta
	})
}

// updateRecordingStateAtPath serializes every cooperative state read-modify-
// write. Lifecycle commands and capture checkpoints use the same lock so a
// checkpoint cannot write an old struct over a pause, resume, or end marker.
func updateRecordingStateAtPath(projectRoot, statePath string, updateFn func(*RecordingState)) error {
	if statePath == "" {
		return fmt.Errorf("%w: recording state path", ErrEmptyPath)
	}
	err := MutateRecordingStateFile(statePath, func(state *RecordingState) error {
		updateFn(state)
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return ErrNotRecording
	}
	return err
}

// validateCursorLifecycleChange runs under the shared marker lock, including
// identity-bound updates from newer host paths.
func validateCursorLifecycleChange(before, state *RecordingState) error {
	if state.AdapterName != "cursor" || (reflect.DeepEqual(before.Lifecycle, state.Lifecycle) && reflect.DeepEqual(before.SuspendedAt, state.SuspendedAt)) {
		return nil
	}
	if state.StoppedAt != nil {
		return ErrNotRecording
	}
	if _, finalized, err := cursorCaptureHeader(filepath.Join(state.SessionPath, "raw.jsonl")); err != nil {
		return err
	} else if finalized {
		return ErrNotRecording
	}
	// An unacknowledged raw suffix has no safe sequence for a pause/resume.
	raw, err := os.ReadFile(filepath.Join(state.SessionPath, "raw.jsonl"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("validate Cursor lifecycle boundary: %w", err)
	}
	entries, complete, err := completeRawRecords(raw)
	if err != nil || complete != len(raw) || len(entries) != state.EntryCount {
		return fmt.Errorf("checkpoint-pending: Cursor capture checkpoint is pending; retry the recording control after capture recovers")
	}
	if before.SuspendedAt != nil && state.SuspendedAt == nil {
		// Generic marker writers must also fail closed: durable raw entries
		// alone do not prove that all paused native rows have been captured.
		snapshot, err := readCursorSourceSnapshot(state.SessionFile)
		if err != nil || state.SourceOffset != int64(len(snapshot.data)) ||
			cursorSourceHash(snapshot.data) != state.SourcePrefixSHA256 || !cursorSourceReady(state, snapshot.data) {
			return ErrCursorFinalDrainPending
		}
	}
	return nil
}

// WithRecordingStateLock serializes a recording marker transaction with
// lifecycle writers. Capture recovery holds it from marker read through raw
// replacement, so a pause/end update cannot land between a byte comparison and
// rename and then be silently reverted by stale recovery work.
func WithRecordingStateLock(ctx context.Context, sessionPath string, fn func() error) error {
	if sessionPath == "" {
		return fmt.Errorf("%w: session path", ErrEmptyPath)
	}
	return fileutil.WithFileLock(ctx, recordingStatePath(sessionPath), fn)
}

// StopRecording ends an active recording session for a specific agent.
// Returns the final state and ErrNotRecording if no recording is active for this agent.
func StopRecording(projectRoot, agentID string) (*RecordingState, error) {
	if projectRoot == "" {
		return nil, fmt.Errorf("%w: project root", ErrEmptyPath)
	}
	if agentID == "" {
		return nil, fmt.Errorf("%w: agent ID", ErrEmptyPath)
	}

	state, err := LoadRecordingStateForAgent(projectRoot, agentID)
	if err != nil {
		return nil, fmt.Errorf("load recording state project=%s agent=%s: %w", projectRoot, agentID, err)
	}
	if state == nil {
		return nil, fmt.Errorf("%w: project=%s agent=%s", ErrNotRecording, projectRoot, agentID)
	}

	if err := ClearRecordingStateForAgent(projectRoot, agentID); err != nil {
		return nil, fmt.Errorf("clear recording state project=%s: %w", projectRoot, err)
	}

	return state, nil
}

// GetSessionName extracts the session name from a session path.
func GetSessionName(sessionPath string) string {
	return filepath.Base(strings.TrimSuffix(sessionPath, "/"))
}

// FindParentSessionPathForAgent looks up the recording state for a specific agent
// and returns its session path. Used by subagents to discover parent session.
func FindParentSessionPathForAgent(projectRoot, agentID string) string {
	state, _ := LoadRecordingStateForAgent(projectRoot, agentID)
	if state == nil {
		return ""
	}
	return state.SessionPath
}

// FindParentSessionPath looks up the active recording state and returns its session path.
// Used by subagents to discover where to report completion.
// Returns empty string if no recording is active.
// Note: returns first-match. Use FindParentSessionPathForAgent when agent ID is known.
func FindParentSessionPath(projectRoot string) string {
	state, err := LoadRecordingState(projectRoot)
	if err != nil || state == nil {
		return ""
	}
	return state.SessionPath
}

// MutateRecordingStateFile serializes lifecycle changes with batch appends.
// Without this lock a resume can select a sequence while a paused batch is
// being written, or a cursor update can erase a concurrently persisted pause.
func MutateRecordingStateFile(path string, update func(*RecordingState) error) error {
	return fileutil.WithFileLock(context.Background(), path, func() error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// already under the state lock: decode leniently, and the write below drops any stale tail
		state, _, err := decodeRecordingState(data)
		if err != nil {
			return err
		}
		before := *state
		before.Lifecycle = slices.Clone(state.Lifecycle)
		if err = update(state); err != nil {
			return err
		}
		if err = validateCursorLifecycleChange(&before, state); err != nil {
			return err
		}
		if err := writeRecordingStateAtomically(path, state, 0600); err != nil {
			return err
		}
		return syncCursorRecordingDirectory(state)
	})
}

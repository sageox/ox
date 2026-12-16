package lfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/session/contexttrace"
	"github.com/sageox/ox/internal/session/contextuse"
	"github.com/sageox/ox/internal/trace/model"
)

// legacySessionNamespace is the UUIDv5 namespace for synthesizing session
// IDs for recordings predating the SessionID field. Generated once on
// 2026-05-01; MUST NEVER change.
//
// Changing this value would change EffectiveSessionID for every legacy
// recording in every ledger, breaking server-side dedup, cross-machine
// references, and any external system that has cached the value. Treat
// as a load-bearing constant — same status as a database table name. To
// regenerate it would require a coordinated migration across every ledger.
//
// The SageOx server performs the same UUIDv5 derivation with this same
// namespace when ingesting a meta.json with no session_id, so client and
// server always compute the same ses_-prefixed value for every legacy
// recording. If this constant changes, the server must change in lockstep.
var legacySessionNamespace = uuid.MustParse("5e6238b7-9403-4ee4-b5ec-8a6d37a5de14")

// SessionMeta is the git-tracked metadata + OID manifest for a session.
// Stored as meta.json in each session folder. When Files is populated,
// WriteSessionMeta also writes LFS pointer files (standard git-lfs naming)
// to replace content files, preventing LFS garbage collection.
type SessionMeta struct {
	Version     string `json:"version"` // "1.0"
	SessionName string `json:"session_name"`
	Username    string `json:"username"` // privacy-safe display name — via identity.AttributionDisplayName(). Shared in ledger. NOT an email.
	UserID      string `json:"user_id,omitempty"`
	AgentID     string `json:"agent_id"`

	// SessionID is the globally unique, content-bound identifier for THIS
	// specific recording. Format: "ses_<UUIDv7>". Populated at session
	// creation time and never regenerated. Independent of path/name so
	// renames, moves, and re-imports do not change identity.
	//
	// Do NOT confuse with OxSID (per-agent-instance, reused across many
	// recordings during a 24h prime window) or AgentID (per-agent, reused
	// across all of that agent's recordings).
	//
	// # Backwards compatibility
	//
	// Pre-existing meta.json files do not carry this field. The compat model:
	//
	//   - JSON tag is `omitempty` — older readers see no schema change;
	//     newer readers see "" for legacy sessions.
	//   - Version is NOT bumped — additive optional field, no breaking
	//     change to the on-disk format.
	//   - Legacy sessions on disk are NEVER backfilled automatically. The
	//     deterministic EffectiveSessionID() helper synthesizes a stable
	//     ses_<UUIDv5> from (RepoID, SessionName) on every read, so
	//     consumers always get a ses_-prefixed value without writing to
	//     old meta.json. Doctor offers an opt-in backfill (FixLevelSuggested).
	//   - All consumers MUST go through EffectiveSessionID() rather than
	//     reading SessionID directly. Direct reads return "" for legacy
	//     and silently break dedup/lookup.
	SessionID string `json:"session_id,omitempty"`

	// ContinuedFromSessionID links this recording to the prior finalized
	// recording created for the same native coding-agent session.
	ContinuedFromSessionID string `json:"continued_from_session_id,omitempty"`

	AgentType string    `json:"agent_type"` // "claude-code", "cursor", etc.
	Model     string    `json:"model,omitempty"`
	Title     string    `json:"title,omitempty"`
	CreatedAt time.Time `json:"created_at"`

	// EntryCount is the number of CONVERSATION entries: user messages, assistant
	// messages, and every tool call. It counts what the adapter read out of the
	// agent's own session file, so the type:"header"/type:"footer" records ox
	// writes into raw.jsonl are NOT included — `wc -l raw.jsonl` runs slightly
	// ahead of this, and that gap is framing, not loss.
	//
	// It is NOT a turn count — one response turn
	// routinely produces dozens of entries — and it is the authoritative size of
	// a finished session, which is why finalize clears TurnCount and leaves this
	// one. A draft is the only state that carries both counters; see ADR-029's
	// consumer contract for why that pairing is where a reader picks the wrong
	// "size".
	EntryCount int `json:"entry_count,omitempty"`

	// PromptsSeen is how many prompts the agent's prompt hook reported while
	// the recording ran; PromptsCaptured is how many user turns the published
	// recording holds. Fewer captured than seen means the reader dropped
	// prompts, which otherwise looks exactly like a quiet session. Counts
	// only, never prompt text: meta.json is shared through the Ledger. Both
	// are absent when no prompt was counted (older recordings, agents without
	// a prompt hook), so nothing compares against a zero that was never
	// measured; PromptsCaptured is a pointer because zero captured is the
	// loss that most needs to show.
	PromptsSeen     int  `json:"prompts_seen,omitempty"`
	PromptsCaptured *int `json:"prompts_captured,omitempty"`

	Summary             string     `json:"summary,omitempty"`
	StopReason          string     `json:"stop_reason,omitempty"`        // how session ended (session.StopReason* constants)
	StopDetail          string     `json:"stop_detail,omitempty"`        // human-readable detail (matched message, capped 512B)
	StopSource          string     `json:"stop_source,omitempty"`        // adapterprotocol.TerminalSource* (structured / regex / exit_code)
	StopPatternID       string     `json:"stop_pattern_id,omitempty"`    // which adapter pattern fired
	StopResetsAtRaw     string     `json:"stop_resets_at_raw,omitempty"` // raw reset-time substring as matched
	StopResetsAt        *time.Time `json:"stop_resets_at,omitempty"`     // parsed absolute reset time, may be nil even when raw populated
	RepoID              string     `json:"repo_id,omitempty"`
	SageoxScore         *float64   `json:"sageox_score,omitempty"`          // agent's self-reported contribution score (0.0-1.0)
	SageoxScoreCategory string     `json:"sageox_score_category,omitempty"` // named category: none, minor, moderate, significant, critical
	SageoxScoreReason   string     `json:"sageox_score_reason,omitempty"`   // detailed explanation of SageOx influence

	// SageoxScoreSource records where SageoxScore came from: "self-reported"
	// when a per-agent score file was consumed at finalize, "" otherwise
	// (legacy meta, or no score was ever written). Lets readers tell an
	// agent's own claim apart from the derived ContextUse category without
	// sniffing which fields happen to be populated. omitempty for round-trip.
	SageoxScoreSource string `json:"sageox_score_source,omitempty"`

	// ContextUse is the surfaced-vs-used rollup derived at finalize from the
	// session's context-trace.jsonl (contextuse.Build). Refs only, never
	// content. Nil when the recording produced no trace events. A draft
	// placeholder MUST NOT carry it — a draft is counters-only and purged
	// wholesale at finalize (validateDraftShape). omitempty for round-trip.
	ContextUse *contextuse.Rollup `json:"context_use,omitempty"`

	// SummaryStatus and ValidationError mirror the same-named fields on
	// pkg/sessionsummary.SummarizeResponse. SummaryStatus is the
	// structured signal — readers should prefer it over sniffing
	// Summary for sentinel error strings. ValidationError is ops-only;
	// it MUST NEVER be rendered as a user-visible session title or
	// summary. See ox-qqka for the leak this prevents.
	//
	// Both are omitempty so older readers and older on-disk meta.json
	// files keep working unchanged.
	SummaryStatus   string `json:"summary_status,omitempty"`
	ValidationError string `json:"validation_error,omitempty"`

	// SummaryAttempts counts how many daemon-side LLM summarization
	// attempts have produced a failure stub for this session. Used by
	// the daemon to cap retries: after MaxSummaryAttempts the status
	// is flipped to "unrecoverable" and the daemon stops re-finalizing.
	// Without this, an LLM that consistently fails on a given session
	// (e.g. raw.jsonl is corrupt, prompt is too large, model is having
	// a bad day) ends up burning tokens on every anti-entropy cycle
	// and overwriting whatever local state existed with the same
	// failure-stub shape. omitempty so older meta.json files keep
	// working unchanged.
	SummaryAttempts int `json:"summary_attempts,omitempty"`

	// Redactions is the append-only log of redaction passes that have
	// touched this session's content. Each pass records who applied it,
	// which detector catalog was in force (version + hash), and a
	// summary plus per-finding metadata — NEVER the matched bytes (the
	// same ox-zyg7 rule that governs audit output). Designed so that
	// "did the redactor run, when, with which rules, and what did it
	// catch?" is auditable months later, and so re-runs after the
	// catalog evolves can identify findings the older ruleset missed.
	//
	// # Concurrent-write safety (LOAD-BEARING)
	//
	// Mutations to this field MUST go through MutateSessionMeta so
	// concurrent CLI / daemon writers serialize at the filesystem
	// level — same flock path that prevented ox-lrrq from being
	// recreated when this schema was added.
	//
	// WARNING (tracked in ox-q42i): there are pre-existing
	// read-modify-write call sites that bypass MutateSessionMeta and
	// call WriteSessionMetaOnly / WriteSessionMeta directly:
	//
	//   - cmd/ox/session_push_summary.go        (Files update)
	//   - cmd/ox/session_regenerate.go          (Files update)
	//   - cmd/ox/session_upload_cmd.go          (Files update)
	//   - cmd/ox/agent_session.go               (initial write + Files update)
	//   - cmd/ox/agent_session_recover.go       (Files update)
	//   - cmd/ox/session_repair_meta_summary.go (summary fields)
	//
	// FIXED in GH #710 — these two were the worst offenders because they
	// rebuilt meta from a builder rather than mutating what was on disk,
	// so they dropped fields outright rather than merely racing:
	//
	//   - internal/daemon/agentwork/session_finalize.go
	//   - cmd/ox/doctor_session_upload_retry.go
	//
	// Each remaining site races with concurrent writers and can lose
	// updates — including new Redactions entries written by
	// ox session redact between the racing reader's read and write.
	// The risk is bounded today because redact-history runs are
	// operator-initiated and the daemon doesn't run during them in
	// practice, but the invariant is fragile. Tracked separately so
	// the cleanup lands in a focused PR.
	//
	// `make check-session-meta-rmw` fails the build on any NEW bypass; the
	// list above is its allowlist.
	//
	// omitempty so legacy meta.json files keep round-tripping and
	// older readers ignore the new field.
	Redactions []RedactionPass `json:"redactions,omitempty"`

	// ProducedCommits is the reverse-direction index linking this session to
	// the git commits authored during the recording. Populated by the
	// post-commit hook on the producing repo while the recording is active
	// and folded into meta.json at session-stop / finalize.
	//
	// Source-of-truth note: the canonical forward link is the
	// SageOx-Session: trailer on each commit message (commit→session). This
	// list is a structured reverse index for fast session→commits lookup
	// in session view / query, NOT a replacement for the trailer. If the
	// two disagree (e.g. because a closed-session post-rewrite went stale),
	// the trailer wins during reconciliation.
	//
	// Staleness model (D3): post-rewrite updates this list ONLY while the
	// recording is still active. If the user rebases a commit range after
	// session stop, entries here may reference SHAs no longer reachable in
	// git log; `ox doctor` surfaces this as a soft signal but does not
	// auto-mutate closed sessions.
	//
	// omitempty so older meta.json files (pre-Phase B) round-trip unchanged.
	ProducedCommits []string `json:"produced_commits,omitempty"`

	// LinkedPRs is the set of GitHub pull-request references (URL or
	// owner/repo#N form) this session is associated with. Populated by the
	// pre-push hook when a PR exists for the pushed branch, and folded into
	// meta.json at session stop. The server-side reconciler (epic ox-fdre,
	// v2) is the user-visible source of truth for PR↔session mapping via
	// sticky PR comments; this field is the CLI-side mirror used by
	// `ox session view` and `ox query`. omitempty for legacy round-trip.
	LinkedPRs []string `json:"linked_prs,omitempty"`

	// LinkedIssues is the set of GitHub issue references (owner/repo#N or
	// URL) this session touched, extracted from commit-message footers
	// (Fixes #N / Closes #N / Resolves #N / GH-N) on the pushed range and
	// from any LinkedPR body. omitempty for legacy round-trip.
	LinkedIssues []string `json:"linked_issues,omitempty"`

	// ProducedPlans is the reverse-direction index of plan slugs captured
	// during this recording (the forward link lives on each plan's meta.json
	// as provenance.session_id). Accumulated in RecordingState.ProducedPlans
	// while the recording is active and folded into meta.json at session-stop
	// — exactly mirroring ProducedCommits. An aborted session never reaches
	// this fold, so the plan's forward link is the sole record in that case.
	// omitempty so older meta.json files round-trip unchanged.
	ProducedPlans []string `json:"produced_plans,omitempty"`

	// LinkageStatus is the upload/notify lifecycle state for PR/issue
	// linkage. See docs/specs/session-pr-issue-linkage.md (v1.5) for the
	// state machine: pending → staged → uploaded → notified, with *_failed
	// branches retried by `ox doctor`. Empty string == legacy/unknown,
	// treated as pre-linkage and never blocking. omitempty for round-trip.
	LinkageStatus string `json:"linkage_status,omitempty"`

	// NativeSessions lists every native coding-agent session id this recording
	// observed, in first-seen order. It is how an external artifact labeled
	// with the agent's own session id (a Claude Code trace, a native transcript)
	// is matched to a recording. One recording can span several ids (/clear
	// re-primes into the same recording when no hook stops it) and several
	// recordings can share one id (stop and restart, resume), so this is a
	// list, not a scalar. Accumulated in RecordingState.NativeSessions on every
	// SessionStart and folded in at finalize by every door (explicit stop,
	// SessionEnd hook, daemon orphan sweep, recover). Agents that expose no id
	// record nothing here. omitempty so older meta.json files round-trip.
	NativeSessions []NativeSession `json:"native_sessions,omitempty"`

	// Trace describes optional locally captured, identity-scrubbed OTLP files.
	// Legacy recordings omit it; unknown capture observations remain null.
	Trace *model.Metadata `json:"trace,omitempty"`

	// StoppedAt is when the recording stopped, set by every finalize door.
	// CreatedAt has always been recorded; without a stop time anything sliced
	// at the end of a recording is meaningless. Precedence at finalize: the
	// time the stop was requested (explicit stop, SessionEnd, /clear), else the
	// stop time carried in raw.jsonl (header or footer), else the last entry's
	// timestamp, else the raw.jsonl file's modification time, else the
	// finalize time — see session.ResolveStoppedAt. Every step but the last
	// is a property of the recording, so a retried upload writes the same
	// value. omitempty for legacy round-trip.
	StoppedAt *time.Time `json:"stopped_at,omitempty"`

	// Draft marks this meta.json as an EARLY PLACEHOLDER published while the
	// recording is still in progress — not a finalized session record. It
	// exists so https://<endpoint>/c/<session_id> resolves for links already
	// circulating in PR bodies and commit trailers, long before session stop.
	//
	// A draft directory contains meta.json and NOTHING ELSE. In particular it
	// contains no raw.jsonl: writing real transcript bytes to the git-tracked
	// <ledger>/sessions/<name>/raw.jsonl breaks LFS linkage (the ledger then
	// rejects every future push, for every teammate, with "LFS objects are
	// missing") and defeats the daemon's pointer-stub skip in
	// session_finalize.go, causing re-finalize and clobber. See
	// .claude/rules/cache-only-design.md and the 2026-04-25 Phase 2 incident.
	// That structural emptiness is also the privacy guarantee: a draft cannot
	// contain turn data, by construction, so aborting one cannot leak.
	//
	// # Provisionality invariant (LOAD-BEARING)
	//
	// While Draft is true, EVERY file in that session directory is provisional
	// and is purged wholesale at finalize. The SageOx server may author
	// summary.json / summary.md against the zero-turn draft and push them; a
	// finalize-time `git pull --rebase` folds those into the working tree, and
	// they MUST NOT survive into the finalized session as if an LLM had read
	// the transcript. A whitelist of "files we know the server might write"
	// rots the first time the server writes something new; deleting the whole
	// directory cannot.
	//
	// Every consumer that treats "sessions/<name>/meta.json exists" as "this
	// session is real" MUST branch on IsDraft() first — never read this field
	// directly.
	//
	// Back-compat: an absent key means "not a draft". omitempty keeps every
	// existing meta.json byte-identical and older readers unaffected. Version
	// is deliberately NOT bumped — additive optional field, same policy as
	// SessionID.
	Draft bool `json:"draft,omitempty"`

	// TurnCount is the number of agent response turns observed when this
	// meta.json was written. Drafts set it (and refresh it periodically) purely
	// so the server's in-progress /c/ page can show forward motion — a climbing
	// counter is the signal that distinguishes "recording is working" from
	// "recording is silently broken". Counters only, never content.
	//
	// Finalize clears it: EntryCount is the authoritative measure of a finished
	// session, and leaving both would invite consumers to disagree about which
	// one means "size".
	TurnCount int `json:"turn_count,omitempty"`

	// UpdatedAt is when this meta.json was last rewritten. Only drafts set it,
	// so the server can distinguish a live draft from one whose agent died
	// mid-session. Finalize clears it, leaving CreatedAt as the only timestamp
	// on a finished session.
	UpdatedAt *time.Time `json:"updated_at,omitempty"`

	Files map[string]FileRef `json:"files"` // OID manifest: filename -> ref
}

// IsDraft reports whether this meta.json is an in-progress draft placeholder
// rather than a finalized session record. Nil-safe: a nil meta is not a draft.
//
// All consumers MUST go through this helper rather than reading m.Draft, so
// the nil-safety and the "absent key == not a draft" back-compat rule live in
// exactly one place. Reading m.Draft directly on a nil meta panics, and every
// consumer here is on a path where an unreadable meta.json is normal.
//
// Fail-safe direction: an unreadable meta.json yields a nil *SessionMeta and
// therefore reports NOT a draft. That is deliberate. "Treat as draft" is the
// destructive direction — it makes doctor skip a session whose upload failed,
// and makes abort delete a directory it should refuse to touch.
func (m *SessionMeta) IsDraft() bool { return m != nil && m.Draft }

// ClearDraft removes every draft-only marker. MUST be called by any finalize
// path that MUTATES an existing meta.json in place rather than rebuilding it
// from a builder.
//
// This is not belt-and-suspenders. The daemon's finalize does `next := current`
// inside MutateSessionMeta — it deliberately preserves every field it does not
// own, which is correct for redactions / produced_commits / linkage but would
// silently carry Draft=true through finalization, leaving a fully-finalized
// session that every consumer keeps treating as provisional (and that doctor
// keeps refusing to repair). The CLI path rebuilds from sessionMetaBase and
// clears these implicitly; calling ClearDraft explicitly in both makes the two
// paths agree by construction instead of by coincidence.
func (m *SessionMeta) ClearDraft() {
	if m == nil {
		return
	}
	m.Draft = false
	m.TurnCount = 0
	m.UpdatedAt = nil
}

// RedactionPass records a single end-to-end pass of the redactor against
// a session's content files. Append-only: a later pass NEVER overwrites
// an earlier one in meta.json; supersession is expressed via the
// Supersedes back-pointer so the audit trail stays complete.
type RedactionPass struct {
	// PassID is a UUIDv7 (time-sortable) that uniquely identifies this
	// pass across the ledger. Later passes can reference it via
	// Supersedes when they replace a finding the earlier pass made.
	PassID string `json:"pass_id"`

	// AppliedAt is the UTC instant the pass committed its changes.
	AppliedAt time.Time `json:"applied_at"`

	// AppliedBy identifies what code path ran the redactor. Useful for
	// distinguishing write-time chokepoint redaction from after-the-
	// fact `ox session redact-history` rewrites. Examples:
	//   "ox session redact-history"
	//   "ox session redact-history (dry-run)"  -- never persisted; here for clarity
	//   "RawWriter (session-stop)"             -- future write-time integration
	AppliedBy string `json:"applied_by"`

	// CatalogVersion is the human-readable identifier of the detector
	// catalog (e.g. "ox-secrets-2026-05-11-N7"). Tracks WHICH ruleset
	// was applied so future re-audits can decide whether the session
	// needs a re-run under a newer catalog. Always paired with
	// CatalogHash to detect locally-modified rules even when the
	// version string matches.
	CatalogVersion string `json:"catalog_version"`

	// CatalogHash is a sha256 hex string over the canonicalized
	// detector set (name + pattern source + skipif + keywords). Detects
	// "you said catalog v3 but your rules don't actually match the
	// official v3 set" cases that the version string alone misses.
	CatalogHash string `json:"catalog_hash"`

	// Summary is the aggregate finding count and per-detector
	// breakdown for this pass. Cheap to read without pulling Entries.
	Summary RedactionPassSummary `json:"summary"`

	// Entries lists every finding the pass acted on. Detector + file +
	// line only — NEVER the matched bytes.
	Entries []RedactionEntry `json:"entries,omitempty"`

	// Supersedes references PassIDs of earlier passes whose findings
	// this pass replaces (e.g. a more-specific per-prefix github
	// detector replacing a generic one). Empty for a fresh pass.
	Supersedes []string `json:"supersedes,omitempty"`
}

// RedactionPassSummary is the at-a-glance roll-up for a RedactionPass.
type RedactionPassSummary struct {
	Total      int            `json:"total"`
	ByDetector map[string]int `json:"by_detector,omitempty"`
}

// RedactionEntry is a single finding within a RedactionPass. Records
// where the match was (file + line) and which detector fired, never
// the matched bytes. char_offset / match_len could be added later for
// finer-grained re-audit; intentionally omitted today to keep
// meta.json compact.
type RedactionEntry struct {
	File     string `json:"file"`     // relative to session dir, e.g. "raw.jsonl"
	Line     int    `json:"line"`     // 1-based line number in pre-redaction file
	Detector string `json:"detector"` // SecretPattern.Name
}

// MaxSummaryAttempts caps how many failure-stub-producing daemon LLM
// summarization passes will run for a single session before the daemon
// flips SummaryStatus to "unrecoverable" and stops retrying. Three is
// enough to absorb a transient LLM hiccup without burning unbounded
// tokens on a structurally-broken session.
const MaxSummaryAttempts = 3

// LinkageStatus lifecycle values for SessionMeta.LinkageStatus and
// RecordingState.LinkageStatus. See docs/specs/session-pr-issue-linkage.md
// (v1.5) for the full state machine. Empty string is the legacy/unknown
// zero value and is treated as pre-linkage — never blocking.
const (
	// LinkageStatusPending — session exists locally with linkage intent;
	// not yet eligible for any PR-comment posting.
	LinkageStatusPending = "pending"
	// LinkageStatusStaged — meta.json written, content in cache, LFS upload
	// not yet attempted.
	LinkageStatusStaged = "staged"
	// LinkageStatusUploaded — meta.json + LFS blobs + git push all landed;
	// the session URL is viewable.
	LinkageStatusUploaded = "uploaded"
	// LinkageStatusNotified — SageOx server has been told of the upload.
	LinkageStatusNotified = "notified"
	// LinkageStatusUploadFailed — upload transition errored; doctor retries.
	LinkageStatusUploadFailed = "upload_failed"
	// LinkageStatusNotifyFailed — notify transition errored; doctor retries.
	LinkageStatusNotifyFailed = "notify_failed"
)

// FileRef identifies a session content file by storage backend, OID
// (for LFS files), and size.
//
// # Storage tag
//
// The Storage field declares which backend holds the bytes:
//
//   - StorageLFS — content is in the LFS blob store, identified by OID.
//     The in-place git-tracked file is a ~130-byte pointer.
//   - StorageGit — content is committed directly to git as a regular blob
//     (small JSON, e.g. summary.json). OID is empty.
//
// # Backwards compatibility
//
// Pre-Storage meta.json files have FileRef{OID, Size} and no Storage field.
// JSON unmarshalling leaves Storage="" on those entries; the reader's
// canonical helper FileRef.EffectiveStorage() promotes empty to StorageLFS
// (the only legal value at the time those files were written). All call
// sites MUST go through EffectiveStorage() rather than reading f.Storage
// directly. Writers set Storage explicitly for new entries; legacy entries
// stay untouched on disk until something rewrites the manifest.
//
// See ADR-016 (delegation) and meta.json manifest refactor (bd ox-9mrk).
type FileRef struct {
	Storage string `json:"storage,omitempty"` // "lfs" | "git"; empty == "lfs" for legacy reads
	OID     string `json:"oid,omitempty"`     // "sha256:<hex>" — populated only for Storage=="lfs"
	Size    int64  `json:"size"`              // bytes (always populated)
}

// FileRef storage backends. Use these constants rather than string literals.
const (
	StorageLFS = "lfs"
	StorageGit = "git"
)

// EffectiveStorage returns the storage backend for this FileRef, promoting
// empty (legacy meta.json with no storage tag) to StorageLFS. All readers
// that branch on storage MUST use this helper.
func (f FileRef) EffectiveStorage() string {
	if f.Storage == "" {
		return StorageLFS
	}
	return f.Storage
}

// IsLFS reports whether this FileRef is stored in LFS (including legacy
// entries with no Storage field).
func (f FileRef) IsLFS() bool {
	return f.EffectiveStorage() == StorageLFS
}

// IsGit reports whether this FileRef is stored directly in git (no LFS).
func (f FileRef) IsGit() bool {
	return f.EffectiveStorage() == StorageGit
}

// HydrationStatus describes whether a session's content files are present locally.
type HydrationStatus string

const (
	// HydrationStatusHydrated means all content files are present locally.
	HydrationStatusHydrated HydrationStatus = "hydrated"
	// HydrationStatusDehydrated means no content files are present (only meta.json).
	HydrationStatusDehydrated HydrationStatus = "dehydrated"
	// HydrationStatusPartial means some content files are present.
	HydrationStatusPartial HydrationStatus = "partial"
)

// ValidateRelativePath rejects filenames that could escape a directory boundary.
// Call this on any filename from meta.json, import manifests, or other
// trust-boundary-crossing paths before using it in filepath.Join.
func ValidateRelativePath(name string) error {
	if name == "" {
		return fmt.Errorf("empty path")
	}
	if filepath.IsAbs(name) {
		return fmt.Errorf("absolute path not allowed: %s", name)
	}
	if strings.Contains(name, `\`) {
		return fmt.Errorf("backslash not allowed in path: %s", name)
	}
	cleaned := filepath.Clean(name)
	if cleaned != name {
		return fmt.Errorf("path must be clean (got %q, cleaned to %q)", name, cleaned)
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return fmt.Errorf("path traversal not allowed: %s", name)
		}
	}
	return nil
}

// NativeSession is one native coding-agent session id observed by a
// recording, with where it came from and when. Source is the agent's own
// SessionStart reason when it provides one (Claude Code: startup, resume,
// clear, compact) and empty otherwise. FirstSeen/LastSeen bracket the
// SessionStart events that reported this id; LastSeen advances on every
// repeat sighting (compact re-reports the same id).
type NativeSession struct {
	ID        string    `json:"id"`
	Source    string    `json:"source,omitempty"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
}

// RecordNativeSession appends id to sessions or, when id is already listed,
// advances that entry's LastSeen (and fills an empty Source). Returns the
// updated slice. An empty id is ignored so callers can pass whatever the
// agent gave them without guarding. Shared by the live RecordingState and
// any test that builds the list by hand so the dedup rule has one home.
func RecordNativeSession(sessions []NativeSession, id, source string, at time.Time) []NativeSession {
	if id == "" {
		return sessions
	}
	for i := range sessions {
		if sessions[i].ID != id {
			continue
		}
		if at.After(sessions[i].LastSeen) {
			sessions[i].LastSeen = at
		}
		if sessions[i].Source == "" {
			sessions[i].Source = source
		}
		return sessions
	}
	return append(sessions, NativeSession{ID: id, Source: source, FirstSeen: at, LastSeen: at})
}

// SessionMetaBuilder constructs SessionMeta with required fields and optional setters.
type SessionMetaBuilder struct {
	meta SessionMeta
}

// NewSessionMeta creates a builder with required fields pre-filled.
func NewSessionMeta(sessionName, username, agentID, agentType string, createdAt time.Time) *SessionMetaBuilder {
	return &SessionMetaBuilder{
		meta: SessionMeta{
			Version:     "1.0",
			SessionName: sessionName,
			Username:    username,
			AgentID:     agentID,
			AgentType:   agentType,
			CreatedAt:   createdAt,
			Files:       make(map[string]FileRef),
		},
	}
}

func (b *SessionMetaBuilder) Model(m string) *SessionMetaBuilder {
	b.meta.Model = m
	return b
}

func (b *SessionMetaBuilder) Title(t string) *SessionMetaBuilder {
	b.meta.Title = t
	return b
}

func (b *SessionMetaBuilder) Summary(s string) *SessionMetaBuilder {
	b.meta.Summary = s
	return b
}

func (b *SessionMetaBuilder) EntryCount(n int) *SessionMetaBuilder {
	b.meta.EntryCount = n
	return b
}

// PromptCapture records the prompts the agent reported against the user
// turns the recording holds. Nothing is set when none were seen.
func (b *SessionMetaBuilder) PromptCapture(seen, captured int) *SessionMetaBuilder {
	if seen <= 0 {
		return b
	}
	b.meta.PromptsSeen = seen
	b.meta.PromptsCaptured = &captured
	return b
}

func (b *SessionMetaBuilder) UserID(id string) *SessionMetaBuilder {
	b.meta.UserID = id
	return b
}

func (b *SessionMetaBuilder) RepoID(id string) *SessionMetaBuilder {
	b.meta.RepoID = id
	return b
}

// ProducedCommits sets the reverse-direction commit-SHA index for this
// session. Caller passes the SHAs accumulated by the post-commit hook in
// RecordingState during the active recording. Order preserves commit
// order; duplicates are not deduplicated (callers do that if needed).
func (b *SessionMetaBuilder) ProducedCommits(shas []string) *SessionMetaBuilder {
	b.meta.ProducedCommits = shas
	return b
}

// ProducedPlans sets the reverse-direction plan-slug index for this session.
// Caller passes the slugs accumulated in RecordingState.ProducedPlans during
// the active recording. Order preserves capture order; duplicates are not
// deduplicated here (the append site dedups).
func (b *SessionMetaBuilder) ProducedPlans(slugs []string) *SessionMetaBuilder {
	b.meta.ProducedPlans = slugs
	return b
}

// LinkedPRs sets the GitHub pull-request references for this session.
func (b *SessionMetaBuilder) LinkedPRs(prs []string) *SessionMetaBuilder {
	b.meta.LinkedPRs = prs
	return b
}

// LinkedIssues sets the GitHub issue references for this session.
func (b *SessionMetaBuilder) LinkedIssues(issues []string) *SessionMetaBuilder {
	b.meta.LinkedIssues = issues
	return b
}

// NativeSessions sets the native coding-agent session ids observed during
// the recording. Caller passes RecordingState.NativeSessions (or the list
// recovered from the raw.jsonl header when the state file is already gone).
func (b *SessionMetaBuilder) NativeSessions(sessions []NativeSession) *SessionMetaBuilder {
	b.meta.NativeSessions = sessions
	return b
}

// StoppedAt stamps the recording stop time. A zero time is ignored so a
// door that could not resolve one leaves the field absent rather than
// writing 0001-01-01.
func (b *SessionMetaBuilder) StoppedAt(t time.Time) *SessionMetaBuilder {
	if t.IsZero() {
		return b
	}
	b.meta.StoppedAt = &t
	return b
}

// LinkageStatus sets the upload/notify lifecycle state. Use the
// LinkageStatus* constants.
func (b *SessionMetaBuilder) LinkageStatus(status string) *SessionMetaBuilder {
	b.meta.LinkageStatus = status
	return b
}

// SessionID stamps the per-recording ses_<UUIDv7>. Caller is expected to
// pass sessionid.GenerateSessionID() at session creation time. Never
// regenerated: MutateSessionMeta-based RMW paths preserve it via JSON
// round-trip.
func (b *SessionMetaBuilder) SessionID(id string) *SessionMetaBuilder {
	b.meta.SessionID = id
	return b
}

// ContinuedFromSessionID links this recording to the prior finalized half of
// the same native coding-agent session.
func (b *SessionMetaBuilder) ContinuedFromSessionID(id string) *SessionMetaBuilder {
	b.meta.ContinuedFromSessionID = id
	return b
}

func (b *SessionMetaBuilder) StopReason(reason string) *SessionMetaBuilder {
	b.meta.StopReason = reason
	return b
}

// TerminalStop stamps the adapter-detected terminal-stop metadata in one
// call so the daemon's terminal-error handler doesn't have to chain six
// setters. Detail is truncated to 512 bytes by the caller before this is
// invoked (the protocol caps it at the wire boundary).
func (b *SessionMetaBuilder) TerminalStop(reason, source, patternID, detail, resetsRaw string, resetsAt *time.Time) *SessionMetaBuilder {
	b.meta.StopReason = reason
	b.meta.StopSource = source
	b.meta.StopPatternID = patternID
	b.meta.StopDetail = detail
	b.meta.StopResetsAtRaw = resetsRaw
	b.meta.StopResetsAt = resetsAt
	return b
}

func (b *SessionMetaBuilder) WithFiles(f map[string]FileRef) *SessionMetaBuilder {
	b.meta.Files = f
	return b
}

func (b *SessionMetaBuilder) SageoxScore(score float64, category, reason string) *SessionMetaBuilder {
	b.meta.SageoxScore = &score
	b.meta.SageoxScoreCategory = category
	b.meta.SageoxScoreReason = reason
	return b
}

// SageoxScoreSource stamps where the sageox_score came from
// (SageoxScoreSourceSelfReported when a score file was consumed).
func (b *SessionMetaBuilder) SageoxScoreSource(source string) *SessionMetaBuilder {
	b.meta.SageoxScoreSource = source
	return b
}

// ContextUse attaches the finalize-time context-use rollup. A nil rollup
// leaves the field unset so meta.json omits it.
func (b *SessionMetaBuilder) ContextUse(r *contextuse.Rollup) *SessionMetaBuilder {
	b.meta.ContextUse = r
	return b
}

// SummaryStatus stamps the lifecycle status (ok / pending /
// failed_validation / unrecoverable). Use the SummaryStatus* constants
// from pkg/sessionsummary, mirrored here.
func (b *SessionMetaBuilder) SummaryStatus(status string) *SessionMetaBuilder {
	b.meta.SummaryStatus = status
	return b
}

// ValidationError records the ops-facing validator diagnostic. Callers
// must never put this string into Title or Summary — it is engineer-
// visible only. See ox-qqka for the leak this prevents.
func (b *SessionMetaBuilder) ValidationError(msg string) *SessionMetaBuilder {
	b.meta.ValidationError = msg
	return b
}

// SummaryAttempts stamps the daemon's failure-stub retry counter. Used
// by the daemon path to cap how many times a structurally-broken
// session is re-finalized before being marked unrecoverable. Inline
// (CLI) writers should leave this at zero.
func (b *SessionMetaBuilder) SummaryAttempts(n int) *SessionMetaBuilder {
	b.meta.SummaryAttempts = n
	return b
}

// Build returns the constructed SessionMeta.
func (b *SessionMetaBuilder) Build() *SessionMeta {
	return &b.meta
}

const metaFilename = "meta.json"

// SageoxScoreSourceSelfReported is the SageoxScoreSource value for a score the
// AI coworker reported about itself via the per-agent score file.
const SageoxScoreSourceSelfReported = "self-reported"

// ContextUseRollupFromDir derives the context-use rollup from the
// context-trace.jsonl in dir — the directory holding the session's REAL
// raw.jsonl bytes (the local recording cache, or the ledger cache), never a
// ledger directory whose artifacts have already become LFS pointer stubs.
// Returns nil when there is no trace, the trace is a pointer stub, it is
// unreadable, or it holds no events: the caller then leaves meta.context_use
// untouched. A partially readable trace still rolls up what was read.
func ContextUseRollupFromDir(dir string, producedCommits int, allowJudged bool) *contextuse.Rollup {
	if dir == "" {
		return nil
	}
	tracePath := filepath.Join(dir, contexttrace.FileName)
	if _, err := os.Stat(tracePath); err != nil {
		return nil
	}
	if IsPointerFile(tracePath) {
		slog.Debug("context-use rollup skipped: trace is an LFS pointer stub", "path", tracePath)
		return nil
	}
	events, err := contexttrace.ReadEvents(tracePath)
	if err != nil {
		slog.Debug("context-use rollup: partial trace read", "path", tracePath, "error", err)
	}
	if len(events) == 0 {
		return nil
	}
	r := contextuse.Build(events, contextuse.Surfaced(events), producedCommits, allowJudged)
	return &r
}

// WriteSessionMeta writes meta.json to the given session directory.
// When meta.Files is populated, also replaces content files with LFS pointer
// files (standard git-lfs naming). Pointer write failures are non-fatal —
// session data is safe in LFS + meta.json regardless.
//
// Callers that need to push content files to git BEFORE replacing them with
// pointer stubs should use WriteSessionMetaOnly followed by WritePointerFiles
// after a successful push.
func WriteSessionMeta(sessionPath string, meta *SessionMeta) error {
	if err := WriteSessionMetaOnly(sessionPath, meta); err != nil {
		return err
	}

	// replace content files with LFS pointer files for GC protection.
	// AssertUploaded: meta.Files is the persisted manifest of blobs already in
	// the store (WriteSessionMeta's callers upload before persisting it).
	if len(meta.Files) > 0 {
		if _, err := WritePointerFiles(sessionPath, AssertUploadedManifest(meta.Files)); err != nil {
			slog.Warn("LFS pointer file write failed", "error", err, "path", sessionPath)
		}
	}

	return nil
}

// WriteSessionMetaOnly writes meta.json without replacing content files with
// LFS pointer stubs. Use this when content files must remain intact until a
// successful git push — call WritePointerFiles separately after the push so that
// push failure never leaves a session with pointer stubs but no remote copy.
//
// The on-disk write is atomic via fileutil.AtomicWriteBytes (random temp +
// fsync + rename + parent dir fsync). The previous implementation used the
// literal "meta.json.tmp" as the temp path, which raced with concurrent
// writers — both rename'd the same temp inode and one writer saw ENOENT.
// Random suffix per write closes that loophole.
//
// Callers that mutate meta.json (read → modify → write) MUST do the entire
// RMW under MutateSessionMeta so the daemon and CLI don't lose each other's
// fields. WriteSessionMetaOnly itself is unlocked for backwards compat;
// MutateSessionMeta is the safe path.
func WriteSessionMetaOnly(sessionPath string, meta *SessionMeta) error {
	if meta == nil {
		return fmt.Errorf("nil session meta")
	}

	// Boundary guard: refuse to persist a meta.json whose user-visible
	// Title or Summary carries a known validator/error string. This is
	// the cross-layer invariant from ox-4ggw — even if a producer-side
	// fix regresses (ox-qqka, ox-wstd), the writer rejects the leak so
	// it never reaches consumers.
	if err := meta.Validate(); err != nil {
		return fmt.Errorf("session meta failed invariant: %w", err)
	}

	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal session meta: %w", err)
	}

	metaPath := filepath.Join(sessionPath, metaFilename)
	if err := fileutil.AtomicWriteBytes(metaPath, data, 0o644); err != nil {
		return fmt.Errorf("write session meta: %w", err)
	}
	return nil
}

// MutateSessionMeta runs an exclusive read-modify-write under an advisory
// flock on meta.json. Any code path where the daemon and CLI both mutate
// the manifest (session_finalize summary write, session_upload artifact
// registration) MUST go through this so they serialize at the FS level.
//
// The mutator is given a fresh copy of the on-disk SessionMeta to mutate
// in place. If the file does not exist, mutator receives nil and may
// return a freshly-constructed *SessionMeta to write; returning nil
// without writing is a no-op (useful for "only update if exists"
// guards). Returning an error aborts the write.
func MutateSessionMeta(ctx context.Context, sessionPath string, mutate func(*SessionMeta) (*SessionMeta, error)) error {
	metaPath := filepath.Join(sessionPath, metaFilename)
	return fileutil.WithFileLock(ctx, metaPath, func() error {
		meta, readErr := ReadSessionMeta(sessionPath)
		if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
			return readErr
		}
		// pass nil if file truly missing; mutator decides whether to seed
		var arg *SessionMeta
		if readErr == nil {
			arg = meta
		}
		out, mutErr := mutate(arg)
		if mutErr != nil {
			return mutErr
		}
		if out == nil {
			return nil // mutator chose not to write
		}
		return WriteSessionMetaOnly(sessionPath, out)
	})
}

// ReadSessionMeta reads meta.json from the given session directory.
func ReadSessionMeta(sessionPath string) (*SessionMeta, error) {
	metaPath := filepath.Join(sessionPath, metaFilename)

	data, err := os.ReadFile(metaPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Wrap with %w so callers can use errors.Is(err, fs.ErrNotExist)
			// or os.IsNotExist(err). Pre-fix this returned a plain
			// fmt.Errorf("meta.json not found...") which broke the
			// IsNotExist check at every caller (e.g. the repair tool's
			// "skip unfinished sessions" path silently flagged them as
			// errors instead).
			return nil, fmt.Errorf("meta.json not found in %s: %w", sessionPath, err)
		}
		return nil, fmt.Errorf("read session meta file=%s: %w", metaPath, err)
	}
	meta, err := ParseSessionMeta(data)
	if err != nil {
		return nil, fmt.Errorf("parse session meta file=%s: %w", metaPath, err)
	}
	return meta, nil
}

// ParseSessionMeta is ReadSessionMeta's contract applied to bytes, for content that is not on disk
// yet, such as a candidate resolution of a conflicted meta.json.
func ParseSessionMeta(data []byte) (*SessionMeta, error) {
	var meta SessionMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		if gitutil.HasConflictMarkersBytes(data) {
			return nil, fmt.Errorf("unresolved Git conflict markers: %w", err)
		}
		return nil, err
	}
	for filename := range meta.Files {
		if err := ValidateRelativePath(filename); err != nil {
			return nil, fmt.Errorf("unsafe filename in meta.json: %w", err)
		}
	}
	return &meta, nil
}

// CheckHydrationStatus checks which content files are present as real content
// (not LFS pointers) for a session. Files that are missing or contain only an
// LFS pointer are considered dehydrated.
func CheckHydrationStatus(sessionPath string, meta *SessionMeta) HydrationStatus {
	if meta == nil || len(meta.Files) == 0 {
		return HydrationStatusDehydrated
	}

	hydrated := 0
	total := len(meta.Files)

	for filename := range meta.Files {
		if err := ValidateRelativePath(filename); err != nil {
			continue // skip unsafe filenames
		}
		filePath := filepath.Join(sessionPath, filename)
		if _, err := os.Stat(filePath); err != nil {
			continue // missing = dehydrated
		}
		if !IsPointerFile(filePath) {
			hydrated++ // real content, not a pointer
		}
	}

	switch hydrated {
	case 0:
		return HydrationStatusDehydrated
	case total:
		return HydrationStatusHydrated
	default:
		return HydrationStatusPartial
	}
}

// CheckHydrationStatusWithCache checks hydration across the primary session path
// and a cache path. A file counts as hydrated if it exists as real content (not a
// pointer) in the primary path OR exists in the cache path (cache never has pointers).
func CheckHydrationStatusWithCache(sessionPath, cachePath string, meta *SessionMeta) HydrationStatus {
	if meta == nil || len(meta.Files) == 0 {
		return HydrationStatusDehydrated
	}

	hydrated := 0
	total := len(meta.Files)

	for filename := range meta.Files {
		if err := ValidateRelativePath(filename); err != nil {
			continue
		}
		// check primary path
		filePath := filepath.Join(sessionPath, filename)
		if info, err := os.Stat(filePath); err == nil && info.Size() > 0 && !IsPointerFile(filePath) {
			hydrated++
			continue
		}
		// check cache path
		if cachePath != "" {
			cacheFilePath := filepath.Join(cachePath, filename)
			if _, err := os.Stat(cacheFilePath); err == nil {
				hydrated++
				continue
			}
		}
	}

	switch hydrated {
	case 0:
		return HydrationStatusDehydrated
	case total:
		return HydrationStatusHydrated
	default:
		return HydrationStatusPartial
	}
}

// ResolveContentPath returns a path that holds REAL session content (not an
// LFS pointer stub) for filename, choosing in this order:
//
//  1. cacheDir/filename — the canonical hydrated location for content owned
//     by other team members. Cache files are full content by definition.
//  2. sessionDir/filename — only when it exists as real content (not a
//     pointer). This case applies to a coworker's own freshly-recorded
//     session before LFS upload; for any session synced from the ledger,
//     the in-place file MUST be a pointer.
//
// Returns "" when neither location has hydrated content (caller must hydrate).
//
// # CACHE-ONLY DESIGN — DO NOT WRITE TO sessionDir/filename
//
// This resolver enforces a load-bearing invariant: the in-place git-tracked
// file MUST stay as an LFS pointer for any session synced from the ledger.
// The cache is where hydrated content lives. Two failure modes if this
// invariant is broken:
//
//   - commitAndPushLedger globs *.jsonl/*.html/*.md inside the session dir
//     and stages whatever is there. A hydrated in-place raw.jsonl gets
//     committed as a regular git blob, replacing the LFS pointer reference
//     and breaking LFS linkage. The ledger then rejects future pushes for
//     any session whose meta.json references the now-orphaned OID.
//
//   - The daemon's session-finalize anti-entropy skips sessions whose
//     raw.jsonl IS a pointer (internal/daemon/agentwork/session_finalize.go).
//     When in-place is full content, the skip doesn't apply and the daemon
//     can re-finalize already-finalized sessions, racing with concurrent
//     regen and clobbering good summaries with failure-marker stubs.
//
// Both failures were observed in the 2026-04-25 Phase 2 regen:
// 31 of 71 sessions had their summaries clobbered, 2 had raw.jsonl
// committed as full git blobs. See bd ox-4ncz for the post-mortem.
//
// All readers (regenerate, view, lint, token-optimize) MUST consult this
// resolver. Hydration paths (downloadFileFromLFS, hydrateFromLedger) MUST
// write only to cacheDir.
func ResolveContentPath(sessionDir, cacheDir, filename string) string {
	if err := ValidateRelativePath(filename); err != nil {
		return ""
	}
	if cacheDir != "" {
		cachePath := filepath.Join(cacheDir, filename)
		if info, err := os.Stat(cachePath); err == nil && info.Size() > 0 {
			return cachePath
		}
	}
	inPlace := filepath.Join(sessionDir, filename)
	if info, err := os.Stat(inPlace); err == nil && info.Size() > 0 && !IsPointerFile(inPlace) {
		return inPlace
	}
	return ""
}

// NewFileRef creates a FileRef for an LFS-stored file from its content
// bytes. Computes the OID and stamps Storage=lfs explicitly so future
// readers don't need to fall back to the empty-means-lfs legacy rule.
func NewFileRef(content []byte) FileRef {
	return FileRef{
		Storage: StorageLFS,
		OID:     "sha256:" + ComputeOID(content),
		Size:    int64(len(content)),
	}
}

// NewGitFileRef creates a FileRef for a file committed directly to git
// (no LFS). Used for small artifacts like summary.json that are not worth
// indirecting through LFS. OID is intentionally empty.
func NewGitFileRef(size int64) FileRef {
	return FileRef{
		Storage: StorageGit,
		Size:    size,
	}
}

// UpdateMetaSummary reads meta.json from sessionPath, updates BOTH the
// Title and Summary fields with the given string, and re-writes
// atomically. The caller always passes an AI-generated title — both
// fields get set so meta.json stays consistent regardless of which
// consumer reads which field.
//
// # Why both fields
//
// meta.Title is the canonical short descriptor (5-10 word session name).
// meta.Summary historically held a short descriptive string too, before
// meta.Title existed. Some consumers (older ox versions, tools downstream)
// read meta.Summary for display; newer ones read meta.Title. Setting
// both closes the ox-g5zw distiller bug where meta.Title was left empty
// because this function only touched Summary despite its callers always
// passing a Title. Result: 91/155 sessions shipped with empty titles on
// the ox team's ledger before a mass backfill. Fixing at source ensures
// the bug can't recur on new sessions.
//
// If a separate short-summary string is ever needed alongside the title,
// add a distinct UpdateMetaSummaryOnly function; don't reintroduce the
// single-field ambiguity.
func UpdateMetaSummary(sessionPath, title string) error {
	// Runs the entire read-modify-write under MutateSessionMeta's flock
	// so a daemon finalize concurrently writing Files / Summary doesn't
	// clobber this Title write (and vice versa). Without this the
	// title-write path — which is hit on every session push — was the
	// single most frequent unlocked RMW on meta.json. See ox-e1ot.
	//
	// We also need the LFS-pointer side of WriteSessionMeta to fire so
	// content files get replaced with pointers post-write; do it
	// outside the lock since pointer writes don't race with the
	// manifest mutation.
	var pointerFiles map[string]FileRef
	if err := MutateSessionMeta(context.Background(), sessionPath, func(meta *SessionMeta) (*SessionMeta, error) {
		if meta == nil {
			return nil, fmt.Errorf("meta.json not found in %s: cannot update title", sessionPath)
		}
		meta.Title = title
		meta.Summary = title

		// If a non-empty title is being written, the session HAS a successful
		// summary now — stamp SummaryStatus=ok and clear any stale failure
		// signals from a previous failed attempt (ox-wstd: sticky tombstones).
		// We hard-code "ok" here rather than importing pkg/sessionsummary
		// because internal/lfs is below it in the dep graph; both sides agree
		// on the literal "ok".
		if title != "" {
			meta.SummaryStatus = "ok"
			meta.ValidationError = ""
		}
		// Capture the snapshot of Files we want pointer-replaced after
		// the lock releases. Copy the map so the post-lock work can't
		// see a concurrent mutation.
		if len(meta.Files) > 0 {
			pointerFiles = make(map[string]FileRef, len(meta.Files))
			for k, v := range meta.Files {
				pointerFiles[k] = v
			}
		}
		return meta, nil
	}); err != nil {
		return err
	}

	// Replace content files with LFS pointer files for GC protection.
	// Best-effort, matches WriteSessionMeta's prior behavior; pointer
	// write failures don't invalidate the meta.json update.
	// AssertUploaded: pointerFiles is a snapshot of the persisted meta manifest,
	// whose blobs were uploaded before this metadata mutation.
	if len(pointerFiles) > 0 {
		if _, err := WritePointerFiles(sessionPath, AssertUploadedManifest(pointerFiles)); err != nil {
			slog.Warn("LFS pointer file write failed", "error", err, "path", sessionPath)
		}
	}
	return nil
}

// BareOID returns the hex digest without the "sha256:" prefix.
func (f FileRef) BareOID() string {
	if len(f.OID) > 7 && f.OID[:7] == "sha256:" {
		return f.OID[7:]
	}
	return f.OID
}

// PreservedSessionID reads meta.json at sessionDir and returns the
// SessionID found there. It is the canonical way for any republish path
// (CLI session stop, daemon recovery, orphan retry) to look up a
// previously-stamped ID before building a fresh meta.
//
// Three return shapes:
//
//   - ("ses_...", nil): meta.json exists with a populated SessionID.
//     Caller MUST chain .SessionID(returned) onto its builder so the
//     republish does not rotate the ID.
//   - ("", nil): meta.json is genuinely absent (NotExist) OR exists but
//     has no SessionID (legacy pre-rollout file). Caller may mint fresh
//     via sessionid.GenerateSessionID() (already done by sessionMetaBase).
//   - ("", non-nil err): meta.json exists but cannot be read or parsed
//     (corrupted, IO failure, permission). Caller MUST treat this as
//     fatal and surface the error — silently minting a fresh SessionID
//     here would rotate an ID that may already be cached by the server
//     or by other coworkers, breaking dedup.
//
// The strict "non-NotExist error is fatal" rule exists because there is
// no safe heuristic for "meta.json exists but I couldn't read it" — we
// don't know whether it had a SessionID we'd overwrite. Refusing to
// proceed is the only conservative choice.
func PreservedSessionID(sessionDir string) (string, error) {
	id, _, err := PreservedSessionIDAndDraft(sessionDir)
	return id, err
}

// PreservedSessionIDAndDraft returns the ses_ id stamped in an existing
// meta.json plus whether that meta is a draft placeholder. Same three return
// shapes and the same strict "unreadable is fatal" rule as PreservedSessionID,
// which delegates here.
//
// Finalize paths need both facts from ONE read, and they need them BEFORE they
// touch the directory: superseding a draft deletes the very meta.json that
// carries the id. A draft is an extra durable carrier of the ses_ id (it
// survives .recording.json being cleared), so reading it in the wrong order
// would rotate an id already circulating in PR bodies and commit trailers.
func PreservedSessionIDAndDraft(sessionDir string) (string, bool, error) {
	existing, err := ReadSessionMeta(sessionDir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil // genuinely first publish — caller mints fresh
	}
	if err != nil {
		return "", false, fmt.Errorf("read existing meta.json (refusing to silently rotate SessionID): %w", err)
	}
	if existing == nil {
		return "", false, nil
	}
	return existing.SessionID, existing.IsDraft(), nil
}

// EffectiveSessionID returns the canonical "ses_"-prefixed identifier for
// this recording, regardless of whether the recording predates the
// SessionID field.
//
//   - If meta.SessionID is non-empty (post-rollout), it is returned verbatim.
//   - Otherwise the result is a deterministic ses_<UUIDv5> derived from
//     (RepoID, SessionName) using legacySessionNamespace.
//
// Deterministic: calling EffectiveSessionID twice on the same legacy
// session always returns the same value.
//
// # Why UUIDv5 over (RepoID, SessionName) and not OxSID
//
// OxSID is per-prime, not per-recording (cmd/ox/agent_prime.go:514;
// reused at 540, 746, 1614, 1630, 1650). Two recordings produced by the
// same prime share an OxSID and would collide. SessionName is the only
// per-recording entropy already present in meta.json; using it here also
// avoids LFS hydration of raw.jsonl on dehydrated clones.
//
// All call sites that need a stable per-recording handle MUST go through
// this helper. Reading m.SessionID directly returns "" for legacy
// recordings and silently breaks dedup/lookup.
func (m *SessionMeta) EffectiveSessionID() string {
	if m.SessionID != "" {
		return m.SessionID
	}
	name := m.RepoID + "/" + m.SessionName
	return "ses_" + uuid.NewSHA1(legacySessionNamespace, []byte(name)).String()
}

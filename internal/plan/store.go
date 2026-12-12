package plan

// Plan capture-to-ledger. Mirrors the session storage model (internal/session)
// but optimized for the plan artifact's read pattern: small canonical text
// (plan.md, annotations.json, meta.json) stays PLAIN git so a teammate's
// DEHYDRATED clone can list / read / search plans with zero LFS hydration.
// Only a heavy pre-rendered plan.html is size-gated into an LFS pointer
// (hydrate-on-demand), exactly how sessions keep summary.md plain but
// raw.jsonl in LFS.
//
// Layout: <ledger>/data/plans/YYYY-MM-DD-<2-4-word-slug>/
//
//	plan.md          # always plain git (Input.Raw)
//	annotations.json # always plain git (the Result — searchable badge data)
//	meta.json        # always plain git (topic, slug, authors, timestamps, …)
//	plan.html        # only if a render was passed in. Save writes it PLAIN;
//	                 # a large render is dehydrated to an LFS pointer by the CLI
//	                 # caller (PointerizeHTML) AFTER its blob is uploaded, never
//	                 # before — see the GH #810 note at the plan.html write below.
//
// CLI WRITES files into the ledger working tree (daemon-git split): we never
// commit inline and never discard uncommitted changes — same as session
// capture, which writes meta.json + content and lets a later push carry it.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/planid"
	"github.com/sageox/ox/internal/secretguard"
)

const (
	planMDFile      = "plan.md"
	annotationsFile = "annotations.json"
	planMetaFile    = "meta.json"
	planHTMLFile    = "plan.html"

	// htmlLFSThreshold is the size above which a passed-in plan.html is stored
	// as an LFS pointer rather than committed plain. 1MiB: a plan is a decision
	// record read far more often than it is written, and reading it should never
	// require network — so word-heavy and diagram-heavy HTML plans (up to 1MiB,
	// which covers essentially every authored plan including inline SVG/Mermaid
	// and modest base64 imagery) are kept plain so a dehydrated clone reads them
	// directly. Only genuinely large renders past 1MiB cross to LFS to keep the
	// git tree from bloating.
	htmlLFSThreshold = 1024 * 1024
)

// PlanStatus is the plan's own lifecycle, independent of the producing
// session. A plan is worth keeping even if never built — it is a decision
// record and prior-art seed — so status lets UI/search weight rather than
// discard. v1: a plain writable field; no CLI auto-detection of "implemented"
// (that correlation is inference and belongs in the cloud judge per ADR-021).
type PlanStatus string

const (
	PlanStatusDraft       PlanStatus = "draft"
	PlanStatusApproved    PlanStatus = "approved" // reviewer signed off via the review loop
	PlanStatusImplemented PlanStatus = "implemented"
	PlanStatusAbandoned   PlanStatus = "abandoned"
	PlanStatusSuperseded  PlanStatus = "superseded"
)

// Session-outcome values for Provenance.SessionOutcome. "" == unknown.
const (
	SessionOutcomeActive  = "active"
	SessionOutcomeStopped = "stopped"
	SessionOutcomeAborted = "aborted"
)

// Provenance ties a saved plan back to the session/agent/repo that produced
// it. It is DENORMALIZED on purpose: the join keys (SessionID/AgentID/RepoID)
// are the precise link, but a session can be aborted, never uploaded, or GC'd,
// so the snapshot fields (AgentType/Model/AuthorName) let a plan render fully
// without the session present. Duplication is the feature, not a smell.
type Provenance struct {
	// Join keys (may dangle if the session was aborted / never uploaded).
	// Both are set at save time when a recording is live:
	//   - SessionName is the recording's folder name, what `ox session view
	//     <name>` resolves.
	//   - SessionID (ses_<UUIDv7>) is minted when the recording starts. Session
	//     stop (ReconcileSessionOutcome) fills it for a recording an older ox
	//     started without one. Empty for plans saved outside a recording.
	SessionName string `json:"session_name,omitempty"`
	SessionID   string `json:"session_id,omitempty"` // ses_<UUIDv7>, minted at recording start
	AgentID     string `json:"agent_id,omitempty"`   // Ox#### stable agent instance
	RepoID      string `json:"repo_id,omitempty"`

	// Denormalized snapshot — renders without the session present.
	AgentType  string `json:"agent_type,omitempty"` // claude-code, codex, ...
	Model      string `json:"model,omitempty"`
	AuthorName string `json:"author_name,omitempty"` // privacy-safe display name at save time

	// SessionOutcome is RECONCILED SYSTEM STATE, not authored provenance:
	// "" (unknown) | "active" | "stopped" | "aborted". Written only by
	// session-stop / `ox doctor` through MutatePlanMeta, never by Save.
	SessionOutcome string `json:"session_outcome,omitempty"`
}

// CollabSignals are deterministic, locally-counted facts about the human↔agent
// collaboration that produced the plan — effort proxies, NOT a score. Scoring
// (a rigor judgment) is authored by the agent now / a cloud judge later, per
// ADR-021. Signal COUNTS (collisions/prior-art/expert-routes) deliberately
// live in annotations.json (Result.Signals), not here, to avoid duplication.
type CollabSignals struct {
	UserPrompts     int `json:"user_prompts"`     // distinct human turns before the plan
	AgentQuestions  int `json:"agent_questions"`  // AskUserQuestion / clarifying tool calls
	ToolCalls       int `json:"tool_calls"`       // exploration-depth proxy
	DurationSeconds int `json:"duration_seconds"` // first user prompt → plan finalized
}

// Meta is the git-tracked descriptor written as meta.json alongside a captured
// plan. It carries the searchable, hydration-free facts about the plan: who
// authored it, when, where it came from, which session/agent produced it, and
// how thoughtful the collaboration was.
type Meta struct {
	// SchemaVersion stamps the meta.json shape (set to SchemaVersion on write)
	// so a future reader can detect and migrate an older layout.
	SchemaVersion  string    `json:"schema_version,omitempty"`
	Topic          string    `json:"topic"`
	Slug           string    `json:"slug"`
	Authors        []string  `json:"authors,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	SourcePlanPath string    `json:"source_plan_path,omitempty"`

	// Kind names WHAT this artifact is. "plan" (the zero value) means the
	// pre-work document; the others are artifacts that arrive at different
	// moments in the same work and were, before this existed, simply never
	// saved. The guidance said "for a material PLAN, author a plan.html", so
	// an agent holding a finished device-capture review sheet classified it as
	// not-a-plan and left a 168 KB page in .context/ until a human asked for
	// it. Naming the kinds is what makes the guidance match what people build.
	Kind ArtifactKind `json:"kind,omitempty"`

	// Status is the plan's lifecycle. Missing == "draft" for legacy plans.
	Status PlanStatus `json:"status,omitempty"`
	// Primary records which stored artifact is the plan of record: "html"
	// (PrimaryHTML) when an authored HTML page is canonical — plan.md is then
	// DERIVED via ExtractMarkdown, regenerated on save, never hand-edited —
	// or "" when the markdown is primary (legacy + quick plans; plan.html is a
	// generated render). Render/review branch on this: an HTML-primary plan is
	// served as the authored page with ox chrome INJECTED (inject.go), never
	// re-rendered through the markdown template.
	Primary string `json:"primary,omitempty"`
	// Companions lists the basenames of rich HTML companion artifacts stored
	// under the plan dir's companions/ subdir (see companion.go). Rendered as
	// prominent links on the plan page and served by `ox plan review`.
	Companions []string `json:"companions,omitempty"`
	// Provenance links the plan to its producing session/agent/repo (forward).
	Provenance *Provenance `json:"provenance,omitempty"`
	// Collaboration holds the deterministic collaboration-effort counts.
	Collaboration *CollabSignals `json:"collaboration,omitempty"`

	// NewPlanID is the pln_ id Save gives a plan this save creates; Save mints
	// one when it is empty, and a revision keeps the plan's own id. Never
	// stored in meta.json: the id lives in events.jsonl. See SavedHTML.
	NewPlanID string `json:"-"`
}

// PlanInfo is the listing-level view of a captured plan, assembled from
// meta.json. Dir is the absolute path to the plan folder. Status is the plan's
// CURRENT lifecycle status (see CurrentStatus): the folded events.jsonl
// projection when the plan has recorded lifecycle events, else meta.json's
// Status for legacy plans saved before the event log existed.
type PlanInfo struct {
	// PlanID is the stable pln_ id from events.jsonl ("" for a legacy plan
	// saved before the event log) — the id in the plan's share link.
	PlanID    string
	Slug      string
	Topic     string
	Dir       string
	CreatedAt time.Time
	Authors   []string
	HasHTML   bool
	Status    PlanStatus
	Kind      ArtifactKind
}

// LoadMeta reads and parses a captured plan's meta.json from its plan directory
// (PlanInfo.Dir). Exported so the cmd layer can read provenance — e.g. the
// authoring agent id, to notify that coworker when review feedback arrives —
// without re-deriving the on-disk path. A missing/unreadable meta is an error.
func LoadMeta(planDir string) (Meta, error) {
	return readMeta(planDir)
}

// ArtifactKind names what a saved artifact IS. The storage, review loop and
// chrome are identical for every kind — they differ only in when they arrive
// and what a reader should expect, which is exactly the distinction the single
// noun "plan" was hiding.
type ArtifactKind string

const (
	// KindPlan is the default: a document written BEFORE the work.
	KindPlan ArtifactKind = "plan"
	// KindMockup is a visual proposal for a user-facing surface.
	KindMockup ArtifactKind = "mockup"
	// KindReview is a sheet built for a human to judge something — the
	// artifact whose whole purpose is the look, not the argument.
	KindReview ArtifactKind = "review"
	// KindEvidence records what was measured or observed, after the fact.
	KindEvidence ArtifactKind = "evidence"
)

// allKinds is the single list every `--kind` hint and ValidKind read, so a
// hint can never name a subset that makes a valid kind look unsupported.
var allKinds = []ArtifactKind{KindPlan, KindMockup, KindReview, KindEvidence}

// KindsHint is the `--kind` value spelling for CLI hints: "plan|mockup|...".
func KindsHint() string {
	names := make([]string, len(allKinds))
	for i, k := range allKinds {
		names[i] = string(k)
	}
	return strings.Join(names, "|")
}

// ValidKind reports whether k is a known artifact kind. Empty is valid and
// means KindPlan, so every plan saved before kinds existed keeps working.
func ValidKind(k string) bool {
	norm := ArtifactKind(strings.ToLower(strings.TrimSpace(k)))
	return norm == "" || slices.Contains(allKinds, norm)
}

// KindOrDefault normalizes a kind, mapping empty to KindPlan.
func KindOrDefault(k ArtifactKind) ArtifactKind {
	if strings.TrimSpace(string(k)) == "" {
		return KindPlan
	}
	return ArtifactKind(strings.ToLower(strings.TrimSpace(string(k))))
}

// AllKinds lists the kinds for help text and validation messages.
func AllKinds() []string {
	return []string{string(KindPlan), string(KindMockup), string(KindReview), string(KindEvidence)}
}

// priorSaveOfSource finds a live plan already saved from the same source file,
// so a re-save revises it instead of forking a new one. Superseded, abandoned
// and realized plans are skipped — those lifecycle states are deliberate and a
// later save must not silently reopen them. Fail-open: any read error yields
// "no prior", which restores the derive-from-topic behavior.
func priorSaveOfSource(ledger, sourcePath string) (string, Meta, bool) {
	if strings.TrimSpace(sourcePath) == "" {
		return "", Meta{}, false
	}
	plansDir := paths.LedgerPlansDir(ledger)
	if plansDir == "" {
		return "", Meta{}, false
	}
	entries, err := os.ReadDir(plansDir)
	if err != nil {
		return "", Meta{}, false
	}
	var best Meta
	var bestDir string
	var found bool
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(plansDir, e.Name())
		m, err := readMeta(dir)
		if err != nil || m.SourcePlanPath != sourcePath {
			continue
		}
		// the folded status, as every closed-plan check here: meta.json's
		// snapshot can lag the event log after two clones race
		if isClosedStatus(CurrentStatus(dir)) {
			continue
		}
		// Most recent wins when a source path has been saved more than once.
		if !found || m.CreatedAt.After(best.CreatedAt) {
			best, bestDir, found = m, dir, true
		}
	}
	return bestDir, best, found
}

// Save writes a captured plan into the ledger under data/plans/<dated-slug>/.
// It redacts plan text and topic before writing plan.md (from in.Raw),
// annotations.json (res), and meta.json as plain git-tracked text. Unsafe
// companion content refuses the save. plan.html is written ONLY when html != nil,
// and always as PLAIN bytes — dehydration of a large render to an LFS pointer is the CLI
// caller's job (PointerizeHTML), post-upload. Save never renders HTML, never
// uploads, and never commits — it only materializes files in the working tree.
// Returns the absolute plan directory.
//
// Save also appends one lifecycle event to the plan's events.jsonl (see
// events.go) — additive, dual-write alongside meta.json: meta.json remains the
// canonical snapshot read, events.jsonl is the append-only history a reader
// folds to reconstruct it. The append is best-effort and never fails Save; the
// stored plan.html's <head> is stamped with the resulting pln_ id (see
// html_meta.go).
//
// gitRoot is the producing project's git root; the ledger path is resolved
// from it via ProjectContext. Returns an error if no ledger is configured
// (the caller decides whether that is fatal — the porcelain path treats it as
// "nothing to save").
//
// The returned EventKind is the kind Save actually appended — EventCreated on a
// plan's first save, EventRevised on every later one. It is returned rather
// than left for the caller to re-derive because re-reading events.jsonl to
// learn what we just wrote is not equivalent: the append is best-effort, so on
// failure the log's last entry is a STALE event (possibly an `approved` from a
// lifecycle verb, a kind a save never produces), and the read happens after
// this function's flock is released, so a concurrent AppendPlanEvent can land
// in between. Both make the caller report a kind that disagrees with this save.
// On an append failure the returned kind is still the kind this save decided —
// callers reporting it to a server are describing the save, not the file.
func Save(gitRoot string, in Input, res Result, html []byte, meta Meta) (string, EventKind, error) {
	ledger := ledgerPathFor(gitRoot)
	if ledger == "" {
		return "", "", fmt.Errorf("no ledger configured for %q: cannot save plan", gitRoot)
	}

	// All capture and explicit-save paths meet here. Redact before deriving a
	// slug or writing anything; the topic is also copied into metadata/events.
	in.Raw, _ = secretguard.RedactText(in.Raw)
	meta.Topic, _ = secretguard.RedactText(meta.Topic)
	// Stamp the current schema version onto both long-lived artifacts so a
	// future reader can detect and migrate an older on-disk layout.
	meta.Kind = KindOrDefault(meta.Kind)
	meta.SchemaVersion = SchemaVersion
	res.SchemaVersion = SchemaVersion
	res.VizHints = withoutVizParams(res.VizHints)
	annotations, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return "", "", fmt.Errorf("marshal annotations: %w", err)
	}
	metadata, err := json.Marshal(meta)
	if err != nil {
		return "", "", fmt.Errorf("marshal plan metadata: %w", err)
	}
	// Independently authored/derived companions may still contain the original
	// secret. Refuse rather than persist a second copy or rewrite structured data.
	for _, artifact := range []struct {
		name string
		data []byte
	}{
		{planMDFile, []byte(in.Raw)},
		{annotationsFile, annotations},
		{planMetaFile, metadata},
		{planHTMLFile, html},
	} {
		if err := secretguard.ValidateContent(artifact.name, artifact.data); err != nil {
			return "", "", fmt.Errorf("plan save: %s refused: %w", artifact.name, err)
		}
	}

	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = time.Now().UTC()
	}
	dir, resolved, err := resolveSaveDir(ledger, meta)
	if err != nil {
		return "", "", err
	}
	meta = resolved

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", fmt.Errorf("create plan dir=%s: %w", dir, err)
	}

	// Event-log foundation: serialize the whole id-resolve -> write-artifacts
	// -> append-event sequence under ONE flock on events.jsonl — the same
	// lock key AppendEvent itself uses, so a concurrent Save (or a concurrent
	// AppendPlanEvent call, e.g. `ox plan approve` racing this save) on the
	// same plan dir can never mint conflicting pln_ ids or interleave with
	// this critical section. LoadEvents and appendEventLocked are lock-free
	// by contract (see events.go) — calling the exported, self-locking
	// AppendEvent from inside this closure would self-deadlock on the same
	// path, since fileutil.WithFileLock is not reentrant.
	eventsPath := filepath.Join(dir, eventsFile)
	var planID string
	// savedKind is the kind this save decided, captured inside the lock and
	// returned to the caller — never re-derived from the file afterwards.
	savedKind := EventRevised
	lockErr := fileutil.WithFileLock(context.Background(), eventsPath, func() error {
		// resolve this plan's stable pln_ id — minted on the first save of
		// this directory, reused on every later save — and whether this is
		// that first save. Resolved now, before plan.html is written below,
		// so the id can be stamped into its <head> in the same write.
		// Best-effort: a corrupt events.jsonl must never block the rest of
		// Save — a read failure here is logged and treated as "no prior
		// events" (a fresh id is minted) rather than aborting.
		existingEvents, evErr := LoadEvents(dir)
		if evErr != nil {
			slog.Warn("plan save: load existing events failed, minting a fresh id", "error", evErr, "dir", dir)
			existingEvents = nil
		}
		firstSave := len(existingEvents) == 0
		planID = cmp.Or(meta.NewPlanID, planid.GeneratePlanID())
		if !firstSave {
			planID = existingEvents[0].PlanID
		}

		// plan.md — plain git, diffable, hydrated-by-default.
		if err := os.WriteFile(filepath.Join(dir, planMDFile), []byte(in.Raw), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", planMDFile, err)
		}

		// annotations.json — the searchable badge data (Result).
		if err := os.WriteFile(filepath.Join(dir, annotationsFile), annotations, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", annotationsFile, err)
		}

		// meta.json — plain git descriptor, written under its own flock (a
		// different lock key than events.jsonl, so no deadlock with the lock
		// this closure already holds) with a READ-MERGE so a re-save never
		// resets lifecycle. Re-running `ox plan` on the same dated-slug dir
		// (e.g. the hook draft, then the skill's full save) must preserve a
		// manually-set Status, the system-reconciled SessionOutcome, and the
		// original CreatedAt, while refreshing the rest. Routing through
		// MutatePlanMeta also serializes against a concurrent session-stop/
		// doctor outcome write to the same file.
		var status PlanStatus // meta.json's, after this save
		if err := MutatePlanMeta(context.Background(), dir, func(existing *Meta) (*Meta, error) {
			merged := meta
			// a copy: the event this save appends is stamped from the
			// caller's provenance, which the merge below must not rewrite
			if meta.Provenance != nil {
				prov := *meta.Provenance
				merged.Provenance = &prov
			}
			if existing != nil {
				if existing.Status != "" {
					merged.Status = existing.Status
				}
				if !existing.CreatedAt.IsZero() {
					merged.CreatedAt = existing.CreatedAt
				}
				// Companions are recorded by the render path after Save (see
				// RecordCompanions); a re-save that doesn't carry them must not
				// wipe the already-bundled list.
				if len(merged.Companions) == 0 {
					merged.Companions = existing.Companions
				}
				// Primary sticks: a later markdown-shaped re-save (the hook
				// draft, a lifecycle write) must not demote an HTML-primary
				// plan back to markdown-primary.
				if merged.Primary == "" {
					merged.Primary = existing.Primary
				}
				// A re-save keeps the SessionID and SessionOutcome already
				// recorded, so it cannot reset a stopped outcome to active or
				// replace the producing session's id with its own; the other
				// (snapshot) provenance fields take the caller's values.
				if existing.Provenance != nil {
					if existing.Provenance.SessionID != "" || existing.Provenance.SessionOutcome != "" {
						if merged.Provenance == nil {
							merged.Provenance = &Provenance{}
						}
						if existing.Provenance.SessionID != "" {
							merged.Provenance.SessionID = existing.Provenance.SessionID
						}
						if existing.Provenance.SessionOutcome != "" {
							merged.Provenance.SessionOutcome = existing.Provenance.SessionOutcome
						}
					}
				}
			}
			if merged.Status == "" {
				merged.Status = PlanStatusDraft
			}
			status = merged.Status
			merged.SchemaVersion = SchemaVersion
			return &merged, nil
		}); err != nil {
			return fmt.Errorf("write %s: %w", planMetaFile, err)
		}

		// plan.html — only when a render was already produced. ALWAYS written
		// plain here. Save is the no-network storage layer: it can hash content
		// but cannot upload it, and a pointer whose blob was never uploaded is
		// exactly GH #810 — the render is lost AND the poisoned pointer makes the
		// remote reject every future push, wedging the whole team's ledger.
		// Dehydration of a large render to an LFS pointer happens in the CLI
		// caller (savePlanArtifacts → UploadHTML, then PointerizeHTML) AFTER a
		// confirmed upload, and only overwrites this plain file once the blob is
		// provably in the store.
		// If that step is skipped or the store is unreachable, the plan stays
		// plain: larger in git, but retrievable and pushable — never lost, never
		// poisoned. That is the structural property the size-gate-here design
		// lacked.
		if html != nil {
			// Stamp the plan's self-identifying meta tags (see html_meta.go) so the
			// stored copy carries them regardless of later dehydration.
			html = StampHTMLMeta(html, planID, meta.Slug, meta.Topic)
			htmlPath := filepath.Join(dir, planHTMLFile)
			if err := os.WriteFile(htmlPath, html, 0o644); err != nil {
				return fmt.Errorf("write %s: %w", planHTMLFile, err)
			}

			// The plan's content just changed on disk — re-anchor any open review
			// feedback whose element moved or was reworded (review feedback is
			// sacred: an update must never silently orphan a human's marks).
			// Fail-soft: remap trouble never blocks the plan write itself.
			if entries, rerr := RemapFeedback(dir, html, time.Now()); rerr != nil {
				slog.Warn("plan save: feedback remap failed", "error", rerr, "dir", dir)
			} else if len(entries) > 0 {
				slog.Info("plan save: re-anchored review feedback", "count", len(entries), "dir", dir)
			}
		}

		// append the lifecycle event now that every other artifact above has
		// been written successfully. Best-effort — mirrors the feedback-remap
		// handling just above: an append failure must never discard the
		// meta.json/plan.md/plan.html write that already succeeded. Provenance
		// fields come straight off meta.Provenance — the caller's resolved
		// resolvePlanProvenance() result for THIS call, never re-derived a
		// different way. Deliberately the caller's value, not the merged one
		// meta.json may end up with above (which can preserve an earlier session's
		// SessionID/SessionOutcome on a re-save): each event records the specific
		// session that performed that save, and Fold aggregates across all of them
		// — see events.go's multi-session model. Topic IS carried here (denormalized
		// from meta.Topic, the same value just written to meta.json above):
		// plan.html's <head> (sageox:plan-title, see html_meta.go) remains the
		// source of truth for a STANDALONE copy of the render — a page downloaded,
		// emailed, or pasted into a chat thread with no ledger context at hand — but
		// a reader with only events.jsonl (the cloud fold, `ox plan status`) needs a
		// title without fetching/parsing the render. This mirrors the AgentType/
		// Model/AuthorName snapshot fields on Provenance above: duplication is the
		// feature, not a smell.
		ev := Event{PlanID: planID, Kind: EventRevised, Topic: meta.Topic}
		if firstSave {
			ev.Kind = EventCreated
			// draft, or the status a legacy plan's meta.json held before it
			// had events: from now on the status is folded from them
			ev.Status = status
		}
		savedKind = ev.Kind
		if meta.Provenance != nil {
			ev.SessionID = meta.Provenance.SessionID
			ev.SessionName = meta.Provenance.SessionName
			ev.AgentID = meta.Provenance.AgentID
			ev.AgentEnv = meta.Provenance.AgentType
			ev.Model = meta.Provenance.Model
			ev.Author = meta.Provenance.AuthorName
		}
		if aerr := appendEventLocked(eventsPath, ev); aerr != nil {
			slog.Warn("plan save: event append failed", "error", aerr, "dir", dir, "kind", ev.Kind)
		}
		return nil
	})
	if lockErr != nil {
		return "", "", lockErr
	}

	return dir, savedKind, nil
}

// AmbiguousSlugError reports that a slug names more than one saved plan
// directory. Picking one silently is how a revision lands on the wrong plan (or
// a lifecycle verb approves the wrong one), so every slug lookup refuses and
// lists the candidates; the full dated directory name is always unambiguous.
type AmbiguousSlugError struct {
	Slug       string
	Candidates []string // directory base names, sorted
}

func (e *AmbiguousSlugError) Error() string {
	return fmt.Sprintf("plan slug %q is ambiguous: it matches %d saved plans (%s); pass the full directory name instead",
		e.Slug, len(e.Candidates), strings.Join(e.Candidates, ", "))
}

// ResolveSaveDir reports the directory Save would write meta into, without
// writing anything. The CLI calls it before Save to learn whether this save
// REVISES an existing plan dir, so it can make the prior revision durable in
// ledger history first. It shares resolveSaveDir with Save, so the answer
// cannot drift from where Save actually writes.
func ResolveSaveDir(gitRoot string, meta Meta) (string, error) {
	ledger := ledgerPathFor(gitRoot)
	if ledger == "" {
		return "", fmt.Errorf("no ledger configured for %q: cannot save plan", gitRoot)
	}
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = time.Now().UTC()
	}
	dir, _, err := resolveSaveDir(ledger, meta)
	return dir, err
}

// SavedHTML returns the plan.html Save writes for html when it saves meta:
// html stamped with the id, slug and title of the plan meta resolves to. For a
// plan the save would create, it mints meta.NewPlanID when that is empty and
// returns meta carrying it, so Save stamps the same id. The CLI uploads this
// page before it takes the Ledger's repo lock. A save of the same plan that
// lands in between can change what Save writes, so a caller compares the
// written bytes before relying on them.
func SavedHTML(gitRoot string, meta Meta, html []byte) ([]byte, Meta, error) {
	ledger := ledgerPathFor(gitRoot)
	if ledger == "" {
		return nil, meta, fmt.Errorf("no ledger configured for %q: cannot save plan", gitRoot)
	}
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = time.Now().UTC()
	}
	dir, resolved, err := resolveSaveDir(ledger, meta)
	if err != nil {
		return nil, meta, err
	}
	// the id rule Save applies: the plan's own once it has events (an
	// unreadable log counts as none), else the new id
	id := meta.NewPlanID
	if events, err := LoadEvents(dir); err == nil && len(events) > 0 {
		id = events[0].PlanID
	} else if id == "" {
		id = planid.GeneratePlanID()
		meta.NewPlanID = id
	}
	return StampHTMLMeta(html, id, resolved.Slug, resolved.Topic), meta, nil
}

// resolveSaveDir decides which plan directory a save lands in and returns meta
// with Slug/CreatedAt settled to match it.
//
// Three cases, in precedence order:
//   - EXPLICIT slug (--slug, or <meta name="ox-plan-slug">) naming one live
//     saved plan: this save is a new REVISION of that plan — same dir, same
//     pln_ id, a `revised` event appended. Before this, the dir name was
//     re-dated to today, so re-saving an authored page on a later day forked
//     a second plan with a second id and split its review history.
//   - EXPLICIT slug naming several live plans: refuse with AmbiguousSlugError.
//     Guessing would write one plan's page into another plan's history.
//   - DERIVED slug: re-saving the SAME source file revises the SAME plan (see
//     priorSaveOfSource); otherwise Slugify(topic) under today's date.
//
// Superseded, abandoned and realized plans never match: those lifecycle states
// are deliberate and a later save must not silently reopen them.
//
// Revising in place never destroys the prior version: the ledger is git, and
// the CLI commits any not-yet-committed prior revision before Save overwrites
// it — or refuses the save when it cannot (see savePlanArtifacts).
func resolveSaveDir(ledger string, meta Meta) (string, Meta, error) {
	// Directory previews and pre-upload HTML stamping must agree with Save's
	// redacted topic, including when a credential appeared in the plan title.
	meta.Topic, _ = secretguard.RedactText(meta.Topic)
	plansDir := paths.LedgerPlansDir(ledger)
	if meta.Slug != "" {
		// The full dated directory name is the one spelling an AmbiguousSlugError
		// tells the author to pass, so it must resolve to exactly that plan.
		// Checked before slug matching: a directory name is unique, a slug is not.
		if dir, prior, found, err := liveDirNamed(plansDir, meta.Slug); err != nil {
			return "", meta, err
		} else if found {
			meta.Slug = prior.Slug
			meta.CreatedAt = prior.CreatedAt
			return dir, meta, nil
		}
		matches := livePlanDirsForSlug(plansDir, meta.Slug)
		switch len(matches) {
		case 0:
			// first save under this slug: fall through to a fresh dated dir.
		case 1:
			if prior, err := readMeta(matches[0]); err == nil && !prior.CreatedAt.IsZero() {
				meta.CreatedAt = prior.CreatedAt
			}
			return matches[0], meta, nil
		default:
			names := make([]string, 0, len(matches))
			for _, m := range matches {
				names = append(names, filepath.Base(m))
			}
			sort.Strings(names)
			return "", meta, &AmbiguousSlugError{Slug: meta.Slug, Candidates: names}
		}
	} else {
		// Re-saving the SAME source file revises the SAME plan.
		//
		// Without this, the slug is derived from the topic, so editing a page's
		// title or H1 between saves silently mints a SECOND plan from one
		// source file — observed in the field as two entries five minutes
		// apart with identical source_plan_path and session, which the human
		// then had to reconcile with `ox plan supersede` by hand.
		if priorDir, prior, ok := priorSaveOfSource(ledger, meta.SourcePlanPath); ok {
			meta.Slug = prior.Slug
			meta.CreatedAt = prior.CreatedAt
			// The prior's ACTUAL dir, not one recomputed from slug+date: a
			// plan allocated a -N suffix (below) would otherwise recompute to
			// the closed plan it stepped around.
			return priorDir, meta, nil
		}
		meta.Slug = Slugify(meta.Topic)
	}
	return freshPlanDir(plansDir, meta.CreatedAt.UTC().Format("2006-01-02")+"-", meta.Slug), meta, nil
}

// withoutVizParams drops each hint's Param before annotations.json is written.
// Param is the catalog pattern's static JSON skeleton, recomputed by every
// `ox plan enrich`, so persisting it adds nothing. Persisting it also broke
// saves: the waterfall skeleton's phases[].key reads to the secret guard as a
// credential field, refusing every plan with a section that names a timeline.
func withoutVizParams(hints []VizHint) []VizHint {
	if len(hints) == 0 {
		return hints
	}
	out := make([]VizHint, len(hints))
	for i, h := range hints {
		h.Param = ""
		out[i] = h
	}
	return out
}

// freshPlanDir returns <datePrefix><slug>, or the first free -2, -3, ...
// variant when that dir already holds a CLOSED plan (superseded, abandoned,
// realized). Writing into it would overwrite the closed plan's page, reuse its
// pln_ id, and log this save as its revision — reopening a plan the team
// deliberately closed. A LIVE dir at that name is returned as-is: that is the
// derived-slug same-day re-save, which revises in place by design. meta.Slug
// keeps the unsuffixed slug so later saves and lookups still find the plan by
// the slug its author used.
func freshPlanDir(plansDir, datePrefix, slug string) string {
	base := filepath.Join(plansDir, datePrefix+slug)
	candidate := base
	for n := 2; ; n++ {
		if _, err := os.Stat(filepath.Join(candidate, planMetaFile)); err != nil {
			return candidate // no saved plan here (a meta-less dir is not a plan)
		}
		if !isClosedStatus(CurrentStatus(candidate)) {
			return candidate
		}
		candidate = fmt.Sprintf("%s-%d", base, n)
	}
}

// isClosedStatus reports whether a plan's lifecycle is deliberately over, so
// saves never reopen it and slug lookups prefer a live sibling.
func isClosedStatus(s PlanStatus) bool {
	switch s {
	case PlanStatusSuperseded, PlanStatusAbandoned, PlanStatusRealized:
		return true
	}
	return false
}

// liveDirNamed resolves name as the exact directory name of a saved plan that is
// still open to revision. found=false means no directory carries that name, so
// the caller treats name as an ordinary slug. A directory that exists but is
// closed (superseded, abandoned, realized) is an error: falling through would
// mint a new plan whose slug begins with the closed plan's date.
func liveDirNamed(plansDir, name string) (dir string, prior Meta, found bool, err error) {
	if plansDir == "" || name == "" || name != filepath.Base(name) || name == "." || name == ".." {
		return "", Meta{}, false, nil
	}
	candidate := filepath.Join(plansDir, name)
	m, merr := readMeta(candidate)
	if merr != nil {
		if errors.Is(merr, fs.ErrNotExist) {
			return "", Meta{}, false, nil // not a saved plan directory
		}
		// a named plan whose meta.json cannot be read or parsed is not "no match":
		// falling through would mint a dated duplicate of a plan we failed to open
		return "", Meta{}, false, fmt.Errorf("plan directory %q has an unreadable meta.json: %w", name, merr)
	}
	if isClosedStatus(CurrentStatus(candidate)) {
		return "", Meta{}, false, fmt.Errorf("plan directory %q is %s, not open to revision; save under a new --slug", name, CurrentStatus(candidate))
	}
	return candidate, m, true, nil
}

// livePlanDirsForSlug lists every saved plan dir named by slug (meta.json slug
// or the dir's trailing slug segment) whose current status is still open to
// revision. Fail-open: an unreadable plans dir yields no matches, which makes
// the save a first save under a fresh dated dir — never an overwrite.
func livePlanDirsForSlug(plansDir, slug string) []string {
	if plansDir == "" {
		return nil
	}
	entries, err := os.ReadDir(plansDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(plansDir, e.Name())
		m, merr := readMeta(dir)
		if merr != nil {
			continue // a dir without meta.json is not a saved plan
		}
		if m.Slug != slug && slugFromDirName(e.Name()) != slug {
			continue
		}
		if isClosedStatus(CurrentStatus(dir)) {
			continue
		}
		out = append(out, dir)
	}
	return out
}

// List enumerates captured plans under <ledger>/data/plans/, parsing each
// meta.json. Fail-open: an unconfigured or missing ledger yields an empty
// slice (not an error), matching the detectors' fail-open contract. Results
// are sorted newest-first by CreatedAt.
func List(gitRoot string) ([]PlanInfo, error) {
	ledger := ledgerPathFor(gitRoot)
	plansDir := paths.LedgerPlansDir(ledger)
	if plansDir == "" {
		return nil, nil
	}

	entries, err := os.ReadDir(plansDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read plans dir=%s: %w", plansDir, err)
	}

	var infos []PlanInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(plansDir, entry.Name())
		meta, err := readMeta(dir)
		if err != nil {
			continue // skip malformed/partial plan dirs (fail-open)
		}
		infos = append(infos, planInfoFrom(dir, entry.Name(), meta))
	}

	sort.Slice(infos, func(i, j int) bool {
		return infos[i].CreatedAt.After(infos[j].CreatedAt)
	})
	return infos, nil
}

// Load reads a captured plan by slug. The slug matches either the meta.json
// slug or the directory's trailing slug segment (the YYYY-MM-DD- prefix is
// optional in the lookup). Returns the raw plan markdown, the stored Result,
// and the listing info.
func Load(gitRoot, slug string) (string, Result, PlanInfo, error) {
	var res Result
	ledger := ledgerPathFor(gitRoot)
	plansDir := paths.LedgerPlansDir(ledger)
	if plansDir == "" {
		return "", res, PlanInfo{}, errkind.Errorf(errkind.NotInitialized, "no ledger configured for %q", gitRoot)
	}

	dir, name, err := resolvePlanDir(plansDir, slug)
	if err != nil {
		return "", res, PlanInfo{}, err
	}

	meta, err := readMeta(dir)
	if err != nil {
		return "", res, PlanInfo{}, fmt.Errorf("read plan meta for %q: %w", slug, err)
	}

	mdBytes, err := os.ReadFile(filepath.Join(dir, planMDFile))
	if err != nil {
		return "", res, PlanInfo{}, fmt.Errorf("read %s for %q: %w", planMDFile, slug, err)
	}

	// annotations.json is the canonical Result; a missing/partial file is
	// non-fatal — the markdown is the primary artifact.
	if annBytes, readErr := os.ReadFile(filepath.Join(dir, annotationsFile)); readErr == nil {
		_ = json.Unmarshal(annBytes, &res)
	}

	return string(mdBytes), res, planInfoFrom(dir, name, meta), nil
}

// PlanHTMLPath returns the absolute path to a captured plan's plan.html, the
// referenced FileRef when it is an LFS pointer, and whether the file exists.
// The view path uses this to decide between opening a plain HTML file and
// hydrating a pointer first.
func PlanHTMLPath(dir string) (path string, ref lfs.FileRef, isPointer, exists bool) {
	path = filepath.Join(dir, planHTMLFile)
	if _, err := os.Stat(path); err != nil {
		return path, lfs.FileRef{}, false, false
	}
	if lfs.IsPointerFile(path) {
		if r, err := lfs.ReadPointerFile(path); err == nil {
			return path, r, true, true
		}
		return path, lfs.FileRef{}, true, true
	}
	return path, lfs.FileRef{}, false, true
}

// MutatePlanMeta runs an exclusive read-modify-write under an advisory flock on
// a plan's meta.json — the direct mirror of lfs.MutateSessionMeta. Every write
// to meta.json AFTER the initial Save (status changes, session-outcome
// reconciliation) MUST go through this so a re-save and a concurrent
// session-stop/doctor write serialize at the filesystem level instead of
// clobbering each other.
//
// The mutator receives the on-disk Meta (nil if the file is missing) and
// returns the Meta to write, or nil to leave the file untouched (an "only if
// exists" guard). Returning an error aborts the write.
func MutatePlanMeta(ctx context.Context, planDir string, mutate func(*Meta) (*Meta, error)) error {
	metaPath := filepath.Join(planDir, planMetaFile)
	return fileutil.WithFileLock(ctx, metaPath, func() error {
		var arg *Meta
		if data, err := os.ReadFile(metaPath); err == nil {
			var m Meta
			if jerr := json.Unmarshal(data, &m); jerr != nil {
				return fmt.Errorf("parse plan meta=%s: %w", planDir, jerr)
			}
			arg = &m
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("read plan meta=%s: %w", planDir, err)
		}

		out, mErr := mutate(arg)
		if mErr != nil {
			return mErr
		}
		if out == nil {
			return nil // mutator chose not to write
		}

		data, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal plan meta: %w", err)
		}
		return fileutil.AtomicWriteBytes(metaPath, data, 0o644)
	})
}

// SetSessionOutcome reconciles the producing session's lifecycle onto the plan
// (by slug) under the meta flock — written only by session-stop / `ox doctor`,
// never by Save. Use the SessionOutcome* constants. No-op if no meta.json.
func SetSessionOutcome(gitRoot, slug, outcome string) error {
	dir, err := resolvePlanDirForSlug(gitRoot, slug)
	if err != nil {
		return err
	}
	return MutatePlanMeta(context.Background(), dir, func(m *Meta) (*Meta, error) {
		if m == nil {
			return nil, nil
		}
		if m.Provenance == nil {
			m.Provenance = &Provenance{}
		}
		m.Provenance.SessionOutcome = outcome
		return m, nil
	})
}

// ReconcileSessionOutcome records the producing session's id and final outcome
// in a plan's meta.json (by slug) at session-stop. sessionID is the session's
// ses_<UUIDv7> (skipped when ""); outcome is a SessionOutcome* constant.
// Single flocked write so it can't race a re-save.
func ReconcileSessionOutcome(gitRoot, slug, sessionID, outcome string) error {
	dir, err := resolvePlanDirForSlug(gitRoot, slug)
	if err != nil {
		return err
	}
	return MutatePlanMeta(context.Background(), dir, func(m *Meta) (*Meta, error) {
		if m == nil {
			return nil, nil
		}
		if m.Provenance == nil {
			m.Provenance = &Provenance{}
		}
		if sessionID != "" {
			m.Provenance.SessionID = sessionID
		}
		m.Provenance.SessionOutcome = outcome
		return m, nil
	})
}

// ReadPlanMeta returns the stored Meta for a saved plan (by slug), including
// provenance, collaboration signals, and status. Used by the view path to
// surface the link without re-deriving it.
func ReadPlanMeta(gitRoot, slug string) (Meta, error) {
	dir, err := resolvePlanDirForSlug(gitRoot, slug)
	if err != nil {
		return Meta{}, err
	}
	return readMeta(dir)
}

// CurrentStatus returns a plan directory's current lifecycle status: the
// folded events.jsonl projection (events.jsonl is the source of truth a
// reader replays — see events.go) when the plan has recorded lifecycle
// events, else meta.json's Status field for legacy plans saved before the
// event log existed. Additive read-path convenience over AppendPlanEvent's
// existing dual-write precedence — callers (list/view) get one call instead
// of duplicating the fold-or-fallback decision. "" when neither source is
// available (e.g. an unreadable plan dir), matching how an unset meta.Status
// has always been treated by callers.
func CurrentStatus(dir string) PlanStatus {
	if events, err := LoadEvents(dir); err == nil && len(events) > 0 {
		return Fold(events).Status
	}
	meta, err := readMeta(dir)
	if err != nil {
		return ""
	}
	return meta.Status
}

// resolvePlanDirForSlug resolves a slug to its plan directory under the ledger.
func resolvePlanDirForSlug(gitRoot, slug string) (string, error) {
	plansDir := paths.LedgerPlansDir(ledgerPathFor(gitRoot))
	if plansDir == "" {
		return "", fmt.Errorf("no ledger configured for %q", gitRoot)
	}
	dir, _, err := resolvePlanDir(plansDir, slug)
	return dir, err
}

// --- helpers ---

// slugWordRe splits on any run of non-alphanumeric characters.
var slugWordRe = regexp.MustCompile(`[^a-z0-9]+`)

// slugWordCap bounds how many words Slugify keeps. 6, not 4 (ox-1tjj.8): a
// 4-word cap collided distinct plans onto the same generic slug often enough
// to be a real problem (two plans both starting "Add support for the..."),
// and — separately — a cap landing exactly on a stopword read as a
// truncation bug ("...update-the"), not a title. 6 gives enough words to stay
// distinctive without producing an unwieldy directory name.
const slugWordCap = 6

// slugStopWords are common English function words trimmed from the END of a
// derived slug only — never from the interior (see Slugify's doc comment). A
// trailing article/preposition ("...update-the") reads as a cut-off
// mid-sentence, not a title; the same word in the middle of a slug still
// carries grammatical information a reader would otherwise have to infer, so
// stripping it there would cost more readability than the terseness is worth.
var slugStopWords = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "to": true,
	"and": true, "for": true, "in": true, "on": true, "with": true,
}

// PlanTopic returns the topic a plan is saved under: an explicit --topic wins,
// otherwise the document's title. Shared with the CLI's planTopic so the slug
// the enricher self-excludes on (priorart.go) cannot drift from the slug the
// save path writes to the ledger — which is the whole point of it being one
// function, so it MUST stay a thin wrapper over the save path's derivation.
//
// It delegates to Title rather than re-deriving: Title prefers the document's
// H1 and only then falls back to the first H2. Walking Sections for the first
// heading directly is the ox-1tjj.8 bug — Parse splits on "## " only, so an H1
// lives in the Heading=="" preamble section and is invisible to that walk,
// which saved "# Real Title" + "## 1. Context" under "1. Context".
func PlanTopic(in Input) string {
	if t := strings.TrimSpace(in.Topic); t != "" {
		return t
	}
	return Title(in)
}

// Slugify derives a kebab-case slug from a topic/title. Lowercases, strips
// punctuation, keeps the first slugWordCap meaningful words, then trims any
// trailing stopword(s) — interior stopwords are left alone. An empty,
// punctuation-only, or all-stopword input yields "untitled-plan" so a
// directory name is always well-formed.
func Slugify(topic string) string {
	words := slugWordRe.Split(strings.ToLower(strings.TrimSpace(topic)), -1)

	var kept []string
	for _, w := range words {
		if w == "" {
			continue
		}
		kept = append(kept, w)
		if len(kept) == slugWordCap {
			break
		}
	}

	for len(kept) > 0 && slugStopWords[kept[len(kept)-1]] {
		kept = kept[:len(kept)-1]
	}

	if len(kept) == 0 {
		return "untitled-plan"
	}
	return strings.Join(kept, "-")
}

// ledgerResolver maps a producing-repo git root to its ledger checkout root.
// It is a package var so tests can point Save/List/Load at a temp ledger
// without standing up a full ProjectContext. Production code uses the default
// (canonical ProjectContext) resolver.
var ledgerResolver = defaultLedgerResolver

// defaultLedgerResolver resolves the ledger checkout root for the producing
// repo via the canonical ProjectContext helper. Returns "" when uninitialized
// so callers can fail-open. Unlike collision.go's resolveLedgerPath, this does
// NOT require the directory to already exist — Save must be able to create the
// plans dir on first capture.
func defaultLedgerResolver(gitRoot string) string {
	if gitRoot == "" {
		return ""
	}
	ctx, err := config.LoadProjectContext(gitRoot)
	if err != nil || ctx == nil {
		return ""
	}
	return ctx.DefaultLedgerPath()
}

func ledgerPathFor(gitRoot string) string {
	return ledgerResolver(gitRoot)
}

func readMeta(dir string) (Meta, error) {
	var meta Meta
	data, err := os.ReadFile(filepath.Join(dir, planMetaFile))
	if err != nil {
		return meta, err
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, fmt.Errorf("parse plan meta=%s: %w", dir, err)
	}
	return meta, nil
}

func planInfoFrom(dir, dirName string, meta Meta) PlanInfo {
	slug := meta.Slug
	if slug == "" {
		slug = slugFromDirName(dirName)
	}
	_, _, _, hasHTML := PlanHTMLPath(dir)
	// One events.jsonl read serves both the id and the status; CurrentStatus
	// would re-read it, which is O(plans) extra file reads per `ox plan list`.
	status := meta.Status
	var planID string
	if events, err := LoadEvents(dir); err == nil && len(events) > 0 {
		folded := Fold(events)
		status, planID = folded.Status, folded.PlanID
	}
	return PlanInfo{
		PlanID:    planID,
		Slug:      slug,
		Topic:     meta.Topic,
		Dir:       dir,
		CreatedAt: meta.CreatedAt,
		Authors:   meta.Authors,
		HasHTML:   hasHTML,
		Status:    status,
		Kind:      KindOrDefault(meta.Kind),
	}
}

// resolvePlanDir finds the plan directory matching slug. It accepts an exact
// directory name, a meta.json slug, the trailing slug segment of a dated
// directory name, or the plan's pln_ id (the id the web app puts in a plan's
// URL). Returns the absolute dir and its base name.
func resolvePlanDir(plansDir, slug string) (string, string, error) {
	// exact directory match (e.g. "2026-06-03-my-plan")
	exact := filepath.Join(plansDir, slug)
	if info, err := os.Stat(exact); err == nil && info.IsDir() {
		return exact, slug, nil
	}

	entries, err := os.ReadDir(plansDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", planNotFound(slug, "no plans saved")
		}
		return "", "", fmt.Errorf("read plans dir=%s: %w", plansDir, err)
	}

	// a pln_ id names its plan through events.jsonl, not through the folder
	// name, so only a ref in that shape pays for reading each plan's events.
	byID := strings.HasPrefix(slug, planid.Prefix())

	var matches []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if slugFromDirName(name) == slug {
			matches = append(matches, name)
			continue
		}
		if meta, err := readMeta(filepath.Join(plansDir, name)); err == nil && meta.Slug == slug {
			matches = append(matches, name)
			continue
		}
		if byID && planIDOfDir(filepath.Join(plansDir, name)) == slug {
			matches = append(matches, name)
		}
	}
	switch len(matches) {
	case 0:
		return "", "", planNotFound(slug, "")
	case 1:
		return filepath.Join(plansDir, matches[0]), matches[0], nil
	}
	// Several dirs share the slug. The normal supersede-then-resave flow leaves
	// exactly this shape (closed old plan + live new one), and save already
	// resolves to the live one — so lookups do too. Only a genuine tie among
	// live plans (or among closed ones) is refused; the full directory name
	// still addresses any of them.
	var live []string
	for _, name := range matches {
		if !isClosedStatus(CurrentStatus(filepath.Join(plansDir, name))) {
			live = append(live, name)
		}
	}
	if len(live) == 1 {
		return filepath.Join(plansDir, live[0]), live[0], nil
	}
	sort.Strings(matches)
	return "", "", &AmbiguousSlugError{Slug: slug, Candidates: matches}
}

// planIDOfDir returns the pln_ id in dir's events.jsonl, or "" for a legacy plan
// with no events or an unreadable log (neither can match a pln_ ref).
func planIDOfDir(dir string) string {
	events, err := LoadEvents(dir)
	if err != nil || len(events) == 0 {
		return ""
	}
	return Fold(events).PlanID
}

// planNotFound is the lookup failure for a plan ref. It names the command that
// lists the refs a lookup accepts, because a pln_ id copied from a web link
// can belong to another repo's Ledger and the slug is what the CLI prints.
func planNotFound(ref, detail string) error {
	msg := fmt.Sprintf("plan %q not found", ref)
	if detail != "" {
		msg += ": " + detail
	}
	return errkind.WithDetail(errkind.Usage, "plan not found", fmt.Errorf("%s (pass a slug or pln_ id from `ox plan list`)", msg))
}

// datedDirRe matches the YYYY-MM-DD- prefix of a plan directory name.
var datedDirRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}-`)

// slugFromDirName strips the optional YYYY-MM-DD- prefix from a directory name.
func slugFromDirName(name string) string {
	return datedDirRe.ReplaceAllString(name, "")
}

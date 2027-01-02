package agentwork

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/livesession"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/proc"
	"github.com/sageox/ox/internal/secretguard"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/sageox/ox/internal/session/pipeline"
	"github.com/sageox/ox/internal/sessionid"
	"github.com/sageox/ox/internal/sessionupload"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/sessionsummary"
	"github.com/sageox/ox/pkg/summaryeval"
)

const (
	sessionFinalizeType     = "session-finalize"
	sessionFinalizePriority = 10

	artifactRaw       = "raw.jsonl"
	artifactSummaryMD = "summary.md"
	artifactSummJSON  = "summary.json"
	artifactSessionMD = "session.md"

	// recordingMarker is the file that indicates a session is still being recorded.
	// Sessions with this file present are NOT safe to finalize unless stale.
	recordingMarker = ".recording.json"

	// staleRecordingThreshold is how long a recording can sit with no progress
	// before the daemon considers it abandoned and eligible for anti-entropy
	// finalization. More conservative than the 12h health check warning.
	staleRecordingThreshold = 24 * time.Hour
)

// requiredArtifacts lists artifacts that should exist alongside raw.jsonl.
var requiredArtifacts = []string{
	artifactSummaryMD,
	artifactSummJSON,
	artifactSessionMD,
}

// SessionFinalizePayload carries per-item context through the pipeline.
type SessionFinalizePayload struct {
	SessionDir string   `json:"session_dir"` // absolute path to session directory
	RawPath    string   `json:"raw_path"`    // path to raw.jsonl
	Missing    []string `json:"missing"`     // which artifacts need generation
	LedgerPath string   `json:"ledger_path"` // ledger repo root (for git operations)
	// UploadOnly skips LLM summarization. All artifacts already exist locally;
	// the session just needs to be staged in ledger/sessions/ and pushed.
	UploadOnly bool `json:"upload_only,omitempty"`

	// PreservedSessionID carries the ses_ id read off a DRAFT placeholder in
	// the ledger before stageSessionInLedger purged it (ADR-029). A draft's
	// meta.json is an extra durable carrier of that id — and the only carrier
	// for a recording whose raw.jsonl header predates the SessionID field — so
	// it has to be captured before the purge deletes it and threaded to the
	// meta write. Empty when no draft was superseded.
	PreservedSessionID string `json:"preserved_session_id,omitempty"`

	// storedSession is populated by BuildPrompt and reused by ProcessResult
	// to avoid reading raw.jsonl twice.
	storedSession *session.StoredSession `json:"-"`

	// omitTraces excludes optional trace artifacts from this publication attempt.
	// Ordinary session files remain subject to the normal upload/commit checks.
	omitTraces bool

	// keepUnpublishedTraces preserves materialized trace sidecars in the private
	// session cache when the main recording publishes without them.
	keepUnpublishedTraces bool

	// useExistingLedgerCopy lets a stale empty-session retry push an existing
	// Ledger commit without staging files or pointers from the retry cache.
	useExistingLedgerCopy bool

	// llmPaused is set by BuildPrompt when the claude quota pause is active, so
	// ProcessResult leaves the session untouched for a later scan.
	llmPaused bool

	// prefilterSummary holds a deterministic summary built by
	// sessionsummary.MaybeBuildSkipSummary when BuildPrompt determined
	// the session was too thin for an LLM-generated summary to be
	// meaningful. When non-nil, BuildPrompt returned RunRequest{SkipLLM:
	// true} and ProcessResult uses this struct directly instead of
	// parsing LLM output. Saves the entire claude -p call (input prompt
	// guidelines + tokens, validation pass, retry potential) for
	// sessions that would have been quality-gated to discard anyway.
	//
	// See pkg/sessionsummary/prefilter.go for the heuristics and
	// rationale; the trigger conditions are intentionally conservative
	// to avoid skipping real sessions.
	prefilterSummary *session.SummarizeResponse `json:"-"`

	// emptyTranscript is set by BuildPrompt for a re-armed download of a
	// session already in the Ledger whose transcript holds no conversation
	// (see isEmptyLedgerTranscript). ProcessResult settles it as a brief
	// session without the LLM.
	emptyTranscript bool `json:"-"`

	// pushedMeta is the session's meta.json as pushed, after any rebase onto a
	// concurrent edit. gitCommitAndPush reads it while still holding ledgerMu:
	// once that is released a GC swap can remove the ledger directory before
	// announceUploaded runs.
	pushedMeta *lfs.SessionMeta `json:"-"`
}

// SessionFinalizeHandler detects and finalizes incomplete sessions in the ledger.
// It generates missing artifacts: summary.md (via LLM), summary.json,
// and session.md (deterministic exports).
//
// SESSION SUMMARIZATION — see ADR-016. This handler implements the
// `delegated` mode (the daemon drives summarization, in contrast to `inline`
// where the CLI hands the prompt back to the calling agent's warm cache —
// see `cmd/ox/session_push_summary.go`).
//
// Cost shape: every call is a *fresh* cold prompt against the user's
// configured LLM CLI (claude/codex/gemini). On a 10K-entry session, that
// runs roughly 30–80K input tokens through the model — ~10× the cost of
// the equivalent `inline` call against an agent with the conversation
// already cached. The cost is bounded by:
//   - tokenopt (`pkg/tokenopt`) drops tool I/O / system entries before
//     the call, typically a 40–60% reduction
//   - judge gating discards low-quality summaries below a score threshold
//     so we don't repeatedly re-summarize unsalvageable sessions
//   - quality_score thresholds keep us from spinning on bad output
//
// When this handler runs, `ox session stop` returns immediately with an
// empty `summary_prompt`. The daemon runs the same prompt the inline path
// would have used and calls into the shared `pushSummaryToLedger` flow.
// Prompt construction and validation live in exactly one place
// (`pkg/sessionsummary`) — there is no second implementation to drift.
//
// `ox doctor` enqueues missing summaries into this same handler, so the
// repair path is the same as the happy path.
//
// SessionEnd hook (Claude Code exit) also routes here regardless of the
// user's `agent.summarizer` setting: at exit the calling agent process is
// being torn down, so `inline` literally has no agent to whisper back to.
// `delegated` is the only viable mode in that window.
type SessionFinalizeHandler struct {
	logger *slog.Logger
	// skipGit disables git add/commit/push in tests
	skipGit bool
	// skipLFS disables LFS upload in tests
	skipLFS bool
	// lfsClientFactory overrides lfs.NewClientFromLedgerContext in parallel tests
	// so tests can bind to a local httptest LFS server without mutating process env.
	lfsClientFactory func(ctx context.Context, ledgerPath, endpointURL string) (*lfs.Client, error)
	// projectRoot is the workspace root for endpoint/credential resolution
	projectRoot string
	// notifyUploaded sends the upload-confirmed signal after a push lands;
	// a field so tests observe it without a server
	notifyUploaded func(projectRoot string, meta *lfs.SessionMeta, sessionName string) ([]api.PRLinkMiss, bool)
	// ledgerMu guards concurrent git operations on the ledger repo.
	// Shared with SyncScheduler to prevent index.lock races.
	ledgerMu *sync.Mutex
	// pidLookup returns the parent PID for a given agent ID from daemon in-memory state.
	// Used as fallback when .recording.json predates the ParentPID field (rollout compat).
	// Returns 0 if unknown.
	pidLookup func(agentID string) int
	// quota is the pause shared by all sessions after a quota/rate-limit exit.
	quota quotaPause
	// now is the clock for the quota pause; tests replace it.
	now func() time.Time
	// legacy numeric quality threshold (configurable via AgentWorkerConfig)
	qualityDiscardThreshold float64
	// judgeCompleter, when non-nil and OX_SUMMARY_JUDGE=on is set, runs
	// a post-summary LLM-as-judge evaluation. Nil disables judging.
	judgeCompleter summaryeval.Completer
	// daemonCtx is the daemon's root context. Derivative deadlines for
	// judge work and other long-running subtasks are layered on top so
	// daemon shutdown (Stop()) cancels them promptly instead of forcing
	// ErrShutdownTimeout. Defaults to context.Background() when unset,
	// which preserves behavior for tests that don't call SetDaemonContext.
	daemonCtx context.Context
	// telemetry is an optional sink for the per-summarization cost-shape
	// event (see telemetry.EventSummarization). nil disables emission;
	// the daemon wires its TelemetryCollector here at startup.
	telemetry TelemetryRecorder
	// lastJudgeResult stashes the most recent judge verdict so it can be
	// piggybacked on the next summarization telemetry event. Cleared
	// after each emit. Single-threaded by construction: judge and emit
	// both run synchronously inside ProcessResult.
	lastJudgeResult *summaryeval.JudgeResult
	// captureLockWait bounds how long recovery waits for a busy capture
	// writer's raw-file lock before deferring the session to a later detect
	// pass. Defaults to defaultCaptureLockWait.
	//
	// A field rather than a constant because two tests assert opposite halves
	// of this contract — that a busy writer causes a deferral, and that
	// recovery resumes once that writer releases the lock. Pinning both to one
	// wall-clock budget makes them race each other: on a loaded runner the
	// second test's flush handshake outlives the budget, recovery defers, and
	// the test fails on a timing accident rather than a real regression.
	captureLockWait time.Duration
	// staleRecoveryWarned remembers sessions whose "stale recording recovery
	// deferred" warning was already logged, so a permanently corrupt recording
	// state warns once per daemon lifetime instead of once per scan.
	staleRecoveryWarned sync.Map
	// warnedOnce remembers which "<site>|<session>" conditions already logged a
	// Warn, for conditions that persist across detect scans (see warnOnce).
	warnedOnce sync.Map
	// uploadProbed maps each .upload-retry-pending marker HasNewOrphanedUpload
	// has settled to the marker's mod time, so a marker is reported once.
	uploadProbed sync.Map
	// liveVerdict records the quality verdict on the live stream in a session
	// folder (the daemon's LiveSessions.RecordVerdict); nil when the daemon
	// streams nothing.
	liveVerdict func(dir, sessionID, category string) error
	// afterStageTestHook is called right after `git add` stages the session
	// path, before the commit. Nil in production; tests use it to perturb the
	// worktree between staging and commit and confirm the commit still
	// publishes the staged (not worktree) bytes.
	afterStageTestHook func()
	// pushRetryBackoff overrides PushOpts.RetryBackoff when > 0 (tests).
	pushRetryBackoff time.Duration
}

// defaultCaptureLockWait keeps one busy session from blocking the whole detect
// scan for the file lock's default 10s.
const defaultCaptureLockWait = 250 * time.Millisecond

// NewSessionFinalizeHandler creates a handler with the given logger.
func NewSessionFinalizeHandler(logger *slog.Logger) *SessionFinalizeHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &SessionFinalizeHandler{
		logger:                  logger,
		qualityDiscardThreshold: 0.1,
		captureLockWait:         defaultCaptureLockWait,
		now:                     time.Now,
		notifyUploaded:          sessionupload.Notify,
	}
}

// SetQualityDiscardThreshold configures the legacy numeric discard threshold.
func (h *SessionFinalizeHandler) SetQualityDiscardThreshold(discard float64) {
	h.qualityDiscardThreshold = discard
}

// SetPIDLookup sets the function used to look up agent PIDs from daemon in-memory state.
// This enables PID-based liveness detection for recordings that predate the ParentPID field.
func (h *SessionFinalizeHandler) SetPIDLookup(fn func(agentID string) int) {
	h.pidLookup = fn
}

func (h *SessionFinalizeHandler) newLFSClient(ctx context.Context, ledgerPath, ep string) (*lfs.Client, error) {
	if h.lfsClientFactory != nil {
		return h.lfsClientFactory(ctx, ledgerPath, ep)
	}
	return lfs.NewClientFromLedgerContext(ctx, ledgerPath, ep)
}

// SetLiveVerdict installs what records finalize's quality verdict on a
// session's live stream: an AI teammate's stream opens only once judged
// share, and a person's close carries the verdict.
func (h *SessionFinalizeHandler) SetLiveVerdict(fn func(dir, sessionID, category string) error) {
	h.liveVerdict = fn
}

// SetLedgerMu sets the shared ledger mutex for git operation serialization.
func (h *SessionFinalizeHandler) SetLedgerMu(mu *sync.Mutex) {
	h.ledgerMu = mu
}

// SetProjectRoot sets the workspace root for endpoint/credential resolution.
// Required for LFS upload during session finalization.
func (h *SessionFinalizeHandler) SetProjectRoot(root string) {
	h.projectRoot = root
}

// SetJudgeCompleter installs the optional LLM-as-judge completer. When
// non-nil AND OX_SUMMARY_JUDGE=on is set in the environment, the
// finalize handler runs a judgment pass after every successful summary
// and writes the verdict to <ledger>/.sageox/cache/summary-judge/.
//
// Nil disables judging entirely. The env var gate is intentional: the
// daemon may be configured with a judge completer in advance, but
// operators may not want to pay the LLM cost on every anti-entropy run
// until they flip the switch deliberately.
func (h *SessionFinalizeHandler) SetJudgeCompleter(c summaryeval.Completer) {
	h.judgeCompleter = c
}

// SetDaemonContext provides the daemon's root context. The handler uses
// it as the parent for any long-running subtasks (currently the judge
// call) so daemon shutdown can cancel them promptly. Without this, such
// tasks use context.Background() and block shutdown up to their own
// deadlines — triggering ErrShutdownTimeout that operators see as hangs.
func (h *SessionFinalizeHandler) SetDaemonContext(ctx context.Context) {
	h.daemonCtx = ctx
}

// rootContext is the context for git work the handler starts itself: the
// daemon's, so shutdown cancels a push in flight instead of waiting it out.
// Falls back to Background only where no daemon context was ever wired (tests,
// the CLI's in-process use).
func (h *SessionFinalizeHandler) rootContext() context.Context {
	if h.daemonCtx != nil {
		return h.daemonCtx
	}
	return context.Background()
}

// warnOnce logs msg at Warn the first time site+session is seen and at Debug on
// every repeat, so a condition that persists across scans (each detectCooldown,
// per dead agent) announces itself once instead of every few minutes forever.
func (h *SessionFinalizeHandler) warnOnce(site, session, msg string, args ...any) {
	level := slog.LevelDebug
	if _, seen := h.warnedOnce.LoadOrStore(site+"|"+session, struct{}{}); !seen {
		level = slog.LevelWarn
	}
	h.logger.Log(context.Background(), level, msg, args...)
}

// SetTelemetry installs an optional telemetry sink. The handler emits a
// `summarization` event after every LLM summarization call so the cost
// shape (mode, model, tokens, duration, quality score) is observable in
// production. Nil disables emission entirely — fine for tests and for the
// privacy-conscious user (telemetry honors the existing opt-out gate).
func (h *SessionFinalizeHandler) SetTelemetry(t TelemetryRecorder) {
	h.telemetry = t
}

// NewSessionFinalizeHandlerForTest creates a handler with git and LFS operations disabled.
// Use in tests that don't have a real git repository or LFS server.
func NewSessionFinalizeHandlerForTest(logger *slog.Logger) *SessionFinalizeHandler {
	h := NewSessionFinalizeHandler(logger)
	h.skipGit = true
	h.skipLFS = true
	return h
}

// pauseSummarization starts the shared pause for a global agent failure
// (quota or auth) and announces it once.
func (h *SessionFinalizeHandler) pauseSummarization(reason, output string) {
	now := h.now()
	var until time.Time
	var msg string
	switch reason {
	case failureReasonAuthRequired:
		until = now.Add(authPauseDuration)
		msg = "summarization paused: claude not logged in"
	default:
		until = quotaPauseUntil(output, now)
		msg = "summarization paused: claude quota exhausted"
	}
	if h.quota.start(until, now, reason) {
		h.logger.Warn(msg, "until", until.Format(time.RFC3339))
	}
}

// HandleRunError pauses summarization when the runner itself fails on a global
// cause: a CLI that prints plain text and exits never yields a RunResult that
// ProcessResult could classify.
func (h *SessionFinalizeHandler) HandleRunError(item *WorkItem, err error) bool {
	reason := classifyAgentFailure(err.Error())
	if reason == failureReasonUnknown {
		return false
	}
	h.logger.Warn("summarization agent failed to run", "item", item.DedupKey, "reason", reason, "error", err)
	h.pauseSummarization(reason, err.Error())
	return true
}

// summarizationPaused reports whether a pause is active and why, logging once
// when it ends.
func (h *SessionFinalizeHandler) summarizationPaused() (reason string, paused bool) {
	reason, paused, ended := h.quota.check(h.now())
	if ended {
		if reason == failureReasonAuthRequired {
			h.logger.Info("summarization resumed: auth pause ended")
		} else {
			h.logger.Info("summarization resumed: quota pause ended")
		}
	}
	return reason, paused
}

// Type implements WorkHandler.
func (h *SessionFinalizeHandler) Type() string { return sessionFinalizeType }

// Cleanup performs lightweight filesystem housekeeping that doesn't require LLM
// processing: ghost session removal (dead PID + no data). Safe to run regardless
// of agent_worker.enabled. Does NOT clear .recording.json markers on sessions
// that have recoverable data — that's Detect()'s job when LLM processing follows.
//
// Scans three locations where sessions can live:
//   - ledgerPath/.sageox/cache/sessions/ — primary ledger cache (StartRecording writes here)
//   - ledgerPath/sessions/ — git-tracked sessions (after finalization/upload)
//   - XDG cache paths — legacy and alternate cache locations
func (h *SessionFinalizeHandler) Cleanup(ledgerPath string) {
	// clean primary ledger cache (where StartRecording writes sessions).
	// Ghost cleanup handles marker'd dead-PID stubs; the orphan sweep reclaims
	// marker-less header-only phantoms (the accumulation source). The orphan
	// sweep is safe here because this is the LOCAL CACHE dir — never run it on
	// the git-tracked ledger dir below, where a draft placeholder is meta.json-
	// only and would classify as a phantom.
	ledgerCacheSessionsDir := filepath.Join(ledgerPath, ".sageox", "cache", "sessions")
	if ghostResult := session.CleanupGhostSessionsInDir(ledgerCacheSessionsDir); ghostResult.Removed > 0 {
		h.logger.Info("ghost cleanup (ledger cache): removed abandoned recordings", "count", ghostResult.Removed, "sessions", ghostResult.Names)
	}
	if orphanResult := session.CleanupOrphanedStubsInDir(ledgerCacheSessionsDir); orphanResult.Removed > 0 {
		h.logger.Info("orphan cleanup (ledger cache): removed phantom stubs", "count", orphanResult.Removed, "sessions", orphanResult.Names)
	}

	// clean git-tracked ledger sessions (uploaded/finalized sessions). GHOST
	// cleanup only — never the marker-independent orphan sweep: a draft
	// placeholder here is meta.json-only and the sweep must not touch it.
	ledgerSessionsDir := filepath.Join(ledgerPath, "sessions")
	if ghostResult := session.CleanupGhostSessionsInDir(ledgerSessionsDir); ghostResult.Removed > 0 {
		h.logger.Info("ghost cleanup (ledger): removed abandoned recordings", "count", ghostResult.Removed, "sessions", ghostResult.Names)
	}

	// clean XDG/legacy cache paths (different XDG_CACHE_HOME resolution or older ox versions)
	repoID := filepath.Base(ledgerPath)
	if repoID != "" && repoID != "." {
		cacheSessionsDir := filepath.Join(paths.SessionCacheDir(repoID), "sessions")
		if ghostResult := session.CleanupGhostSessionsInDir(cacheSessionsDir); ghostResult.Removed > 0 {
			h.logger.Info("ghost cleanup (cache): removed abandoned recordings", "count", ghostResult.Removed, "sessions", ghostResult.Names)
		}
		if orphanResult := session.CleanupOrphanedStubsInDir(cacheSessionsDir); orphanResult.Removed > 0 {
			h.logger.Info("orphan cleanup (cache): removed phantom stubs", "count", orphanResult.Removed, "sessions", orphanResult.Names)
		}

		for _, altDir := range paths.AlternateSessionCacheDirs(repoID) {
			altSessionsDir := filepath.Join(altDir, "sessions")
			if ghostResult := session.CleanupGhostSessionsInDir(altSessionsDir); ghostResult.Removed > 0 {
				h.logger.Info("ghost cleanup (alternate cache): removed abandoned recordings", "dir", altDir, "count", ghostResult.Removed, "sessions", ghostResult.Names)
			}
			if orphanResult := session.CleanupOrphanedStubsInDir(altSessionsDir); orphanResult.Removed > 0 {
				h.logger.Info("orphan cleanup (alternate cache): removed phantom stubs", "dir", altDir, "count", orphanResult.Removed, "sessions", orphanResult.Names)
			}
		}
	}
}

// SessionFinalizeInspection describes local finalization work without repairing
// recordings or changing their publication state. Names in Recovery need
// recording recovery before their raw data is safe to summarize; Automatic
// names need deterministic settlement without summarization.
type SessionFinalizeInspection struct {
	Items     []*WorkItem
	Automatic []string
	Recovery  []string
	Held      []string
	Refused   []string
	Blocked   []string
}

// Inspect applies the daemon's finalization rules without changing session
// files. A partial result is returned alongside any inspection errors.
func (h *SessionFinalizeHandler) Inspect(ledgerPath string) (SessionFinalizeInspection, error) {
	if _, err := os.ReadDir(ledgerPath); err != nil {
		return SessionFinalizeInspection{}, fmt.Errorf("read ledger directory: %w", err)
	}
	items, skips, err := h.scan(ledgerPath, false)
	result := SessionFinalizeInspection{
		Recovery: slices.Sorted(maps.Keys(skips.recovery)),
		Held:     slices.Sorted(maps.Keys(skips.held)),
		Refused:  slices.Sorted(maps.Keys(skips.refused)),
		Blocked:  skips.names(),
	}
	// A recorded manual choice or a pending recovery in one cache must also
	// protect another copy of the same session. Detect makes that choice durable
	// during recovery; inspection leaves the recording and hold markers alone.
	for _, item := range items {
		payload := item.Payload.(*SessionFinalizePayload)
		name := filepath.Base(payload.SessionDir)
		if skips.held[name] || skips.recovery[name] {
			continue
		}
		if !payload.UploadOnly && isEmptyLedgerTranscript(payload.SessionDir, payload.RawPath, payload.LedgerPath) {
			result.Automatic = append(result.Automatic, name)
		} else {
			result.Items = append(result.Items, item)
		}
	}
	slices.Sort(result.Automatic)
	return result, err
}

// Detect scans all locations where sessions can live for sessions missing artifacts.
// Sessions are initially written to ledgerPath/.sageox/cache/sessions/ (primary),
// and moved to ledgerPath/sessions/ after finalization/upload. XDG cache paths
// are also scanned for sessions written by older ox versions or different environments.
func (h *SessionFinalizeHandler) Detect(ledgerPath string) ([]*WorkItem, error) {
	// Detection is best-effort, as before: an unreadable directory does not
	// prevent the daemon processing work it found in another cache location.
	items, _, _ := h.scan(ledgerPath, true)
	return items, nil
}

func (h *SessionFinalizeHandler) scan(ledgerPath string, repair bool) ([]*WorkItem, detectSkipStats, error) {
	// deduplicate across all scan dirs (prefer earlier-found copy)
	seen := make(map[string]bool)
	var items []*WorkItem
	var skips detectSkipStats
	var scanErrors []error

	// Preserve scan precedence: primary cache, Ledger, then XDG/legacy caches.
	dirs := slices.Insert(session.HeldSessionDirs(ledgerPath), 1, filepath.Join(ledgerPath, "sessions"))
	for i, dir := range dirs {
		if i > 1 && (dir == dirs[0] || dir == dirs[1]) {
			continue
		}
		if repair {
			if ghosts := session.CleanupGhostSessionsInDir(dir); ghosts.Removed > 0 {
				h.logger.Info("ghost cleanup: removed abandoned recordings", "dir", dir, "count", ghosts.Removed, "sessions", ghosts.Names)
			}
		}
		found, skipped, err := h.detectInDir(dir, ledgerPath, repair)
		if err != nil {
			scanErrors = append(scanErrors, err)
			if repair {
				continue
			}
		}
		skips.merge(skipped)
		for _, item := range found {
			if !seen[item.DedupKey] {
				seen[item.DedupKey] = true
				items = append(items, item)
			}
		}
	}

	// Sessions that only need their upload retried are counted here rather than
	// logged one line each: with a backlog that is thousands of lines per scan.
	uploadOnly := 0
	for _, item := range items {
		if p, ok := item.Payload.(*SessionFinalizePayload); ok && p.UploadOnly {
			uploadOnly++
		}
	}
	h.logger.Info("session finalize detect complete",
		"ledger", ledgerPath,
		"items", len(items),
		"upload_only", uploadOnly,
		"held", len(skips.held),
		"refused", len(skips.refused),
		"skipped_with_content", skips.total(),
	)
	// A separate Warn rather than more keys on the line above: `items=0` is
	// indistinguishable from a healthy ledger, and this is the one condition
	// where it is not. Names the sessions so the user can run
	// `ox agent <id> session recover` on them without guessing.
	if skips.total() > 0 {
		h.logger.Warn("sessions skipped while holding transcript content",
			"ledger", ledgerPath,
			"draft_not_provably_abandoned", len(skips.unprovenDraft),
			"unreadable_meta", len(skips.unreadableMeta),
			"sessions", skips.names(),
		)
	}
	return items, skips, errors.Join(scanErrors...)
}

// detectInDir scans a single sessions directory for sessions needing
// finalization. The second return value reports sessions it deliberately
// skipped while they still held transcript bytes — see detectSkipStats.
func (h *SessionFinalizeHandler) detectInDir(sessionsDir, ledgerPath string, repair bool) ([]*WorkItem, detectSkipStats, error) {
	var skips detectSkipStats
	var scanErrors []error

	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, skips, nil
		}
		return nil, skips, fmt.Errorf("read sessions dir %s: %w", sessionsDir, err)
	}

	var items []*WorkItem
	heldDirs := session.HeldSessionDirs(ledgerPath)
	manual := h.manualPublishing() // once per pass: it reads config files
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		name := entry.Name()
		// skip legacy subdirs
		if name == "raw" || name == "events" {
			continue
		}

		sessionDir := filepath.Join(sessionsDir, name)
		if repair && sessionsDir != filepath.Join(ledgerPath, "sessions") {
			moved, moveErr := session.LeaveTakenName(sessionDir, ledgerPath)
			if moveErr != nil {
				h.logger.Warn("could not rename a session whose name is taken", "session", name, "error", moveErr)
			} else if moved != sessionDir {
				h.logger.Info("session name was taken by another session", "session", name, "renamed_to", filepath.Base(moved))
				sessionDir, name = moved, filepath.Base(moved)
			}
		}
		rawPath := filepath.Join(sessionDir, artifactRaw)

		// Liveness probe FIRST, because the draft guard below depends on its
		// verdict. .recording.json is the only signal of whether the client
		// process that owns this directory still exists, and isStaleRecording
		// reports both a verdict and the EVIDENCE behind it. Probing it here
		// costs one stat for sessions that have no marker.
		recPath := filepath.Join(sessionDir, recordingMarker)
		recInfo, recStatErr := os.Stat(recPath)
		if !repair && recStatErr != nil && !os.IsNotExist(recStatErr) {
			scanErrors = append(scanErrors, fmt.Errorf("inspect recording %s: %w", name, recStatErr))
			continue
		}
		hasRecordingMarker := recStatErr == nil
		var recorded *session.RecordingState
		if hasRecordingMarker && !repair {
			// ReadRecordingStateFile repairs stale JSON tails on read. An
			// inspection must report that state without rewriting the marker.
			data, readErr := os.ReadFile(recPath)
			recorded = &session.RecordingState{}
			if readErr == nil {
				readErr = json.Unmarshal(data, recorded)
			}
			if readErr != nil {
				scanErrors = append(scanErrors, fmt.Errorf("inspect recording %s: %w", name, readErr))
				continue
			}
			if recorded.SourceRejected {
				scanErrors = append(scanErrors, fmt.Errorf("session %s is quarantined for source ownership review", name))
				continue
			}
		}
		var (
			recStale  bool
			recAge    time.Duration
			recMethod string
		)
		if hasRecordingMarker {
			recStale, recAge, recMethod = isStaleRecording(recPath, recInfo, h.pidLookup, h.logger)
			// The ghost grace period guards against a dead transient shell PID
			// in a young recording whose agent lives on. An orphaned upload is
			// proof the other way: a stop ended this capture, and it died
			// before publishing (sageox/ox#1936). Waiting out the grace would
			// leave the session off the Ledger for up to ten minutes. Only in
			// a cache dir, the only place recordings and markers live.
			if repair && recMethod == stalenessPIDDeadGrace && sessionsDir != filepath.Join(ledgerPath, "sessions") &&
				uploadOrphaned(sessionDir, ledgerPath) {
				recStale, recMethod = true, stalenessUploadOrphaned
			}
		}
		if !repair && hasRecordingMarker && !recStale {
			// A failed stop can leave the owner alive after capture has stopped.
			// Otherwise a live recording (including its draft) needs no repair.
			if session.HasExplicitStop(h.projectRoot, recorded.AgentID) {
				skips.addRecovery(name)
			}
			continue
		}
		// Keyed on the METHOD, not on recStale. recStale is ALSO true for
		// stalenessTimeThreshold, which fires exactly when no PID could be
		// obtained — unreadable or unparseable marker, or a legacy marker
		// predating parent_pid with no daemon state to fall back on — and
		// therefore means "nobody could be asked and 24h passed", never "the
		// owner died". Sessions here routinely run longer than 24h, so
		// accepting it would reclaim a LIVE draft: detect would clear
		// .recording.json and queue the transcript as it stands, dropping every
		// entry the owner writes afterward. Only stalenessPIDDead asked the
		// kernel about a real PID and got an answer.
		//
		// The time threshold remains acceptable for the NON-draft recovery
		// further below, where it has always been the fallback and no
		// still-live claim is being overridden.
		abandoned := hasRecordingMarker && (recMethod == stalenessPIDDead || recMethod == stalenessUploadOrphaned || recMethod == stalenessStopDeferred || recMethod == stalenessOwnerIdle)

		_, isDraft, metaErr := lfs.PreservedSessionIDAndDraft(sessionDir)

		// Fails CLOSED on an unreadable meta.json (torn write, rebase conflict
		// markers). It must SKIP, never fall through: falling through reaches
		// recoverRawFromSessionFile, which writes real transcript bytes onto
		// the git-tracked raw.jsonl and breaks LFS linkage for the whole team.
		// Skipping only defers finalization to a human.
		//
		// Its own branch and its own message deliberately: "draft" and
		// "unparseable meta.json" are unrelated conditions, and sharing one
		// Debug line between them is part of why #966 was unreadable in the
		// logs.
		if metaErr != nil {
			if !repair {
				scanErrors = append(scanErrors, fmt.Errorf("inspect session %s metadata: %w", name, metaErr))
			}
			// Warn only when bytes are actually stranded. A corrupt meta.json
			// over an empty directory is a nuisance, not lost work, and this
			// scan repeats every detectCooldown — warning on both would train
			// the reader to ignore the line that matters.
			if hasSessionContent(rawPath) {
				skips.addUnreadableMeta(name)
				h.warnOnce("detect-unreadable-meta", name,
					"skipping session with unreadable meta.json, transcript stranded",
					"session", name, "err", metaErr)
			} else {
				h.logger.Debug("skipping session with unreadable meta.json",
					"session", name, "err", metaErr)
			}
			continue
		}

		// Never touch a LIVE draft placeholder (ADR-029). It is an in-progress
		// marker for a recording the CLI still owns: every work class below
		// would either no-op noisily or write a failure stub into a directory
		// stageSessionInLedger is about to purge.
		//
		// But `draft: true` means "was live when last written", NOT "is live".
		// The flag is set at start and cleared only by finalize, so a client
		// process that dies in between freezes it set forever. Honoring it
		// unconditionally made every such session permanently invisible to
		// anti-entropy — two sessions holding 1151 and 628 entries sat
		// unuploaded for 21h behind a healthy daemon (#966). The probe above is
		// what separates the two cases, so only a draft with a dead-PID verdict
		// is reclaimed here.
		//
		// A draft with no recording marker — or one whose staleness rests on
		// age alone — stays skipped: absence of evidence is not proof of death,
		// and the no-marker shape is precisely the ordinary git-tracked
		// placeholder the CLI refreshes every turn.
		//
		// Letting an abandoned draft through does not weaken the LFS-linkage
		// guarantee above. Recovery into the git-tracked ledger path is blocked
		// separately below (`sessionsDir != <ledger>/sessions`) — that is the
		// guard which actually keeps transcript bytes off the tracked
		// raw.jsonl. This one only decides whether to look at all.
		if isDraft && !abandoned {
			if hasSessionContent(rawPath) {
				skips.addUnprovenDraft(name)
			}
			h.logger.Debug("skipping draft placeholder with no proof of abandonment",
				"session", name, "recording_marker", hasRecordingMarker,
				"detection_method", recMethod)
			continue
		}
		if isDraft {
			h.logger.Info("draft session's recording process is gone, reclaiming for anti-entropy",
				"session", name,
				"recording_age", recAge.Round(time.Minute),
				"detection_method", recMethod,
			)
		}

		// raw.jsonl must exist and be committed/pushed to the ledger.
		// Without it there is nothing to summarize. For stale recordings
		// missing raw.jsonl, recovery is attempted from the adapter source file.
		hasRaw := false
		if _, statErr := os.Stat(rawPath); statErr == nil {
			// skip LFS stubs — they can't be finalized and would fail in BuildPrompt
			if lfs.IsPointerFile(rawPath) {
				h.logger.Debug("skipping LFS stub session", "session", name, "raw_path", rawPath)
				continue
			}
			hasRaw = true
		} else if !repair && !os.IsNotExist(statErr) {
			scanErrors = append(scanErrors, fmt.Errorf("inspect session %s raw: %w", name, statErr))
			continue
		}

		// Reuse the liveness probe above; do not let a second probe race with
		// draft classification or override its evidence.
		if hasRecordingMarker {
			// Rejected sources remain local for manual ownership review. Never
			// restart recovery or clear their recording markers.
			if marker, readErr := os.ReadFile(recPath); readErr == nil {
				var rejected struct {
					SourceRejected bool `json:"source_rejected"`
				}
				if json.Unmarshal(marker, &rejected) == nil && rejected.SourceRejected {
					continue
				}
			}
			if !recStale {
				h.logger.Debug("skipping session with active recording", "session", name)
				continue
			}
			if !repair {
				if recorded.RecordedManualPublishing() || session.HeldAnywhere(name, heldDirs...) {
					skips.addHeld(name)
				} else {
					// Recovery drains native entries and reconciles the capture
					// cursor. Existing raw may only be a partial session.
					skips.addRecovery(name)
				}
				continue
			}
			// Recovery also fills an eager header and drains the final native
			// entries written after the watcher's last poll. Never write content
			// into the git-tracked ledger path.
			if sessionsDir != filepath.Join(ledgerPath, "sessions") {
				// A busy capture writer can be retried on the next detect pass.
				recoverErr := fileutil.WithFileLockTimeout(context.Background(), rawPath, h.captureLockWait, func() error {
					// decided before this lock: if a hook appended since, the
					// marker no longer matches and the grace period applies again
					if recMethod == stalenessUploadOrphaned && session.PendingUploadID(sessionDir) == "" {
						return errors.New("pending upload no longer matches the recording")
					}
					// a turn or a prime that arrived since owns the recording again
					if (recMethod == stalenessOwnerIdle || recMethod == stalenessPIDDead) && !stillStale(recPath, recMethod, h.pidLookup, h.logger) {
						return errors.New("stale recording became active")
					}
					// Without its marker the next prompt could not continue it.
					// It is written before the drain moves past the cursor, and
					// withdrawn if the recording stays.
					var mark *idleMark
					if recMethod == stalenessOwnerIdle {
						if err := oweIdleTail(recPath); err != nil {
							return err
						}
						var err error
						if mark, err = markIdleEnded(recPath, h.projectRoot); err != nil {
							return err
						}
					}
					var err error
					var readTo nativeRead
					hasRaw, err = recoverRawReadTo(h.logger, recPath, sessionDir, rawPath, &readTo, h.projectRoot)
					if err != nil {
						mark.withdraw()
						return err
					}
					// The recording's mode outlives .recording.json only as a hold;
					// without one, keep the marker and retry on a later pass.
					if err := holdIfRecordedManual(sessionDir); err != nil {
						mark.withdraw()
						return err
					}
					// the continuation starts where this read stopped, and links
					// to nothing when nothing was saved
					if err := mark.settle(readTo, hasRaw); err != nil {
						mark.withdraw()
						return err
					}
					// A queued watcher must observe the cleared marker before it
					// acquires this lock and tries to resume the old cursor.
					return h.clearStaleRecording(sessionDir, recPath, ledgerPath, manual)
				})
				if recoverErr != nil {
					h.logStaleRecoveryDeferred(name, recoverErr)
					continue // preserve raw and the cursor so a later pass can retry
				}
			} else if owed, owedErr := owesFinalDrain(recPath); owed || owedErr != nil {
				// no recovery writes into the ledger path, so nothing here can
				// drain the tail it owes: keep the marker, never drop the tail;
				// one that cannot be read to tell is kept the same way
				h.warnOnce("owed-tail-kept", name, "stale recording owes its transcript's tail a read, or cannot be read to tell; keeping its marker", "session", name, "unreadable", owedErr != nil)
				continue
			} else if err := os.Remove(recPath); err != nil {
				h.logger.Warn("failed to remove stale recording marker", "session", name, "err", err)
				continue
			}
			if !hasRaw {
				h.logger.Warn("stale recording unrecoverable, clearing marker",
					"session", name,
					"recording_age", recAge.Round(time.Hour),
				)
				continue
			}
			// stale recording with raw.jsonl: clear the marker so we can finalize
			h.logger.Info("clearing stale recording for anti-entropy finalization",
				"session", name,
				"recording_age", recAge.Round(time.Hour),
				"detection_method", recMethod,
			)
		}

		// Held on this machine (session_publishing: manual): never summarize,
		// upload, or discard it. Checked by name, so an unheld copy in another
		// cache location cannot be published in its place (GH #1093).
		if session.HeldAnywhere(name, heldDirs...) {
			skips.addHeld(name)
			continue
		}

		if refusedUnchanged(sessionDir) {
			skips.addRefused(name)
			continue
		}

		if !hasRaw {
			continue
		}

		// skip raw.jsonl files with zero substantive entries (header-only),
		// except a re-armed download of an empty session already in the
		// Ledger: that one is settled once, without the LLM (GH #1106).
		if !session.HasSubstantiveEntries(rawPath) && !isEmptyLedgerTranscript(sessionDir, rawPath, ledgerPath) {
			h.logger.Debug("skipping header-only session", "session", name)
			continue
		}

		// Someone downloaded this session to read it. Summarizing it here would
		// push a new title and summary over the team's (GH #1107).
		if isDownloadedCopy(sessionDir, ledgerPath) {
			h.logger.Debug("skipping downloaded session copy", "session", name)
			continue
		}

		// Publishing is manual and this machine's session is not in the Ledger
		// yet: held here like a manual stop, never summarized, uploaded, or
		// discarded. It covers what no stop or recovery held: a cache-only
		// session from a second recording (GH #1077), or one stopped before
		// holds existed. After the download check: a download is not ours.
		if manual && h.holdIfUnpublished(sessionDir, ledgerPath, repair) {
			skips.addHeld(name)
			continue
		}

		missing := missingArtifacts(sessionDir)
		if len(missing) == 0 {
			// All artifact files exist on disk. Check whether they are stubs
			// written by "ox session stop" that need LLM regeneration.
			if session.HasNeedsSummaryMarker(sessionDir) {
				h.logger.Info("session has stub artifacts, needs LLM summarization",
					"session", name,
				)
				items = append(items, &WorkItem{
					Type:     sessionFinalizeType,
					Priority: sessionFinalizePriority,
					DedupKey: sessionFinalizeType + ":" + name,
					Payload: &SessionFinalizePayload{
						SessionDir: sessionDir,
						RawPath:    rawPath,
						Missing:    requiredArtifacts, // regenerate all artifacts
						LedgerPath: ledgerPath,
					},
				})
				continue
			}

			// All artifacts exist, no .needs-summary marker, but a prior daemon
			// summarization run may have written failure-marker stubs into them
			// (empty title in summary.json + empty meta.title + status !=
			// unrecoverable). The autofix scheduler's session-meta-titles check
			// can recover meta.json from a clean summary.json title — but only
			// when summary.json itself has one. When summary.json is _also_
			// empty, the only path forward is re-running the LLM.
			//
			// Bound by lfs.MaxSummaryAttempts via the shared finalize path:
			// each LLM retry that fails increments meta.SummaryAttempts and
			// flips to "unrecoverable" at the cap, after which this branch
			// short-circuits via shouldRetryEmptySummary.
			if h.shouldRetryEmptySummary(sessionDir) {
				h.logger.Info("session has empty-title summary stub, queuing LLM retry",
					"session", name,
				)
				items = append(items, &WorkItem{
					Type:     sessionFinalizeType,
					Priority: sessionFinalizePriority,
					DedupKey: sessionFinalizeType + ":" + name,
					Payload: &SessionFinalizePayload{
						SessionDir: sessionDir,
						RawPath:    rawPath,
						Missing:    requiredArtifacts, // regenerate all artifacts
						LedgerPath: ledgerPath,
					},
				})
				continue
			}

			// Truly finalized. Presence in the ledger cache IS the pending marker:
			// processUploadOnly prunes the cache dir only after a verified commit
			// and push, so anything still here has not landed. (Read-only
			// downloads share the cache and were filtered out above.)
			//
			// This used to also require sessions/<name>/meta.json to be absent,
			// which made completion depend on a file whose write is not tied to a
			// successful push. A session whose commit landed but whose push failed
			// would then look complete and never be retried — the cache prune is
			// the only signal that actually means "it reached the remote".
			if isInLedgerCacheDir(sessionDir, ledgerPath) {
				h.logger.Debug("session needs upload (fully finalized, not pushed)",
					"session", name,
				)
				items = append(items, &WorkItem{
					Type:     sessionFinalizeType,
					Priority: sessionFinalizePriority,
					DedupKey: sessionFinalizeType + ":" + name,
					Payload: &SessionFinalizePayload{
						SessionDir: sessionDir,
						RawPath:    rawPath,
						LedgerPath: ledgerPath,
						UploadOnly: true,
					},
				})
			}
			continue
		}

		payload := &SessionFinalizePayload{
			SessionDir: sessionDir,
			RawPath:    rawPath,
			Missing:    missing,
			LedgerPath: ledgerPath,
		}

		h.logger.Info("session needs finalization",
			"session", name,
			"missing", missing,
		)

		items = append(items, &WorkItem{
			Type:     sessionFinalizeType,
			Priority: sessionFinalizePriority,
			DedupKey: sessionFinalizeType + ":" + name,
			Payload:  payload,
		})
	}

	return items, skips, errors.Join(scanErrors...)
}

// detectSkipStats accumulates sessions detectInDir refused to queue even though
// they still hold transcript bytes on disk.
//
// A skip with no content is routine — an empty draft placeholder, a header-only
// stub. A skip WITH content means finished work is sitting on disk that
// anti-entropy has decided not to touch, which is the single strongest anomaly
// signal this scan produces. It was silent at Debug when #966 stranded two
// sessions for 21h behind an `items=0` that read exactly like "all healthy", so
// these are counted per scan and surfaced at Warn where `ox doctor` (which
// routes the user to `ox daemon logs`) can show them.
//
// Keyed by session name so a session found in two scan dirs — the ledger cache
// and the git-tracked ledger — counts once.
type detectSkipStats struct {
	// unprovenDraft: draft:true and the owning process could not be proven
	// dead (live PID, or no .recording.json to check at all).
	unprovenDraft map[string]bool
	// unreadableMeta: meta.json could not be parsed, so the fail-closed arm
	// skipped rather than risk recovering onto a git-tracked raw.jsonl.
	unreadableMeta map[string]bool
	// held: the coworker keeps these on this machine (session_publishing:
	// manual). Skipping them is the intended outcome, not an anomaly, so they
	// are reported as a count and never in the Warn line.
	held map[string]bool
	// refused: the secret guard refused these and their files still match the
	// refusal's fingerprint. They wait for a redaction, so they are a count
	// like held.
	refused map[string]bool
	// Inspection defers these sessions until their recordings are recovered.
	recovery map[string]bool
}

func (s *detectSkipStats) addRecovery(name string) {
	if s.recovery == nil {
		s.recovery = make(map[string]bool)
	}
	s.recovery[name] = true
}

func (s *detectSkipStats) addHeld(name string) {
	if s.held == nil {
		s.held = make(map[string]bool)
	}
	s.held[name] = true
}

func (s *detectSkipStats) addRefused(name string) {
	if s.refused == nil {
		s.refused = make(map[string]bool)
	}
	s.refused[name] = true
}

func (s *detectSkipStats) addUnprovenDraft(name string) {
	if s.unprovenDraft == nil {
		s.unprovenDraft = make(map[string]bool)
	}
	s.unprovenDraft[name] = true
}

func (s *detectSkipStats) addUnreadableMeta(name string) {
	if s.unreadableMeta == nil {
		s.unreadableMeta = make(map[string]bool)
	}
	s.unreadableMeta[name] = true
}

func (s *detectSkipStats) merge(other detectSkipStats) {
	for name := range other.unprovenDraft {
		s.addUnprovenDraft(name)
	}
	for name := range other.unreadableMeta {
		s.addUnreadableMeta(name)
	}
	for name := range other.held {
		s.addHeld(name)
	}
	for name := range other.refused {
		s.addRefused(name)
	}
	for name := range other.recovery {
		s.addRecovery(name)
	}
}

// names returns every skipped session once, sorted, so the log line is stable
// across runs and diffable between them.
func (s *detectSkipStats) names() []string {
	union := make(map[string]bool, len(s.unprovenDraft)+len(s.unreadableMeta))
	maps.Copy(union, s.unprovenDraft)
	maps.Copy(union, s.unreadableMeta)
	out := make([]string, 0, len(union))
	for name := range union {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (s *detectSkipStats) total() int { return len(s.names()) }

// hasSessionContent reports whether a skipped session is stranding real
// transcript bytes, and therefore whether its skip is an anomaly worth a Warn.
//
// It must agree with the finalization floor used further up
// (session.HasSubstantiveEntries), so it delegates rather than reimplementing:
// a "non-empty file" test counts the header-only raw.jsonl that every ordinary
// per-turn draft placeholder carries, and warning on those each detectCooldown
// would bury the signal this counter exists to raise. Cost is bounded — the
// classifier stops at the first content line and never reads a whole transcript.
//
// Fails toward WARNING: a present-but-unreadable raw.jsonl classifies as
// substantive, because "we could not look" must not read as "nothing is there".
func hasSessionContent(rawPath string) bool {
	return session.HasSubstantiveEntries(rawPath)
}

// DetectOrphanedForAgent scans for recordings belonging to a specific agent
// and returns work items for immediate finalization. Unlike Detect(), this
// skips the normal stale-recording threshold and immediately considers any
// recording for the given agent as orphaned.
//
// heartbeatPID is the PID from the heartbeat tracker. The function cross-checks
// it against the recording's ParentPID to avoid misclassifying live sessions
// whose heartbeat recorded a short-lived shell PID.
func (h *SessionFinalizeHandler) DetectOrphanedForAgent(ledgerPath, agentID string, heartbeatPID int) []*WorkItem {
	if agentID == "" || ledgerPath == "" {
		return nil
	}

	var items []*WorkItem
	seen := make(map[string]bool)
	manual := h.manualPublishing() // once per pass: it reads config files

	scanDirs := []string{
		filepath.Join(ledgerPath, ".sageox", "cache", "sessions"),
		filepath.Join(ledgerPath, "sessions"),
	}

	// also scan XDG/legacy cache paths (mirrors Detect())
	repoID := filepath.Base(ledgerPath)
	if repoID != "" && repoID != "." {
		xdgDirs := []string{filepath.Join(paths.SessionCacheDir(repoID), "sessions")}
		for _, d := range paths.AlternateSessionCacheDirs(repoID) {
			xdgDirs = append(xdgDirs, filepath.Join(d, "sessions"))
		}
		for _, d := range xdgDirs {
			if d == scanDirs[0] || d == scanDirs[1] {
				continue // already covered
			}
			scanDirs = append(scanDirs, d)
		}
	}

	for _, sessionsDir := range scanDirs {
		entries, err := os.ReadDir(sessionsDir)
		if err != nil {
			continue
		}

		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}

			name := entry.Name()
			if name == "raw" || name == "events" {
				continue
			}

			sessionDir := filepath.Join(sessionsDir, name)

			// Fail CLOSED on an unreadable meta.json. This is the other
			// detection path that can reach recoverRawFromSessionFile, which
			// would write real transcript bytes onto the git-tracked raw.jsonl
			// and break LFS linkage for the whole team.
			//
			// The DRAFT half of this guard used to live here too, above the
			// liveness cross-check below — the same ordering bug detectInDir
			// had (#966). It now sits after that check; see there.
			_, isDraft, metaErr := lfs.PreservedSessionIDAndDraft(sessionDir)
			if metaErr != nil {
				h.warnOnce("orphan-unreadable-meta", name,
					"skipping session with unreadable meta.json",
					"session", name, "agent_id", agentID, "err", metaErr)
				continue
			}

			recPath := filepath.Join(sessionDir, recordingMarker)

			// read .recording.json to check agent ID
			data, err := os.ReadFile(recPath)
			if err != nil {
				continue // no active recording
			}

			var state struct {
				AdapterName    string     `json:"adapter_name"`
				AgentID        string     `json:"agent_id"`
				ParentPID      int        `json:"parent_pid,omitempty"`
				StoppedAt      *time.Time `json:"stopped_at,omitempty"`
				SourceRejected bool       `json:"source_rejected,omitempty"`
			}
			if jsonErr := json.Unmarshal(data, &state); jsonErr != nil {
				continue
			}
			if state.AgentID != agentID || state.SourceRejected {
				continue
			}
			// Cursor hook processes are transient and the desktop PID is shared
			// by many conversations. Ordinary detection applies its native-end
			// or inactivity policy; a process exit cannot end a Cursor recording.
			if state.AdapterName == "cursor" && state.StoppedAt == nil {
				continue
			}

			// cross-check heartbeat PID against recording's ParentPID to avoid
			// misclassifying live sessions whose heartbeat recorded a short-lived shell PID
			if state.StoppedAt == nil {
				if state.ParentPID > 0 && state.ParentPID != heartbeatPID {
					if isPIDAlive(state.ParentPID) {
						h.logger.Debug("skipping live session (ParentPID alive, heartbeat PID mismatch)",
							"session", name, "agent_id", agentID,
							"parent_pid", state.ParentPID, "heartbeat_pid", heartbeatPID,
						)
						continue
					}
				} else if state.ParentPID == 0 && heartbeatPID > 0 {
					// rollout compat: old recordings missing parent_pid —
					// fall back to checking the heartbeat PID itself
					if isPIDAlive(heartbeatPID) {
						h.logger.Debug("skipping live session (parent_pid missing, heartbeat PID alive)",
							"session", name, "agent_id", agentID,
							"heartbeat_pid", heartbeatPID,
						)
						continue
					}
				}
			}

			// Never treat a LIVE draft placeholder as an orphan to recover
			// (ADR-029) — but `draft: true` only means "was live when last
			// written", so an abandoned draft must still be reclaimable (#966).
			// Placed below the cross-check above so the same PID evidence is
			// available here; reclaiming requires POSITIVE proof the owner is
			// gone (a recorded stop, or a PID that is no longer alive), never
			// the mere absence of proof it is running.
			//
			// This does not weaken the LFS-linkage guarantee: recovery into the
			// git-tracked ledger path is blocked separately below
			// (`sessionsDir != <ledger>/sessions`).
			if isDraft {
				ownerPID := state.ParentPID
				if ownerPID <= 0 {
					ownerPID = heartbeatPID
				}
				ownerGone := state.StoppedAt != nil || (ownerPID > 0 && !isPIDAlive(ownerPID))
				if !ownerGone {
					h.logger.Debug("skipping draft placeholder with no proof of abandonment",
						"session", name, "agent_id", agentID, "owner_pid", ownerPID,
					)
					continue
				}
				h.logger.Info("draft session's recording process is gone, reclaiming as orphan",
					"session", name, "agent_id", agentID, "owner_pid", ownerPID,
				)
			}

			// check if already fully finalized
			rawPath := filepath.Join(sessionDir, artifactRaw)
			hasRaw := false
			if _, statErr := os.Stat(rawPath); statErr == nil {
				if lfs.IsPointerFile(rawPath) {
					continue
				}
				hasRaw = true
			}

			if sessionsDir != filepath.Join(ledgerPath, "sessions") {
				recoverErr := fileutil.WithFileLockTimeout(context.Background(), rawPath, h.captureLockWait, func() error {
					var err error
					hasRaw, err = recoverRawFromSessionFile(h.logger, recPath, sessionDir, rawPath, h.projectRoot)
					if err != nil {
						return err
					}
					// The recording's mode outlives .recording.json only as a hold;
					// without one, keep the marker and retry on a later pass.
					if err := holdIfRecordedManual(sessionDir); err != nil {
						return err
					}
					return h.clearStaleRecording(sessionDir, recPath, ledgerPath, manual)
				})
				if recoverErr != nil {
					h.warnOnce("orphan-recovery-deferred", name,
						"orphaned recording recovery deferred", "session", name, "err", recoverErr)
					continue
				}
			} else if owed, owedErr := owesFinalDrain(recPath); owed || owedErr != nil {
				// no recovery writes into the ledger path, so nothing here can
				// drain the tail it owes: keep the marker, never drop the tail;
				// one that cannot be read to tell is kept the same way
				h.warnOnce("owed-tail-kept", name, "stale recording owes its transcript's tail a read, or cannot be read to tell; keeping its marker", "session", name, "unreadable", owedErr != nil)
				continue
			} else if err := os.Remove(recPath); err != nil {
				h.logger.Warn("failed to remove orphaned recording marker", "session", name, "err", err)
				continue
			}
			if !hasRaw {
				if session.ClassifyRawFile(rawPath) == session.RawHeaderOnly {
					h.logger.Debug("orphaned recording ended without captured entries", "session", name, "agent_id", agentID, "reason", "header_only")
					continue
				}
				h.logger.Warn("orphaned recording unrecoverable for agent",
					"session", name, "agent_id", agentID,
				)
				continue
			}

			// clear the recording marker so finalization can proceed
			h.logger.Info("clearing orphaned recording for agent exit finalization",
				"session", name, "agent_id", agentID,
			)

			// held on this machine: recovered locally, never finalized, and so
			// is an unpublished session while publishing is manual (GH #1093),
			// and one deleted on SageOx whose hold marker never got written (C3)
			if session.IsHeldInLedger(ledgerPath, name) || deletedOnServerAnywhere(sessionDir, ledgerPath) ||
				(manual && h.holdIfUnpublished(sessionDir, ledgerPath, true)) {
				continue
			}

			if !session.HasSubstantiveEntries(rawPath) {
				continue
			}

			missing := missingArtifacts(sessionDir)
			if len(missing) == 0 {
				continue
			}

			dedupKey := sessionFinalizeType + ":" + name
			if seen[dedupKey] {
				continue
			}
			seen[dedupKey] = true

			items = append(items, &WorkItem{
				Type:     sessionFinalizeType,
				Priority: sessionFinalizePriority,
				DedupKey: dedupKey,
				Payload: &SessionFinalizePayload{
					SessionDir: sessionDir,
					RawPath:    rawPath,
					Missing:    missing,
					LedgerPath: ledgerPath,
				},
			})
		}
	}

	if len(items) > 0 {
		h.logger.Info("detected orphaned sessions for agent", "agent_id", agentID, "count", len(items))
	}
	return items
}

// BuildPrompt reads the raw session and constructs a summarization prompt.
// For UploadOnly items, returns a SkipLLM request — no prompt needed.
func (h *SessionFinalizeHandler) BuildPrompt(item *WorkItem) (RunRequest, error) {
	payload, err := extractPayload(item)
	if err != nil {
		return RunRequest{}, err
	}

	payload.llmPaused = false

	// Quarantined for ownership review: do not spend an LLM run on it. ProcessResult
	// drops the item.
	if sessionQuarantined(payload.SessionDir) {
		return RunRequest{SkipLLM: true}, nil
	}

	// Held on this machine, or not yet published while publishing is manual:
	// no LLM run, and ProcessResult drops it. Covers IPC-queued items, holds
	// placed after the scan, and a switch to manual since then (GH #1093).
	if h.keepLocal(payload) {
		return RunRequest{SkipLLM: true}, nil
	}

	if err := h.usePublishedTranscript(payload); err != nil {
		return RunRequest{}, err
	}

	if payload.UploadOnly {
		return RunRequest{SkipLLM: true}, nil
	}

	// Same check ProcessResult makes, made before the LLM rather than after
	// it: the work may have landed, or the folder become a read-only
	// download, since Detect. ProcessResult sees the same answer and returns.
	if h.workNoLongerNeeded(payload.SessionDir, payload.LedgerPath) {
		return RunRequest{SkipLLM: true}, nil
	}

	// No conversation to summarize: settle the session without the LLM.
	if isEmptyLedgerTranscript(payload.SessionDir, payload.RawPath, payload.LedgerPath) {
		payload.emptyTranscript = true
		sessionName := filepath.Base(payload.SessionDir)
		h.logger.Info("session has no conversation, settling without LLM", "session", sessionName)
		if h.telemetry != nil {
			h.telemetry.Record("summarization_skipped", map[string]any{
				"session_hash": sessionsummary.SessionHash(sessionName),
				"reason":       emptyTranscriptReason,
				"entry_count":  0,
				"skip_kind":    "empty_transcript",
			})
		}
		return RunRequest{SkipLLM: true}, nil
	}

	stored, err := session.ReadSessionFromPath(payload.RawPath)
	if err != nil {
		return RunRequest{}, fmt.Errorf("read session %s: %w", payload.RawPath, err)
	}

	// validate session data quality
	if warnings := validateStoredEntries(stored.Entries, h.logger); len(warnings) > 0 {
		h.logger.Warn("session data quality issues detected",
			"session", filepath.Base(payload.SessionDir),
			"issues", len(warnings),
		)
	}

	// cache for ProcessResult to avoid re-reading
	payload.storedSession = stored

	entries := sessionsummary.EntriesFromRaw(stored.Entries)

	// Pre-LLM low-value short-circuit. Sessions whose entries are too thin
	// for a meaningful LLM-generated summary (very few entries, no
	// assistant response, near-empty user content) get a deterministic
	// stub built from user prompts — no claude -p invocation, no input
	// prompt-guidelines tokens, no Haiku call. The stub's QualityScore
	// is set low so the existing quality gate routes it to discard and
	// it never reaches the team ledger. Saves the entire LLM round-trip
	// on the long tail of exploratory pings that quality-gate to discard
	// anyway.
	//
	// Implementation: when MaybeBuildSkipSummary returns ok=true, we
	// stash the stub on the payload and signal SkipLLM=true so the
	// manager skips runner.Run() entirely. ProcessResult then detects
	// payload.prefilterSummary and uses it directly. See:
	//   - pkg/sessionsummary/prefilter.go for heuristics + thresholds
	//   - ProcessResult above for the consumption path
	if skip, ok := sessionsummary.MaybeBuildSkipSummary(entries); ok {
		payload.prefilterSummary = skip
		sessionName := filepath.Base(payload.SessionDir)
		h.logger.Info("session_finalize prefilter triggered, will skip LLM",
			"session", sessionName,
			"entry_count", len(entries),
			"reason", skip.ScoreReason,
		)

		// Emit a `summarization_skipped` event so dashboards can count
		// prefilter skips directly instead of inferring them from missing
		// `summarization` events. Absent events are ambiguous (telemetry
		// off, daemon restart, network drop) — an explicit marker is the
		// only reliable signal for a per-window prefilter-skip rate.
		//
		// Privacy: scalars + categoricals only, plus the session_hash
		// correlator (sha256 of the session name; see SessionHash). The
		// `reason` field carries the prefilter's structured ScoreReason
		// which names the heuristic that fired ("fewer than N entries",
		// "no assistant response", "user content under N chars") — no
		// content, no paths, no quoted prompt text.
		if h.telemetry != nil {
			userPromptCount := 0
			for _, e := range entries {
				if e.Type == sessionsummary.EntryTypeUser {
					userPromptCount++
				}
			}
			h.telemetry.Record("summarization_skipped", map[string]any{
				"session_hash":      sessionsummary.SessionHash(sessionName),
				"reason":            skip.ScoreReason,
				"entry_count":       len(entries),
				"user_prompt_count": userPromptCount,
				// skip_kind segments deterministic-prefilter skips (this path)
				// from LLM-judged skips (when the LLM emits quality_category=skip
				// from the summarization call itself). Lets dashboards measure
				// each rate independently and alert if either drifts.
				"skip_kind": "deterministic",
			})
		}

		return RunRequest{SkipLLM: true}, nil
	}

	// A quota or auth exit is global, so while the pause is active no session
	// may spawn the agent. ProcessResult drops the item; a later scan re-offers it.
	if reason, paused := h.summarizationPaused(); paused {
		payload.llmPaused = true
		if reason == failureReasonAuthRequired {
			h.logger.Debug("summarization paused, skipping session until claude login is retried",
				"session", filepath.Base(payload.SessionDir))
		} else {
			h.logger.Debug("summarization paused, skipping session until quota resets",
				"session", filepath.Base(payload.SessionDir))
		}
		return RunRequest{SkipLLM: true}, nil
	}

	// Daemon spawns a cold-start coding agent subprocess for summarization.
	// The subprocess cannot reliably read files via tool calls — empirically,
	// 96% of sessions fail when the prompt says "Read the file at <path>".
	// Embed the session content directly in the prompt instead.
	prompt := sessionsummary.BuildInlineSummaryPrompt(entries)

	// The transcript holds whatever the session read, prompt injection
	// included, and the summary needs no tools. No WorkDir: the worker runs
	// in an empty directory, never the Ledger, whose project config a CLI
	// too old to isolate would load.
	isolated, ifSupported := summaryWorkerIsolation(h.projectRoot)
	return RunRequest{
		Prompt:             prompt,
		Model:              sessionsummary.DefaultSummaryModel(),
		Isolated:           isolated,
		IsolateIfSupported: ifSupported,
	}, nil
}

// ProcessResult writes the LLM output and generates deterministic artifacts.
//
// NOTE: this method performs git add/commit/push from the daemon, which is an
// intentional exception to the Daemon-CLI Git Operations Split documented in
// CLAUDE.md. Session finalization writes to unique, timestamped session paths
// with near-zero conflict risk, and must run asynchronously (no CLI available).
// If this architecture is rejected, the alternative is an IPC endpoint that
// delegates writes back to the CLI.
//
// Content files are uploaded to LFS (when projectRoot is set) before git commit.
// LFS upload is best-effort: on failure, content is committed as regular git
// blobs as a fallback to avoid losing the session.
func (h *SessionFinalizeHandler) ProcessResult(item *WorkItem, result *RunResult) error {
	payload, err := extractPayload(item)
	if err != nil {
		return err
	}

	// Every way into this handler (the periodic scan, an agent's own orphan
	// sweep, a caller's IPC request) ends here, so this is the one place that
	// keeps a quarantined recording's transcript out of the Ledger. Dropped, not
	// failed: retrying cannot change the answer, only a coworker's release can.
	if sessionQuarantined(payload.SessionDir) {
		h.logger.Info("session finalize dropped: recording is quarantined for ownership review",
			"session", filepath.Base(payload.SessionDir))
		return nil
	}

	// Held on this machine, or not yet published while publishing is manual:
	// dropped before any LFS upload, commit, or discard. Only 'ox session
	// upload' publishes it (GH #1093).
	if h.keepLocal(payload) {
		h.logger.Info("session finalize dropped: session is held on this machine",
			"session", filepath.Base(payload.SessionDir))
		return nil
	}

	payload.omitTraces = false
	payload.keepUnpublishedTraces = false

	// Nothing below can reach git while the ledger index holds unmerged entries,
	// but LFS upload comes first. Refuse before it: a wedged ledger once caused
	// ~1,000 pointless LFS re-uploads of the same session blobs in 29 hours.
	if err := h.checkLedgerResolved(payload.LedgerPath); err != nil {
		return err
	}

	if payload.UploadOnly {
		return h.processUploadOnly(payload)
	}

	// Re-verify the precondition at processing time.
	//
	// The Detect() snapshot is taken on a periodic timer; ProcessResult runs
	// asynchronously, sometimes 30+ seconds later. In that window another
	// path (CLI `ox session regenerate`, `ox session push-summary`, or a
	// concurrent finalize) may have already produced the missing artifacts.
	// Without re-verification, the daemon races and overwrites a freshly-
	// produced good summary with whatever its LLM call returned (often a
	// permission-prompt narration that fails validation, persisting a
	// failure-marker stub on the ledger).
	//
	// Observed 2026-04-25 Phase 2: 31 of 71 freshly regen'd summaries got
	// clobbered ~30s after the regen commits. Filed as bd ox-91sl.
	sessionName := filepath.Base(payload.SessionDir)
	if h.workNoLongerNeeded(payload.SessionDir, payload.LedgerPath) {
		h.logger.Info("session no longer needs finalization, skipping (work landed via another path)",
			"session", sessionName,
		)
		return nil
	}

	llmOutput := result.Output

	var summaryResp *session.SummarizeResponse
	// scored gates whether EvaluateQuality runs against summaryResp.QualityScore.
	// True when the score is meaningful — i.e. a real LLM evaluation OR the
	// deterministic prefilter (which intentionally scores low to route to
	// discard). Fallback stubs from validation failures stay scored=false
	// so the quality gate doesn't double-penalize them.
	scored := true

	// Prefilter short-circuit. BuildPrompt called
	// sessionsummary.MaybeBuildSkipSummary and decided this session was too
	// thin for a meaningful LLM-generated summary. The synthesized stub it
	// produced (echoing user prompts with quality_score 0.05, status OK) is
	// what we use here directly — no LLM call happened, so result.Output is
	// empty and the parse/validate pipeline below would only fail.
	//
	// Why injection at this point: artifact writing, LFS upload, git commit,
	// and quality gating below this block are identical regardless of how
	// summaryResp got populated. Wrapping the LLM-output handling in
	// `if payload.prefilterSummary == nil { ... }` is the smallest invasive
	// change that re-uses every downstream step.
	//
	// scored=true so EvaluateQuality runs and routes the 0.05 score to
	// QualityDiscard (default discard threshold 0.1). Skipping the LLM AND
	// uploading the stub would defeat the entire optimization.
	//
	// See pkg/sessionsummary/prefilter.go for the heuristics and rationale.
	if payload.emptyTranscript {
		// Nothing was scored, so the quality gate routes this to upload. The
		// discard route would delete the download and leave the Ledger entry
		// in its failed state.
		summaryResp = emptyTranscriptSummary()
		scored = false
	} else if payload.prefilterSummary != nil {
		summaryResp = payload.prefilterSummary
		scored = true
		h.logger.Info("session prefilter skipped LLM summarization",
			"session", filepath.Base(payload.SessionDir),
			"reason", summaryResp.ScoreReason,
			"quality_score", summaryResp.QualityScore,
		)
	} else {
		// BuildPrompt skipped the agent for the quota pause; nothing to parse.
		if payload.llmPaused {
			return nil
		}

		// non-zero exit = summarization failed; don't trust the output at all.
		if result.ExitCode != 0 {
			reason := classifyAgentFailure(llmOutput)
			h.logger.Warn("summarization agent exited with error, discarding output",
				"session", filepath.Base(payload.SessionDir),
				"exit_code", result.ExitCode,
				"reason", reason,
				"output_len", len(llmOutput),
				"output", failureDetail("", llmOutput),
			)
			if reason == failureReasonQuotaExhausted || reason == failureReasonAuthRequired {
				h.pauseSummarization(reason, llmOutput)
			}
			return nil
		}

		// parse LLM output into SummarizeResponse. Track whether we produced a real
		// summary or a fallback stub so the quality gate only runs on real scores
		// — a fallback with QualityScore=0 must NOT flow through EvaluateQuality
		// and get discarded, otherwise transient LLM failures lose sessions (#525).
		parsed, parseErr := sessionsummary.ParseSummaryJSON(llmOutput)
		if parseErr != nil {
			preview := llmOutput
			if len(preview) > 200 {
				preview = preview[:200]
			}
			h.logger.Warn("LLM output not parsable as summary JSON, using fallback stub",
				"err", parseErr,
				"output_len", len(llmOutput),
				"output_preview", preview,
			)
			// Failure stub — see ox-qqka. User-visible Title and Summary
			// stay empty so the UI never displays the diagnostic as if it
			// were the session's title. The ops-facing message moves into
			// ValidationError; SummaryStatus communicates the lifecycle
			// state explicitly so consumers don't have to sniff sentinel
			// strings. ScoreReason still carries the diagnostic for
			// existing log-based tooling.
			summaryResp = &session.SummarizeResponse{
				QualityScore:    0.0,
				ScoreReason:     "unparsable LLM output",
				SummaryStatus:   sessionsummary.SummaryStatusFailedValidation,
				ValidationError: fmt.Sprintf("LLM output was not valid JSON: %v", parseErr),
			}
			scored = false
		} else {
			summaryResp = parsed
			// SummaryStatus and ValidationError are daemon-owned lifecycle
			// fields. The model could echo stale values in its output (a
			// previous failed_validation status, a leftover diagnostic, or
			// adversarial input). Discard whatever the parse step picked
			// up — the validator pipeline below is the only authority on
			// these fields. Stamp OK only if all subsequent validators pass
			// (see the `if scored` block after richness validation).
			summaryResp.SummaryStatus = ""
			summaryResp.ValidationError = ""
		}

		// validate summary content for agent meta-output contamination.
		// On failure we REPLACE the parsed response with a stub — not merely
		// flip a flag — because downstream code writes summary.json /
		// summary.md and uploads to the ledger. If we kept the original
		// invalid summary in summaryResp, its contaminated text would leak
		// onto the ledger as the teammate-visible artifact even though the
		// quality score reported it as failed.
		if valErr := sessionsummary.ValidateSummaryContent(summaryResp); valErr != nil {
			h.logger.Warn("summary content validation failed, using fallback stub",
				"session", filepath.Base(payload.SessionDir),
				"error", valErr,
			)
			// Failure stub — see ox-qqka. Critical: leave Title and Summary
			// empty. Pre-fix, the validator's diagnostic was assigned to
			// Summary and propagated through writeMetaAndUploadLFS into
			// meta.json.summary, where the api-go list handler returned it
			// and the web UI rendered it as the session row title. 14
			// sessions on the SageOx Internal ledger were affected.
			// ValidationError carries the diagnostic for ops; SummaryStatus
			// signals the lifecycle state structurally.
			summaryResp = &session.SummarizeResponse{
				QualityScore:    0.0,
				ScoreReason:     fmt.Sprintf("content validation failed: %v", valErr),
				SummaryStatus:   sessionsummary.SummaryStatusFailedValidation,
				ValidationError: fmt.Sprintf("content validation failed: %v", valErr),
			}
			scored = false
		}

		// Enforce richness schema on non-trivial sessions. The prompt asks for
		// key_actions / aha_moments; rejecting summaries that omit them is
		// essentially free — output tokens are negligible vs. the input tokens
		// already paid to ingest the session. Anti-entropy path mirrors the
		// CLI push-summary path (cmd/ox/session_push_summary.go).
		//
		// Same replace-don't-just-flag pattern as content validation above: a
		// thin summary whose title / key_actions are missing must not survive
		// on the ledger as the visible artifact for teammates.
		entryCount := 0
		if payload.storedSession != nil {
			entryCount = len(payload.storedSession.Entries)
		}
		if scored {
			if richErr := sessionsummary.ValidateSummaryRichness(summaryResp, entryCount); richErr != nil {
				h.logger.Warn("summary richness validation failed, replacing with fallback stub",
					"session", filepath.Base(payload.SessionDir),
					"entry_count", entryCount,
					"error", richErr,
				)
				// Same shape as the content-validation failure above (ox-qqka):
				// no diagnostic in user-visible fields; ValidationError carries
				// the ops-facing reason; SummaryStatus signals the lifecycle.
				summaryResp = &session.SummarizeResponse{
					QualityScore:    0.0,
					ScoreReason:     fmt.Sprintf("richness validation failed: %v", richErr),
					SummaryStatus:   sessionsummary.SummaryStatusFailedValidation,
					ValidationError: fmt.Sprintf("richness validation failed: %v", richErr),
				}
				scored = false
			}
		}

		// sessionName already computed above for the workNoLongerNeeded check.

		// Optional LLM-as-judge quality scoring. Runs only when
		// OX_SUMMARY_JUDGE=on is set AND a judge completer is configured on
		// the handler. Diagnostic-only: writes the judge's verdict to the
		// ledger cache at .sageox/cache/summary-judge/<session>.json and
		// logs the path. Failures are swallowed — never block finalization
		// on a judgment run.
		if scored {
			// All validators (parse + content + richness) passed. Daemon
			// is the sole authority on lifecycle metadata — stamp OK and
			// ensure no stale ValidationError leaked through from earlier
			// states or from the parsed model output.
			summaryResp.SummaryStatus = sessionsummary.SummaryStatusOK
			summaryResp.ValidationError = ""
			h.maybeRunJudge(sessionName, payload.LedgerPath, summaryResp)
		}

	} // end of else — LLM-output handling. Prefilter path skips here directly.

	// LLM-judged skip event. When the LLM ran (delegated path) and itself
	// returned QualityCategory == "skip", emit summarization_skipped with
	// skip_kind=llm_judged. The deterministic prefilter emits the same
	// event from BuildPrompt with skip_kind=deterministic. Dashboards
	// segment by skip_kind to monitor each path independently — a
	// regression in either (LLM over-skipping, prefilter under-firing)
	// surfaces as a divergence in those two rates.
	//
	// We don't emit on the prefilter path here because BuildPrompt
	// already did — payload.prefilterSummary != nil means the
	// deterministic event fired earlier in the lifecycle.
	if h.telemetry != nil &&
		payload.prefilterSummary == nil &&
		sessionsummary.IsSkipCategory(summaryResp) {

		entryCount := 0
		if payload.storedSession != nil {
			entryCount = len(payload.storedSession.Entries)
		}
		h.telemetry.Record("summarization_skipped", map[string]any{
			"session_hash": sessionsummary.SessionHash(sessionName),
			"reason":       summaryResp.ScoreReason,
			"entry_count":  entryCount,
			"skip_kind":    "llm_judged",
		})
	}

	// Disposition routing.
	//
	// Three-way precedence:
	//   1. QualityCategory (canonical, categorical) — used when present.
	//      Maps cleanly to QualityDiscard/Upload via
	//      EvaluateQualityCategory. This is how new summaries flow.
	//   2. QualityScore (legacy numeric) — used when category is absent
	//      and the summary was scored. Reads existing summary.json files
	//      written before categorical scoring shipped.
	//   3. Unscored fallback (validation failure stubs) — default to
	//      upload so teammates/doctor see the stub and can act on it.
	//      Only real LLM-scored summaries are gated by thresholds.
	var disposition session.QualityDisposition
	switch {
	case summaryResp.QualityCategory != "":
		disposition = session.EvaluateQualityCategory(summaryResp.QualityCategory)
	case scored:
		disposition = session.EvaluateQuality(summaryResp.QualityScore, h.qualityDiscardThreshold)
	default:
		disposition = session.QualityUpload
	}
	// before the discard below prunes the folder, which holds the live stream
	h.recordLiveVerdict(payload, liveVerdict(summaryResp, scored, disposition))
	// again after the verdict: its repeated close can hear that the session was
	// deleted on SageOx, which holds it here
	if sessionHeldLocally(payload) {
		h.logger.Info("session finalize dropped: session is held on this machine", "session", sessionName)
		return nil
	}

	if disposition == session.QualityDiscard {
		if isGitTrackedLedgerSession(payload.SessionDir, payload.LedgerPath) {
			// The session already lives in the ledger's git-tracked
			// sessions/ tree — discard-by-deletion is broken both ways
			// there: an uncommitted deletion is resurrected by the next
			// pull/checkout (so anti-entropy re-detects it forever), and
			// an auto-committed deletion would erase teammates' shared
			// session history. Finalize it in place instead: keep the
			// content, write the skip summary and a clean meta.json
			// (SummaryStatus=ok) so every machine stops re-detecting it.
			if strings.TrimSpace(summaryResp.Title) == "" {
				summaryResp.Title = "Brief session" // same default as the prefilter
			}
			h.logger.Info("skip-quality session already on ledger, finalizing in place",
				"session", sessionName,
				"quality_category", summaryResp.QualityCategory,
				"reason", summaryResp.ScoreReason,
			)
			disposition = session.QualityUpload
		} else {
			h.logger.Info("session below discard threshold, removing",
				"session", sessionName,
				"quality_score", summaryResp.QualityScore,
				"threshold", h.qualityDiscardThreshold,
				"reason", summaryResp.ScoreReason,
			)
			PruneSessionCache(h.logger, payload.SessionDir)
			return nil
		}
	}

	// use cached session from BuildPrompt, fall back to re-reading
	stored := payload.storedSession
	if stored == nil {
		var readErr error
		stored, readErr = session.ReadSessionFromPath(payload.RawPath)
		if readErr != nil {
			h.logger.Warn("could not read session for export", "err", readErr)
			return nil
		}
	}

	// generate all artifacts via shared path
	artifactPaths, artifactErr := session.WriteSessionArtifacts(payload.SessionDir, stored, summaryResp)
	if artifactErr != nil {
		h.logger.Warn("artifact generation failed", "err", artifactErr)
		h.logger.Warn("session recovery incomplete",
			"session", sessionName,
			"err", artifactErr,
		)
		return nil
	}

	// clear .needs-summary marker now that LLM artifacts have replaced stubs
	_ = session.ClearNeedsSummaryMarker(payload.SessionDir)

	h.logger.Info("wrote session artifacts",
		"summary_md", artifactPaths.SummaryMD,
		"summary_json", artifactPaths.SummaryJSON,
		"session_md", artifactPaths.SessionMD,
		"quality_score", summaryResp.QualityScore,
		"input_tokens", result.TokensIn,
		"output_tokens", result.TokensOut,
		"model", result.ModelUsed,
		"duration_ms", result.Duration.Milliseconds(),
	)

	// Emit the cost-shape telemetry event. Privacy-by-design: only scalar
	// numeric + categorical fields. Never include session content, repo
	// paths, file paths, model output text, or anything derived from
	// the user's conversation. Validators that aggregate this server-side
	// rely on this guarantee.
	if !payload.emptyTranscript {
		h.emitSummarizationTelemetry(sessionName, "delegated", result, summaryResp, scored)
	}

	// Persist metadata and confirm LFS uploads before staging pointer files.
	// Keep the cache recoverable if metadata or upload preparation fails.
	fileRefs, err := h.writeMetaAndUploadLFS(payload, stored, summaryResp)
	if err != nil {
		h.logger.Warn("session finalize deferred until metadata and uploads are ready", "session", sessionName, "err", err)
		return nil
	}

	pushed, pushErr := h.gitCommitAndPush(payload, fileRefs, nil)
	if pushed {
		h.announceUploaded(payload)
	}

	// A push that fails for an ordinary reason leaves the session in the cache,
	// where detection re-queues it as upload-only. But a ledger-wide blocker will
	// refuse every later session the same way, so surface it for the manager to
	// pause the work type instead of repeating the summarize-then-fail cycle.
	if isLedgerWideBlocker(pushErr) || errors.Is(pushErr, session.ErrLedgerSessionOverwrite) {
		return pushErr
	}
	if !pushed {
		return nil
	}

	h.logger.Info("session recovered via anti-entropy",
		"session", sessionName,
		"quality_score", summaryResp.QualityScore,
		"artifacts_generated", len(requiredArtifacts),
	)
	return nil
}

// allowJudgedEvidence resolves attribution.allow_judged_evidence for the
// handler's project (project config over user config, default false). With no
// project root, or an unreadable config, judged evidence stays excluded.
func (h *SessionFinalizeHandler) allowJudgedEvidence() bool {
	var projAttr, userAttr *config.Attribution
	if h.projectRoot != "" {
		if projCfg, err := config.LoadProjectConfig(h.projectRoot); err == nil && projCfg != nil {
			projAttr = projCfg.Attribution
		}
	}
	if userCfg, err := config.LoadUserConfig(); err == nil && userCfg != nil {
		userAttr = userCfg.Attribution
	}
	return config.MergeAttribution(projAttr, userAttr).AllowJudgedEvidence
}

// writeMetaAndUploadLFS persists metadata and confirms LFS uploads before any
// session artifacts are staged. Failed uploads leave local content for retry;
// automatic finalization never changes an LFS artifact to Git storage.
func (h *SessionFinalizeHandler) writeMetaAndUploadLFS(payload *SessionFinalizePayload, stored *session.StoredSession, summaryResp *session.SummarizeResponse) (map[string]lfs.FileRef, error) {
	sessionName := filepath.Base(payload.SessionDir)
	traceCache, traceMeta := h.prepareTraces(payload, stored)

	// extract identity from raw.jsonl header
	var agentID, agentType, username string
	var createdAt time.Time
	if stored.Meta != nil {
		agentID = stored.Meta.AgentID
		agentType = stored.Meta.AgentType
		username = stored.Meta.Username
		createdAt = stored.Meta.CreatedAt
	}
	if agentID == "" {
		// parse from session name: YYYY-MM-DDTHH-MM-username-AgentID
		parts := strings.Split(sessionName, "-")
		if len(parts) >= 2 {
			agentID = parts[len(parts)-1]
		}
	}

	// User-visible fields — meta.Summary and meta.Title — must mirror
	// summaryResp.Summary and summaryResp.Title verbatim, INCLUDING when
	// they are empty. Pre-ox-qqka this code copied the validator-error
	// stub into meta.Summary; post-fix, an empty summaryResp.Summary
	// stays empty here and the writer's invariant guard (ValidateUserVisible)
	// rejects any future regression that tries to put a leaky string in.
	//
	// SessionID: if a meta.json already exists on disk (e.g., the CLI
	// stamped one at session start and the daemon is recovering a partial
	// finalize), preserve it. Else reuse the start-minted ID from the
	// raw.jsonl header (the crash-safe carrier — .recording.json is gone
	// by finalize time). Only stamp a fresh ses_<UUIDv7> for legacy raws
	// with neither. Non-NotExist read errors are fatal — see
	// PreservedSessionID doc.
	preservedSessionID, err := lfs.PreservedSessionID(payload.SessionDir)
	if err != nil {
		// fatal: caller must abort the entire finalize flow rather than
		// stage/commit a session whose existing SessionID we couldn't
		// read.
		return nil, fmt.Errorf("preserve existing SessionID for %s: %w", sessionName, err)
	}
	// A draft placeholder superseded by stageSessionInLedger held the id before
	// it was purged. It outranks nothing that is already here — this only fills
	// the gap where the staged dir carries no id of its own.
	if preservedSessionID == "" && payload.PreservedSessionID != "" {
		preservedSessionID = payload.PreservedSessionID
	}
	// start-minted ID carried in the raw.jsonl header so conversation URLs
	// circulated during the live session (commit trailers, PR bodies) keep
	// resolving after a daemon-side finalize
	headerID := ""
	if stored.Meta != nil {
		headerID = stored.Meta.SessionID
	}
	sessionIDForMeta := session.ResolveOrMintSessionID(preservedSessionID, headerID)

	// Failure-stub retry cap. Pre-fix, the daemon would re-finalize a
	// session on every anti-entropy cycle whenever its title was empty,
	// burning tokens forever on a structurally-broken raw.jsonl or a
	// model that consistently can't summarize this session. Now: count
	// how many failure stubs we've produced, and after MaxSummaryAttempts
	// flip to "unrecoverable" so the work-no-longer-needed gate stops
	// the loop. A successful run (any non-stub status) resets the
	// counter via the else branch below.
	// sageox contribution score from the cache file (matches the synchronous
	// path). Read before the mutation so the closure stays side-effect free,
	// and clean up after so a stale score can't leak into a future session.
	var score *session.ScoreFile
	if agentID != "" {
		score, _ = session.ReadSageoxScore(agentID)
	}

	// Context-use rollup inputs. The trace is read from the directory that
	// holds the REAL raw.jsonl bytes (payload.RawPath: the ledger cache or the
	// local recording dir) — never from a ledger path whose artifacts may
	// already be LFS pointer stubs; ContextUseRollupFromDir refuses a stub.
	// Resolved before the mutation so the closure stays side-effect free.
	traceDir := filepath.Dir(payload.RawPath)
	allowJudged := h.allowJudgedEvidence()

	// Write meta.json as a locked READ-MODIFY-WRITE, touching only the
	// fields this path owns.
	//
	// Until GH #710 this rebuilt meta.json from a fresh builder, which
	// silently dropped every field the daemon does not set: repo_id, model,
	// user_id, redactions, produced_commits, produced_plans, linked_prs,
	// linked_issues, linkage_status and the whole stop_* group. That is not
	// merely a local loss — the ledger auto-resolves sessions/ conflicts to
	// the local side (internal/ledger/ledger.go), so the stripped copy wins
	// the next rebase and erases those fields from the shared history for
	// every teammate.
	var meta *lfs.SessionMeta
	if err := lfs.MutateSessionMeta(context.Background(), payload.SessionDir, func(current *lfs.SessionMeta) (*lfs.SessionMeta, error) {
		next := current
		fromLedger := false
		if next == nil || (next.SessionID == "" && headerID == "") {
			verified := ledgerMetaForDownload(h.rootContext(), payload, headerID)
			if next == nil {
				next = verified
				fromLedger = verified != nil
			} else {
				// A failed attempt already wrote cache metadata. Keep its
				// retry counters and the verified legacy recording's implicit ID.
				fromLedger = verified != nil && verified.SessionID == ""
			}
		}
		if next == nil {
			// no meta.json yet — seed one; there is nothing to preserve.
			next = lfs.NewSessionMeta(sessionName, username, agentID, agentType, createdAt).Build()
		}

		// Failure-stub retry cap. Pre-fix, the daemon would re-finalize a
		// session on every anti-entropy cycle whenever its title was empty,
		// burning tokens forever on a structurally-broken raw.jsonl or a
		// model that consistently can't summarize this session. Now: count
		// how many failure stubs we've produced, and after MaxSummaryAttempts
		// flip to "unrecoverable" so the work-no-longer-needed gate stops
		// the loop.
		//
		// Counted from `current` INSIDE the lock. Reading it from a separate
		// unlocked ReadSessionMeta (as this used to) races a concurrent
		// writer and can silently drop a bump, re-arming the loop.
		statusToWrite := summaryResp.SummaryStatus
		attempts := next.SummaryAttempts
		if statusToWrite == sessionsummary.SummaryStatusFailedValidation {
			attempts++
			if attempts >= lfs.MaxSummaryAttempts {
				h.logger.Warn("session summary unrecoverable after max attempts; will not retry",
					"session", sessionName,
					"attempts", attempts,
					"max", lfs.MaxSummaryAttempts,
					"last_error", summaryResp.ValidationError,
				)
				statusToWrite = sessionsummary.SummaryStatusUnrecoverable
			}
		} else {
			// success or non-failure shape — clear the counter so a future
			// anti-entropy pass after a regression won't inherit a stale
			// retry budget.
			attempts = 0
		}

		// identity — safe to (re)assert; these describe the recording itself.
		// A download of a session already in the Ledger keeps the Ledger's
		// identity as stored: the header may lack these fields, and a legacy
		// session's id is derived, never backfilled. Re-deriving would 404
		// /c/ links already shared.
		if !fromLedger {
			next.SessionName = sessionName
			next.Username = username
			next.AgentID = agentID
			next.AgentType = agentType
			next.SessionID = sessionIDForMeta
		}
		if stored.Meta != nil && stored.Meta.ContinuedFromSessionID != "" {
			next.ContinuedFromSessionID = stored.Meta.ContinuedFromSessionID
		}

		// native session ids + stop time. The header is the carrier for both
		// once .recording.json is gone (SessionEnd / clear hooks and the
		// orphan sweep stamp it before clearing); a still-present state file
		// (IPC finalize racing the hook's clear) is read as well. Preserve-if-
		// present: a value a CLI door already wrote is never overwritten with
		// a weaker estimate, and stopped_at is always resolved so no finalized
		// session leaves here without one.
		nativeSessions, stoppedAt := recordingCarrierFields(payload.SessionDir, stored)
		if len(next.NativeSessions) == 0 && len(nativeSessions) > 0 {
			next.NativeSessions = nativeSessions
		}
		if next.StoppedAt == nil {
			resolved := session.ResolveStoppedAt(stoppedAt, payload.RawPath, time.Now())
			next.StoppedAt = &resolved
		}

		// Clear the draft placeholder markers (ADR-029). MANDATORY on this
		// path, not defensive: `next := current` above deliberately preserves
		// every field the daemon does not own, which is correct for
		// redactions / produced_commits / linkage but would carry draft=true
		// straight through finalization. The result would be a fully
		// finalized session that every consumer keeps treating as
		// provisional — doctor refuses to repair it, abort offers to delete
		// it, and the writer-side draft invariant then rejects this very
		// write because a finalized meta has a populated Files manifest.
		next.ClearDraft()

		// Daemon-owned summary fields, assigned UNCONDITIONALLY. Writing ""
		// on a successful run is the intended clear; applying
		// preserve-if-empty here would make a past failure permanently
		// sticky, which is the opposite bug.
		next.Title = summaryResp.Title
		next.Summary = summaryResp.Summary
		next.EntryCount = len(stored.Entries)
		next.SummaryStatus = statusToWrite
		next.ValidationError = summaryResp.ValidationError
		next.SummaryAttempts = attempts

		// StopReason is preserve-if-set: "recovered" is our fallback for a
		// session nobody stopped cleanly. If the CLI already recorded a real
		// terminal reason (plus stop_detail / stop_source / stop_pattern_id /
		// stop_resets_at), overwriting it destroys that record.
		if next.StopReason == "" {
			next.StopReason = session.StopReasonRecovered
		}

		if score != nil {
			s := score.Score
			next.SageoxScore = &s
			next.SageoxScoreCategory = string(score.Category)
			next.SageoxScoreReason = score.Reason
			next.SageoxScoreSource = lfs.SageoxScoreSourceSelfReported
		}

		// Derived context-use rollup. Recomputed from the trace on every
		// finalize (deterministic); when the trace is gone or already a
		// pointer stub the rollup is nil and whatever a CLI door wrote stays.
		if rollup := lfs.ContextUseRollupFromDir(traceDir, len(next.ProducedCommits), allowJudged); rollup != nil {
			next.ContextUse = rollup
		}

		meta = next
		return next, nil
	}); err != nil {
		return nil, fmt.Errorf("write session metadata: %w", err)
	}

	if agentID != "" {
		_ = session.CleanupSageoxScore(agentID)
	}

	// Confirm LFS upload before allowing publication.
	if h.skipLFS || h.projectRoot == "" {
		return nil, nil
	}

	ep := endpoint.GetForProject(h.projectRoot)
	client, err := h.newLFSClient(h.rootContext(), payload.LedgerPath, ep)
	if err != nil {
		return nil, fmt.Errorf("create session LFS client: %w", err)
	}

	fileRefs, err := lfs.UploadSessionFilesContext(h.rootContext(), client, payload.SessionDir, h.logger)
	if err != nil {
		return nil, fmt.Errorf("upload session content: %w", err)
	}
	traceMeta = h.uploadPreparedTraces(payload, client, traceCache, traceMeta, fileRefs)

	// update meta.json with LFS file references under the shared advisory
	// flock. The CLI may concurrently register a git-stored artifact
	// (session_upload.go::backfillGitArtifactInMeta); without serialization,
	// whichever process writes second clobbers the other's mutation. See
	// ox-e1ot for the failure mode this prevents.
	if err := lfs.MutateSessionMeta(context.Background(), payload.SessionDir, func(current *lfs.SessionMeta) (*lfs.SessionMeta, error) {
		// Base on what is on disk NOW, not on the struct we built a moment
		// ago: a CLI writer may have mutated meta.json between the two
		// locks, and using our stale copy would silently revert them. Fall
		// back to our copy only when the file has gone missing. (Pre-#710
		// this always based on the freshly-built struct, which re-stripped
		// whatever the first write had just preserved.)
		base := current
		if base == nil {
			base = meta
		}
		// Same preserve-everything shape as the first mutation, so it needs the
		// same draft clear. Without it, a base that is still a draft on disk
		// gets a populated Files manifest — which validateDraftShape refuses,
		// so the write is rejected, the LFS refs are silently dropped, and the
		// content lands as raw git blobs with no pointer files.
		base.ClearDraft()
		base.Files = h.mergeFileRefs(base.Files, fileRefs, sessionName)
		if traceMeta != nil {
			base.Trace = traceMeta
		}
		return base, nil
	}); err != nil {
		return nil, fmt.Errorf("write uploaded session references: %w", err)
	}

	return fileRefs, nil
}

// isGitTrackedLedgerSession reports whether sessionDir is a session
// directory inside the ledger's git-tracked sessions/ tree — as opposed to
// a recording cache (<ledger>/.sageox/cache/sessions/ or an XDG cache dir),
// where deletion is a purely local operation. Sessions in the tracked tree
// are shared team history: removing them from the working tree without a
// committed deletion just gets reverted by the next pull/checkout.
func isGitTrackedLedgerSession(sessionDir, ledgerPath string) bool {
	if ledgerPath == "" {
		return false
	}
	trackedDir := filepath.Join(ledgerPath, "sessions")
	// Compare resolved paths when they exist: a symlink under sessions/, or a
	// symlinked sessions/ root, that points outside the ledger must not count
	// as tracked, because the pointer write in gitCommitAndPush follows it
	// into the target's real content while git refuses paths beyond a symlink.
	if resolvedLedger, err := filepath.EvalSymlinks(ledgerPath); err == nil {
		if resolvedTracked, err := filepath.EvalSymlinks(trackedDir); err == nil {
			if resolvedTracked != filepath.Join(resolvedLedger, "sessions") {
				return false
			}
			if resolvedSession, err := filepath.EvalSymlinks(sessionDir); err == nil {
				trackedDir, sessionDir = resolvedTracked, resolvedSession
			}
		}
	}
	if filepath.Clean(sessionDir) == filepath.Clean(trackedDir) {
		return false // the sessions/ root itself is not a session dir
	}
	return strings.HasPrefix(filepath.Clean(sessionDir)+string(filepath.Separator), filepath.Clean(trackedDir)+string(filepath.Separator))
}

// isInLedgerCacheDir reports whether sessionDir is inside the ledger's
// .sageox/cache/sessions/ directory. The cache is gitignored, so sessions
// there must be copied to ledger/sessions/ before they can be committed.
func isInLedgerCacheDir(sessionDir, ledgerPath string) bool {
	cacheDir := filepath.Join(ledgerPath, ".sageox", "cache", "sessions")
	return strings.HasPrefix(filepath.Clean(sessionDir)+string(filepath.Separator), filepath.Clean(cacheDir)+string(filepath.Separator))
}

// emptyTranscriptReason explains why a session was settled without the LLM.
const emptyTranscriptReason = "empty transcript: no conversation was recorded"

// emptyTranscriptSummary is the result recorded for a session with no
// conversation: the same "Brief session" title the prefilter and the in-place
// skip use, with status ok so no retry path picks it up again.
func emptyTranscriptSummary() *session.SummarizeResponse {
	return &session.SummarizeResponse{
		Title:         "Brief session",
		Summary:       "No conversation was recorded in this session.",
		ScoreReason:   emptyTranscriptReason,
		SummaryStatus: sessionsummary.SummaryStatusOK,
	}
}

// isEmptyLedgerTranscript reports whether a ledger-cache folder is a re-armed
// download of a session already in the Ledger whose transcript holds no
// conversation (GH #1106). ox 0.17/0.18 uploaded such recordings before stop
// learned to drop them (#1082); each is settled once instead of retried
// forever. Every condition fails closed:
//   - the folder is in the ledger cache and is either asked for (the re-arm's
//     .needs-summary request) or already settled here and waiting to be
//     published (its own meta.json at status ok, after a failed push). A
//     read-only download has neither; a stale meta.json in any other state
//     is never published over the Ledger's;
//   - the Ledger's meta.json exists and is not a draft, so a new empty
//     recording, which has no ledger entry, is never published;
//   - the transcript matches the Ledger's manifest byte for byte, so a stale
//     local copy can never settle a session that has a conversation;
//   - the classifier #1082 uses finds no conversation in it.
func isEmptyLedgerTranscript(sessionDir, rawPath, ledgerPath string) bool {
	return emptyLedgerTranscriptMeta(sessionDir, rawPath, ledgerPath) != nil
}

func emptyLedgerTranscriptMeta(sessionDir, rawPath, ledgerPath string) *lfs.SessionMeta {
	if ledgerPath == "" || !isInLedgerCacheDir(sessionDir, ledgerPath) {
		return nil
	}
	if !session.HasNeedsSummaryMarker(sessionDir) {
		own, err := lfs.ReadSessionMeta(sessionDir)
		if err != nil || own == nil || own.SummaryStatus != sessionsummary.SummaryStatusOK {
			return nil
		}
	}
	ledgerMeta, err := lfs.ReadSessionMeta(filepath.Join(ledgerPath, "sessions", filepath.Base(sessionDir)))
	if err != nil || ledgerMeta == nil || ledgerMeta.IsDraft() {
		return nil
	}
	if !rawMatchesRef(rawPath, ledgerMeta.Files["raw.jsonl"]) || session.ClassifyRawFile(rawPath) != session.RawHeaderOnly {
		return nil
	}
	return ledgerMeta
}

func rawMatchesRef(rawPath string, ref lfs.FileRef) bool {
	if ref.OID == "" {
		return false
	}
	info, err := os.Stat(rawPath)
	if err != nil || info.Size() != ref.Size {
		return false
	}
	data, err := os.ReadFile(rawPath)
	return err == nil && lfs.NewFileRef(data).BareOID() == ref.BareOID()
}

// ledgerMetaForDownload returns the Ledger's meta.json when the folder being
// finalized is a download of a session already in the Ledger, so the result
// starts from the team's record rather than a blank one. Staging copies the
// folder over sessions/<name>/, so a blank start would erase every field this
// path does not own (repo_id, user_id, model, linkage). Drafts are left to the
// draft purge in stageSessionInLedger.
func ledgerMetaForDownload(ctx context.Context, payload *SessionFinalizePayload, headerID string) *lfs.SessionMeta {
	if payload.LedgerPath == "" || !isInLedgerCacheDir(payload.SessionDir, payload.LedgerPath) {
		return nil
	}
	relDir := filepath.Join("sessions", filepath.Base(payload.SessionDir))
	meta, err := lfs.ReadSessionMeta(filepath.Join(payload.LedgerPath, relDir))
	if err != nil || meta == nil || meta.IsDraft() {
		return nil
	}
	// A same-name recording can also arrive here without cache metadata.
	// Establish its identity before copying any fields from the Ledger.
	if headerID != "" && headerID == meta.SessionID {
		return meta
	}
	relRaw := filepath.Join(relDir, "raw.jsonl")
	workingRaw := filepath.Join(payload.LedgerPath, relRaw)
	ref := meta.Files["raw.jsonl"]
	if ref.OID == "" {
		// Older metadata can lack a manifest. Verify against the committed
		// pointer even when an interrupted copy has restored full local bytes.
		blob, err := gitutil.ReadBlob(ctx, payload.LedgerPath, "HEAD", filepath.ToSlash(relRaw))
		if err != nil {
			return nil
		}
		oid, size, err := lfs.ParsePointer(string(blob))
		if err != nil {
			return nil
		}
		ref = lfs.FileRef{OID: oid, Size: size}
	}
	if lfs.IsPointerFile(workingRaw) {
		workingRef, err := lfs.ReadPointerFile(workingRaw)
		if err != nil || ref.BareOID() != workingRef.BareOID() || ref.Size != workingRef.Size {
			return nil
		}
	} else if !rawMatchesRef(workingRaw, ref) {
		return nil
	}
	if rawMatchesRef(payload.RawPath, ref) {
		return meta
	}
	return nil
}

// preserveDraftIdentity copies the ses_ id of a draft placeholder in the ledger
// into the cache's meta.json, and reports whether the ledger holds a draft.
// The draft is an extra durable carrier of that id, and it is the only carrier
// for a recording whose raw.jsonl header predates the field (legacy or
// imported). A retry after a failed upload starts from a fresh Detect with no
// payload, so the id must reach the cache before anything can fail; minting a
// fresh one would 404 a /c/ link already published in a PR body.
func (h *SessionFinalizeHandler) preserveDraftIdentity(payload *SessionFinalizePayload) (bool, error) {
	cacheDir := payload.SessionDir
	sessionName := filepath.Base(cacheDir)
	draftID, wasDraft, err := lfs.PreservedSessionIDAndDraft(filepath.Join(payload.LedgerPath, "sessions", sessionName))
	if err != nil || !wasDraft {
		return false, nil
	}
	if draftID != "" {
		if err := lfs.MutateSessionMeta(context.Background(), cacheDir, func(current *lfs.SessionMeta) (*lfs.SessionMeta, error) {
			if current == nil {
				current = h.synthesizeMeta(cacheDir, sessionName)
				current.SessionID = session.ResolveSessionID(session.ReadHeaderSessionID(filepath.Join(cacheDir, "raw.jsonl")), draftID)
			} else if current.SessionID == "" {
				current.SessionID = draftID
			}
			return current, nil
		}); err != nil {
			return true, fmt.Errorf("preserve draft session identity: %w", err)
		}
		payload.PreservedSessionID = draftID
	}
	return true, nil
}

// stageSessionInLedger prepares a ledger copy and returns the cache to retain
// until push succeeds. Sessions already in the ledger are backed up to the same
// cache before their content can be replaced with pointers.
func (h *SessionFinalizeHandler) stageSessionInLedger(payload *SessionFinalizePayload, uploaded map[string]lfs.FileRef) (string, error) {
	fromCache := isInLedgerCacheDir(payload.SessionDir, payload.LedgerPath)
	if !fromCache && !isGitTrackedLedgerSession(payload.SessionDir, payload.LedgerPath) {
		return "", nil
	}

	sessionName := filepath.Base(payload.SessionDir)
	destDir := filepath.Join(payload.LedgerPath, "sessions", sessionName)
	cacheDir := payload.SessionDir
	if !fromCache {
		store, err := session.NewStore(payload.LedgerPath)
		if err != nil {
			return "", err
		}
		return store.PreserveSessionCache(payload.SessionDir, payload.SessionDir)
	}

	if !h.skipGit {
		if err := gitutil.IsSafeForGitOps(payload.LedgerPath); err != nil {
			return "", err
		}
	}

	// A cache meta read failure is handled by the writer below when finalizing
	// a draft. It cannot count as proof of an identity here.
	recordingID, _ := lfs.PreservedSessionID(cacheDir)
	if recordingID == "" {
		recordingID = session.ReadHeaderSessionID(filepath.Join(cacheDir, "raw.jsonl"))
	}
	destErr := session.CheckFinalizedLedgerSessionDestination(destDir, sessionName, recordingID)
	if destErr != nil && recordingID != "" {
		return "", destErr
	}
	rawPath := filepath.Join(cacheDir, "raw.jsonl")
	// Even a matching ID identifies only the recording. The Ledger's copy
	// may have changed since the worker wrote the empty summary to the cache.
	if payload.emptyTranscript || payload.UploadOnly {
		meta := emptyLedgerTranscriptMeta(cacheDir, rawPath, payload.LedgerPath)
		if meta != nil {
			legacy := *meta
			legacy.SessionID = ""
			// Doctor can persist the same ID that all readers already derived.
			// Any other explicit ID still requires an exact match.
			if destErr != nil && meta.SessionID != "" &&
				(!payload.UploadOnly || meta.SessionID != legacy.EffectiveSessionID()) {
				return "", destErr
			}
			// Upload-only already installs its references in finishStaged.
			if payload.UploadOnly {
				uploaded = nil
			}
			applied, err := h.replayEmptyLedgerRepair(cacheDir, destDir, meta, uploaded)
			if err != nil {
				return "", fmt.Errorf("replay empty session repair: %w", err)
			}
			payload.useExistingLedgerCopy = !applied
			payload.SessionDir = destDir
			return cacheDir, nil
		}
		if payload.emptyTranscript {
			return "", fmt.Errorf("%w: empty Ledger session %q changed before repair", session.ErrLedgerSessionOverwrite, sessionName)
		}
	}

	keepLedgerMeta := false
	if destErr != nil {
		if session.ClassifyRawFile(rawPath) == session.RawSubstantive {
			// The normal summary repair may come from an older Ledger
			// entry with no explicit ID. Verify the recording under the
			// repository lock before staging it back over that entry.
			source := *payload
			source.RawPath = rawPath
			meta := ledgerMetaForDownload(h.rootContext(), &source, "")
			if meta == nil || meta.SessionID != "" {
				return "", destErr
			}
			if (meta.SummaryStatus == "" || meta.SummaryStatus == sessionsummary.SummaryStatusOK) &&
				strings.TrimSpace(meta.Title) != "" && len(missingArtifacts(destDir)) == 0 {
				cached, _ := lfs.ReadSessionMeta(cacheDir)
				if cached != nil && cached.Title == meta.Title && cached.Summary == meta.Summary &&
					repairArtifactsMatch(cacheDir, destDir) {
					// This repair was already staged. Retain any newer metadata
					// while resuming pointer preparation and publication.
					keepLedgerMeta = true
				} else if cached == nil || !canResumeLegacyRepair(h.rootContext(), payload.LedgerPath, cacheDir, destDir) {
					payload.useExistingLedgerCopy = true
					payload.SessionDir = destDir
					return cacheDir, nil
				}
			}
		} else {
			return "", destErr
		}
	}

	// Supersede any draft placeholder wholesale before copying (ADR-029).
	// This loop copies every file from the cache dir over the destination, but
	// a copy is not a purge: a server-authored summary.json sitting in the
	// draft directory has no counterpart in the cache, so it would survive the
	// copy and be picked up by missingArtifacts as if it were a real summary
	// of the transcript. While meta.draft is true, everything in that
	// directory is provisional.
	//
	// Best-effort: the copy below rewrites everything this path owns anyway,
	// so a purge failure degrades to the pre-draft behavior rather than
	// blocking finalization.
	wasDraft, err := h.preserveDraftIdentity(payload)
	if err != nil {
		return "", err
	}
	if wasDraft {
		if rmErr := h.runGit(payload.LedgerPath, "rm", "-r", "--force", "--ignore-unmatch", "--",
			filepath.ToSlash(filepath.Join("sessions", sessionName))); rmErr != nil {
			h.logger.Warn("draft purge (git rm) failed; staging over the draft", "session", sessionName, "err", rmErr)
		}
		if rmErr := os.RemoveAll(destDir); rmErr != nil {
			h.logger.Warn("draft purge (worktree) failed; staging over the draft", "session", sessionName, "err", rmErr)
		}
	}

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return "", fmt.Errorf("create session copy dir: %w", err)
	}

	// An upload-only cache can contain artifacts but lack metadata. When the
	// raw header carries no ID either, persist the minted identity before
	// copying so a failed push won't leave the only ID on the Ledger side.
	// Seeding a header-identified cache would leave a title-less meta that
	// re-queues the retry for summarization. An existing Ledger record
	// supplies its own meta.
	if payload.UploadOnly && recordingID == "" {
		_, destErr := os.Lstat(filepath.Join(destDir, "meta.json"))
		_, cacheErr := os.Lstat(filepath.Join(cacheDir, "meta.json"))
		if errors.Is(destErr, fs.ErrNotExist) && errors.Is(cacheErr, fs.ErrNotExist) {
			if err := lfs.MutateSessionMeta(h.rootContext(), cacheDir, func(current *lfs.SessionMeta) (*lfs.SessionMeta, error) {
				if current != nil {
					return nil, nil
				}
				return h.synthesizeMeta(cacheDir, sessionName), nil
			}); err != nil {
				return "", fmt.Errorf("seed upload retry metadata: %w", err)
			}
		}
	}

	if err := copySessionArtifacts(cacheDir, destDir, keepLedgerMeta); err != nil {
		return "", err
	}
	payload.SessionDir = destDir
	return cacheDir, nil
}

func copySessionArtifacts(source, dest string, keepMeta bool) error {
	entries, err := os.ReadDir(source)
	if err != nil {
		return fmt.Errorf("read session dir: %w", err)
	}

	hasMeta := false
	for _, entry := range entries {
		if entry.IsDir() || pipeline.IsTraceFile(entry.Name()) {
			continue
		}
		if entry.Name() == "meta.json" {
			hasMeta = true
			continue
		}
		// Machine-local capture state never enters the shared Ledger. Every
		// dotfile here is local state (.recording.json, .needs-summary, .held,
		// .upload-retry-pending, .trace-*, .tmp-*); none is session content,
		// and one committed .held would hold the session on every machine.
		if strings.HasPrefix(entry.Name(), ".") || session.IsRawAppendJournal(entry.Name()) {
			continue
		}
		// Set aside because a redaction replaced it: publishing it would undo that.
		if session.IsStaleRaw(entry.Name()) {
			continue
		}
		// Live stream files (ADR-247) are local state too, including the spool,
		// IDs, offsets, and markers.
		if livesession.IsLocalFile(entry.Name()) {
			continue
		}
		src := filepath.Join(source, entry.Name())
		dst := filepath.Join(dest, entry.Name())
		if err := copySessionFile(src, dst); err != nil {
			return fmt.Errorf("copy %s: %w", entry.Name(), err)
		}
	}
	// SummaryStatus becomes authoritative only after copying its artifacts.
	// A retry can then distinguish an incomplete copy from a complete summary.
	if hasMeta && !keepMeta {
		if err := copySessionFile(filepath.Join(source, "meta.json"), filepath.Join(dest, "meta.json")); err != nil {
			return fmt.Errorf("copy meta.json: %w", err)
		}
	}
	return nil
}

// Replay a deterministic repair if the first upload failed before staging it.
// Keep the current Ledger files and metadata when a newer repair completed.
func (h *SessionFinalizeHandler) replayEmptyLedgerRepair(cacheDir, destDir string, verified *lfs.SessionMeta, uploaded map[string]lfs.FileRef) (bool, error) {
	cached, _ := lfs.ReadSessionMeta(cacheDir)
	summary := emptyTranscriptSummary()
	if cached == nil || cached.SummaryStatus != summary.SummaryStatus ||
		cached.Title != summary.Title || cached.Summary != summary.Summary {
		return false, nil
	}
	applied := false
	err := lfs.MutateSessionMeta(h.rootContext(), destDir, func(current *lfs.SessionMeta) (*lfs.SessionMeta, error) {
		if current == nil || current.IsDraft() ||
			current.EffectiveSessionID() != verified.EffectiveSessionID() ||
			current.Files["raw.jsonl"] != verified.Files["raw.jsonl"] {
			return nil, session.ErrLedgerSessionOverwrite
		}
		if current.SummaryStatus == summary.SummaryStatus {
			// A previous attempt may have staged this exact repair and failed
			// before commit. Resume publication only if the cache and Ledger
			// still agree on the summary and its artifacts.
			applied = current.Title == summary.Title && current.Summary == summary.Summary &&
				repairArtifactsMatch(cacheDir, destDir)
			return nil, nil
		}
		if current.SummaryStatus == "" && current.Title != "" {
			return nil, nil
		}
		if err := copySessionArtifacts(cacheDir, destDir, true); err != nil {
			return nil, err
		}
		current.Title = summary.Title
		current.Summary = summary.Summary
		current.SummaryStatus = summary.SummaryStatus
		current.ValidationError = ""
		current.SummaryAttempts = 0
		current.EntryCount = 0
		if current.StoppedAt == nil {
			current.StoppedAt = cached.StoppedAt
		}
		if len(uploaded) > 0 {
			current.Files = h.mergeFileRefs(current.Files, uploaded, filepath.Base(destDir))
			if cached.Trace != nil {
				current.Trace = cached.Trace
			}
		}
		applied = true
		return current, nil
	})
	return applied, err
}

// A failed copy can fill the last missing artifact before replacing meta.json.
// Resume only when HEAD still has an incomplete summary, the metadata is
// untouched, and every artifact in the checkout is from HEAD or this repair.
func canResumeLegacyRepair(ctx context.Context, ledgerPath, cacheDir, destDir string) bool {
	relDir := filepath.ToSlash(filepath.Join("sessions", filepath.Base(destDir)))
	files, err := gitutil.RunGit(ctx, ledgerPath, "ls-tree", "--name-only", "-z", "HEAD", "--", relDir+"/")
	if err != nil {
		return false
	}
	tracked := strings.Split(files, "\x00")
	committedMeta, err := gitutil.ReadBlob(ctx, ledgerPath, "HEAD", relDir+"/meta.json")
	if err != nil {
		return false
	}
	currentMeta, err := os.ReadFile(filepath.Join(destDir, "meta.json"))
	if err != nil || !bytes.Equal(committedMeta, currentMeta) {
		return false
	}

	incomplete := false
	for _, name := range requiredArtifacts {
		relPath := relDir + "/" + name
		current, err := os.ReadFile(filepath.Join(destDir, name))
		if err != nil {
			return false
		}
		if slices.Contains(tracked, relPath) {
			committed, err := gitutil.ReadBlob(ctx, ledgerPath, "HEAD", relPath)
			if err != nil {
				return false
			}
			if bytes.Equal(current, committed) {
				continue
			}
		} else {
			incomplete = true
		}
		cached, err := os.ReadFile(filepath.Join(cacheDir, name))
		if err != nil || !repairArtifactMatches(cached, current) {
			return false
		}
	}
	return incomplete
}

func repairArtifactsMatch(cacheDir, destDir string) bool {
	for _, name := range requiredArtifacts {
		cached, cacheErr := os.ReadFile(filepath.Join(cacheDir, name))
		ledger, ledgerErr := os.ReadFile(filepath.Join(destDir, name))
		if errors.Is(cacheErr, fs.ErrNotExist) && errors.Is(ledgerErr, fs.ErrNotExist) {
			continue
		}
		if cacheErr != nil || ledgerErr != nil || !repairArtifactMatches(cached, ledger) {
			return false
		}
	}
	return true
}

func repairArtifactMatches(cached, ledger []byte) bool {
	if bytes.Equal(cached, ledger) {
		return true
	}
	oid, size, err := lfs.ParsePointer(string(ledger))
	cachedRef := lfs.NewFileRef(cached)
	return err == nil && size == cachedRef.Size && strings.TrimPrefix(oid, "sha256:") == cachedRef.BareOID()
}

// logStaleRecoveryDeferred warns the first time a session's stale-recording
// recovery is deferred and logs repeats at debug.
func (h *SessionFinalizeHandler) logStaleRecoveryDeferred(name string, err error) {
	if _, seen := h.staleRecoveryWarned.LoadOrStore(name, struct{}{}); seen {
		h.logger.Debug("stale recording recovery deferred", "session", name, "err", err)
		return
	}
	h.logger.Warn("stale recording recovery deferred", "session", name, "err", err)
}

// checkLedgerResolved returns ErrLedgerUnresolved when the ledger index holds
// unmerged entries. A probe failure is not treated as a wedge (fail open): the
// commit transaction re-checks and is the authority.
func (h *SessionFinalizeHandler) checkLedgerResolved(ledgerPath string) error {
	if h.skipGit || ledgerPath == "" {
		return nil
	}
	unmerged, err := gitutil.HasUnmergedEntries(h.rootContext(), ledgerPath)
	if err != nil {
		h.logger.Debug("ledger conflict probe failed, continuing", "ledger", ledgerPath, "err", err)
		return nil
	}
	if unmerged {
		return fmt.Errorf("finalize blocked: %w", ErrLedgerUnresolved)
	}
	return nil
}

// processUploadOnly handles sessions that are fully finalized in the cache
// but were never committed/pushed to the ledger. Skips LLM summarization.
func (h *SessionFinalizeHandler) processUploadOnly(payload *SessionFinalizePayload) error {
	sessionName := filepath.Base(payload.SessionDir)
	payload.omitTraces = false
	payload.keepUnpublishedTraces = false
	traceCache, traceMeta := h.prepareTraces(payload, nil)

	// Before staging: if any content files are already LFS pointer stubs, verify
	// their backing blobs exist in the remote LFS store. Committing pointer stubs
	// whose blobs are absent from the remote poisons the push queue — GitLab's
	// pre-receive hook rejects the entire push for all sessions until fixed.
	if !h.skipLFS && h.projectRoot != "" {
		ep := endpoint.GetForProject(h.projectRoot)
		if client, err := h.newLFSClient(h.rootContext(), payload.LedgerPath, ep); err == nil {
			missing := lfs.FindPointerStubsWithMissingBlobs(client, payload.SessionDir, h.logger)
			var ordinaryMissing []string
			for _, name := range missing {
				if pipeline.IsTraceFile(name) {
					payload.omitTraces = true
				} else {
					ordinaryMissing = append(ordinaryMissing, name)
				}
			}
			if len(ordinaryMissing) > 0 {
				// Cache stays intact for manual recovery. An error, not nil: nil counts as
				// success, which clears the failure count and so keeps this session out of
				// the manager's retry cap forever.
				h.logger.Warn("upload-only: pointer stubs reference LFS blobs not in remote — session cannot be pushed", "session", sessionName, "missing_files", ordinaryMissing)
				return fmt.Errorf("upload-only: session %s has pointer stubs whose LFS blobs are missing from the remote: %s", sessionName, strings.Join(ordinaryMissing, ", "))
			}
			if payload.omitTraces {
				h.logger.Warn("trace pointers omitted: backing blobs unavailable", "session", sessionName)
			}
		}
	}

	if _, err := h.preserveDraftIdentity(payload); err != nil {
		return fmt.Errorf("upload-only: %w", err)
	}

	// Fingerprint after the identity write and before the upload: it must match
	// what the guard scans, and an edit made after it must not be recorded as
	// what the guard refused.
	fingerprint, fingerprintErr := refusalFingerprint(payload.SessionDir)

	// Failed LFS uploads defer publication; keep source content for retry.
	var fileRefs map[string]lfs.FileRef
	if !h.skipLFS && h.projectRoot != "" {
		ep := endpoint.GetForProject(h.projectRoot)
		client, err := h.newLFSClient(h.rootContext(), payload.LedgerPath, ep)
		if err != nil {
			return fmt.Errorf("upload-only: create LFS client: %w", err)
		} else {
			refs, err := lfs.UploadSessionFilesContext(h.rootContext(), client, payload.SessionDir, h.logger)
			if err != nil {
				var refused *secretguard.RefusedError
				if errors.As(err, &refused) && fingerprintErr == nil {
					markPublicationRefused(payload.SessionDir, fingerprint, h.logger)
				}
				return fmt.Errorf("upload-only: upload session content: %w", err)
			} else {
				fileRefs = refs
				if !payload.omitTraces {
					traceMeta = h.uploadPreparedTraces(payload, client, traceCache, traceMeta, fileRefs)
				} else if traceMeta != nil {
					payload.keepUnpublishedTraces = true
				}
			}
		}
	}

	// Runs on the staged copy under the commit's locks: the cache may hold no
	// meta.json while the ledger already does, and that one must be kept.
	finishStaged := func() error {
		// update meta.json with LFS refs. Goes through
		// MutateSessionMeta so it serializes against the CLI's
		// concurrent artifact registration — the unlocked
		// read/unmarshal/write this replaced could lose whichever
		// mutation landed first.
		if len(fileRefs) > 0 {
			if err := lfs.MutateSessionMeta(context.Background(), payload.SessionDir,
				func(current *lfs.SessionMeta) (*lfs.SessionMeta, error) {
					if current == nil {
						// No meta.json on disk. Detect() cannot mark this
						// session landed without one, so bailing here (as
						// this used to) left it re-queued every cycle
						// forever. Seed one — there is nothing to preserve
						// when the file is absent, so seeding strips
						// nothing.
						current = h.synthesizeMeta(payload.SessionDir, sessionName)
					}
					// A cached meta.json can be a copy of the draft
					// placeholder (PreserveSessionCache copies it). Validation
					// refuses a draft that names files, so without this the
					// session never publishes.
					current.ClearDraft()
					// merge, never replace: UploadSessionFiles omits
					// summary.json, so assigning the LFS list wholesale
					// would drop its Storage=git registration — the same
					// field-stripping class GH #710 exists to fix.
					current.Files = h.mergeFileRefs(current.Files, fileRefs, sessionName)
					if traceMeta != nil {
						current.Trace = traceMeta
					}
					return current, nil
				}); err != nil {
				return fmt.Errorf("upload-only: write uploaded references: %w", err)
			}
		}

		// A session must reach git carrying a meta.json, whatever happened above: it
		// is the record of what the session WAS, and the LFS branch that writes one
		// is skipped whenever LFS is disabled or produced no refs.
		//
		// Goes through MutateSessionMeta under the same lock as every other writer,
		// and seeds ONLY when the file is genuinely absent — it never rebuilds an
		// existing one, which is the field-stripping class GH #710 fixed.
		if err := lfs.MutateSessionMeta(context.Background(), payload.SessionDir,
			func(current *lfs.SessionMeta) (*lfs.SessionMeta, error) {
				if current != nil {
					return nil, nil // already present; leave every field alone
				}
				seeded := h.synthesizeMeta(payload.SessionDir, sessionName)
				seeded.Files = h.mergeFileRefs(nil, fileRefs, sessionName)
				return seeded, nil
			}); err != nil {
			h.logger.Warn("upload-only: meta.json seed failed", "session", sessionName, "err", err)
		}
		return nil
	}

	pushed, pushErr := h.gitCommitAndPush(payload, fileRefs, finishStaged)
	if pushed {
		h.announceUploaded(payload)
		h.logger.Info("session uploaded via anti-entropy (upload-only)", "session", sessionName)
		return nil
	}

	// Report the failure. Returning nil here made the manager log
	// "agent work complete status=success" for 897 consecutive failed commits in
	// a single day, which is why the wedge stayed invisible while the backlog
	// grew to ~3,000 sessions.
	if pushErr != nil {
		return fmt.Errorf("upload-only: session %s not committed or pushed: %w", sessionName, pushErr)
	}
	return fmt.Errorf("upload-only: session %s not committed or pushed", sessionName)
}

// announceUploaded tells the server a just-pushed session is uploaded, the
// signal the CLI's stop and recover paths send after their push. Without it
// the session's /c/ page stays "in progress" though it is on the Ledger.
// Best-effort and called outside ledgerMu: the push already landed, and a
// failed notify leaves nothing for the daemon to retry. PR-link misses are
// logged, not surfaced — the daemon has no live agent to task.
func (h *SessionFinalizeHandler) announceUploaded(payload *SessionFinalizePayload) {
	if h.notifyUploaded == nil || h.projectRoot == "" || h.skipGit {
		return
	}
	sessionName := filepath.Base(payload.SessionDir)
	if payload.pushedMeta == nil {
		h.logger.Debug("uploaded notify skipped: no committed meta.json", "session", sessionName)
		return
	}
	misses, ok := h.notifyUploaded(h.projectRoot, payload.pushedMeta, sessionName)
	if !ok {
		h.logger.Debug("uploaded notify failed", "session", sessionName)
		return
	}
	if len(misses) > 0 {
		h.logger.Info("uploaded session has PR-link misses", "session", sessionName, "count", len(misses))
	}
}

// isLedgerWideBlocker reports whether err means every later push of this ledger
// would fail the same way, so retrying other sessions is pointless.
func isLedgerWideBlocker(err error) bool {
	return errors.Is(err, ErrLedgerUnresolved) || errors.Is(err, ErrLedgerPushWedged)
}

// gitCommitAndPush copies the session into sessions/<name>/, commits, and
// pushes it. Returns true if the push succeeded, false otherwise. The error
// says why when the cause is a ledger-wide blocker (ErrLedgerUnresolved,
// ErrLedgerPushWedged) that the manager pauses the work type on; it is non-nil
// for any other failure too, for the caller's message, but only the sentinels
// are acted on. Uploaded files become pointers before the first commit. The
// source cache is removed only after the push succeeds. finishStaged, when not
// nil, edits the staged copy after the copy and before the commit, under the
// same locks.
//
// Every git step runs under the daemon's context, so shutdown cancels a stuck
// push instead of leaving this goroutine holding ledgerMu past the daemon's
// goroutine-wait deadline.
func (h *SessionFinalizeHandler) gitCommitAndPush(payload *SessionFinalizePayload, fileRefs map[string]lfs.FileRef, finishStaged func() error) (bool, error) {
	ctx := h.rootContext()

	// serialize with daemon's ledger git ops (sync, murmur push, github sync)
	if h.ledgerMu != nil {
		h.ledgerMu.Lock()
		defer h.ledgerMu.Unlock()
	}

	ledgerPath := payload.LedgerPath
	sessionName := filepath.Base(payload.SessionDir)

	if h.skipGit {
		cacheDir, err := h.stageSessionInLedger(payload, fileRefs)
		if err == nil && finishStaged != nil && !payload.useExistingLedgerCopy {
			err = finishStaged()
		}
		if err != nil {
			return false, err
		}
		if cacheDir != "" {
			pruneSessionCache(h.logger, cacheDir, payload.keepUnpublishedTraces) // treat skip as success so tests can prune cache
		}
		return true, nil
	}

	// A zero-delta commit is the NORMAL outcome for a session whose files already
	// match HEAD — stageSessionInLedger copies the cache over an already-committed
	// sessions/<name>/, so the scoped tree CommitLedgerSnapshot builds equals
	// HEAD's and it reports committed=false rather than erroring. Treating that
	// as failure made the caller skip the cache prune, which left the session in
	// .sageox/cache/ for Detect() to re-enqueue five minutes later, forever. The
	// content is in git either way; that is what the caller needs.
	msg := fmt.Sprintf("finalize session %s", sessionName)
	var staged, outsideLedger bool
	var cacheDir string
	// ADR-030's repo lock is cross-process; ledgerMu above only coordinates
	// goroutines in this daemon. Holding both from the copy into the ledger
	// through the commit keeps a pull's autostash or a GC swap from rewriting
	// the directory in between, which can restore the committed draft
	// meta.json beside the new transcript (#1648). Release before
	// PushWithRetry, which takes the same non-reentrant lock if a
	// non-fast-forward retry needs to pull.
	if err := gitutil.WithRepoLock(ctx, ledgerPath, func() error {
		// Index removals for optional traces must never resolve a real conflict.
		// Check before either pointer writes or staging mutate this transaction.
		unmerged, err := gitutil.HasUnmergedEntries(ctx, ledgerPath)
		if err != nil {
			return err
		}
		if unmerged {
			return fmt.Errorf("commit blocked: %w", ErrLedgerUnresolved)
		}
		// Keep the conflict classification above so a merge marker cannot hide
		// the ledger-wide blocker that pauses finalization retries.
		if err := gitutil.IsSafeForGitOps(ledgerPath); err != nil {
			return err
		}
		if cacheDir, err = h.stageSessionInLedger(payload, fileRefs); err != nil {
			return fmt.Errorf("stage session in ledger: %w", err)
		}
		// stageSessionInLedger leaves a session outside the ledger (an XDG cache
		// dir) where it is, so the git add below fails for it. Refuse before the
		// pointer write: pointerizing that dir would turn its only copy of the
		// content into stubs that Detect and doctor both skip.
		if !isGitTrackedLedgerSession(payload.SessionDir, ledgerPath) {
			outsideLedger = true
			return nil
		}
		if payload.useExistingLedgerCopy {
			path := filepath.ToSlash(filepath.Join("sessions", sessionName))
			status, err := gitutil.RunGit(ctx, ledgerPath, "status", "--porcelain=v1", "--untracked-files=all", "--", path)
			if err != nil {
				return fmt.Errorf("check existing Ledger session status: %w", err)
			}
			if status != "" {
				return fmt.Errorf("uncommitted changes in Ledger session: %s", sessionName)
			}
			return nil
		}
		relDir, err := filepath.Rel(ledgerPath, payload.SessionDir)
		if err != nil {
			return fmt.Errorf("relative session path: %w", err)
		}
		if err := lfs.EnsureSessionsGitignore(filepath.Dir(payload.SessionDir)); err != nil {
			h.logger.Warn("gitignore setup failed", "err", err)
		}
		if finishStaged != nil {
			if err := finishStaged(); err != nil {
				return err
			}
		}
		// A raw-only first push can trigger GitLab GC before a second pointer
		// push, unlinking the newly uploaded objects from the project. Publish
		// pointers in the first commit. AssertUploaded: both callers obtained
		// fileRefs from UploadSessionFiles.
		if err := h.prepareSessionPointers(payload, fileRefs); err != nil {
			return fmt.Errorf("write LFS pointer files before commit: %w", err)
		}
		stageArgs := []string{"add", "--sparse", relDir + "/"}
		if payload.omitTraces {
			for _, name := range []string{pipeline.LedgerFileTraceSpans, pipeline.LedgerFileTraceEvents} {
				stageArgs = append(stageArgs, ":(exclude,literal)"+filepath.ToSlash(filepath.Join(relDir, name)))
			}
		}
		if err := h.runGit(ledgerPath, stageArgs...); err != nil {
			return fmt.Errorf("git add: %w", err)
		}
		if h.afterStageTestHook != nil {
			h.afterStageTestHook()
		}
		// CommitLedgerSnapshot commits an immutable tree built from HEAD plus the
		// INDEX entries under relDir — never the worktree. A manual git process
		// (or a stray concurrent writer) that rewrites a file in relDir between
		// the git add above and here cannot ride along into this commit; the
		// bytes published are exactly the bytes staged.
		staged, err = gitutil.CommitLedgerSnapshot(ctx, ledgerPath, msg, relDir+"/")
		if err != nil {
			// write-tree is what refuses an unmerged index, and it reports that as
			// prose. Ask the index directly rather than reading the message, so a
			// conflict that appeared mid-transaction still pauses the work type.
			if unmerged, probeErr := gitutil.HasUnmergedEntries(ctx, ledgerPath); probeErr == nil && unmerged {
				return fmt.Errorf("commit session snapshot: %w: %w", ErrLedgerUnresolved, err)
			}
			return fmt.Errorf("commit session snapshot: %w", err)
		}
		return nil
	}); err != nil {
		h.logger.Warn("session commit transaction failed", "session", sessionName, "err", err)
		return false, err
	}
	if outsideLedger {
		h.logger.Warn("session dir is outside the ledger sessions tree; skipping commit", "session", sessionName, "dir", payload.SessionDir)
		return false, nil
	}
	if !staged {
		// Fall through to the push: the commit may exist locally from an earlier
		// cycle and still be unpushed.
		h.logger.Debug("session already committed, nothing new to stage", "session", sessionName)
	}

	stagedID, _ := lfs.PreservedSessionID(payload.SessionDir)

	// push with retry (best-effort — failures are non-fatal)
	ep := endpoint.GetForProject(h.projectRoot)
	if err := gitutil.PushWithRetry(ctx, ledgerPath, gitutil.PushOpts{
		ImmutablePaths:      true, // the Ledger never renames paths
		AutoResolvePrefixes: ledger.AutoResolvePrefixes,
		Logger:              h.logger,
		SuspendWhenWedged:   true,
		RetryBackoff:        h.pushRetryBackoff,
		ReconcileLFS: func(repoPath string) (bool, error) {
			if ep == "" {
				return false, nil
			}
			result, reconcileErr := lfs.ReconcileUnpushedPointers(ctx, repoPath, ep, h.logger)
			if reconcileErr != nil {
				return false, reconcileErr
			}
			return result.Changed(), nil
		},
	}); err != nil {
		if errors.Is(err, gitutil.ErrPushWedged) {
			// PushWithRetry already warned once when the breaker opened; a skipped
			// push is expected for the whole backoff and not worth a line each.
			h.logger.Debug("git push skipped: ledger push wedged", "session", sessionName, "err", err)
			return false, fmt.Errorf("%w: %w", ErrLedgerPushWedged, err)
		}
		h.logger.Warn("git push failed (non-fatal)", "err", err)
		return false, fmt.Errorf("git push: %w", err)
	}
	payload.pushedMeta = h.pushedSessionMeta(ctx, ledgerPath, payload.SessionDir)
	if got := payload.pushedMeta; stagedID != "" && got != nil && got.SessionID != "" && got.SessionID != stagedID {
		// another session had the name on the remote, so the push moved this one
		moved := filepath.Join(filepath.Dir(payload.SessionDir), sessionid.UniqueFolderName(sessionName, stagedID))
		meta := h.pushedSessionMeta(ctx, ledgerPath, moved)
		if meta == nil || meta.SessionID != stagedID {
			payload.pushedMeta = nil
			return false, fmt.Errorf("session %s is not in the pushed Ledger under its own ID", sessionName)
		}
		payload.SessionDir, payload.pushedMeta = moved, meta
		h.logger.Info("session published under its own ID; another session has the name", "session", sessionName, "moved_to", filepath.Base(moved))
	}
	// prune only after the push: until then the cache is the only full copy
	if cacheDir != "" {
		pruneSessionCache(h.logger, cacheDir, payload.keepUnpublishedTraces)
	}
	return true, nil
}

// pushedSessionMeta reads the session's meta.json from HEAD, not the worktree:
// a stray writer can rewrite the file after staging (see CommitLedgerSnapshot),
// and HEAD after the push includes any concurrent edit the push rebased onto.
func (h *SessionFinalizeHandler) pushedSessionMeta(ctx context.Context, ledgerPath, sessionDir string) *lfs.SessionMeta {
	relDir, err := filepath.Rel(ledgerPath, sessionDir)
	if err != nil {
		return nil
	}
	blob, err := gitutil.ReadBlob(ctx, ledgerPath, "HEAD", filepath.ToSlash(filepath.Join(relDir, "meta.json")))
	if err != nil {
		h.logger.Debug("pushed meta.json unreadable", "dir", sessionDir, "err", err)
		return nil
	}
	meta, err := lfs.ParseSessionMeta(blob)
	if err != nil {
		h.logger.Debug("pushed meta.json unparseable", "dir", sessionDir, "err", err)
		return nil
	}
	return meta
}

// synthesizeMeta builds a minimal meta.json from the raw.jsonl header for a
// session that has none.
//
// Callers must already hold the meta lock and must only use this when meta.json
// is absent — it deliberately does not read the existing file, so using it as a
// base for a present one would strip every field it does not set.
//
// The upload-only path has no summarizer output to draw on, so the result
// carries identity and provenance only — never a fabricated title or summary.
// An absent summary is honest; an invented one would be indistinguishable from a
// real one downstream.
func (h *SessionFinalizeHandler) synthesizeMeta(sessionDir, sessionName string) *lfs.SessionMeta {
	rawPath := filepath.Join(sessionDir, "raw.jsonl")

	var agentID, agentType, username, headerSessionID, continuedFromSessionID string
	var createdAt time.Time
	var nativeSessions []lfs.NativeSession
	var stoppedAt *time.Time
	if stored, err := session.ReadSessionFromPath(rawPath); err == nil && stored != nil && stored.Meta != nil {
		agentID = stored.Meta.AgentID
		agentType = stored.Meta.AgentType
		username = stored.Meta.Username
		createdAt = stored.Meta.CreatedAt
		headerSessionID = stored.Meta.SessionID
		continuedFromSessionID = stored.Meta.ContinuedFromSessionID
		nativeSessions, stoppedAt = recordingCarrierFields(sessionDir, stored)
	}
	// Crash-safe carrier read: a recording written by an older writer can fail
	// to parse into StoreMeta while its raw first line still carries the ID.
	if headerSessionID == "" {
		headerSessionID = session.ReadHeaderSessionID(rawPath)
	}

	// session names are YYYY-MM-DDTHH-MM-<username>-<agentID>
	parts := strings.Split(sessionName, "-")
	if agentID == "" && len(parts) >= 2 {
		agentID = parts[len(parts)-1]
	}
	if username == "" && len(parts) >= 3 {
		username = parts[len(parts)-2]
	}

	// Resolve through the chokepoint WITH the header-carried ID. Passing empty
	// arguments mints a fresh ses_ on every synthesis, rotating an identity the
	// recording already had — exactly what ResolveOrMintSessionID exists to stop.
	return lfs.NewSessionMeta(sessionName, username, agentID, agentType, createdAt).
		SessionID(session.ResolveOrMintSessionID("", headerSessionID)).
		ContinuedFromSessionID(continuedFromSessionID).
		StopReason(session.StopReasonRecovered).
		NativeSessions(nativeSessions).
		StoppedAt(session.ResolveStoppedAt(stoppedAt, rawPath, time.Now())).
		Build()
}

// recordingCarrierFields returns the native session ids and the requested
// stop time for a session being finalized by the daemon, from the two
// carriers it may still have: a .recording.json that has not been cleared
// yet (wins — it is the live source), else the raw.jsonl header a CLI door
// stamped before clearing it. Either may be absent; a nil stop time means
// "no door recorded one" and the caller falls through ResolveStoppedAt.
func recordingCarrierFields(sessionDir string, stored *session.StoredSession) ([]lfs.NativeSession, *time.Time) {
	var nativeSessions []lfs.NativeSession
	var stoppedAt *time.Time
	if state, err := session.ReadRecordingStateFile(sessionDir); err == nil && state != nil {
		nativeSessions = state.NativeSessions
		stoppedAt = state.StoppedAt
	}
	if stored != nil && stored.Meta != nil {
		if len(nativeSessions) == 0 {
			nativeSessions = stored.Meta.NativeSessions
		}
		if stoppedAt == nil {
			stoppedAt = stored.Meta.StoppedAt
		}
	}
	return nativeSessions, stoppedAt
}

// runGit executes a git command in the ledger directory.
//
// Pins the locale so git's error text in logs stays stable and grep-able
// regardless of the daemon host's language settings.
func (h *SessionFinalizeHandler) runGit(repoPath string, args ...string) error {
	// core.excludesFile= drops the coworker's personal global gitignore: the
	// Ledger is ox-owned, and a global "*.gz" there made `git add` refuse the
	// session's trace files and fail every finalize on that machine. The
	// Ledger's own .gitignore still applies.
	fullArgs := append([]string{"-C", repoPath, "-c", "core.excludesFile="}, args...)
	// the daemon's context: shutdown kills a stuck git instead of waiting on it
	cmd := exec.CommandContext(h.rootContext(), "git", fullArgs...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "LANG=C")
	cmd.WaitDelay = 2 * time.Second // a killed git's children may keep the pipes open

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %s: %w", args[0], strings.TrimSpace(string(out)), err)
	}
	return nil
}

// --- helpers ---

// copySessionFile replaces dst atomically so an interrupted backup cannot
// leave a partial cache file that detection would prefer over the source.
// Session content stays owner-only, including when an existing copy is replaced.
func copySessionFile(src, dst string) error {
	content, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return fileutil.AtomicWriteBytes(dst, content, 0o600)
}

// extractPayload type-asserts the work item payload.
func extractPayload(item *WorkItem) (*SessionFinalizePayload, error) {
	if item.Payload == nil {
		return nil, fmt.Errorf("nil payload for item %s", item.ID)
	}
	p, ok := item.Payload.(*SessionFinalizePayload)
	if !ok {
		return nil, fmt.Errorf("unexpected payload type %T for item %s", item.Payload, item.ID)
	}
	return p, nil
}

// The `method` values isStaleRecording returns, naming the EVIDENCE behind its
// verdict. Callers that only need "should this be finalized" read `stale`;
// callers that need to know how strong the evidence is compare the method.
//
// Only stalenessPIDDead rests on an actual liveness check: a PID was available
// and kill(pid, 0) refused it, or the process holding it started at another
// time than the one recorded in parent_start_time. That check reads ANY signal
// error as death, which on Unix means ESRCH (gone) or EPERM — and EPERM can
// only arise here from PID reuse by another user's process, in which case the
// original owner is gone too.
//
// stalenessTimeThreshold is the opposite: it fires precisely when there was no
// PID to ask (unreadable/unparseable marker, or a legacy marker predating
// parent_pid with no daemon state to fall back on), so it means "nobody could
// be asked, and it has been a long time" — never "the owner died".
const (
	stalenessPIDDead = "pid_dead"
	// stalenessStopDeferred: a stop that could not finish handed its tail to
	// recovery (StoppedAt set, FinalDrainPending), whatever its owner does
	stalenessStopDeferred = "stop_deferred"
	stalenessPIDDeadGrace = "pid_dead_grace_period"
	stalenessPIDAlive     = "pid_alive"
	// stalenessOwnerIdle: a Claude owner is alive but no hook has fired past
	// the threshold; finalize it and let its next prompt continue it
	stalenessOwnerIdle      = "owner_idle"
	stalenessTimeThreshold  = "time_threshold"
	stalenessTimeNotReached = "time_not_reached"
)

// idleSince is how long a recording has gone without a hook: since its last
// one, else since it started, else since its marker was written.
func idleSince(startedAt time.Time, lastHookAt *time.Time, info os.FileInfo) time.Duration {
	switch {
	case lastHookAt != nil:
		return time.Since(*lastHookAt)
	case !startedAt.IsZero():
		return time.Since(startedAt)
	default:
		return time.Since(info.ModTime())
	}
}

// isStaleRecording reads a .recording.json file and determines if the recording
// is abandoned. Checks PID liveness first (instant detection), then falls back
// to the 24h staleRecordingThreshold.
//
// pidLookup is an optional function that returns the parent PID for a given agent ID
// from daemon in-memory state. Used as fallback when .recording.json predates the
// ParentPID field (rollout compat). Pass nil if unavailable.
func isStaleRecording(recPath string, info os.FileInfo, pidLookup func(string) int, logger *slog.Logger) (stale bool, age time.Duration, method string) {
	data, err := os.ReadFile(recPath)
	if err != nil {
		// can't read file — fall back to mod time
		age = time.Since(info.ModTime())
		if age > staleRecordingThreshold {
			return true, age, stalenessTimeThreshold
		}
		return false, age, stalenessTimeNotReached
	}

	var state struct {
		StartedAt       time.Time  `json:"started_at"`
		AgentID         string     `json:"agent_id"`
		ParentPID       int        `json:"parent_pid"`
		ParentStartTime int64      `json:"parent_start_time"` // set only under disposable_machine
		AdapterName     string     `json:"adapter_name"`
		LastHookAt      *time.Time `json:"last_hook_at,omitempty"`
		StoppedAt       *time.Time `json:"stopped_at,omitempty"`
		// FinalDrainPending with StoppedAt is a stop that could not finish and
		// was handed to recovery
		FinalDrainPending bool   `json:"final_drain_pending,omitempty"`
		WorkspacePath     string `json:"workspace_path,omitempty"`
		PublishingMode    string `json:"publishing_mode,omitempty"`
	}
	if jsonErr := json.Unmarshal(data, &state); jsonErr != nil {
		age = time.Since(info.ModTime())
		if age > staleRecordingThreshold {
			return true, age, stalenessTimeThreshold
		}
		return false, age, stalenessTimeNotReached
	}

	// determine age
	age = time.Since(info.ModTime())
	if !state.StartedAt.IsZero() {
		age = time.Since(state.StartedAt)
	}
	if state.AdapterName == "cursor" {
		if state.StoppedAt != nil {
			return true, age, "native_end_pending"
		}
		if state.LastHookAt != nil {
			age = time.Since(*state.LastHookAt)
		}
		return age > staleRecordingThreshold, age, "cursor_inactivity"
	}

	// A stop that could not finish (StoppedAt, its tail still owed) is recovery's
	// to finish whether or not its owner is alive: the owner may stay open for
	// hours, and nothing it writes after the stop is captured. Eligible for the
	// periodic scan on this alone, for every adapter; the capture lock and the
	// source checks still apply when it is recovered.
	if state.StoppedAt != nil && state.FinalDrainPending {
		return true, age, stalenessStopDeferred
	}

	// try PID from .recording.json first, then fall back to daemon in-memory PID
	pid := state.ParentPID
	if pid > 0 {
		logger.Debug("recording PID from marker", "pid", pid, "session", filepath.Base(recPath))
	}
	if pid <= 0 && pidLookup != nil && state.AgentID != "" {
		pid = pidLookup(state.AgentID)
		if pid > 0 {
			logger.Debug("recording PID from daemon lookup", "pid", pid, "agent_id", state.AgentID)
		}
	}

	// if we have a PID, check liveness — dead process = stale immediately,
	// live process = never stale (wait for next cycle)
	if pid > 0 {
		p, procErr := os.FindProcess(pid)
		if procErr != nil || p.Signal(syscall.Signal(0)) != nil || proc.IsReused(pid, state.ParentStartTime) {
			// grace period: young recordings with dead PIDs may have stored a
			// transient shell PID. Don't mark stale until grace period expires.
			if age < session.GhostGracePeriod {
				logger.Debug("recording process dead but within grace period, skipping", "pid", pid, "age", age)
				return false, age, stalenessPIDDeadGrace
			}
			logger.Debug("recording process dead, marking stale", "pid", pid, "age", age)
			return true, age, stalenessPIDDead
		}
		// Claude's desktop app keeps each sidebar session's process alive
		// with no SessionEnd, so a live owner idle past the threshold is
		// finalized; its next prompt continues it (sageox/ox#2115). One
		// started under manual publishing stays: a continuation would not
		// carry that choice.
		if state.AdapterName == "claude-code" && state.PublishingMode != config.SessionPublishingManual && session.OwnerIdleFinalizes(state.WorkspacePath) {
			if idle := idleSince(state.StartedAt, state.LastHookAt, info); idle > session.OwnerIdleFinalizeAfter {
				logger.Debug("recording process alive but idle, marking stale", "pid", pid, "idle", idle)
				return true, idle, stalenessOwnerIdle
			}
		}
		logger.Debug("recording process alive, skipping", "pid", pid)
		return false, age, stalenessPIDAlive
	}

	logger.Debug("no PID available, using time threshold", "session", filepath.Base(recPath))

	// fall back to time-based threshold
	if age > staleRecordingThreshold {
		logger.Debug("recording exceeded stale threshold", "age", age, "threshold", staleRecordingThreshold)
		return true, age, stalenessTimeThreshold
	}
	logger.Debug("recording within stale threshold", "age", age, "threshold", staleRecordingThreshold)
	return false, age, stalenessTimeNotReached
}

// missingArtifacts returns the list of required artifacts not present in sessionDir.
func missingArtifacts(sessionDir string) []string {
	var missing []string
	for _, name := range requiredArtifacts {
		if _, err := os.Stat(filepath.Join(sessionDir, name)); os.IsNotExist(err) {
			missing = append(missing, name)
		}
	}
	return missing
}

// workNoLongerNeeded reports whether a session that was previously enqueued
// for finalization no longer needs the work — typically because a concurrent
// path (CLI regenerate / push-summary / a prior finalize) already wrote the
// artifacts. Re-checks the same predicates Detect() uses so the answers
// stay consistent.
//
// Returns true ONLY when ALL of the following hold:
//   - All required artifacts exist (no missing)
//   - No .needs-summary marker
//   - The on-disk summary.json has substantive content (not a failure-
//     marker stub from an earlier round we'd just overwrite again)
//
// The substantive-summary check uses internal/session.IsStubSummary's
// inverse: a daemon failure-marker stub has ScoreReason set, which
// IsStubSummary considers "not a stub" — but we want to RE-finalize those
// because they're known-bad. So we explicitly look for non-empty Title.
//
// Exception: a meta.json carrying SummaryStatus=="unrecoverable" is
// terminal — the daemon already exhausted MaxSummaryAttempts on it
// and further retries would just burn tokens. Treat unrecoverable as
// "work no longer needed" even when title is empty.
// shouldRetryEmptySummary reports whether a session whose artifact files
// all exist on disk is actually a failure-marker stub from a prior daemon
// summarization run, and is therefore eligible for an LLM retry.
//
// The signature of this state:
//   - All required artifacts present (caller already established this).
//   - No `.needs-summary` marker (CLI didn't punt — daemon ran and "completed").
//   - meta.SummaryStatus is NOT "unrecoverable" (terminal failures stay terminal;
//     bounded by lfs.MaxSummaryAttempts).
//   - meta.SummaryAttempts < lfs.MaxSummaryAttempts (haven't burned the budget).
//   - summary.json has empty/whitespace-only title (autofix can't recover meta
//     from this either — only an LLM rerun can produce content).
//
// Returns false (don't enqueue) if any of the above is wrong, including
// the meta.json being unreadable — better to skip a confusing session
// than enqueue work the worker will then refuse via workNoLongerNeeded.
func (h *SessionFinalizeHandler) shouldRetryEmptySummary(sessionDir string) bool {
	meta, err := lfs.ReadSessionMeta(sessionDir)
	if err != nil || meta == nil {
		return false
	}
	if meta.SummaryStatus == sessionsummary.SummaryStatusUnrecoverable {
		return false
	}
	if meta.SummaryAttempts >= lfs.MaxSummaryAttempts {
		return false
	}
	// If meta.title is already populated, autofix or a prior good run
	// already settled this session — nothing to retry.
	if strings.TrimSpace(meta.Title) != "" {
		return false
	}
	// summary.json must exist (caller said missing == 0) and have an
	// empty title. An empty title here is the LLM-retry signal; a
	// non-empty title is the autofix-can-recover-meta signal handled
	// separately by checkSessionMetaTitles.
	data, err := os.ReadFile(filepath.Join(sessionDir, "summary.json"))
	if err != nil {
		return false
	}
	var head struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return false
	}
	return strings.TrimSpace(head.Title) == ""
}

// publicationRefusedMarker sits in a ledger-cache session folder whose upload
// the secret guard refused. It holds the folder's refusalFingerprint from just
// before that attempt staged it. Under the same rules the guard refuses
// unchanged bytes again, so Detect skips the session while the fingerprint
// still matches: a file added or removed, or a change in any file's size or
// modification time, re-queues it; a rule change alone does not. Like every
// dotfile there, stageSessionInLedger never copies it to the Ledger.
const publicationRefusedMarker = ".publication-refused"

// refusalFingerprint lists each file directly in dir with its size and mtime.
// It skips dotfiles and trace files: staging leaves both out of the copy the
// guard scans, and prepareTraces can rewrite the trace files on any attempt.
func refusalFingerprint(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || pipeline.IsTraceFile(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "%s %d %d\n", e.Name(), info.Size(), info.ModTime().UnixNano())
	}
	return b.String(), nil
}

// MarkPublicationRefusedForTest records a secret guard refusal of dir's
// current files, as a refused publication attempt does.
func MarkPublicationRefusedForTest(dir string) error {
	fingerprint, err := refusalFingerprint(dir)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, publicationRefusedMarker), []byte(fingerprint), 0o644)
}

// IsPublicationRefusedInLedger reports whether sessionName has an active
// secret-guard publication refusal marker in any local cache directory for
// ledgerPath. It inspects only local caches, never the git-tracked sessions/
// tree.
func IsPublicationRefusedInLedger(ledgerPath, sessionName string) bool {
	if ledgerPath == "" || sessionName == "" {
		return false
	}
	for _, base := range session.HeldSessionDirs(ledgerPath) {
		if base != "" && refusedUnchanged(filepath.Join(base, sessionName)) {
			return true
		}
	}
	return false
}

func markPublicationRefused(dir, fingerprint string, logger *slog.Logger) {
	if err := os.WriteFile(filepath.Join(dir, publicationRefusedMarker), []byte(fingerprint), 0o644); err != nil {
		logger.Warn("could not record the secret guard refusal; the session will be retried", "dir", dir, "err", err)
	}
}

// refusedUnchanged reports whether the secret guard refused the session in dir
// and its refusalFingerprint still matches the one recorded then. It fails
// closed like session.IsHeld: only an absent marker (fs.ErrNotExist or
// ENOTDIR) or a changed fingerprint counts as not refused; any unreadable
// marker or fingerprint error is treated as refused.
func refusedUnchanged(dir string) bool {
	refused, err := os.ReadFile(filepath.Join(dir, publicationRefusedMarker))
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)
	}
	current, err := refusalFingerprint(dir)
	if err != nil {
		return true
	}
	return current == string(refused)
}

// isDownloadedCopy reports whether a ledger-cache folder is a read-only copy
// of a session someone downloaded to read, rather than this machine's
// unfinished work (GH #1107).
//
// The finalize scan otherwise treats every folder in the ledger cache as
// pending work. A download has the same shape — a real raw.jsonl and no
// summary.json, which is a plain git file and never downloaded — so the scan
// re-summarized it and pushed the new title and summary over the one the
// team already had.
//
// In order:
//  1. Outside the ledger cache: not a download.
//  2. Own meta.json or a .needs-summary request: this machine's work — a push
//     that has not landed, a `session stop`, a recovery, or a retry.
//  3. Download marker: a download.
//  4. summary.json present: not a download (downloads never fetch it).
//  5. The ledger's meta.json shows a summary was already attempted: a download
//     made before the marker existed. Unreadable counts as attempted, matching
//     the scan's fail-closed rule for unreadable meta. Absent means the session
//     has not reached the ledger yet, so the folder is local work.
func isDownloadedCopy(sessionDir, ledgerPath string) bool {
	if ledgerPath == "" || !isInLedgerCacheDir(sessionDir, ledgerPath) {
		return false
	}
	if _, err := os.Lstat(filepath.Join(sessionDir, "meta.json")); err == nil {
		return false
	}
	if session.HasNeedsSummaryMarker(sessionDir) {
		return false
	}
	if lfs.HasDownloadedMarker(sessionDir) {
		return true
	}
	if _, err := os.Lstat(filepath.Join(sessionDir, artifactSummJSON)); err == nil {
		return false
	}
	ledgerMeta, err := lfs.ReadSessionMeta(filepath.Join(ledgerPath, "sessions", filepath.Base(sessionDir)))
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return summaryAttempted(ledgerMeta)
}

// summaryAttempted reports whether a ledger meta.json records a summary
// attempt: a title, or a status the finalize worker writes after running.
// A draft placeholder never carries either (ADR-029).
func summaryAttempted(meta *lfs.SessionMeta) bool {
	if meta == nil || meta.IsDraft() {
		return false
	}
	if strings.TrimSpace(meta.Title) != "" {
		return true
	}
	switch meta.SummaryStatus {
	case sessionsummary.SummaryStatusOK,
		sessionsummary.SummaryStatusFailedValidation,
		sessionsummary.SummaryStatusUnrecoverable:
		return true
	}
	return false
}

func (h *SessionFinalizeHandler) workNoLongerNeeded(sessionDir, ledgerPath string) bool {
	// A read-only download can appear between Detect and processing.
	if isDownloadedCopy(sessionDir, ledgerPath) {
		return true
	}
	if len(missingArtifacts(sessionDir)) > 0 {
		return false
	}
	if session.HasNeedsSummaryMarker(sessionDir) {
		return false
	}
	// Terminal-state check: meta.json may already record this session as
	// unrecoverable after exceeding MaxSummaryAttempts. Stop retrying.
	if meta, err := lfs.ReadSessionMeta(sessionDir); err == nil && meta != nil {
		if meta.SummaryStatus == sessionsummary.SummaryStatusUnrecoverable {
			return true
		}
	}
	// Read summary.json; if it has a non-empty title, treat the work as
	// done. An empty-title summary indicates either a never-finalized
	// session (impossible at this point — missingArtifacts would have
	// caught it) or a daemon failure-marker stub that should be redone.
	data, err := os.ReadFile(filepath.Join(sessionDir, "summary.json"))
	if err != nil {
		return false
	}
	var head struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return false
	}
	return strings.TrimSpace(head.Title) != ""
}

// convertStoredEntries converts []map[string]any from StoredSession to []session.Entry.
func convertStoredEntries(stored []map[string]any) []session.Entry {
	// delegate to shared conversion, then map sessionsummary.Entry → session.Entry
	ssEntries := sessionsummary.EntriesFromRaw(stored)
	entries := make([]session.Entry, len(ssEntries))
	for i, e := range ssEntries {
		entries[i] = session.Entry{
			Timestamp:  e.Timestamp,
			Type:       session.EntryType(e.Type),
			Content:    e.Content,
			ToolName:   e.ToolName,
			ToolInput:  e.ToolInput,
			ToolOutput: e.ToolOutput,
		}
	}
	return entries
}

// invalidLeakedTypes are internal Claude Code types that should never appear
// in processed session data. Their presence indicates an adapter bug.
var invalidLeakedTypes = map[string]bool{
	"queue-operation":       true,
	"file-history-snapshot": true,
	"progress":              true,
	"summary":               true,
	"last-prompt":           true,
}

// validateStoredEntries checks stored session entries for data quality issues.
// Returns a list of warning strings. Logs each issue at appropriate level.
func validateStoredEntries(entries []map[string]any, logger *slog.Logger) []string {
	var warnings []string
	counts := make(map[string]int)

	for _, entry := range entries {
		entryType, _ := entry["type"].(string)
		counts[entryType]++

		if invalidLeakedTypes[entryType] {
			msg := fmt.Sprintf("internal type %q leaked into raw.jsonl (adapter bug)", entryType)
			warnings = append(warnings, msg)
			logger.Warn(msg, "type", entryType)
			if len(warnings) > 20 {
				break
			}
		}
	}

	if counts["user"] == 0 && len(entries) > 5 {
		msg := "no user messages in session — may be missing human prompts"
		warnings = append(warnings, msg)
		logger.Info(msg)
	}

	return warnings
}

// stampCarrierBeforeReclaim appends the recording's native session ids and
// stop time to raw.jsonl as a footer record, for the paths that leave the
// captured file as it is and then remove the marker: once the marker is
// gone, that footer is the only place the finalize handler can still read
// the two fields from. Appended, never rewritten — the tail watcher may
// still hold the file open. Best-effort: a legacy state carries no ids, an
// LFS pointer is never appended to, and ResolveStoppedAt still finds a stop
// time downstream when the stamp fails.
func stampCarrierBeforeReclaim(logger *slog.Logger, sessionDir, rawPath string, state *session.RecordingState) {
	if lfs.IsPointerFile(rawPath) {
		return
	}
	stoppedAt := session.ResolveStoppedAt(state.StoppedAt, rawPath, time.Now())
	// A reclaimed recording has no live stop observation. Later recordings can
	// share this native spool, so never turn its current EOF into an old stop.
	// Preserve a durable boundary when present; otherwise traces fail closed.
	if err := session.StampRawCarrier(rawPath, session.CarrierStamp{
		NativeSessions: state.NativeSessions,
		StoppedAt:      stoppedAt,
		TraceCapture:   state.Trace,
	}); err != nil {
		logger.Debug("could not stamp raw.jsonl carrier before reclaim", "session_dir", sessionDir, "err", err)
	}
}

// rawCarriesRecordingState reports whether the fields that disappear with the
// recording marker are already durable in raw.jsonl. Cursor finalization is
// retryable after its atomic rewrite, so the retry must not append the same
// carrier footer again. A failed first stamp still returns false and retries it.
func rawCarriesRecordingState(rawPath string, state *session.RecordingState) bool {
	stored, err := session.ReadSessionFromPath(rawPath)
	if err != nil || stored == nil || stored.Meta == nil || stored.Meta.StoppedAt == nil {
		return false
	}
	if state.StoppedAt != nil && !stored.Meta.StoppedAt.Equal(state.StoppedAt.UTC()) {
		return false
	}
	if len(state.NativeSessions) > 0 && !slices.Equal(stored.Meta.NativeSessions, state.NativeSessions) {
		return false
	}
	return state.Trace == nil || reflect.DeepEqual(stored.Meta.TraceCapture, state.Trace)
}

// sessionQuarantined checks persisted source bindings too, so recordings from
// older discovery code cannot bypass quarantine at publication time.
func sessionQuarantined(sessionDir string) bool {
	state, err := session.ReadRecordingStateFile(sessionDir)
	return err == nil && state != nil && session.CheckNativeSourceBinding(state) != nil
}

// logOwedTailLookup logs one pass's lookup of the transcript an owed tail
// needs, with ids only: the outcome says whether the marker stays.
func logOwedTailLookup(logger *slog.Logger, state *session.RecordingState, outcome string) {
	args := []any{"agent_id", state.AgentID, "session_id", state.SessionID, "agent_session_id", state.AgentSessionID,
		"adapter", state.AdapterName, "outcome", outcome}
	if outcome == "adapter_unavailable" || outcome == "lookup_failed" {
		logger.Warn("recovery: owed tail transcript lookup; keeping the marker", args...)
		return
	}
	logger.Info("recovery: owed tail transcript lookup", args...)
}

// owesFinalDrain reports whether the recording marker at recPath owes its
// transcript's tail a read (session.RecordingState.FinalDrainPending): such a
// marker stays until recovery drains the tail. A marker that cannot be read
// or parsed is an error, never "owes nothing": an age that calls it stale
// says nothing about what it owes. A marker already gone owes nothing.
func owesFinalDrain(recPath string) (bool, error) {
	data, err := os.ReadFile(recPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read recording marker: %w", err)
	}
	var owed struct {
		FinalDrainPending bool `json:"final_drain_pending"`
	}
	if err := json.Unmarshal(data, &owed); err != nil {
		return false, fmt.Errorf("parse recording marker: %w", err)
	}
	return owed.FinalDrainPending, nil
}

// recoverRawFromSessionFile recovers missing capture and drains a dead tail
// recording from its persisted cursor. The watcher must be stopped first.
// false, nil means the source was verified empty; errors leave the marker and
// captured data intact so finalization can retry without losing the native tail.
func recoverRawFromSessionFile(logger *slog.Logger, recPath, sessionDir, rawPath string, fallbackProjectRoot ...string) (bool, error) {
	return recoverRawReadTo(logger, recPath, sessionDir, rawPath, nil, fallbackProjectRoot...)
}

// nativeRead is where a recovery's native read stopped, and in which
// transcript; Done is false when it read none.
type nativeRead struct {
	File   string
	Offset int64
	Done   bool
}

// recoverRawReadTo is recoverRawFromSessionFile that also reports, in readTo,
// the transcript and offset its native read confirmed.
func recoverRawReadTo(logger *slog.Logger, recPath, sessionDir, rawPath string, readTo *nativeRead, fallbackProjectRoot ...string) (bool, error) {
	data, err := os.ReadFile(recPath)
	if err != nil {
		return false, fmt.Errorf("read recording state: %w", err)
	}
	parsed, err := session.ParseRecordingState(recPath, data)
	if err != nil {
		return false, fmt.Errorf("parse recording state: %w", err)
	}
	state := *parsed
	// parsing may have rewritten a stale tail; the concurrent-change check at the
	// end of recovery must compare against the repaired bytes, not the damaged ones.
	if data, err = os.ReadFile(recPath); err != nil {
		return false, fmt.Errorf("read recording state: %w", err)
	}
	// Checked before the journal settles: a quarantined recording is kept
	// exactly as it is, and settling would roll back or rewrite raw.jsonl.
	if err := session.CheckNativeSourceBinding(&state); err != nil {
		return false, err
	}
	// A pending CLI upload with a matching digest has already finalized this
	// raw capture. Replaying native capture or adding a footer would invalidate
	// the saved publication ID, which doctor needs to finish the same upload.
	if session.PendingUploadID(sessionDir) != "" {
		return session.HasSubstantiveEntries(rawPath), nil
	}
	if state.AdapterName == "cursor" {
		adapter, err := adapters.GetAdapter("cursor")
		if err != nil {
			return false, fmt.Errorf("adapter-missing: Cursor adapter is unavailable")
		}
		reader, ok := adapter.(adapters.IncrementalReader)
		if !ok {
			return false, fmt.Errorf("adapter-missing: Cursor incremental reader is unavailable")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return false, fmt.Errorf("resolve Cursor source home: %w", err)
		}
		// Cursor controls do not take the lifetime raw owner lock. The shared
		// capture transaction reloads the checkpoint, rechecks inactivity and
		// validates replay before it can settle a journal under append + state
		// locks. Never roll back using the pre-transaction state loaded above.
		finalState, finalBatch, err := session.FinalizeInactiveCursorCapture(context.Background(), state.WorkspacePath, sessionDir, home, reader, time.Now().Add(-staleRecordingThreshold))
		// the final drain's bytes are committed even when finalization must wait
		// for Cursor's export, and no later drain reads them again (C8); the
		// step declares and logs a batch the stream could not take
		_, _ = spoolCommitted(logger, sessionDir, state.WorkspacePath, finalBatch)
		if err != nil {
			return false, err // pending native writes retain raw and marker
		}
		hasRaw := session.HasSubstantiveEntries(rawPath)
		if hasRaw && !rawCarriesRecordingState(rawPath, finalState) {
			// Cursor's final rewrite owns its durable capture boundary. Carry
			// the native IDs, stop time, and trace snapshot before the caller
			// removes the recording marker.
			stampCarrierBeforeReclaim(logger, sessionDir, rawPath, finalState)
		}
		return hasRaw, nil
	}

	// A capture that died mid-batch leaves raw.jsonl.append.json beside the
	// transcript. Settle it against the persisted cursor before anything reads
	// raw.jsonl, as the hook, stop, recover and watcher paths do: roll back an
	// unacknowledged batch or confirm a committed one, then drop the journal.
	// An unprovable journal fails closed and defers this recovery.
	if err := session.RecoverRawAppendAt(rawPath, state.SourceOffset, state.TranscriptEpoch); err != nil {
		return false, fmt.Errorf("recover capture batch journal: %w", err)
	}

	hasRaw := session.HasSubstantiveEntries(rawPath)
	// A final drain that never finished (FinalDrainPending) leaves the native
	// tail unread, even when a hook persisted StoppedAt and the captured file
	// holds turns: no shortcut below that finalizes the captured file as it is
	// may take it. Recovery drains the tail from the persisted cursor, after
	// the source checks, or fails and keeps the marker for a later pass.
	owesTail := state.FinalDrainPending
	stopped := state.StoppedAt != nil && !owesTail
	if stopped || (!owesTail && hasRaw && state.WatchMode != "tail" && state.AdapterName != "claude-code") {
		if hasRaw {
			stampCarrierBeforeReclaim(logger, sessionDir, rawPath, &state)
		}
		return hasRaw, nil // CLI stop already selected and masked the recording
	}
	if lfs.IsPointerFile(rawPath) {
		return false, fmt.Errorf("cannot recover into an LFS pointer")
	}

	// Keep every existing metadata/entry field. A decoder error is fatal:
	// silently skipping malformed captured data would lose it on the rewrite.
	var header, footer map[string]any
	var captured []map[string]any
	if f, openErr := os.Open(rawPath); openErr == nil {
		defer f.Close()
		dec := json.NewDecoder(f)
		for {
			var entry map[string]any
			if err := dec.Decode(&entry); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return false, fmt.Errorf("read captured session: %w", err)
			}
			if _, isMeta := entry["_meta"]; isMeta || entry["type"] == "header" {
				header = entry
			} else if entry["type"] == "footer" {
				footer = entry
			} else {
				captured = append(captured, entry)
			}
		}
		if err := f.Close(); err != nil {
			return false, fmt.Errorf("close captured session: %w", err)
		}
	} else if !errors.Is(openErr, os.ErrNotExist) {
		return false, fmt.Errorf("open captured session: %w", openErr)
	}

	meta, _ := header["_meta"].(map[string]any)
	if header["type"] == "header" {
		meta, _ = header["metadata"].(map[string]any)
	}
	if recovered, _ := meta["recovered"].(bool); recovered {
		// Recovery atomically committed its content and mask before a crash
		// left the old marker behind. Do not import or mask those entries twice.
		return len(captured) > 0, nil
	}
	if state.AdapterName == "" {
		if owesTail {
			return false, fmt.Errorf("cannot drain the owed tail of a recording with no adapter")
		}
		return hasRaw, nil
	}
	repoRoot := state.WorkspacePath
	if state.AdapterName == "pi" && !filepath.IsAbs(repoRoot) {
		return false, fmt.Errorf("cannot establish repository for legacy Pi recording")
	}
	if state.AdapterName == "claude-code" && repoRoot == "" {
		// Old markers omitted WorkspacePath. Only use the daemon's project
		// when the captured header binds it to the same repo ID; a native
		// source path or session filename alone cannot establish ownership.
		if len(fallbackProjectRoot) > 0 && filepath.IsAbs(fallbackProjectRoot[0]) {
			if headerRepoID, ok := meta["repo_id"].(string); ok && headerRepoID != "" && headerRepoID == config.GetRepoID(fallbackProjectRoot[0]) {
				repoRoot = fallbackProjectRoot[0]
			}
		}
		if repoRoot == "" {
			headerRepoID, _ := meta["repo_id"].(string)
			if hasRaw && state.WatchMode != "tail" && headerRepoID == "" && !owesTail {
				// the header names no repository, so nothing proves this capture
				// foreign and nothing can recheck it: finalize what the hooks
				// wrote, as before. A header that names another repository is
				// the opposite of a missing one and is held for review below.
				logger.Warn("legacy Claude hook capture has no repository to recheck; finalizing it", "session_dir", sessionDir)
				stampCarrierBeforeReclaim(logger, sessionDir, rawPath, &state)
				return hasRaw, nil
			}
			return false, fmt.Errorf("cannot establish repository for legacy Claude recording")
		}
	}
	if state.AdapterName == "claude-code" && hasRaw && state.WatchMode != "tail" && !owesTail {
		// A dead hook-mode recording. Every batch in raw.jsonl was ownership-
		// checked as a hook appended it, so the captured file is finalized
		// unless the native source PROVES the session crossed repositories.
		// A source that cannot be rechecked (transcript pruned, worktree
		// archived, a visited directory deleted) is not proof: refusing to
		// finalize on that would strand validated data behind a retry loop
		// that can never succeed.
		if err := recheckClaudeHookSource(&state, repoRoot, sessionDir); errors.Is(err, claudesource.ErrUntrustedSource) {
			return false, fmt.Errorf("validate Claude hook source before finalization: %w", err)
		} else if err != nil {
			logger.Warn("native Claude source not rechecked; finalizing the validated capture", "session_dir", sessionDir, "err", err)
		}
		stampCarrierBeforeReclaim(logger, sessionDir, rawPath, &state)
		return hasRaw, nil
	}
	// A hook recording that stopped owing its tail before any hook found its
	// transcript (the lookup failed, or no adapter answered) looks it up again
	// here, by its native session ID in its repository. What it finds is then
	// checked like any recovery source (path, binding, ownership, the stop)
	// before the tail is drained from the persisted cursor.
	discover := state.SessionFile == "" && state.WatchMode != "tail" && owesTail
	if state.AdapterName == "claude-code" && state.SessionFile == "" && state.WatchMode != "tail" && !discover {
		// No discovered source does not prove the session was empty. Keep the
		// marker so later recovery can retry without losing the native identity.
		return false, fmt.Errorf("cannot verify undiscovered Claude hook source before finalization")
	}
	adapter, err := adapters.GetAdapter(state.AdapterName)
	if err != nil {
		if discover {
			logOwedTailLookup(logger, &state, "adapter_unavailable")
		}
		return false, fmt.Errorf("resolve recovery adapter: %w", err)
	}
	lookedUp := state.SessionFile == ""
	if lookedUp {
		if state.WatchMode != "tail" && !discover {
			return hasRaw, nil
		}
		found, findErr := adapter.FindSessionFile(adapters.SessionLookup{
			RepoRoot: repoRoot, AgentID: state.AgentID,
			Since: state.StartedAt.Add(-5 * time.Minute), AgentSessionID: state.AgentSessionID,
			StartedAt: state.StartedAt,
		})
		switch {
		case discover && (errors.Is(findErr, adapters.ErrSessionNotFound) || findErr == nil && found == ""):
			// the lookup completed and found none: the agent never wrote a
			// transcript, so no tail is owed and the captured file stands
			logOwedTailLookup(logger, &state, "none")
			stampCarrierBeforeReclaim(logger, sessionDir, rawPath, &state)
			return hasRaw, nil
		case findErr != nil:
			if discover {
				logOwedTailLookup(logger, &state, "lookup_failed")
			}
			return false, fmt.Errorf("find native session for recovery: %w", findErr)
		case found == "":
			return false, adapters.ErrSessionNotFound
		}
		state.SessionFile = found
		if discover {
			logOwedTailLookup(logger, &state, "found")
		}
	}
	if state.WatchMode == "tail" || discover {
		home, err := os.UserHomeDir()
		if err != nil {
			return false, fmt.Errorf("resolve session source home: %w", err)
		}
		state.SessionFile, err = adapters.SafeSessionFilePath(state.AdapterName, state.SessionFile, home)
		if err != nil {
			return false, fmt.Errorf("validate recovery source: %w", err)
		}
	}

	if err := session.CheckNativeSourceBinding(&state); err != nil {
		return false, err
	}
	// a transcript the recording has read none of is read, and checked, from
	// where the recording began in it (DeriveStartBoundary)
	if _, err := session.DeriveStartBoundary(repoRoot, &state); err != nil {
		return false, fmt.Errorf("find where the recording began in its transcript: %w", err)
	}
	var sourceSnapshot os.FileInfo
	if state.AdapterName == "claude-code" {
		sourceSnapshot, err = claudesource.Snapshot(state.SessionFile)
		if err != nil {
			return false, fmt.Errorf("stat native session before recovery: %w", err)
		}
	}
	var rawEntries []adapters.RawEntry
	// An owed tail whose cursor is already past the transcript's end names no
	// place in it: the transcript was compacted or rewritten after the
	// capture. Read from that cursor, a reader starts over and replays every
	// captured turn; it is read whole instead, and only what is newer than the
	// newest captured turn is new (RawWriter.ReconcileCompactedTail). Its
	// positions are rebased here, as the stop's own drain rebases them.
	//
	// The same holds for a transcript replaced under a cursor that still lies
	// inside it: bytes that moved before the cursor (the persisted
	// session.CursorMark no longer matches) leave it mid-record or in other
	// content, and a reader replays from the start. That is checked for any
	// recovery that reads from a captured cursor; a transcript that cannot be
	// read to tell defers it, keeping the marker.
	//
	// The transcript is pinned BEFORE the cursor is checked, and the check
	// then reads the same bytes the pin took: a replacement between the two
	// would otherwise be pinned as the baseline of a read from a cursor it
	// moved, and the commit would accept it. A replacement after the pin is
	// found by the commit's re-check, which defers the read.
	pinned := session.CheckTranscript(&state)
	var reconcileAfter *time.Time
	reconcileReason := ""
	if len(captured) > 0 {
		check, err := state.CheckCursor()
		if err != nil {
			return false, err
		}
		reconcileReason = state.StaleCursorReason(check, state.SourceOffset)
		if reconcileReason == session.ReasonCursorBeyondSource && !owesTail {
			reconcileReason = "" // only a stop that owes its tail is reconciled by size alone
		}
	}
	if reconcileReason != "" {
		newest, err := session.ReconcileCutoff(&state, rawPath)
		if err != nil {
			return false, err
		}
		reconcileAfter = &newest
		state.SourceOffset, state.StartOffset, state.StartOffsetKnown = 0, 0, false
		state.TranscriptEpoch++
	}
	recoveryAfterCursorCheck()
	// compared when the entries are placed: a transcript rewritten during the
	// read places nothing (session.TranscriptCheck). A reconcile reads the
	// whole transcript from 0, so it is pinned from there, rebased.
	atRead := pinned
	if reconcileAfter != nil {
		atRead = session.CheckTranscript(&state)
	}
	if reader, ok := adapter.(adapters.IncrementalReader); ok {
		offset := state.StartOffset
		// A transcript this recovery just looked up, with its cursor still at the
		// recording's start, was never read: what the cache holds came from
		// elsewhere (capture-prior), so the turns are read from that start. A
		// named transcript with its cursor at the start proves nothing: its turns
		// may be in the cache under a cursor that was lost.
		neverRead := lookedUp && state.SourceOffset == state.StartOffset
		if len(captured) > 0 && reconcileAfter == nil && !neverRead {
			if state.SourceOffset <= state.StartOffset {
				return false, fmt.Errorf("captured session has no reliable native recovery cursor")
			}
			offset = state.SourceOffset
		}
		var nextOffset int64
		rawEntries, nextOffset, err = adapters.ReadForRecording(reader, state.SessionFile, offset, state.CodexTailStart())
		if err == nil && (nextOffset < offset || (len(rawEntries) > 0 && nextOffset == offset)) {
			return false, fmt.Errorf("native recovery cursor did not advance: offset=%d returned=%d", offset, nextOffset)
		}
		if err == nil && readTo != nil {
			*readTo = nativeRead{File: state.SessionFile, Offset: nextOffset, Done: true}
		}
	} else if len(captured) == 0 {
		rawEntries, err = adapter.Read(state.SessionFile)
	} else {
		return false, fmt.Errorf("adapter does not support incremental recovery")
	}
	if err != nil {
		return false, fmt.Errorf("read native session: %w", err)
	}
	if err := session.CheckNativeSourceBinding(&state); err != nil {
		return false, err
	}
	if state.AdapterName == "claude-code" {
		// Cached paths are not permanent authorization: a live Claude session
		// can append foreign-repo turns after discovery or the last watcher poll.
		if err := validateClaudeRecoverySource(&state, repoRoot, sessionDir, sourceSnapshot); err != nil {
			return false, fmt.Errorf("validate native session before recovery: %w", err)
		}
	}

	// An Amp recording starts at its prompt's line, which the bridge wrote
	// before the prime: the offset read above already bounds it.
	_, incremental := adapter.(adapters.IncrementalReader)
	startsAtPrompt := incremental && state.AmpStartsAtPrompt()
	// a title borrows a neighbor's time: read from the start boundary on, the
	// writer places it by position instead (DecideTitlesFor below)
	titlesByPosition := session.RecordingStartedBoundary(&state)
	var filtered []adapters.RawEntry
	for _, e := range rawEntries {
		byPosition := titlesByPosition && e.Role == adapterprotocol.RoleTitle
		// A Codex tail leaves earlier calls for the guarded writer to skip,
		// so a credential result after the start still gets suppressed.
		if state.CodexTailStart().IsZero() && !byPosition && !startsAtPrompt && !e.Timestamp.IsZero() && e.Timestamp.Before(state.StartedAt) {
			continue
		}
		filtered = append(filtered, e)
	}
	entries := session.ConvertRawEntries(filtered)
	ranges := session.BuildSegmentRanges(state.Lifecycle)
	// A rebuild from scratch cannot mask a paused recording by its pause
	// ranges: they count the lines live capture wrote, and live capture writes
	// none for a repeated title, or for an entry written while paused but read
	// only after the resume. So each entry is placed instead, by where (or,
	// failing that, when) it was written (session.Place), which needs no line
	// count; one nothing places becomes a gap line, as in live capture.
	//
	// The ranges mask the captured prefix only (SkipRaw below). A turn newly
	// read in an owed tail is never masked by its sequence number: it was not
	// in the cache when a pause took its count, and an open range runs to the
	// end, so it would take every turn written before the pause that capture
	// had not yet read. Each is placed, against the saved pause and stop.
	byPlace := hasPauseHistory(state.Lifecycle)
	if len(entries) == 0 && len(ranges) == 0 {
		// An owed tail read as nothing while the transcript was rewritten (an
		// unfinished last record a reader leaves unread, say) is not an empty
		// tail: check it as a commit would, as the stop's own drain does.
		if owesTail {
			if err := atRead.Unchanged(&state); err != nil {
				return false, fmt.Errorf("owed tail read nothing: %w", err)
			}
		}
		if len(captured) == 0 {
			return false, nil
		}
		// Nothing new to import and no mask to apply: the captured file
		// stands as it is. The marker still goes away right after, so the
		// carrier has to be appended here too or a caught-up recording would
		// finalize without its native ids.
		stampCarrierBeforeReclaim(logger, sessionDir, rawPath, &state)
		return true, nil
	}

	if header == nil {
		meta = map[string]any{
			"schema_version": "1", "agent_id": state.AgentID,
			"agent_type": state.AdapterName, "started_at": state.StartedAt,
		}
		if state.SessionID != "" {
			meta["session_id"] = state.SessionID
		}
		if state.ContinuedFromSessionID != "" {
			meta["continued_from_session_id"] = state.ContinuedFromSessionID
		}
		header = map[string]any{"_meta": meta}
	}
	if meta == nil {
		return false, fmt.Errorf("captured session has an invalid metadata header")
	}
	meta["recovered"] = true
	// same hand-off as the early-return path above: the marker goes away
	// after this rewrite, so the header carries the ids and stop time
	if nativeJSON, err := json.Marshal(state.NativeSessions); err == nil && len(state.NativeSessions) > 0 {
		var generic any
		if json.Unmarshal(nativeJSON, &generic) == nil {
			meta["native_sessions"] = generic
		}
	}
	if _, has := meta["stopped_at"]; !has {
		// no door asked for this stop: the best estimate is the newest entry
		// about to be written (captured prefix or freshly drained), never the
		// sweep time that noticed the dead owner hours later
		stoppedAt := session.ResolveStoppedAt(state.StoppedAt, rawPath, time.Time{})
		// a persisted stop stands: an owed tail is drained up to it, never past
		// (session.Place), so no entry read after it moves it
		for _, e := range entries {
			if state.StoppedAt == nil && e.Timestamp.After(stoppedAt) {
				stoppedAt = e.Timestamp.UTC()
			}
		}
		if stoppedAt.IsZero() {
			stoppedAt = time.Now().UTC()
		}
		meta["stopped_at"] = stoppedAt.Format(time.RFC3339Nano)
	}

	// Atomic replacement preserves the captured prefix on any source or write
	// failure. All newly imported content passes through RawWriter's full
	// command, built-in, custom and extra-detector redaction stack.
	tmpPath := rawPath + ".tmp"
	rw, err := session.NewRawWriterTruncate(tmpPath, repoRoot)
	if err != nil {
		return false, err
	}
	defer rw.Close()
	defer os.Remove(tmpPath)
	if err := rw.WriteRaw(header); err != nil {
		return false, err
	}
	// newly read entries are decided as the live recording would have
	// decided them: by its span (nothing written before its start or while
	// paused), and titles against the title in effect where this replay
	// begins (the start's for a rebuild from scratch, the checkpoint's after
	// a captured prefix)
	seen := state.LastTitleSHA256
	if len(captured) == 0 {
		seen = session.StartTitleSeed(repoRoot, &state)
	}
	if err := rw.DecideEntriesFor(&state, seen, entries, atRead); err != nil {
		return false, err // a transcript it cannot check: retried, never placed by time
	}
	if reconcileAfter != nil {
		rw.ReconcileCompactedTail(*reconcileAfter)
		rw.SetReconcileCaptured(captured)
		rw.SetReconcileContext(rawEntries)
		rw.PrepareReconcile(entries)
	}
	headerLines := rw.Lines()
	// a masked entry is not written but is read: a paused title is seen, so
	// its unchanged repeat is not published either, and a paused credential
	// command still suppresses its result read after the pause
	for i, entry := range captured {
		if session.IsSeqExcluded(i, ranges) {
			if err := rw.SkipRaw(entry); err != nil {
				return false, err
			}
			continue
		}
		if err := rw.WriteRaw(entry); err != nil {
			return false, err
		}
	}
	// Live capture reads some calls it never writes (a credential command
	// written while paused, read after the resume) and keeps them only in the
	// checkpoint, so the native tail may hold a result whose call is in no
	// captured line: restore what the checkpoint says is still waiting.
	if err := rw.RestoreCaptureRedaction(&state, rawPath); err != nil {
		return false, err
	}
	if orphans := rw.SeedReconcileSuppression(entries); orphans > 0 {
		logger.Warn("reconcile_orphan_result_suppressed", "session_id", state.SessionID, "agent_id", state.AgentID, "results", orphans)
	}
	for i := range entries {
		if !byPlace && session.IsSeqExcluded(len(captured)+i, ranges) {
			if err := rw.SkipEntry(&entries[i]); err != nil {
				return false, err
			}
			continue
		}
		if err := rw.WriteEntry(&entries[i]); err != nil {
			return false, err
		}
	}
	// lines written, not entries handed in: a title can be decided into none
	written := rw.Lines() - headerLines
	if reconcileAfter != nil {
		logger.Info("final_drain_reconciled", "reason", reconcileReason, "session_id", state.SessionID, "agent_id", state.AgentID,
			"entries_read", len(entries), "entries_captured", len(captured), "lines_written", written)
	}
	if footer != nil {
		if err := rw.WriteRaw(footer); err != nil {
			return false, err
		}
	}
	if err := rw.CloseAndSync(); err != nil {
		return false, err
	}
	// Abort or stop may have removed/updated the marker while the adapter
	// read its source. Never resurrect an aborted session or replace CLI work.
	current, err := os.ReadFile(recPath)
	if err != nil || !bytes.Equal(data, current) {
		return false, fmt.Errorf("recording changed during native recovery")
	}
	if err := os.Rename(tmpPath, rawPath); err != nil {
		return false, fmt.Errorf("replace recovered session: %w", err)
	}
	logger.Info("recovered native session", "session_dir", sessionDir, "entries", written, "source", state.SessionFile)
	return written > 0, nil
}

// recoveryAfterCursorCheck runs between recovery's cursor check and its read; a
// variable so a test can replace the transcript in that window.
var recoveryAfterCursorCheck = func() {}

// recheckClaudeHookSource re-verifies a dead hook-mode recording's native
// source. Only an error wrapping claudesource.ErrUntrustedSource is proof of a
// foreign turn; every other error means the source could not be checked.
func recheckClaudeHookSource(state *session.RecordingState, repoRoot, sessionDir string) error {
	if state.SessionFile == "" {
		return errors.New("recording does not name a native source")
	}
	snapshot, err := claudesource.Snapshot(state.SessionFile)
	if err != nil {
		return fmt.Errorf("stat Claude hook source: %w", err)
	}
	return validateClaudeRecoverySource(state, repoRoot, sessionDir, snapshot)
}

func validateClaudeRecoverySource(state *session.RecordingState, repoRoot, sessionDir string, snapshot os.FileInfo) error {
	rec := claudesource.Recording{Start: state.StartOffset, StoodInRepo: state.StoodInRepo}
	err := claudesource.ValidateRecorded(state.SessionFile, repoRoot, state.AgentSessionID, rec, snapshot)
	if errors.Is(err, claudesource.ErrUntrustedSource) {
		state.SourceRejected = true
		state.SessionPath = sessionDir
		// under the state lock and keyed to this recording: a whole-file save of
		// the copy read earlier would revert a cursor a live capture committed
		if markErr := session.QuarantineSourceAt(sessionDir, state.SessionID, err.Error()); markErr != nil {
			return fmt.Errorf("quarantine untrusted native source: %w", errors.Join(err, markErr))
		}
	}
	return err
}

// isPIDAlive checks if a process with the given PID exists.
func isPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// maybeRunJudge runs the LLM-as-judge scorer against a validated
// summary and writes the verdict to the ledger cache when enabled. See
// SetJudgeCompleter for the activation contract.
//
// Design rationale (nuanced bits worth preserving inline):
//
//   - Absolute mode (nil reference). The daemon doesn't have a curated
//     golden corpus to compare against; judging on-merits is what's
//     actionable in the anti-entropy context.
//
//   - Cache location under ledger/.sageox/cache/summary-judge/. Follows
//     the local-only-derived-data convention documented in
//     .claude/rules/ledger-cache.md. Deliberately outside the LFS
//     allowlist (internal/lfs.ContentFiles) so it never uploads.
//
//   - Failures never block finalization. A judge timeout or malformed
//     LLM response is diagnostic noise, not a correctness issue; swallow
//     with a warn-level log so operators see it but sessions still ship.
//
//   - Uses context.Background rather than inheriting a request-scoped
//     context. The judge is fire-and-forget diagnostic work after the
//     summary has already been validated; attaching it to a ctx that
//     might get canceled when the parent work item completes would
//     cause spurious cancellations.
func (h *SessionFinalizeHandler) maybeRunJudge(sessionName, ledgerPath string, summaryResp *session.SummarizeResponse) {
	if h.judgeCompleter == nil {
		return
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("OX_SUMMARY_JUDGE"))); v != "on" && v != "1" && v != "true" && v != "yes" {
		return
	}
	if summaryResp == nil {
		return
	}

	// Construct the eval-facing Summary shape from the richer
	// SummarizeResponse. summaryeval.Summary is intentionally narrower;
	// it only scores fields the rubric covers.
	cand := summaryeval.Summary{
		Title:       summaryResp.Title,
		Summary:     summaryResp.Summary,
		KeyActions:  summaryResp.KeyActions,
		Outcome:     summaryResp.Outcome,
		TopicsFound: summaryResp.TopicsFound,
	}
	for _, a := range summaryResp.AhaMoments {
		cand.AhaMoments = append(cand.AhaMoments, summaryeval.AhaMoment{
			Seq:  a.Seq,
			Type: a.Type,
		})
	}

	j := summaryeval.NewJudge(h.judgeCompleter, summaryeval.JudgeOptions{
		ModelHint:          "haiku",
		IncludeSuggestions: true,
	})

	// Use the daemon's root context as the parent so shutdown cancels
	// judge work promptly. Without this, context.Background would
	// block daemon shutdown up to 3 minutes and trigger
	// ErrShutdownTimeout. Falls back to Background when no daemon
	// context has been installed (e.g., in tests).
	parent := h.daemonCtx
	if parent == nil {
		parent = context.Background()
	}
	// 3-minute hard ceiling — the Runner adapter already caps, but a
	// context deadline is a second layer of defense against a runner
	// that ignores its own timeout.
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()

	result, err := j.Score(ctx, sessionName, nil, cand)
	if err != nil {
		h.logger.Warn("summary judge failed, continuing without verdict",
			"session", sessionName,
			"error", err,
		)
		return
	}

	// Write verdict to cache. Errors here are operator-visible but
	// don't affect the session finalize outcome.
	cacheDir := filepath.Join(ledgerPath, ".sageox", "cache", "summary-judge")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		h.logger.Warn("summary judge: mkdir cache failed",
			"session", sessionName,
			"path", cacheDir,
			"error", err,
		)
		return
	}
	cachePath := filepath.Join(cacheDir, sessionName+".json")
	body, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		h.logger.Warn("summary judge: marshal verdict failed",
			"session", sessionName,
			"error", err,
		)
		return
	}
	if err := os.WriteFile(cachePath, body, 0o644); err != nil {
		h.logger.Warn("summary judge: write verdict failed",
			"session", sessionName,
			"path", cachePath,
			"error", err,
		)
		return
	}

	// One-line key=value log so operators can grep for judge verdicts
	// and pull the cache path to read the rationale + suggestions.
	//
	// IMPORTANT: emit ONLY scalar, non-session-derived fields here.
	// result.Rationale and result.Suggestions are LLM-generated text that
	// can paraphrase session content — potentially including fragments
	// of secrets that escaped redaction, proprietary code, or user PII.
	// Those stay in the cache file (local, gitignored) where operators
	// who need the narrative can read them. The logs, which may flow to
	// aggregators / dashboards / remote observability, get only numeric
	// scores and model attribution.
	h.logger.Info("summary_judge",
		"session", sessionName,
		"cache_path", cachePath,
		"overall", result.Overall,
		"model", result.ModelUsed,
		"duration_ms", result.DurationMs,
		"prompt_tokens", result.PromptTokens,
		"completion_tokens", result.CompletionTokens,
		"suggestion_count", len(result.Suggestions),
	)

	// Stash the judge result on the handler so the per-summarization
	// telemetry event (emitted from ProcessResult) can include judge
	// fields without a separate event. Goroutine-safe via the same
	// implicit ordering as the rest of finalize: judge runs synchronously
	// inside ProcessResult before emitSummarizationTelemetry.
	stashed := result
	h.lastJudgeResult = &stashed
}

// emitSummarizationTelemetry records a single `summarization` event with the
// cost shape (tokens, model, duration, quality_score) and judge tokens if a
// judge run produced a verdict in the same ProcessResult call.
//
// The handler.telemetry field is optional — nil sink (tests, telemetry
// disabled, daemon not wired) is a silent no-op. The TelemetryRecorder
// implementation auto-attaches app_type and app_version, so this code
// only sets the summarization-specific fields.
//
// Privacy: scalars and categoricals only. Never include session content,
// model output text, file paths, or anything derived from the user's
// conversation. The model identifier and quality_score are safe — they're
// configuration / numeric measurements, not user data.
func (h *SessionFinalizeHandler) emitSummarizationTelemetry(sessionName, mode string, result *RunResult, summaryResp *session.SummarizeResponse, scored bool) {
	if h.telemetry == nil {
		return
	}

	props := map[string]any{
		"mode":          mode,
		"model":         result.ModelUsed,
		"input_tokens":  result.TokensIn,
		"output_tokens": result.TokensOut,
		"duration_ms":   result.Duration.Milliseconds(),
		"exit_code":     result.ExitCode,
		"scored":        scored,
		// session_hash correlates this event with the EventTokenoptRun
		// emitted by cmd/ox/session_optimize_for_summary.go. Same hash
		// algorithm (sha256 of session name, first 8 bytes hex) so server-
		// side joins between compression metrics and LLM cost shape are
		// possible without exposing names or paths.
		"session_hash": sessionsummary.SessionHash(sessionName),
	}
	if summaryResp != nil {
		props["quality_score"] = summaryResp.QualityScore
		// SummaryStatus is already a string-typed alias, no conversion needed.
		props["summary_status"] = summaryResp.SummaryStatus
	}

	// piggyback judge fields on the same event when the judge ran during
	// this finalize. The judge is gated on OX_SUMMARY_JUDGE=on; when off,
	// lastJudgeResult stays nil and these fields are omitted.
	if jr := h.lastJudgeResult; jr != nil {
		props["judge_overall"] = jr.Overall
		props["judge_model"] = jr.ModelUsed
		props["judge_duration_ms"] = jr.DurationMs
		props["judge_input_tokens"] = jr.PromptTokens
		props["judge_output_tokens"] = jr.CompletionTokens
		// clear so next session's emit doesn't double-count this judge run
		h.lastJudgeResult = nil
	}

	h.telemetry.Record("summarization", props)
}

// mergeFileRefs merges freshly-uploaded LFS refs into an existing
// meta.json manifest, preserving entries the upload didn't produce.
//
// Two invariants, both learned the hard way:
//
//  1. MERGE, never replace. lfs.UploadSessionFiles returns only the files
//     it uploaded to the content store — it deliberately omits
//     summary.json, which the CLI registers as Storage=git because its
//     bytes live directly in the git tree. Assigning the returned map
//     wholesale drops those entries, which is the same field-stripping
//     class GH #710 is about.
//
//  2. Storage=git WINS for a shared key. Demoting a git-stored entry to
//     an LFS ref would make WritePointerFiles overwrite the real
//     summary.json with a ~130-byte pointer stub — silent data loss.
func (h *SessionFinalizeHandler) mergeFileRefs(
	existing, incoming map[string]lfs.FileRef,
	sessionName string,
) map[string]lfs.FileRef {
	if len(existing) == 0 {
		return incoming
	}

	merged := make(map[string]lfs.FileRef, len(existing)+len(incoming))
	maps.Copy(merged, existing)
	for k, v := range incoming {
		if prior, ok := merged[k]; ok && prior.IsGit() && v.IsLFS() {
			h.logger.Warn("rejecting LFS overwrite of git-stored entry",
				"session", sessionName, "file", k,
				"existing_size", prior.Size, "incoming_oid", v.OID)
			continue
		}
		merged[k] = v
	}
	return merged
}

// writeHoldMarker records a hold. A variable so tests can make it fail.
var writeHoldMarker = session.WriteHoldMarker

// holdIfRecordedManual holds a recovered session whose recording was started
// under session_publishing: manual. Call it before .recording.json is removed,
// and keep the marker if it returns an error, including when the recorded mode
// cannot be read: after the marker goes, the hold is the only record of the
// coworker's choice, and the daemon cannot see the CLI's environment to
// re-derive it.
func holdIfRecordedManual(sessionDir string) error {
	state, err := session.ReadRecordingStateFile(sessionDir)
	if err != nil {
		return fmt.Errorf("read recorded publishing mode: %w", err)
	}
	if state == nil {
		return fmt.Errorf("read recorded publishing mode: no recording state in %s", filepath.Base(sessionDir))
	}
	if !state.RecordedManualPublishing() {
		return nil
	}
	if err := writeHoldMarker(sessionDir, session.HoldManualPublishing, "daemon_recovery"); err != nil {
		return fmt.Errorf("hold recovered manual-mode session: %w", err)
	}
	return nil
}

// clearStaleRecording removes the .recording.json of a recording whose process
// is gone, then requests the close of the live stream it leaves open: no stop
// will close it, and an open stream reads as live on SageOx until the server's
// 72 h auto-finish. The live sweep finishes the close on its next tick.
//
// None is requested for a session the v1 finalize would keep local: held in
// any of the Ledger's cache locations (as the finalize decides it, by name), or
// while the project publishes manually (manual), since this pass may still hold
// it. A held stream is deleted by the sweep's stopHeld, never closed with a
// summary. The caller holds the raw.jsonl lock; the request takes none
// (livesession.RequestCloseOfEnded). A failed request is logged, never a
// failed recovery: the v1 finalize must not wait on the live stream.
func (h *SessionFinalizeHandler) clearStaleRecording(sessionDir, recPath, ledgerPath string, manual bool) error {
	// read before the remove: the marker names the recording the stream must belong to
	rec, _ := session.ReadRecordingStateFile(sessionDir)
	if err := os.Remove(recPath); err != nil {
		return err
	}
	if rec == nil || manual || session.IsHeldInLedger(ledgerPath, filepath.Base(sessionDir)) {
		return nil
	}
	requested, err := livesession.RequestCloseOfEnded(sessionDir, rec.SessionID)
	switch {
	case err != nil:
		h.logger.Warn("live stream close not requested for an ended recording",
			"session", filepath.Base(sessionDir), "session_id", rec.SessionID, "impact", "reads live on SageOx until the server finishes it", "err", err)
	case requested:
		h.logger.Info("live stream close requested for an ended recording",
			"session", filepath.Base(sessionDir), "session_id", rec.SessionID)
	}
	return nil
}

// sessionHeldLocally reports whether a work item's session is held on this
// machine, by name across every cache location: the payload may point at the
// Ledger copy, which never carries the marker.
func sessionHeldLocally(p *SessionFinalizePayload) bool {
	// Clean first: Base of ".../<name>/." is ".", which names no session.
	return session.IsHeldInLedger(p.LedgerPath, filepath.Base(filepath.Clean(p.SessionDir))) ||
		deletedOnServerAnywhere(p.SessionDir, p.LedgerPath)
}

// deletedOnServerAnywhere reports whether the session in sessionDir was deleted
// on SageOx while it streamed, by its stream state there or in any cache copy
// of the same name. The live stream writes a hold marker when it learns of the
// delete; when that write failed, the stream state is the only record left,
// and publishing the session anyway would undo someone's delete (C3).
func deletedOnServerAnywhere(sessionDir, ledgerPath string) bool {
	if livesession.WasDeletedOnServer(sessionDir) {
		return true
	}
	name := filepath.Base(filepath.Clean(sessionDir))
	if name == "" || name == "." || ledgerPath == "" {
		return false
	}
	for _, base := range session.HeldSessionDirs(ledgerPath) {
		if base != "" && livesession.WasDeletedOnServer(filepath.Join(base, name)) {
			return true
		}
	}
	return false
}

// manualPublishing reports whether this project publishes sessions manually,
// resolved as the CLI resolves it (env > user > project > team). The daemon
// sees the saved config and its own environment, never the environment of a
// CLI that ran with OX_SESSION_PUBLISHING; recorded modes and holds cover
// those sessions.
func (h *SessionFinalizeHandler) manualPublishing() bool {
	return config.GetSessionPublishing(h.projectRoot) == config.SessionPublishingManual
}

// holdIfUnpublished reports whether a manually published session must remain
// local. Already-published sessions may still receive summaries. Missing or
// unreadable Ledger metadata counts as unpublished. When repair is true,
// persist a cache hold; a failed write still keeps the session local (GH #1093).
func (h *SessionFinalizeHandler) holdIfUnpublished(sessionDir, ledgerPath string, repair bool) bool {
	if isGitTrackedLedgerSession(sessionDir, ledgerPath) {
		return false // the Ledger's shared tree: in the Ledger by definition
	}
	name := filepath.Base(filepath.Clean(sessionDir))
	meta, err := lfs.ReadSessionMeta(filepath.Join(ledgerPath, "sessions", name))
	if err == nil && !meta.IsDraft() {
		return false
	}
	if repair {
		if err := writeHoldMarker(sessionDir, session.HoldManualPublishing, "daemon"); err != nil {
			h.logger.Warn("session kept on this machine, but its hold could not be written", "session", name, "err", err)
		}
	}
	return true
}

// keepLocal reports whether a work item's session stays on this machine: it
// is held, or the project publishes manually and the session is not in the
// Ledger yet. Every entry point (scan, IPC, prompt, result) asks it.
func (h *SessionFinalizeHandler) keepLocal(p *SessionFinalizePayload) bool {
	return sessionHeldLocally(p) || (h.manualPublishing() && h.holdIfUnpublished(p.SessionDir, p.LedgerPath, true))
}

// liveVerdict is finalize's verdict as the live stream takes it: share only
// when the model said share, skip when it said skip or a scored result fell
// under the discard threshold (the prefilter's included), else "". The Ledger
// still keeps a fallback stub, an unknown category and a passing score with no
// category, but none of them may send an AI teammate's session.
func liveVerdict(resp *session.SummarizeResponse, scored bool, disposition session.QualityDisposition) string {
	switch {
	case resp.QualityCategory == sessionsummary.QualityCategoryShare, resp.QualityCategory == sessionsummary.QualityCategorySkip:
		return resp.QualityCategory
	case resp.QualityCategory == "" && scored && disposition == session.QualityDiscard:
		return sessionsummary.QualityCategorySkip
	}
	return ""
}

// recordLiveVerdict records category, finalize's verdict or "" for none, on
// the live stream in the session's folder, for the recording whose transcript
// BuildPrompt read (a recording that took the folder since is not judged). A
// failure is logged, never a failed finalize: an AI teammate's stream then
// stays on this machine, and a person's session has no verdict on SageOx.
func (h *SessionFinalizeHandler) recordLiveVerdict(payload *SessionFinalizePayload, category string) {
	if h.liveVerdict == nil {
		return
	}
	recordingID := ""
	if payload.storedSession != nil && payload.storedSession.Meta != nil {
		recordingID = payload.storedSession.Meta.SessionID
	}
	if err := h.liveVerdict(payload.SessionDir, recordingID, category); err != nil {
		h.logger.Warn("live stream verdict not recorded",
			"session", filepath.Base(payload.SessionDir), "quality_category", category, "err", err)
	}
}

// PruneSessionCache removes a session's cache folder once its content is safe
// in the Ledger, or discarded. A live stream (ADR-247) the server has not
// finished yet keeps its own files there: the daemon's live tick scans only
// this cache to open, drain and close it, so removing them left the stream
// open on the server for good. Everything else goes, so no transcript is left
// for Detect to queue again. It reports whether live files were kept; the
// folder is then reclaimed with the rest of the cache once the stream ends.
func PruneSessionCache(logger *slog.Logger, dir string) (keptLive bool) {
	return pruneSessionCache(logger, dir, false)
}

// PruneSessionCacheKeepTraces is like PruneSessionCache, but retains
// unpublished trace sidecars in dir while removing raw.jsonl and all other
// session files so the already-published recording is not requeued.
func PruneSessionCacheKeepTraces(logger *slog.Logger, dir string) (keptLive bool) {
	return pruneSessionCache(logger, dir, true)
}

func pruneSessionCache(logger *slog.Logger, dir string, keepTraces bool) (keptLive bool) {
	if dir == "" || dir == "." {
		return false
	}
	keptLive = liveStreamUnfinished(dir)
	keptTraces := keepTraces && hasTraceFiles(dir)
	if !keptLive && !keptTraces && !hasStaleRaw(dir) {
		if err := os.RemoveAll(dir); err != nil {
			logger.Debug("prune session cache", "dir", dir, "err", err)
		}
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		logger.Debug("prune session cache", "dir", dir, "err", err)
		return keptLive
	}
	removed := 0
	for _, e := range entries {
		if keptLive && livesession.IsLocalFile(e.Name()) {
			continue
		}
		if keptTraces && pipeline.IsTraceFile(e.Name()) {
			continue
		}
		// the only copy of a transcript as it was before its redaction
		if session.IsStaleRaw(e.Name()) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			logger.Debug("prune session cache", "dir", dir, "file", e.Name(), "err", err)
			continue
		}
		removed++
	}
	if keptLive {
		logger.Info("session cache pruned, live stream files kept until the stream ends", "session", filepath.Base(dir), "removed", removed)
	} else if keptTraces {
		logger.Info("session cache pruned, unpublished trace files kept locally", "session", filepath.Base(dir), "removed", removed)
	}
	return keptLive
}

func hasStaleRaw(dir string) bool {
	entries, _ := os.ReadDir(dir)
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool { return session.IsStaleRaw(e.Name()) })
}

func hasTraceFiles(dir string) bool {
	for _, name := range []string{pipeline.LedgerFileTraceSpans, pipeline.LedgerFileTraceEvents} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// liveStreamUnfinished reports whether the session's live stream still owes the
// server an open, a drain or a close. An unreadable stream state counts as
// unfinished: keeping a few small files beats stranding a stream. A deleted
// stream is finished here: abort records its server delete in a queue outside
// the folder.
func liveStreamUnfinished(dir string) bool {
	st, err := livesession.ReadState(dir)
	if errors.Is(err, livesession.ErrNotStreaming) {
		return false
	}
	if err != nil {
		return true
	}
	switch st.Status {
	case livesession.StatusPending, livesession.StatusStreaming, livesession.StatusClosing:
		return true
	}
	return false
}

// hasPauseHistory reports whether a recording was ever paused.
func hasPauseHistory(lifecycle []session.LifecycleEvent) bool {
	return slices.ContainsFunc(lifecycle, func(e session.LifecycleEvent) bool { return e.Action == session.LifecycleActionPause })
}

// oweIdleTail makes the idle recording's recovery drain its transcript to the
// end: a reply Claude wrote after the last capture belongs to this session,
// and the continuation's time filter would drop it. A transcript that ends
// mid-record and was written to recently keeps the recording: the reader
// leaves that record unread, and once Claude finishes it the continuation's
// time filter would drop it too.
func oweIdleTail(recPath string) error {
	data, err := os.ReadFile(recPath)
	if err != nil {
		return fmt.Errorf("read idle recording: %w", err)
	}
	var state struct {
		SessionID         string     `json:"session_id"`
		SessionFile       string     `json:"session_file"`
		StoppedAt         *time.Time `json:"stopped_at"`
		FinalDrainPending bool       `json:"final_drain_pending"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("parse idle recording: %w", err)
	}
	// A pruned transcript has none to drain: finalize what the hooks captured,
	// and drop the debt an earlier idle attempt left (a stop's is never idle's).
	owesNothing := func() error {
		if !state.FinalDrainPending || state.StoppedAt != nil {
			return nil
		}
		if err := session.UpdateRecordingStateAt(filepath.Dir(recPath), state.SessionID, func(s *session.RecordingState) {
			if s.StoppedAt == nil {
				s.FinalDrainPending = false
			}
		}); err != nil {
			return fmt.Errorf("clear idle recording's tail debt: %w", err)
		}
		return nil
	}
	// an unbound recording owes its tail too: recovery looks its source up
	if state.SessionFile != "" {
		info, err := os.Stat(state.SessionFile)
		if errors.Is(err, os.ErrNotExist) {
			return owesNothing()
		}
		if err != nil {
			return fmt.Errorf("stat idle recording's transcript: %w", err)
		}
		if !info.Mode().IsRegular() {
			return owesNothing()
		}
		if time.Since(info.ModTime()) < session.OwnerIdleFinalizeAfter {
			partial, err := endsMidRecord(state.SessionFile)
			if err != nil {
				return fmt.Errorf("read idle recording's transcript: %w", err)
			}
			if partial {
				return errors.New("idle recording's transcript ends mid-record")
			}
		}
	}
	if err := session.UpdateRecordingStateAt(filepath.Dir(recPath), state.SessionID, func(s *session.RecordingState) {
		s.FinalDrainPending = true
	}); err != nil {
		return fmt.Errorf("owe idle recording its tail: %w", err)
	}
	return nil
}

// endsMidRecord reports a JSONL file whose last line has no newline yet.
func endsMidRecord(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return false, err
	}
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, info.Size()-1); err != nil {
		return false, err
	}
	return last[0] != '\n', nil
}

// stillStale re-reads the marker under the capture lock and reports whether it
// is stale for the reason detect found. A hook that fired since moved
// last_hook_at, and a prime that continued an Amp thread named a new owner:
// either way the recording is live again.
func stillStale(recPath, method string, pidLookup func(string) int, logger *slog.Logger) bool {
	info, err := os.Stat(recPath)
	if err != nil {
		return false
	}
	_, _, now := isStaleRecording(recPath, info, pidLookup, logger)
	return now == method
}

// markIdleEnded leaves the breadcrumb that lets the owner's next prompt start
// a continuation of the recording an idle finalize is about to clear.
// idleMark is a written continuation marker; a nil one is a no-op.
type idleMark struct {
	root, agentID string
	end           session.IdleEnd
}

func (m *idleMark) withdraw() {
	if m != nil {
		session.ClearIdleEnded(m.root, m.agentID)
	}
}

// settle records what the drain did: the continuation starts where its
// native read stopped, in the transcript it read, and an ended recording that
// saved nothing is linked to by nothing, though later turns are still
// recorded. A read replaces the offset outright: after a rebased transcript
// the old one belongs to another epoch. A failed offset rewrite leaves the
// marker written before the drain, which can repeat drained turns in the
// continuation, never lose them; a failed NothingSaved rewrite is returned,
// since a marker copy left behind would link to an empty session.
func (m *idleMark) settle(read nativeRead, saved bool) error {
	if m == nil || (saved && (!read.Done || (read.Offset == m.end.SourceOffset && read.File == m.end.SessionFile))) {
		return nil
	}
	if read.Done {
		m.end.SessionFile, m.end.SourceOffset = read.File, read.Offset
	}
	m.end.NothingSaved = !saved
	if err := session.MarkIdleEnded(m.root, m.agentID, m.end); err != nil {
		if !saved {
			return fmt.Errorf("record that the idle recording saved nothing: %w", err)
		}
		slog.Warn("idle end: could not record where the ended recording stopped", "agent", m.agentID, "err", err)
	}
	return nil
}

func markIdleEnded(recPath, fallbackProjectRoot string) (*idleMark, error) {
	var state struct {
		AgentID       string `json:"agent_id"`
		SessionID     string `json:"session_id"`
		WorkspacePath string `json:"workspace_path"`
		SessionFile   string `json:"session_file"`
		SourceOffset  int64  `json:"source_offset"`
	}
	data, err := os.ReadFile(recPath)
	if err == nil {
		err = json.Unmarshal(data, &state)
	}
	root := state.WorkspacePath
	if root == "" {
		root = fallbackProjectRoot
	}
	if err != nil {
		return nil, fmt.Errorf("read idle recording: %w", err)
	}
	// a stopped recording is never continued
	if session.HasExplicitStop(root, state.AgentID) {
		return nil, nil
	}
	end := session.IdleEnd{SessionID: state.SessionID, SessionFile: state.SessionFile, SourceOffset: state.SourceOffset}
	if err := session.MarkIdleEnded(root, state.AgentID, end); err != nil {
		// a copy that was written would outlive the recording it names
		session.ClearIdleEnded(root, state.AgentID)
		return nil, fmt.Errorf("write continuation marker: %w", err)
	}
	return &idleMark{root: root, agentID: state.AgentID, end: end}, nil
}

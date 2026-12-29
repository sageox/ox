package agentwork

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/livesession"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/sageox/ox/pkg/adapterruntime"
)

// ErrSessionFileShape is returned when a session file is neither an absolute
// path nor a well-formed opaque handle.
//
// A sentinel, not a message: tests that match on error TEXT cannot tell a
// rejection-for-the-right-reason from an unrelated failure, so they stay green
// when the check they guard is deleted. errors.Is against this is decidable.
var ErrSessionFileShape = errors.New("session file is neither an absolute path nor an opaque handle")

// SessionWatcherManager manages TailWatchers for active tail-mode recordings.
// It runs watchers that tail agent session files and write entries to raw.jsonl.
//
// Two entry points:
//  1. IPC (fast): CLI sends session_watch_start → StartWatch called directly
//  2. Doctor (slow): DetectAndRestart scans for .recording.json with WatchMode:"tail"
//     that don't have an active watcher → restarts them (daemon restarted)
//
// Offset persistence: the watcher persists SourceOffset to .recording.json after
// each batch. On daemon restart, DetectAndRestart reads the persisted offset and
// does a catch-up read to recover entries written while the daemon was down.
type SessionWatcherManager struct {
	logger   *slog.Logger
	mu       sync.Mutex
	wg       sync.WaitGroup
	watchers map[string]*activeWatcher // keyed by session name
	stopped  bool                      // set by StopAll to prevent new watchers and defer re-insertion
	home     string                    // root for the session-file allow-list; see homeDir
	// liveDrain, when set, means this daemon streams sessions (ADR-247): every
	// batch committed to raw.jsonl goes through the shared live-spool step,
	// and liveDrain asks for a drain of a spool that step added to.
	liveDrain func(sessionDir string)
	// hookMarks remembers, per hook-mode recording, a catch-up that found
	// nothing to capture (see hookCatchUpMark).
	hookMarks map[string]hookCatchUpMark
	// hookTouched holds the recordings a local hook reported since the daemon
	// started, the only ones the catch-up acts on (see NoteHook).
	hookTouched map[hookTouch]time.Time
	// pollInterval overrides the default watcher poll cadence when > 0 (tests).
	pollInterval time.Duration
}

// SetLiveDrainer wires real-time session streaming into the daemon's capture
// paths: committed batches are spooled, and fn requests a drain of a session
// whose spool just grew.
func (m *SessionWatcherManager) SetLiveDrainer(fn func(sessionDir string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.liveDrain = fn
}

// activeWatcher tracks a running TailWatcher goroutine.
type activeWatcher struct {
	cancel      context.CancelFunc
	stopping    bool // protected by the manager mutex
	done        chan struct{}
	drain       chan struct{} // coalesced best-effort drain requests
	sessionName string
	adapterName string
	sessionFile string
	cachePath   string
	projectRoot string
	agentID     string
	nativeID    string
	ledgerPath  string
	startOffset int64 // byte offset in source file to resume from (0 for fresh start)
	startedAt   time.Time
	// recordingStart is where the recording began in the source file, as its
	// state last said: only its own turns from there can vouch for a later
	// read. Each read takes it from the state afresh (watcherReadFrom), since
	// a compaction the commit rebased moves it; this is the fallback when the
	// state cannot be read. Set and read by the watcher's goroutine alone.
	recordingStart int64
}

// NewSessionWatcherManager creates a manager for tail-mode session watchers.
func NewSessionWatcherManager(logger *slog.Logger) *SessionWatcherManager {
	home, err := os.UserHomeDir()
	if err != nil {
		// an empty home makes every root empty, so SafeSessionFilePath
		// rejects everything — fail closed rather than watch unchecked paths
		logger.Warn("cannot determine home directory; session watching will reject all paths", "error", err)
	}
	return &SessionWatcherManager{
		logger:   logger,
		watchers: make(map[string]*activeWatcher),
		home:     home,
	}
}

// homeDir is the root the session-file allow-list is resolved against.
func (m *SessionWatcherManager) homeDir() string { return m.home }

func (m *SessionWatcherManager) watchPollInterval() time.Duration {
	m.mu.Lock()
	d := m.pollInterval
	m.mu.Unlock()
	if d > 0 {
		return d
	}
	return pollInterval
}

// SetHomeDirForTest points the allow-list at a controlled home so a test can
// plant files under an adapter's real root layout without touching the
// developer's actual home directory.
func (m *SessionWatcherManager) SetHomeDirForTest(home string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.home = home
}

// SetPollIntervalForTest overrides the watcher poll cadence for tests.
func (m *SessionWatcherManager) SetPollIntervalForTest(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pollInterval = d
}

// StartWatch begins tailing a session file and writing entries to raw.jsonl.
// Called directly from IPC handler (bypasses work queue for fast startup).
// Idempotent: if already watching this session, returns nil.
func (m *SessionWatcherManager) StartWatch(
	sessionName, sessionFile, adapterName, ledgerPath, cachePath string,
) error {
	return m.startWatchAt(sessionName, sessionFile, adapterName, ledgerPath, cachePath, 0)
}

// startWatchAt is the internal start method that accepts a starting offset.
// offset=0 means catch up from the beginning of the native session.
// offset>0 means catch up from that position first (daemon restart recovery).
func (m *SessionWatcherManager) startWatchAt(
	sessionName, sessionFile, adapterName, ledgerPath, cachePath string, offset int64,
) error {
	m.mu.Lock()
	// A one-way IPC stop can still be draining when the restart arrives.
	// Let the canceled writer exit before reloading its final checkpoint.
	for old := m.watchers[sessionName]; old != nil && old.stopping; old = m.watchers[sessionName] {
		m.mu.Unlock()
		<-old.done
		m.mu.Lock()
	}
	defer m.mu.Unlock()

	if m.stopped {
		return fmt.Errorf("session watcher manager is stopped")
	}

	if existing, ok := m.watchers[sessionName]; ok {
		if existing.drain != nil {
			select {
			case existing.drain <- struct{}{}:
			default:
			}
		}
		m.logger.Debug("session watcher already active", "session", sessionName)
		return nil
	}

	// basic validation: a session file is either an absolute path to tail, or
	// an opaque "<adapter>:<id>" handle for the adapters that read from a
	// database instead of a file (opencode, goose). Requiring a path here
	// rejected both of those outright, so recording never started for them
	// however correct their readers were.
	if !filepath.IsAbs(sessionFile) && !adapters.IsOpaqueSessionHandle(adapterName, sessionFile) {
		return fmt.Errorf("%w: %s gave %q, which is neither an absolute path nor an opaque handle",
			ErrSessionFileShape, adapterName, sessionFile)
	}

	// Both entry points funnel through here — IPC via StartWatch and doctor
	// via DetectAndRestart — so this is the one place that has to hold. The
	// daemon's IPC handler already ran the lexical allow-list check, but that
	// check cannot see a symlink inside an allowed root pointing somewhere it
	// should not; the tail loop below opens this path and uploads what it
	// reads. Resolve before trusting.
	// keep the requested path for the error message — SafeSessionFilePath
	// returns "" on refusal, and "refusing to watch \"\"" tells nobody anything
	if adapterName != "cursor" {
		safePath, err := adapters.SafeSessionFilePath(adapterName, sessionFile, m.homeDir())
		if err != nil {
			return fmt.Errorf("refusing to watch %q for %s: %w", sessionFile, adapterName, err)
		}
		sessionFile = safePath
	}

	adapter, err := resolveAdapter(adapterName)
	if err != nil {
		return err
	}

	rawPath := filepath.Join(cachePath, "raw.jsonl")
	recPath := filepath.Join(cachePath, recordingMarker)
	data, err := os.ReadFile(recPath)
	if err != nil {
		return fmt.Errorf("read recording state: %w", err)
	}
	state, err := session.ParseRecordingState(recPath, data)
	if err != nil {
		return fmt.Errorf("read recording state: %w", err)
	}
	if state.SourceRejected {
		return fmt.Errorf("native source quarantined for manual ownership review")
	}
	boundState := *state
	boundState.SessionFile = sessionFile
	if err := session.CheckNativeSourceBinding(&boundState); err != nil {
		return err
	}
	if adapterName == "cursor" {
		expected, err := session.ValidateCursorRecordingSource(m.homeDir(), state)
		if err != nil {
			return err
		}
		if expected != sessionFile {
			return fmt.Errorf("invalid-source-path: Cursor watch request does not match the recording")
		}
	}
	if state.StoppedAt != nil || session.HasExplicitStop(state.WorkspacePath, state.AgentID) {
		return fmt.Errorf("session recording has stopped")
	}
	if state.AdapterName == "cursor" && m.cursorRecordingInactive(recPath) {
		return fmt.Errorf("recording is inactive and awaiting Cursor finalization")
	}
	// Cursor counts native rows exclusively. Other adapters also allow manual
	// batches, which increase EntryCount without moving their native cursor.
	if state.AdapterName == "cursor" && state.EntryCount > 0 && state.SourceOffset <= state.StartOffset {
		return fmt.Errorf("recording has acknowledged entries without a source cursor: entries=%d source_offset=%d start_offset=%d",
			state.EntryCount, state.SourceOffset, state.StartOffset)
	}
	offset = max(offset, state.SourceOffset, state.StartOffset)

	ctx, cancel := context.WithCancel(context.Background()) //nolint:gosec // G118: cancel is stored in activeWatcher.cancel, called by StopWatch/StopAll
	aw := &activeWatcher{
		cancel:      cancel,
		done:        make(chan struct{}),
		drain:       make(chan struct{}, 1),
		sessionName: sessionName,
		adapterName: adapterName,
		sessionFile: sessionFile,
		cachePath:   cachePath,
		projectRoot: state.WorkspacePath,
		agentID:     state.AgentID,
		nativeID:    state.AgentSessionID,
		ledgerPath:  ledgerPath,
		startOffset: offset,
		startedAt:   time.Now(),
	}
	m.watchers[sessionName] = aw

	m.wg.Add(1)
	go m.runWatcher(ctx, aw, adapter, rawPath)
	m.logger.Info("session watcher started",
		"session", sessionName,
		"adapter", adapterName,
		"file", sessionFile,
		"offset", offset,
	)
	return nil
}

// StopWatch stops tailing a session.
func (m *SessionWatcherManager) StopWatch(sessionName string) {
	m.mu.Lock()
	aw, ok := m.watchers[sessionName]
	if ok {
		aw.stopping = true
	}
	m.mu.Unlock()

	if ok {
		aw.cancel()
		<-aw.done
		m.logger.Info("session watcher stopped", "session", sessionName)
	}
}

// StopAll stops all active watchers and waits for goroutines to finish.
// Called during daemon shutdown.
func (m *SessionWatcherManager) StopAll() {
	m.mu.Lock()
	m.stopped = true
	watchers := make(map[string]*activeWatcher, len(m.watchers))
	for k, v := range m.watchers {
		watchers[k] = v
	}
	m.watchers = make(map[string]*activeWatcher)
	m.mu.Unlock()

	for _, aw := range watchers {
		aw.cancel()
	}
	m.wg.Wait()
}

// ActiveSessions returns the names of sessions currently being watched.
func (m *SessionWatcherManager) ActiveSessions() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.watchers))
	for name := range m.watchers {
		names = append(names, name)
	}
	return names
}

// DetectAndRestart scans for .recording.json files with WatchMode:"tail" that
// aren't currently being watched, and restarts their watchers. Called by the
// daemon's doctor interval to handle daemon restarts.
//
// On restart, reads the persisted SourceOffset from .recording.json so the
// catch-up read recovers entries written while the daemon was down.
func (m *SessionWatcherManager) DetectAndRestart(ledgerPath string) int {
	sessionsDir := filepath.Join(ledgerPath, ".sageox", "cache", "sessions")
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return 0
	}

	m.mu.Lock()
	activeSet := make(map[string]bool, len(m.watchers))
	for name := range m.watchers {
		activeSet[name] = true
	}
	m.mu.Unlock()

	started := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sessionName := entry.Name()
		if activeSet[sessionName] {
			continue
		}

		recPath := filepath.Join(sessionsDir, sessionName, recordingMarker)
		data, err := os.ReadFile(recPath)
		if err != nil {
			continue
		}

		state, err := session.ParseRecordingState(recPath, data)
		if err != nil {
			continue
		}
		if state.WatchMode != "tail" || state.StoppedAt != nil || state.SourceRejected || session.HasExplicitStop(state.WorkspacePath, state.AgentID) {
			continue
		}
		if err := session.CheckNativeSourceBinding(state); err != nil {
			m.logger.Warn("refusing unbound session source", "session", sessionName, "error", err)
			continue
		}
		if state.AdapterName == "" || ((state.AdapterName == "claude-code" || state.AdapterName == "pi") && state.WorkspacePath == "") {
			// These adapters cannot validate repository ownership without a root.
			continue
		}
		// don't restart watchers for dead agents — let session_finalize handle them
		if !state.IsAgentAlive() {
			continue
		}
		if state.AdapterName == "cursor" && m.cursorRecordingInactive(recPath) {
			continue
		}
		if state.SessionFile == "" {
			if state.AdapterName == "cursor" {
				// A pending known-zero conversation can be watched before its
				// directory exists. The shared transaction binds it only once
				// the exact export appears, without selecting a new EOF.
				source, err := session.ValidateCursorRecordingSource(m.homeDir(), state)
				if err != nil {
					continue
				}
				if err := m.startWatchAt(sessionName, source, state.AdapterName, ledgerPath, filepath.Join(sessionsDir, sessionName), state.SourceOffset); err == nil {
					started++
				}
				continue
			}
			adapter, err := resolveAdapter(state.AdapterName)
			if err != nil {
				continue
			}
			source, err := adapter.FindSessionFile(adapters.SessionLookup{
				RepoRoot:       state.WorkspacePath,
				AgentID:        state.AgentID,
				AgentSessionID: state.AgentSessionID,
				Since:          state.StartedAt.Add(-5 * time.Minute),
			})
			if err != nil {
				m.logger.Debug("session source not available yet", "session", sessionName, "error", err)
				continue
			}
			if _, err := adapters.SafeSessionFilePath(state.AdapterName, source, m.homeDir()); err != nil {
				m.logger.Warn("refusing discovered session source", "session", sessionName, "error", err)
				continue
			}
			state.SessionFile = source
			if err := session.CheckNativeSourceBinding(state); err != nil {
				m.logger.Warn("refusing unbound session source", "session", sessionName, "error", err)
				continue
			}
			if err := session.UpdateRecordingStateForAgent(state.WorkspacePath, state.AgentID, func(s *session.RecordingState) {
				s.SessionFile = source
			}); err != nil {
				m.logger.Warn("failed to persist discovered session source", "session", sessionName, "error", err)
				continue
			}
			state.SessionFile = source
		}

		cachePath := filepath.Join(sessionsDir, sessionName)
		// use persisted offset to catch up from where we left off
		if err := m.startWatchAt(sessionName, state.SessionFile, state.AdapterName, ledgerPath, cachePath, state.SourceOffset); err != nil {
			m.logger.Warn("failed to restart session watcher",
				"session", sessionName, "error", err)
			continue
		}
		started++
	}
	return started
}

// Cleanup stops watchers for sessions that have been stopped, whose
// .recording.json has been removed, whose agent PID has died, or whose Cursor
// inactivity window has elapsed. StopWatch joins the writer before returning,
// releasing raw ownership so the finalizer can drain and settle the recording.
func (m *SessionWatcherManager) Cleanup() {
	m.mu.Lock()
	var toStop []string
	for name, aw := range m.watchers {
		recPath := filepath.Join(aw.cachePath, recordingMarker)
		data, err := os.ReadFile(recPath)
		if err != nil {
			toStop = append(toStop, name)
			continue
		}
		state, err := session.ParseRecordingState(recPath, data)
		if err != nil {
			continue
		}
		if state.StoppedAt != nil || state.SourceRejected || !state.IsAgentAlive() ||
			(state.AdapterName == "cursor" && m.cursorRecordingInactive(recPath)) {
			toStop = append(toStop, name)
		}
	}
	m.mu.Unlock()

	for _, name := range toStop {
		m.StopWatch(name)
	}
}

// Use exactly the finalizer's inactivity decision. Cursor has no unique parent
// PID, and a stale watcher must not reacquire ownership ahead of finalization.
func (m *SessionWatcherManager) cursorRecordingInactive(recPath string) bool {
	info, err := os.Stat(recPath)
	if err != nil {
		return false
	}
	stale, _, method := isStaleRecording(recPath, info, nil, m.logger)
	return stale && method == "cursor_inactivity"
}

// runWatcher tails the session file and appends entries to raw.jsonl.
//
// On startup, if startOffset > 0, does a catch-up read to recover entries
// written between the persisted offset and current EOF (daemon restart case).
// Then starts live tailing for new entries via adapter.Watch().
func (m *SessionWatcherManager) runWatcher(
	ctx context.Context, aw *activeWatcher,
	adapter adapters.Adapter, rawPath string,
) {
	defer m.wg.Done()
	defer close(aw.done)
	defer func() {
		m.mu.Lock()
		// skip cleanup if StopAll already ran (prevents re-inserting into cleared map)
		if !m.stopped {
			if current, ok := m.watchers[aw.sessionName]; ok && current == aw {
				delete(m.watchers, aw.sessionName)
			}
		}
		m.mu.Unlock()
	}()

	// Serialize with CLI stop independently of IPC. The stop breadcrumb makes
	// the poll loop release this lock; the CLI then reloads the final cursor.
	err := fileutil.WithFileLock(ctx, rawPath, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		recPath := filepath.Join(aw.cachePath, recordingMarker)
		data, err := os.ReadFile(recPath)
		if err != nil {
			return err
		}
		state, err := session.ParseRecordingState(recPath, data)
		if err != nil {
			return err
		}
		if state.StoppedAt != nil || state.SourceRejected || session.HasExplicitStop(state.WorkspacePath, state.AgentID) {
			return nil
		}
		// A restarted watcher may inherit an unverified cached path/offset. Check
		// its entire source once before trusting only appended ranges in this run.
		aw.recordingStart = state.StartOffset
		if err := validateWatcherRecording(aw, state); err != nil {
			m.rejectWatcherSource(aw, err)
			return nil
		}
		if aw.adapterName == "cursor" {
			reader, ok := adapter.(adapters.IncrementalReader)
			if !ok {
				return fmt.Errorf("adapter-missing: Cursor adapter requires incremental reading")
			}
			return m.pollCursorSession(ctx, aw, reader)
		}

		// Per ox-h20u: ALL raw.jsonl writes go through session.RawWriter. The
		// writer constructs and applies the three-layer redaction stack
		// (CommandRedactor → built-in Redactor → gitleaks extras). There is no
		// way to call WriteEntry without redaction running first. Adapters can
		// only emit RawEntry JSON on stdout — they have no write access to
		// raw.jsonl.
		if err := session.RecoverRawAppendAt(rawPath, state.SourceOffset, state.TranscriptEpoch); err != nil {
			return err
		}
		rw, err := session.NewRawWriter(rawPath, aw.projectRoot)
		if err != nil {
			m.logger.Error("failed to open raw.jsonl for writing",
				"session", aw.sessionName, "path", rawPath, "error", err)
			return nil
		}
		defer rw.Close()

		// cursor is where recording resumes from. It starts at the persisted
		// offset and must be carried through catch-up into the poll loop —
		// re-deriving it from aw.startOffset later would re-read and duplicate
		// everything catch-up just recovered.
		cursor := max(aw.startOffset, state.SourceOffset, state.StartOffset)

		// catch-up: read entries between the persisted offset and now
		if reader, ok := adapter.(adapters.IncrementalReader); ok && cursor > 0 {
			var sourceSnapshot os.FileInfo
			if aw.adapterName == "claude-code" {
				var snapshotErr error
				sourceSnapshot, snapshotErr = claudesource.Snapshot(aw.sessionFile)
				if snapshotErr != nil {
					m.logger.Warn("catch-up source not available", "session", aw.sessionName, "error", snapshotErr)
					return nil
				}
			}
			plan, planErr := watcherReadFrom(aw, cursor)
			if planErr != nil {
				// the poll loop below checks it again, and reads nothing from it
				m.logger.WarnContext(ctx, "catch-up deferred: the capture cursor could not be checked against the transcript",
					"session", aw.sessionName, "offset", cursor, "error", planErr)
				plan = watcherRead{from: -1}
			}
			atRead := plan.atRead
			var (
				entries   []adapters.RawEntry
				newOffset int64
				readErr   error
			)
			if plan.from >= 0 {
				entries, newOffset, readErr = adapters.ReadForRecording(reader, aw.sessionFile, plan.from, plan.startedAt)
			}
			switch {
			case readErr != nil:
				m.logger.Warn("catch-up read failed; continuing from the persisted offset",
					"session", aw.sessionName, "offset", cursor, "error", readErr)
			case len(entries) > 0:
				report, err := validateWatcherSourceFrom(aw, plan.recording, plan.from, sourceSnapshot)
				if err != nil {
					m.rejectWatcherSource(aw, err)
					if errors.Is(err, claudesource.ErrUntrustedSource) || errors.Is(err, adapterruntime.ErrUnboundSource) {
						return nil
					}
					// Retryable, as in pollSession: keep the cursor so the poll loop
					// below reads these entries again. Returning here would end
					// capture until the daemon's slow restart pass.
					break
				}
				if newOffset <= plan.from {
					return fmt.Errorf("catch-up entries do not advance source cursor: %d <= %d", newOffset, plan.from)
				}
				converted := session.ConvertRawEntries(entries)
				if plan.reconcileAfter != nil {
					rw.ReconcileCompactedTail(*plan.reconcileAfter)
					rw.SetReconcileContext(entries)
				}
				if report.StoodInRepo {
					rw.MarkStoodInRepo()
				}
				writeErr := m.appendBatch(aw, rw, converted, newOffset, atRead)
				rw.EndReconcile()
				if errors.Is(writeErr, session.ErrCaptureDeferred) {
					// the transcript changed while catch-up read it: nothing was
					// written and the cursor stays, so the poll loop below reads
					// the same range again once it settles
					m.logger.Warn("catch-up deferred: the transcript changed while it was read; retrying from the same cursor",
						"session", aw.sessionName, "offset", cursor, "error", writeErr)
					break
				}
				if writeErr != nil {
					// the cursor must NOT advance past entries that never reached
					// the ledger: doing so marks them consumed and they are gone
					// for good. Leaving it where it is costs a re-read.
					m.logger.Error("catch-up write failed; leaving the cursor in place so the entries can be recovered",
						"session", aw.sessionName, "offset", cursor, "error", writeErr)
					return nil
				}
				cursor = newOffset
				m.logger.Info("catch-up read recovered entries",
					"session", aw.sessionName,
					"entries", len(entries),
					"from_offset", aw.startOffset,
					"to_offset", cursor,
				)
			}
		}

		// Record through the adapter's own incremental reader whenever it has one.
		//
		// The alternative, adapter.Watch, delivers entries with NO cursor, so any
		// resume offset has to be inferred from the file afterwards — and both
		// ways of being wrong lose data. Infer high (file size, or a boundary
		// scanned after the write) and a record the agent appended in between is
		// marked consumed but never written. Infer low and a restart re-reads and
		// duplicates. Database-backed adapters cannot even infer: their offset is
		// a row count nothing outside the adapter can compute.
		//
		// ReadFromOffset returns the cursor it actually consumed to, so there is
		// nothing to infer.
		if reader, ok := adapter.(adapters.IncrementalReader); ok {
			m.pollSession(ctx, aw, reader, rw, cursor)
			return nil
		}

		// Fallback for an adapter with no incremental reader: tail for entries and
		// accept that the session cannot be resumed. Every shipped adapter now
		// implements ReadFromOffset (enforced by tests/adapters), so this path is
		// for third-party adapters only.
		ch, err := adapter.Watch(ctx, aw.sessionFile)
		if err != nil {
			m.logger.Error("failed to start tail watcher",
				"session", aw.sessionName, "error", err)
			return nil
		}
		m.logger.Warn("adapter has no incremental reader; this session cannot resume after a daemon restart",
			"session", aw.sessionName, "adapter", aw.adapterName)

		ticker := time.NewTicker(m.watchPollInterval())
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				if session.HasExplicitStop(aw.projectRoot, aw.agentID) {
					return nil
				}
			case entry, ok := <-ch:
				if !ok || session.HasExplicitStop(aw.projectRoot, aw.agentID) {
					return nil
				}
				converted := session.ConvertRawEntries([]adapters.RawEntry{entry})
				if err := writeEntries(rw, converted); err != nil {
					return err
				}
				// Watch has no cursor to persist; see pollSession.
			}
		}
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		m.logger.Warn("session watcher ended", "session", aw.sessionName, "error", err)
	}
}

func (m *SessionWatcherManager) rejectWatcherSource(aw *activeWatcher, err error) {
	m.logger.Warn("session source failed ownership check; leaving cursor unchanged", "session", aw.sessionName, "error", err)
	if adapters.CanonicalAdapterName(aw.adapterName) == "codex" && errors.Is(err, os.ErrNotExist) {
		return // unavailable, not foreign; a restarted watcher may retry
	}
	if errors.Is(err, claudesource.ErrUntrustedSource) || errors.Is(err, adapterruntime.ErrUnboundSource) {
		// by the watched recording's own folder: once quarantined it leaves the
		// agent's active slot, and an agent lookup could find a newer recording
		markErr := session.MutateRecordingStateFile(filepath.Join(aw.cachePath, recordingMarker), func(state *session.RecordingState) error {
			state.SourceRejected = true
			if state.SourceRejectedReason != err.Error() {
				// a new reason is a new thing to tell the agent
				state.SourceRejectedReason, state.SourceRejectedNoticed = err.Error(), false
			}
			return nil
		})
		if markErr != nil {
			m.logger.Warn("failed to quarantine session source", "session", aw.sessionName, "error", markErr)
		}
	}
}

// validateWatcherRecording checks what the recording on disk can have
// captured (validateWatcherSource). One already shown to have stood in the
// repo (RecordingState.StoodInRepo) is checked as its reads are, so a
// transcript truncated since cannot hold it back for a later turn outside the
// repo that no byte left can vouch for.
func validateWatcherRecording(aw *activeWatcher, state *session.RecordingState) error {
	if aw.adapterName != "claude-code" || !state.StoodInRepo {
		return validateWatcherSource(aw, state.StartOffset)
	}
	snapshot, err := claudesource.Snapshot(aw.sessionFile)
	if err != nil {
		return err
	}
	_, err = validateWatcherSourceFrom(aw, claudesource.Recording{Start: state.StartOffset, StoodInRepo: true}, state.StartOffset, snapshot)
	return err
}

// validateWatcherSource checks what the recording can have captured. Turns
// before startOffset predate the recording and are never imported.
func validateWatcherSource(aw *activeWatcher, startOffset int64) error {
	if err := adapterruntime.ValidateSessionSource(adapters.CanonicalAdapterName(aw.adapterName), aw.sessionFile, aw.nativeID, aw.projectRoot); err != nil {
		return err
	}
	if aw.adapterName != "claude-code" {
		return nil
	}
	if startOffset > 0 {
		return claudesource.ValidateFrom(aw.sessionFile, aw.projectRoot, "", startOffset)
	}
	return claudesource.Validate(aw.sessionFile, aw.projectRoot, "")
}

// validateWatcherSourceFrom checks a read from offset of the recording rec
// describes, as the read plan took it from the recording's state.
func validateWatcherSourceFrom(aw *activeWatcher, rec claudesource.Recording, offset int64, snapshot os.FileInfo) (claudesource.Report, error) {
	if err := adapterruntime.ValidateSessionSource(adapters.CanonicalAdapterName(aw.adapterName), aw.sessionFile, aw.nativeID, aw.projectRoot); err != nil {
		return claudesource.Report{}, err
	}
	if aw.adapterName != "claude-code" {
		return claudesource.Report{}, nil
	}
	return claudesource.ValidateReadReport(aw.sessionFile, aw.projectRoot, "", rec, offset, false, snapshot)
}

// pollInterval is how often a session is re-read to advance its resume cursor.
const pollInterval = 2 * time.Second

// pollCursorSession retains raw-file ownership across polls. Each transaction
// reloads its durable checkpoint; failed appends/checkpoints therefore take the
// same reconciliation path on retry and never advance an in-memory-only cursor.
func (m *SessionWatcherManager) pollCursorSession(ctx context.Context, aw *activeWatcher, reader adapters.IncrementalReader) error {
	ticker := time.NewTicker(m.watchPollInterval())
	defer ticker.Stop()
	for {
		capture, err := session.DrainCursorSource(ctx, aw.projectRoot, aw.cachePath, m.homeDir(), reader, false)
		if err == nil && capture != nil {
			// the step declares and logs a batch the stream could not take
			_ = m.spoolLive(aw.cachePath, aw.projectRoot, capture.Appended)
		}
		if errors.Is(err, session.ErrNotRecording) || errors.Is(err, context.Canceled) {
			return nil
		}
		if err != nil && !errors.Is(err, session.ErrCursorSourcePending) {
			m.logger.Warn("Cursor capture deferred", "session", aw.sessionName, "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-aw.drain:
		}
	}
}

// pollSession records a session by repeatedly asking the adapter for
// everything after the cursor it last returned.
//
// The cursor comes from the adapter on every pass, so it always reflects what
// was actually consumed. That is the whole point: the previous code persisted
// the offset the watcher STARTED with, so a daemon restart re-read every entry
// written during the live phase and appended each one a second time.
func (m *SessionWatcherManager) pollSession(
	ctx context.Context, aw *activeWatcher,
	reader adapters.IncrementalReader, rw *session.RawWriter, startCursor int64,
) {
	offset := startCursor
	ticker := time.NewTicker(m.watchPollInterval())
	defer ticker.Stop()
	var lastDeferred string // dedupes the log of a source that stays uncheckable
	deferring := false      // a batch is waiting for the transcript to read settled

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if session.HasExplicitStop(aw.projectRoot, aw.agentID) {
			return
		}

		if err := adapterruntime.ValidateSessionSource(adapters.CanonicalAdapterName(aw.adapterName), aw.sessionFile, aw.nativeID, aw.projectRoot); err != nil {
			m.rejectWatcherSource(aw, err)
			return
		}
		var sourceSnapshot os.FileInfo
		if aw.adapterName == "claude-code" {
			var snapshotErr error
			sourceSnapshot, snapshotErr = claudesource.Snapshot(aw.sessionFile)
			if snapshotErr != nil {
				m.logger.Warn("session source not available", "session", aw.sessionName, "error", snapshotErr)
				continue
			}
		}
		plan, planErr := watcherReadFrom(aw, offset)
		if planErr != nil {
			if !deferring {
				deferring = true
				m.logger.WarnContext(ctx, "capture deferred: the capture cursor could not be checked against the transcript",
					"session", aw.sessionName, "adapter", aw.adapterName, "offset", offset, "error", planErr)
			}
			continue
		}
		atRead, readFrom := plan.atRead, plan.from
		entries, newOffset, err := adapters.ReadForRecording(reader, aw.sessionFile, readFrom, plan.startedAt)
		if err != nil {
			m.logger.Warn("handle-based session read failed",
				"session", aw.sessionName, "adapter", aw.adapterName, "offset", offset, "error", err,
				"transient", isPipeDrainTimeout(err))
			continue
		}
		if len(entries) == 0 && plan.reconcileAfter == nil {
			// nothing new; do NOT persist, so a cursor that went backwards or
			// stalled cannot be written over a good one
			continue
		}
		report, err := validateWatcherSourceFrom(aw, plan.recording, readFrom, sourceSnapshot)
		if err != nil {
			if errors.Is(err, claudesource.ErrUntrustedSource) || errors.Is(err, adapterruntime.ErrUnboundSource) {
				m.rejectWatcherSource(aw, err)
				return
			}
			// Anything else (the source was swapped mid-read, a directory
			// cannot be checked yet) is retryable: keep the cursor where it is
			// and look again next tick instead of ending capture until the
			// daemon's slow restart pass.
			if msg := err.Error(); msg != lastDeferred {
				lastDeferred = msg
				m.rejectWatcherSource(aw, err)
			}
			continue
		}
		lastDeferred = ""

		// Check the cursor BEFORE writing. An adapter that returns rows without
		// advancing would otherwise have those rows appended to raw.jsonl on
		// every single poll — the duplication is in the ledger, not just in
		// the persisted offset, and refusing to persist afterwards does not
		// undo it. Nothing this loop can do makes such an adapter usable, so
		// stop rather than accumulate garbage.
		if newOffset <= readFrom && len(entries) > 0 {
			m.logger.Error("adapter returned entries without advancing its cursor; stopping this recording to avoid duplicating them",
				"session", aw.sessionName, "adapter", aw.adapterName,
				"offset", offset, "returned", newOffset, "entries", len(entries))
			return
		}

		converted := session.ConvertRawEntries(entries)
		if plan.reconcileAfter != nil {
			rw.ReconcileCompactedTail(*plan.reconcileAfter)
			rw.SetReconcileContext(entries)
		}
		if report.StoodInRepo {
			rw.MarkStoodInRepo()
		}
		writeErr := m.appendBatch(aw, rw, converted, newOffset, atRead)
		rw.EndReconcile()
		if writeErr == nil && plan.reconcileAfter != nil {
			m.logger.Info("session_cursor_reconciled", "reason", session.ReasonCursorMoved, "session", aw.sessionName,
				"entries_read", len(entries), "to_offset", newOffset)
		}
		if errors.Is(writeErr, session.ErrCaptureDeferred) {
			// The transcript changed while it was read: nothing was written and
			// the cursor stays, so the next tick reads the same range again.
			// Logged once when deferral starts, not every tick it lasts.
			if !deferring {
				deferring = true
				m.logger.Warn("capture deferred: the transcript changed while it was read; retrying from the same cursor",
					"session", aw.sessionName, "adapter", aw.adapterName, "offset", offset, "error", writeErr)
			}
			continue
		}
		if writeErr != nil {
			// Advancing here would mark entries consumed that never reached
			// the ledger, and the adapter would resume past them — they are
			// unrecoverable. Stop with the cursor where it is so a restart
			// re-reads them; a duplicated batch is visible and fixable, a
			// silently dropped one is not.
			m.logger.Error("write to raw.jsonl failed; stopping this recording with the cursor unadvanced so the entries can be recovered",
				"session", aw.sessionName, "adapter", aw.adapterName, "offset", offset, "error", writeErr)
			return
		}

		if deferring {
			deferring = false
			m.logger.Info("capture resumed: the transcript read settled",
				"session", aw.sessionName, "adapter", aw.adapterName, "offset", offset, "to_offset", newOffset)
		}
		offset = newOffset
	}
}

// writeEntries writes every entry, returning the first failure. A partial batch is
// reported as a failure so the caller can decline to advance its cursor past
// entries the ledger never received.
func writeEntries(rw *session.RawWriter, entries []session.Entry) error {
	for i := range entries {
		if err := rw.WriteEntry(&entries[i]); err != nil {
			return err
		}
	}
	return nil
}

// persistOffset updates SourceOffset and EntryCount in .recording.json.
// Uses atomic write (temp file + rename) to avoid races with CLI writes.
// Errors stop the watcher, preserving its append journal for recovery.
func (m *SessionWatcherManager) persistOffset(aw *activeWatcher, offset int64, entryDelta int) error {
	return session.MutateRecordingStateFile(filepath.Join(aw.cachePath, recordingMarker), func(state *session.RecordingState) error {
		state.SourceOffset = offset
		state.EntryCount += entryDelta
		return nil
	})
}

// watcherRead is how the next read from aw's cursor goes: what the read is
// checked against, where it starts, and, when the transcript was replaced
// under the persisted cursor (session.CursorMark), the newest captured turn's
// time it is reconciled against, read whole from 0 (RawWriter
// ReconcileCompactedTail). An error wraps session.ErrCaptureDeferred: the
// cursor, or a Claude recording's state, could not be checked, so nothing is
// read from it.
type watcherRead struct {
	startedAt      time.Time
	atRead         session.TranscriptCheck
	from           int64
	reconcileAfter *time.Time
	// recording is what the read's ownership check knows of the recording,
	// taken from its state with the cursor: where it began, which a commit
	// that reconciled a compaction moved to the top of the new transcript,
	// and whether it already stood in the repo.
	recording claudesource.Recording
}

func watcherReadFrom(aw *activeWatcher, cursor int64) (watcherRead, error) {
	read := watcherRead{from: cursor, recording: claudesource.Recording{Start: aw.recordingStart}}
	state, err := session.ReadRecordingStateFile(aw.cachePath)
	if (err != nil || state == nil) && aw.adapterName == "claude-code" {
		// A Claude read is checked against the recording's proof that it stood
		// in the repo (RecordingState.StoodInRepo). Checked without it, the
		// session's next turn in a plain folder looks foreign and the whole
		// recording is held back for a state read that failed for a moment.
		// Wait for the state; a removed one ends the watcher (Cleanup).
		if err == nil {
			err = os.ErrNotExist
		}
		return read, fmt.Errorf("%w: recording state unavailable: %w", session.ErrCaptureDeferred, err)
	}
	if err != nil || state == nil {
		return read, nil // untaken: the commit counts it as changed wherever a position is untrusted
	}
	aw.recordingStart = state.StartOffset
	read.recording = claudesource.Recording{Start: state.StartOffset, StoodInRepo: state.StoodInRepo}
	read.startedAt = state.CodexTailStart()
	after, err := session.ReconcileMovedCursor(state, filepath.Join(aw.cachePath, "raw.jsonl"))
	if err != nil {
		return read, err
	}
	if after == nil {
		read.atRead = session.CheckTranscript(state)
		return read, nil
	}
	rebased := *state
	rebased.SourceOffset, rebased.StartOffset = 0, 0
	read.atRead, read.from, read.reconcileAfter = session.CheckTranscript(&rebased), 0, after
	read.recording.Start = 0 // read whole, as the commit rebases it
	return read, nil
}

func (m *SessionWatcherManager) appendBatch(aw *activeWatcher, rw *session.RawWriter, entries []session.Entry, newOffset int64, atRead session.TranscriptCheck) error {
	batch, err := rw.AppendRecordingBatch(filepath.Join(aw.cachePath, recordingMarker), entries, newOffset, atRead)
	if err != nil {
		return err
	}
	// the step declares and logs a batch the stream could not take
	_ = m.spoolLive(aw.cachePath, aw.projectRoot, batch)
	return nil
}

// spoolLive hands a batch just committed to raw.jsonl in dir to the live
// stream, when this daemon streams, and asks for a drain once it is spooled.
// Every daemon capture path calls it (C8): the tail watcher's appendBatch,
// Cursor's watcher and the hook catch-up. An error means the stream could not
// take the batch and it was declared lost.
func (m *SessionWatcherManager) spoolLive(dir, projectRoot string, batch session.AppendedBatch) error {
	m.mu.Lock()
	drain := m.liveDrain
	m.mu.Unlock()
	if drain == nil {
		return nil // this daemon does not stream
	}
	spooled, err := spoolCommitted(m.logger, dir, projectRoot, batch)
	if spooled {
		drain(dir)
	}
	return err
}

// spoolCommitted runs the shared live-spool step (livesession.SpoolCommitted)
// for a batch committed to raw.jsonl in dir, checked against the recording on
// disk now: a stop that switched it to manual publishing wrote the choice there
// (C1). Daemon recovery calls it directly, with no drain to ask for: the live
// tick finds the spooled bytes within one tick.
//
// The recording read now must be the one that committed the batch
// (batch.SessionID). When it is gone, unreadable, or another recording's, the
// batch is declared in its committer's stream instead: the cursor is past it,
// so no later capture hands it on.
//
// The background context is deliberate: the batch's cursor has already moved,
// so a watcher or sweep canceled now must not cost the stream these bytes.
func spoolCommitted(logger *slog.Logger, dir, projectRoot string, batch session.AppendedBatch) (bool, error) {
	if len(batch.Bytes) == 0 {
		return false, nil
	}
	ctx := context.Background()
	rec, err := reloadCommitter(dir, batch.SessionID)
	if err != nil {
		logger.Debug("live_session_recording_not_reloaded", "session", filepath.Base(dir), "session_id", batch.SessionID, "bytes", len(batch.Bytes), "error", err)
		// logs, at Warn and Error, whatever it declares
		return false, livesession.DeclareCommitted(ctx, projectRoot, dir, batch, err)
	}
	return livesession.SpoolCommitted(ctx, projectRoot, rec, batch)
}

// reloadCommitter reads the recording in dir again and requires it to be
// sessionID, the one that committed a batch there. Its session_path is set to
// dir: the batch was committed in dir, so that is the stream it may feed, and a
// marker's own session_path is anyone's to rewrite.
func reloadCommitter(dir, sessionID string) (*session.RecordingState, error) {
	recPath := filepath.Join(dir, recordingMarker)
	data, err := os.ReadFile(recPath)
	if err != nil {
		return nil, fmt.Errorf("reload recording: %w", err)
	}
	rec, err := session.ParseRecordingState(recPath, data)
	if err != nil {
		return nil, fmt.Errorf("reload recording: %w", err)
	}
	if rec == nil {
		return nil, errors.New("reload recording: empty marker")
	}
	if rec.SessionID != sessionID {
		return nil, fmt.Errorf("reload recording: the folder now holds %s, not %s, which committed the batch", rec.SessionID, sessionID)
	}
	rec.SessionPath = dir
	return rec, nil
}

// resolveAdapter returns the adapter for the given name.
// Uses the adapter registry which discovers external adapter binaries.
func resolveAdapter(name string) (adapters.Adapter, error) {
	adapter, err := adapters.GetAdapter(name)
	if err != nil {
		return nil, fmt.Errorf("unknown adapter: %q", name)
	}
	return adapter, nil
}

// isPipeDrainTimeout reports whether err is the os/exec WaitDelay expiry. The
// adapter already answered; the host was too loaded to drain its pipes in
// time, so the next poll retries with the cursor unchanged.
func isPipeDrainTimeout(err error) bool {
	return errors.Is(err, exec.ErrWaitDelay)
}

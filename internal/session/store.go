// Package session provides storage and management for agent session recordings.
// Sessions are stored in the XDG cache directory under context/<repo-id>/sessions/
// using a session-folder structure for organized storage of multiple output formats.
//
// TODO(server-side): move session file creation to server-side for MVP+1.
// Currently client writes all session files; server should own ledger writes.
//
// Session folder structure:
//
//	sessions/
//	└── <session-name>/
//	    ├── raw.jsonl        # unprocessed session capture
//	    ├── summary.md       # ai-generated summary
//	    └── session.md    # markdown session
//
// Session name format: YYYY-MM-DDTHH-MM-<username>-<sessionID>
// Example: 2026-01-06T14-32-ryan-Ox7f3a
package session

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/sessionid"
	"github.com/sageox/ox/internal/trace/model"
)

const (
	rawFilename = "raw.jsonl"
	jsonlExt    = ".jsonl"
)

// Store manages session storage in the ledger.
// Path structure: {project}_sageox_ledger/sessions/
// Uses session-folder structure for organized storage of multiple output formats.
type Store struct {
	basePath      string // full path to sessions directory
	cacheBasePath string // full path to cache sessions directory (<ledger>/.sageox/cache/sessions/)
}

// NewStore creates a store for the given ledger path.
// The repoContextPath should be the full path to the ledger directory
// (e.g., {project}_sageox_ledger/).
func NewStore(repoContextPath string) (*Store, error) {
	if repoContextPath == "" {
		return nil, fmt.Errorf("%w: repo context path", ErrEmptyPath)
	}

	absPath, err := filepath.Abs(repoContextPath)
	if err != nil {
		return nil, fmt.Errorf("resolve repo context path=%s: %w", repoContextPath, err)
	}

	basePath := filepath.Join(absPath, "sessions")

	// create base directory (session folders created on demand)
	if err := os.MkdirAll(basePath, 0755); err != nil {
		return nil, fmt.Errorf("create sessions dir=%s: %w", basePath, err)
	}

	return &Store{
		basePath:      basePath,
		cacheBasePath: filepath.Join(absPath, ".sageox", "cache", "sessions"),
	}, nil
}

// BasePath returns the base path where sessions are stored.
func (s *Store) BasePath() string {
	return s.basePath
}

// GenerateSessionName creates a minute-granular session folder name.
// Format: YYYY-MM-DDTHH-MM-<username>-<sessionID>
// Example: 2026-01-06T14-32-ryan-Ox7f3a
func GenerateSessionName(sessionID, username string) string {
	return generateSessionName(sessionID, username, "")
}

func generateSessionName(sessionID, username, recordingID string) string {
	now := time.Now().UTC()
	timestamp := now.Format("2006-01-02T15-04")

	// sanitize username for filesystem safety
	safeUsername := sanitizeFilename(username)
	if safeUsername == "" {
		safeUsername = "anonymous"
	}

	// sanitize sessionID for filesystem safety
	safeSessionID := sanitizeFilename(sessionID)
	if safeSessionID == "" {
		safeSessionID = "unknown"
	}

	if recordingID != "" {
		// sanitizeFilename collapses double dashes, reserving this delimiter
		// for the recording ID while keeping the agent ID at the end.
		return fmt.Sprintf("%s-%s--%s-%s", timestamp, safeUsername, recordingID, safeSessionID)
	}
	return fmt.Sprintf("%s-%s-%s", timestamp, safeUsername, safeSessionID)
}

// GenerateFilename creates a unique filename for a session (legacy format).
// Format: 2026-01-05T10-30-<username>-<agentID>.jsonl
// The timestamp uses hour-minute precision with dashes for filesystem compatibility.
// Deprecated: Use GenerateSessionName for new session-folder structure.
func GenerateFilename(username, agentID string) string {
	return GenerateSessionName(agentID, username) + jsonlExt
}

// sanitizeFilename removes or replaces characters unsafe for filenames.
func sanitizeFilename(s string) string {
	// replace path separators and other problematic chars
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, "\\", "-")
	s = strings.ReplaceAll(s, ":", "-")
	s = strings.ReplaceAll(s, "*", "-")
	s = strings.ReplaceAll(s, "?", "-")
	s = strings.ReplaceAll(s, "[", "-")
	s = strings.ReplaceAll(s, "]", "-")
	s = strings.ReplaceAll(s, "\"", "-")
	s = strings.ReplaceAll(s, "<", "-")
	s = strings.ReplaceAll(s, ">", "-")
	s = strings.ReplaceAll(s, "|", "-")
	// collapse multiple dashes
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	// trim leading/trailing dashes
	s = strings.Trim(s, "-")
	return s
}

// CreateRaw creates a new raw session file and returns a writer.
// Uses session-folder structure: <session>/raw.jsonl
// The sessionName should be generated using GenerateSessionName().
func (s *Store) CreateRaw(sessionName string) (*SessionWriter, error) {
	return s.CreateRawForProject(sessionName, "")
}

// CreateRawForProject enforces the project redaction policy at the storage boundary.
// Callers with workspace context must pass it so malformed custom rules fail closed.
func (s *Store) CreateRawForProject(sessionName, projectRoot string) (*SessionWriter, error) {
	if sessionName == "" {
		return nil, ErrEmptyFilename
	}

	// strip .jsonl extension if present (legacy callers may pass full filename)
	sessionName = strings.TrimSuffix(sessionName, jsonlExt)

	sessionPath := filepath.Join(s.basePath, sessionName)

	// create session directory
	if err := os.MkdirAll(sessionPath, 0755); err != nil {
		return nil, fmt.Errorf("create session dir=%s: %w", sessionPath, err)
	}

	filePath := filepath.Join(sessionPath, rawFilename)

	raw, err := NewRawWriter(filePath, projectRoot)
	if err != nil {
		return nil, fmt.Errorf("create session file=%s: %w", filePath, err)
	}

	return &SessionWriter{
		raw:         raw,
		filePath:    filePath,
		sessionName: sessionName,
	}, nil
}

// SessionWriter handles JSONL writing with proper header/footer semantics.
type SessionWriter struct {
	raw         *RawWriter
	filePath    string
	storeMeta   *StoreMeta
	count       int
	sessionName string // session folder name (empty for legacy files)
}

// StoreMeta contains session storage metadata written to the header.
type StoreMeta struct {
	Version   string    `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	AgentID   string    `json:"agent_id,omitempty"`
	// SessionID is the ses_<UUIDv7> recording identity minted at
	// StartRecording. The raw.jsonl header is its crash-safe carrier:
	// .recording.json is deleted at stop/abort/anti-entropy, so a daemon
	// orphan-finalize can only recover the start-minted ID from here.
	// NOTE: the alternative header format overloads the "session_id" key as
	// an agent identifier — ParseStoreMeta only accepts ses_-prefixed values
	// into this field to keep the two meanings apart.
	SessionID string `json:"session_id,omitempty"`
	// ContinuedFromSessionID is the prior durable recording identity when
	// this raw session continues a reopened native coding-agent session.
	ContinuedFromSessionID string `json:"continued_from_session_id,omitempty"`
	AgentType              string `json:"agent_type,omitempty"`
	AgentVersion           string `json:"agent_version,omitempty"` // version of the coding agent (e.g., "1.0.3")
	Model                  string `json:"model,omitempty"`         // LLM model used (e.g., "claude-sonnet-4-20250514")
	Username               string `json:"username,omitempty"`      // privacy-safe display name — via identity.AttributionDisplayName(). NOT an email.
	RepoID                 string `json:"repo_id,omitempty"`
	OxVersion              string `json:"ox_version,omitempty"` // version of ox that created this session

	// NativeSessions and StoppedAt make raw.jsonl a crash-safe carrier for
	// the two recording fields that only exist in .recording.json while a
	// session is live. The SessionEnd hook, /clear, and the daemon's orphan
	// sweep all finalize AFTER that state file is gone, so they append these
	// on a footer record (StampRawCarrier) before clearing it — a live file
	// is never rewritten, its appenders may still be open — and the reader
	// folds the footer's values in here (foldFooterCarrier), where the
	// daemon's meta.json writer picks them up. A file written whole at stop
	// carries them on the header directly. Both omitempty: recordings
	// started under an older binary carry neither.
	NativeSessions []lfs.NativeSession `json:"native_sessions,omitempty"`
	TraceCapture   *model.Capture      `json:"trace_capture,omitempty"`
	StoppedAt      *time.Time          `json:"stopped_at,omitempty"`
}

// Writable is an interface for entries that can be written to a session.
type Writable interface {
	// EntryType returns the type identifier for this entry (e.g., "message", "tool_call")
	EntryType() string
}

// WriteHeader writes the session header with metadata.
// Should be called once at the start of recording.
func (w *SessionWriter) WriteHeader(meta *StoreMeta) error {
	if meta == nil {
		meta = &StoreMeta{
			Version:   "1.0",
			CreatedAt: time.Now(),
		}
	}
	w.storeMeta = meta

	header := map[string]any{
		"type":     "header",
		"metadata": meta,
	}

	if err := w.raw.WriteRaw(header); err != nil {
		return fmt.Errorf("write header file=%s: %w", w.filePath, err)
	}
	if err := w.raw.Sync(); err != nil {
		return fmt.Errorf("sync header file=%s: %w", w.filePath, err)
	}
	return nil
}

// WriteEntry writes a single entry to the session.
func (w *SessionWriter) WriteEntry(entry Writable) error {
	if entry == nil {
		return ErrNilEntry
	}

	record := map[string]any{
		"type":      entry.EntryType(),
		"timestamp": time.Now(),
		"seq":       w.count,
		"eid":       GenerateEntryID(),
		"data":      entry,
	}

	if err := w.raw.WriteRaw(record); err != nil {
		return fmt.Errorf("write entry seq=%d file=%s: %w", w.count, w.filePath, err)
	}

	w.count++
	return nil
}

// WriteRaw writes a raw entry map directly (for flexibility).
func (w *SessionWriter) WriteRaw(data map[string]any) error {
	if data == nil {
		return ErrNilData
	}

	// add timestamp, sequence, and entry ID if not present
	if _, ok := data["timestamp"]; !ok {
		data["timestamp"] = time.Now()
	}
	if _, ok := data["seq"]; !ok {
		data["seq"] = w.count
	}
	if _, ok := data["eid"]; !ok {
		data["eid"] = GenerateEntryID()
	}

	if err := w.raw.WriteRaw(data); err != nil {
		return fmt.Errorf("write raw entry seq=%d file=%s: %w", w.count, w.filePath, err)
	}

	w.count++
	return nil
}

// WriteReplayed writes data, the line of a turn read in a replay the writer
// decides (DecideEntriesFor), as WriteRaw does, unless the recording never
// captured it (RawWriter.WriteReplayedRaw). It reports whether the original
// turn was retained: summaries and prompt counts must use retained turns only.
// Count includes emitted content-free gaps, so a gap-only recording still
// reaches the Ledger without publishing the withheld turns through its summary.
func (w *SessionWriter) WriteReplayed(entry SessionEntry, data map[string]any) (bool, error) {
	if data == nil {
		return false, ErrNilData
	}
	if _, ok := data["timestamp"]; !ok {
		data["timestamp"] = time.Now()
	}
	if _, ok := data["seq"]; !ok {
		data["seq"] = w.count
	}
	if _, ok := data["eid"]; !ok {
		data["eid"] = GenerateEntryID()
	}
	before := w.raw.Lines()
	wrote, err := w.raw.WriteReplayedRaw(entry, data)
	if err != nil {
		return false, fmt.Errorf("write replayed entry seq=%d file=%s: %w", w.count, w.filePath, err)
	}
	w.count += w.raw.Lines() - before
	return wrote, nil
}

// DecideEntriesFor makes the writer decide entries as state's recording would
// (RawWriter.DecideEntriesFor): for a writer rebuilding that recording from
// the agent's transcript.
func (w *SessionWriter) DecideEntriesFor(state *RecordingState, seen string, read []SessionEntry, before TranscriptCheck) error {
	return w.raw.DecideEntriesFor(state, seen, read, before)
}

// WriteTitle decides a title entry read from the agent's transcript and
// writes it as a title line when it is a change in the title as written
// (redacted, cleaned, clipped) inside what the recording may publish
// (RawWriter.putTitle). A writer rebuilding a recording gets every change of
// the agent's raw title, whitespace variants included, so most are not. A
// title that writes no line takes no sequence number, and Count stays the
// lines written.
func (w *SessionWriter) WriteTitle(entry SessionEntry) error {
	data := TitleLine(entry)
	data["seq"] = w.count
	data["eid"] = GenerateEntryID()
	written, err := w.raw.decideTitleLineLocked(data, entry)
	if err != nil {
		return fmt.Errorf("write title seq=%d file=%s: %w", w.count, w.filePath, err)
	}
	if written {
		w.count++
	}
	return nil
}

// Count returns the number of entries written (excluding header/footer).
func (w *SessionWriter) Count() int {
	return w.count
}

// FilePath returns the path to the session file.
func (w *SessionWriter) FilePath() string {
	return w.filePath
}

// SessionName returns the session folder name (empty for legacy files).
func (w *SessionWriter) SessionName() string {
	return w.sessionName
}

// Close writes the footer and closes the file.
func (w *SessionWriter) Close() error {
	footer := map[string]any{
		"type":        "footer",
		"closed_at":   time.Now(),
		"entry_count": w.count,
	}

	if err := w.raw.WriteRaw(footer); err != nil {
		w.raw.Close()
		return fmt.Errorf("write footer file=%s: %w", w.filePath, err)
	}

	if err := w.raw.Sync(); err != nil {
		w.raw.Close()
		return fmt.Errorf("sync file=%s: %w", w.filePath, err)
	}

	return w.raw.Close()
}

// SessionInfo contains metadata about a stored session.
type SessionInfo struct {
	SessionName     string              `json:"session_name,omitempty"` // session folder name (empty for legacy)
	Filename        string              `json:"filename"`               // file name only
	FilePath        string              `json:"file_path"`              // full path to file
	Type            string              `json:"type"`                   // "raw" or "events"
	Size            int64               `json:"size"`
	CreatedAt       time.Time           `json:"created_at"`
	ModTime         time.Time           `json:"mod_time"`
	HydrationStatus lfs.HydrationStatus `json:"hydration_status,omitempty"`   // hydrated/dehydrated/partial
	Username        string              `json:"username,omitempty"`           // from meta.json
	Title           string              `json:"title,omitempty"`              // from meta.json
	Summary         string              `json:"summary,omitempty"`            // from meta.json
	Recording       bool                `json:"recording,omitempty"`          // true if session is actively being recorded
	Held            bool                `json:"held,omitempty"`               // kept on this machine until 'ox session upload' (.held marker)
	AgentID         string              `json:"agent_id,omitempty"`           // from .recording.json when recording
	EntryCount      int                 `json:"entry_count,omitempty"`        // from .recording.json or meta.json
	IsSubagent      bool                `json:"is_subagent,omitempty"`        // true if spawned by a parent session
	ParentPID       int                 `json:"parent_pid,omitempty"`         // from .recording.json for liveness detection
	ParentStartTime int64               `json:"parent_start_time,omitempty"`  // from .recording.json; see RecordingState.ParentStartTime
	Origin          string              `json:"origin,omitempty"`             // session origin: "human", "subagent", "agent"
	HasRawData      bool                `json:"has_raw_data,omitempty"`       // true if raw.jsonl exists with content on disk
	StopReason      string              `json:"stop_reason,omitempty"`        // how session ended (StopReason* constants)
	SuspendedAt     *time.Time          `json:"suspended_at,omitempty"`       // ADR-020: non-nil while session is actively paused
	StopDetail      string              `json:"stop_detail,omitempty"`        // human-readable detail (matched message, capped 512B)
	StopSource      string              `json:"stop_source,omitempty"`        // adapterprotocol.TerminalSource* (structured / regex / exit_code)
	StopPatternID   string              `json:"stop_pattern_id,omitempty"`    // which adapter pattern fired (for telemetry / drift detection)
	StopResetsAtRaw string              `json:"stop_resets_at_raw,omitempty"` // raw reset-time substring as matched
	StopResetsAt    *time.Time          `json:"stop_resets_at,omitempty"`     // parsed absolute reset time, may be nil even when raw populated
	// LocalReason is why the session stays on this machine when something other
	// than a finished upload keeps it here: a quarantined source or a hold. Empty
	// for a session that is not held back. For display; it is never parsed.
	LocalReason string `json:"local_reason,omitempty"`

	// Draft reports that this row came from a meta.json-only draft placeholder
	// published mid-recording, NOT a finalized session. Load-bearing for
	// classification: a ledger directory holding only a draft must not be
	// reported as uploaded, or `ox session list` shows live recordings as
	// finished and `ox session abort <name>` refuses to run.
	Draft bool `json:"draft,omitempty"`
}

// ListSessions returns session files from the last 7 days, sorted by date descending.
// Use ListSessionsSince for custom time windows or ListAllSessions for all sessions.
func (s *Store) ListSessions() ([]SessionInfo, error) {
	return s.ListSessionsSince(time.Now().Add(-DefaultListWindow))
}

// ListAllSessions returns all session files regardless of age.
// This may be slow with many sessions due to meta.json reads.
func (s *Store) ListAllSessions() ([]SessionInfo, error) {
	return s.ListSessionsSince(time.Time{})
}

// ListSessionsSince returns session files created after the given time.
// Pass zero time to list all sessions.
func (s *Store) ListSessionsSince(since time.Time) ([]SessionInfo, error) {
	sessions, err := s.listSessionSessions(since)
	if err != nil {
		return nil, fmt.Errorf("list session sessions: %w", err)
	}

	// sort by mod time descending (newest first)
	slices.SortFunc(sessions, func(a, b SessionInfo) int {
		return b.ModTime.Compare(a.ModTime)
	})

	return sessions, nil
}

// DefaultListWindow is the default time window for listing sessions.
// Only sessions within this window will have meta.json read for hydration status.
// Use time.Duration(0) to list all sessions.
const DefaultListWindow = 7 * 24 * time.Hour

// listSessionSessions lists sessions from session folders.
// Includes both hydrated sessions (with content files) and dehydrated sessions
// (only meta.json present, content in LFS blob storage).
// If since is non-zero, only sessions created after that time are fully processed;
// older sessions are skipped entirely for performance.
func (s *Store) listSessionSessions(since time.Time) ([]SessionInfo, error) {
	entries, err := os.ReadDir(s.basePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read sessions dir=%s: %w", s.basePath, err)
	}

	var sessions []SessionInfo

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()

		// parse timestamp from directory name to filter by time
		sessionTime := parseFilenameTimestamp(name)
		if !since.IsZero() && !sessionTime.IsZero() && sessionTime.Before(since) {
			continue // skip sessions older than the cutoff
		}

		sessionPath := filepath.Join(s.basePath, name)

		// check hydration status from meta.json if present
		var hydrationStatus lfs.HydrationStatus
		var username, title, summary string
		var createdAt time.Time
		var isDraft bool
		meta, metaErr := lfs.ReadSessionMeta(sessionPath)
		if metaErr == nil && meta != nil {
			cachePath := filepath.Join(s.cacheBasePath, name)
			hydrationStatus = lfs.CheckHydrationStatusWithCache(sessionPath, cachePath, meta)
			username = meta.Username
			title = meta.Title
			summary = meta.Summary
			createdAt = meta.CreatedAt
			isDraft = meta.IsDraft()
		}

		// prefer timestamp from directory name
		if parsedTime := parseFilenameTimestamp(name); !parsedTime.IsZero() {
			createdAt = parsedTime
		}

		// check if this session is actively being recorded
		var isRecording bool
		var recordingAgentID string
		var recordingStartedAt time.Time
		var recordingEntryCount int
		var isSubagent bool
		var parentPID int
		var parentStartTime int64
		var origin string
		var suspendedAt *time.Time
		var quarantine string
		recPath := filepath.Join(sessionPath, recordingFile)
		if recData, recErr := os.ReadFile(recPath); recErr == nil {
			var recState RecordingState
			if err := json.Unmarshal(recData, &recState); err == nil {
				isRecording = true
				recordingAgentID = recState.AgentID
				recordingStartedAt = recState.StartedAt
				recordingEntryCount = recState.EntryCount
				isSubagent = recState.IsSubagent()
				parentPID = recState.ParentPID
				parentStartTime = recState.ParentStartTime
				origin = recState.Origin
				if recState.SourceRejected {
					quarantine = QuarantineReasonText(recState.SourceRejectedReason)
				}
				// ADR-020: ClassifySession branches on SessionInfo.SuspendedAt to
				// return StatusSuspended; without this propagation, suspended
				// active sessions get reported as plain "recording".
				if recState.SuspendedAt != nil {
					ts := *recState.SuspendedAt
					suspendedAt = &ts
				}
				if !recState.StartedAt.IsZero() && createdAt.IsZero() {
					createdAt = recState.StartedAt
				}
			}
		}

		// skip empty stale recording stubs (no raw.jsonl, older than 48 hours)
		// these accumulate when agents exit without calling session stop
		if isRecording && !recordingStartedAt.IsZero() && time.Since(recordingStartedAt) > 48*time.Hour {
			if _, statErr := os.Stat(filepath.Join(sessionPath, rawFilename)); os.IsNotExist(statErr) {
				continue // empty stub, skip
			}
		}

		// Create ONE entry per session directory (not per file)
		// Prefer raw.jsonl as the primary file, fallback to checking for any content
		rawPath := filepath.Join(sessionPath, rawFilename)
		var filePath string
		var fileSize int64
		var modTime time.Time
		var hasRawData bool

		if info, err := os.Stat(rawPath); err == nil {
			// raw.jsonl exists (hydrated, pointer stub, or recording in progress)
			filePath = rawPath
			fileSize = info.Size()
			// A pointer stub HAS raw data — it just lives in the content
			// store. Reporting false would make `ox session list` claim every
			// synced session is empty, since dehydrated is the normal state
			// for a ledger clone. HasSubstantiveEntries excludes pointers as
			// of GH #710, so classify explicitly here.
			switch ClassifyRawFile(rawPath) {
			case RawSubstantive, RawPointerStub:
				hasRawData = true
			case RawMissing, RawHeaderOnly:
				hasRawData = false
			}
			modTime = info.ModTime()
			if createdAt.IsZero() {
				createdAt = info.ModTime()
			}
		} else if meta != nil {
			// dehydrated session (only meta.json exists)
			// use raw.jsonl reference from manifest if available
			if ref, ok := meta.Files[rawFilename]; ok {
				filePath = rawPath
				fileSize = ref.Size
			}
			modTime = createdAt
			if createdAt.IsZero() {
				createdAt = time.Now()
			}
		} else if isRecording {
			// no raw.jsonl yet but recording is active (just started)
			filePath = recPath
			if recInfo, statErr := os.Stat(recPath); statErr == nil {
				modTime = recInfo.ModTime()
				if createdAt.IsZero() {
					createdAt = recInfo.ModTime()
				}
			} else {
				modTime = createdAt
			}
		} else {
			// no meta.json, no raw.jsonl, no recording — skip
			continue
		}

		held := IsHeld(sessionPath)

		// add single entry for this session
		sessions = append(sessions, SessionInfo{
			SessionName:     name,
			Filename:        filepath.Base(filePath),
			FilePath:        filePath,
			Type:            "raw",
			Size:            fileSize,
			CreatedAt:       createdAt,
			ModTime:         modTime,
			HydrationStatus: hydrationStatus,
			Username:        username,
			Title:           title,
			Summary:         summary,
			Recording:       isRecording,
			AgentID:         recordingAgentID,
			EntryCount:      entryCount(isRecording, recordingEntryCount, meta),
			IsSubagent:      isSubagent,
			ParentPID:       parentPID,
			ParentStartTime: parentStartTime,
			Origin:          origin,
			HasRawData:      hasRawData,
			StopReason:      stopReason(meta),
			SuspendedAt:     suspendedAt,
			StopDetail:      stopMetaString(meta, func(m *lfs.SessionMeta) string { return m.StopDetail }),
			StopSource:      stopMetaString(meta, func(m *lfs.SessionMeta) string { return m.StopSource }),
			StopPatternID:   stopMetaString(meta, func(m *lfs.SessionMeta) string { return m.StopPatternID }),
			StopResetsAtRaw: stopMetaString(meta, func(m *lfs.SessionMeta) string { return m.StopResetsAtRaw }),
			StopResetsAt:    stopMetaTime(meta),
			Draft:           isDraft,
			Held:            held,
			LocalReason:     localReasonFor(sessionPath, quarantine, held),
		})
	}

	return sessions, nil
}

// QuarantineReasonText is a quarantined recording's stored reason as a coworker
// reads it: without the internal error prefix, on one line with control and
// format characters removed, capped, and with a fallback for a quarantine
// written before the reason was kept. The stored text comes from a marker file
// a Ledger writer could also have written, so it never reaches a terminal raw.
func QuarantineReasonText(stored string) string {
	reason := strings.TrimPrefix(stored, "claude source has untrusted ownership: ")
	reason = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, reason)
	if runes := []rune(reason); len(runes) > 300 {
		reason = string(runes[:300]) + "..."
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		return "held back for ownership review (see 'ox doctor')"
	}
	return reason
}

// localReasonFor returns why the session in sessionPath stays on this machine:
// the quarantine reason if it has one, else the reason its hold names.
func localReasonFor(sessionPath, quarantine string, held bool) string {
	if quarantine != "" {
		return quarantine
	}
	if !held {
		return ""
	}
	hold, err := ReadHoldMarker(sessionPath)
	if err != nil {
		return "held on this machine"
	}
	switch hold.Reason {
	case HoldManualPublishing:
		return "held because session_publishing is manual; publish with 'ox session upload " + filepath.Base(sessionPath) + "'"
	case HoldDeletedOnServer:
		return "held because it was deleted on SageOx while it streamed"
	default:
		return "held on this machine"
	}
}

// stopReason extracts the stop reason from meta.json, if present.
func stopReason(meta *lfs.SessionMeta) string {
	if meta != nil {
		return meta.StopReason
	}
	return ""
}

// stopMetaString lifts a string field off meta.json safely.
func stopMetaString(meta *lfs.SessionMeta, pick func(*lfs.SessionMeta) string) string {
	if meta == nil {
		return ""
	}
	return pick(meta)
}

// stopMetaTime lifts the parsed reset-at timestamp off meta.json safely.
func stopMetaTime(meta *lfs.SessionMeta) *time.Time {
	if meta == nil {
		return nil
	}
	return meta.StopResetsAt
}

// entryCount returns the best available entry count for a session.
// For active recordings, uses the live count from .recording.json.
// For uploaded sessions, uses the count stored in meta.json.
func entryCount(isRecording bool, recordingCount int, meta *lfs.SessionMeta) int {
	if isRecording {
		return recordingCount
	}
	if meta != nil {
		return meta.EntryCount
	}
	return 0
}

// ListRawSessionsSince returns only raw session files created after the given time.
func (s *Store) ListRawSessionsSince(since time.Time) ([]SessionInfo, error) {
	sessions, err := s.listSessionSessions(since)
	if err != nil {
		return nil, err
	}

	var files []SessionInfo
	for _, t := range sessions {
		if t.Type == "raw" {
			files = append(files, t)
		}
	}

	slices.SortFunc(files, func(a, b SessionInfo) int {
		return b.ModTime.Compare(a.ModTime)
	})

	return files, nil
}

// ListSessionNames returns unique session folder names, sorted by date descending.
func (s *Store) ListSessionNames() ([]string, error) {
	entries, err := os.ReadDir(s.basePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read sessions dir=%s: %w", s.basePath, err)
	}

	var sessions []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sessions = append(sessions, entry.Name())
	}

	// sort by timestamp descending (newest first)
	slices.SortFunc(sessions, func(a, b string) int {
		timeA := parseFilenameTimestamp(a)
		timeB := parseFilenameTimestamp(b)
		return timeB.Compare(timeA)
	})

	return sessions, nil
}

// ResolveSessionName resolves a partial session name (e.g. agent ID suffix like "OxKMZN")
// to the full session directory name (e.g. "2026-01-28T18-56-ajit-sageox-ai-OxKMZN").
// Returns the input unchanged if it already matches exactly or no match is found.
// Returns an error if multiple sessions match the suffix.
func (s *Store) ResolveSessionName(name string) (string, error) {
	// check exact match first
	if _, err := os.Stat(filepath.Join(s.basePath, name)); err == nil {
		return name, nil
	}

	sessionNames, err := s.ListSessionNames()
	if err != nil {
		return name, err
	}

	var matches []string
	for _, sessionName := range sessionNames {
		if strings.HasSuffix(sessionName, "-"+name) {
			matches = append(matches, sessionName)
		}
	}

	switch len(matches) {
	case 0:
		return name, nil // no match, return as-is (caller will get a clear "not found" error)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("ambiguous session name %q matches %d sessions: %s",
			name, len(matches), strings.Join(matches, ", "))
	}
}

// GetSessionPath returns the full path to a session folder.
func (s *Store) GetSessionPath(sessionName string) string {
	return filepath.Join(s.basePath, sessionName)
}

// ResolveContentFile returns the path to a content file, checking the primary
// session directory first, then the cache. Cache files are never LFS pointers.
func (s *Store) ResolveContentFile(sessionName, filename string) string {
	primary := filepath.Join(s.basePath, sessionName, filename)
	if _, err := os.Stat(primary); err == nil && !lfs.IsPointerFile(primary) {
		return primary
	}
	if s.cacheBasePath != "" {
		cached := filepath.Join(s.cacheBasePath, sessionName, filename)
		if _, err := os.Stat(cached); err == nil {
			return cached
		}
	}
	return primary // caller handles missing file
}

// CacheSessionPath returns the cache path for a session's content files.
func (s *Store) CacheSessionPath(sessionName string) string {
	return filepath.Join(s.cacheBasePath, sessionName)
}

// PreserveSessionCache saves prepared session content in the canonical recovery
// cache before pointer conversion. It returns the extra copy to prune after a
// successful push, or an empty path when the original cache is already canonical.
// The original recording cache is left intact, including through symlink aliases.
func (s *Store) PreserveSessionCache(sessionDir, originalCacheDir string) (string, error) {
	cacheDir := s.CacheSessionPath(filepath.Base(sessionDir))
	originalInfo, originalErr := os.Stat(originalCacheDir)
	cacheInfo, cacheErr := os.Stat(cacheDir)
	if originalErr == nil && cacheErr == nil && os.SameFile(originalInfo, cacheInfo) {
		return "", nil
	}

	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return "", fmt.Errorf("read prepared session: %w", err)
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return "", fmt.Errorf("create session recovery cache: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		src := filepath.Join(sessionDir, entry.Name())
		if lfs.IsPointerFile(src) {
			continue // retain existing real content, never replace it with a stub
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return "", fmt.Errorf("read session artifact %s: %w", entry.Name(), err)
		}
		if err := fileutil.AtomicWriteBytes(filepath.Join(cacheDir, entry.Name()), data, 0o600); err != nil {
			return "", fmt.Errorf("preserve session artifact %s: %w", entry.Name(), err)
		}
	}
	return cacheDir, nil
}

// IsSessionHydrated checks if content files exist locally for a session.
// Returns true if content files are present in the session directory or cache
// (authored locally, hydrated in-place, or downloaded to cache).
func (s *Store) IsSessionHydrated(sessionName string) bool {
	sessionPath := s.GetSessionPath(sessionName)
	meta, err := lfs.ReadSessionMeta(sessionPath)
	if err != nil {
		// no meta.json — check for raw.jsonl as fallback (legacy or pre-LFS sessions)
		rawPath := s.ResolveContentFile(sessionName, rawFilename)
		_, rawErr := os.Stat(rawPath)
		return rawErr == nil
	}
	cachePath := filepath.Join(s.cacheBasePath, sessionName)
	return lfs.CheckHydrationStatusWithCache(sessionPath, cachePath, meta) == lfs.HydrationStatusHydrated
}

// CheckNeedsDownload returns the session name if the session exists as a stub
// (meta.json present but content files not hydrated).
// Returns empty string if the session doesn't exist or is already hydrated.
func (s *Store) CheckNeedsDownload(name string) string {
	sessionName := strings.TrimSuffix(name, jsonlExt)
	sessionPath := filepath.Join(s.basePath, sessionName)

	// check if session directory exists
	if _, err := os.Stat(sessionPath); os.IsNotExist(err) {
		return ""
	}

	// check if meta.json exists (indicates the session was synced)
	metaPath := filepath.Join(sessionPath, "meta.json")
	if _, err := os.Stat(metaPath); err != nil {
		return ""
	}

	// if not hydrated, it needs download
	if !s.IsSessionHydrated(sessionName) {
		return sessionName
	}

	return ""
}

// ReadLFSSessionMeta reads the LFS meta.json for a session.
// Returns nil if the session has no meta.json (legacy or pre-LFS session).
func (s *Store) ReadLFSSessionMeta(sessionName string) (*lfs.SessionMeta, error) {
	sessionPath := s.GetSessionPath(sessionName)
	return lfs.ReadSessionMeta(sessionPath)
}

// inferTypeFromFilename returns "raw" for session files, empty string otherwise.
func inferTypeFromFilename(filename string) string {
	switch filename {
	case rawFilename: // "raw.jsonl"
		return "raw"
	default:
		return ""
	}
}

// parseFilenameTimestamp extracts timestamp from filename/session format: 2006-01-02T15-04-*
func parseFilenameTimestamp(name string) time.Time {
	// expect format: 2006-01-02T15-04-username-sessionid[.jsonl]
	if len(name) < 16 {
		return time.Time{}
	}

	// extract timestamp portion (first 16 chars: 2006-01-02T15-04)
	timestampStr := name[:16]
	t, err := time.ParseInLocation("2006-01-02T15-04", timestampStr, time.UTC)
	if err != nil {
		return time.Time{}
	}
	return t
}

// StoredSession represents a read session with its entries.
// This is distinct from Session in secrets.go which is for redaction.
type StoredSession struct {
	Info    SessionInfo      `json:"info"`
	Meta    *StoreMeta       `json:"metadata,omitempty"`
	Entries []map[string]any `json:"entries"`
	Footer  map[string]any   `json:"footer,omitempty"`
}

// ReadSession reads a session by session name or filename.
// Checks the primary session directory and cache for content files.
func (s *Store) ReadSession(name string) (*StoredSession, error) {
	// strip .jsonl if present for compatibility
	sessionName := strings.TrimSuffix(name, jsonlExt)

	// find raw.jsonl in session dir or cache
	rawPath := s.ResolveContentFile(sessionName, rawFilename)
	if _, err := os.Stat(rawPath); err == nil {
		return s.readSessionFile(rawPath, "raw", sessionName)
	}

	return nil, fmt.Errorf("%w: name=%s", ErrSessionNotFound, name)
}

// ReadSessionRaw reads the raw session from a session folder.
func (s *Store) ReadSessionRaw(sessionName string) (*StoredSession, error) {
	filePath := s.ResolveContentFile(sessionName, rawFilename)
	return s.readSessionFile(filePath, "raw", sessionName)
}

// ReadRawSession reads the raw session file from a session folder.
func (s *Store) ReadRawSession(filename string) (*StoredSession, error) {
	sessionName := strings.TrimSuffix(filename, jsonlExt)
	filePath := s.ResolveContentFile(sessionName, rawFilename)
	return s.readSessionFile(filePath, "raw", sessionName)
}

// readSessionFile reads and parses a session file.
func (s *Store) readSessionFile(filePath, sessionType, sessionName string) (*StoredSession, error) {
	// detect LFS stubs before attempting to parse as JSONL
	if lfs.IsPointerFile(filePath) {
		return nil, fmt.Errorf("%w: %s is an LFS stub", ErrSessionNotHydrated, filePath)
	}

	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open session file=%s: %w", filePath, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat session file=%s: %w", filePath, err)
	}

	// determine the name to parse for timestamp
	nameForTimestamp := filepath.Base(filePath)
	if sessionName != "" {
		nameForTimestamp = sessionName
	}

	session := &StoredSession{
		Info: SessionInfo{
			SessionName: sessionName,
			Filename:    filepath.Base(filePath),
			FilePath:    filePath,
			Type:        sessionType,
			Size:        info.Size(),
			CreatedAt:   parseFilenameTimestamp(nameForTimestamp),
			ModTime:     info.ModTime(),
		},
		Entries: make([]map[string]any, 0),
	}

	scanner := bufio.NewScanner(f)
	// increase buffer size for potentially large entries
	scanner.Buffer(make([]byte, 1024*1024), 10*1024*1024)

	for scanner.Scan() {
		var entry map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue // skip invalid lines
		}

		entryType, _ := entry["type"].(string)
		switch entryType {
		case "header":
			if metadata, ok := entry["metadata"].(map[string]any); ok {
				session.Meta = ParseStoreMeta(metadata)
			}
		case "footer":
			session.Footer = mergeFooter(session.Footer, entry)
			foldFooterCarrier(session.Meta, entry)
		default:
			// check for _meta header format (alternative header style)
			if meta, ok := entry["_meta"].(map[string]any); ok {
				session.Meta = ParseStoreMeta(meta)
				continue
			}
			session.Entries = append(session.Entries, entry)
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read session file=%s: %w", filePath, err)
	}

	return session, nil
}

// ReadSessionFromPath reads and parses a JSONL session from an arbitrary file path.
func ReadSessionFromPath(filePath string) (*StoredSession, error) {
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}

	// detect LFS stubs before attempting to parse as JSONL
	if lfs.IsPointerFile(absPath) {
		return nil, fmt.Errorf("%w: %s is an LFS stub", ErrSessionNotHydrated, absPath)
	}

	f, err := os.Open(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: path=%s", ErrSessionNotFound, absPath)
		}
		return nil, fmt.Errorf("open file: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat file: %w", err)
	}

	session := &StoredSession{
		Info: SessionInfo{
			Filename:  filepath.Base(absPath),
			FilePath:  absPath,
			Type:      "raw", // assume raw for external files
			Size:      info.Size(),
			CreatedAt: parseFilenameTimestamp(filepath.Base(absPath)),
			ModTime:   info.ModTime(),
		},
		Entries: make([]map[string]any, 0),
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 10*1024*1024)

	for scanner.Scan() {
		var entry map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue // skip invalid lines
		}

		entryType, _ := entry["type"].(string)
		switch entryType {
		case "header":
			if metadata, ok := entry["metadata"].(map[string]any); ok {
				session.Meta = ParseStoreMeta(metadata)
			}
		case "footer":
			session.Footer = mergeFooter(session.Footer, entry)
			foldFooterCarrier(session.Meta, entry)
		default:
			// check for _meta header format (alternative header style)
			if meta, ok := entry["_meta"].(map[string]any); ok {
				session.Meta = ParseStoreMeta(meta)
				continue
			}
			session.Entries = append(session.Entries, entry)
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}

	return session, nil
}

// ResolveSessionID picks the durable ses_ recording ID for a finalizing
// session. Precedence: preserved (an ID a prior finalize attempt already
// wrote to meta.json) beats startMinted (the ID minted at recording start,
// carried by .recording.json or the raw-header carrier); "" means the caller
// mints fresh (legacy recordings only). Single source of truth for stop,
// recover, and daemon finalize so the three paths can never drift.
func ResolveSessionID(preserved, startMinted string) string {
	if preserved != "" {
		return preserved
	}
	return startMinted
}

// ResolveOrMintSessionID applies ResolveSessionID precedence and mints a
// fresh ses_<UUIDv7> only when neither a preserved nor a start-minted ID
// exists (a legacy recording with no durable identity anywhere). This is
// the single chokepoint for "mint as last resort" — every meta.json writer
// (CLI stop, CLI recover, doctor retry-upload, manual upload, daemon
// finalize) must resolve its SessionID through this function rather than
// minting inline, so a call site can never accidentally skip past a
// preserved or header-carried ID and rotate an identity that already
// exists.
func ResolveOrMintSessionID(preserved, startMinted string) string {
	if resolved := ResolveSessionID(preserved, startMinted); resolved != "" {
		return resolved
	}
	return sessionid.GenerateSessionID()
}

// ReadHeaderSessionID returns the ses_ ID carried in the first-line header
// of the raw.jsonl at path, or "" for legacy/foreign/absent headers. This is
// the crash-safe-carrier read for paths where .recording.json is already
// gone (recover, daemon orphan finalize).
func ReadHeaderSessionID(path string) string {
	if meta := ReadHeaderMeta(path); meta != nil {
		return meta.SessionID
	}
	return ""
}

// ReadHeaderMeta returns the metadata of the first-line header of the
// raw.jsonl at path, or nil for a legacy, foreign or absent header.
func ReadHeaderMeta(path string) *StoreMeta {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 10*1024*1024)
	if !scanner.Scan() {
		return nil
	}
	var entry map[string]any
	if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
		return nil
	}
	if metadata, ok := entry["metadata"].(map[string]any); ok && entry["type"] == "header" {
		return ParseStoreMeta(metadata)
	}
	if m, ok := entry["_meta"].(map[string]any); ok {
		return ParseStoreMeta(m)
	}
	return nil
}

// mergeFooter folds a footer record into the footer accumulated so far. A
// file can carry more than one footer — the close-time footer with
// entry_count or exit_reason, then a carrier footer a finalize door appended
// (StampRawCarrier) — and the documented rule is last value per FIELD, so a
// later footer must never erase fields it does not itself carry.
func mergeFooter(acc, footer map[string]any) map[string]any {
	if acc == nil {
		acc = make(map[string]any, len(footer))
	}
	for k, v := range footer {
		acc[k] = v
	}
	return acc
}

// foldFooterCarrier copies the recording-carrier fields a finalize door
// appended on a footer record (StampRawCarrier) into meta: native_sessions
// and stopped_at. A later footer wins per field; a footer without them
// leaves meta untouched. Presence is what counts, not length: a footer that
// carries an explicit empty list is a statement that the recording observed
// no ids and overrides an earlier list, while a footer that omits the key —
// or carries one that does not decode — leaves the earlier list alone.
// Nothing is folded into a nil meta — a raw.jsonl with no header is already
// unusable to every consumer of these fields.
func foldFooterCarrier(meta *StoreMeta, footer map[string]any) {
	if meta == nil {
		return
	}
	if sessions, present := decodeNativeSessions(footer); present {
		meta.NativeSessions = sessions
	}
	carrier := ParseStoreMeta(footer)
	if carrier.TraceCapture != nil {
		meta.TraceCapture = carrier.TraceCapture
	}
	if carrier.StoppedAt != nil {
		meta.StoppedAt = carrier.StoppedAt
	}
}

// decodeNativeSessions returns the native_sessions list carried by m and
// whether the key was present AND decoded. Decoding goes through JSON so the
// same struct tags that wrote the list read it back; a malformed list reports
// absent so the rest of the metadata is still usable.
func decodeNativeSessions(m map[string]any) ([]lfs.NativeSession, bool) {
	raw, ok := m["native_sessions"]
	if !ok || raw == nil {
		return nil, false
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, false
	}
	var sessions []lfs.NativeSession
	if err := json.Unmarshal(data, &sessions); err != nil {
		return nil, false
	}
	if sessions == nil {
		sessions = []lfs.NativeSession{}
	}
	return sessions, true
}

// ParseStoreMeta converts a map to StoreMeta struct.
// Supports both standard format (version, agent_id, created_at) and
// alternative format (schema_version, session_id, started_at).
func ParseStoreMeta(m map[string]any) *StoreMeta {
	meta := &StoreMeta{}

	// version (or schema_version)
	if v, ok := m["version"].(string); ok {
		meta.Version = v
	} else if v, ok := m["schema_version"].(string); ok {
		meta.Version = v
	}

	// agent_id (or session_id — the alternative format overloads that key
	// as an agent identifier; ses_-prefixed values are the ox recording ID
	// and must not be mistaken for an agent)
	if v, ok := m["agent_id"].(string); ok {
		meta.AgentID = v
	} else if v, ok := m["session_id"].(string); ok && !sessionid.IsValidSessionID(v) {
		meta.AgentID = v
	}

	// ses_ recording identity (ox headers only; guarded so alternative-format
	// agent identifiers never land here)
	if v, ok := m["session_id"].(string); ok && sessionid.IsValidSessionID(v) {
		meta.SessionID = v
	}
	if v, ok := m["continued_from_session_id"].(string); ok && sessionid.IsValidSessionID(v) {
		meta.ContinuedFromSessionID = v
	}

	if v, ok := m["agent_type"].(string); ok {
		meta.AgentType = v
	}
	if v, ok := m["agent_version"].(string); ok {
		meta.AgentVersion = v
	}
	if v, ok := m["model"].(string); ok {
		meta.Model = v
	}

	// username (or ox_username)
	if v, ok := m["username"].(string); ok {
		meta.Username = v
	} else if v, ok := m["ox_username"].(string); ok {
		meta.Username = v
	}

	if v, ok := m["repo_id"].(string); ok {
		meta.RepoID = v
	}
	if v, ok := m["ox_version"].(string); ok {
		meta.OxVersion = v
	}

	// native_sessions / stopped_at: decode through JSON so the same struct
	// tags that wrote them read them back (no hand-rolled field mapping to
	// drift). A malformed list is dropped rather than failing the whole
	// header — the rest of the metadata is still worth having.
	if sessions, present := decodeNativeSessions(m); present && len(sessions) > 0 {
		meta.NativeSessions = sessions
	}
	if raw, ok := m["trace_capture"]; ok && raw != nil {
		if data, err := json.Marshal(raw); err == nil {
			var capture model.Capture
			if json.Unmarshal(data, &capture) == nil {
				meta.TraceCapture = &capture
			}
		}
	}
	// RFC3339Nano also accepts a plain RFC3339 value, so one parse covers
	// both the nanosecond form ox writes and a hand-written second-precision one.
	if v, ok := m["stopped_at"].(string); ok && v != "" {
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			meta.StoppedAt = &t
		}
	}

	// created_at (or started_at)
	createdAtStr := ""
	if v, ok := m["created_at"].(string); ok {
		createdAtStr = v
	} else if v, ok := m["started_at"].(string); ok {
		createdAtStr = v
	}
	if createdAtStr != "" {
		if t, err := time.Parse(time.RFC3339Nano, createdAtStr); err == nil {
			meta.CreatedAt = t
		} else if t, err := time.Parse(time.RFC3339, createdAtStr); err == nil {
			meta.CreatedAt = t
		}
	}

	return meta
}

// GetLatest returns the most recent session info (from any type).
// Searches all sessions regardless of age.
func (s *Store) GetLatest() (*SessionInfo, error) {
	sessions, err := s.ListAllSessions()
	if err != nil {
		return nil, err
	}

	if len(sessions) == 0 {
		return nil, ErrNoSessions
	}

	// already sorted by date descending
	return &sessions[0], nil
}

// GetLatestRaw returns the most recent raw session info.
// Searches all sessions regardless of age.
func (s *Store) GetLatestRaw() (*SessionInfo, error) {
	sessions, err := s.ListRawSessionsSince(time.Time{})
	if err != nil {
		return nil, err
	}

	if len(sessions) == 0 {
		return nil, ErrNoRawSessions
	}

	return &sessions[0], nil
}

// Delete removes a session folder by its exact directory name, not a legacy filename.
func (s *Store) Delete(name string) error {
	// Only a single, non-traversal component: names may contain ".." (the name
	// sanitizer keeps periods), but never "..", ".", or a separator.
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("session name %q must be a single path component", name)
	}

	// Never normalize a name (e.g. strip .jsonl) into the store root or a
	// different session. A single component cannot leave basePath.
	sessionPath := filepath.Join(s.basePath, name)
	if info, err := os.Stat(sessionPath); err == nil && info.IsDir() {
		if err := os.RemoveAll(sessionPath); err != nil {
			return fmt.Errorf("delete session folder=%s: %w", sessionPath, err)
		}
		return nil
	}

	return fmt.Errorf("%w: name=%s", ErrSessionNotFound, name)
}

// DeleteSession removes a session folder and all its contents.
func (s *Store) DeleteSession(sessionName string) error {
	sessionPath := filepath.Join(s.basePath, sessionName)
	if _, err := os.Stat(sessionPath); os.IsNotExist(err) {
		return fmt.Errorf("%w: session=%s", ErrSessionNotFound, sessionName)
	}

	if err := os.RemoveAll(sessionPath); err != nil {
		return fmt.Errorf("delete session folder=%s: %w", sessionPath, err)
	}
	return nil
}

// Prune removes sessions older than the specified duration.
// Returns the number of sessions removed.
func (s *Store) Prune(olderThan time.Duration) (int, error) {
	cutoff := time.Now().UTC().Add(-olderThan)
	var removed int

	sessionNames, err := s.ListSessionNames()
	if err != nil {
		return 0, err
	}
	for _, sessionName := range sessionNames {
		sessionTime := parseFilenameTimestamp(sessionName)
		if !sessionTime.IsZero() && sessionTime.Before(cutoff) {
			if err := s.DeleteSession(sessionName); err == nil {
				removed++
			}
		}
	}

	return removed, nil
}

// GetCacheDir returns the SageOx cache directory.
//
// Path Resolution (via internal/paths package):
//
//	Default:           ~/.sageox/cache/
//	With OX_XDG_ENABLE: $XDG_CACHE_HOME/sageox/
//
// See internal/paths/doc.go for architecture rationale.
func GetCacheDir() string {
	return paths.CacheDir()
}

// GetContextPath returns the full path to a repo's session context directory.
//
// Path Resolution (via internal/paths package):
//
//	Default:           ~/.sageox/cache/sessions/<repo-id>/
//	With OX_XDG_ENABLE: $XDG_CACHE_HOME/sageox/sessions/<repo-id>/
//
// See internal/paths/doc.go for architecture rationale.
func GetContextPath(repoID string) string {
	return paths.SessionCacheDir(repoID)
}

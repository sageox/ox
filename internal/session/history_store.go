package session

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/paths"
)

// History storage errors.
var (
	// ErrHistoryNilHistory is returned when a nil history is passed to store
	ErrHistoryNilHistory = errors.New("captured history cannot be nil")

	// ErrHistoryEmptyEntries is returned when history has no entries to store
	ErrHistoryEmptyEntries = errors.New("captured history has no entries")

	// ErrHistoryStorageFailed is returned when storage operation fails
	ErrHistoryStorageFailed = errors.New("failed to store captured history")
)

const (
	// historyFilename is the default filename for captured history within a session folder
	historyFilename = "prior-history.jsonl"
)

// StoreCapturedHistory stores validated history to the appropriate location.
// If activeRecording is true, merges history into the active session's raw.jsonl.
// Otherwise creates a new session folder with the history as prior-history.jsonl.
//
// Returns the path where history was stored.
func StoreCapturedHistory(history *CapturedHistory, agentID string, activeRecording bool) (storagePath string, err error) {
	if history == nil {
		return "", ErrHistoryNilHistory
	}
	if len(history.Entries) == 0 {
		return "", ErrHistoryEmptyEntries
	}

	// validate history before storing
	result := ValidateHistory(history)
	if !result.Valid {
		return "", fmt.Errorf("%w: %v", ErrHistoryStorageFailed, result.Errors)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("%w: workspace unavailable", ErrHistoryStorageFailed)
	}
	// capture-prior may run from a nested source directory; custom rules belong
	// to the workspace root, not whichever directory the caller happens to use.
	projectRoot := config.FindProjectRoot()
	if projectRoot == "" {
		projectRoot = cwd
	}
	if activeRecording {
		state, err := LoadRecordingStateForAgent(projectRoot, agentID)
		if err != nil || state == nil {
			return "", fmt.Errorf("%w: recording state unavailable", ErrHistoryStorageFailed)
		}
		if state.AdapterName == "cursor" {
			return "", fmt.Errorf("%w: unsupported-scope: capture-prior cannot merge into a native Cursor recording", ErrHistoryStorageFailed)
		}
		if err := mergeRecordingHistory(state.SessionPath, history, projectRoot, state); err != nil {
			return "", fmt.Errorf("%w: merge failed: %w", ErrHistoryStorageFailed, err)
		}
		return filepath.Join(state.SessionPath, rawFilename), nil
	}

	storagePath = GetHistoryStoragePath(agentID, false)
	if storagePath == "" {
		return "", fmt.Errorf("%w: unable to determine storage path", ErrHistoryStorageFailed)
	}

	// create new session folder and write history
	if err := os.MkdirAll(filepath.Dir(storagePath), 0755); err != nil {
		return "", fmt.Errorf("%w: create directory: %w", ErrHistoryStorageFailed, err)
	}

	if err := WriteHistoryJSONLForProject(storagePath, history, projectRoot); err != nil {
		return "", fmt.Errorf("%w: write history: %w", ErrHistoryStorageFailed, err)
	}

	return storagePath, nil
}

// GetHistoryStoragePath determines where to store captured history.
// If activeRecording is true, returns path to active session's raw.jsonl.
// Otherwise returns path for a new prior-history.jsonl in a new session folder.
//
// Path resolution:
//   - Active recording: <session_path>/raw.jsonl
//   - New session: <sessions_base>/<new_session_name>/prior-history.jsonl
func GetHistoryStoragePath(agentID string, activeRecording bool) string {
	// try to find active recording state
	cwd, err := os.Getwd()
	if err != nil {
		slog.Warn("GetHistoryStoragePath: os.Getwd failed, using '.'", "error", err)
		cwd = "."
	}
	if projectRoot := config.FindProjectRoot(); projectRoot != "" {
		cwd = projectRoot
	}

	if activeRecording {
		state, err := LoadRecordingStateForAgent(cwd, agentID)
		if err == nil && state != nil && state.SessionPath != "" {
			return filepath.Join(state.SessionPath, rawFilename)
		}
		// no active recording found, fall back to new session
	}

	// determine sessions base path
	sessionsBase := getSessionsBasePath(cwd)
	if sessionsBase == "" {
		// fallback to cache location
		sessionsBase = paths.SessionCacheDir("")
	}

	// generate new session name
	sessionID := agentID
	if sessionID == "" {
		sessionID = fmt.Sprintf("history-%d", time.Now().Unix())
	}
	sessionName := GenerateSessionName(sessionID, "history")

	return filepath.Join(sessionsBase, sessionName, historyFilename)
}

// getSessionsBasePath finds the sessions directory for the current project.
func getSessionsBasePath(projectRoot string) string {
	// try to get repo ID from project
	repoID := getRepoIDFromProject(projectRoot)
	if repoID != "" {
		contextPath := GetContextPath(repoID)
		if contextPath != "" {
			return filepath.Join(contextPath, "sessions")
		}
	}

	// no session path found — caller must handle empty return
	return ""
}

// MergeHistoryWithRecording merges captured history into an active recording's raw.jsonl.
// History entries are prepended before existing recorded entries, with seq numbers adjusted.
//
// The merge process:
//  1. Read existing raw.jsonl entries
//  2. Assign seq numbers to history entries (starting from 1)
//  3. Adjust existing entry seq numbers to continue after history
//  4. Write merged entries back to raw.jsonl
func MergeHistoryWithRecording(sessionPath string, history *CapturedHistory) error {
	return MergeHistoryWithRecordingForProject(sessionPath, history, "")
}

// MergeHistoryWithRecordingForProject applies the workspace policy to both imported
// history and existing records before atomically replacing the recording.
func MergeHistoryWithRecordingForProject(sessionPath string, history *CapturedHistory, projectRoot string) error {
	return mergeRecordingHistory(sessionPath, history, projectRoot, nil)
}

func mergeRecordingHistory(sessionPath string, history *CapturedHistory, projectRoot string, expected *RecordingState) error {
	if history == nil {
		return ErrHistoryNilHistory
	}
	if len(history.Entries) == 0 {
		return ErrHistoryEmptyEntries
	}

	// The watcher keeps an open descriptor for the lifetime of this lock.
	// Never replace that file while it can still advance the recording cursor.
	rawPath := filepath.Join(sessionPath, rawFilename)
	return fileutil.WithFileLockTimeout(context.Background(), rawPath, time.Second, func() error {
		if expected == nil {
			return mergeHistoryLocked(rawPath, rawPath, history, projectRoot, nil)
		}
		// Match AppendRecordingBatch's lock order. A pause must see either
		// the old positions or the entire new prefix.
		return withRawAppendLock(rawPath, func() error {
			return WithRecordingStateLock(context.Background(), sessionPath, func() error {
				return mergeActiveHistory(rawPath, history, projectRoot, expected)
			})
		})
	})
}

const historyStagePrefix = ".history-import-"

func historyStagePath(dir string, id int64) string {
	return filepath.Join(dir, historyStagePrefix+strconv.FormatInt(id, 10))
}

func (state *RecordingState) shiftHistoryPositions(delta int) {
	state.EntryCount += delta
	for i, event := range state.Lifecycle {
		if event.Action != LifecycleActionStart {
			state.Lifecycle[i].Seq += delta
		}
	}
}

// The marker names a unique stage so a retry cannot make a previous
// import look committed or roll back its positions.
func mergeActiveHistory(rawPath string, history *CapturedHistory, projectRoot string, expected *RecordingState) error {
	marker := recordingStatePath(expected.SessionPath)
	before, err := os.ReadFile(marker)
	if err != nil {
		return err
	}
	state, _, err := decodeRecordingState(before)
	if err != nil {
		return err
	}
	if state.SessionID != expected.SessionID || state.StoppedAt != nil {
		return ErrRecordingChanged
	}
	if err := recoverRawAppend(rawPath, state.SourceOffset, state.TranscriptEpoch); err != nil {
		return err
	}
	// A stage's existence can still signal an uncommitted prefix. Save the
	// recovered positions before deleting it, including for rollback below.
	abandoned, err := fs.Glob(os.DirFS(expected.SessionPath), historyStagePrefix+"*")
	if err != nil {
		return err
	}
	if len(abandoned) > 0 {
		if err := writeRecordingStateAtomically(marker, state, 0o600); err != nil {
			return err
		}
		if before, err = os.ReadFile(marker); err != nil {
			return err
		}
		for _, name := range abandoned {
			if _, err := strconv.ParseInt(strings.TrimPrefix(name, historyStagePrefix), 10, 64); err != nil {
				continue
			}
			if err := os.Remove(filepath.Join(expected.SessionPath, name)); err != nil {
				return fmt.Errorf("remove interrupted history import: %w", err)
			}
		}
	}
	state.HistoryStage = time.Now().UnixNano()
	staged := historyStagePath(expected.SessionPath, state.HistoryStage)
	if err := mergeHistoryLocked(rawPath, staged, history, projectRoot, state); err != nil {
		return err
	}
	state.HistoryEntries = len(history.Entries)
	if err := writeRecordingStateAtomically(marker, state, 0o600); err != nil {
		_ = os.Remove(staged)
		return err
	}
	if err := os.Rename(staged, rawPath); err != nil {
		if restoreErr := fileutil.AtomicWriteBytes(marker, before, 0o600); restoreErr != nil {
			return errors.Join(err, restoreErr)
		}
		_ = os.Remove(staged)
		return err
	}
	return nil
}

func mergeHistoryLocked(rawPath, destination string, history *CapturedHistory, projectRoot string, state *RecordingState) error {
	// An adapter can return the whole conversation, including paused
	// turns. Only verifiable prior history belongs before the pause mask.
	if state != nil && len(BuildSegmentRanges(state.Lifecycle)) > 0 {
		for i, entry := range history.Entries {
			if !entry.Timestamp.IsZero() && entry.Timestamp.Before(state.StartedAt) {
				continue
			}
			if i == 0 || history.Meta.Source != HistorySourceAdapterImport {
				return fmt.Errorf("after a pause, imported history must be dated before recording started")
			}
			// Keep the verified prefix and report only what we import.
			history.Entries = history.Entries[:i]
			history.Meta.MessageCount = i
			history.Meta.TimeRange = history.ComputeTimeRange()
			break
		}
	}
	// read existing entries from raw.jsonl
	existingEntries, existingMeta, err := readRawJSONLEntries(rawPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read existing raw.jsonl: %w", err)
	}

	// prepare merged entries
	mergedEntries := make([]map[string]any, 0, len(history.Entries)+len(existingEntries))

	// convert history entries to raw format with seq numbers
	historyOffset := 1
	for i, he := range history.Entries {
		entry := map[string]any{
			"ts":      he.Timestamp.Format(time.RFC3339Nano),
			"type":    he.Type,
			"content": he.Content,
			"seq":     historyOffset + i,
			"source":  HistorySourcePlanningHistory,
		}
		if he.ToolName != "" {
			entry["tool_name"] = he.ToolName
		}
		if he.ToolInput != "" {
			entry["tool_input"] = he.ToolInput
		}
		if he.ToolOutput != "" {
			entry["tool_output"] = he.ToolOutput
		}
		if he.CallID != "" {
			// Keep the command/result join key so canonical redaction can suppress
			// an opaque credential result emitted separately from its command.
			entry["call_id"] = he.CallID
		}
		if he.IsError {
			entry["is_error"] = true
		}
		mergedEntries = append(mergedEntries, entry)
	}

	// adjust seq numbers for existing entries and append
	seqOffset := len(history.Entries)
	if state != nil {
		state.shiftHistoryPositions(seqOffset)
	}
	for _, entry := range existingEntries {
		// adjust seq number if present
		if seq, ok := entry["seq"].(float64); ok {
			entry["seq"] = int(seq) + seqOffset
		}
		mergedEntries = append(mergedEntries, entry)
	}

	// write merged file
	return writeMergedRawJSONLForProject(destination, existingMeta, mergedEntries, projectRoot)
}

// readRawJSONLEntries reads entries from a raw.jsonl file.
// Returns entries (excluding header/footer) and the header metadata if present.
func readRawJSONLEntries(path string) ([]map[string]any, map[string]any, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 10*1024*1024)

	var entries []map[string]any
	var meta map[string]any

	for scanner.Scan() {
		var entry map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue // skip invalid lines
		}

		entryType, _ := entry["type"].(string)
		switch entryType {
		case "header":
			meta = entry
		case "footer":
			// skip footer, will regenerate
		default:
			entries = append(entries, entry)
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, nil, fmt.Errorf("scan file: %w", err)
	}

	return entries, meta, nil
}

// writeMergedRawJSONL writes a merged raw.jsonl file with header, entries, and footer.
func writeMergedRawJSONL(path string, meta map[string]any, entries []map[string]any) error {
	return writeMergedRawJSONLForProject(path, meta, entries, "")
}

func writeMergedRawJSONLForProject(path string, meta map[string]any, entries []map[string]any, projectRoot string) error {
	return writeSessionSnapshot(path, projectRoot, func(writer *RawWriter) error {
		if meta != nil {
			if err := writer.WriteRaw(meta); err != nil {
				return fmt.Errorf("write header: %w", err)
			}
		}
		for _, entry := range entries {
			if err := writer.WriteRaw(entry); err != nil {
				return fmt.Errorf("write entry: %w", err)
			}
		}
		return writer.WriteRaw(map[string]any{
			"type":        "footer",
			"closed_at":   time.Now().Format(time.RFC3339Nano),
			"entry_count": len(entries),
		})
	})
}

// writeSessionSnapshot keeps policy or encoding failures from replacing the prior
// artifact. Even its private temporary file receives only RawWriter output.
func writeSessionSnapshot(path, projectRoot string, write func(*RawWriter) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create directory: %w", err)
	}
	tmpFile, err := os.CreateTemp(dir, ".raw-*.jsonl.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()
	writer, err := NewRawStreamWriter(tmpFile, projectRoot)
	if err != nil {
		return fmt.Errorf("session redaction policy: %w", err)
	}
	if err := write(writer); err != nil {
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename to final path: %w", err)
	}
	return nil
}

// WriteHistoryJSONL writes captured history through the canonical redaction stack.
// Writes the _meta line first, then each entry on its own line.
func WriteHistoryJSONL(path string, history *CapturedHistory) error {
	return WriteHistoryJSONLForProject(path, history, "")
}

// WriteHistoryJSONLForProject enforces custom rules for imported history. The
// original destination survives invalid policy and failed serialization.
func WriteHistoryJSONLForProject(path string, history *CapturedHistory, projectRoot string) error {
	if history == nil {
		return ErrHistoryNilHistory
	}
	return writeSessionSnapshot(path, projectRoot, func(writer *RawWriter) error {
		if err := writer.WriteRaw(map[string]any{"_meta": history.Meta}); err != nil {
			return fmt.Errorf("write meta: %w", err)
		}
		for _, entry := range history.Entries {
			if err := writer.WriteValue(entry); err != nil {
				return fmt.Errorf("write entry seq=%d: %w", entry.Seq, err)
			}
		}
		return nil
	})
}

// LoadHistoryFromSession loads captured history from a session folder.
// Looks for prior-history.jsonl in the session directory.
func LoadHistoryFromSession(sessionPath string) (*CapturedHistory, error) {
	historyPath := filepath.Join(sessionPath, historyFilename)
	return ParseHistoryFile(historyPath)
}

// SessionHasHistory checks if a session folder contains prior-history.jsonl.
func SessionHasHistory(sessionPath string) bool {
	historyPath := filepath.Join(sessionPath, historyFilename)
	_, err := os.Stat(historyPath)
	return err == nil
}

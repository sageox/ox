package session

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/sageox/ox/internal/session/adapters"
)

// CursorMark pins a capture cursor (RecordingState.SourceOffset) to the bytes
// it ends: the transcript's fingerprint just before Offset, taken in the same
// commit that moved the cursor. Whoever reads from the cursor later checks it
// first (CheckCursor): a replacement that moved the bytes before the cursor,
// keeping the file the same length or longer, leaves a cursor that lands
// mid-record or in other content, and a reader takes that as a stale cursor
// and starts over, appending turns already captured.
//
// Offset and Epoch say which cursor the fingerprint belongs to. Written by a
// commit, it is trusted only while both still match the recording
// (RecordingState.SourceOffset, TranscriptEpoch): a path that moved the cursor
// without re-pinning it leaves a mark that checks nothing rather than a wrong
// one, and a recording without any (older ones) is read as it always was.
type CursorMark struct {
	Offset      int64                 `json:"offset"`
	Epoch       int                   `json:"epoch,omitempty"`
	Fingerprint TranscriptFingerprint `json:"fingerprint"`
}

// CursorCheck is what a recording's cursor was found to name in its transcript.
type CursorCheck uint8

const (
	CursorUnpinned   CursorCheck = iota // no mark applies: read as before fingerprints existed
	CursorHeld                          // the transcript still holds the bytes the cursor ends
	CursorMoved                         // it holds other bytes there, or is now shorter
	CursorUnreadable                    // the transcript could not be read to tell
)

// byteCursorAdapters are the adapters whose capture cursor is a byte offset
// into an append-only transcript, the only ones a fingerprint of the bytes
// before it means anything for. Another adapter's cursor counts rows or
// messages (opencode, goose, gemini, which also rewrites its file each turn),
// and Cursor pins its own prefix (RecordingState.SourcePrefixSHA256). A cursor
// that is not pinned here is read exactly as before.
var byteCursorAdapters = map[string]bool{
	"claude-code": true, "codex": true, "pi": true, "omp": true,
	"amp": true, "droid": true, "aider": true,
}

func cursorMarkable(adapterName string) bool {
	return byteCursorAdapters[adapters.CanonicalAdapterName(adapterName)]
}

// NewCursorMark fingerprints the bytes of state's transcript that end at
// offset, or returns nil when there is nothing to pin: no transcript bound, an
// adapter whose cursor is not a byte offset, a cursor at the start, or a
// transcript now shorter than the cursor (no bytes end there, and the size
// rule already reads such a cursor as stale). A transcript that cannot be
// read to pin is an error wrapping ErrCaptureDeferred: a cursor committed
// unpinned would be read from blind later, so the capture is retried instead.
func NewCursorMark(state *RecordingState, offset int64) (*CursorMark, error) {
	if state.SessionFile == "" || offset <= 0 || !cursorMarkable(state.AdapterName) {
		return nil, nil
	}
	fingerprint, err := fingerprintTranscript(state.SessionFile, offset, max(offset-transcriptMarkWindow, 0))
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pin the capture cursor: %w: %w", ErrCaptureDeferred, err)
	}
	return &CursorMark{Offset: offset, Epoch: state.TranscriptEpoch, Fingerprint: *fingerprint}, nil
}

// applicableCursorMark is the mark, when it describes the cursor as it now is.
func (s *RecordingState) applicableCursorMark() *CursorMark {
	m := s.CursorMark
	if m == nil || m.Offset != s.SourceOffset || m.Epoch != s.TranscriptEpoch || s.SourceOffset <= 0 || s.SessionFile == "" {
		return nil
	}
	return m
}

// CheckCursor checks the persisted cursor against the transcript as it is now.
// It reads the transcript and nothing else.
func (s *RecordingState) CheckCursor() (CursorCheck, error) {
	m := s.applicableCursorMark()
	if m == nil {
		return CursorUnpinned, nil
	}
	now, err := fingerprintTranscript(s.SessionFile, m.Offset, m.Fingerprint.From)
	switch {
	case err == nil && *now == m.Fingerprint:
		return CursorHeld, nil
	case err == nil, errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return CursorMoved, nil
	default:
		return CursorUnreadable, fmt.Errorf("check the capture cursor: %w: %w", ErrCaptureDeferred, err)
	}
}

// PersistedCursorPin is the pin the persisted mark makes of the cursor, for a
// stop that rechecks it before each attempt (CursorPin.Held). It pins nothing
// when no mark applies.
func (s *RecordingState) PersistedCursorPin() CursorPin {
	m := s.applicableCursorMark()
	if m == nil {
		return CursorPin{transcriptPin{path: s.SessionFile}}
	}
	fingerprint := m.Fingerprint
	return CursorPin{transcriptPin{path: s.SessionFile, size: m.Offset, fingerprint: &fingerprint}}
}

// CursorBeyondSource reports a cursor that names no place in a transcript
// that is regular and shorter than it: the one stale cursor recognizable
// without a mark (a recording older than marks, or one whose adapter has none).
func (s *RecordingState) CursorBeyondSource(offset int64) bool {
	info, err := os.Stat(s.SessionFile)
	return err == nil && info.Mode().IsRegular() && info.Size() < offset
}

// StaleCursorReason is why a reader must not read from the cursor, given what
// CheckCursor found, and the reason it logs: the transcript no longer holds
// what the mark pinned (CursorMoved), or, with no mark to say, is shorter than
// the cursor. Either way the whole transcript is read and reconciled against
// the capture, never read from the cursor. "" when the cursor may be read.
func (s *RecordingState) StaleCursorReason(check CursorCheck, offset int64) string {
	switch {
	case check == CursorMoved:
		slog.Warn("session_cursor_mark_moved", "session_id", s.SessionID, "agent_id", s.AgentID, "cursor", offset)
		return ReasonCursorMoved
	case check == CursorUnpinned && s.CursorBeyondSource(offset):
		return ReasonCursorBeyondSource
	}
	return ""
}

// Why a reader was kept from the persisted cursor (final_drain_reconciled).
const (
	ReasonCursorMoved        = "cursor_moved"
	ReasonCursorBeyondSource = "cursor_beyond_source"
)

// ReconcileCutoff is the time a transcript read whole is reconciled after
// (RawWriter.ReconcileCompactedTail): the newest captured turn's own time, and
// never earlier than the recording's own start. A recording that captured
// nothing (a header-only raw.jsonl) would otherwise take everything the
// transcript held before it began.
func ReconcileCutoff(state *RecordingState, rawPath string) (time.Time, error) {
	newest, err := NewestCapturedTime(rawPath)
	if err != nil {
		return time.Time{}, fmt.Errorf("reconcile a replaced transcript: %w", err)
	}
	if state.StartedAt.After(newest) {
		newest = state.StartedAt
	}
	return newest, nil
}

// ReconcileMovedCursor tells a reader about to read from state's persisted
// cursor whether it may: nil when the cursor still names what it pinned (or
// nothing pinned it), and otherwise the time the transcript is to be read
// whole against (ReconcileCutoff, RawWriter.ReconcileCompactedTail). A cursor
// that cannot be checked is an error wrapping ErrCaptureDeferred, and so is a
// moved one while the recording is paused: the reconciled turns would land
// inside the pause's line range, which publication masks by position, so
// nothing is read or moved until the resume closes it. The reader reads from
// 0, rebased, and commits through the writer that reconciles: nothing written
// before it re-pins the cursor.
func ReconcileMovedCursor(state *RecordingState, rawPath string) (*time.Time, error) {
	check, err := state.CheckCursor()
	if err != nil {
		return nil, err
	}
	if state.StaleCursorReason(check, state.SourceOffset) != ReasonCursorMoved {
		return nil, nil
	}
	if state.IsSuspended() {
		return nil, errReconcilePaused
	}
	cutoff, err := ReconcileCutoff(state, rawPath)
	if err != nil {
		return nil, err
	}
	return &cutoff, nil
}

var errReconcilePaused = fmt.Errorf("the transcript was replaced while the recording is paused; reconciled after the resume: %w", ErrCaptureDeferred)

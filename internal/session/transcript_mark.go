package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"slices"
)

// transcriptMarkWindow is how many bytes just before a recorded position
// identify the transcript there. Positions go wrong only when bytes move: any
// insertion or removal before the position shifts what lies in the window, so
// a rewrite that moved content is seen however far back it starts, while an
// edit that keeps lengths moves no position. 64 KiB is one read, and makes a
// shift that leaves the window unchanged a coincidence of repeated content
// across a whole window, not of one record.
const transcriptMarkWindow = 64 << 10

// TranscriptFingerprint identifies the bytes of the agent's transcript just
// before a recorded position: SHA256 is the hex sha256 of the bytes from From
// to that position. A file identity (inode and device) is not used: an
// in-place rewrite keeps both, and neither is portable.
type TranscriptFingerprint struct {
	From   int64  `json:"from"`
	SHA256 string `json:"sha256"`
}

// MeasureTranscript is where state's transcript ends now and a fingerprint of
// the bytes before that: what a pause or resume records
// (LifecycleEvent.Offset, Fingerprint). It is 0 with no error when no
// transcript is bound yet or it does not exist yet (nothing written so far),
// and for Cursor, which drains its own source around its controls. A
// transcript whose size or bytes cannot be read is an error, never a position
// without its fingerprint: a pause proceeds unmeasured, and a resume fails and
// stays paused.
func MeasureTranscript(state *RecordingState) (int64, *TranscriptFingerprint, error) {
	if state.AdapterName == "cursor" || state.SessionFile == "" {
		return 0, nil, nil
	}
	info, err := os.Stat(state.SessionFile)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, fmt.Errorf("measure transcript: %w", err)
	}
	if info.Size() == 0 {
		return 0, nil, nil
	}
	fingerprint, err := fingerprintTranscript(state.SessionFile, info.Size(), max(info.Size()-transcriptMarkWindow, 0))
	if err != nil {
		return 0, nil, fmt.Errorf("measure transcript: %w", err)
	}
	return info.Size(), fingerprint, nil
}

// fingerprintTranscript fingerprints the bytes of path from from to at. A file
// now shorter than at cannot hold them, and is an error.
func fingerprintTranscript(path string, at, from int64) (*TranscriptFingerprint, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open transcript: %w", err)
	}
	defer f.Close()
	sum := sha256.New()
	// CopyN fails on a short read, where a plain Copy of the section would not
	if _, err := io.CopyN(sum, io.NewSectionReader(f, from, at-from), at-from); err != nil {
		return nil, fmt.Errorf("read transcript: %w", err)
	}
	return &TranscriptFingerprint{From: from, SHA256: hex.EncodeToString(sum.Sum(nil))}, nil
}

// ErrCaptureDeferred is a capture that placed nothing because the transcript
// could not be trusted as read: it changed during the read, or could not be
// read to check. Nothing was written and the cursor did not move, so it is
// retried, never counted as a write failure.
var ErrCaptureDeferred = errors.New("capture deferred until the transcript reads settled")

// markVerdict is what checking one recorded position against the transcript
// found.
type markVerdict uint8

const (
	markUnchecked  markVerdict = iota // no fingerprint, or another transcript's: nothing to check
	markIntact                        // it still names the bytes it was taken on
	markRewritten                     // they moved, or the transcript is now shorter
	markUnreadable                    // the transcript could not be read to tell
)

// TranscriptCheck is what a capture found just before it read the transcript
// (CheckTranscript), checked again when what was read is placed:
//
//   - each recorded position's verdict. One that changed in between means the
//     positions now describe another version than the one read.
//   - the transcript itself: its size, and a fingerprint of the bytes just
//     before that size (transcriptMarkWindow). A transcript rewritten again
//     during the read keeps a rewritten position rewritten, but not these
//     bytes; a read that pages through it could mix offsets from two
//     versions, and a title's neighbors (BoundTitleTimes) or a turn's
//     position would then place it against the wrong one. Growth past the
//     size is an append and changes nothing read before it.
//
// Either change means the transcript changed around the read, so nothing is
// placed until a capture reads it settled. The zero value was never taken: any
// position found untrusted when placing counts as changed. Out of scope: a
// rewrite restored byte-identical between the two checks (ABA), and an edit
// that keeps lengths and falls before the pinned window, neither of which
// moves a position the read relied on.
type TranscriptCheck struct {
	verdicts []markVerdict
	stop     markVerdict // the stop's position (RecordingState.StopMark)
	pin      transcriptPin
	taken    bool
}

// transcriptPin is the transcript as it was just before a read.
type transcriptPin struct {
	path        string
	size        int64                  // 0: none yet, or empty, so anything now is an append
	fingerprint *TranscriptFingerprint // of the window before size; nil when size is 0
	err         error                  // the transcript could not be read to pin
}

// pinTranscript pins the transcript at path as it is now: every byte from
// readStart (the cursor a read continues from) to its end, and at least the
// transcriptMarkWindow before the end. A rewrite in place can grow the file
// and still change bytes the read consumed well before the end window; only
// growth past the pinned size is an append. The cost is one more read of the
// bytes the read itself consumes, twice (here, and again at commit), accepted
// so a batch never commits entries read from bytes that are no longer there.
func pinTranscript(path string, readStart int64) transcriptPin {
	pin := transcriptPin{path: path}
	if path == "" {
		return pin
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return pin
	}
	if err != nil {
		pin.err = fmt.Errorf("pin transcript: %w", err)
		return pin
	}
	if info.Size() == 0 {
		return pin
	}
	pin.size = info.Size()
	from := max(min(readStart, pin.size-transcriptMarkWindow), 0)
	pin.fingerprint, pin.err = fingerprintTranscript(path, pin.size, from)
	return pin
}

// CursorPin is the captured prefix a capture cursor ends: the transcript's
// bytes just before it (PinCursor).
type CursorPin struct{ pin transcriptPin }

// PinCursor pins the bytes of path that end at offset. A same-path
// replacement can keep its session and its owner and still shift every record
// in it: a read from the old cursor then starts inside a record, which a
// reader takes as a stale cursor and answers from the start, replaying turns
// already captured. No transcript yet, or a cursor at 0, pins nothing.
func PinCursor(path string, offset int64) CursorPin {
	pin := transcriptPin{path: path}
	if path == "" || offset <= 0 {
		return CursorPin{pin}
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return CursorPin{pin}
	}
	pin.size = offset
	pin.fingerprint, pin.err = fingerprintTranscript(path, offset, max(offset-transcriptMarkWindow, 0))
	return CursorPin{pin}
}

// Held reports whether the transcript still holds the pinned prefix up to the
// cursor. The error is a transcript that cannot be read to tell.
func (c CursorPin) Held() (bool, error) { return c.pin.held() }

// held reports whether the transcript still holds the bytes it was pinned on:
// grown since is an append; shorter, or other bytes, is a change. The error is
// a transcript that cannot be read to tell.
func (p transcriptPin) held() (bool, error) {
	if p.err != nil {
		return false, p.err
	}
	if p.fingerprint == nil {
		return true, nil
	}
	now, err := fingerprintTranscript(p.path, p.size, p.fingerprint.From)
	switch {
	case err == nil:
		return *now == *p.fingerprint, nil
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return false, nil
	default:
		return false, err
	}
}

// CheckTranscript takes a TranscriptCheck of state's recorded positions
// against its transcript as it is now, to be taken before reading the
// transcript for a capture or replay. It reads the transcript and nothing
// else; state is left as it was.
func CheckTranscript(state *RecordingState) TranscriptCheck {
	check := TranscriptCheck{taken: true}
	if state == nil {
		return check
	}
	check.verdicts = make([]markVerdict, len(state.Lifecycle))
	for i, ev := range state.Lifecycle {
		check.verdicts[i], _ = checkMark(state, ev)
	}
	if state.StopMark != nil {
		check.stop, _ = checkMark(state, *state.StopMark)
	}
	// a read continues from the capture cursor, or the start boundary before
	// anything was captured (the same max every reader takes)
	check.pin = pinTranscript(state.SessionFile, max(state.SourceOffset, state.StartOffset))
	return check
}

// Unchanged reports whether state's transcript still reads as it did when c
// was taken: ErrCaptureDeferred when it changed (or cannot be read to tell),
// as a commit of what was read would. A read that ends in nothing to commit
// checks it here. state is left as it was.
func (c TranscriptCheck) Unchanged(state *RecordingState) error {
	scope := markableCopy(state)
	return checkTranscriptMarks(&scope, c)
}

// markableCopy is a copy of state whose recorded positions
// checkTranscriptMarks can mark without marking the caller's.
func markableCopy(state *RecordingState) RecordingState {
	scope := *state
	scope.Lifecycle = slices.Clone(state.Lifecycle)
	if state.StopMark != nil {
		stop := *state.StopMark
		scope.StopMark = &stop
	}
	return scope
}

// at is the verdict taken for the lifecycle event at i; an event added since
// had nothing to check.
func (c TranscriptCheck) at(i int) markVerdict {
	if i < len(c.verdicts) {
		return c.verdicts[i]
	}
	return markUnchecked
}

// checkMark checks one recorded position of state against its transcript as
// it is now, and the error that left it unreadable.
func checkMark(state *RecordingState, ev LifecycleEvent) (markVerdict, error) {
	if ev.Fingerprint == nil || ev.Epoch != state.TranscriptEpoch {
		return markUnchecked, nil
	}
	now, err := fingerprintTranscript(state.SessionFile, ev.Offset, ev.Fingerprint.From)
	switch {
	case err == nil && *now == *ev.Fingerprint:
		return markIntact, nil
	case err == nil, errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return markRewritten, nil
	default:
		return markUnreadable, err
	}
}

// checkTranscriptMarks finds which fingerprinted positions in state's
// lifecycle still name the same bytes of its transcript as it is now: only
// those are trusted to place entries (LifecycleEvent.intact). A transcript
// rewritten in place under the same path, past the position, keeps its size
// checks happy but not its fingerprint, and its pause falls back to time; so
// does one now shorter than the position, which must never stall capture.
// Every capture pass runs it once before placing anything (Place); a position
// recorded before fingerprints existed is trusted as before.
//
// Placing what a read returned is only sound against the transcript the read
// saw, so each verdict must match the one taken before the read (before). A
// transcript that changed around the read, or that cannot be read, says
// nothing about the bytes the entries came from, and placing them by time
// could publish what their position kept out: that is an error, and the pass
// places nothing until a later one reads it settled. Stuck beats leaked.
func checkTranscriptMarks(state *RecordingState, before TranscriptCheck) error {
	var deferred error
	// check marks one recorded position, against the verdict found for it
	// before the read
	check := func(ev *LifecycleEvent, atRead markVerdict) {
		verdict, err := checkMark(state, *ev)
		ev.intact = verdict == markIntact
		changed := atRead != verdict
		if !before.taken {
			changed = verdict == markRewritten
		}
		reason := ""
		switch {
		case changed:
			reason, err = "changed_during_read", fmt.Errorf("the transcript changed while it was read")
		case verdict == markUnreadable:
			reason = "unreadable"
		case verdict == markRewritten:
			slog.Warn("session_transcript_mark_untrusted", "session_id", state.SessionID, "agent_id", state.AgentID, "action", string(ev.Action), "reason", "rewritten", "fallback", "time")
		}
		if reason == "" {
			return
		}
		slog.Warn("session_transcript_mark_untrusted", "session_id", state.SessionID, "agent_id", state.AgentID, "action", string(ev.Action), "reason", reason, "fallback", "deferred")
		if deferred == nil {
			deferred = fmt.Errorf("check the transcript at a %s: %w: %w", ev.Action, ErrCaptureDeferred, err)
		}
	}
	for i := range state.Lifecycle {
		check(&state.Lifecycle[i], before.at(i))
	}
	if state.StopMark != nil {
		check(state.StopMark, before.stop)
	}
	if deferred != nil || !before.taken {
		return deferred
	}
	return before.stillRead(state)
}

// pastPin reports a read that ended beyond the end the transcript was pinned
// to: its bytes past that end were never verified.
func (c TranscriptCheck) pastPin(readEnd int64) bool {
	return c.taken && c.pin.err == nil && readEnd > c.pin.size
}

// stillRead is the check that the transcript itself still reads as it did
// before the read (its pinned bytes), apart from the recorded positions.
func (c TranscriptCheck) stillRead(state *RecordingState) error {
	if !c.taken {
		return nil
	}
	held, err := c.pin.held()
	reason := "changed_during_read"
	switch {
	case err != nil:
		reason = "unreadable"
	case !held:
		err = fmt.Errorf("the transcript changed while it was read")
	default:
		return nil
	}
	slog.Warn("session_transcript_mark_untrusted", "session_id", state.SessionID, "agent_id", state.AgentID, "action", "read", "reason", reason, "fallback", "deferred")
	return fmt.Errorf("check the transcript read: %w: %w", ErrCaptureDeferred, err)
}

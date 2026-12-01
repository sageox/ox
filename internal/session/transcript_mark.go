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

// checkTranscriptMarks finds which fingerprinted positions in state's
// lifecycle still name the same bytes of its transcript as it is now: only
// those are trusted to place entries (LifecycleEvent.intact). A transcript
// rewritten in place under the same path, past the position, keeps its size
// checks happy but not its fingerprint, and its pause falls back to time; so
// does one now shorter than the position, which must never stall capture.
// Every capture pass runs it once before placing anything (Place); a position
// recorded before fingerprints existed is trusted as before.
//
// A transcript that cannot be read says nothing about whether it moved, and
// placing by time could publish what its position kept out: that is an
// error, and the pass places nothing until a later one can read it. Stuck
// beats leaked.
func checkTranscriptMarks(state *RecordingState) error {
	var unreadable error
	for i := range state.Lifecycle {
		ev := &state.Lifecycle[i]
		ev.intact = false
		if ev.Fingerprint == nil || ev.Epoch != state.TranscriptEpoch {
			continue
		}
		now, err := fingerprintTranscript(state.SessionFile, ev.Offset, ev.Fingerprint.From)
		switch {
		case err == nil && *now == *ev.Fingerprint:
			ev.intact = true
		case err == nil, errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			slog.Warn("session_transcript_mark_untrusted", "session_id", state.SessionID, "agent_id", state.AgentID, "action", string(ev.Action), "reason", "rewritten", "fallback", "time")
		default:
			slog.Warn("session_transcript_mark_untrusted", "session_id", state.SessionID, "agent_id", state.AgentID, "action", string(ev.Action), "reason", "unreadable", "fallback", "deferred")
			if unreadable == nil {
				unreadable = fmt.Errorf("check the transcript at a %s: %w", ev.Action, err)
			}
		}
	}
	return unreadable
}

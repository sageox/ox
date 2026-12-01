package session

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// Placement is where an entry read from the agent's transcript falls against
// its recording (Place).
type Placement int

const (
	// Recorded: inside what the recording captures.
	Recorded Placement = iota
	// OffTheRecord: written before the recording began, or while it was
	// paused. Not captured.
	OffTheRecord
	// Unplaceable: a pause may have covered it, and it has neither a time nor
	// a position to tell. Not captured (it may be private), and its loss is
	// declared with a gap line, never silent (ADR-024).
	Unplaceable
)

// Place decides where e falls against state's recording. It is the one
// decision every capture path takes (the live batch, its hook and daemon
// callers and the stop drain, and a writer replaying a recording,
// RawWriter.DecideEntriesFor).
//
// A resume does not read the transcript, so what the agent wrote while paused
// can be read only after it; a pause's span is what the transcript gained
// between its pause and its resume (LifecycleEvent.Offset), and an entry is
// placed by where its record begins (SessionEntry.SourceStart): one begun
// while paused stays out even if its last bytes land after the resume.
// Position decides wherever both are known in the current transcript.
// Otherwise time does: a turn by its own time; a title, whose time is
// borrowed from an earlier record, is held back if that time is not after the
// resume, since it may have been written in the pause.
//
// A pause closed by stop, clear or expiry, or still open, runs to the end: no
// later entry is captured as unpaused.
func Place(state *RecordingState, e SessionEntry) Placement {
	if state == nil {
		return Recorded
	}
	if e.SourceEnd > 0 && e.SourceEnd <= state.StartOffset {
		return OffTheRecord
	}
	placement := Recorded
	for _, span := range pauseSpans(state.Lifecycle) {
		switch span.place(state, e) {
		case OffTheRecord:
			return OffTheRecord
		case Unplaceable:
			placement = Unplaceable
		}
	}
	return placement
}

// OutsideRecording reports whether e is not captured (Place is not Recorded).
func OutsideRecording(state *RecordingState, e SessionEntry) bool {
	return Place(state, e) != Recorded
}

// pauseSpan is one pause and what closed it: a resume, or nil when the pause
// is open or ended by a terminal event (and so runs to the end).
type pauseSpan struct {
	pause  LifecycleEvent
	resume *LifecycleEvent
}

func pauseSpans(lifecycle []LifecycleEvent) []pauseSpan {
	var spans []pauseSpan
	var open *LifecycleEvent
	for i := range lifecycle {
		switch ev := &lifecycle[i]; ev.Action {
		case LifecycleActionPause:
			if open == nil { // a pause while paused keeps the outer one
				open = ev
			}
		case LifecycleActionResume:
			if open != nil {
				spans = append(spans, pauseSpan{pause: *open, resume: ev})
				open = nil
			}
		case LifecycleActionStop, LifecycleActionClearFinalize, LifecycleActionExpired:
			if open != nil {
				spans = append(spans, pauseSpan{pause: *open})
				open = nil
			}
		}
	}
	if open != nil {
		spans = append(spans, pauseSpan{pause: *open})
	}
	return spans
}

// positioned reports whether both ends of the span are positions in state's
// current transcript. A pause at position 0 is not: nothing was measured (no
// transcript yet, or an older ox, which saved only its resume's position), so
// a turn written before it may still be unread. A resume below its pause
// means the transcript shrank in place between them, so the two positions are
// not in one file.
func (s pauseSpan) positioned(state *RecordingState) bool {
	if s.pause.Epoch != state.TranscriptEpoch || s.pause.Offset <= 0 {
		return false
	}
	return s.resume == nil || (s.resume.Epoch == state.TranscriptEpoch && s.resume.Offset >= s.pause.Offset)
}

// titleBound is the resume's position, when known in state's transcript and
// not below a known pause: a title written before it may have been written in
// the pause, so it is held back, as an older ox held back every title written
// before the position it saved at the last resume.
func (s pauseSpan) titleBound(state *RecordingState) (int64, bool) {
	if s.resume == nil || s.resume.Epoch != state.TranscriptEpoch || s.resume.Offset <= 0 || s.resume.Offset < s.pause.Offset {
		return 0, false
	}
	return s.resume.Offset, true
}

func held(paused bool) Placement {
	if paused {
		return OffTheRecord
	}
	return Recorded
}

func (s pauseSpan) place(state *RecordingState, e SessionEntry) Placement {
	start, placed := e.sourceStart()
	if placed && s.positioned(state) {
		return held(start >= s.pause.Offset && (s.resume == nil || start < s.resume.Offset))
	}
	if e.Type == EntryTypeTitle {
		if bound, ok := s.titleBound(state); ok && e.SourceEnd > 0 {
			if !placed {
				start = e.SourceEnd - 1
			}
			return held(start < bound)
		}
		if e.Timestamp.IsZero() {
			return Unplaceable
		}
		return held(s.resume == nil || !e.Timestamp.After(s.resume.At))
	}
	if e.Timestamp.IsZero() {
		return Unplaceable
	}
	// A time in whole seconds may have lost its fraction, so it stands for its
	// whole second, and the turn is paused only if all of it lies in the pause.
	// A tie with either boundary's second is kept: captured history is Sacred,
	// and the doubt is under a second around the person's own toggle.
	width := time.Nanosecond
	if e.Timestamp.Nanosecond() == 0 {
		width = time.Second
	}
	return held(!e.Timestamp.Before(s.pause.At) && (s.resume == nil || !e.Timestamp.Add(width).After(s.resume.At)))
}

// TranscriptPosition is where state's transcript ends now: the position a
// pause or resume records (LifecycleEvent.Offset). It is 0 with no error when
// no transcript is bound yet or it does not exist yet (nothing written so
// far), and for Cursor, which drains its own source around its controls.
func TranscriptPosition(state *RecordingState) (int64, error) {
	if state.AdapterName == "cursor" || state.SessionFile == "" {
		return 0, nil
	}
	info, err := os.Stat(state.SessionFile)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("measure transcript: %w", err)
	}
	return info.Size(), nil
}

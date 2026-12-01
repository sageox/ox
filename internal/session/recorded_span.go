package session

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// OutsideRecording reports whether an entry read from the agent's transcript
// lies outside what its recording may capture: written before the recording
// began, or while it was paused. It is the one decision every capture path
// takes (the live batch, its hook and daemon callers and the stop drain, and
// a writer replaying a recording, RawWriter.DecideEntriesFor).
//
// A resume does not read the transcript, so what the agent wrote while paused
// can be read only after it; a pause's span is what the transcript gained
// between its pause and its resume (LifecycleEvent.Offset), and an entry is
// placed by where its record begins (SessionEntry.SourceStart): one begun
// while paused stays out even if its last bytes land after the resume.
// Position decides wherever both are known in the current transcript.
// Otherwise time does: a turn by its own time; a title, whose time is
// borrowed from an earlier record, is held back if that time is not after the
// resume, since it may have been written in the pause. An entry with neither
// is not placed (false).
//
// A pause closed by stop, clear or expiry, or still open, runs to the end: no
// later entry is captured as unpaused.
func OutsideRecording(state *RecordingState, e SessionEntry) bool {
	if state == nil {
		return false
	}
	if e.SourceEnd > 0 && e.SourceEnd <= state.StartOffset {
		return true
	}
	for _, span := range pauseSpans(state.Lifecycle) {
		if span.holds(state, e) {
			return true
		}
	}
	return false
}

// PlaceableInRecording reports whether OutsideRecording can place e against
// every pause of state: by position, or failing that by time.
func PlaceableInRecording(state *RecordingState, e SessionEntry) bool {
	if !e.Timestamp.IsZero() {
		return true
	}
	if e.SourceEnd <= 0 {
		return false
	}
	for _, span := range pauseSpans(state.Lifecycle) {
		if !span.positioned(state) {
			return false
		}
	}
	return true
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

// positioned reports whether the span's positions belong to state's current
// transcript. A pause's position may be 0 (nothing written yet, or measured by
// an older ox): the span then starts at the transcript's beginning, which only
// ever holds back more. A resume below its pause means the transcript shrank
// in place between them, so the two positions are not in one file.
func (s pauseSpan) positioned(state *RecordingState) bool {
	if s.pause.Epoch != state.TranscriptEpoch {
		return false
	}
	return s.resume == nil || (s.resume.Epoch == state.TranscriptEpoch && s.resume.Offset > 0 && s.resume.Offset >= s.pause.Offset)
}

func (s pauseSpan) holds(state *RecordingState, e SessionEntry) bool {
	if e.SourceEnd > 0 && s.positioned(state) {
		return e.SourceStart >= s.pause.Offset && (s.resume == nil || e.SourceStart < s.resume.Offset)
	}
	if e.Timestamp.IsZero() {
		return false
	}
	if e.Type == EntryTypeTitle {
		return s.resume == nil || !e.Timestamp.After(s.resume.At)
	}
	// A time in whole seconds may have lost its fraction, so it stands for its
	// whole second, and the turn is paused only if all of it lies in the pause.
	// A tie with either boundary's second is kept: captured history is Sacred,
	// and the doubt is under a second around the person's own toggle.
	width := time.Nanosecond
	if e.Timestamp.Nanosecond() == 0 {
		width = time.Second
	}
	return !e.Timestamp.Before(s.pause.At) && (s.resume == nil || !e.Timestamp.Add(width).After(s.resume.At))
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

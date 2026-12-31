package session

import (
	"log/slog"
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
	// UnplaceableAfterStop: read in a tail owed after a stop, with neither a
	// time nor a trusted position to show it came before the stop. Not
	// captured, and declared with a gap line, as Unplaceable.
	UnplaceableAfterStop
	// UnplaceableAfterCompaction: read from a transcript compacted below the
	// capture cursor (RawWriter.ReconcileCompactedTail) with no time of its
	// own to show it is newer than what was captured. Not captured, since it
	// may be a captured turn again, and declared with a gap line.
	UnplaceableAfterCompaction
)

// CodexTailStart is the boundary a watcher, hook drain and recovery must
// all use when reading a Codex tail. Retain earlier calls for redaction,
// but never pair them with a new result or write them to the recording.
func (r *RecordingState) CodexTailStart() time.Time {
	if r.AdapterName == "codex" && r.WatchMode == "tail" {
		return r.StartedAt
	}
	return time.Time{}
}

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
	if e.CaptureFrom != nil {
		from := *e.CaptureFrom
		start, placed := e.sourceStart()
		if !state.StartOffsetKnown || !placed || from < 0 || from > start {
			return Unplaceable
		}
		if from < state.StartOffset {
			return OffTheRecord
		}
		if state.StoppedAt != nil && state.FinalDrainPending &&
			(!state.StopMark.placesAt(state) || e.SourceEnd > state.StopMark.Offset) {
			return UnplaceableAfterStop
		}
		// A late snapshot has no per-block position. Its whole possible source
		// window must avoid every pause; the append time cannot prove consent.
		for _, span := range pauseSpans(state.Lifecycle) {
			// Inherited pauses have no start position. A verified resume still
			// proves a whole turn beginning there or later avoided that pause.
			if bound, ok := span.titleBound(state); ok && from >= bound {
				continue
			}
			if !span.positioned(state) || (e.SourceEnd > span.pause.Offset &&
				(span.resume == nil || from < span.resume.Offset)) {
				return Unplaceable
			}
		}
	}
	// A Codex watcher may discover a resumed rollout after prime, without
	// a starting offset. Honor the same time boundary as hook capture.
	if start := state.CodexTailStart(); !start.IsZero() && !e.Timestamp.After(start) {
		return OffTheRecord
	}
	if e.SourceEnd > 0 && e.SourceEnd <= state.StartOffset {
		return OffTheRecord
	}
	if p := placeAgainstStop(state, e); p != Recorded {
		return p
	}
	if e.CaptureFrom != nil {
		// Every pause was checked against the whole source window above;
		// falling back to an append timestamp would discard that stronger proof.
		return Recorded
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

// placeAgainstStop places e read in the tail a stopped recording still owes
// (StoppedAt with FinalDrainPending): only what was written before the stop
// is captured. Where the stop's position still holds (StopMark), an entry
// whose start is known is placed by it. Otherwise a turn is placed by its own
// time, a tie with the stop's second kept, as for a pause; one with no time is
// UnplaceableAfterStop. A title's time is borrowed, so it is kept only when a
// turn read after it, by its own time, came before the stop. Any other
// recording has no stop to place against.
func placeAgainstStop(state *RecordingState, e SessionEntry) Placement {
	if state.StoppedAt == nil || !state.FinalDrainPending {
		return Recorded
	}
	if start, placed := e.sourceStart(); placed && state.StopMark.placesAt(state) {
		return held(start >= state.StopMark.Offset)
	}
	stop := *state.StoppedAt
	if e.Type == EntryTypeTitle {
		before := e.window.before
		return held(before.IsZero() || before.Add(timeWidth(before)).After(stop))
	}
	if e.Timestamp.IsZero() {
		return UnplaceableAfterStop
	}
	return held(e.Timestamp.After(stop))
}

// placesAt reports whether a stop's position may place entries read from
// state's current transcript: measured, in this transcript, and its
// fingerprint holding (or absent).
func (ev *LifecycleEvent) placesAt(state *RecordingState) bool {
	return ev != nil && ev.Offset > 0 && ev.Epoch == state.TranscriptEpoch && ev.trusted()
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
// not in one file; a fingerprint that no longer holds means it was rewritten
// in place since (checkTranscriptMarks).
func (s pauseSpan) positioned(state *RecordingState) bool {
	if s.pause.Epoch != state.TranscriptEpoch || s.pause.Offset <= 0 || !s.pause.trusted() {
		return false
	}
	return s.resume == nil || (s.resume.Epoch == state.TranscriptEpoch && s.resume.Offset >= s.pause.Offset && s.resume.trusted())
}

// titleBound is the resume's position, when known in state's transcript and
// not below a known pause: a title written before it may have been written in
// the pause, so it is held back, as an older ox held back every title written
// before the position it saved at the last resume.
func (s pauseSpan) titleBound(state *RecordingState) (int64, bool) {
	if s.resume == nil || s.resume.Epoch != state.TranscriptEpoch || s.resume.Offset <= 0 || s.resume.Offset < s.pause.Offset || !s.resume.trusted() {
		return 0, false
	}
	return s.resume.Offset, true
}

// rewritten reports whether a fingerprinted position of the span no longer
// names the bytes it was taken on in state's transcript. One taken in an
// earlier transcript epoch (before a rediscovery, or a compaction the drain
// reconciled) cannot vouch for this transcript either: a title must then be
// proven by its neighbors, never placed by its borrowed time. A position
// without a fingerprint (an older ox) is placed as before.
func (s pauseSpan) rewritten(state *RecordingState) bool {
	moved := func(ev LifecycleEvent) bool {
		return ev.Fingerprint != nil && (ev.Epoch != state.TranscriptEpoch || !ev.intact)
	}
	return moved(s.pause) || s.resume != nil && moved(*s.resume)
}

func (s pauseSpan) inherited(state *RecordingState) bool {
	return state.InheritedPause && (s.pause.Reason == "inherited" || s.pause.Reason == "inherited-from-clear")
}

// placeByNeighbors places a title once its pause's positions name content
// that moved. A title's time is borrowed (from the record before it, or after
// it when none came before), so it bounds nothing; the turns read around it
// do, by their own times (BoundTitleTimes). The title is captured only when
// they prove it was written outside the pause, and is otherwise held back, as
// a paused title is: a lost title costs little, an exposed one does not.
func (s pauseSpan) placeByNeighbors(state *RecordingState, e SessionEntry) Placement {
	// a turn written before the title, after the resume, puts the title after
	// it too: a truncated time only ever reads early
	if after := e.window.after; s.resume != nil && !after.IsZero() && after.After(s.resume.At) {
		return Recorded
	}
	// An inherited pause began before this recording, so a pre-prime neighbor
	// cannot authorize its title. Ordinary pauses can prove pre-pause work.
	if before := e.window.before; !s.inherited(state) && !before.IsZero() && !before.Add(timeWidth(before)).After(s.pause.At) {
		return Recorded
	}
	slog.Warn("session_title_held", "session_id", state.SessionID, "agent_id", state.AgentID, "reason", "title_unproven_after_rewrite", "fallback", "held")
	return OffTheRecord
}

// timeWidth is how long a time may stand for: a time in whole seconds may have
// lost its fraction, so it stands for its whole second.
func timeWidth(t time.Time) time.Duration {
	if t.Nanosecond() == 0 {
		return time.Second
	}
	return time.Nanosecond
}

func held(paused bool) Placement {
	if paused {
		return OffTheRecord
	}
	return Recorded
}

func (s pauseSpan) place(state *RecordingState, e SessionEntry) Placement {
	start, placed := e.sourceStart()
	if s.inherited(state) {
		// The pause predates prime and has no lower bound in this recording.
		// In particular, Amp's prompt and prime call precede pause.At but were
		// never consented to. Only an explicit resume can authorize later rows.
		if bound, ok := s.titleBound(state); ok && placed {
			return held(start < bound)
		}
		if s.resume == nil {
			return OffTheRecord
		}
		if e.Type == EntryTypeTitle && s.rewritten(state) {
			return s.placeByNeighbors(state, e)
		}
		if e.Timestamp.IsZero() || s.resume.At.IsZero() {
			return Unplaceable
		}
		return held(!e.Timestamp.After(s.resume.At))
	}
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
		if s.rewritten(state) {
			return s.placeByNeighbors(state, e)
		}
		if e.Timestamp.IsZero() {
			return Unplaceable
		}
		return held(s.resume == nil || !e.Timestamp.After(s.resume.At))
	}
	if e.Timestamp.IsZero() {
		return Unplaceable
	}
	// A turn is paused only if all of its time lies in the pause (timeWidth).
	// A tie with either boundary's second is kept: captured history is Sacred,
	// and the doubt is under a second around the person's own toggle.
	return held(!e.Timestamp.Before(s.pause.At) && (s.resume == nil || !e.Timestamp.Add(timeWidth(e.Timestamp)).After(s.resume.At)))
}

// titleWindow is when a title may have been written, by the turns read
// around it: after the newest turn that ended before its record began, and
// before the oldest that began after its record ended. A zero side is unknown.
type titleWindow struct {
	after, before time.Time
}

// BoundTitleTimes gives each title in one read its titleWindow, from the own
// times of the turns in that read, compared by where each was written (never
// by order in the slice: a read may append a title it owes after later
// turns). Positions in one read are from one version of the transcript, so
// they compare even after it was rewritten. A title they cannot bound is held
// back wherever its pause's positions no longer hold (placeByNeighbors).
func BoundTitleTimes(read []SessionEntry) {
	for i := range read {
		title := &read[i]
		if title.Type != EntryTypeTitle {
			continue
		}
		title.window = titleWindow{}
		start, placed := title.sourceStart()
		for _, turn := range read {
			if turn.Type == EntryTypeTitle || turn.Timestamp.IsZero() {
				continue
			}
			if placed && turn.SourceEnd > 0 && turn.SourceEnd <= start && turn.Timestamp.After(title.window.after) {
				title.window.after = turn.Timestamp
			}
			if turnStart, ok := turn.sourceStart(); ok && title.SourceEnd > 0 && turnStart >= title.SourceEnd &&
				(title.window.before.IsZero() || turn.Timestamp.Before(title.window.before)) {
				title.window.before = turn.Timestamp
			}
		}
	}
}

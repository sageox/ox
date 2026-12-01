package session

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Two pause cycles: bytes (200,300] and (500,600] of the transcript were
// written while paused, between 10:10-10:20 and 10:40-10:50.
func twoPauses(epoch int) []LifecycleEvent {
	at := func(m int) time.Time { return time.Date(2026, 12, 1, 10, m, 0, 0, time.UTC) }
	return []LifecycleEvent{
		{Action: LifecycleActionStart, At: at(0)},
		{Action: LifecycleActionPause, At: at(10), Seq: 3, Offset: 200, Epoch: epoch},
		{Action: LifecycleActionResume, At: at(20), Seq: 4, Offset: 300, Epoch: epoch},
		{Action: LifecycleActionPause, At: at(40), Seq: 6, Offset: 500, Epoch: epoch},
		{Action: LifecycleActionResume, At: at(50), Seq: 7, Offset: 600, Epoch: epoch},
	}
}

func TestOutsideRecording(t *testing.T) {
	t.Parallel()
	at := func(m, s int) time.Time { return time.Date(2026, 12, 1, 10, m, s, 0, time.UTC) }
	turn := func(end int64, ts time.Time) SessionEntry {
		return SessionEntry{Type: EntryTypeUser, SourceEnd: end, Timestamp: ts}
	}
	title := func(end int64, ts time.Time) SessionEntry {
		return SessionEntry{Type: EntryTypeTitle, SourceEnd: end, Timestamp: ts}
	}
	positioned := &RecordingState{StartOffset: 100, Lifecycle: twoPauses(0)}
	replaced := &RecordingState{TranscriptEpoch: 1, Lifecycle: twoPauses(0)} // a new transcript since
	open := &RecordingState{Lifecycle: []LifecycleEvent{{Action: LifecycleActionPause, At: at(10, 0), Offset: 200}}}
	// the transcript was rediscovered mid-pause: the pause's position is in the old file
	pausedAcross := &RecordingState{TranscriptEpoch: 1, Lifecycle: []LifecycleEvent{
		{Action: LifecycleActionPause, At: at(10, 0), Offset: 200},
		{Action: LifecycleActionResume, At: at(20, 0), Offset: 300, Epoch: 1},
	}}
	openOld := &RecordingState{TranscriptEpoch: 1, Lifecycle: []LifecycleEvent{{Action: LifecycleActionPause, At: at(10, 0), Offset: 200}}}
	stopped := &RecordingState{Lifecycle: []LifecycleEvent{
		{Action: LifecycleActionPause, At: at(10, 0), Offset: 200},
		{Action: LifecycleActionStop, At: at(15, 0)},
	}}
	tests := []struct {
		name  string
		state *RecordingState
		entry SessionEntry
		want  bool
	}{
		{"before the start", positioned, turn(80, at(30, 0)), true},
		{"before the first pause", positioned, turn(150, at(30, 0)), false},
		{"written in the first pause, read late", positioned, turn(250, at(30, 0)), true},
		{"at the first resume's position", positioned, turn(300, at(30, 0)), true},
		{"between the pauses", positioned, turn(400, at(15, 0)), false},
		{"written in the second pause", positioned, turn(550, at(0, 0)), true},
		{"after the last resume", positioned, turn(700, at(45, 0)), false},
		{"no position: by its time, in a pause", positioned, turn(0, at(45, 0)), true},
		{"no position: by its time, between pauses", positioned, turn(0, at(30, 0)), false},
		{"no position: in the pause's own second", positioned, turn(0, at(10, 0)), true},
		{"neither position nor time", positioned, turn(0, time.Time{}), false},
		{"a title borrowing a time from before the pause", replaced, title(250, at(5, 0)), true},
		{"a title with a time after the resume", replaced, title(250, at(55, 0)), false},
		{"a new transcript: positions from the old one place nothing", replaced, turn(250, at(30, 0)), false},
		{"a new transcript: by time instead", replaced, turn(250, at(15, 0)), true},
		{"a pause from the old transcript, resumed on the new: by time", pausedAcross, turn(250, at(30, 0)), false},
		{"an open pause from the old transcript: by time", openOld, turn(250, at(5, 0)), false},
		{"an open pause runs to the end", open, turn(900, time.Time{}), true},
		{"before an open pause", open, turn(150, time.Time{}), false},
		{"a pause ended by stop runs to the end", stopped, turn(0, at(30, 0)), true},
		{"no recording", nil, turn(250, at(15, 0)), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, OutsideRecording(tt.state, tt.entry))
		})
	}
}

func TestPlaceableInRecording(t *testing.T) {
	t.Parallel()
	unpositioned := &RecordingState{Lifecycle: []LifecycleEvent{
		{Action: LifecycleActionPause, Offset: 200},
		{Action: LifecycleActionResume}, // resumed before a transcript was bound
	}}
	positioned := &RecordingState{Lifecycle: twoPauses(0)}
	require.True(t, PlaceableInRecording(positioned, SessionEntry{SourceEnd: 250}), "by position")
	require.True(t, PlaceableInRecording(unpositioned, SessionEntry{Timestamp: time.Now()}), "by time")
	require.False(t, PlaceableInRecording(unpositioned, SessionEntry{SourceEnd: 250}), "a position the pause cannot place")
	require.False(t, PlaceableInRecording(positioned, SessionEntry{}), "neither")
}

// What the agent wrote while paused but read only after the resume is not
// captured: not written, not counted, not streamed. What it wrote before or
// between the pauses, or after the last resume, is. A batch read while paused
// still writes its turns (the pause's mask removes them at publication).
func TestBatchDoesNotCaptureTurnsWrittenWhilePaused(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	turn := func(text string, end int64) Entry {
		return Entry{Type: EntryTypeUser, Timestamp: at, Content: text, SourceEnd: end}
	}
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1, StartOffset: 100, StartOffsetKnown: true, SourceOffset: 100, Lifecycle: twoPauses(0)})
	batch := writeTitleBatch(t, raw, statePath, "", 800,
		turn("before the first pause", 150),
		turn("PAUSED one", 250),
		turn("between the pauses", 400),
		turn("PAUSED two", 550),
		placedTitle(at, "PAUSED title", 560),
		turn("after the last resume", 700))
	require.NotContains(t, string(batch.Bytes), "PAUSED")
	require.Equal(t, 3, batch.Entries)
	require.Len(t, bytes.Split(bytes.TrimSpace(batch.Bytes), []byte("\n")), 3)

	setSuspended(t, statePath, true)
	paused := writeTitleBatch(t, raw, statePath, "", 900, turn("read while paused", 850))
	require.True(t, paused.Suspended)
	require.Equal(t, 1, paused.Entries, "read while paused, a turn is written; its pause masks it")
}

package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/adapters"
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
		return SessionEntry{Type: EntryTypeUser, SourceStart: end - 10, SourceEnd: end, Timestamp: ts}
	}
	title := func(end int64, ts time.Time) SessionEntry {
		return SessionEntry{Type: EntryTypeTitle, SourceStart: end - 10, SourceEnd: end, Timestamp: ts}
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
	record := func(start, end int64, ts time.Time) SessionEntry {
		return SessionEntry{Type: EntryTypeUser, SourceStart: start, SourceEnd: end, Timestamp: ts}
	}
	ms := func(t time.Time, n int) time.Time { return t.Add(time.Duration(n) * time.Millisecond) }
	// toggled to the millisecond, as the commands record it
	toggled := &RecordingState{Lifecycle: []LifecycleEvent{
		{Action: LifecycleActionPause, At: ms(at(10, 0), 300)},
		{Action: LifecycleActionResume, At: ms(at(20, 0), 400)},
	}}
	// the transcript shrank in place while paused: its resume lies below its pause
	shrunk := &RecordingState{Lifecycle: []LifecycleEvent{
		{Action: LifecycleActionPause, At: at(10, 0), Offset: 400},
		{Action: LifecycleActionResume, At: at(20, 0), Offset: 300},
	}}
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
		{"a record begun before the resume, finished after it", positioned, record(295, 320, at(30, 0)), true},
		{"a record begun at the resume", positioned, record(300, 320, at(15, 0)), false},
		{"a record begun before the pause, finished in it", positioned, record(195, 230, at(15, 0)), false},
		{"a record begun at the pause", positioned, record(200, 230, at(5, 0)), true},
		{"a turn 0.8s into the resume's second, to the millisecond", toggled, turn(0, ms(at(20, 0), 800)), false},
		{"a turn just before the resume, to the millisecond", toggled, turn(0, ms(at(20, 0), 200)), true},
		{"a whole-second turn tied with the resume's second", toggled, turn(0, at(20, 0)), false},
		{"a whole-second turn tied with the pause's second", toggled, turn(0, at(10, 0)), false},
		{"a whole-second turn wholly in the pause", toggled, turn(0, at(10, 1)), true},
		{"the last whole second before the resume", toggled, turn(0, ms(at(20, 0), -1000)), true},
		{"a title tied with the resume's second", toggled, title(0, at(20, 0)), true},
		{"a transcript shrunk while paused: by time", shrunk, record(240, 250, at(15, 0)), true},
		{"a transcript shrunk while paused: after the resume by time", shrunk, record(390, 400, at(30, 0)), false},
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
		return Entry{Type: EntryTypeUser, Timestamp: at, Content: text, SourceStart: end - 10, SourceEnd: end}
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

// A recording saved by the previous ox kept its one pause position as
// resume_offset, its pause and resume events none. Loaded now, that boundary
// is on the resume, and still holds back what it held back: a title written
// before it, whose borrowed time is after the resume.
func TestOldResumeOffsetIsMigratedOntoItsResume(t *testing.T) {
	t.Parallel()
	old := []byte(`{"agent_id":"OxOld","adapter_name":"claude-code","resume_offset":300,"lifecycle":[` +
		`{"action":"start","at":"2026-12-01T10:00:00Z"},` +
		`{"action":"pause","at":"2026-12-01T10:10:00Z","seq":3},` +
		`{"action":"resume","at":"2026-12-01T10:20:00Z","seq":3},` +
		`{"action":"pause","at":"2026-12-01T10:40:00Z","seq":5},` +
		`{"action":"resume","at":"2026-12-01T10:50:00Z","seq":5}]}`)
	path := filepath.Join(t.TempDir(), ".recording.json")
	state, err := ParseRecordingState(path, old)
	require.NoError(t, err)
	require.Equal(t, int64(0), state.Lifecycle[2].Offset, "only the last resume had its position saved")
	require.Equal(t, int64(300), state.Lifecycle[4].Offset)

	late := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	written := SessionEntry{Type: EntryTypeTitle, SourceStart: 240, SourceEnd: 250, Timestamp: late}
	require.True(t, OutsideRecording(state, written), "written before the saved resume position")
	after := SessionEntry{Type: EntryTypeTitle, SourceStart: 300, SourceEnd: 320, Timestamp: late}
	require.False(t, OutsideRecording(state, after), "written after it")

	saved, err := json.Marshal(state)
	require.NoError(t, err)
	require.NotContains(t, string(saved), "resume_offset", "the boundary now lives on its resume")
	again, err := ParseRecordingState(path, saved)
	require.NoError(t, err)
	require.Equal(t, state.Lifecycle, again.Lifecycle, "saving and loading again moves nothing")

	positioned := []byte(`{"resume_offset":300,"lifecycle":[{"action":"pause","at":"2026-12-01T10:10:00Z","offset":200},{"action":"resume","at":"2026-12-01T10:20:00Z","offset":350}]}`)
	state, err = ParseRecordingState(path, positioned)
	require.NoError(t, err)
	require.Equal(t, int64(350), state.Lifecycle[1].Offset, "a resume that has its own position keeps it")
}

// A credential command the agent ran while paused is not captured, but it is
// read: its result, written after the resume and read later still, is
// suppressed whole. Without the call, nothing would mark the result, and an
// opaque password no detector knows would reach raw.jsonl.
func TestSkippedCredentialCommandStillSuppressesItsResult(t *testing.T) {
	t.Parallel()
	const secret = "correct-horse-battery-staple"
	const slug = "[REDACTED:credential-output:op-item-get]"
	at := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	call := Entry{
		Type: EntryTypeTool, Timestamp: at, ToolName: "Bash", CallID: "toolu_op",
		ToolInput:   `{"command":"op item get vault-login --fields password --reveal"}`,
		SourceStart: 240, SourceEnd: 250, // written while paused
	}
	result := Entry{Type: EntryTypeTool, Timestamp: at, ToolOutput: secret, CallID: "toolu_op", SourceStart: 700, SourceEnd: 750}
	state := RecordingState{CommandRedactionVersion: 1, StartOffset: 100, StartOffsetKnown: true, SourceOffset: 100, Lifecycle: twoPauses(0)}

	t.Run("live capture, the call and its result read apart", func(t *testing.T) {
		t.Parallel()
		raw, statePath := writeAppendFixture(t, state)
		first := writeTitleBatch(t, raw, statePath, "", 600, call)
		require.Equal(t, 0, first.Entries, "the paused call is not captured")
		second := writeTitleBatch(t, raw, statePath, "", 800, result)
		require.Equal(t, 1, second.Entries)
		require.NotContains(t, string(second.Bytes), secret)
		require.Contains(t, string(second.Bytes), slug)
	})

	replay := func(t *testing.T, skip func(w *RawWriter) error) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "raw.jsonl")
		w, err := NewRawWriter(path, "")
		require.NoError(t, err)
		w.DecideEntriesFor(&state, "")
		require.NoError(t, skip(w))
		r := result
		require.NoError(t, w.WriteEntry(&r))
		require.NoError(t, w.Close())
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(data)
	}
	for name, skip := range map[string]func(w *RawWriter) error{
		"a replay placing the call outside": func(w *RawWriter) error { c := call; return w.WriteEntry(&c) },
		"a replay skipping the masked call": func(w *RawWriter) error { c := call; return w.SkipEntry(&c) },
		"a replay skipping its captured line": func(w *RawWriter) error {
			return w.SkipRaw(map[string]any{"type": "tool", "tool_name": "Bash", "call_id": "toolu_op", "tool_input": call.ToolInput})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			written := replay(t, skip)
			require.NotContains(t, written, secret)
			require.NotContains(t, written, "op item get", "the call itself is not written")
			require.Contains(t, written, slug)
		})
	}
}

// An entry keeps the record it came from: where it begins when the adapter
// says, else its last byte (placed as by its end), else nowhere.
func TestConvertRawEntriesKeepsWhereEachRecordBegins(t *testing.T) {
	t.Parallel()
	zero, start := int64(0), int64(120)
	got := ConvertRawEntries([]adapters.RawEntry{
		{Role: "user", Start: &start, End: 150},
		{Role: "user", Start: &zero, End: 40}, // a transcript's first record
		{Role: "user", End: 150},
		{Role: "user"},
	})
	require.Len(t, got, 4)
	for i, want := range [][2]int64{{120, 150}, {0, 40}, {149, 150}, {0, 0}} {
		require.Equal(t, want, [2]int64{got[i].SourceStart, got[i].SourceEnd}, "entry %d", i)
	}
}

// Skipping a paused credential command still counts against the bound on
// calls waiting for a result, as writing it would: a batch of them past the
// bound fails whole instead of forgetting which results to suppress.
func TestSkippedCredentialCommandsStayBounded(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	calls := make([]Entry, maxPendingCommandRedactions+1)
	for i := range calls {
		calls[i] = Entry{
			Type: EntryTypeTool, Timestamp: at, ToolName: "Bash", CallID: fmt.Sprintf("toolu_%d", i),
			ToolInput:   `{"command":"op item get vault-login --fields password --reveal"}`,
			SourceStart: 240, SourceEnd: 250, // written while paused
		}
	}
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1, StartOffset: 100, StartOffsetKnown: true, SourceOffset: 100, Lifecycle: twoPauses(0)})
	w, err := NewRawWriter(raw, "")
	require.NoError(t, err)
	_, err = w.AppendRecordingBatch(statePath, calls, 600)
	require.ErrorContains(t, err, "too many unmatched credential-output calls")
	require.NoError(t, w.Close())
}

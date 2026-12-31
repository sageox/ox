package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/require"
)

func TestPlaceCodexTailWithoutStartOffset(t *testing.T) {
	start := time.Now()
	state := &RecordingState{AdapterName: "codex", WatchMode: "tail", StartedAt: start}
	for _, at := range []time.Time{{}, start.Add(-time.Second), start} {
		require.Equal(t, OffTheRecord, Place(state, SessionEntry{Timestamp: at}))
	}
	require.Equal(t, Recorded, Place(state, SessionEntry{Timestamp: start.Add(time.Nanosecond)}))
}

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
		return SessionEntry{Type: EntryTypeUser, SourceStart: max(end-10, 0), SourceEnd: end, Timestamp: ts}
	}
	title := func(end int64, ts time.Time) SessionEntry {
		return SessionEntry{Type: EntryTypeTitle, SourceStart: max(end-10, 0), SourceEnd: end, Timestamp: ts}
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
		{"neither position nor time: kept out, as a gap", positioned, turn(0, time.Time{}), true},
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

// An entry a pause may have covered, with neither a time nor a known start
// to place it by, is Unplaceable: not captured, and not silently. With no
// pause there is nothing to place it against.
func TestPlaceDeclaresWhatNothingPlaces(t *testing.T) {
	t.Parallel()
	pausedAt := time.Date(2026, 12, 1, 10, 10, 0, 0, time.UTC)
	unpositioned := &RecordingState{Lifecycle: []LifecycleEvent{
		{Action: LifecycleActionPause, At: pausedAt, Offset: 200},
		{Action: LifecycleActionResume, At: pausedAt.Add(time.Minute)}, // resumed before a transcript was bound
	}}
	positioned := &RecordingState{Lifecycle: twoPauses(0)}
	// as the previous ox left it: only its resume's position, for titles
	migrated := &RecordingState{Lifecycle: []LifecycleEvent{
		{Action: LifecycleActionPause, At: pausedAt},
		{Action: LifecycleActionResume, At: pausedAt.Add(time.Minute), Offset: 300},
	}}
	tests := []struct {
		name  string
		state *RecordingState
		entry SessionEntry
		want  Placement
	}{
		{"by position", positioned, SessionEntry{SourceStart: 240, SourceEnd: 250}, OffTheRecord},
		{"by time", unpositioned, SessionEntry{Timestamp: pausedAt.Add(time.Hour)}, Recorded},
		{"a position the pause cannot place", unpositioned, SessionEntry{SourceStart: 240, SourceEnd: 250}, Unplaceable},
		{"an end with no start", positioned, SessionEntry{SourceStart: 250, SourceEnd: 250}, Unplaceable},
		{"neither", positioned, SessionEntry{}, Unplaceable},
		{"neither, and no pause", &RecordingState{}, SessionEntry{}, Recorded},
		{"neither, before the start", &RecordingState{StartOffset: 100, Lifecycle: twoPauses(0)}, SessionEntry{SourceStart: 80, SourceEnd: 80}, OffTheRecord},
		{"a title with neither: held back", positioned, SessionEntry{Type: EntryTypeTitle}, Unplaceable},
		{"a title ending before a migrated resume", migrated, SessionEntry{Type: EntryTypeTitle, SourceStart: 250, SourceEnd: 250}, OffTheRecord},
		{"a title ending at a migrated resume, as the older ox held it", migrated, SessionEntry{Type: EntryTypeTitle, SourceStart: 300, SourceEnd: 300}, OffTheRecord},
		{"a title ending after a migrated resume", migrated, SessionEntry{Type: EntryTypeTitle, SourceStart: 320, SourceEnd: 320}, Recorded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, Place(tt.state, tt.entry))
		})
	}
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

// The previous ox saved a title-only boundary: migrated, it still withholds a
// title written before it, and never a turn. A turn written before the pause
// but unread when the recording was upgraded is captured (Sacred), and one
// written while paused stays out by its time, through a live batch.
func TestMigratedResumeOffsetWithholdsTitlesNeverTurns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	raw, statePath := filepath.Join(dir, "raw.jsonl"), filepath.Join(dir, ".recording.json")
	old := `{"agent_id":"OxOld","adapter_name":"claude-code","command_redaction_version":1,"source_offset":100,"resume_offset":300,"lifecycle":[` +
		`{"action":"start","at":"2026-12-01T10:00:00Z"},` +
		`{"action":"pause","at":"2026-12-01T10:10:00Z","seq":0},` +
		`{"action":"resume","at":"2026-12-01T10:20:00Z","seq":0}]}`
	require.NoError(t, os.WriteFile(statePath, []byte(old), 0o600))
	at := func(m int) time.Time { return time.Date(2026, 12, 1, 10, m, 0, 0, time.UTC) }
	turn := func(text string, start, end int64, ts time.Time) Entry {
		return Entry{Type: EntryTypeUser, Timestamp: ts, Content: text, SourceStart: start, SourceEnd: end}
	}
	title := placedTitle(at(30), "PAUSED title", 260)
	batch := writeTitleBatch(t, raw, statePath, "", 400,
		turn("written before the pause, unread", 140, 150, at(5)),
		turn("PAUSED turn", 240, 250, at(15)),
		title,
		turn("after the resume", 320, 330, at(25)))
	require.NotContains(t, string(batch.Bytes), "PAUSED")
	require.Contains(t, string(batch.Bytes), "written before the pause, unread")
	require.Contains(t, string(batch.Bytes), "after the resume")
	require.Equal(t, 2, batch.Entries)
}

// A turn nothing places, in a recording with a pause (here one measured in a
// transcript since replaced), may be private: neither the live batch nor a
// replay writes it. Each puts a content-free gap line in its place, so the
// loss is counted and declared, and the cursor still advances.
func TestUnplaceableTurnBecomesAGap(t *testing.T) {
	t.Parallel()
	const gapLine = `{"reason":"unplaceable_during_pause","type":"gap"}`
	state := RecordingState{CommandRedactionVersion: 1, TranscriptEpoch: 1, SourceOffset: 100, Lifecycle: twoPauses(0)}
	untimed := Entry{Type: EntryTypeAssistant, Content: "PRIVATE, maybe"}
	timed := Entry{Type: EntryTypeUser, Content: "public after the last resume", Timestamp: time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)}

	raw, statePath := writeAppendFixture(t, state)
	batch := writeTitleBatch(t, raw, statePath, "", 800, untimed, timed)
	require.NotContains(t, string(batch.Bytes), "PRIVATE")
	require.Contains(t, string(batch.Bytes), gapLine)
	require.Contains(t, string(batch.Bytes), "public after the last resume")
	require.Equal(t, 2, batch.Entries, "the gap is a line written")
	data, err := os.ReadFile(statePath)
	require.NoError(t, err)
	var after RecordingState
	require.NoError(t, json.Unmarshal(data, &after))
	require.Equal(t, int64(800), after.SourceOffset)
	require.Equal(t, 2, after.EntryCount)

	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, "")
	require.NoError(t, err)
	require.NoError(t, w.DecideEntriesFor(&state, "", nil, CheckTranscript(&state)))
	replayed := untimed
	require.NoError(t, w.WriteEntry(&replayed))
	require.Equal(t, 1, w.Lines())
	require.NoError(t, w.Close())
	written, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, gapLine+"\n", string(written))
}

// Position decides only where a record begins is known. An adapter that
// reports only where a record ends leaves it to its time: a record from 140 to
// 220, begun in a pause from 100 to 200 and stamped in it, is held back,
// where its end alone would have placed it after the resume.
func TestARecordWithNoKnownStartIsPlacedByItsTime(t *testing.T) {
	t.Parallel()
	pausedAt := time.Date(2026, 12, 1, 10, 10, 0, 0, time.UTC)
	state := &RecordingState{Lifecycle: []LifecycleEvent{
		{Action: LifecycleActionPause, At: pausedAt, Offset: 100},
		{Action: LifecycleActionResume, At: pausedAt.Add(10 * time.Minute), Offset: 200},
	}}
	read := ConvertRawEntries([]adapters.RawEntry{
		{Role: "assistant", Content: "begun in the pause", End: 220, Timestamp: pausedAt.Add(5 * time.Minute)},
		{Role: "assistant", Content: "after the resume", End: 260, Timestamp: pausedAt.Add(15 * time.Minute)},
	})
	require.Equal(t, OffTheRecord, Place(state, read[0]))
	require.Equal(t, Recorded, Place(state, read[1]))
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
		require.NoError(t, w.DecideEntriesFor(&state, "", nil, CheckTranscript(&state)))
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
// says, else an empty span at its end (where it begins is not known).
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
	for i, want := range [][2]int64{{120, 150}, {0, 40}, {150, 150}, {0, 0}} {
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
	_, err = w.AppendRecordingBatch(statePath, calls, 600, TranscriptCheck{})
	require.ErrorContains(t, err, "too many unmatched credential-output calls")
	require.NoError(t, w.Close())
}

// A pause and its resume fingerprint the transcript where they measure it.
// While it still holds those bytes, position places what was written between
// them; once it is rewritten in place under the same path, past the pause's
// position, or shrunk below it, its positions name content that moved, and the
// pause places by time instead. One that cannot be read says neither, and
// nothing is placed: the live batch fails (its cursor stays, the next capture
// retries) and a replay refuses. Both capture passes check before placing
// anything.
func TestARewrittenTranscriptPlacesByTime(t *testing.T) {
	t.Parallel()
	pausedAt := time.Date(2026, 12, 1, 10, 10, 0, 0, time.UTC)
	after := pausedAt.Add(time.Hour)
	// written while paused (bytes 240-250), stamped after the resume
	paused := Entry{Type: EntryTypeAssistant, Timestamp: after, Content: "PAUSED by position", SourceStart: 240, SourceEnd: 250}

	recording := func(t *testing.T) RecordingState { return fingerprintedRecording(t, pausedAt) }
	tests := []struct {
		name     string
		change   func(t *testing.T, transcript string)
		captured bool
		deferred bool
	}{
		{name: "unchanged: position decides", change: func(*testing.T, string) {}},
		{name: "appended to: position decides", change: func(t *testing.T, transcript string) {
			f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.Write([]byte("more"))
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}},
		{name: "rewritten in place past the pause: time decides", captured: true, change: func(t *testing.T, transcript string) {
			// the same path and size class, its content moved by ten bytes
			require.NoError(t, os.WriteFile(transcript, append(bytes.Repeat([]byte("z"), 10), bytes.Repeat([]byte("a"), 400)...), 0o600))
		}},
		{name: "shrunk below the pause: time decides", captured: true, change: func(t *testing.T, transcript string) {
			require.NoError(t, os.Truncate(transcript, 150))
		}},
		{name: "unreadable now: nothing placed", deferred: true, change: func(t *testing.T, transcript string) {
			require.NoError(t, os.Remove(transcript))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name+", live batch", func(t *testing.T) {
			t.Parallel()
			state := recording(t)
			tt.change(t, state.SessionFile)
			raw, statePath := writeAppendFixture(t, state)
			if tt.deferred {
				w, err := NewRawWriter(raw, "")
				require.NoError(t, err)
				_, err = w.AppendRecordingBatch(statePath, []Entry{paused}, 800, TranscriptCheck{})
				require.ErrorContains(t, err, "check the transcript")
				require.NoError(t, w.Close())
				written, _ := os.ReadFile(raw) // absent: nothing was written
				require.NotContains(t, string(written), "PAUSED")
				data, err := os.ReadFile(statePath)
				require.NoError(t, err)
				var after RecordingState
				require.NoError(t, json.Unmarshal(data, &after))
				require.Equal(t, int64(100), after.SourceOffset, "the cursor stays for the next capture")
				return
			}
			batch := writeTitleBatch(t, raw, statePath, "", 800, paused)
			require.Equal(t, tt.captured, bytes.Contains(batch.Bytes, []byte("PAUSED")), "%s", batch.Bytes)
		})
		t.Run(tt.name+", replay", func(t *testing.T) {
			t.Parallel()
			state := recording(t)
			tt.change(t, state.SessionFile)
			path := filepath.Join(t.TempDir(), "raw.jsonl")
			w, err := NewRawWriter(path, "")
			require.NoError(t, err)
			e := paused
			if tt.deferred {
				require.ErrorContains(t, w.DecideEntriesFor(&state, "", nil, CheckTranscript(&state)), "check the transcript")
				require.ErrorContains(t, w.WriteEntry(&e), "check the transcript", "nor is anything decided after it")
				title := Entry{Type: EntryTypeTitle, Timestamp: after, Content: "PAUSED title", SourceStart: 240, SourceEnd: 250}
				require.ErrorContains(t, w.WriteEntry(&title), "check the transcript", "not a title either")
				require.NoError(t, w.Close())
				written, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Empty(t, written)
				return
			}
			require.NoError(t, w.DecideEntriesFor(&state, "", nil, CheckTranscript(&state)))
			require.NoError(t, w.WriteEntry(&e))
			require.NoError(t, w.Close())
			written, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tt.captured, bytes.Contains(written, []byte("PAUSED")), "%s", written)
			require.Empty(t, state.Lifecycle[0].intact, "the caller's state is not marked")
		})
	}
}

// A position recorded before fingerprints existed is trusted as before:
// unchecked, it still places what was written in its pause.
func TestAPositionWithNoFingerprintIsTrustedAsBefore(t *testing.T) {
	t.Parallel()
	state := RecordingState{CommandRedactionVersion: 1, SourceOffset: 100, Lifecycle: twoPauses(0)}
	raw, statePath := writeAppendFixture(t, state)
	paused := Entry{Type: EntryTypeAssistant, Timestamp: time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC), Content: "PAUSED", SourceStart: 240, SourceEnd: 250}
	batch := writeTitleBatch(t, raw, statePath, "", 800, paused)
	require.NotContains(t, string(batch.Bytes), "PAUSED")
}

// A title placed by its resume's position alone (its pause unmeasured) is held
// back while the transcript holds; once that position names moved content, its
// borrowed time cannot place it, and with no turn read around it to prove
// where it falls, it stays held back.
func TestARewrittenTranscriptHoldsATitleNothingPlaces(t *testing.T) {
	t.Parallel()
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 300), 0o600))
	state := RecordingState{AdapterName: "claude-code", SessionFile: transcript}
	resume, mark, err := MeasureTranscript(&state)
	require.NoError(t, err)
	resumedAt := time.Date(2026, 12, 1, 10, 20, 0, 0, time.UTC)
	state.Lifecycle = []LifecycleEvent{
		{Action: LifecycleActionPause, At: resumedAt.Add(-time.Minute)}, // unmeasured
		{Action: LifecycleActionResume, At: resumedAt, Offset: resume, Fingerprint: mark},
	}
	title := SessionEntry{Type: EntryTypeTitle, Timestamp: resumedAt.Add(time.Hour), SourceStart: 240, SourceEnd: 250}

	require.NoError(t, checkTranscriptMarks(&state, CheckTranscript(&state)))
	require.Equal(t, OffTheRecord, Place(&state, title), "written before the resume's position")
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("b"), 400), 0o600))
	require.NoError(t, checkTranscriptMarks(&state, CheckTranscript(&state)))
	require.Equal(t, OffTheRecord, Place(&state, title), "its time is borrowed, and nothing bounds it")
}

// The bytes a fingerprint names must all be there: a transcript now shorter
// than a recorded position cannot be checked against it, and says so as an
// end of file (rewritten), never as an unreadable transcript.
func TestFingerprintNeedsEveryByteItNames(t *testing.T) {
	t.Parallel()
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 100), 0o600))
	_, err := fingerprintTranscript(transcript, 120, 0)
	require.ErrorIs(t, err, io.EOF)
	whole, err := fingerprintTranscript(transcript, 100, 0)
	require.NoError(t, err)
	require.Equal(t, int64(0), whole.From)
}

// After the transcript is rewritten in place past the resume, a title's
// borrowed time cannot place it: the turns read around it, by their own times
// and where each was written, must prove it lies outside the pause, or it is
// held back. Without fingerprints, a span places titles as it always has.
func TestATitleAfterARewriteIsSharedOnlyWhenItsNeighborsProveIt(t *testing.T) {
	t.Parallel()
	pausedAt := time.Date(2026, 12, 1, 10, 10, 0, 300_000_000, time.UTC)
	resumedAt := time.Date(2026, 12, 1, 10, 20, 0, 400_000_000, time.UTC)
	prePause := time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)
	inPause := time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
	postResume := time.Date(2026, 12, 1, 10, 25, 0, 0, time.UTC)
	turn := func(start, end int64, at time.Time) Entry {
		return Entry{Type: EntryTypeAssistant, Timestamp: at, Content: "turn", SourceStart: start, SourceEnd: end}
	}
	title := func(start, end int64, at time.Time) Entry {
		return Entry{Type: EntryTypeTitle, Timestamp: at, Content: "THE TITLE", SourceStart: start, SourceEnd: end}
	}
	rewritten := func(t *testing.T) RecordingState {
		t.Helper()
		transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
		state := RecordingState{AdapterName: "claude-code", SessionFile: transcript, CommandRedactionVersion: 1, SourceOffset: 50}
		require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 200), 0o600))
		pause, pauseMark, err := MeasureTranscript(&state)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 300), 0o600))
		resume, resumeMark, err := MeasureTranscript(&state)
		require.NoError(t, err)
		state.Lifecycle = []LifecycleEvent{
			{Action: LifecycleActionPause, At: pausedAt, Offset: pause, Fingerprint: pauseMark},
			{Action: LifecycleActionResume, At: resumedAt, Offset: resume, Fingerprint: resumeMark},
		}
		// rewritten in place under the same path, past the resume: its content moved
		require.NoError(t, os.WriteFile(transcript, append(bytes.Repeat([]byte("z"), 10), bytes.Repeat([]byte("a"), 500)...), 0o600))
		return state
	}
	legacy := func(*testing.T) RecordingState {
		return RecordingState{CommandRedactionVersion: 1, SourceOffset: 50, Lifecycle: []LifecycleEvent{
			{Action: LifecycleActionPause, At: pausedAt},
			{Action: LifecycleActionResume, At: resumedAt},
		}}
	}
	inherited := func(reason string) func(*testing.T) RecordingState {
		return func(t *testing.T) RecordingState {
			state := rewritten(t)
			state.InheritedPause = true
			state.Lifecycle[0] = LifecycleEvent{Action: LifecycleActionPause, At: pausedAt, Reason: reason}
			return state
		}
	}
	tests := []struct {
		name   string
		state  func(*testing.T) RecordingState
		read   func() []Entry
		shared bool
	}{
		{name: "a paused title, pending, stamped with a post-resume turn's time: held", state: rewritten,
			read: func() []Entry { return []Entry{title(100, 110, postResume), turn(110, 150, postResume)} }},
		{name: "a paused title owed at the end of a read, stamped with the file's time: held", state: rewritten,
			// finish() appends it after later turns; by position it lies between them
			read: func() []Entry {
				return []Entry{turn(150, 190, inPause), turn(300, 340, postResume), title(200, 210, postResume.Add(time.Hour))}
			}},
		{name: "a post-resume title after an earlier post-resume turn: shared", state: rewritten, shared: true,
			read: func() []Entry { return []Entry{turn(300, 340, postResume), title(340, 350, postResume)} }},
		{name: "a pre-pause title before a later pre-pause turn: shared", state: rewritten, shared: true,
			read: func() []Entry { return []Entry{title(100, 110, prePause), turn(110, 150, prePause)} }},
		{name: "a title before a turn in the pause's own whole second: held", state: rewritten,
			read: func() []Entry {
				return []Entry{title(100, 110, prePause), turn(110, 150, pausedAt.Truncate(time.Second))}
			}},
		{name: "a span without fingerprints: by its time, as before", state: legacy, shared: true,
			read: func() []Entry { return []Entry{title(100, 110, postResume), turn(110, 150, postResume)} }},
		{name: "an inherited paused title borrows a later turn's time: held", state: inherited("inherited"),
			read: func() []Entry { return []Entry{title(100, 110, postResume), turn(110, 150, postResume)} }},
		{name: "an inherited title with only a file time: held", state: inherited("inherited"),
			read: func() []Entry { return []Entry{title(200, 210, postResume.Add(time.Hour))} }},
		{name: "an inherited title proven after resume: shared", state: inherited("inherited"), shared: true,
			read: func() []Entry { return []Entry{turn(300, 340, postResume), title(340, 350, postResume)} }},
		{name: "an inherited title before prime is never pre-pause work", state: inherited("inherited"),
			read: func() []Entry { return []Entry{title(100, 110, prePause), turn(110, 150, prePause)} }},
		{name: "a clear-inherited paused title borrows a later turn's time: held", state: inherited("inherited-from-clear"),
			read: func() []Entry { return []Entry{title(100, 110, postResume), turn(110, 150, postResume)} }},
	}
	for _, tt := range tests {
		t.Run(tt.name+", live batch", func(t *testing.T) {
			t.Parallel()
			raw, statePath := writeAppendFixture(t, tt.state(t))
			batch := writeTitleBatch(t, raw, statePath, "", 800, tt.read()...)
			titles := titleLinesOf(t, batch.Bytes)
			require.Equal(t, tt.shared, len(titles) > 0, "%s", batch.Bytes)
			if tt.shared {
				require.Equal(t, "THE TITLE", titles[0].Title)
			}
		})
		t.Run(tt.name+", replay", func(t *testing.T) {
			t.Parallel()
			state := tt.state(t)
			path := filepath.Join(t.TempDir(), "raw.jsonl")
			w, err := NewRawWriter(path, "")
			require.NoError(t, err)
			read := tt.read()
			require.NoError(t, w.DecideEntriesFor(&state, "", read, CheckTranscript(&state)))
			for i := range read {
				require.NoError(t, w.WriteEntry(&read[i]))
			}
			require.NoError(t, w.Close())
			written, err := os.ReadFile(path)
			require.NoError(t, err)
			titles := titleLinesOf(t, written)
			require.Equal(t, tt.shared, len(titles) > 0, "%s", written)
			if tt.shared {
				require.Equal(t, "THE TITLE", titles[0].Title)
			}
		})
	}
}

// fingerprintedRecording is a recording paused at byte 200 of its transcript
// and resumed at byte 300, both fingerprinted, a minute apart from pausedAt;
// its transcript holds them still.
func fingerprintedRecording(t *testing.T, pausedAt time.Time) RecordingState {
	t.Helper()
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	state := RecordingState{AdapterName: "claude-code", SessionFile: transcript, CommandRedactionVersion: 1, SourceOffset: 100}
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 200), 0o600))
	pause, pauseMark, err := MeasureTranscript(&state)
	require.NoError(t, err)
	require.NotNil(t, pauseMark)
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.Write(bytes.Repeat([]byte("b"), 100))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	resume, resumeMark, err := MeasureTranscript(&state)
	require.NoError(t, err)
	state.Lifecycle = []LifecycleEvent{
		{Action: LifecycleActionPause, At: pausedAt, Offset: pause, Fingerprint: pauseMark},
		{Action: LifecycleActionResume, At: pausedAt.Add(time.Minute), Offset: resume, Fingerprint: resumeMark},
	}
	return state
}

// rewriteInPlace rewrites transcript under the same path, its content moved.
func rewriteInPlace(t *testing.T, transcript string) {
	t.Helper()
	require.NoError(t, os.WriteFile(transcript, append(bytes.Repeat([]byte("z"), 10), bytes.Repeat([]byte("a"), 400)...), 0o600))
}

// Entries read from one version of the transcript are placed only against the
// verdicts found just before that read. A rewrite between the read and the
// placement changes them: what was read may come from the version the
// positions still describe, and its time must not place it. Nothing is placed;
// the live batch fails with its cursor where it was, and a replay refuses.
// With the verdicts unchanged, placement is as it always was.
func TestATranscriptRewrittenDuringTheReadPlacesNothing(t *testing.T) {
	t.Parallel()
	pausedAt := time.Date(2026, 12, 1, 10, 10, 0, 0, time.UTC)
	// written while paused (bytes 240-250), stamped after the resume
	paused := Entry{Type: EntryTypeAssistant, Timestamp: pausedAt.Add(time.Hour), Content: "PAUSED by position", SourceStart: 240, SourceEnd: 250}
	commit := func(t *testing.T, state RecordingState, atRead TranscriptCheck) (AppendedBatch, RecordingState, error) {
		t.Helper()
		raw, statePath := writeAppendFixture(t, state)
		w, err := NewRawWriter(raw, "")
		require.NoError(t, err)
		batch, appendErr := w.AppendRecordingBatch(statePath, []Entry{paused}, 800, atRead)
		require.NoError(t, w.Close())
		data, err := os.ReadFile(statePath)
		require.NoError(t, err)
		var after RecordingState
		require.NoError(t, json.Unmarshal(data, &after))
		return batch, after, appendErr
	}

	t.Run("rewritten between the read and the commit: the live batch defers", func(t *testing.T) {
		t.Parallel()
		state := fingerprintedRecording(t, pausedAt)
		atRead := CheckTranscript(&state)
		rewriteInPlace(t, state.SessionFile)
		batch, after, err := commit(t, state, atRead)
		require.ErrorContains(t, err, "changed while it was read")
		require.Empty(t, batch.Bytes)
		require.Equal(t, int64(100), after.SourceOffset, "the cursor stays for the next capture")
		require.Zero(t, after.EntryCount)
	})
	t.Run("rewritten between the read and the placement: a replay refuses", func(t *testing.T) {
		t.Parallel()
		state := fingerprintedRecording(t, pausedAt)
		atRead := CheckTranscript(&state)
		rewriteInPlace(t, state.SessionFile)
		path := filepath.Join(t.TempDir(), "raw.jsonl")
		w, err := NewRawWriter(path, "")
		require.NoError(t, err)
		read := []Entry{paused}
		require.ErrorContains(t, w.DecideEntriesFor(&state, "", read, atRead), "changed while it was read")
		require.ErrorContains(t, w.WriteEntry(&read[0]), "changed while it was read")
		require.NoError(t, w.Close())
		written, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Empty(t, written)
	})
	t.Run("rewritten before the read: placed by time", func(t *testing.T) {
		t.Parallel()
		state := fingerprintedRecording(t, pausedAt)
		rewriteInPlace(t, state.SessionFile)
		batch, _, err := commit(t, state, CheckTranscript(&state))
		require.NoError(t, err)
		require.Contains(t, string(batch.Bytes), "PAUSED", "its time is after the resume")
	})
	t.Run("intact throughout: placed by position", func(t *testing.T) {
		t.Parallel()
		state := fingerprintedRecording(t, pausedAt)
		batch, _, err := commit(t, state, CheckTranscript(&state))
		require.NoError(t, err)
		require.NotContains(t, string(batch.Bytes), "PAUSED")
	})
	t.Run("no check taken, a rewritten transcript: defers", func(t *testing.T) {
		t.Parallel()
		state := fingerprintedRecording(t, pausedAt)
		rewriteInPlace(t, state.SessionFile)
		_, after, err := commit(t, state, TranscriptCheck{})
		require.ErrorContains(t, err, "changed while it was read")
		require.Equal(t, int64(100), after.SourceOffset)
	})
	// already rewritten, its positions stay rewritten whatever happens next:
	// only the transcript pinned at the read shows a second rewrite
	rewriteAgain := func(t *testing.T, transcript string) {
		t.Helper()
		require.NoError(t, os.WriteFile(transcript, append(bytes.Repeat([]byte("y"), 20), bytes.Repeat([]byte("a"), 500)...), 0o600))
	}
	t.Run("rewritten before the read and again during it: the live batch defers", func(t *testing.T) {
		t.Parallel()
		state := fingerprintedRecording(t, pausedAt)
		rewriteInPlace(t, state.SessionFile)
		atRead := CheckTranscript(&state)
		rewriteAgain(t, state.SessionFile)
		batch, after, err := commit(t, state, atRead)
		require.ErrorContains(t, err, "changed while it was read")
		require.Empty(t, batch.Bytes)
		require.Equal(t, int64(100), after.SourceOffset, "the cursor stays for the next capture")
	})
	t.Run("rewritten before the read and again during it: a replay refuses", func(t *testing.T) {
		t.Parallel()
		state := fingerprintedRecording(t, pausedAt)
		rewriteInPlace(t, state.SessionFile)
		atRead := CheckTranscript(&state)
		rewriteAgain(t, state.SessionFile)
		path := filepath.Join(t.TempDir(), "raw.jsonl")
		w, err := NewRawWriter(path, "")
		require.NoError(t, err)
		read := []Entry{paused}
		require.ErrorContains(t, w.DecideEntriesFor(&state, "", read, atRead), "changed while it was read")
		require.NoError(t, w.Close())
	})
	t.Run("rewritten before the read, shrunk below its size during it: defers", func(t *testing.T) {
		t.Parallel()
		state := fingerprintedRecording(t, pausedAt)
		rewriteInPlace(t, state.SessionFile) // 410 bytes
		atRead := CheckTranscript(&state)
		require.NoError(t, os.Truncate(state.SessionFile, 350))
		_, after, err := commit(t, state, atRead)
		require.ErrorContains(t, err, "changed while it was read")
		require.Equal(t, int64(100), after.SourceOffset)
	})
	t.Run("appended to during the read: placed as before", func(t *testing.T) {
		t.Parallel()
		state := fingerprintedRecording(t, pausedAt)
		atRead := CheckTranscript(&state)
		f, err := os.OpenFile(state.SessionFile, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.Write(bytes.Repeat([]byte("c"), 100))
		require.NoError(t, err)
		require.NoError(t, f.Close())
		batch, _, err := commit(t, state, atRead)
		require.NoError(t, err)
		require.NotContains(t, string(batch.Bytes), "PAUSED", "by position, as before")
	})
	t.Run("no check taken, an intact transcript: placed by position", func(t *testing.T) {
		t.Parallel()
		state := fingerprintedRecording(t, pausedAt)
		batch, _, err := commit(t, state, TranscriptCheck{})
		require.NoError(t, err)
		require.NotContains(t, string(batch.Bytes), "PAUSED")
	})
}

// A pin holds while the transcript keeps the bytes it was taken on: growing is
// an append. Other bytes, or a shorter file, mean it changed; one that cannot
// be read, then or now, is an error. No transcript, or an empty one, pins
// nothing, so anything later is an append.
func TestTranscriptPin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := func(name string, content []byte) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, content, 0o600))
		return path
	}
	for name, path := range map[string]string{"no path": "", "not created": filepath.Join(dir, "missing.jsonl"), "empty": file("empty.jsonl", nil)} {
		held, err := pinTranscript(path, 0).held()
		require.NoError(t, err, name)
		require.True(t, held, name)
	}
	unreadable := filepath.Join(dir, "a-directory")
	require.NoError(t, os.Mkdir(unreadable, 0o700))
	_, err := pinTranscript(unreadable, 0).held()
	require.Error(t, err, "a transcript that cannot be read to pin")
	_, err = pinTranscript(filepath.Join(file("a-file", nil), "below"), 0).held()
	require.Error(t, err, "a transcript that cannot be looked up")

	grows := file("grows.jsonl", bytes.Repeat([]byte("a"), 100))
	pin := pinTranscript(grows, 0)
	f, err := os.OpenFile(grows, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.Write([]byte("more"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	held, err := pin.held()
	require.NoError(t, err)
	require.True(t, held, "an append")

	for name, change := range map[string]func(path string){
		"rewritten": func(path string) { require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte("b"), 100), 0o600)) },
		"shrunk":    func(path string) { require.NoError(t, os.Truncate(path, 50)) },
	} {
		path := file(name+".jsonl", bytes.Repeat([]byte("a"), 100))
		pin := pinTranscript(path, 0)
		change(path)
		held, err := pin.held()
		require.NoError(t, err, name)
		require.False(t, held, name)
	}

	replaced := file("replaced.jsonl", bytes.Repeat([]byte("a"), 100))
	pin = pinTranscript(replaced, 0)
	require.NoError(t, os.Remove(replaced))
	require.NoError(t, os.Mkdir(replaced, 0o700))
	_, err = pin.held()
	require.Error(t, err, "a transcript that cannot be read now")
}

// Unchanged checks a read that ended in nothing to commit the way a commit
// would: an untouched transcript passes, one rewritten since the check defers,
// and the caller's recorded positions are left unmarked either way.
func TestTranscriptCheckUnchanged(t *testing.T) {
	t.Parallel()
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 300), 0o600))
	stoppedAt := time.Now()
	state := &RecordingState{AdapterName: "claude-code", SessionFile: transcript, StoppedAt: &stoppedAt, FinalDrainPending: true}
	offset, mark, err := MeasureTranscript(state)
	require.NoError(t, err)
	state.StopMark = &LifecycleEvent{Action: LifecycleActionStop, At: stoppedAt, Offset: offset, Fingerprint: mark}

	atRead := CheckTranscript(state)
	require.NoError(t, atRead.Unchanged(state), "nothing changed")
	require.False(t, state.StopMark.intact, "the caller's stop position is left unmarked")
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("b"), 300), 0o600))
	require.ErrorIs(t, atRead.Unchanged(state), ErrCaptureDeferred, "rewritten since the check")
	require.True(t, CheckTranscript(nil).taken, "a check of no recording is still taken")
}

// A rewrite in place can grow the transcript and still change bytes a read
// from the cursor consumed, well before the end window: every byte from the
// cursor on is pinned, so the batch defers. Growth alone is an append.
func TestATranscriptEditedInTheReadRangeDefers(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		edit     bool
		deferred bool
	}{
		"grown":                              {false, false},
		"edited in the read range and grown": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
			require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), transcriptMarkWindow+4096), 0o600))
			state := &RecordingState{AdapterName: "codex", SessionFile: transcript, SourceOffset: 100}
			atRead := CheckTranscript(state)

			f, err := os.OpenFile(transcript, os.O_RDWR, 0)
			require.NoError(t, err)
			if tc.edit {
				_, err = f.WriteAt([]byte("b"), 150) // read from 100 on, outside the end window
				require.NoError(t, err)
			}
			info, err := f.Stat()
			require.NoError(t, err)
			_, err = f.WriteAt([]byte("grown"), info.Size())
			require.NoError(t, err)
			require.NoError(t, f.Close())

			if err := atRead.Unchanged(state); tc.deferred {
				require.ErrorIs(t, err, ErrCaptureDeferred)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// A capture drained the transcript when it read to the end, or had nothing to
// read; one that stopped short did not, and its tail is owed.
func TestHookCaptureDrained(t *testing.T) {
	t.Parallel()
	for status, drained := range map[string]bool{
		HookStatusOK: true, "no-new-entries": true, "no-entries-after-filter": true, HookStatusSpoolLost: true,
		"session-file-not-found": true, "": true,
		HookStatusDeferred: false, HookStatusUnsettled: false, "read-error": false, "append-failed": false,
		"checkpoint-failed": false, "header-write-failed": false,
		HookStatusDiscoveryFailed: false, "adapter-not-found": false, "adapter-no-incremental-reader": false,
		HookStatusNotCapturing: false,
	} {
		require.Equal(t, drained, HookCapture{Status: status}.Drained(), status)
	}
}

// A transcript that cannot be read when its pin is checked says nothing about
// whether it changed during the read: the batch defers, whatever its marks.
func TestATranscriptUnreadableAfterTheReadDefers(t *testing.T) {
	t.Parallel()
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 300), 0o600))
	state := RecordingState{AdapterName: "claude-code", SessionFile: transcript, CommandRedactionVersion: 1, SourceOffset: 100}
	atRead := CheckTranscript(&state)
	require.NoError(t, os.Remove(transcript))
	require.NoError(t, os.Mkdir(transcript, 0o700))
	raw, statePath := writeAppendFixture(t, state)
	w, err := NewRawWriter(raw, "")
	require.NoError(t, err)
	_, err = w.AppendRecordingBatch(statePath, []Entry{{Type: EntryTypeUser, Content: "turn", Timestamp: time.Now()}}, 800, atRead)
	require.ErrorIs(t, err, ErrCaptureDeferred)
	require.NoError(t, w.Close())
}

// A tail owed after a stop is drained up to the stop, never past it. Where
// the stop's position still holds, an entry whose start is known is placed by
// it, timed or not. Otherwise a turn is placed by its own time (a tie with the
// stop's second kept), and one with no time is declared as a gap, never
// written. A title is kept only when a turn read after it came before the
// stop. A state without a stop position, as an older ox wrote it, follows the
// time rule; a recording that owes no tail has no stop to place against.
func TestAnOwedTailIsPlacedAgainstItsStop(t *testing.T) {
	t.Parallel()
	stoppedAt := time.Date(2026, 12, 1, 11, 0, 0, 500_000_000, time.UTC)
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 300), 0o600))
	stopped := func() *RecordingState {
		state := &RecordingState{AdapterName: "claude-code", SessionFile: transcript, StoppedAt: &stoppedAt, FinalDrainPending: true}
		offset, mark, err := MeasureTranscript(state)
		require.NoError(t, err)
		state.StopMark = &LifecycleEvent{Action: LifecycleActionStop, At: stoppedAt, Offset: offset, Fingerprint: mark}
		require.NoError(t, checkTranscriptMarks(state, CheckTranscript(state)))
		return state
	}
	untrusted := stopped()
	untrusted.StopMark.intact = false // its transcript since rewritten
	legacy, err := ParseRecordingState(filepath.Join(t.TempDir(), ".recording.json"),
		[]byte(`{"adapter_name":"claude-code","final_drain_pending":true,"stopped_at":"2026-12-01T11:00:00.5Z"}`))
	require.NoError(t, err)
	require.Nil(t, legacy.StopMark, "an older state loads, with no stop position")
	owesNothing := stopped()
	owesNothing.FinalDrainPending = false

	turn := func(start, end int64, at time.Time) SessionEntry {
		return SessionEntry{Type: EntryTypeUser, SourceStart: start, SourceEnd: end, Timestamp: at}
	}
	titled := func(start, end int64, before time.Time) SessionEntry {
		return SessionEntry{Type: EntryTypeTitle, SourceStart: start, SourceEnd: end, window: titleWindow{before: before}}
	}
	before, after := stoppedAt.Add(-time.Minute), stoppedAt.Add(time.Minute)
	tests := []struct {
		name  string
		state *RecordingState
		entry SessionEntry
		want  Placement
	}{
		{"untimed, begun after the stop's position", stopped(), turn(300, 320, time.Time{}), OffTheRecord},
		{"untimed, begun before it", stopped(), turn(240, 250, time.Time{}), Recorded},
		{"timed after the stop, begun before its position", stopped(), turn(240, 250, after), Recorded},
		{"untimed, with no position", stopped(), turn(0, 0, time.Time{}), UnplaceableAfterStop},
		{"untimed, the stop's position moved", untrusted, turn(240, 250, time.Time{}), UnplaceableAfterStop},
		{"timed after the stop, the position moved", untrusted, turn(240, 250, after), OffTheRecord},
		{"timed before the stop, the position moved", untrusted, turn(240, 250, before), Recorded},
		{"in the stop's own whole second", untrusted, turn(0, 0, stoppedAt.Truncate(time.Second)), Recorded},
		{"no stop position: timed after", legacy, turn(240, 250, after), OffTheRecord},
		{"no stop position: timed before", legacy, turn(240, 250, before), Recorded},
		{"no stop position: untimed", legacy, turn(240, 250, time.Time{}), UnplaceableAfterStop},
		{"a title before the stop's position", stopped(), titled(240, 250, time.Time{}), Recorded},
		{"a title a later turn puts before the stop", legacy, titled(240, 250, before), Recorded},
		{"a title nothing puts before the stop", legacy, titled(240, 250, time.Time{}), OffTheRecord},
		{"a title a later turn leaves after the stop", legacy, titled(240, 250, after), OffTheRecord},
		{"owing no tail: nothing to place against", owesNothing, turn(0, 0, after), Recorded},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, Place(tt.state, tt.entry), tt.name)
	}
}

// A replay of an owed tail writes a turn it cannot show predates the stop as
// a gap line: that something was there is recorded, never what.
func TestAnUntimedTurnInAnOwedTailBecomesAGap(t *testing.T) {
	t.Parallel()
	stoppedAt := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	state := RecordingState{StoppedAt: &stoppedAt, FinalDrainPending: true}
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, "")
	require.NoError(t, err)
	require.NoError(t, w.DecideEntriesFor(&state, "", nil, CheckTranscript(&state)))
	untimed := Entry{Type: EntryTypeAssistant, Content: "PRIVATE, maybe after the stop"}
	require.NoError(t, w.WriteEntry(&untimed))
	require.NoError(t, w.Close())
	written, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, `{"reason":"unplaceable_after_stop","type":"gap"}`+"\n", string(written))
}

// A cursor pin holds while the transcript keeps the bytes that end at the
// cursor: growth past it is an append. Bytes moved before it (a replacement
// that lengthened a captured record), or a transcript now shorter than the
// cursor, mean the cursor no longer ends the captured prefix. No transcript,
// or a cursor at 0, pins nothing; one that cannot be read is an error.
func TestCursorPin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	transcript := func(name string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("{\"turn\":1}\n{\"turn\":2}\n"), 0o600))
		return path
	}
	cursor := int64(len("{\"turn\":1}\n"))
	for name, tc := range map[string]struct {
		pin    func() CursorPin
		change func(path string)
		held   bool
	}{
		"no transcript bound": {func() CursorPin { return PinCursor("", cursor) }, nil, true},
		"a cursor at 0":       {func() CursorPin { return PinCursor(transcript("zero.jsonl"), 0) }, nil, true},
		"not written yet":     {func() CursorPin { return PinCursor(filepath.Join(dir, "missing.jsonl"), cursor) }, nil, true},
		"grown past the cursor": {func() CursorPin { return PinCursor(transcript("grown.jsonl"), cursor) }, func(path string) {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.WriteString("{\"turn\":3}\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}, true},
		"a captured record lengthened": {func() CursorPin { return PinCursor(transcript("shifted.jsonl"), cursor) }, func(path string) {
			require.NoError(t, os.WriteFile(path, []byte("{\"turn\":1,\"pad\":\"x\"}\n{\"turn\":2}\n"), 0o600))
		}, false},
		"shorter than the cursor": {func() CursorPin { return PinCursor(transcript("shrunk.jsonl"), cursor) }, func(path string) {
			require.NoError(t, os.Truncate(path, cursor-1))
		}, false},
	} {
		pin := tc.pin()
		if tc.change != nil {
			tc.change(pin.pin.path)
		}
		held, err := pin.Held()
		require.NoError(t, err, name)
		require.Equal(t, tc.held, held, name)
	}
	_, err := PinCursor(dir, cursor).Held()
	require.Error(t, err, "a transcript that cannot be read to pin")
}

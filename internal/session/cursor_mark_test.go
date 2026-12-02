package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// cursorMarkTranscript writes a transcript of three 100-byte records and
// returns it with the cursor that ends the second.
func cursorMarkTranscript(t *testing.T) (path string, cursor int64) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "transcript.jsonl")
	var data strings.Builder
	for _, c := range "abc" {
		data.WriteString(strings.Repeat(string(c), 99) + "\n")
	}
	require.NoError(t, os.WriteFile(path, []byte(data.String()), 0o600))
	return path, 200
}

// pinnedState is a codex recording whose cursor was pinned on the transcript
// as it stands.
func pinnedState(t *testing.T) (*RecordingState, string) {
	t.Helper()
	path, cursor := cursorMarkTranscript(t)
	state := &RecordingState{AdapterName: "codex", SessionFile: path, SourceOffset: cursor}
	var err error
	state.CursorMark, err = NewCursorMark(state, state.SourceOffset)
	require.NoError(t, err)
	require.NotNil(t, state.CursorMark)
	return state, path
}

// The mark answers for exactly the cursor it pinned: bytes that moved before
// it (a replacement of any length), a shorter file, and a transcript that
// cannot be read each get their own answer, and a mark that no longer
// describes the cursor checks nothing.
func TestCheckCursor(t *testing.T) {
	replaceWith := func(t *testing.T, path, data string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	}
	for name, tc := range map[string]struct {
		change func(t *testing.T, s *RecordingState, path string)
		want   CursorCheck
		err    bool
	}{
		"untouched": {func(*testing.T, *RecordingState, string) {}, CursorHeld, false},
		"grown by an append": {func(t *testing.T, _ *RecordingState, path string) {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.WriteString("more\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}, CursorHeld, false},
		"first record lengthened, file longer": {func(t *testing.T, _ *RecordingState, path string) {
			replaceWith(t, path, strings.Repeat("a", 250)+"\n"+strings.Repeat("b", 99)+"\n"+strings.Repeat("c", 99)+"\n")
		}, CursorMoved, false},
		"same length, other bytes": {func(t *testing.T, _ *RecordingState, path string) {
			replaceWith(t, path, strings.Repeat("z", 99)+"\n"+strings.Repeat("b", 99)+"\n"+strings.Repeat("c", 99)+"\n")
		}, CursorMoved, false},
		"shorter than the cursor": {func(t *testing.T, _ *RecordingState, path string) {
			replaceWith(t, path, "short\n")
		}, CursorMoved, false},
		"unreadable": {func(t *testing.T, _ *RecordingState, path string) {
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Mkdir(path, 0o700)) // opens, cannot be read
		}, CursorUnreadable, true},
		"gone": {func(t *testing.T, _ *RecordingState, path string) {
			require.NoError(t, os.Remove(path))
		}, CursorUnreadable, true},
		"cursor moved on without a new mark": {func(_ *testing.T, s *RecordingState, _ string) { s.SourceOffset = 100 }, CursorUnpinned, false},
		"another transcript epoch":           {func(_ *testing.T, s *RecordingState, _ string) { s.TranscriptEpoch++ }, CursorUnpinned, false},
		"no mark (an older recording)":       {func(_ *testing.T, s *RecordingState, _ string) { s.CursorMark = nil }, CursorUnpinned, false},
	} {
		t.Run(name, func(t *testing.T) {
			state, path := pinnedState(t)
			tc.change(t, state, path)
			got, err := state.CheckCursor()
			require.Equal(t, tc.want, got)
			if tc.err {
				require.ErrorIs(t, err, ErrCaptureDeferred, "retried, never read from the cursor")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// A cursor is pinned only where it is a byte offset into a transcript there
// is: nothing for an adapter that counts rows or messages, for Cursor, with no
// transcript bound, or at the start; a transcript that cannot be read to pin
// defers the capture instead of committing a cursor nothing can check.
func TestNewCursorMark(t *testing.T) {
	path, cursor := cursorMarkTranscript(t)
	for name, tc := range map[string]struct {
		state  RecordingState
		offset int64
		pinned bool
		err    bool
	}{
		"a byte-cursor adapter":      {RecordingState{AdapterName: "claude-code", SessionFile: path}, cursor, true, false},
		"an alias of one":            {RecordingState{AdapterName: "claude", SessionFile: path}, cursor, true, false},
		"opencode counts rows":       {RecordingState{AdapterName: "opencode", SessionFile: path}, cursor, false, false},
		"gemini counts messages":     {RecordingState{AdapterName: "gemini", SessionFile: path}, cursor, false, false},
		"cursor pins its own prefix": {RecordingState{AdapterName: "cursor", SessionFile: path}, cursor, false, false},
		"no transcript bound":        {RecordingState{AdapterName: "codex"}, cursor, false, false},
		"cursor at the start":        {RecordingState{AdapterName: "codex", SessionFile: path}, 0, false, false},
		"cannot be read":             {RecordingState{AdapterName: "codex", SessionFile: path + ".gone"}, cursor, false, true},
		"shorter than the cursor":    {RecordingState{AdapterName: "codex", SessionFile: path}, cursor + 1000, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			tc.state.TranscriptEpoch = 3
			mark, err := NewCursorMark(&tc.state, tc.offset)
			if tc.err {
				require.ErrorIs(t, err, ErrCaptureDeferred)
				require.Nil(t, mark)
				return
			}
			require.NoError(t, err)
			if !tc.pinned {
				require.Nil(t, mark)
				return
			}
			require.Equal(t, tc.offset, mark.Offset)
			require.Equal(t, 3, mark.Epoch, "the cursor's epoch rule")
			require.Equal(t, int64(0), mark.Fingerprint.From)
		})
	}
}

// The window is the same one every other position uses: a cursor deeper than
// it pins only the bytes just before it.
func TestNewCursorMarkPinsTheWindowBeforeALargeCursor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.jsonl")
	size := int64(transcriptMarkWindow*2 + 10)
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("x", int(size))), 0o600))
	state := &RecordingState{AdapterName: "codex", SessionFile: path}
	mark, err := NewCursorMark(state, size)
	require.NoError(t, err)
	require.Equal(t, size-transcriptMarkWindow, mark.Fingerprint.From)
}

// A recording written before marks existed loads without one, and checks
// nothing; one written with a mark gets it back.
func TestCursorMarkIsATolerantReader(t *testing.T) {
	legacy := `{"agent_id":"OxLegacy","adapter_name":"codex","session_file":"/x","source_offset":200}`
	var state RecordingState
	require.NoError(t, json.Unmarshal([]byte(legacy), &state))
	require.Nil(t, state.CursorMark)
	check, err := state.CheckCursor()
	require.NoError(t, err)
	require.Equal(t, CursorUnpinned, check)

	pinned, _ := pinnedState(t)
	data, err := json.Marshal(pinned)
	require.NoError(t, err)
	var back RecordingState
	require.NoError(t, json.Unmarshal(data, &back))
	require.Equal(t, pinned.CursorMark, back.CursorMark)
	plain, err := json.Marshal(&RecordingState{})
	require.NoError(t, err)
	require.NotContains(t, string(plain), "cursor_mark", "omitted when there is none")
}

// What stops a reader from using the cursor, and the reason it logs: a moved
// or shorter transcript under a mark is cursor_moved; with no mark only a
// shorter regular file is a stale cursor, as before marks existed.
func TestStaleCursorReason(t *testing.T) {
	state, path := pinnedState(t)
	check, err := state.CheckCursor()
	require.NoError(t, err)
	require.Equal(t, "", state.StaleCursorReason(check, state.SourceOffset), "held")

	require.Equal(t, ReasonCursorMoved, state.StaleCursorReason(CursorMoved, state.SourceOffset))

	state.CursorMark = nil
	require.Equal(t, "", state.StaleCursorReason(CursorUnpinned, state.SourceOffset), "long enough, and nothing to say it moved")
	require.NoError(t, os.WriteFile(path, []byte("short\n"), 0o600))
	require.Equal(t, ReasonCursorBeyondSource, state.StaleCursorReason(CursorUnpinned, state.SourceOffset))
	require.Equal(t, "", state.StaleCursorReason(CursorUnreadable, state.SourceOffset), "an unreadable one is an error for the caller, never a reason")

	require.NoError(t, os.Remove(path))
	require.False(t, state.CursorBeyondSource(state.SourceOffset), "a missing file is not a shorter one")
}

// The pin a stop rechecks is the persisted mark's: held while the transcript
// holds the bytes, broken once they move, and empty when no mark applies.
func TestPersistedCursorPin(t *testing.T) {
	state, path := pinnedState(t)
	held, err := state.PersistedCursorPin().Held()
	require.NoError(t, err)
	require.True(t, held)

	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("q", 300)), 0o600))
	held, err = state.PersistedCursorPin().Held()
	require.NoError(t, err)
	require.False(t, held, "bytes moved before the cursor")

	state.CursorMark = nil
	held, err = state.PersistedCursorPin().Held()
	require.NoError(t, err)
	require.True(t, held, "nothing pinned, nothing to break")
}

// Every capture batch that moves the cursor pins it in the same commit, with
// the epoch the cursor is read in (a reconciled read moves it), and a batch
// that cannot pin its cursor commits nothing.
func TestAppendRecordingBatchPinsTheCursor(t *testing.T) {
	path, cursor := cursorMarkTranscript(t)
	dir := t.TempDir()
	statePath := filepath.Join(dir, ".recording.json")
	state := RecordingState{AgentID: "OxPin", AdapterName: "codex", SessionFile: path, SessionPath: dir, CommandRedactionVersion: 1}
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(statePath, data, 0o600))
	raw := filepath.Join(dir, "raw.jsonl")
	require.NoError(t, os.WriteFile(raw, []byte(`{"type":"header"}`+"\n"), 0o600))

	writeTitleBatch(t, raw, statePath, "", cursor, Entry{Type: SessionEntryTypeUser, Content: "hello"})
	stored, err := ReadRecordingStateFile(dir)
	require.NoError(t, err)
	require.Equal(t, cursor, stored.SourceOffset)
	require.NotNil(t, stored.CursorMark)
	require.Equal(t, cursor, stored.CursorMark.Offset)
	held, err := stored.CheckCursor()
	require.NoError(t, err)
	require.Equal(t, CursorHeld, held)

	// a transcript gone by the commit: nothing commits, the cursor stays
	require.NoError(t, os.Remove(path))
	w, err := NewRawWriter(raw, "")
	require.NoError(t, err)
	defer w.Close()
	_, err = w.AppendRecordingBatch(statePath, []Entry{{Type: SessionEntryTypeUser, Content: "again"}}, cursor+100, TranscriptCheck{})
	require.ErrorIs(t, err, ErrCaptureDeferred)
	after, err := ReadRecordingStateFile(dir)
	require.NoError(t, err)
	require.Equal(t, cursor, after.SourceOffset, "the cursor did not move")
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/require"
)

// replacingClaudeAdapter reads the transcript, then, on its first n reads,
// replaces it at the same path (a new file, as an editor's atomic save makes)
// holding what change makes of its bytes.
type replacingClaudeAdapter struct {
	testClaudeCodeAdapter
	n      int
	change func(data []byte) []byte
	reads  int
}

func (a *replacingClaudeAdapter) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	entries, next, err := a.testClaudeCodeAdapter.ReadFromOffset(path, offset)
	a.reads++
	if a.reads <= a.n {
		data, readErr := os.ReadFile(path)
		if readErr == nil {
			tmp := path + ".replacement"
			if os.WriteFile(tmp, a.change(data), 0o644) == nil {
				_ = os.Rename(tmp, path)
			}
		}
	}
	return entries, next, err
}

// finalDrainWithAReplacement records a Claude session whose final drain owes
// one turn, and runs the stop's final drain through adapter.
func finalDrainWithAReplacement(t *testing.T, adapter *replacingClaudeAdapter) (string, error) {
	t.Helper()
	repo, agentID, source := setupHandleAfterToolTest(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	at := state.StartedAt.Add(time.Second)
	appendClaudeEntries(t, source, at,
		`{"type":"user","timestamp":"`+at.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"the owed turn"}}`)
	adapters.Unregister("claude-code")
	adapters.Register(adapter)
	state, err = session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	raw := filepath.Join(state.SessionPath, "raw.jsonl")
	_, err = finalizeIncrementalSession(repo, state, raw, adapter, &agentSessionResult{})
	data, readErr := os.ReadFile(raw)
	require.NoError(t, readErr)
	return string(data), err
}

// A transcript replaced at the same path while the final drain read it, still
// owned and the same session, is not the file that attempt checked: the drain
// reads it again, against its own new baseline, and commits.
func TestFinalDrainReadsAgainAfterASameSessionReplacement(t *testing.T) {
	adapter := &replacingClaudeAdapter{n: 1, change: func(data []byte) []byte { return data }}
	raw, err := finalDrainWithAReplacement(t, adapter)
	require.NoError(t, err)
	require.Equal(t, 2, adapter.reads, "read again once")
	require.Contains(t, raw, "the owed turn")
}

// A replacement that fails the ownership check (its turns belong to another
// conversation) is never read again as if it were the same session: the stop
// fails, and nothing from it is imported.
func TestFinalDrainFailsOnAReplacementFromAnotherRepository(t *testing.T) {
	adapter := &replacingClaudeAdapter{n: 1, change: func(data []byte) []byte {
		lines := strings.SplitAfterN(string(data), "\n", 2)
		return []byte(lines[0] + strings.ReplaceAll(lines[1], `"sessionId":"session"`, `"sessionId":"another-conversation"`))
	}}
	raw, err := finalDrainWithAReplacement(t, adapter)
	require.Error(t, err)
	require.False(t, errors.Is(err, session.ErrCaptureDeferred), "not a retry: %v", err)
	require.ErrorIs(t, err, claudesource.ErrUntrustedSource)
	require.Equal(t, 1, adapter.reads)
	require.NotContains(t, raw, "the owed turn")
}

// rewindingClaudeAdapter reads as the native tail reader does: a cursor that
// does not end a record is taken as stale, and read from the start.
type rewindingClaudeAdapter struct {
	replacingClaudeAdapter
}

func (a *rewindingClaudeAdapter) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	if data, err := os.ReadFile(path); err == nil && offset > 0 && (offset > int64(len(data)) || data[offset-1] != '\n') {
		offset = 0
	}
	return a.replacingClaudeAdapter.ReadFromOffset(path, offset)
}

// padCaptured lengthens every captured turn's record, keeping each turn: an
// atomic replacement that shifts the records behind the capture cursor.
func padCaptured(t *testing.T) func([]byte) []byte {
	return func(data []byte) []byte {
		lines := strings.SplitAfter(string(data), "\n")
		for i, line := range lines {
			if !strings.Contains(line, "captured turn") {
				continue
			}
			var record map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &record))
			record["padding"] = strings.Repeat("x", 250)
			padded, err := json.Marshal(record)
			require.NoError(t, err)
			lines[i] = string(padded) + "\n"
		}
		return []byte(strings.Join(lines, ""))
	}
}

// A replacement during the stop's final drain can keep the session and its
// turns and still shift every record behind the capture cursor, so the cursor
// lands inside one. Read from there, the reader starts over and the drain
// would append captured turns again. The drain checks the cursor still ends
// the captured prefix before every retry: it moved, so the stop defers with
// the recording as it was, and nothing captured is written twice.
func TestFinalDrainDefersWhenAReplacementShiftsTheCapturedPrefix(t *testing.T) {
	for name, captured := range map[string]int{"the first captured record lengthened": 1, "both captured turns shifted past the cursor": 2} {
		t.Run(name, func(t *testing.T) {
			repo, agentID, source := setupHandleAfterToolTest(t)
			state, err := session.LoadRecordingStateForAgent(repo, agentID)
			require.NoError(t, err)
			at := state.StartedAt.Add(time.Second)
			var turns []string
			for i := 1; i <= captured; i++ {
				turns = append(turns, `{"type":"user","timestamp":"`+at.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"captured turn `+strconv.Itoa(i)+`"}}`)
			}
			appendClaudeEntries(t, source, at, turns...)
			capture, err := session.CaptureHookEntries(t.Context(), repo, agentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
			require.NoError(t, err)
			require.Equal(t, session.HookStatusOK, capture.Status)
			appendClaudeEntries(t, source, at,
				`{"type":"user","timestamp":"`+at.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"the owed turn"}}`)
			state, err = session.LoadRecordingStateForAgent(repo, agentID)
			require.NoError(t, err)
			cursor := state.SourceOffset
			require.Positive(t, cursor)
			replaced := padCaptured(t)(mustRead(t, source))
			require.NotEqual(t, byte('\n'), replaced[cursor-1], "precondition: the cursor lands inside a record of the replacement")

			adapter := &rewindingClaudeAdapter{replacingClaudeAdapter{n: 1, change: padCaptured(t)}}
			adapters.Unregister("claude-code")
			adapters.Register(adapter)
			raw := filepath.Join(state.SessionPath, "raw.jsonl")
			_, err = finalizeIncrementalSession(repo, state, raw, adapter, &agentSessionResult{})

			require.ErrorIs(t, err, session.ErrCaptureDeferred)
			written := string(mustRead(t, raw))
			for i := 1; i <= captured; i++ {
				require.Equal(t, 1, strings.Count(written, "captured turn "+strconv.Itoa(i)), "captured once, never replayed")
			}
			require.NotContains(t, written, "the owed turn", "nothing read past a moved cursor")
			kept, err := session.LoadRecordingStateForAgent(repo, agentID)
			require.NoError(t, err)
			require.Equal(t, cursor, kept.SourceOffset, "the recording stays as it was")
		})
	}
}

// A Claude transcript compacted below the capture cursor before the stop
// began (the cursor at about 200 KB, the file now about 40 KB of older turns)
// names no place to read from. The stop reads it whole instead and reconciles
// it against the capture: turns no newer than the newest captured one are not
// written again, so the stop finishes and publishes the captured recording;
// a turn written after the capture is appended, exactly once.
func TestFinalDrainReconcilesATranscriptCompactedBelowTheCursor(t *testing.T) {
	for name, withNewTurn := range map[string]bool{"older turns only": false, "and one turn after the capture": true} {
		t.Run(name, func(t *testing.T) {
			repo, agentID, source := setupHandleAfterToolTest(t)
			state, err := session.LoadRecordingStateForAgent(repo, agentID)
			require.NoError(t, err)
			at := state.StartedAt.Add(time.Second)
			turn := func(text string, when time.Time) string {
				return `{"type":"user","timestamp":"` + when.Format(time.RFC3339Nano) + `","message":{"role":"user","content":"` + text + `"}}`
			}
			var captured []string // about 200 KB, in records a reader takes whole
			for i := 0; i < 5; i++ {
				// each turn later than the one before: the compacted copy, at the
				// first turn's time, is then older than the newest captured turn
				// rather than tied with it (a tie is matched by content)
				captured = append(captured, turn("the captured turn "+strconv.Itoa(i)+" "+strings.Repeat("x", 40<<10), at.Add(time.Duration(i)*time.Second)))
			}
			appendClaudeEntries(t, source, at, captured...)
			capture, err := session.CaptureHookEntries(t.Context(), repo, agentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
			require.NoError(t, err)
			require.Equal(t, session.HookStatusOK, capture.Status)

			// compacted: the header and older turns, far shorter than the cursor
			header := strings.SplitAfterN(string(mustRead(t, source)), "\n", 2)[0]
			require.NoError(t, os.WriteFile(source, []byte(header), 0o644))
			appendClaudeEntries(t, source, at,
				turn("an older turn "+strings.Repeat("y", 20<<10), state.StartedAt.Add(-time.Hour)),
				turn("the captured turn, compacted "+strings.Repeat("z", 20<<10), at))
			if withNewTurn {
				appendClaudeEntries(t, source, at, turn("the turn after the capture", at.Add(time.Minute)))
			}
			state, err = session.LoadRecordingStateForAgent(repo, agentID)
			require.NoError(t, err)
			info, err := os.Stat(source)
			require.NoError(t, err)
			require.Less(t, info.Size(), state.SourceOffset, "precondition: the cursor is past the compacted transcript")

			adapter := &rewindingClaudeAdapter{}
			adapters.Unregister("claude-code")
			adapters.Register(adapter)
			raw := filepath.Join(state.SessionPath, "raw.jsonl")
			_, err = finalizeIncrementalSession(repo, state, raw, adapter, &agentSessionResult{})
			require.NoError(t, err, "the stop finishes")

			written := string(mustRead(t, raw))
			for i := 0; i < 5; i++ {
				require.Equal(t, 1, strings.Count(written, "the captured turn "+strconv.Itoa(i)+" "), "captured once, never replayed")
			}
			require.NotContains(t, written, "an older turn")
			require.NotContains(t, written, "the captured turn, compacted")
			if withNewTurn {
				require.Equal(t, 1, strings.Count(written, "the turn after the capture"))
			} else {
				require.NotContains(t, written, "the turn after the capture")
			}
		})
	}
}

// A transcript compacted below the cursor is read whole and its positions are
// rebased, so the pause's fingerprinted positions, taken in the transcript
// before it, vouch for nothing in it. A title written during the pause that
// the compaction moved first, stamped with the time of a turn written after
// the resume, is held: only its neighbors could prove it, and none does. A
// title that a turn written after the resume precedes is still shared.
func TestFinalDrainHoldsAPausedTitleACompactionMovedFirst(t *testing.T) {
	for name, shared := range map[string]bool{"a paused title moved first": false, "a title after a post-resume turn": true} {
		t.Run(name, func(t *testing.T) {
			adapter := &endDrainAdapter{name: "compacted-title-" + strconv.FormatBool(shared)}
			projectRoot, state, transcript, _ := endDrainRecording(t, adapter)
			require.NoError(t, session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *session.RecordingState) {
				s.SourceOffset = 100_000 // past the transcript once it is compacted
			}))
			require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("c"), 60), 0o600))
			state, err := session.ReadRecordingStateFile(state.SessionPath)
			require.NoError(t, err)
			afterResume := state.Lifecycle[1].At.Add(time.Minute)
			at := func(n int64) *int64 { return &n }
			if shared {
				adapter.entries = []adapters.RawEntry{
					{Timestamp: afterResume, Role: adapterprotocol.RoleUser, Content: "the first turn after the resume", Start: at(0), End: 20},
					{Timestamp: afterResume, Role: adapterprotocol.RoleTitle, Content: "SHARED title", Start: at(20), End: 40},
					{Timestamp: afterResume.Add(time.Second), Role: adapterprotocol.RoleUser, Content: "the next turn", Start: at(40), End: 60},
				}
			} else {
				adapter.entries = []adapters.RawEntry{
					{Timestamp: afterResume, Role: adapterprotocol.RoleTitle, Content: "PAUSED title", Start: at(0), End: 20},
					{Timestamp: afterResume, Role: adapterprotocol.RoleUser, Content: "the first turn after the resume", Start: at(20), End: 40},
				}
			}
			adapter.offset = 60

			raw := filepath.Join(state.SessionPath, "raw.jsonl")
			_, err = finalizeIncrementalSession(projectRoot, state, raw, adapter, &agentSessionResult{})
			require.NoError(t, err)
			written := string(mustRead(t, raw))
			require.Contains(t, written, "the first turn after the resume")
			if shared {
				require.Contains(t, written, "SHARED title")
			} else {
				require.NotContains(t, written, "PAUSED title")
			}
		})
	}
}

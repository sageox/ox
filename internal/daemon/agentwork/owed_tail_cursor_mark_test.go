package agentwork

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/require"
)

// pinnedOwedTail is owedTailRecording with timed captured turns and the
// cursor pinned to the native transcript's bytes, as the capture that moved
// it commits. It returns what the tests need to replace the transcript.
func pinnedOwedTail(t *testing.T, adapter *tailAdapter) (ledgerPath, recPath, rawPath, transcript string, at func(int) time.Time) {
	t.Helper()
	return pinnedOwedTailFor(t, "codex", adapter)
}

// pinnedOwedTailFor is pinnedOwedTail for any adapter's recording.
func pinnedOwedTailFor(t *testing.T, adapterName string, adapter *tailAdapter) (ledgerPath, recPath, rawPath, transcript string, at func(int) time.Time) {
	t.Helper()
	ledgerPath, recPath, rawPath, transcript = owedTailRecording(t, adapterName, adapter, false)
	state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)
	at = func(i int) time.Time { return state.StartedAt.Add(time.Duration(i) * time.Minute) }
	var raw bytes.Buffer
	raw.WriteString(`{"_meta":{"agent_type":"` + adapterName + `"}}` + "\n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&raw, "{\"type\":\"user\",\"content\":\"turn %d\",\"seq\":%d,\"ts\":%q}\n", i, i-1, at(i).Format(time.RFC3339Nano))
	}
	require.NoError(t, os.WriteFile(rawPath, raw.Bytes(), 0o600))
	state.CursorMark, err = session.NewCursorMark(state, state.SourceOffset)
	require.NoError(t, err)
	require.NotNil(t, state.CursorMark)
	writeRecordingState(t, recPath, *state)
	return ledgerPath, recPath, rawPath, transcript, at
}

// wholeTranscript is what a reader returns for the replaced transcript read
// from its start: every turn, each at its own time.
func wholeTranscript(adapter *tailAdapter, at func(int) time.Time, next int64) {
	adapter.want, adapter.next = 0, next
	adapter.entries = nil
	for i := 1; i <= 6; i++ {
		adapter.entries = append(adapter.entries, adapters.RawEntry{Timestamp: at(i), Role: adapterprotocol.RoleUser, Content: fmt.Sprintf("turn %d", i)})
	}
}

// A transcript replaced under an owed tail's cursor, with the first record
// lengthened and the unread turn kept, moves the bytes before the cursor
// while the file stays the same length or longer, so the cursor lands in the
// middle of a record. Read from there a reader starts over and replays every
// captured turn. The cursor's fingerprint no longer matches: recovery reads
// the transcript whole and imports only the turn after the newest captured
// one, once, and never reads from the cursor. A file shorter than a pinned
// cursor takes the same road.
func TestRecoveryReconcilesATranscriptReplacedUnderItsCursor(t *testing.T) {
	for name, replace := range map[string]func(t *testing.T, transcript string) int64{
		"the first record lengthened": func(t *testing.T, transcript string) int64 {
			data := mustReadFile(t, transcript)
			longer := strings.Replace(string(data), `"content":"turn 1"`, `"content":"turn 1","padding":"`+strings.Repeat("x", 250)+`"`, 1)
			require.NoError(t, os.WriteFile(transcript, []byte(longer), 0o600))
			return int64(len(longer))
		},
		"the file shorter than the cursor": func(t *testing.T, transcript string) int64 {
			data := mustReadFile(t, transcript)
			lines := strings.SplitAfterN(string(data), "\n", 2)
			compacted := lines[0] + "{\"compacted\":true}\n"
			require.NoError(t, os.WriteFile(transcript, []byte(compacted), 0o600))
			return int64(len(compacted))
		},
	} {
		t.Run(name, func(t *testing.T) {
			adapter := &tailAdapter{}
			ledgerPath, recPath, rawPath, transcript, at := pinnedOwedTail(t, adapter)
			next := replace(t, transcript)
			wholeTranscript(adapter, at, next)

			NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

			require.Equal(t, []int64{0}, adapter.readAt(), "read whole, never from the cursor")
			require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "turn 6"}, capturedTurns(t, rawPath),
				"each captured turn once, the unread turn once")
			require.NoFileExists(t, recPath, "cleared once reconciled")
		})
	}
}

// A moved cursor is checked for any recovery that reads from one, not only a
// stop that owes its tail: a recording a dead daemon was tailing is
// reconciled the same way, where a cursor merely past a shorter file is only
// reconciled for a stop that owes its tail, as it was before fingerprints.
func TestRecoveryChecksTheCursorOfATailedRecording(t *testing.T) {
	tail := func(t *testing.T, adapter *tailAdapter, withMark bool) (ledgerPath, recPath, rawPath, transcript string, at func(int) time.Time) {
		ledgerPath, recPath, rawPath, transcript, at = pinnedOwedTail(t, adapter)
		// a tailed transcript lives under the adapter's own root
		home, err := os.UserHomeDir()
		require.NoError(t, err)
		root := filepath.Join(home, ".codex", "sessions")
		require.NoError(t, os.MkdirAll(root, 0o755))
		moved := filepath.Join(root, filepath.Base(transcript))
		require.NoError(t, os.Rename(transcript, moved))
		state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
		require.NoError(t, err)
		state.SessionFile, state.WatchMode, state.FinalDrainPending, state.StoppedAt = moved, "tail", false, nil
		if withMark {
			state.CursorMark, err = session.NewCursorMark(state, state.SourceOffset)
			require.NoError(t, err)
		} else {
			state.CursorMark = nil
		}
		writeRecordingState(t, recPath, *state)
		return ledgerPath, recPath, rawPath, moved, at
	}
	t.Run("the bytes before the cursor moved", func(t *testing.T) {
		adapter := &tailAdapter{}
		ledgerPath, recPath, rawPath, transcript, at := tail(t, adapter, true)
		data := mustReadFile(t, transcript)
		require.NoError(t, os.WriteFile(transcript, append([]byte(strings.Repeat(" ", 300)), data...), 0o600))
		wholeTranscript(adapter, at, int64(len(data)+300))

		NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

		require.Equal(t, []int64{0}, adapter.readAt())
		require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "turn 6"}, capturedTurns(t, rawPath))
		require.NoFileExists(t, recPath)
	})
	t.Run("a shorter file with no mark is read from the cursor as before", func(t *testing.T) {
		adapter := &tailAdapter{}
		ledgerPath, _, _, transcript, _ := tail(t, adapter, false)
		data := mustReadFile(t, transcript)
		lines := strings.SplitAfterN(string(data), "\n", 2)
		require.NoError(t, os.WriteFile(transcript, []byte(lines[0]+"{\"compacted\":true}\n"), 0o600))
		cursor := adapter.want

		NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

		require.Equal(t, []int64{cursor}, adapter.readAt(), "only a stop that owes its tail reconciles by size alone")
	})
}

// With the fingerprint matching, recovery reads from the cursor as it always
// has.
func TestRecoveryReadsFromTheCursorWhileTheFingerprintMatches(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, _, _ := pinnedOwedTail(t, adapter)
	cursor := adapter.want

	NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

	require.Equal(t, []int64{cursor}, adapter.readAt())
	require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "turn 6, the owed tail"}, capturedTurns(t, rawPath))
	require.NoFileExists(t, recPath)
}

// A transcript that cannot be read to check the cursor against says nothing
// about whether it moved: recovery reads nothing from it, writes nothing, and
// keeps the marker for a later pass.
func TestRecoveryKeepsTheMarkerWhenTheCursorCannotBeChecked(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, transcript, _ := pinnedOwedTail(t, adapter)
	before := mustReadFile(t, rawPath)
	require.NoError(t, os.Remove(transcript))
	require.NoError(t, os.Mkdir(transcript, 0o700)) // opens, cannot be read

	NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

	require.Empty(t, adapter.readAt(), "never read from the cursor")
	require.Equal(t, before, mustReadFile(t, rawPath), "the captured turns stand")
	require.FileExists(t, recPath, "the marker stays for a later pass")
}

// The tail watcher's poll and catch-up commit each batch through appendBatch:
// the cursor it moves is pinned in the same commit.
func TestWatcherBatchPinsTheCursor(t *testing.T) {
	transcript := filepath.Join(t.TempDir(), "rollout.jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte(strings.Repeat("a", 99)+"\n"+strings.Repeat("b", 99)+"\n"), 0o600))
	dir, _, rw := newAppendFixture(t, session.RecordingState{AgentID: "OxWatch", AdapterName: "codex", SessionFile: transcript})
	m := newTestWatcherManager(t)
	aw := &activeWatcher{cachePath: dir, sessionName: "s"}

	require.NoError(t, m.appendBatch(aw, rw, []session.Entry{{Type: session.EntryTypeUser, Content: "hello"}}, 200, session.TranscriptCheck{}))

	state, err := session.ReadRecordingStateFile(dir)
	require.NoError(t, err)
	require.Equal(t, int64(200), state.SourceOffset)
	require.NotNil(t, state.CursorMark)
	require.Equal(t, int64(200), state.CursorMark.Offset)
	check, err := state.CheckCursor()
	require.NoError(t, err)
	require.Equal(t, session.CursorHeld, check)
}

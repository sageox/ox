package agentwork

import (
	"bytes"
	"encoding/json"
	"errors"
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

const owedTailNativeID = "6f1d2c3b-4a5e-4f60-8b7a-9c0d1e2f3a4b"

// owedTailRecording is a hook-mode recording through adapter (registered in
// place of adapterName) that a hook stopped (StoppedAt persisted) while its
// final drain was still owed: five turns captured in raw.jsonl, a sixth in the
// native transcript past the persisted cursor, which the adapter returns when
// read there. Returns the ledger, marker, raw paths and the native transcript.
func owedTailRecording(t *testing.T, adapterName string, adapter *tailAdapter, foreign bool) (ledgerPath, recPath, rawPath, transcript string) {
	t.Helper()
	original, _ := adapters.GetAdapter(adapterName)
	adapter.Adapter = original
	if original != nil {
		adapters.Unregister(adapterName)
	}
	adapters.Register(&namedTailAdapter{tailAdapter: adapter, name: adapterName})
	t.Cleanup(func() {
		adapters.Unregister(adapterName)
		if original != nil {
			adapters.Register(original)
		}
	})
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	ledgerPath = t.TempDir()
	sessionDir := filepath.Join(ledgerPath, ".sageox", "cache", "sessions", "2026-12-01T10-00-person-OxOwedTail")
	require.NoError(t, os.MkdirAll(sessionDir, 0o700))

	startedAt := time.Now().Add(-time.Hour).UTC()
	stoppedAt := startedAt.Add(30 * time.Minute)
	transcript = filepath.Join(t.TempDir(), owedTailNativeID+".jsonl")
	var native bytes.Buffer
	if adapterName == "codex" {
		fmt.Fprintf(&native, "{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"cwd\":%q}}\n", owedTailNativeID, project)
	}
	cursor := int64(0)
	for i := 1; i <= 6; i++ {
		id := owedTailNativeID
		if foreign && i == 6 {
			// a turn of another conversation; a cd out of the repo would be this
			// session's own turn, and captured
			id = "another-conversation"
		}
		fmt.Fprintf(&native, "{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q,\"message\":{\"role\":\"user\",\"content\":\"turn %d\"}}\n",
			id, project, startedAt.Add(time.Duration(i)*time.Minute).Format(time.RFC3339Nano), i)
		if i == 5 {
			cursor = int64(native.Len())
		}
	}
	require.NoError(t, os.WriteFile(transcript, native.Bytes(), 0o600))
	sixth := int64(native.Len())
	adapter.entries = []adapters.RawEntry{{
		Timestamp: startedAt.Add(6 * time.Minute), Role: adapterprotocol.RoleUser, Content: "turn 6, the owed tail",
		Start: startAt(cursor), End: sixth,
	}}
	adapter.want, adapter.next = cursor, sixth

	recPath, rawPath = filepath.Join(sessionDir, recordingMarker), filepath.Join(sessionDir, artifactRaw)
	writeRecordingState(t, recPath, session.RecordingState{
		AgentID: "OxOwedTail", AgentSessionID: owedTailNativeID, AdapterName: adapterName, WatchMode: "hook",
		WorkspacePath: project, SessionFile: transcript, SessionPath: sessionDir, ParentPID: 99999999,
		StartedAt: startedAt, SourceOffset: cursor, EntryCount: 5, CommandRedactionVersion: 1,
		StoppedAt: &stoppedAt, FinalDrainPending: true,
	})
	var raw bytes.Buffer
	raw.WriteString(`{"_meta":{"agent_type":"` + adapterName + `"}}` + "\n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&raw, "{\"type\":\"user\",\"content\":\"turn %d\",\"seq\":%d}\n", i, i-1)
	}
	require.NoError(t, os.WriteFile(rawPath, raw.Bytes(), 0o600))
	return ledgerPath, recPath, rawPath, transcript
}

// namedTailAdapter registers a tailAdapter under any adapter's name.
type namedTailAdapter struct {
	*tailAdapter
	name string
}

func (a *namedTailAdapter) Name() string { return a.name }

func capturedTurns(t *testing.T, rawPath string) []string {
	t.Helper()
	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	var turns []string
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var entry struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		}
		require.NoError(t, json.Unmarshal(line, &entry))
		if entry.Type == "user" {
			turns = append(turns, entry.Content)
		}
	}
	return turns
}

// A hook-mode recording that stopped owing its final drain is recovered by the
// daemon's sweep: it reads the native tail from the persisted cursor, appends
// it after the five captured turns, and only then clears the marker. Neither
// shortcut that finalizes a captured hook file as it is may take it.
func TestTheSweepDrainsAnOwedTailBeforeClearingTheMarker(t *testing.T) {
	for _, adapterName := range []string{"claude-code", "codex"} {
		t.Run(adapterName, func(t *testing.T) {
			adapter := &tailAdapter{}
			ledgerPath, recPath, rawPath, _ := owedTailRecording(t, adapterName, adapter, false)

			NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

			require.Equal(t, []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5", "turn 6, the owed tail"}, capturedTurns(t, rawPath),
				"the captured turns stand, the owed tail after them")
			require.Equal(t, []int64{adapter.want}, adapter.readAt(), "read from the persisted cursor")
			require.NoFileExists(t, recPath, "cleared once the tail is in")
		})
	}
}

// A Claude transcript whose owed tail fails its ownership check (a turn of
// another conversation) is never imported: the sweep keeps the marker, and the
// captured turns stand as they were.
func TestTheSweepKeepsTheMarkerWhenTheOwedTailFailsItsSourceCheck(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, _ := owedTailRecording(t, "claude-code", adapter, true)

	NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)

	require.FileExists(t, recPath, "the marker stays")
	turns := capturedTurns(t, rawPath)
	require.Len(t, turns, 5)
	require.NotContains(t, strings.Join(turns, "\n"), "owed tail")
}

// The sweep's first pass finds the transcript changing as it reads the owed
// tail: it imports nothing and keeps the marker. Its next pass reads it
// settled, imports the tail, and then clears the marker.
func TestTheSweepRetriesAnOwedTailUntilItReadsSettled(t *testing.T) {
	reads := 0
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, transcript := owedTailRecording(t, "codex", adapter, false)
	adapter.during = func(string) {
		reads++
		if reads == 1 {
			data, err := os.ReadFile(transcript)
			require.NoError(t, err)
			lines := strings.SplitAfterN(string(data), "\n", 2)
			rewritten := lines[0] + "{}\n" + lines[1]
			require.NoError(t, os.WriteFile(transcript, []byte(rewritten), 0o600)) // rewritten in place
		}
	}
	handler := NewSessionFinalizeHandlerForTest(nil)

	handler.DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
	require.FileExists(t, recPath, "pass 1: unsettled, the marker stays")
	require.Len(t, capturedTurns(t, rawPath), 5, "pass 1 imports nothing")

	handler.DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
	require.Len(t, capturedTurns(t, rawPath), 6, "pass 2 imports the tail")
	require.NoFileExists(t, recPath, "and only then clears the marker")
}

// No shortcut that finalizes a captured file as it is may take a recording
// that owes its tail, whatever else it lacks: no adapter, or a legacy Claude
// capture with no repository to recheck. Each keeps its marker for a later
// pass; none is reported recovered. (A hook recording with no transcript
// looks it up instead: TestTheOwedTailLookupDecidesTheMarker.)
func TestRecoveryKeepsEveryOwedTailItCannotDrain(t *testing.T) {
	stoppedAt := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name  string
		state session.RecordingState
	}{
		{"no adapter", session.RecordingState{WatchMode: "hook"}},
		{"legacy Claude capture with no repository", session.RecordingState{AdapterName: "claude-code", WatchMode: "hook", SessionFile: filepath.Join(t.TempDir(), owedTailNativeID+".jsonl"), AgentSessionID: owedTailNativeID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionDir := t.TempDir()
			recPath, rawPath := filepath.Join(sessionDir, recordingMarker), filepath.Join(sessionDir, artifactRaw)
			state := tc.state
			state.AgentID, state.StoppedAt, state.FinalDrainPending, state.EntryCount = "OxOwed", &stoppedAt, true, 1
			writeRecordingState(t, recPath, state)
			require.NoError(t, os.WriteFile(rawPath, []byte("{\"type\":\"header\",\"metadata\":{}}\n{\"type\":\"user\",\"content\":\"captured\"}\n"), 0o600))
			recovered, err := recoverRawFromSessionFile(NewSessionFinalizeHandlerForTest(nil).logger, recPath, sessionDir, rawPath)
			require.Error(t, err)
			require.False(t, recovered)
		})
	}
}

// The sweep never writes into a ledger's own sessions directory, so it cannot
// drain a tail owed there: it keeps that marker, where it would clear one
// that owes nothing.
func TestTheSweepKeepsAnOwedMarkerItCannotRecover(t *testing.T) {
	for _, owed := range []bool{true, false} {
		t.Run(fmt.Sprintf("owed=%v", owed), func(t *testing.T) {
			ledgerPath := t.TempDir()
			sessionDir := filepath.Join(ledgerPath, "sessions", "2026-12-01T10-00-person-OxLedger")
			require.NoError(t, os.MkdirAll(sessionDir, 0o700))
			stoppedAt := time.Now().Add(-time.Hour)
			recPath := filepath.Join(sessionDir, recordingMarker)
			writeRecordingState(t, recPath, session.RecordingState{AgentID: "OxLedger", AdapterName: "codex", WatchMode: "hook", StoppedAt: &stoppedAt, FinalDrainPending: owed})
			require.NoError(t, os.WriteFile(filepath.Join(sessionDir, artifactRaw), []byte("{\"type\":\"header\",\"metadata\":{}}\n{\"type\":\"user\",\"content\":\"captured\"}\n"), 0o600))

			NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxLedger", 0)
			if owed {
				require.FileExists(t, recPath, "the owed tail keeps its marker")
			} else {
				require.NoFileExists(t, recPath)
			}
		})
	}
}

// A pass that reads an owed tail as nothing while the transcript is rewritten
// (a reader leaves an unfinished last record unread) has not shown the tail
// empty: the captured turns stand as they are and the marker stays. The next
// pass reads it settled, imports the turn, and only then clears the marker.
func TestTheSweepKeepsAnOwedTailItReadAsNothingDuringARewrite(t *testing.T) {
	reads := 0
	adapter := &tailAdapter{emptyReads: 1}
	ledgerPath, recPath, rawPath, transcript := owedTailRecording(t, "codex", adapter, false)
	adapter.during = func(string) {
		reads++
		if reads == 1 {
			data, err := os.ReadFile(transcript)
			require.NoError(t, err)
			lines := strings.SplitAfterN(string(data), "\n", 2)
			rewritten := lines[0] + "{}\n" + lines[1]
			require.NoError(t, os.WriteFile(transcript, []byte(rewritten), 0o600)) // rewritten in place
		}
	}
	handler := NewSessionFinalizeHandlerForTest(nil)

	handler.DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
	require.FileExists(t, recPath, "pass 1 read nothing during a rewrite: the marker stays")
	require.Len(t, capturedTurns(t, rawPath), 5)

	handler.DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
	require.Equal(t, "turn 6, the owed tail", capturedTurns(t, rawPath)[5], "pass 2 imports the tail")
	require.NoFileExists(t, recPath, "and only then clears the marker")
}

// unbindTranscript makes the owed recording at recPath one no hook ever found
// a transcript for: nothing captured, no transcript bound, and the transcript
// moved under the adapter's own root in home, where a lookup would find it.
func unbindTranscript(t *testing.T, adapterName, recPath, rawPath, transcript string) string {
	t.Helper()
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	root := map[string]string{"claude-code": filepath.Join(home, ".claude", "projects", "bucket"), "codex": filepath.Join(home, ".codex", "sessions")}[adapterName]
	require.NoError(t, os.MkdirAll(root, 0o700))
	found := filepath.Join(root, filepath.Base(transcript))
	require.NoError(t, os.Rename(transcript, found))
	state, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)
	state.SessionFile, state.SourceOffset, state.EntryCount = "", 0, 0
	writeRecordingState(t, recPath, *state)
	require.NoError(t, os.WriteFile(rawPath, []byte(`{"_meta":{"agent_type":"`+adapterName+`"}}`+"\n"), 0o600))
	return found
}

// A hook recording that stopped owing its tail before any hook found its
// transcript is looked up again by each sweep, by its native session ID in
// its repository. While no adapter can answer, the marker stays; once one
// does, the transcript it finds is checked and drained from the persisted
// cursor, and only then is the marker cleared.
func TestTheSweepFindsTheTranscriptOfAnOwedTailNoHookBound(t *testing.T) {
	for _, adapterName := range []string{"claude-code", "codex"} {
		t.Run(adapterName, func(t *testing.T) {
			adapter := &tailAdapter{}
			ledgerPath, recPath, rawPath, transcript := owedTailRecording(t, adapterName, adapter, false)
			found := unbindTranscript(t, adapterName, recPath, rawPath, transcript)
			stored, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
			require.NoError(t, err)
			var lookups []adapters.SessionLookup
			adapter.find = func(lookup adapters.SessionLookup) (string, error) {
				lookups = append(lookups, lookup)
				return found, nil
			}
			adapter.want = 0 // read from the persisted cursor, the start: nothing was captured
			registered, err := adapters.GetAdapter(adapterName)
			require.NoError(t, err)
			handler := NewSessionFinalizeHandlerForTest(nil)

			adapters.Unregister(adapterName)
			handler.DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
			require.FileExists(t, recPath, "pass 1: no adapter answers, the marker stays")
			require.Empty(t, capturedTurns(t, rawPath))

			adapters.Register(registered)
			handler.DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
			require.Equal(t, []string{"turn 6, the owed tail"}, capturedTurns(t, rawPath), "pass 2 drains what it found")
			require.NoFileExists(t, recPath, "and only then clears the marker")
			require.Len(t, lookups, 1)
			require.Equal(t, owedTailNativeID, lookups[0].AgentSessionID, "looked up by the recording's native session")
			require.Equal(t, stored.WorkspacePath, lookups[0].RepoRoot, "in its repository")
			require.Equal(t, []int64{0}, adapter.readAt())
		})
	}
}

// An owed tail whose transcript no hook found is looked up, read and checked
// from where the recording began: a conversation resumed in this repo from
// another folder holds that folder's turns ahead of it. Failure prevented
// (seen 2026-12-04): every sweep's lookup refused the transcript as "cwd
// outside repo" and kept the marker for good.
func TestTheSweepReadsAnOwedTailFromWhereTheRecordingBegan(t *testing.T) {
	adapter := &tailAdapter{}
	ledgerPath, recPath, rawPath, transcript := owedTailRecording(t, "claude-code", adapter, false)
	found := unbindTranscript(t, "claude-code", recPath, rawPath, transcript)
	stored, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
	require.NoError(t, err)
	earlier := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q}\n",
		owedTailNativeID, t.TempDir(), stored.StartedAt.Add(-time.Minute).Format(time.RFC3339Nano))
	data, err := os.ReadFile(found)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(found, append([]byte(earlier), data...), 0o600))
	start := int64(len(earlier))
	tail, end := adapter.want, adapter.next // where the sixth turn lies in the transcript without the other folder's turn
	adapter.entries[0].Start, adapter.entries[0].End = startAt(start+tail), start+end
	adapter.want, adapter.next = start, start+end
	var lookups []adapters.SessionLookup
	adapter.find = func(lookup adapters.SessionLookup) (string, error) {
		lookups = append(lookups, lookup)
		return found, nil
	}

	NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
	require.Equal(t, []string{"turn 6, the owed tail"}, capturedTurns(t, rawPath))
	require.NoFileExists(t, recPath, "drained, the marker is cleared")
	require.Len(t, lookups, 1)
	require.True(t, lookups[0].StartedAt.Equal(stored.StartedAt), "looked up from where the recording began")
	require.Equal(t, []int64{start}, adapter.readAt(), "and read from there")
}

// The lookup an owed tail needs decides the marker: one that completes and
// finds no transcript shows nothing is owed (the agent never wrote one), so
// the captured file stands and the marker goes; one that fails keeps it; and
// a transcript found in another repository, or outside the adapter's own
// root, is never imported.
func TestTheOwedTailLookupDecidesTheMarker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answer  func(found string) (string, error)
		foreign bool
		kept    bool
	}{
		{"none exists", func(string) (string, error) { return "", adapters.ErrSessionNotFound }, false, false},
		{"the lookup failed", func(string) (string, error) { return "", errors.New("projects unreadable") }, false, true},
		{"another repository's transcript", func(found string) (string, error) { return found, nil }, true, true},
		{"a transcript outside the adapter's root", func(found string) (string, error) {
			outside := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(found))), filepath.Base(found))
			data, err := os.ReadFile(found)
			if err != nil {
				return "", err
			}
			return outside, os.WriteFile(outside, data, 0o600)
		}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &tailAdapter{}
			ledgerPath, recPath, rawPath, transcript := owedTailRecording(t, "claude-code", adapter, tc.foreign)
			found := unbindTranscript(t, "claude-code", recPath, rawPath, transcript)
			adapter.find = func(adapters.SessionLookup) (string, error) { return tc.answer(found) }
			adapter.want = 0

			NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
			if tc.kept {
				require.FileExists(t, recPath)
			} else {
				require.NoFileExists(t, recPath)
			}
			require.Empty(t, capturedTurns(t, rawPath), "nothing imported")
		})
	}
}

// A ledger-path marker that cannot be parsed says nothing about the tail it
// may owe, however old it is: the sweep keeps it, rather than finalize the
// captured prefix alone. A readable one that owes nothing goes, as before.
func TestTheSweepKeepsALedgerMarkerItCannotRead(t *testing.T) {
	for name, marker := range map[string]string{
		"unparseable":  `{not json`,
		"owes nothing": `{"agent_id":"OxLedger","adapter_name":"codex","watch_mode":"hook","stopped_at":"2026-11-01T10:30:00Z"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			ledgerPath := t.TempDir()
			sessionsDir := filepath.Join(ledgerPath, "sessions")
			sessionDir := filepath.Join(sessionsDir, "2026-11-01T10-00-person-OxLedger")
			require.NoError(t, os.MkdirAll(sessionDir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(sessionDir, artifactRaw), []byte("{\"type\":\"header\",\"metadata\":{}}\n{\"type\":\"user\",\"content\":\"captured\"}\n"), 0o600))
			recPath := filepath.Join(sessionDir, recordingMarker)
			require.NoError(t, os.WriteFile(recPath, []byte(marker), 0o600))
			old := time.Now().Add(-48 * time.Hour) // past the stale threshold by age alone
			require.NoError(t, os.Chtimes(recPath, old, old))

			_, _, _ = NewSessionFinalizeHandlerForTest(nil).detectInDir(sessionsDir, ledgerPath, true)
			if name == "unparseable" {
				require.FileExists(t, recPath)
			} else {
				require.NoFileExists(t, recPath)
			}
		})
	}
}

// owesFinalDrain tells a marker that owes its tail, one that owes nothing,
// one already gone (nothing to keep), and one it cannot read, which is an
// error rather than "owes nothing".
func TestOwesFinalDrain(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	for name, tc := range map[string]struct {
		path string
		owed bool
		err  bool
	}{
		"owes its tail": {write("owed.json", `{"final_drain_pending":true}`), true, false},
		"owes nothing":  {write("clear.json", `{}`), false, false},
		"gone":          {filepath.Join(dir, "gone.json"), false, false},
		"unparseable":   {write("bad.json", `{not json`), false, true},
		"unreadable":    {dir, false, true},
	} {
		owed, err := owesFinalDrain(tc.path)
		require.Equal(t, tc.owed, owed, name)
		require.Equal(t, tc.err, err != nil, name)
	}
}

// An owed tail whose cursor is already past a transcript compacted since the
// capture is never read from that cursor: recovery reads the transcript whole
// and reconciles it against the captured turns. A turn no newer than the
// newest captured one is not written again; one with no time of its own
// leaves a gap; a turn written after the capture is imported, once. Then the
// marker is cleared.
func TestRecoveryReconcilesATranscriptCompactedBelowTheCursor(t *testing.T) {
	for name, withNewTurn := range map[string]bool{"older turns only": false, "and one turn after the capture": true} {
		t.Run(name, func(t *testing.T) {
			adapter := &tailAdapter{}
			ledgerPath, recPath, rawPath, transcript := owedTailRecording(t, "codex", adapter, false)
			stored, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
			require.NoError(t, err)
			at := func(i int) time.Time { return stored.StartedAt.Add(time.Duration(i) * time.Minute) }
			var raw bytes.Buffer
			raw.WriteString(`{"_meta":{"agent_type":"codex"}}` + "\n")
			for i := 1; i <= 5; i++ {
				fmt.Fprintf(&raw, "{\"type\":\"user\",\"content\":\"turn %d\",\"seq\":%d,\"ts\":%q}\n", i, i-1, at(i).Format(time.RFC3339Nano))
			}
			require.NoError(t, os.WriteFile(rawPath, raw.Bytes(), 0o600))
			data := mustReadFile(t, transcript)
			lines := strings.SplitAfterN(string(data), "\n", 2)
			compacted := lines[0] + "{\"compacted\":true}\n"
			require.NoError(t, os.WriteFile(transcript, []byte(compacted), 0o600)) // far below the cursor
			adapter.want = 0                                                       // whatever offset is read, the compacted transcript's turns come back
			adapter.next = int64(len(compacted))
			adapter.entries = []adapters.RawEntry{
				{Timestamp: at(3), Role: adapterprotocol.RoleUser, Content: "turn 3, compacted"},
				{Role: adapterprotocol.RoleAssistant, Content: "PRIVATE, untimed"},
			}
			if withNewTurn {
				adapter.entries = append(adapter.entries, adapters.RawEntry{Timestamp: at(7), Role: adapterprotocol.RoleUser, Content: "turn 7, after the capture"})
			}

			NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
			require.Equal(t, []int64{0}, adapter.readAt(), "read whole, never from the stale cursor")
			want := []string{"turn 1", "turn 2", "turn 3", "turn 4", "turn 5"}
			if withNewTurn {
				want = append(want, "turn 7, after the capture")
			}
			require.Equal(t, want, capturedTurns(t, rawPath))
			written := string(mustReadFile(t, rawPath))
			require.NotContains(t, written, "PRIVATE")
			require.Contains(t, written, `"reason":"unplaceable_after_compaction"`)
			require.NoFileExists(t, recPath, "cleared once reconciled")
		})
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

// Recovery reconciles a transcript compacted below an owed tail's cursor
// with its positions rebased, so the pause's fingerprinted positions, taken
// in the transcript before it, vouch for nothing in it. A title written
// during the pause that the compaction moved first, stamped with the time of
// a turn written after the resume, is held; a title that a turn written after
// the resume precedes is still shared.
func TestRecoveryHoldsAPausedTitleACompactionMovedFirst(t *testing.T) {
	for name, shared := range map[string]bool{"a paused title moved first": false, "a title after a post-resume turn": true} {
		t.Run(name, func(t *testing.T) {
			adapter := &tailAdapter{}
			ledgerPath, recPath, rawPath, transcript := owedTailRecording(t, "codex", adapter, false)
			stored, err := session.ReadRecordingStateFile(filepath.Dir(recPath))
			require.NoError(t, err)
			at := func(minutes int) time.Time { return stored.StartedAt.Add(time.Duration(minutes) * time.Minute) }
			mark := &session.TranscriptFingerprint{From: 0, SHA256: strings.Repeat("0", 64)}
			stored.Lifecycle = []session.LifecycleEvent{
				{Action: session.LifecycleActionPause, At: at(10), Seq: 5, Offset: 100, Fingerprint: mark},
				{Action: session.LifecycleActionResume, At: at(20), Seq: 5, Offset: 200, Fingerprint: mark},
			}
			writeRecordingState(t, recPath, *stored)
			var raw bytes.Buffer
			raw.WriteString(`{"_meta":{"agent_type":"codex"}}` + "\n")
			for i := 1; i <= 5; i++ {
				fmt.Fprintf(&raw, "{\"type\":\"user\",\"content\":\"turn %d\",\"seq\":%d,\"ts\":%q}\n", i, i-1, at(i).Format(time.RFC3339Nano))
			}
			require.NoError(t, os.WriteFile(rawPath, raw.Bytes(), 0o600))
			data := mustReadFile(t, transcript)
			lines := strings.SplitAfterN(string(data), "\n", 2)
			compacted := lines[0] + strings.Repeat("c", 60)
			require.NoError(t, os.WriteFile(transcript, []byte(compacted), 0o600)) // far below the cursor
			start := func(n int64) *int64 { return &n }
			adapter.want, adapter.next = 0, int64(len(compacted))
			if shared {
				adapter.entries = []adapters.RawEntry{
					{Timestamp: at(22), Role: adapterprotocol.RoleUser, Content: "the first turn after the resume", Start: start(0), End: 20},
					{Timestamp: at(22), Role: adapterprotocol.RoleTitle, Content: "SHARED title", Start: start(20), End: 40},
					{Timestamp: at(23), Role: adapterprotocol.RoleUser, Content: "the next turn", Start: start(40), End: 60},
				}
			} else {
				adapter.entries = []adapters.RawEntry{
					{Timestamp: at(22), Role: adapterprotocol.RoleTitle, Content: "PAUSED title", Start: start(0), End: 20},
					{Timestamp: at(22), Role: adapterprotocol.RoleUser, Content: "the first turn after the resume", Start: start(20), End: 40},
				}
			}

			NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, "OxOwedTail", 0)
			require.NoFileExists(t, recPath, "reconciled and cleared")
			written := string(mustReadFile(t, rawPath))
			require.Contains(t, written, "the first turn after the resume")
			if shared {
				require.Contains(t, written, "SHARED title")
			} else {
				require.NotContains(t, written, "PAUSED title")
			}
		})
	}
}

package agentwork

import (
	"bytes"
	"encoding/json"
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
	cursor := int64(0)
	for i := 1; i <= 6; i++ {
		cwd := project
		if foreign && i == 6 {
			cwd = t.TempDir() // a turn in another repository
		}
		fmt.Fprintf(&native, "{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q,\"message\":{\"role\":\"user\",\"content\":\"turn %d\"}}\n",
			owedTailNativeID, cwd, startedAt.Add(time.Duration(i)*time.Minute).Format(time.RFC3339Nano), i)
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

// A Claude transcript whose owed tail fails its ownership check (a turn in
// another repository) is never imported: the sweep keeps the marker, and the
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
			require.NoError(t, os.WriteFile(transcript, append([]byte("{}\n"), data...), 0o600)) // rewritten in place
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
// that owes its tail, whatever else it lacks: no adapter, a legacy Claude
// capture with no repository to recheck, a hook recording with no transcript.
// Each keeps its marker for a later pass; none is reported recovered.
func TestRecoveryKeepsEveryOwedTailItCannotDrain(t *testing.T) {
	stoppedAt := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name  string
		state session.RecordingState
	}{
		{"no adapter", session.RecordingState{WatchMode: "hook"}},
		{"legacy Claude capture with no repository", session.RecordingState{AdapterName: "claude-code", WatchMode: "hook", SessionFile: filepath.Join(t.TempDir(), owedTailNativeID+".jsonl"), AgentSessionID: owedTailNativeID}},
		{"hook recording with no transcript", session.RecordingState{AdapterName: "codex", WatchMode: "hook"}},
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

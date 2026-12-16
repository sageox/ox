package agentwork

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// titleReplayAdapter is an incremental reader whose read returns fixed
// entries, as an agent's transcript would from the recording's start.
type titleReplayAdapter struct {
	name    string
	entries []adapters.RawEntry
	during  func(path string) // runs while a read is in progress, as the agent writing on
}

func (a *titleReplayAdapter) Name() string { return a.name }
func (a *titleReplayAdapter) Detect() bool { return false }
func (a *titleReplayAdapter) FindSessionFile(adapters.SessionLookup) (string, error) {
	return "", adapters.ErrSessionNotFound
}
func (a *titleReplayAdapter) Read(path string) ([]adapters.RawEntry, error) {
	if a.during != nil {
		a.during(path)
	}
	return a.entries, nil
}
func (a *titleReplayAdapter) ReadMetadata(string) (*adapters.SessionMetadata, error) {
	return nil, nil
}
func (a *titleReplayAdapter) Watch(context.Context, string) (<-chan adapters.RawEntry, error) {
	return nil, adapters.ErrWatchNotSupported
}
func (a *titleReplayAdapter) ReadFromOffset(path string, _ int64) ([]adapters.RawEntry, int64, error) {
	if a.during != nil {
		a.during(path)
	}
	return a.entries, 400, nil
}

// titleSeen is the digest a recording holds once it has seen title.
func titleSeen(t *testing.T, title string) string {
	t.Helper()
	dir := t.TempDir()
	statePath := filepath.Join(dir, ".recording.json")
	data, err := json.Marshal(session.RecordingState{CommandRedactionVersion: 1})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(statePath, data, 0o600))
	w, err := session.NewRawWriter(filepath.Join(dir, "raw.jsonl"), "")
	require.NoError(t, err)
	_, err = w.AppendRecordingBatch(statePath, []session.Entry{{Type: session.EntryTypeTitle, Content: title}}, 1, session.TranscriptCheck{})
	require.NoError(t, err)
	require.NoError(t, w.Close())
	data, err = os.ReadFile(statePath)
	require.NoError(t, err)
	var seen session.RecordingState
	require.NoError(t, json.Unmarshal(data, &seen))
	require.NotEmpty(t, seen.LastTitleSHA256)
	return seen.LastTitleSHA256
}

// startAt is where a fixture record begins.
func startAt(n int64) *int64 { return &n }

// recoverFromScratch registers adapter, writes a hook recording whose
// raw.jsonl is gone, and runs recovery on it.
func recoverFromScratch(t *testing.T, adapter *titleReplayAdapter, edit func(*session.RecordingState)) (string, string, bool, error) {
	t.Helper()
	adapters.Register(adapter)
	t.Cleanup(func() { adapters.Unregister(adapter.name) })
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	sessionDir := filepath.Join(t.TempDir(), ".sageox", "cache", "sessions", "recovery-OxTitles")
	require.NoError(t, os.MkdirAll(sessionDir, 0o700))
	source := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(source, bytes.Repeat([]byte("x"), 400), 0o600))
	state := session.RecordingState{
		AgentID: "OxTitles", AdapterName: adapter.name, WatchMode: "hook",
		SessionFile: source, SessionPath: sessionDir, ParentPID: 99999999,
		StartedAt: time.Now().Add(-time.Hour), StartOffset: 100, StartOffsetKnown: true,
		SourceOffset: 300, EntryCount: 2,
	}
	edit(&state)
	recPath := filepath.Join(sessionDir, recordingMarker)
	writeRecordingState(t, recPath, state)
	rawPath := filepath.Join(sessionDir, artifactRaw)
	recovered, err := recoverRawFromSessionFile(NewSessionFinalizeHandlerForTest(nil).logger, recPath, sessionDir, rawPath)
	return recPath, rawPath, recovered, err
}

// A rebuild from scratch of a paused recording places each entry by where it
// was written, not by its index: the pause ranges count the lines live
// capture wrote, which a repeated title (here) or a paused turn read after the
// resume did not add. [seeded-title repeat, public turn, paused private turn]
// with the pause between bytes 200 and 300: the public turn is written, the
// private one never is. By time, where no position is known, the same.
func TestRecoveryRebuildsAPausedRecordingByPlace(t *testing.T) {
	pausedAt := time.Now().Add(-10 * time.Minute)
	resumedAt := pausedAt.Add(5 * time.Minute)
	seed := titleSeen(t, "Plan update")
	tests := map[string][]adapters.RawEntry{
		"by position": {
			{Timestamp: resumedAt.Add(time.Minute), Role: adapterprotocol.RoleTitle, Content: "Plan update", Start: startAt(140), End: 150},
			{Timestamp: resumedAt.Add(time.Minute), Role: adapterprotocol.RoleUser, Content: "public turn", Start: startAt(170), End: 180},
			{Timestamp: resumedAt.Add(time.Minute), Role: adapterprotocol.RoleAssistant, Content: "private turn", Start: startAt(240), End: 250},
		},
		"by time": {
			{Timestamp: pausedAt.Add(-time.Minute), Role: adapterprotocol.RoleUser, Content: "public turn"},
			{Timestamp: pausedAt.Add(time.Minute), Role: adapterprotocol.RoleAssistant, Content: "private turn"},
		},
	}
	for name, entries := range tests {
		t.Run(name, func(t *testing.T) {
			adapter := &titleReplayAdapter{name: "recovery-by-place-" + strings.ReplaceAll(name, " ", "-"), entries: entries}
			_, rawPath, recovered, err := recoverFromScratch(t, adapter, func(s *session.RecordingState) {
				s.StartedAt = pausedAt.Add(-time.Hour)
				s.StartTitleSHA256, s.LastTitleSHA256 = seed, seed
				s.Lifecycle = []session.LifecycleEvent{
					{Action: session.LifecycleActionPause, At: pausedAt, Seq: 1, Offset: 200},
					{Action: session.LifecycleActionResume, At: resumedAt, Seq: 2, Offset: 300},
				}
			})
			require.NoError(t, err)
			require.True(t, recovered)
			data, err := os.ReadFile(rawPath)
			require.NoError(t, err)
			require.Contains(t, string(data), "public turn")
			require.NotContains(t, string(data), "private turn", "a paused turn is never written")
			require.NotContains(t, string(data), "Plan update", "the seeded title is not published again")
		})
	}
}

// An entry with neither a position nor a time cannot be placed against the
// pause, so it may be private: it is not written. Its loss is declared with a
// gap line in its place, as live capture declares it, and the rest of the
// recording is rebuilt.
func TestRecoveryDeclaresWhatItCannotPlaceAsGaps(t *testing.T) {
	pausedAt := time.Now().Add(-10 * time.Minute)
	adapter := &titleReplayAdapter{name: "recovery-unplaceable", entries: []adapters.RawEntry{
		{Role: adapterprotocol.RoleUser, Content: "unplaced turn"},
		{Role: adapterprotocol.RoleAssistant, Content: "private turn"},
		{Timestamp: pausedAt.Add(time.Hour), Role: adapterprotocol.RoleUser, Content: "public turn"},
	}}
	_, rawPath, recovered, err := recoverFromScratch(t, adapter, func(s *session.RecordingState) {
		s.Lifecycle = []session.LifecycleEvent{
			{Action: session.LifecycleActionPause, At: pausedAt, Seq: 1, Offset: 200},
			{Action: session.LifecycleActionResume, At: pausedAt.Add(time.Minute), Seq: 2, Offset: 300},
		}
	})
	require.NoError(t, err)
	require.True(t, recovered)
	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	require.NotContains(t, string(data), "private turn", "a turn that may be private is never written")
	require.NotContains(t, string(data), "unplaced turn")
	require.Contains(t, string(data), "public turn")
	require.Equal(t, 2, strings.Count(string(data), `{"reason":"unplaceable_during_pause","type":"gap"}`), "each loss is declared:\n%s", data)
}

// A rebuild from scratch replays from the start boundary, so it starts from
// the title in effect there, as live capture did, not the last one captured:
// the recording's own title change survives recovery.
func TestRecoveryFromScratchKeepsTheRecordingsTitleChange(t *testing.T) {
	after := time.Now()
	adapter := &titleReplayAdapter{name: "title-recovery-change", entries: []adapters.RawEntry{
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Plan update", End: 150},
		{Timestamp: after, Role: adapterprotocol.RoleUser, Content: "ship the fix"},
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Fix the release", End: 250},
		{Timestamp: after, Role: adapterprotocol.RoleAssistant, Content: "done"},
	}}
	start, last := titleSeen(t, "Plan update"), titleSeen(t, "Fix the release")
	_, rawPath, recovered, err := recoverFromScratch(t, adapter, func(s *session.RecordingState) {
		s.StartTitleSHA256, s.LastTitleSHA256 = start, last
	})
	require.NoError(t, err)
	require.True(t, recovered)
	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	var titles []string
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var rec struct {
			Type  string `json:"type"`
			Title string `json:"title"`
		}
		require.NoError(t, json.Unmarshal(line, &rec))
		if rec.Type == "title" {
			titles = append(titles, rec.Title)
		}
	}
	require.Equal(t, []string{"Fix the release"}, titles)
}

// pausedTailAdapter stands in for the codex adapter: a tail-mode reader whose
// read after the capture checkpoint returns what the agent wrote while paused.
type pausedTailAdapter struct {
	adapters.Adapter
	entries []adapters.RawEntry
}

func (a *pausedTailAdapter) ReadFromOffset(string, int64) ([]adapters.RawEntry, int64, error) {
	return a.entries, 400, nil
}

// Recovery of a recording still paused when it died: what the agent wrote
// after the last capture is read during the pause, so its title is seen and
// never written, and its turn is masked.
func TestRecoveryNeverWritesATitleReadDuringAnOpenPause(t *testing.T) {
	original, err := adapters.GetAdapter("codex")
	require.NoError(t, err)
	after := time.Now()
	adapters.Unregister("codex")
	adapters.Register(&pausedTailAdapter{Adapter: original, entries: []adapters.RawEntry{
		{Timestamp: after, Role: adapterprotocol.RoleTitle, Content: "Off the record plan", End: 350},
		{Timestamp: after, Role: adapterprotocol.RoleAssistant, Content: "private turn"},
	}})
	t.Cleanup(func() {
		adapters.Unregister("codex")
		adapters.Register(original)
	})
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	sessionDir := filepath.Join(t.TempDir(), ".sageox", "cache", "sessions", "recovery-OxPaused")
	require.NoError(t, os.MkdirAll(sessionDir, 0o700))
	sourceDir := filepath.Join(home, ".codex", "sessions")
	require.NoError(t, os.MkdirAll(sourceDir, 0o700))
	projectRoot := t.TempDir()
	source := filepath.Join(sourceDir, "native.jsonl")
	meta := []byte(codexMeta(projectRoot))
	require.NoError(t, os.WriteFile(source, append(meta, bytes.Repeat([]byte("x"), 400-len(meta))...), 0o600))
	pausedAt := after.Add(-time.Minute)
	state := session.RecordingState{
		AgentID: "OxPaused", AdapterName: "codex", WatchMode: "tail", WorkspacePath: projectRoot,
		SessionFile: source, SessionPath: sessionDir, ParentPID: 99999999,
		StartedAt: after.Add(-time.Hour), SourceOffset: 300, EntryCount: 1, SuspendedAt: &pausedAt,
		Lifecycle: []session.LifecycleEvent{{Action: session.LifecycleActionPause, At: pausedAt, Seq: 1}},
	}
	recPath := filepath.Join(sessionDir, recordingMarker)
	writeRecordingState(t, recPath, state)
	rawPath := filepath.Join(sessionDir, artifactRaw)
	require.NoError(t, os.WriteFile(rawPath, []byte("{\"_meta\":{\"agent_type\":\"codex\"}}\n{\"type\":\"assistant\",\"content\":\"public turn\"}\n"), 0o600))

	recovered, err := recoverRawFromSessionFile(NewSessionFinalizeHandlerForTest(nil).logger, recPath, sessionDir, rawPath)
	require.NoError(t, err)
	require.True(t, recovered)
	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "public turn")
	require.NotContains(t, string(data), "Off the record plan")
	require.NotContains(t, string(data), "private turn")
}

// Recovery masks what a pause covered and writes the rest, so a credential
// command masked by the pause, already captured or read now, still suppresses
// its result read after the resume: the masked call is skipped, not forgotten.
func TestRecoverySuppressesTheResultOfAMaskedCredentialCommand(t *testing.T) {
	const secret = "correct-horse-battery-staple"
	after := time.Now()
	// the call was written during the pause (a minute long, ending two minutes
	// before the result), the result after the resume
	call := adapters.RawEntry{Timestamp: after.Add(-2*time.Minute + 10*time.Second), Role: adapterprotocol.RoleTool, ToolName: "Bash", CallID: "toolu_op",
		ToolInput: `{"command":"op item get vault-login --fields password --reveal"}`}
	result := adapters.RawEntry{Timestamp: after, Role: adapterprotocol.RoleTool, ToolOutput: secret, CallID: "toolu_op"}
	callLine := `{"type":"tool","tool_name":"Bash","call_id":"toolu_op","tool_input":"{\"command\":\"op item get vault-login --fields password --reveal\"}"}`
	beforeStart := call
	beforeStart.Timestamp = after.Add(-2 * time.Hour)
	tests := map[string]struct {
		captured string
		read     []adapters.RawEntry
	}{
		"the call already captured": {captured: callLine + "\n", read: []adapters.RawEntry{result}},
		"the call read now":         {read: []adapters.RawEntry{call, result}},
		"the call before recording": {read: []adapters.RawEntry{beforeStart, result}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			original, err := adapters.GetAdapter("codex")
			require.NoError(t, err)
			adapters.Unregister("codex")
			adapters.Register(&pausedTailAdapter{Adapter: original, entries: tt.read})
			t.Cleanup(func() {
				adapters.Unregister("codex")
				adapters.Register(original)
			})
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
			sessionDir := filepath.Join(t.TempDir(), ".sageox", "cache", "sessions", "recovery-OxSecret")
			require.NoError(t, os.MkdirAll(sessionDir, 0o700))
			sourceDir := filepath.Join(home, ".codex", "sessions")
			require.NoError(t, os.MkdirAll(sourceDir, 0o700))
			projectRoot := t.TempDir()
			source := filepath.Join(sourceDir, "native.jsonl")
			meta := []byte(codexMeta(projectRoot))
			require.NoError(t, os.WriteFile(source, append(meta, bytes.Repeat([]byte("x"), 400-len(meta))...), 0o600))
			pausedAt := after.Add(-2 * time.Minute)
			state := session.RecordingState{
				AgentID: "OxSecret", AdapterName: "codex", WatchMode: "tail", WorkspacePath: projectRoot,
				SessionFile: source, SessionPath: sessionDir, ParentPID: 99999999,
				StartedAt: after.Add(-time.Hour), SourceOffset: 300, EntryCount: 1 + strings.Count(tt.captured, "\n"),
				// the line after the public turn is the pause's
				Lifecycle: []session.LifecycleEvent{
					{Action: session.LifecycleActionPause, At: pausedAt, Seq: 1},
					{Action: session.LifecycleActionResume, At: pausedAt.Add(time.Minute), Seq: 2},
				},
			}
			recPath := filepath.Join(sessionDir, recordingMarker)
			writeRecordingState(t, recPath, state)
			rawPath := filepath.Join(sessionDir, artifactRaw)
			prefix := "{\"_meta\":{\"agent_type\":\"codex\"}}\n{\"type\":\"assistant\",\"content\":\"public turn\"}\n" + tt.captured
			require.NoError(t, os.WriteFile(rawPath, []byte(prefix), 0o600))

			recovered, err := recoverRawFromSessionFile(NewSessionFinalizeHandlerForTest(nil).logger, recPath, sessionDir, rawPath)
			require.NoError(t, err)
			require.True(t, recovered)
			data, err := os.ReadFile(rawPath)
			require.NoError(t, err)
			require.Contains(t, string(data), "public turn")
			require.NotContains(t, string(data), "op item get", "the masked call is not written")
			require.NotContains(t, string(data), secret)
			require.Contains(t, string(data), "[REDACTED:credential-output:op-item-get]")
		})
	}
}

// A live batch reads a credential command the agent ran while paused and
// skips it; only the checkpoint remembers its call. The watcher dies before
// the result is read, and recovery reads it from the native tail: the result
// is suppressed whole, from a captured prefix or from scratch.
func TestRecoveryRestoresTheCheckpointsPendingCredentialCalls(t *testing.T) {
	const secret = "correct-horse-battery-staple"
	const slug = "[REDACTED:credential-output:op-item-get]"
	now := time.Now()
	pausedAt, resumedAt := now.Add(-10*time.Minute), now.Add(-5*time.Minute)
	lifecycle := []session.LifecycleEvent{
		{Action: session.LifecycleActionPause, At: pausedAt, Seq: 1, Offset: 200},
		{Action: session.LifecycleActionResume, At: resumedAt, Seq: 1, Offset: 300},
	}
	result := adapters.RawEntry{Timestamp: now, Role: adapterprotocol.RoleTool, ToolOutput: secret, CallID: "toolu_op", Start: startAt(320), End: 330}

	t.Run("after a captured prefix", func(t *testing.T) {
		original, err := adapters.GetAdapter("codex")
		require.NoError(t, err)
		adapters.Unregister("codex")
		adapters.Register(&pausedTailAdapter{Adapter: original, entries: []adapters.RawEntry{result}})
		t.Cleanup(func() {
			adapters.Unregister("codex")
			adapters.Register(original)
		})
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
		sessionDir := filepath.Join(t.TempDir(), ".sageox", "cache", "sessions", "recovery-OxCheckpoint")
		require.NoError(t, os.MkdirAll(sessionDir, 0o700))
		sourceDir := filepath.Join(home, ".codex", "sessions")
		require.NoError(t, os.MkdirAll(sourceDir, 0o700))
		projectRoot := t.TempDir()
		source := filepath.Join(sourceDir, "native.jsonl")
		meta := []byte(codexMeta(projectRoot))
		require.NoError(t, os.WriteFile(source, append(meta, bytes.Repeat([]byte("x"), 400-len(meta))...), 0o600))
		recPath, rawPath := filepath.Join(sessionDir, recordingMarker), filepath.Join(sessionDir, artifactRaw)
		writeRecordingState(t, recPath, session.RecordingState{
			AgentID: "OxCheckpoint", AdapterName: "codex", WatchMode: "tail", WorkspacePath: projectRoot,
			SessionFile: source, SessionPath: sessionDir, ParentPID: 99999999,
			StartedAt: now.Add(-time.Hour), CommandRedactionVersion: 1, Lifecycle: lifecycle,
		})
		require.NoError(t, os.WriteFile(rawPath, []byte("{\"_meta\":{\"agent_type\":\"codex\"}}\n"), 0o600))

		// the watcher's two batches: a public turn, then the paused call it skips
		w, err := session.NewRawWriter(rawPath, "")
		require.NoError(t, err)
		_, err = w.AppendRecordingBatch(recPath, []session.Entry{{Type: session.EntryTypeUser, Timestamp: pausedAt.Add(-time.Minute), Content: "public turn", SourceStart: 140, SourceEnd: 150}}, 150, session.TranscriptCheck{})
		require.NoError(t, err)
		skipped, err := w.AppendRecordingBatch(recPath, []session.Entry{{
			Type: session.EntryTypeTool, Timestamp: pausedAt.Add(time.Minute), ToolName: "Bash", CallID: "toolu_op",
			ToolInput: `{"command":"op item get vault-login --fields password --reveal"}`, SourceStart: 240, SourceEnd: 250,
		}}, 250, session.TranscriptCheck{})
		require.NoError(t, err)
		require.NoError(t, w.Close())
		require.Equal(t, 0, skipped.Entries, "the paused call is not captured")

		recovered, err := recoverRawFromSessionFile(NewSessionFinalizeHandlerForTest(nil).logger, recPath, sessionDir, rawPath)
		require.NoError(t, err)
		require.True(t, recovered)
		data, err := os.ReadFile(rawPath)
		require.NoError(t, err)
		require.Contains(t, string(data), "public turn")
		require.NotContains(t, string(data), secret)
		require.Contains(t, string(data), slug)
	})

	t.Run("from scratch", func(t *testing.T) {
		adapter := &titleReplayAdapter{name: "recovery-checkpoint-scratch", entries: []adapters.RawEntry{result}}
		_, rawPath, recovered, err := recoverFromScratch(t, adapter, func(s *session.RecordingState) {
			s.StartedAt = now.Add(-time.Hour)
			s.CommandRedactionVersion = 1
			s.PendingCommandRedactions = map[string]string{"toolu_op": slug}
			s.Lifecycle = lifecycle
		})
		require.NoError(t, err)
		require.True(t, recovered)
		data, err := os.ReadFile(rawPath)
		require.NoError(t, err)
		require.NotContains(t, string(data), secret)
		require.Contains(t, string(data), slug)
	})
}

// Recovery checks its pauses' recorded positions against the transcript
// before placing anything. One it cannot read says nothing about what moved,
// so recovery places nothing by time: it fails, the recording stays for a
// later pass, and nothing is written.
func TestRecoveryDefersWhenItCannotCheckTheTranscript(t *testing.T) {
	pausedAt := time.Now().Add(-10 * time.Minute)
	adapter := &titleReplayAdapter{name: "recovery-unreadable-mark", entries: []adapters.RawEntry{
		{Timestamp: pausedAt.Add(time.Minute), Role: adapterprotocol.RoleAssistant, Content: "private turn", Start: startAt(240), End: 250},
	}}
	recPath, rawPath, recovered, err := recoverFromScratch(t, adapter, func(s *session.RecordingState) {
		mark := &session.TranscriptFingerprint{From: 0, SHA256: "recorded-before-the-transcript-went-unreadable"}
		s.Lifecycle = []session.LifecycleEvent{
			{Action: session.LifecycleActionPause, At: pausedAt, Seq: 1, Offset: 200, Fingerprint: mark},
			{Action: session.LifecycleActionResume, At: pausedAt.Add(5 * time.Minute), Seq: 2, Offset: 300, Fingerprint: mark},
		}
		// the transcript is replaced by something with no bytes to read
		require.NoError(t, os.Remove(s.SessionFile))
		require.NoError(t, os.Mkdir(s.SessionFile, 0o700))
	})
	require.ErrorContains(t, err, "check the transcript")
	require.False(t, recovered)
	require.NoFileExists(t, rawPath, "nothing is written")
	require.FileExists(t, recPath, "the recording stays for a later pass")
}

// Recovery checks its pauses' positions before it reads the transcript and
// again before placing what it read. A transcript rewritten in place during
// that read changes them: recovery places nothing, not even by time, and
// leaves the recording for a later pass.
func TestRecoveryPlacesNothingReadWhileTheTranscriptWasRewritten(t *testing.T) {
	pausedAt := time.Now().Add(-10 * time.Minute)
	adapter := &titleReplayAdapter{name: "recovery-rewritten-during-read", entries: []adapters.RawEntry{
		{Timestamp: pausedAt.Add(time.Hour), Role: adapterprotocol.RoleAssistant, Content: "PAUSED by position", Start: startAt(240), End: 250},
	}}
	adapter.during = func(path string) {
		require.NoError(t, os.WriteFile(path, append(bytes.Repeat([]byte("z"), 10), bytes.Repeat([]byte("x"), 400)...), 0o600))
	}
	recPath, rawPath, recovered, err := recoverFromScratch(t, adapter, func(s *session.RecordingState) {
		mark := func(at int64) *session.TranscriptFingerprint {
			sum := sha256.Sum256(bytes.Repeat([]byte("x"), int(at)))
			return &session.TranscriptFingerprint{From: 0, SHA256: hex.EncodeToString(sum[:])}
		}
		s.Lifecycle = []session.LifecycleEvent{
			{Action: session.LifecycleActionPause, At: pausedAt, Seq: 1, Offset: 200, Fingerprint: mark(200)},
			{Action: session.LifecycleActionResume, At: pausedAt.Add(time.Minute), Seq: 2, Offset: 300, Fingerprint: mark(300)},
		}
	})
	require.ErrorContains(t, err, "changed while it was read")
	require.False(t, recovered)
	written, _ := os.ReadFile(rawPath) // absent: nothing was written
	require.NotContains(t, string(written), "PAUSED")
	require.FileExists(t, recPath, "the recording stays for a later pass")
}

package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A pause or resume records where the transcript ends, and a fingerprint of
// the bytes before it; one whose size cannot be known is an error, never a
// stale or missing position, and one whose bytes cannot be read is measured
// as nothing, so its pause places by time.
func TestMeasureTranscript(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	transcript := filepath.Join(dir, "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, make([]byte, 120), 0o600))
	zeros := sha256.Sum256(make([]byte, 120))
	empty := filepath.Join(dir, "empty.jsonl")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	long := filepath.Join(dir, "long.jsonl")
	require.NoError(t, os.WriteFile(long, bytes.Repeat([]byte("x"), transcriptMarkWindow+30), 0o600))
	window := sha256.Sum256(bytes.Repeat([]byte("x"), transcriptMarkWindow))
	tests := []struct {
		name        string
		state       RecordingState
		want        int64
		fingerprint *TranscriptFingerprint
	}{
		{name: "the transcript's size", state: RecordingState{AdapterName: "claude-code", SessionFile: transcript}, want: 120,
			fingerprint: &TranscriptFingerprint{From: 0, SHA256: hex.EncodeToString(zeros[:])}},
		{name: "the window before a long transcript's end", state: RecordingState{AdapterName: "claude-code", SessionFile: long}, want: transcriptMarkWindow + 30,
			fingerprint: &TranscriptFingerprint{From: 30, SHA256: hex.EncodeToString(window[:])}},
		{name: "a transcript not created yet holds nothing", state: RecordingState{AdapterName: "claude-code", SessionFile: filepath.Join(dir, "missing.jsonl")}, want: 0},
		{name: "an empty transcript holds nothing", state: RecordingState{AdapterName: "claude-code", SessionFile: empty}, want: 0},
		{name: "no transcript bound yet", state: RecordingState{AdapterName: "claude-code"}, want: 0},
		{name: "Cursor drains its own source", state: RecordingState{AdapterName: "cursor", SessionFile: transcript}, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := tt.state
			got, fingerprint, err := MeasureTranscript(&state)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.fingerprint, fingerprint)
		})
	}
}

func TestMeasureTranscriptFailsWhenTheTranscriptCannotBeMeasured(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the test cannot read")
	}
	locked := filepath.Join(t.TempDir(), "locked")
	require.NoError(t, os.Mkdir(locked, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(locked, "transcript.jsonl"), []byte("{}\n"), 0o600))
	require.NoError(t, os.Chmod(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	state := RecordingState{AdapterName: "claude-code", SessionFile: filepath.Join(locked, "transcript.jsonl")}
	_, _, err := MeasureTranscript(&state)
	require.ErrorContains(t, err, "measure transcript")
}

// A transcript whose size is known but whose bytes cannot be read is an error
// too, never a position without what it names.
func TestMeasureTranscriptFailsWhenItsBytesCannotBeRead(t *testing.T) {
	t.Parallel()
	unreadable := filepath.Join(t.TempDir(), "a-directory") // a size, and no bytes to read
	require.NoError(t, os.Mkdir(unreadable, 0o700))
	state := RecordingState{AdapterName: "claude-code", SessionFile: unreadable}
	position, fingerprint, err := MeasureTranscript(&state)
	require.ErrorContains(t, err, "measure transcript")
	require.Zero(t, position)
	require.Nil(t, fingerprint)
}

// A writer that rebuilds a recording decides titles as the recording would:
// from the seed it is given, placing titles by the recording's span, and a
// title read while paused is seen and never written.
func TestRawWriterDecidesTitlesForARecording(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	seed, err := guardedTitleDigest("", "Title A")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, "")
	require.NoError(t, err)
	require.NoError(t, w.DecideEntriesFor(nil, "ignored", nil, TranscriptCheck{})) // no recording: nothing changes
	require.NoError(t, w.DecideEntriesFor(&RecordingState{StartOffset: 100, Lifecycle: pausedBetween(400, 500)}, seed, nil, TranscriptCheck{}))

	write := func(title string, end int64) string {
		t.Helper()
		e := placedTitle(at, title, end)
		require.NoError(t, w.WriteEntry(&e))
		return e.Content
	}
	require.Empty(t, write("Title A", 520), "the seed's repeat")
	require.Empty(t, write("Written before the start", 50))
	require.Empty(t, write("Written while paused", 480))
	require.Equal(t, "Title B", write("Title B", 600))
	paused := placedTitle(at, "Title C", 650)
	require.NoError(t, w.SkipEntry(&paused))
	require.Empty(t, paused.Content, "a paused title is not written")
	require.Empty(t, write("Title C", 700), "its repeat after the pause is not either")
	require.Equal(t, "Title D", write("Title D", 750))
	require.Equal(t, 2, w.Lines())
	require.NoError(t, w.Close())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []string{"Title B", "Title D"}, streamedTitles(t, AppendedBatch{Bytes: data}))
}

func TestSessionWriterDecidesTitlesForARecording(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	seed, err := guardedTitleDigest("", "Title A")
	require.NoError(t, err)
	store, err := NewStore(t.TempDir())
	require.NoError(t, err)
	writer, err := store.CreateRaw("2026-11-30T20-41-tester-Ox7f3a")
	require.NoError(t, err)
	require.NoError(t, writer.DecideEntriesFor(&RecordingState{StartOffset: 100}, seed, nil, TranscriptCheck{}))
	require.NoError(t, writer.WriteTitle(placedTitle(at, "Title A", 150)))
	require.NoError(t, writer.WriteTitle(placedTitle(at, "Before the start", 60)))
	require.NoError(t, writer.WriteTitle(placedTitle(at, "Title B", 200)))
	require.Equal(t, 1, writer.Count())
	require.NoError(t, writer.Close())
	require.ErrorContains(t, writer.WriteTitle(placedTitle(at, "Title C", 300)), "write title")
}

// failingSink refuses every write, as a full disk would.
type failingSink struct{}

func (failingSink) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// A line that could not be written is not counted, and the failure reaches
// the caller, on every path a title takes.
func TestTitleWriteFailuresAreReportedNotCounted(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	w, err := NewRawStreamWriter(failingSink{}, "")
	require.NoError(t, err)
	title := titleEntry(at, "Ship it")
	require.ErrorContains(t, w.WriteEntry(&title), "disk full")
	require.ErrorContains(t, w.WriteRaw(TitleLine(titleEntry(at, "Ship it"))), "disk full")
	turn := Entry{Type: EntryTypeUser, Timestamp: at, Content: "hello"}
	require.ErrorContains(t, w.WriteEntry(&turn), "disk full")
	require.Zero(t, w.Lines())

	closed, err := NewRawWriter(filepath.Join(t.TempDir(), "raw.jsonl"), "")
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	late := titleEntry(at, "Ship it")
	require.ErrorContains(t, closed.WriteEntry(&late), "already closed")
	require.ErrorContains(t, closed.WriteRaw(TitleLine(titleEntry(at, "Ship it"))), "already closed")
}

// A rule that erases a title entirely leaves nothing to name the session by:
// the title is not written, never written empty.
func TestTitleARuleErasesIsNotWritten(t *testing.T) {
	t.Parallel()
	w, err := NewRawWriter(filepath.Join(t.TempDir(), "raw.jsonl"), "")
	require.NoError(t, err)
	w.redactor.AddPattern(SecretPattern{Name: "erase_everything", Pattern: regexp.MustCompile(`.+`), Redact: ""})
	title := titleEntry(time.Now(), "Rotate the deploy token")
	require.NoError(t, w.WriteEntry(&title))
	require.Zero(t, w.Lines())
	require.Empty(t, title.Content)
	require.NoError(t, w.Close())
}

// A replay from a recording's start begins from the title in effect there: the
// seed kept at start, or for a recording started before it was kept, the same
// seed recomputed from the transcript. One that cannot be computed is no seed.
func TestStartTitleSeed(t *testing.T) {
	t.Parallel()
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	prefix := `{"type":"ai-title","aiTitle":"Plan  update","sessionId":"s1"}` + "\n"
	require.NoError(t, os.WriteFile(transcript, []byte(prefix+`{"type":"user"}`+"\n"), 0o600))
	want, err := guardedTitleDigest("", "Plan  update")
	require.NoError(t, err)
	badPolicy := writeStoragePolicy(t, `regex "(" -> [BROKEN]`)
	// each pass doubles "Plan": the start title never settles under it
	unsettling := writeStoragePolicy(t, `regex "Plan" -> PlanPlan`)
	tests := []struct {
		name        string
		projectRoot string
		state       RecordingState
		want        string
	}{
		{name: "kept at start", state: RecordingState{AdapterName: "claude-code", StartTitleSHA256: "kept", SessionFile: transcript, StartOffset: int64(len(prefix))}, want: "kept"},
		{name: "recomputed from the transcript", state: RecordingState{AdapterName: "claude-code", SessionFile: transcript, StartOffset: int64(len(prefix))}, want: want},
		{name: "a transcript that is gone", state: RecordingState{AdapterName: "claude-code", SessionFile: transcript + ".gone", StartOffset: 10}, want: ""},
		{name: "a policy that does not load", projectRoot: badPolicy, state: RecordingState{AdapterName: "claude-code", SessionFile: transcript, StartOffset: int64(len(prefix))}, want: ""},
		{name: "a title the policy cannot settle", projectRoot: unsettling, state: RecordingState{AdapterName: "claude-code", SessionFile: transcript, StartOffset: int64(len(prefix))}, want: ""},
		{name: "not Claude Code", state: RecordingState{AdapterName: "codex", SessionFile: transcript, StartOffset: int64(len(prefix))}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := tt.state
			require.Equal(t, tt.want, StartTitleSeed(tt.projectRoot, &state))
		})
	}
}

// A seed that cannot be computed at start (here the project's redaction policy
// does not load, so no title can be guarded) leaves the recording unseeded; it
// still starts.
func TestRecordingStartsUnseededWhenItsSeedCannotBeComputed(t *testing.T) {
	projectRoot := writeStoragePolicy(t, `regex "(" -> [BROKEN]`)
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, ".sageox", "config.json"),
		[]byte(`{"config_version":"2","repo_id":"repo_title_unseeded"}`), 0o644))
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	prefix := `{"type":"ai-title","aiTitle":"Plan update","sessionId":"s1"}` + "\n"
	require.NoError(t, os.WriteFile(transcript, []byte(prefix), 0o600))
	state, err := StartRecording(projectRoot, StartRecordingOptions{
		AgentID: "OxUnseeded", AdapterName: "claude-code",
		SessionFile: transcript, StartOffset: int64(len(prefix)), StartOffsetKnown: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ClearRecordingStateForAgent(projectRoot, "OxUnseeded") })
	require.Empty(t, state.LastTitleSHA256)
	require.Empty(t, state.StartTitleSHA256)
}

// A batch that cannot write one of its entries commits nothing, so the title
// it decided is not kept as seen either: the next read decides it again.
func TestFailedBatchKeepsNoTitleAsSeen(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 30, 20, 41, 7, 0, time.UTC)
	raw, statePath := writeAppendFixture(t, RecordingState{CommandRedactionVersion: 1})
	entries := []Entry{titleEntry(at, "Rotate keys")}
	for i := 0; i <= maxPendingCommandRedactions; i++ { // one past the bound fails the batch
		entries = append(entries, Entry{Type: EntryTypeTool, Timestamp: at, CallID: fmt.Sprintf("call-%d", i), ToolInput: credentialCommand})
	}
	w, err := NewRawWriter(raw, "")
	require.NoError(t, err)
	_, err = w.AppendRecordingBatch(statePath, entries, 10, TranscriptCheck{})
	require.ErrorContains(t, err, "too many unmatched credential-output calls")
	require.NoError(t, w.Close())
	data, err := os.ReadFile(statePath)
	require.NoError(t, err)
	var state RecordingState
	require.NoError(t, json.Unmarshal(data, &state))
	require.Empty(t, state.LastTitleSHA256)
	require.Zero(t, state.EntryCount)
	require.Zero(t, state.SourceOffset)
}

// pausedBetween is a lifecycle with one pause whose span is the transcript
// bytes (from, to]: written after the pause, before the resume.
func pausedBetween(from, to int64) []LifecycleEvent {
	at := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)
	return []LifecycleEvent{
		{Action: LifecycleActionPause, At: at, Offset: from},
		{Action: LifecycleActionResume, At: at.Add(time.Minute), Offset: to},
	}
}

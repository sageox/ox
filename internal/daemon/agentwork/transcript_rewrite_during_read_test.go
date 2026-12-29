package agentwork

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/require"
)

// pausedTranscript is a transcript paused at byte 200 and resumed at byte 300,
// both positions fingerprinted, and the lifecycle that recorded them.
func pausedTranscript(t *testing.T, pausedAt time.Time) (string, []session.LifecycleEvent) {
	t.Helper()
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	measure := session.RecordingState{AdapterName: "codex", SessionFile: transcript}
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 200), 0o600))
	pause, pauseMark, err := session.MeasureTranscript(&measure)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(transcript, bytes.Repeat([]byte("a"), 300), 0o600))
	resume, resumeMark, err := session.MeasureTranscript(&measure)
	require.NoError(t, err)
	return transcript, []session.LifecycleEvent{
		{Action: session.LifecycleActionPause, At: pausedAt, Seq: 1, Offset: pause, Fingerprint: pauseMark},
		{Action: session.LifecycleActionResume, At: pausedAt.Add(time.Minute), Seq: 1, Offset: resume, Fingerprint: resumeMark},
	}
}

// rewriteTranscript rewrites transcript in place under the same path, its
// content moved.
func rewriteTranscript(t *testing.T, transcript string) {
	t.Helper()
	require.NoError(t, os.WriteFile(transcript, append(bytes.Repeat([]byte("z"), 10), bytes.Repeat([]byte("a"), 400)...), 0o600))
}

// pausedByPosition is a turn written while paused (bytes 240-250) and stamped
// after the resume: its position keeps it out, its time would not.
func pausedByPosition(pausedAt time.Time) adapters.RawEntry {
	start := int64(240)
	return adapters.RawEntry{Timestamp: pausedAt.Add(time.Hour), Role: adapterprotocol.RoleAssistant, Content: "PAUSED by position", Start: &start, End: 250}
}

// rewritingReader returns one paused turn on every read of its first range,
// rewriting the transcript while it reads it the first time. Every later read
// waits for release, so a test can check what the first read left behind
// before any retry runs.
type rewritingReader struct {
	mu         sync.Mutex
	transcript string
	entry      adapters.RawEntry
	from       int64 // the range's start: the cursor the turn is read at
	reads      int
	release    chan struct{}
	freed      sync.Once
	t          *testing.T
}

func (r *rewritingReader) ReadFromOffset(_ string, offset int64) ([]adapters.RawEntry, int64, error) {
	r.mu.Lock()
	r.reads++
	first := r.reads == 1
	r.mu.Unlock()
	if first {
		rewriteTranscript(r.t, r.transcript)
	} else if r.release != nil {
		<-r.release // not under the mutex: readCount stays answerable
	}
	if offset > r.from {
		return nil, offset, nil // past the turn: nothing new
	}
	return []adapters.RawEntry{r.entry}, r.from + 1, nil
}

// free lets every waiting read go. Deferred too, so a failed assertion still
// frees a blocked read and the watcher can stop.
func (r *rewritingReader) free() { r.freed.Do(func() { close(r.release) }) }

func (r *rewritingReader) readCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

// The daemon's poll loop checks the recording's positions before each read
// and again at commit. A transcript rewritten in place while it reads leaves
// the entries from a version those positions may still describe: that batch
// commits nothing, not even by time, and the cursor stays. The watcher keeps
// running and reads the same range on a later tick, once the transcript reads
// settled; the rewrite left the turn's position naming moved content, so its
// time places it.
func TestPollSessionRetriesWhatItReadWhileTheTranscriptWasRewritten(t *testing.T) {
	if testing.Short() {
		t.Skip("short: drives the polling loop across wait intervals")
	}
	pausedAt := time.Now().Add(-10 * time.Minute)
	transcript, lifecycle := pausedTranscript(t, pausedAt)
	cache := t.TempDir()
	recPath := filepath.Join(cache, recordingMarker)
	writeRecordingState(t, recPath, session.RecordingState{
		WatchMode: "tail", AdapterName: "opencode", SessionFile: transcript, CommandRedactionVersion: 1, Lifecycle: lifecycle,
	})
	rawPath := filepath.Join(cache, "raw.jsonl")
	rw, err := session.NewRawWriter(rawPath, "")
	require.NoError(t, err)
	defer rw.Close()
	reader := &rewritingReader{transcript: transcript, entry: pausedByPosition(pausedAt), release: make(chan struct{}), t: t}
	m := NewSessionWatcherManager(slog.New(slog.DiscardHandler))
	m.pollInterval = 20 * time.Millisecond
	aw := &activeWatcher{sessionName: "s", adapterName: "opencode", sessionFile: "opencode:ses_x", cachePath: cache}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.pollSession(ctx, aw, reader, rw, 0)
	}()
	defer func() { reader.free(); cancel(); <-done }()

	// the second read starts only once the first read's batch was decided,
	// and waits there: what the first read left is fixed until released
	waitFor(t, "the retry to begin", func() bool { return reader.readCount() >= 2 })
	require.Zero(t, countOccurrences(t, rawPath, "PAUSED"), "nothing read during the rewrite is committed")
	require.Zero(t, persistedOffset(t, recPath), "the cursor stays")
	reader.free()
	waitFor(t, "a later tick to commit the settled read", func() bool {
		return countOccurrences(t, rawPath, "PAUSED") == 1 && persistedOffset(t, recPath) == 1
	})
	require.GreaterOrEqual(t, reader.readCount(), 2, "the same range was read again")
}

// rewritingCatchUpAdapter is the daemon's catch-up read: it rewrites the
// transcript while it reads.
type rewritingCatchUpAdapter struct {
	*testAdapter
	reader *rewritingReader
}

func (a rewritingCatchUpAdapter) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	return a.reader.ReadFromOffset(path, offset)
}

// Catch-up runs before polling, and checks the recording's positions around
// its read the same way: a transcript rewritten in place while it reads
// commits nothing, and the cursor stays. The watcher goes on to poll from
// that cursor, and commits the range once the transcript reads settled.
func TestCatchUpRetriesWhatItReadWhileTheTranscriptWasRewritten(t *testing.T) {
	if testing.Short() {
		t.Skip("short: waits for a poll tick after catch-up")
	}
	pausedAt := time.Now().Add(-10 * time.Minute)
	transcript, lifecycle := pausedTranscript(t, pausedAt)
	dir := t.TempDir()
	marker := filepath.Join(dir, recordingMarker)
	writeRecordingState(t, marker, session.RecordingState{SessionFile: transcript, SourceOffset: 1, Lifecycle: lifecycle})
	raw := filepath.Join(dir, "raw.jsonl")
	prefix := []byte("{\"type\":\"header\"}\n")
	require.NoError(t, os.WriteFile(raw, prefix, 0o600))
	reader := &rewritingReader{transcript: transcript, entry: pausedByPosition(pausedAt), from: 1, release: make(chan struct{}), t: t}
	adapter := rewritingCatchUpAdapter{testAdapter: &testAdapter{name: "codex"}, reader: reader}
	mgr := newTestWatcherManager(t)
	aw := &activeWatcher{cachePath: dir, sessionName: "catch-up", done: make(chan struct{}), startOffset: 1}
	ctx, cancel := context.WithCancel(context.Background())
	mgr.wg.Add(1)
	go mgr.runWatcher(ctx, aw, adapter, raw)
	defer func() { reader.free(); cancel(); <-aw.done }()

	// the poll loop's read starts only once catch-up decided its batch, and
	// waits: what catch-up left is fixed until released
	waitFor(t, "polling to begin", func() bool { return reader.readCount() >= 2 })
	stored, err := session.ReadRecordingStateFile(dir)
	require.NoError(t, err)
	require.EqualValues(t, 1, stored.SourceOffset, "the cursor stays")
	require.Zero(t, stored.EntryCount)
	data, err := os.ReadFile(raw)
	require.NoError(t, err)
	require.Equal(t, prefix, data, "nothing read during the rewrite is committed")
	reader.free()
	waitFor(t, "a poll tick to commit the settled read", func() bool {
		stored, err := session.ReadRecordingStateFile(dir)
		return err == nil && stored.SourceOffset == 2 && countOccurrences(t, raw, "PAUSED") == 1
	})
	require.GreaterOrEqual(t, reader.readCount(), 2, "the same range was read again")
}

// tailAdapter stands in for the codex adapter in recovery: its read after the
// capture checkpoint returns the transcript's unread tail.
type tailAdapter struct {
	adapters.Adapter
	entries []adapters.RawEntry
	during  func(path string) // runs while the read is in progress, as the agent writing on
	mu      sync.Mutex
	offsets []int64 // each offset a read asked for
	want    int64   // the offset the owed tail is at; any other read finds nothing
	next    int64   // the cursor a read moves to; 400 when unset
	// emptyReads is how many first reads return nothing, as a reader does
	// that leaves an unfinished last record unread
	emptyReads int
	// find answers a transcript lookup in place of the adapter's own
	find func(adapters.SessionLookup) (string, error)
}

func (a *tailAdapter) FindSessionFile(lookup adapters.SessionLookup) (string, error) {
	if a.find != nil {
		return a.find(lookup)
	}
	return a.Adapter.FindSessionFile(lookup)
}

func (a *tailAdapter) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	a.mu.Lock()
	a.offsets = append(a.offsets, offset)
	empty := a.emptyReads > 0
	if empty {
		a.emptyReads--
	}
	a.mu.Unlock()
	if a.during != nil {
		a.during(path)
	}
	if empty {
		return nil, offset, nil
	}
	if a.want > 0 && offset != a.want {
		return nil, offset, nil
	}
	if a.next > 0 {
		return a.entries, a.next, nil
	}
	return a.entries, 400, nil
}

func (a *tailAdapter) readAt() []int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]int64(nil), a.offsets...)
}

// stoppedWithPendingDrain is a codex recording a hook stopped (StoppedAt
// persisted) while its stop's final drain was still pending, with one captured
// turn, a fingerprinted pause and resume, and adapter in place of codex.
func stoppedWithPendingDrain(t *testing.T, adapter *tailAdapter) (recPath, rawPath string, stoppedAt time.Time) {
	t.Helper()
	original, err := adapters.GetAdapter("codex")
	require.NoError(t, err)
	adapter.Adapter = original
	adapters.Unregister("codex")
	adapters.Register(adapter)
	t.Cleanup(func() {
		adapters.Unregister("codex")
		adapters.Register(original)
	})
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	sessionDir := filepath.Join(t.TempDir(), ".sageox", "cache", "sessions", "recovery-OxPendingDrain")
	require.NoError(t, os.MkdirAll(sessionDir, 0o700))
	sourceDir := filepath.Join(home, ".codex", "sessions")
	require.NoError(t, os.MkdirAll(sourceDir, 0o700))
	projectRoot := t.TempDir()
	source := filepath.Join(sourceDir, "native.jsonl")
	now := time.Now()
	stoppedAt = now.Add(-time.Minute)
	meta := []byte(fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":\"pending\",\"cwd\":%q}}\n", projectRoot))
	require.Less(t, len(meta), 200)
	measure := session.RecordingState{AdapterName: "codex", SessionFile: source, WorkspacePath: projectRoot}
	require.NoError(t, os.WriteFile(source, append(append([]byte{}, meta...), bytes.Repeat([]byte("a"), 200-len(meta))...), 0o600))
	pause, pauseMark, err := session.MeasureTranscript(&measure)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(source, append(append([]byte{}, meta...), bytes.Repeat([]byte("a"), 300-len(meta))...), 0o600))
	resume, resumeMark, err := session.MeasureTranscript(&measure)
	require.NoError(t, err)
	pausedAt := now.Add(-40 * time.Minute)
	recPath, rawPath = filepath.Join(sessionDir, recordingMarker), filepath.Join(sessionDir, artifactRaw)
	writeRecordingState(t, recPath, session.RecordingState{
		AgentID: "OxPendingDrain", AdapterName: "codex", WatchMode: "tail", WorkspacePath: projectRoot,
		SessionFile: source, SessionPath: sessionDir, ParentPID: 99999999,
		StartedAt: now.Add(-time.Hour), SourceOffset: 300, EntryCount: 1, CommandRedactionVersion: 1,
		StoppedAt: &stoppedAt, FinalDrainPending: true,
		Lifecycle: []session.LifecycleEvent{
			{Action: session.LifecycleActionPause, At: pausedAt, Seq: 1, Offset: pause, Fingerprint: pauseMark},
			{Action: session.LifecycleActionResume, At: pausedAt.Add(time.Minute), Seq: 1, Offset: resume, Fingerprint: resumeMark},
		},
	})
	require.NoError(t, os.WriteFile(rawPath, []byte("{\"_meta\":{\"agent_type\":\"codex\"}}\n{\"type\":\"assistant\",\"content\":\"captured turn\"}\n"), 0o600))
	return recPath, rawPath, stoppedAt
}

// A hook persisted StoppedAt, then the stop's final drain could not read the
// transcript settled. Recovery does not take StoppedAt as proof the tail was
// read: it drains the tail itself, never what the agent wrote after the stop,
// and only then reports the recording recovered, so its marker is cleared.
func TestRecoveryDrainsTheTailAStopsFinalDrainLeft(t *testing.T) {
	adapter := &tailAdapter{}
	recPath, rawPath, stoppedAt := stoppedWithPendingDrain(t, adapter)
	adapter.entries = []adapters.RawEntry{
		{Timestamp: stoppedAt.Add(-10 * time.Second), Role: adapterprotocol.RoleUser, Content: "the unread tail"},
		{Timestamp: stoppedAt.Add(10 * time.Second), Role: adapterprotocol.RoleUser, Content: "written after the stop"},
	}
	recovered, err := recoverRawFromSessionFile(NewSessionFinalizeHandlerForTest(nil).logger, recPath, filepath.Dir(rawPath), rawPath)
	require.NoError(t, err)
	require.True(t, recovered, "recovered: its marker may now be cleared")
	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "captured turn")
	require.Contains(t, string(data), "the unread tail")
	require.NotContains(t, string(data), "written after the stop")
	require.Equal(t, []int64{300}, adapter.readAt(), "the tail is read from the persisted cursor, never the captured prefix again")
}

// Recovery that cannot drain the pending tail either (the transcript still
// changes as it is read) fails: nothing is written, and the marker stays for a
// later pass. A stuck recording loses nothing.
func TestRecoveryKeepsTheMarkerWhileThePendingTailWillNotReadSettled(t *testing.T) {
	reads := 0
	adapter := &tailAdapter{during: func(path string) {
		reads++
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		idx := bytes.IndexByte(data, '\n')
		require.GreaterOrEqual(t, idx, 0)
		header := append([]byte{}, data[:idx+1]...)
		rewritten := append(header, append(bytes.Repeat([]byte{byte('m' + reads)}, 10+reads), bytes.Repeat([]byte("a"), 400)...)...)
		require.NoError(t, os.WriteFile(path, rewritten, 0o600))
	}}
	recPath, rawPath, stoppedAt := stoppedWithPendingDrain(t, adapter)
	adapter.entries = []adapters.RawEntry{{Timestamp: stoppedAt.Add(-10 * time.Second), Role: adapterprotocol.RoleUser, Content: "the unread tail"}}
	before, err := os.ReadFile(rawPath)
	require.NoError(t, err)

	recovered, err := recoverRawFromSessionFile(NewSessionFinalizeHandlerForTest(nil).logger, recPath, filepath.Dir(rawPath), rawPath)
	require.ErrorIs(t, err, session.ErrCaptureDeferred)
	require.False(t, recovered)
	after, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	require.Equal(t, before, after, "nothing is written")
	require.FileExists(t, recPath, "the marker stays for a later pass")
}

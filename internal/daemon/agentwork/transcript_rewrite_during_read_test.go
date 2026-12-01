package agentwork

import (
	"bytes"
	"context"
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

// rewritingReader returns one paused turn on its first read, rewriting the
// transcript while it reads, and nothing after.
type rewritingReader struct {
	mu         sync.Mutex
	transcript string
	entry      adapters.RawEntry
	reads      int
	t          *testing.T
}

func (r *rewritingReader) ReadFromOffset(_ string, offset int64) ([]adapters.RawEntry, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	if r.reads > 1 {
		return nil, offset, nil
	}
	rewriteTranscript(r.t, r.transcript)
	return []adapters.RawEntry{r.entry}, offset + 1, nil
}

// The daemon's poll loop checks the recording's positions before each read
// and again at commit. A transcript rewritten in place while it reads leaves
// the entries from a version those positions may still describe: nothing is
// committed, not even by time, and the cursor stays where it was.
func TestPollSessionCommitsNothingReadWhileTheTranscriptWasRewritten(t *testing.T) {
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
	reader := &rewritingReader{transcript: transcript, entry: pausedByPosition(pausedAt), t: t}
	m := NewSessionWatcherManager(slog.New(slog.DiscardHandler))
	aw := &activeWatcher{sessionName: "s", adapterName: "opencode", sessionFile: "opencode:ses_x", cachePath: cache}

	ctx, cancel := context.WithTimeout(context.Background(), 3*pollInterval)
	defer cancel()
	m.pollSession(ctx, aw, reader, rw, 0)

	require.Zero(t, countOccurrences(t, rawPath, "PAUSED"), "nothing read during the rewrite is committed")
	require.Zero(t, persistedOffset(t, recPath), "the cursor stays")
	require.Equal(t, 1, reader.reads)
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
// commits nothing, and the cursor stays.
func TestCatchUpCommitsNothingReadWhileTheTranscriptWasRewritten(t *testing.T) {
	pausedAt := time.Now().Add(-10 * time.Minute)
	transcript, lifecycle := pausedTranscript(t, pausedAt)
	dir := t.TempDir()
	marker := filepath.Join(dir, recordingMarker)
	writeRecordingState(t, marker, session.RecordingState{SessionFile: transcript, SourceOffset: 1, Lifecycle: lifecycle})
	raw := filepath.Join(dir, "raw.jsonl")
	prefix := []byte("{\"type\":\"header\"}\n")
	require.NoError(t, os.WriteFile(raw, prefix, 0o600))
	reader := &rewritingReader{transcript: transcript, entry: pausedByPosition(pausedAt), t: t}
	adapter := rewritingCatchUpAdapter{testAdapter: &testAdapter{name: "codex"}, reader: reader}
	mgr := newTestWatcherManager(t)
	aw := &activeWatcher{cachePath: dir, sessionName: "catch-up", done: make(chan struct{})}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	mgr.wg.Add(1)
	mgr.runWatcher(ctx, aw, adapter, raw)

	data, err := os.ReadFile(raw)
	require.NoError(t, err)
	require.Equal(t, prefix, data, "nothing read during the rewrite is committed")
	stored, err := session.ReadRecordingStateFile(dir)
	require.NoError(t, err)
	require.EqualValues(t, 1, stored.SourceOffset, "the cursor stays")
	require.Zero(t, stored.EntryCount)
	require.Equal(t, 1, reader.reads, "catch-up read once")
}

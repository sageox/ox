package agentwork

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/require"
)

// restoringReader is testAdapter's read that first runs a hook, once.
type restoringReader struct {
	testAdapter
	once   sync.Once
	before func()
}

func (r *restoringReader) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	r.once.Do(r.before)
	return r.testAdapter.ReadFromOffset(path, offset)
}

// Failure prevented: the watcher could not read the recording's state for a
// moment. It checked the next read without the recording's proof that it had
// stood in the repo (its transcript was truncated since, so no byte left could
// vouch), took the session's turn in a plain folder for a foreign session,
// ended capture, and, the state readable again, held the recording back for
// good. An unreadable state defers the read; the next poll reads with the
// proof and captures the turn.
func TestAWatcherWaitsForAnUnreadableRecordingStateInsteadOfHoldingItBack(t *testing.T) {
	if testing.Short() {
		t.Skip("short: drives the polling loop across wait intervals")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its permissions")
	}
	outer, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo, scratch := filepath.Join(outer, "repo"), filepath.Join(outer, "scratch")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(scratch, 0o755))
	const id = "5e2d7c1a-9b3f-4a6e-8d2c-7f1a0b9c8d3e"
	transcript := filepath.Join(t.TempDir(), id+".jsonl")
	line := func(text string) string {
		return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"message\":{\"role\":\"user\",\"content\":%q}}\n", id, scratch, text)
	}
	// truncated since capture began in the repo: what is left opens in the
	// scratch folder, and the cursor sits after that captured turn
	captured := line("captured before")
	require.NoError(t, os.WriteFile(transcript, []byte(captured+line("SCRATCH-TURN")), 0o600))

	cache := t.TempDir()
	recPath, rawPath := filepath.Join(cache, recordingMarker), filepath.Join(cache, "raw.jsonl")
	writeRecordingState(t, recPath, session.RecordingState{AgentID: "OxStateUnreadable", AdapterName: "claude-code", WatchMode: "tail",
		WorkspacePath: repo, SessionPath: cache, SessionFile: transcript, SourceOffset: int64(len(captured)), StoodInRepo: true})
	// a directory where the state file is expected fails the read on every
	// platform; chmod 0o000 would not on Windows, nor for root
	aside := recPath + ".aside"
	require.NoError(t, os.Rename(recPath, aside))
	require.NoError(t, os.Mkdir(recPath, 0o700))
	var restored sync.Once
	restore := func() {
		restored.Do(func() {
			_ = os.Remove(recPath)
			_ = os.Rename(aside, recPath)
		})
	}
	t.Cleanup(restore)

	rw, err := session.NewRawWriter(rawPath, repo)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rw.Close() })
	logs := &lockedBuffer{}
	m := NewSessionWatcherManager(slog.New(slog.NewTextHandler(logs, nil)))
	m.pollInterval = 20 * time.Millisecond
	aw := &activeWatcher{sessionName: "s", adapterName: "claude-code", projectRoot: repo, sessionFile: transcript, cachePath: cache}
	// a read made without the state finds it readable again by the time its
	// check refuses the turn: the refusal's quarantine then sticks
	reader := &restoringReader{testAdapter: testAdapter{name: "claude-code"}, before: restore}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.pollSession(ctx, aw, reader, rw, int64(len(captured))) }()
	t.Cleanup(func() { cancel(); <-done })

	stopped := func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	require.Eventually(t, func() bool {
		return stopped() || strings.Contains(logs.String(), "recording state unavailable")
	}, 4*pollInterval, 20*time.Millisecond)
	require.False(t, stopped(), "a state read that failed for a moment ended capture: %s", logs.String())
	restore()

	require.Eventually(t, func() bool {
		raw, err := os.ReadFile(rawPath)
		return err == nil && strings.Contains(string(raw), "SCRATCH-TURN")
	}, 4*pollInterval, 50*time.Millisecond, "the turn in the scratch folder is captured once the state reads: %s", logs.String())
	state, err := session.ReadRecordingStateFile(cache)
	require.NoError(t, err)
	require.False(t, state.SourceRejected, "the recording was held back: %s", state.SourceRejectedReason)
}

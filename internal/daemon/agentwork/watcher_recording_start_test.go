package agentwork

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a tail-mode recording began deep in an existing
// conversation. Claude compacted it, and the watcher's commit rebased the
// recording onto the compacted transcript (its start moved to the top), but
// the watcher kept the old start in memory. The session's next turn from a
// scratch folder was checked against turns behind that stale start, found no
// sign the session had stood in the repo, and the watcher held the whole
// recording back. Each read takes where the recording began from its state.
func TestAWatcherReadAfterACompactionChecksFromTheRebasedStart(t *testing.T) {
	t.Parallel()
	outer, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo, scratch := filepath.Join(outer, "repo"), filepath.Join(outer, "scratch")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(scratch, 0o755))
	const id = "3c1f6a2e-8b4d-4e7a-9f2c-5d6b7a8e9f01"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	line := func(cwd string) string {
		return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"message\":{\"role\":\"user\",\"content\":\"turn\"}}\n", id, cwd)
	}
	// the compacted transcript: only turns in the repo, far shorter than the
	// offset the recording began at before the compaction
	compacted := line(repo) + line(repo)
	require.NoError(t, os.WriteFile(path, []byte(compacted+line(scratch)), 0o600))

	cache := t.TempDir()
	writeRecordingState(t, filepath.Join(cache, recordingMarker), session.RecordingState{AgentID: "OxWatcher", AdapterName: "claude-code",
		WorkspacePath: repo, SessionPath: cache, SessionFile: path, SourceOffset: int64(len(compacted))}) // rebased: StartOffset 0
	aw := &activeWatcher{adapterName: "claude-code", projectRoot: repo, sessionFile: path, cachePath: cache,
		recordingStart: 8_000} // where it began before the compaction

	plan, err := watcherReadFrom(aw, int64(len(compacted)))
	require.NoError(t, err)
	snapshot, err := claudesource.Snapshot(path)
	require.NoError(t, err)
	report, err := validateWatcherSourceFrom(aw, plan.recording, plan.from, snapshot)
	require.NoError(t, err, "a turn from a scratch folder after the compaction held the recording back")
	require.Equal(t, 1, report.OutsideRepo)
	require.True(t, report.StoodInRepo)
}

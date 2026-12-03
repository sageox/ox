package agentwork

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sageox/ox#2115: Claude's desktop app keeps each sidebar session's process
// alive with no SessionEnd, so a live owner was proof enough that its
// recording was active, forever. A Claude owner idle past the threshold is
// now finalized; every other live owner keeps its recording.
func TestIsStaleRecording_IdleLiveClaudeOwner(t *testing.T) {
	dayAgo := time.Now().Add(-25 * time.Hour)
	hourAgo := time.Now().Add(-time.Hour)
	tests := []struct {
		name       string
		adapter    string
		startedAt  time.Time
		lastHookAt *time.Time
		wantStale  bool
		wantMethod string
	}{
		{"claude idle a day since its last hook", "claude-code", dayAgo, &dayAgo, true, stalenessOwnerIdle},
		{"claude with no hook since it started a day ago", "claude-code", dayAgo, nil, true, stalenessOwnerIdle},
		{"claude long-running but hooked an hour ago", "claude-code", dayAgo, &hourAgo, false, stalenessPIDAlive},
		{"claude started an hour ago", "claude-code", hourAgo, nil, false, stalenessPIDAlive},
		{"another adapter idle a day keeps its live owner", "codex", dayAgo, &dayAgo, false, stalenessPIDAlive},
		{"cursor keeps its own inactivity rule", "cursor", dayAgo, &dayAgo, true, "cursor_inactivity"},
	}
	t.Setenv(config.EnvSessionRecording, config.SessionRecordingAuto)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recPath := writeLiveOwnerMarker(t, tt.adapter, tt.startedAt, tt.lastHookAt)
			info, err := os.Stat(recPath)
			require.NoError(t, err)
			stale, _, method := isStaleRecording(recPath, info, nil, slog.Default())
			assert.Equal(t, tt.wantStale, stale)
			assert.Equal(t, tt.wantMethod, method)
		})
	}
}

// Only auto mode continues an idle-finalized recording on the next prompt; a
// recording started by hand in manual mode keeps its live owner, or every
// later turn would go unrecorded until the coworker started it again.
func TestIsStaleRecording_IdleClaudeOwnerInManualModeKeepsItsRecording(t *testing.T) {
	t.Setenv(config.EnvSessionRecording, config.SessionRecordingManual)
	dayAgo := time.Now().Add(-25 * time.Hour)
	recPath := writeLiveOwnerMarker(t, "claude-code", dayAgo, &dayAgo)
	info, err := os.Stat(recPath)
	require.NoError(t, err)
	stale, _, method := isStaleRecording(recPath, info, nil, slog.Default())
	assert.False(t, stale)
	assert.Equal(t, stalenessPIDAlive, method)
}

// A turn that lands between detect and the reclaim under the capture lock
// moves last_hook_at; the recording is live again and must not be cleared.
func TestStillOwnerIdle_RechecksUnderTheLock(t *testing.T) {
	t.Setenv(config.EnvSessionRecording, config.SessionRecordingAuto)
	dayAgo := time.Now().Add(-25 * time.Hour)
	recPath := writeLiveOwnerMarker(t, "claude-code", dayAgo, &dayAgo)
	assert.True(t, stillOwnerIdle(recPath, nil, slog.Default()))

	now := time.Now()
	writeLiveOwnerMarkerAt(t, recPath, "claude-code", dayAgo, &now)
	assert.False(t, stillOwnerIdle(recPath, nil, slog.Default()), "a fresh hook makes the recording live again")

	require.NoError(t, os.Remove(recPath))
	assert.False(t, stillOwnerIdle(recPath, nil, slog.Default()), "a cleared marker is not idle")
}

func writeLiveOwnerMarker(t *testing.T, adapter string, startedAt time.Time, lastHookAt *time.Time) string {
	t.Helper()
	recPath := filepath.Join(t.TempDir(), recordingMarker)
	writeLiveOwnerMarkerAt(t, recPath, adapter, startedAt, lastHookAt)
	return recPath
}

func writeLiveOwnerMarkerAt(t *testing.T, recPath, adapter string, startedAt time.Time, lastHookAt *time.Time) {
	t.Helper()
	marker := map[string]any{
		"agent_id":       "OxIdle",
		"started_at":     startedAt.UTC(),
		"parent_pid":     os.Getpid(),
		"adapter_name":   adapter,
		"workspace_path": filepath.Dir(recPath),
	}
	if lastHookAt != nil {
		marker["last_hook_at"] = lastHookAt.UTC()
	}
	data, err := json.Marshal(marker)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(recPath, data, 0o600))
}

// An idle recording whose continuation marker cannot be written stays put: the
// next pass retries, instead of ending it with nothing to continue it.
func TestMarkIdleEnded_FailureKeepsTheRecording(t *testing.T) {
	recPath := filepath.Join(t.TempDir(), ".recording.json")
	require.NoError(t, os.WriteFile(recPath, []byte(`{"agent_id":"../escape","session_id":"ses_idle"}`), 0o600))
	_, err := markIdleEnded(recPath, t.TempDir())
	assert.Error(t, err)
}

// A pruned transcript has no tail to drain; owing one would hold the captured
// turns behind a retry that can never succeed.
func TestOweIdleTail_PrunedTranscriptOwesNothing(t *testing.T) {
	recPath := filepath.Join(t.TempDir(), ".recording.json")
	body := `{"session_id":"ses_idle","session_file":"` + filepath.Join(t.TempDir(), "pruned.jsonl") + `"}`
	require.NoError(t, os.WriteFile(recPath, []byte(body), 0o600))
	require.NoError(t, oweIdleTail(recPath))
	data, err := os.ReadFile(recPath)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "final_drain_pending")
}

// A recording no hook bound to a transcript still owes its tail, so recovery
// looks the source up instead of rejecting the header-only capture.
func TestOweIdleTail_UnboundRecordingOwesItsTail(t *testing.T) {
	dir := t.TempDir()
	recPath := filepath.Join(dir, ".recording.json")
	require.NoError(t, os.WriteFile(recPath, []byte(`{"session_id":"ses_idle","session_path":"`+dir+`"}`), 0o600))
	require.NoError(t, oweIdleTail(recPath))
	data, err := os.ReadFile(recPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"final_drain_pending": true`)
}

// Only a confirmed missing transcript owes nothing; one that cannot be read
// right now (an offline mount) keeps the recording for a later pass.
func TestOweIdleTail_UnreadableTranscriptRetries(t *testing.T) {
	dir := t.TempDir()
	notDir := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(notDir, nil, 0o600))
	recPath := filepath.Join(dir, ".recording.json")
	body := `{"session_id":"ses_idle","session_file":"` + filepath.Join(notDir, "t.jsonl") + `"}`
	require.NoError(t, os.WriteFile(recPath, []byte(body), 0o600))
	assert.Error(t, oweIdleTail(recPath))
}

// A recording started under manual publishing is never idle-finalized: its
// continuation would start under whatever publishing the hook resolves.
func TestIsStaleRecording_IdleClaudeOwnerWithManualPublishingKeepsItsRecording(t *testing.T) {
	t.Setenv(config.EnvSessionRecording, config.SessionRecordingAuto)
	dayAgo := time.Now().Add(-25 * time.Hour)
	recPath := writeLiveOwnerMarker(t, "claude-code", dayAgo, &dayAgo)
	data, err := os.ReadFile(recPath)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(data, &m))
	m["publishing_mode"] = config.SessionPublishingManual
	data, err = json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(recPath, data, 0o600))
	info, err := os.Stat(recPath)
	require.NoError(t, err)
	stale, _, method := isStaleRecording(recPath, info, nil, slog.Default())
	assert.False(t, stale)
	assert.Equal(t, stalenessPIDAlive, method)
}

// A transcript Claude is still finishing a record in keeps the recording:
// the reader leaves that record unread, and the continuation's time filter
// would drop it once finished. One left unfinished for a day is finalized.
func TestOweIdleTail_TranscriptEndingMidRecordWaits(t *testing.T) {
	dir := t.TempDir()
	transcript := filepath.Join(dir, "t.jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte("{\"type\":\"user\"}\n{\"type\":\"assis"), 0o600))
	recPath := filepath.Join(dir, ".recording.json")
	body := `{"session_id":"ses_idle","session_file":"` + transcript + `"}`
	require.NoError(t, os.WriteFile(recPath, []byte(body), 0o600))

	assert.Error(t, oweIdleTail(recPath))
	data, err := os.ReadFile(recPath)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "final_drain_pending")

	old := time.Now().Add(-25 * time.Hour)
	require.NoError(t, os.Chtimes(transcript, old, old))
	require.NoError(t, oweIdleTail(recPath))

	require.NoError(t, os.WriteFile(transcript, []byte("{\"type\":\"user\"}\n"), 0o600))
	require.NoError(t, oweIdleTail(recPath))
}

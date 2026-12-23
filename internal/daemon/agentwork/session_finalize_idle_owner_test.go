package agentwork

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session"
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
	assert.True(t, stillStale(recPath, stalenessOwnerIdle, nil, slog.Default()))

	now := time.Now()
	writeLiveOwnerMarkerAt(t, recPath, "claude-code", dayAgo, &now)
	assert.False(t, stillStale(recPath, stalenessOwnerIdle, nil, slog.Default()), "a fresh hook makes the recording live again")

	require.NoError(t, os.Remove(recPath))
	assert.False(t, stillStale(recPath, stalenessOwnerIdle, nil, slog.Default()), "a cleared marker is not idle")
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

// Failure prevented: an idle attempt owed the tail and failed, then Claude
// pruned the transcript; the debt it left sent every retry to snapshot the
// missing file, so the session stayed draft-only. A stop's debt stays.
func TestOweIdleTail_PrunedTranscriptDropsIdleDebtOnly(t *testing.T) {
	pruned := filepath.Join(t.TempDir(), "pruned.jsonl")
	for _, tc := range []struct {
		name     string
		stopped  string
		wantDebt bool
	}{
		{name: "idle debt", wantDebt: false},
		{name: "stop debt", stopped: `,"stopped_at":"2026-01-01T00:00:00Z"`, wantDebt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recPath := filepath.Join(t.TempDir(), ".recording.json")
			body := `{"session_id":"ses_idle","session_file":"` + pruned + `","final_drain_pending":true` + tc.stopped + `}`
			require.NoError(t, os.WriteFile(recPath, []byte(body), 0o600))
			require.NoError(t, oweIdleTail(recPath))
			data, err := os.ReadFile(recPath)
			require.NoError(t, err)
			assert.Equal(t, tc.wantDebt, strings.Contains(string(data), "final_drain_pending"))
		})
	}
}

// Failure prevented: recovery rebased a compacted transcript and read it
// through 2048, but the marker kept the old epoch's 8192, so the
// continuation would skip the new records before it once the file grew.
func TestIdleMarkSettle_RebasedReadReplacesTheOffset(t *testing.T) {
	projectRoot := setupIdleMarkProject(t)
	mark := &idleMark{root: projectRoot, agentID: "OxSettle1", end: session.IdleEnd{SessionID: "ses_idle", SourceOffset: 8192}}
	require.NoError(t, session.MarkIdleEnded(projectRoot, mark.agentID, mark.end))
	require.NoError(t, mark.settle(nativeRead{File: "/t/rebased.jsonl", Offset: 2048, Done: true}, true))
	end, ok := session.IdleEnded(projectRoot, mark.agentID)
	require.True(t, ok)
	assert.Equal(t, int64(2048), end.SourceOffset)
	assert.Equal(t, "/t/rebased.jsonl", end.SessionFile)

	require.NoError(t, mark.settle(nativeRead{}, true), "no native read keeps the offset")
	end, _ = session.IdleEnded(projectRoot, mark.agentID)
	assert.Equal(t, int64(2048), end.SourceOffset)
}

// Failure prevented: an unbound recording's marker kept the drained offset
// but no transcript, so the continuation could not apply it and repeated
// the drained turns.
func TestIdleMarkSettle_UnboundRecordingGetsTheTranscriptItRead(t *testing.T) {
	projectRoot := setupIdleMarkProject(t)
	mark := &idleMark{root: projectRoot, agentID: "OxSettle3", end: session.IdleEnd{SessionID: "ses_idle"}}
	require.NoError(t, session.MarkIdleEnded(projectRoot, mark.agentID, mark.end))
	require.NoError(t, mark.settle(nativeRead{File: "/t/found.jsonl", Offset: 512, Done: true}, true))
	end, ok := session.IdleEnded(projectRoot, mark.agentID)
	require.True(t, ok)
	assert.Equal(t, "/t/found.jsonl", end.SessionFile)
	assert.Equal(t, int64(512), end.SourceOffset)
}

// Failure prevented: the NothingSaved rewrite failed, the recording was
// cleared anyway, and the next prompt linked to a session that saved nothing.
func TestIdleMarkSettle_NothingSavedRewriteFailureKeepsTheRecording(t *testing.T) {
	mark := &idleMark{root: t.TempDir(), agentID: "OxSettle2", end: session.IdleEnd{SessionID: "ses_idle"}}
	assert.Error(t, mark.settle(nativeRead{}, false), "no repo ID: the marker cannot be rewritten")
	assert.NoError(t, mark.settle(nativeRead{}, true))
}

func setupIdleMarkProject(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	projectRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, ".sageox"), 0o755))
	cfg := `{"config_version":"2","repo_id":"repo_idle_mark_test"}`
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, ".sageox", "config.json"), []byte(cfg), 0o644))
	return projectRoot
}

// An idle recording that cannot be read is retried, never finalized blind.
func TestIdleFinalize_UnreadableRecordingRetries(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "gone.json")
	assert.Error(t, oweIdleTail(missing))
	_, err := markIdleEnded(missing, dir)
	assert.Error(t, err)
	garbled := filepath.Join(dir, recordingMarker)
	require.NoError(t, os.WriteFile(garbled, []byte("{"), 0o600))
	assert.Error(t, oweIdleTail(garbled))
}

// A transcript path that names no regular file has no tail to drain.
func TestOweIdleTail_TranscriptThatIsNotAFileOwesNothing(t *testing.T) {
	recPath := filepath.Join(t.TempDir(), recordingMarker)
	body := `{"session_id":"ses_idle","session_file":"` + t.TempDir() + `","final_drain_pending":true}`
	require.NoError(t, os.WriteFile(recPath, []byte(body), 0o600))
	require.NoError(t, oweIdleTail(recPath))
	data, err := os.ReadFile(recPath)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "final_drain_pending")
}

// A marker with neither hook nor start time is idle since it was written.
func TestIdleSince_FallsBackToTheMarkerTime(t *testing.T) {
	recPath := writeLiveOwnerMarker(t, "claude-code", time.Now(), nil)
	info, err := os.Stat(recPath)
	require.NoError(t, err)
	assert.Less(t, idleSince(time.Time{}, nil, info), time.Minute)
}

// A withdrawn mark leaves no marker for the next prompt; a nil one is a
// no-op, and a failed offset rewrite after a save is not an error.
func TestIdleMark_WithdrawAndNil(t *testing.T) {
	projectRoot := setupIdleMarkProject(t)
	mark := &idleMark{root: projectRoot, agentID: "OxWithdraw1", end: session.IdleEnd{SessionID: "ses_idle"}}
	require.NoError(t, session.MarkIdleEnded(projectRoot, mark.agentID, mark.end))
	mark.withdraw()
	_, ok := session.IdleEnded(projectRoot, mark.agentID)
	assert.False(t, ok, "a withdrawn mark is gone")

	var none *idleMark
	none.withdraw()
	assert.NoError(t, none.settle(nativeRead{Done: true}, false))

	unwritable := &idleMark{root: t.TempDir(), agentID: "OxSettle4", end: session.IdleEnd{SessionID: "ses_idle"}}
	assert.NoError(t, unwritable.settle(nativeRead{File: "/t/x.jsonl", Offset: 5, Done: true}, true),
		"the marker written before the drain still holds; repeated turns beat lost ones")
}

// A prime can continue an Amp thread, and name its new owner, between detect
// and the reclaim. Clearing it then would drop the thread's later turns.
func TestStillStale_DeadOwnerReplacedUnderTheLock(t *testing.T) {
	hourAgo := time.Now().Add(-time.Hour)
	recPath := filepath.Join(t.TempDir(), ".recording.json")
	write := func(pid int) {
		data, err := json.Marshal(session.RecordingState{AdapterName: "amp", ParentPID: pid, StartedAt: hourAgo})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(recPath, data, 0o600))
	}
	write(99999999)
	assert.True(t, stillStale(recPath, stalenessPIDDead, nil, slog.Default()))

	write(os.Getpid())
	assert.False(t, stillStale(recPath, stalenessPIDDead, nil, slog.Default()))
}

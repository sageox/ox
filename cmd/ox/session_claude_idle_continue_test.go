package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Customer promise (sageox/ox#2115): a Claude desktop app session left open
// in the sidebar reaches the Ledger, and a turn I take in it later is
// recorded too. The app keeps the session's process alive and sends no
// SessionEnd, and no new SessionStart when the conversation resumes.
//
// Failures prevented: the daemon treated the live process as proof the
// recording was active and never finalized it; and once finalized, every
// later turn's hook found no recording and captured nothing.
func TestClaudeDesktopIdleSession_IsFinalizedAndItsNextPromptContinuesIt(t *testing.T) {
	r := newClaudeRecordingFixture(t)
	const native = "6b0c1f0e-2115-4d6a-9c3e-0d1e2f3a4b5c"
	r.write(native, r.title(native))
	agentID := r.prime(native)
	earlier := time.Now().UTC()
	r.append(native,
		r.turn(native, "user", "FIRST-PROMPT: add a retry budget", earlier),
		r.turn(native, "assistant", "FIRST-REPLY: budget added", earlier.Add(time.Second)),
		`{"type":"ai-title","aiTitle":"Add a retry budget","sessionId":"`+native+`"}`)
	r.afterTool(agentID)
	first := r.recording(agentID)
	require.NotNil(t, first)
	// a reply Claude wrote after the last capture still belongs to this session
	r.append(native, r.turn(native, "assistant", "FIRST-TAIL: and a test for it", earlier.Add(2*time.Second)))

	// the app's process lives on, and no hook has fired for a day (the turns'
	// own times stay close, so only the byte boundary keeps them apart)
	dayAgo := time.Now().UTC().Add(-25 * time.Hour)
	require.NoError(t, session.UpdateRecordingStateForAgent(r.projectRoot, agentID, func(s *session.RecordingState) {
		s.ParentPID = os.Getpid()
		s.ParentStartTime = session.ParentStartTimeOf(os.Getpid())
		s.StartedAt = dayAgo
		s.LastHookAt = &dayAgo
	}))

	items, err := agentwork.NewSessionFinalizeHandlerForTest(slog.Default()).Detect(r.ledgerPath)
	require.NoError(t, err)
	name := session.GetSessionName(first.SessionPath)
	queued := false
	for _, item := range items {
		queued = queued || strings.Contains(item.DedupKey, name)
	}
	assert.True(t, queued, "the idle session is queued for finalize: %+v", items)
	assert.Nil(t, r.recording(agentID), "the idle recording is finalized while its owner lives")
	raw, err := os.ReadFile(filepath.Join(first.SessionPath, "raw.jsonl"))
	require.NoError(t, err)
	assert.Contains(t, string(raw), "FIRST-PROMPT", "the finalized recording holds the turns before the idle spell")
	assert.Contains(t, string(raw), "FIRST-TAIL", "the finalized recording drains the reply written after its last capture")

	// the conversation resumes in the same process: no SessionStart, a prompt
	marker := &SessionMarker{AgentID: agentID, AgentSessionID: native, RecordingSessionID: first.SessionID}
	stdin, err := json.Marshal(map[string]string{"session_id": native, "transcript_path": filepath.Join(r.bucket, native+".jsonl"),
		"hook_event_name": "UserPromptSubmit", "prompt": "SECOND-PROMPT: now cap it per host"})
	require.NoError(t, err)
	prompt := &HookContext{Phase: phasePrompt, AgentType: "claude-code", ProjectRoot: r.projectRoot, Marker: marker,
		Input: &agentx.HookInput{SessionID: native, RawBytes: stdin}}
	require.NoError(t, handlePrompt(prompt))
	now := time.Now().UTC()
	r.append(native,
		r.turn(native, "user", "SECOND-PROMPT: now cap it per host", now),
		r.turn(native, "assistant", "SECOND-REPLY: capped per host", now.Add(time.Second)))
	r.afterTool(agentID)

	second := r.recording(agentID)
	require.NotNil(t, second, "the next prompt starts a recording")
	assert.NotEqual(t, first.SessionID, second.SessionID)
	assert.Equal(t, first.SessionID, second.ContinuedFromSessionID, "the new recording continues the finalized one")
	assert.Equal(t, 1, second.PromptsSeen, "the prompt that opened the continuation is counted on it")
	assert.NotEmpty(t, second.LastTitleSHA256, "the title in effect at the boundary is not new to the continuation")
	assert.Equal(t, second.StartTitleSHA256, second.LastTitleSHA256)
	r.requireCaptured(agentID, []string{"SECOND-PROMPT", "SECOND-REPLY"}, []string{"FIRST-PROMPT", "FIRST-REPLY", "FIRST-TAIL"})

	// a later prompt in the continued recording starts nothing new
	require.NoError(t, handlePrompt(prompt))
	assert.Equal(t, second.SessionID, r.recording(agentID).SessionID)
}

// The daemon writes the idle end marker before it clears the ended recording.
// A prompt that lands in between must leave the marker for the next prompt,
// or nothing ever restarts capture.
func TestClaudeIdleEnd_PromptDuringFinalizeKeepsTheMarker(t *testing.T) {
	r := newClaudeRecordingFixture(t)
	const native = "7c1d2e3f-2115-4d6a-9c3e-0d1e2f3a4b5c"
	r.write(native, r.title(native))
	agentID := r.prime(native)
	first := r.recording(agentID)
	require.NotNil(t, first)
	require.NoError(t, session.MarkIdleEnded(r.projectRoot, agentID, session.IdleEnd{SessionID: first.SessionID}))

	require.NoError(t, handlePrompt(r.idlePrompt(agentID, native, first.SessionID)))
	_, kept := session.IdleEnded(r.projectRoot, agentID)
	assert.True(t, kept, "the ended recording is still being cleared; its marker stays")
	assert.Equal(t, first.SessionID, r.recording(agentID).SessionID)
}

func (r *claudeRecordingFixture) idlePrompt(agentID, native, recordingSessionID string) *HookContext {
	r.t.Helper()
	stdin, err := json.Marshal(map[string]string{"session_id": native, "transcript_path": filepath.Join(r.bucket, native+".jsonl"), "hook_event_name": "UserPromptSubmit"})
	require.NoError(r.t, err)
	marker := &SessionMarker{AgentID: agentID, AgentSessionID: native, RecordingSessionID: recordingSessionID}
	return &HookContext{Phase: phasePrompt, AgentType: "claude-code", ProjectRoot: r.projectRoot, Marker: marker,
		Input: &agentx.HookInput{SessionID: native, RawBytes: stdin}}
}

// A coworker's explicit stop outranks an idle end marker, whenever the marker
// was written: the next prompt never restarts a recording they stopped.
func TestClaudeIdleEnd_ExplicitStopIsNeverContinued(t *testing.T) {
	r := newClaudeRecordingFixture(t)
	const native = "8d2e3f40-2115-4d6a-9c3e-0d1e2f3a4b5c"
	r.write(native, r.title(native))
	agentID := r.prime(native)
	first := r.recording(agentID)
	require.NotNil(t, first)
	require.NoError(t, session.ClearRecordingStateAt(first.SessionPath, first.SessionID))
	end := session.IdleEnd{SessionID: first.SessionID}

	require.NoError(t, session.MarkIdleEnded(r.projectRoot, agentID, end))
	require.NoError(t, session.MarkExplicitStop(r.projectRoot, agentID))
	_, ok := session.IdleEnded(r.projectRoot, agentID)
	assert.False(t, ok, "a stop clears the idle end marker")

	require.NoError(t, session.MarkIdleEnded(r.projectRoot, agentID, end))
	require.NoError(t, handlePrompt(r.idlePrompt(agentID, native, first.SessionID)))
	assert.Nil(t, r.recording(agentID), "a marker written after the stop restarts nothing")
	_, ok = session.IdleEnded(r.projectRoot, agentID)
	assert.False(t, ok)
}

// A prompt that lands once the recording is past the idle threshold but before
// the daemon's pass marks it active, so the daemon keeps it for this turn.
func TestClaudeIdleEnd_PromptBeforeFinalizeKeepsTheRecording(t *testing.T) {
	r := newClaudeRecordingFixture(t)
	const native = "9e3f4051-2115-4d6a-9c3e-0d1e2f3a4b5c"
	r.write(native, r.title(native))
	agentID := r.prime(native)
	first := r.recording(agentID)
	require.NotNil(t, first)
	dayAgo := time.Now().Add(-25 * time.Hour).UTC()
	require.NoError(t, session.UpdateRecordingStateAt(first.SessionPath, first.SessionID, func(s *session.RecordingState) {
		s.StartedAt = dayAgo
		s.LastHookAt = &dayAgo
	}))

	require.NoError(t, handlePrompt(r.idlePrompt(agentID, native, first.SessionID)))
	got := r.recording(agentID)
	require.NotNil(t, got)
	require.NotNil(t, got.LastHookAt)
	assert.Less(t, got.IdleFor(), time.Minute, "the prompt counts as activity")
}

// A marker a repository or Ledger writer planted is never what a prompt
// writes to: only this machine's own recording is marked active.
func TestClaudePrompt_NeverWritesAPlantedRecording(t *testing.T) {
	r := newClaudeRecordingFixture(t)
	const agentID = "OxPlnt1"
	dir := filepath.Join(r.projectRoot, "sessions", "2099-01-01T00-00-someone-"+agentID)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	planted, err := json.Marshal(session.RecordingState{AgentID: agentID, SessionID: "ses_forged", SessionPath: dir, AdapterName: "claude-code", StartedAt: time.Now()})
	require.NoError(t, err)
	recPath := filepath.Join(dir, ".recording.json")
	require.NoError(t, os.WriteFile(recPath, planted, 0o600))

	touchRecordingOnPrompt(&HookContext{AgentType: "claude-code", ProjectRoot: r.projectRoot}, agentID)
	after, err := os.ReadFile(recPath)
	require.NoError(t, err)
	assert.Equal(t, string(planted), string(after))
}

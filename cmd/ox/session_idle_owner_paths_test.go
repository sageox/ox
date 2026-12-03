//go:build !short

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sageox/ox#2115: `ox session status` text output says why an open, idle
// Claude session is not on the Ledger yet, for one recording and for several.
func TestRunSessionStatus_IdleOwnerNotice(t *testing.T) {
	t.Setenv(config.EnvSessionRecording, config.SessionRecordingAuto)
	projectRoot := pauseResumeProject(t)
	t.Chdir(projectRoot)
	t.Setenv("SAGEOX_AGENT_ID", "")
	idle := startNoticeRecording(t, projectRoot, "OxIdlSt1")
	threeHoursAgo := time.Now().UTC().Add(-3 * time.Hour)
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, idle.AgentID, func(s *session.RecordingState) {
		s.ParentPID = os.Getpid()
		s.ParentStartTime = session.ParentStartTimeOf(os.Getpid())
		s.LastHookAt = &threeHoursAgo
		s.WorkspacePath = projectRoot
		s.PublishingMode = config.SessionPublishingAuto
	}))

	text := captureStdoutForPlanCLI(t, func() { require.NoError(t, runSessionStatusText(t)) })
	assert.Contains(t, text, "next prompt continues it", "one recording")

	startNoticeRecording(t, projectRoot, "OxIdlSt2")
	text = captureStdoutForPlanCLI(t, func() { require.NoError(t, runSessionStatusText(t)) })
	assert.Contains(t, text, "next prompt continues it", "several recordings")
}

// Only the transcript this hook names, holding the ended recording's bytes,
// binds the continuation's start; anything else binds nothing.
func TestBindContinuationStart_OnlyTheNamedTranscript(t *testing.T) {
	projectRoot := t.TempDir()
	ctx := &HookContext{ProjectRoot: projectRoot, Input: &agentx.HookInput{RawBytes: []byte(`{}`)}}
	bindContinuationStart(ctx, "OxBind1", session.IdleEnd{SessionFile: "/t/a.jsonl", SourceOffset: 10})

	missing := filepath.Join(t.TempDir(), "gone.jsonl")
	stdin, err := json.Marshal(map[string]string{"transcript_path": missing})
	require.NoError(t, err)
	ctx.Input.RawBytes = stdin
	bindContinuationStart(ctx, "OxBind1", session.IdleEnd{SessionFile: missing, SourceOffset: 10})

	state, err := session.LoadRecordingStateForAgent(projectRoot, "OxBind1")
	require.NoError(t, err)
	assert.Nil(t, state)
}

// In manual mode an idle end marker starts nothing: only auto mode records
// without being asked.
func TestClaudeIdleEnd_ManualModeStartsNothing(t *testing.T) {
	r := newClaudeRecordingFixture(t)
	const native = "9e3f4051-2115-4d6a-9c3e-0d1e2f3a4b5c"
	r.write(native, r.title(native))
	agentID := r.prime(native)
	first := r.recording(agentID)
	require.NotNil(t, first)
	require.NoError(t, session.ClearRecordingStateAt(first.SessionPath, first.SessionID))
	require.NoError(t, session.MarkIdleEnded(r.projectRoot, agentID, session.IdleEnd{SessionID: first.SessionID}))
	t.Setenv(config.EnvSessionRecording, config.SessionRecordingManual)

	require.NoError(t, handlePrompt(r.idlePrompt(agentID, native, first.SessionID)))
	assert.Nil(t, r.recording(agentID))
}

// Another recording already running makes an idle end marker moot.
func TestClaudeIdleEnd_AnotherRecordingClearsTheMarker(t *testing.T) {
	r := newClaudeRecordingFixture(t)
	const native = "af405162-2115-4d6a-9c3e-0d1e2f3a4b5c"
	r.write(native, r.title(native))
	agentID := r.prime(native)
	current := r.recording(agentID)
	require.NotNil(t, current)
	require.NoError(t, session.MarkIdleEnded(r.projectRoot, agentID, session.IdleEnd{SessionID: "ses_an_older_recording"}))

	require.NoError(t, handlePrompt(r.idlePrompt(agentID, native, current.SessionID)))
	_, kept := session.IdleEnded(r.projectRoot, agentID)
	assert.False(t, kept)
	assert.Equal(t, current.SessionID, r.recording(agentID).SessionID)
}

package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- SessionEnd hook tests ---
//
// handleEnd auto-finalizes the active recording when the calling agent exits.
// Without it, sessions only finalize via manual `ox session stop` (rarely used)
// or the daemon's 24h stale-recording sweep — leaving recordings stranded for
// up to a day in the common case where the user just closes their agent.
//
// The handler must be:
//   1. idempotent — SessionEnd can fire multiple times (window close, debugger
//      reattach, IDE reload). Only the first call should mark StoppedAt and
//      dispatch finalization.
//   2. graceful — if no recording exists or it's already finalized, no error.
//   3. delegated-only — at SessionEnd the calling agent process is gone, so
//      inline summarization (which whispers a prompt back to the agent) has
//      no agent to whisper to. Routing through the daemon IPC is the only
//      viable mode in this window. The handler does not consult
//      `agent.summarizer`; it always dispatches via daemon.

// setupEndHookProject is setupTestProject with the Claude Code adapter
// registered: SessionEnd's own drain then finds no transcript, so it drained
// all there was. A missing adapter would leave the tail owed instead.
func setupEndHookProject(t *testing.T) (string, string) {
	t.Helper()
	adapters.Register(&testClaudeCodeAdapter{})
	t.Cleanup(func() { adapters.Unregister("claude-code") })
	return setupTestProject(t)
}

// TestHandleEnd_FinalizesActiveRecording verifies that handleEnd marks the
// recording as stopped on the first call.
// Failure prevented: user closes their agent, recording sits unfinalized in
// the cache for up to 24h until the daemon's anti-entropy sweep notices.
func TestHandleEnd_FinalizesActiveRecording(t *testing.T) {
	projectRoot, repoID := setupEndHookProject(t)

	agentID := "OxEndTest"
	createActiveRecording(t, projectRoot, repoID, agentID)

	loaded, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.Nil(t, loaded.StoppedAt, "precondition: StoppedAt nil before end")

	ctx := &HookContext{
		Phase:       phaseEnd,
		AgentType:   "claude-code",
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}
	require.NoError(t, handleEnd(ctx))

	// recording state should be cleared (so subsequent ox calls don't see a
	// zombie active recording). LoadRecordingStateForAgent returns nil with
	// no error when the state file doesn't exist.
	cleared, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	assert.Nil(t, cleared, "handleEnd must clear recording state after dispatch")
}

// TestHandleEnd_Idempotent_NoStateAfterFirstCall verifies that handleEnd is
// safe to call multiple times — the first call clears state, subsequent calls
// are no-ops.
// Failure prevented: SessionEnd fires twice (e.g., on IDE reload), the second
// call double-dispatches to the daemon or corrupts state.
func TestHandleEnd_Idempotent_NoStateAfterFirstCall(t *testing.T) {
	projectRoot, repoID := setupEndHookProject(t)

	agentID := "OxEndIdem"
	createActiveRecording(t, projectRoot, repoID, agentID)

	ctx := &HookContext{
		Phase:       phaseEnd,
		AgentType:   "claude-code",
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}

	// fire SessionEnd 3 times in a row — handler must not error on any
	for i := 0; i < 3; i++ {
		require.NoErrorf(t, handleEnd(ctx), "handleEnd call %d should not error", i+1)
	}

	cleared, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	assert.Nil(t, cleared, "recording state should remain cleared after multiple end calls")
}

// TestHandleEnd_AlreadyStopped_NoOp verifies that handleEnd respects an
// already-set StoppedAt and does not redispatch.
// Failure prevented: a recording explicitly stopped via `ox session stop` is
// then re-finalized when SessionEnd subsequently fires, racing with the
// inline-mode finalization that's already in flight.
func TestHandleEnd_AlreadyStopped_NoOp(t *testing.T) {
	projectRoot, repoID := setupEndHookProject(t)

	agentID := "OxEndAlreadyStopped"
	createActiveRecording(t, projectRoot, repoID, agentID)

	earlier := time.Now().Add(-1 * time.Minute)
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, agentID, func(s *session.RecordingState) {
		s.StoppedAt = &earlier
	}))

	ctx := &HookContext{
		Phase:       phaseEnd,
		AgentType:   "claude-code",
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}
	require.NoError(t, handleEnd(ctx))

	// state must remain (was not cleared) and StoppedAt must remain pinned to
	// the original timestamp — the no-op path skipped both clear and re-stamp.
	loaded, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, loaded, "already-stopped recording state should not be cleared by no-op end")
	require.NotNil(t, loaded.StoppedAt)
	assert.WithinDuration(t, earlier, *loaded.StoppedAt, time.Second,
		"already-set StoppedAt must not be overwritten")
}

// TestHandleEnd_NoRecording_NoError verifies that handleEnd gracefully handles
// the case where no recording exists for the agent (e.g., the agent exited
// before ever starting a session).
func TestHandleEnd_NoRecording_NoError(t *testing.T) {
	projectRoot, _ := setupEndHookProject(t)

	ctx := &HookContext{
		Phase:       phaseEnd,
		AgentType:   "claude-code",
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: "OxEndNoRec"},
	}
	assert.NoError(t, handleEnd(ctx))
}

// TestHandleEnd_NoAgentID_NoError verifies that handleEnd is a silent no-op
// when there's no agent ID to identify the recording.
func TestHandleEnd_NoAgentID_NoError(t *testing.T) {
	ctx := &HookContext{
		Phase:       phaseEnd,
		AgentType:   "claude-code",
		ProjectRoot: t.TempDir(),
	}
	assert.NoError(t, handleEnd(ctx))
}

// TestPhaseEnd_HasActiveBehavior verifies that the SessionEnd phase is wired
// into activePhaseBehavior — without this, the hook fires but dispatchPhase
// short-circuits and silently noops, which is exactly the bug this work fixes.
func TestPhaseEnd_HasActiveBehavior(t *testing.T) {
	assert.True(t, activePhaseBehavior[phaseEnd],
		"phaseEnd must be marked active so dispatchPhase routes it to handleEnd")
}

// A quarantined recording holds a captured prefix of a session known to span
// repositories. The agent exiting (SessionEnd) or the context being wiped
// (/clear) is the normal end of every session, so it must not finalize the
// prefix or remove the marker that carries the quarantine.
func TestQuarantinedRecordingSurvivesSessionEndAndClear(t *testing.T) {
	for _, tt := range []struct {
		name string
		end  func(t *testing.T, projectRoot, agentID string)
	}{
		{"session end", func(t *testing.T, projectRoot, agentID string) {
			ctx := &HookContext{Phase: phaseEnd, AgentType: "claude-code", ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}}
			require.NoError(t, handleEnd(ctx))
		}},
		{"clear", func(t *testing.T, projectRoot, agentID string) {
			ctx := &HookContext{Phase: phaseStart, AgentType: "claude-code", ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}}
			stopSessionForClear(ctx, agentID)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			projectRoot, repoID := setupEndHookProject(t)
			agentID := "OxQuarantineEnd"
			createActiveRecording(t, projectRoot, repoID, agentID)
			require.NoError(t, session.MarkSourceRejected(projectRoot, agentID))

			tt.end(t, projectRoot, agentID)

			kept := heldRecording(t, projectRoot, agentID)
			assert.True(t, kept.SourceRejected, "the quarantine marker must not be cleared")
			assert.Nil(t, kept.StoppedAt, "a quarantined recording must not be marked stopped, which hands it to finalization")
		})
	}
}

// Failure prevented: the /clear and SessionEnd hooks send the daemon a
// finalize request that bypasses its scan, so a manual-mode session is
// summarized and uploaded the moment the AI coworker exits (GH #1093).
func TestHookStop_HoldsManualSessionAndSendsNoFinalize(t *testing.T) {
	phases := []struct {
		name string
		stop func(projectRoot, agentID string)
	}{
		{"session end", func(projectRoot, agentID string) {
			_ = handleEnd(&HookContext{Phase: phaseEnd, AgentType: "claude-code", ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}})
		}},
		{"clear", func(projectRoot, agentID string) {
			stopSessionForClear(&HookContext{Phase: phaseStart, AgentType: "claude-code", ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}}, agentID)
		}},
	}
	modes := []struct {
		name, env, recorded string
		held                bool
	}{
		{"manual now", "manual", "", true},
		{"manual recorded at start", "", "manual", true},
		{"auto (control)", "auto", "auto", false},
	}
	for _, ph := range phases {
		for _, m := range modes {
			t.Run(ph.name+"/"+m.name, func(t *testing.T) {
				projectRoot, repoID := setupEndHookProject(t)
				t.Setenv("OX_USER_CONFIG", filepath.Join(t.TempDir(), "absent.yaml"))
				t.Setenv("OX_SESSION_PUBLISHING", m.env)
				agentID := "OxHookHold"
				createActiveRecording(t, projectRoot, repoID, agentID)
				require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, agentID, func(s *session.RecordingState) {
					s.PublishingMode = m.recorded
				}))
				state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
				require.NoError(t, err)

				sent := 0
				orig := sendHookFinalizeIPC
				sendHookFinalizeIPC = func(daemon.SessionFinalizeIPCPayload) error { sent++; return nil }
				t.Cleanup(func() { sendHookFinalizeIPC = orig })

				ph.stop(projectRoot, agentID)

				assert.Equal(t, m.held, session.IsHeld(state.SessionPath), "hold marker")
				if m.held {
					assert.Zero(t, sent, "a held session must not be handed to the daemon")
				} else {
					assert.Equal(t, 1, sent, "an auto-mode session is still handed to the daemon")
				}
			})
		}
	}
}

// Failure prevented: a hold that cannot be recorded at /clear or SessionEnd
// still clears the recording, so the folder looks like an orphan the daemon
// summarizes and publishes (GH #1093).
func TestHookStop_HoldFailureKeepsTheRecording(t *testing.T) {
	for _, phase := range []string{"session end", "clear"} {
		t.Run(phase, func(t *testing.T) {
			projectRoot, repoID := setupEndHookProject(t)
			t.Setenv("OX_USER_CONFIG", filepath.Join(t.TempDir(), "absent.yaml"))
			t.Setenv("OX_SESSION_PUBLISHING", "manual")
			agentID := "OxHoldFail"
			createActiveRecording(t, projectRoot, repoID, agentID)
			state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
			require.NoError(t, err)
			require.False(t, state.RecordedManualPublishing(), "precondition: recording started in auto mode")

			sent := 0
			origIPC := sendHookFinalizeIPC
			sendHookFinalizeIPC = func(daemon.SessionFinalizeIPCPayload) error { sent++; return nil }
			t.Cleanup(func() { sendHookFinalizeIPC = origIPC })
			origHold := writeSessionHold
			writeSessionHold = func(string, session.HoldReason, string) error { return errors.New("disk full") }
			t.Cleanup(func() { writeSessionHold = origHold })

			ctx := &HookContext{AgentType: "claude-code", ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}}
			if phase == "clear" {
				ctx.Phase = phaseStart
				stopSessionForClear(ctx, agentID)
				assert.Nil(t, ctx.ClearNotice, "no notice may claim the session was finalized")
			} else {
				ctx.Phase = phaseEnd
				require.ErrorContains(t, handleEnd(ctx), "disk full", "SessionEnd must report a hold it could not record")
			}

			kept, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
			require.NoError(t, err)
			require.NotNil(t, kept, "the recording must survive for recovery")
			assert.NotNil(t, kept.StoppedAt, "capture has ended")
			assert.False(t, session.IsHeld(state.SessionPath))
			assert.Zero(t, sent, "a session meant to be held is never handed to the daemon")
			// Daemon recovery reads only the recorded mode: a kept recording that
			// still said auto would be reclaimed and published.
			assert.True(t, kept.RecordedManualPublishing(), "the kept recording must carry the manual choice")
		})
	}
}

// Failure prevented: 'session stop' holds a recording started in auto mode
// (the coworker switched to manual mid-session), the hold write fails, and the
// kept recording still says auto. Once its AI coworker exits, daemon recovery
// reads that and publishes the session.
func TestHoldStoppedSession_FailedHoldStillRecordsManual(t *testing.T) {
	projectRoot, repoID := setupEndHookProject(t)
	agentID := "OxStpAu"
	createActiveRecording(t, projectRoot, repoID, agentID)
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.False(t, state.RecordedManualPublishing(), "precondition: recording started in auto mode")

	origHold := writeSessionHold
	writeSessionHold = func(string, session.HoldReason, string) error { return errors.New("disk full") }
	t.Cleanup(func() { writeSessionHold = origHold })

	require.ErrorContains(t, holdStoppedSession(&agentSessionResult{}, state, state.SessionPath, "session_stop"), "disk full")

	kept, err := session.ReadRecordingStateFile(state.SessionPath)
	require.NoError(t, err)
	require.NotNil(t, kept, "the recording is kept for recovery")
	assert.True(t, kept.RecordedManualPublishing(), "the kept recording must carry the manual choice")

	// what daemon recovery does with it: hold, not publish
	writeSessionHold = origHold
	require.NoError(t, session.HoldRecordedManual(kept, "daemon_recovery"))
	assert.True(t, session.IsHeld(state.SessionPath))
}

// TestHandleEnd_DrainsTranscriptOfKilledTurn: Claude Code killed mid-turn
// writes the prompt and the in-flight tool call to its transcript, then fires
// only SessionEnd — no Stop, no PostToolUse for that call.
// Failure prevented: raw.jsonl closes holding only its header, the daemon
// skips it as header-only, and the session never reaches the Ledger (ox#1825).
func TestHandleEnd_DrainsTranscriptOfKilledTurn(t *testing.T) {
	projectRoot, agentID, sourceFile := setupHandleAfterToolTest(t)
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	rawPath := filepath.Join(state.SessionPath, "raw.jsonl")

	now := time.Now().Add(time.Second)
	ts := now.Format(time.RFC3339Nano)
	appendClaudeEntries(t, sourceFile, now,
		`{"type":"user","timestamp":"`+ts+`","message":{"role":"user","content":"Run sleep 120"}}`,
	)

	require.NoError(t, handleEnd(&HookContext{
		Phase:       phaseEnd,
		AgentType:   "claude-code",
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}))

	var contents []any
	for _, line := range readJSONLEntries(t, rawPath) {
		if line["type"] != "header" && line["type"] != "footer" {
			contents = append(contents, line["content"])
		}
	}
	assert.Equal(t, []any{"Run sleep 120"}, contents)
}

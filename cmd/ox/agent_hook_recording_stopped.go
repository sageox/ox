package main

import (
	"fmt"
	"io"
	"log/slog"

	"github.com/sageox/ox/internal/session"
)

// emitRecordingStoppedNotice tells the agent, once, that the recording ox
// started for it is gone although nobody stopped it, and how to start again
// (sageox/ox#1066). Before this, a recording that ended under a live
// conversation (a crash, or a cleanup that took the owner for dead) left the
// coworker working unrecorded with no sign of it.
//
// It runs at UserPromptSubmit, the one Claude Code channel whose stdout reaches
// the model, and checks the recording at that moment, so a recording that has
// already resumed is never announced as stopped. Every intended end (explicit
// stop, abort, the agent's own exit) clears the live note first, and every
// start writes a fresh one, so each later silent stop is announced too. An idle
// end keeps the note: its marker silences the notice until the continuation
// starts a new recording, and a withdrawn idle stop keeps the recording live.
// The text is a fixed template: the note is read from disk and must never put
// free text in front of the model.
func emitRecordingStoppedNotice(w io.Writer, projectRoot, agentID string) {
	if projectRoot == "" || agentID == "" {
		return
	}
	sessionID, ok := session.RecordingLive(projectRoot, agentID)
	if !ok {
		return
	}
	// intended ends have their own paths; leave their markers to them
	if session.HasExplicitStop(projectRoot, agentID) {
		return
	}
	if _, idle := session.IdleEnded(projectRoot, agentID); idle {
		return
	}
	markers, err := session.LoadRecordingMarkers(projectRoot)
	if err != nil {
		slog.Debug("hook: recording-stopped notice skipped, recordings unreadable", "agent_id", agentID, "error", err)
		return
	}
	for _, m := range markers {
		// still there: running, stopping, paused or held back (which has its
		// own notice)
		if m.State.SessionID == sessionID {
			return
		}
		// another recording this machine started for the agent: it restarted.
		// An old held, superseded or recovery-only one does not count, or it
		// would keep later stops silent.
		if m.Started && m.State.AgentID == agentID && !m.State.SourceRejected && !m.State.Superseded && !m.State.OwesTailToRecovery() {
			return
		}
	}
	// cleared before it is written: a note that cannot be removed stays silent
	// rather than repeating on every prompt
	session.ClearRecordingLive(projectRoot, agentID)
	if _, still := session.RecordingLive(projectRoot, agentID); still {
		slog.Warn("hook: recording-stopped notice not given, could not clear its note", "agent_id", agentID)
		return
	}
	slog.Info("hook: recording stopped without a stop", "agent_id", agentID, "session_id", sessionID)
	fmt.Fprintf(w, "<system-reminder>[ox] Recording stopped: the session recording for this AI coworker ended although nobody stopped it, so this conversation is no longer recorded. Tell the user now. To record again, run 'ox agent %s session start'.</system-reminder>\n", agentID)
}

package main

import (
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/claudesource"
)

// emitHeldBackNotice tells the agent, once, that its session is held back on
// this machine, why, and how to fix it. A hook that rejects the transcript
// source quarantines the recording and returns success, so without this the
// coworker learns it only from `ox session status` or `ox doctor`, hours later
// (sageox/ox#2083).
//
// It runs at UserPromptSubmit, the one Claude Code channel whose stdout reaches
// the model, and asks the agent to pass the notice on: the hook has no channel
// of its own to the person. The notice is marked as given before it is written,
// so a state that cannot be saved stays silent rather than repeating on every
// prompt. Fail-open: any error leaves the prompt untouched.
func emitHeldBackNotice(w io.Writer, projectRoot, agentID string) {
	if projectRoot == "" || agentID == "" {
		return
	}
	held, err := session.LoadQuarantinedRecordingsForAgent(projectRoot, agentID)
	if err != nil {
		slog.Debug("hook: held-back notice skipped, quarantine unreadable", "agent_id", agentID, "error", err)
		return
	}
	for _, state := range held {
		if state.SourceRejectedNoticed || state.SourceRejectedReason == "" {
			continue
		}
		if err := session.MarkSourceRejectedNoticed(state.SessionPath, state.SessionID); err != nil {
			slog.Warn("hook: held-back notice not given, could not mark it as given", "agent_id", agentID, "error", err)
			return
		}
		fmt.Fprintf(w, "<system-reminder>%s</system-reminder>\n", heldBackNotice(agentID, state.SourceRejectedReason))
		return
	}
}

// tagSafe keeps a folder name from closing the system-reminder the notice rides
// in; quotes stay readable.
var tagSafe = strings.NewReplacer("<", "&lt;", ">", "&gt;")

// heldBackNotice words the notice for one quarantine reason. A reason that
// names a folder (ForeignCwdReason) gets the fix for that folder; any other
// ownership failure points at `ox doctor`.
func heldBackNotice(agentID, reason string) string {
	reason = strings.TrimPrefix(reason, claudesource.ErrUntrustedSource.Error()+": ")
	var sb strings.Builder
	sb.WriteString("[ox] This session is held back: it stays on this machine and is not uploaded to the team Ledger. ")
	// the reason carries a folder name from the transcript; it must not close the
	// system-reminder it is written into
	fmt.Fprintf(&sb, "Why: %s. Tell the user now. ", tagSafe.Replace(reason))
	if strings.HasPrefix(reason, claudesource.ForeignCwdReason) {
		sb.WriteString("A git checkout or project outside this repo counts as another project. " +
			"To keep this session, add that folder to the repo's .gitignore if it is a clone inside the repo, otherwise move the work out of it. Then run: ")
		fmt.Fprintf(&sb, "ox agent %s session recover --release-quarantine", agentID)
		return sb.String()
	}
	sb.WriteString("Run 'ox doctor' for the fix.")
	return sb.String()
}

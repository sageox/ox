package main

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"unicode"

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
//
// Only a recording ox on this machine started is announced. A marker in the
// Ledger's cache folder is writable by anyone with push access, and this text
// goes to the model as a system reminder; a planted marker must never reach it.
// For the same reason the notice is built from a fixed template: the stored
// reason supplies only the folder, quoted and bounded, never free text.
func emitHeldBackNotice(w io.Writer, projectRoot, agentID string) {
	if projectRoot == "" || agentID == "" {
		return
	}
	markers, err := session.LoadRecordingMarkers(projectRoot)
	if err != nil {
		slog.Debug("hook: held-back notice skipped, recordings unreadable", "agent_id", agentID, "error", err)
		return
	}
	var held []*session.RecordingState
	for _, m := range markers {
		if m.Started && m.State.SourceRejected && m.State.AgentID == agentID && !m.State.SourceRejectedNoticed {
			held = append(held, m.State)
		}
	}
	if len(held) == 0 {
		return
	}
	// newest first, the order `ox agent <id> session recover` picks from
	sort.SliceStable(held, func(i, j int) bool { return held[i].StartedAt.After(held[j].StartedAt) })
	state := held[0]
	// only the hook whose write marks the notice as given prints it
	if err := session.MarkSourceRejectedNoticed(state.SessionPath, state.SessionID, state.SourceRejectedReason); err != nil {
		if errors.Is(err, session.ErrAlreadyNoticed) {
			return
		}
		slog.Warn("hook: held-back notice not given, could not mark it as given", "agent_id", agentID, "error", err)
		return
	}
	fmt.Fprintf(w, "<system-reminder>%s</system-reminder>\n", heldBackNotice(agentID, session.GetSessionName(state.SessionPath), state.SourceRejectedReason))
}

// heldBackAskFirst is the line every held-back notice and 'ox doctor' give the
// AI coworker. Releasing a held session shares its work with the team, and
// discarding it cannot be undone: both are the person's decision.
const heldBackAskFirst = "Ask the user first; never release or discard a held session on your own."

// heldBackNotice words the notice for one held-back recording. A reason that
// names a folder (ForeignCwdReason) gets the way out for that folder; any other
// ownership failure, or none stored, points at `ox doctor`.
func heldBackNotice(agentID, sessionName, reason string) string {
	var sb strings.Builder
	// the recording is named: a held one can be announced while a newer one runs
	fmt.Fprintf(&sb, "[ox] Recording %s is held back: it stays on this machine, is not uploaded to the team Ledger, and waits for the user's review. Tell the user now. ", sessionName)
	cwd, ok := foreignCwdOf(reason)
	if !ok {
		sb.WriteString("Why: ox could not show that its transcript belongs only to this repo. ")
		sb.WriteString(heldBackAskFirst)
		sb.WriteString(" To see why, and how the user can release or discard it, run: ox doctor")
		return sb.String()
	}
	fmt.Fprintf(&sb, "Why: its transcript shows work in %s, which is not part of this repo. ", cwd)
	sb.WriteString(heldBackAskFirst + " ")
	fmt.Fprintf(&sb, "If the user says that work belongs to this repo, the user releases it with: ox agent %s session recover --release-quarantine %s (work in a folder that is an Ox project of its own stays separate). ", agentID, sessionName)
	fmt.Fprintf(&sb, "If it is another project, the session stays on this machine: the user keeps it, or discards it with: ox agent %s session abort %s.", agentID, sessionName)
	return sb.String()
}

// heldSessionsReminder is prime's reminder that held-back sessions wait for the
// person's review, given on every prime while any remain, those an older ox
// held back included. It names only a count and the command that lists them,
// never text from a marker. "" when none remain, or when they cannot be
// counted: the reminder never stops a prime.
func heldSessionsReminder(projectRoot string) string {
	held, err := session.CountHeldBackRecordings(projectRoot)
	if err != nil {
		slog.Debug("prime: held-back reminder skipped, recordings unreadable", "error", err)
		return ""
	}
	switch held {
	case 0:
		return ""
	case 1:
		return "[ox] 1 session is held back on this machine and waits for your review. It is not uploaded to the team Ledger. To see it, run: ox doctor"
	default:
		return fmt.Sprintf("[ox] %d sessions are held back on this machine and wait for your review. They are not uploaded to the team Ledger. To see them, run: ox doctor", held)
	}
}

// tagSafe keeps a folder name from closing the system-reminder the notice rides
// in. The ampersand goes first, so a name that already spells an entity stays
// distinguishable from the character it would stand for.
var tagSafe = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// foreignCwdOf returns the folder a ForeignCwdReason quarantine names, quoted
// and made safe to print. ok is false for any other reason, including text that
// does not parse as the reason ox writes.
func foreignCwdOf(reason string) (string, bool) {
	// the stop path wraps the reason in its own words, so it is found, not
	// expected at the start
	_, rest, found := strings.Cut(reason, claudesource.ForeignCwdReason+": ")
	if !found {
		return "", false
	}
	quoted, err := strconv.QuotedPrefix(rest)
	if err != nil {
		return "", false
	}
	cwd, err := strconv.Unquote(quoted)
	if err != nil || cwd == "" {
		return "", false
	}
	cwd = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, cwd)
	if runes := []rune(cwd); len(runes) > 200 {
		cwd = string(runes[:200]) + "..."
	}
	return tagSafe.Replace(strconv.Quote(cwd)), true
}

// ownerStillRunning answers, from a source other than a recording's recorded
// PID, whether an AI coworker's earlier process still runs: its agent instance
// names a live process that is not the one asking. The recorded PID can be a
// hook shell that is gone while the agent idles between prompts, so a recording
// is replaced only when this agrees it has exited (sageox/ox#2084).
//
// The asking process is left out because a successor conversation can reuse the
// coworker ID, and its own process is not evidence about the owner it would
// replace. The daemon's heartbeats are not used for the same reason: they are
// keyed by coworker ID alone, so the successor's SessionStart heartbeat, sent
// before prime runs, would read as the owner still being active.
func ownerStillRunning(projectRoot string, askingPID int) func(agentID string) bool {
	return func(agentID string) bool {
		store, err := getInstanceStore(projectRoot)
		if err != nil {
			return false
		}
		inst, err := store.Get(agentID)
		return err == nil && inst.ParentPID != askingPID && inst.IsProcessAlive()
	}
}

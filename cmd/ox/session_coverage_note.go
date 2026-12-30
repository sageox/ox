package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/ephemeral"
	"github.com/sageox/ox/internal/session/codexpaths"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/sageox/ox/internal/status"
)

// unrecordedUpload uploads what live recording missed.
const unrecordedUpload = "ox session import"

// unrecordedSessions is the note `ox status` shows about recent Claude Code and
// Codex sessions of this repository that ox did not record. It reads them now,
// so it needs neither telemetry nor the background count. It is nil when none
// were missed, or when it cannot tell: status never fails over it. readOnly
// says the coworker may not write this repository's Ledger.
func unrecordedSessions(ctx context.Context, root string, readOnly bool) (note *status.UnrecordedSessionsJSON) {
	defer func() {
		if r := recover(); r != nil {
			slog.Debug("unrecorded sessions note failed", "panic", r)
			note = nil
		}
	}()
	// An ephemeral machine keeps no record of what it uploaded, and with
	// recording off or manual an unrecorded session is a choice.
	if root == "" || ephemeral.IsEphemeral() || !config.ResolveSessionRecording(root).IsAuto() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	sessions, ledgerPresent, err := scanSessionCoverage(ctx, root, time.Now(), false)
	if err != nil {
		slog.Debug("unrecorded sessions note failed", "error", err)
		return nil
	}
	note = unrecordedNote(sessions, oxDirForNote(), filepath.Base(os.Getenv("SHELL")))
	uploadable := slices.ContainsFunc(sessions, func(c coverageSession) bool { return !c.recorded && !c.imported && !c.short })
	if note == nil {
		return nil
	}
	// ox session import takes none of them when all are too short, and refuses
	// without a Ledger here or the right to write it
	if !uploadable || !ledgerPresent || readOnly {
		note.UploadCommand = ""
	}
	if codexpaths.ProjectHookRoot(root) != root {
		forLinkedWorktree(note)
	}
	return note
}

// forLinkedWorktree corrects the Codex fixes for a linked worktree, where
// Codex reads project hooks from the main checkout: installing them here would
// change nothing.
func forLinkedWorktree(note *status.UnrecordedSessionsJSON) {
	for i := range note.Groups {
		g := &note.Groups[i]
		if g.Tool != string(nativeimport.AgentCodex) || g.Fix == "" {
			continue
		}
		switch g.Cause {
		case "hooks_not_installed":
			g.Command += " --user"
		case "hooks_untrusted":
			g.Fix = "Start Codex in the main checkout and, when it asks, trust the folder and the ox hooks. " +
				"If Codex's config.toml marks this worktree untrusted, remove that entry."
		}
	}
}

// The tools' names as a coworker knows them, in the order the note lists them.
var unrecordedTools = []struct {
	agent nativeimport.Agent
	name  string
}{{nativeimport.AgentClaude, "Claude Code"}, {nativeimport.AgentCodex, "Codex"}}

var unrecordedKinds = []string{"no_ox", "no_ox_desktop", "hooks_not_installed", "hooks_untrusted", "hooks_blocked", "ox_ran", "unknown"}

// unrecordedKind folds the causes that share a fix. The three ways a hook says
// it has no ox are one, except that the desktop app takes its PATH differently.
func unrecordedKind(s coverageSession) string {
	if strings.HasPrefix(s.cause, "ox_") && s.cause != "ox_ran" {
		if s.entrypoint == "claude-desktop" {
			return "no_ox_desktop"
		}
		return "no_ox"
	}
	return s.cause
}

// unrecordedNote groups the missed sessions by tool and reason. A group gets no
// fix once a later session of the same tool was recorded: it is fixed. Only
// fixes seen to work for that tool and cause are offered.
func unrecordedNote(sessions []coverageSession, oxDir, shell string) *status.UnrecordedSessionsJSON {
	type key struct {
		agent nativeimport.Agent
		kind  string
	}
	count, last := map[key]int{}, map[key]time.Time{}
	lastRecorded, lastRecordedDesktop := map[nativeimport.Agent]time.Time{}, map[nativeimport.Agent]time.Time{}
	for _, s := range sessions {
		if s.recorded {
			into := lastRecorded
			if s.entrypoint == "claude-desktop" {
				into = lastRecordedDesktop
			}
			if s.started.After(into[s.agent]) {
				into[s.agent] = s.started
			}
			continue
		}
		if s.imported {
			continue // uploaded since: nothing left to do
		}
		k := key{s.agent, unrecordedKind(s)}
		count[k]++
		if s.started.After(last[k]) {
			last[k] = s.started
		}
	}

	note := &status.UnrecordedSessionsJSON{WindowDays: int(sessionCoverageWindow.Hours() / 24), UploadCommand: unrecordedUpload}
	for _, tool := range unrecordedTools {
		for _, kind := range unrecordedKinds {
			k := key{tool.agent, kind}
			if count[k] == 0 {
				continue
			}
			group := status.UnrecordedGroupJSON{Tool: string(tool.agent), Cause: kind, Count: count[k]}
			// A terminal session recorded later says nothing about the desktop
			// app's PATH, and the other way round.
			fixedBy := lastRecorded[tool.agent]
			if kind == "no_ox_desktop" {
				fixedBy = lastRecordedDesktop[tool.agent]
			} else if d := lastRecordedDesktop[tool.agent]; kind != "no_ox" && d.After(fixedBy) {
				fixedBy = d
			}
			// The hooks_ causes describe the hooks as they are now: a recording from
			// before they went missing does not fix them.
			fixed := fixedBy.After(last[k]) && !strings.HasPrefix(kind, "hooks_")
			describeUnrecorded(&group, tool.agent, fixed, oxDir, shell)
			note.Count += group.Count
			note.Groups = append(note.Groups, group)
		}
	}
	if note.Count == 0 {
		return nil
	}
	return note
}

// describeUnrecorded writes a group's reason and, unless it is already fixed,
// its fix.
func describeUnrecorded(g *status.UnrecordedGroupJSON, agent nativeimport.Agent, fixed bool, oxDir, shell string) {
	var fix, command, after string
	pathLine := `export PATH="$PATH:` + oxDir + `"`
	// zsh reads ~/.zshenv however a tool was started
	zshenv := shell == "zsh" && oxDir != unnamedOxDir
	switch g.Cause {
	case "no_ox":
		if agent == nativeimport.AgentClaude {
			g.Reason = "Claude Code could not find ox on its PATH."
			fix = "Start Claude Code from a new terminal."
			after = "If `command -v ox` prints nothing there, first add " + oxDir + " to PATH."
			break
		}
		g.Reason = "Codex could not find ox on its PATH."
		// Codex hooks read ~/.zshenv however Codex was started.
		if zshenv {
			fix, command, after = "Add this line to ~/.zshenv:", pathLine, "Then start a new Codex session."
			break
		}
		fix = "Start Codex from a new terminal."
		after = "If `command -v ox` prints nothing there, first add " + oxDir + " to PATH."
	case "no_ox_desktop":
		g.Reason = "The Claude desktop app could not find ox on its PATH."
		if zshenv {
			fix, command, after = "Add this line to ~/.zshenv:", pathLine, "Then quit and reopen the Claude app."
			break
		}
		fix = "Check that a new terminal finds ox (`command -v ox`),"
		after = "then quit and reopen the Claude app."
	case "hooks_not_installed":
		if agent == nativeimport.AgentClaude {
			g.Reason = "ox's Claude Code hooks are not installed."
			fix, command, after = "Run:", "ox integrate install", "Then start a new session."
			break
		}
		g.Reason = "ox's Codex hooks are not installed."
		fix, command, after = "Run:", "ox integrate install --codex", "Then start Codex and trust the ox hooks when it asks."
	case "hooks_untrusted":
		g.Reason = "Codex has not trusted ox's hooks."
		fix = "Start Codex here and, when it asks, trust the folder and the ox hooks."
		after = "Or run /hooks in Codex. Then start a new session."
	case "hooks_blocked":
		g.Reason = "Codex has ox's hooks turned off or cannot load them."
		after = "`ox doctor` shows why."
	case "ox_ran":
		g.Reason = "ox ran in them but kept no recording."
	default:
		g.Reason = "ox cannot tell why."
	}
	if fixed {
		if g.Cause == "unknown" { // hooks are fine now, and nothing says why it was missed
			g.Reason = "Later sessions were recorded."
		} else {
			g.Reason += " Later sessions were recorded."
		}
		return
	}
	g.Fix, g.Command, g.After = fix, command, after
}

const unnamedOxDir = "ox's folder"

// oxDirForNote is the folder the coworker's own ox runs from. A folder whose
// name would change the meaning of a pasted shell line is not printed.
func oxDirForNote() string {
	path, err := exec.LookPath("ox")
	if err != nil {
		if path, err = os.Executable(); err != nil {
			return unnamedOxDir
		}
	}
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return unnamedOxDir
	}
	return usableOxDir(dir)
}

// usableOxDir is dir when a pasted `export PATH` line can name it, else
// unnamedOxDir. A colon would split it into two PATH entries.
func usableOxDir(dir string) string {
	if strings.ContainsFunc(dir, func(r rune) bool { return r < ' ' || r == 0x7f || strings.ContainsRune("\"'`$\\:", r) }) {
		return unnamedOxDir
	}
	return dir
}

// renderUnrecordedSessions prints the note, or nothing.
func renderUnrecordedSessions(note *status.UnrecordedSessionsJSON) string {
	if note == nil {
		return ""
	}
	sessions, were := "sessions", "were"
	if note.Count == 1 {
		sessions, were = "session", "was"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n", statusWarningStyle.Render(fmt.Sprintf("⚠ %d %s from the last %d days %s not recorded", note.Count, sessions, note.WindowDays, were)))
	for _, g := range note.Groups {
		name := "Claude Code"
		if g.Tool == string(nativeimport.AgentCodex) {
			name = "Codex"
		}
		fmt.Fprintf(&b, "  %s (%d): %s\n", name, g.Count, g.Reason)
		if g.Fix != "" {
			fmt.Fprintf(&b, "    Fix: %s\n", g.Fix)
		}
		if g.Command != "" {
			fmt.Fprintf(&b, "      %s\n", g.Command)
		}
		if g.After != "" {
			fmt.Fprintf(&b, "    %s\n", g.After)
		}
	}
	// ox session import leaves a session alone until it has been idle this long.
	if note.UploadCommand != "" {
		upload := fmt.Sprintf("To upload them after %d idle minutes: %s", int(importQuietPeriod.Minutes()), note.UploadCommand)
		fmt.Fprintf(&b, "  %s\n", statusMutedStyle.Render(upload))
	}
	return b.String()
}

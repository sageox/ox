package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var noteEscapes = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// Failure prevented: a fix that does not work for that tool and cause, such as a
// ~/.zshenv line offered for Claude Code, whose hooks never read it.
func TestUnrecordedNoteTextPerCause(t *testing.T) {
	const (
		head = "\n⚠ 1 session from the last 7 days was not recorded\n"
		foot = "  To upload them after 30 idle minutes: ox session import\n"
		add  = "    If `command -v ox` prints nothing there, first add /opt/ox/bin to PATH.\n"
	)
	claude, codex := nativeimport.AgentClaude, nativeimport.AgentCodex
	tests := []struct {
		name    string
		session coverageSession
		shell   string
		want    string
	}{
		{name: "claude, ox off PATH", session: coverageSession{agent: claude, cause: "ox_off_path", entrypoint: "cli"}, shell: "zsh",
			want: "  Claude Code (1): Claude Code could not find ox on its PATH.\n    Fix: Start Claude Code from a new terminal.\n" + add},
		{name: "claude, ox not installed then", session: coverageSession{agent: claude, cause: "ox_not_installed"}, shell: "zsh",
			want: "  Claude Code (1): Claude Code could not find ox on its PATH.\n    Fix: Start Claude Code from a new terminal.\n" + add},
		{name: "claude desktop app, zsh", session: coverageSession{agent: claude, cause: "ox_off_path", entrypoint: "claude-desktop"}, shell: "zsh",
			want: "  Claude Code (1): The Claude desktop app could not find ox on its PATH.\n    Fix: Add this line to ~/.zshenv:\n      export PATH=\"$PATH:/opt/ox/bin\"\n    Then quit and reopen the Claude app.\n"},
		{name: "claude desktop app, another shell", session: coverageSession{agent: claude, cause: "ox_off_path", entrypoint: "claude-desktop"}, shell: "bash",
			want: "  Claude Code (1): The Claude desktop app could not find ox on its PATH.\n    Fix: Check that a new terminal finds ox (`command -v ox`),\n    then quit and reopen the Claude app.\n"},
		{name: "codex, zsh", session: coverageSession{agent: codex, cause: "ox_not_found"}, shell: "zsh",
			want: "  Codex (1): Codex could not find ox on its PATH.\n    Fix: Add this line to ~/.zshenv:\n      export PATH=\"$PATH:/opt/ox/bin\"\n    Then start a new Codex session.\n"},
		{name: "codex, another shell", session: coverageSession{agent: codex, cause: "ox_not_found"}, shell: "bash",
			want: "  Codex (1): Codex could not find ox on its PATH.\n    Fix: Start Codex from a new terminal.\n" + add},
		{name: "claude, no hooks", session: coverageSession{agent: claude, cause: "hooks_not_installed"},
			want: "  Claude Code (1): ox's Claude Code hooks are not installed.\n    Fix: Run:\n      ox integrate install\n    Then start a new session.\n"},
		{name: "codex, no hooks", session: coverageSession{agent: codex, cause: "hooks_not_installed"},
			want: "  Codex (1): ox's Codex hooks are not installed.\n    Fix: Run:\n      ox integrate install --codex\n    Then start Codex and trust the ox hooks when it asks.\n"},
		{name: "codex, untrusted", session: coverageSession{agent: codex, cause: "hooks_untrusted"},
			want: "  Codex (1): Codex has not trusted ox's hooks.\n    Fix: Start Codex here and, when it asks, trust the folder and the ox hooks.\n    Or run /hooks in Codex. Then start a new session.\n"},
		{name: "codex, hooks off", session: coverageSession{agent: codex, cause: "hooks_blocked"},
			want: "  Codex (1): Codex has ox's hooks turned off or cannot load them.\n    `ox doctor` shows why.\n"},
		{name: "ox ran", session: coverageSession{agent: claude, cause: "ox_ran"},
			want: "  Claude Code (1): ox ran in them but kept no recording.\n"},
		{name: "unknown", session: coverageSession{agent: claude, cause: "unknown"},
			want: "  Claude Code (1): ox cannot tell why.\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.session.started = time.Now()
			got := renderUnrecordedSessions(unrecordedNote([]coverageSession{tt.session}, "/opt/ox/bin", tt.shell))
			assert.Equal(t, head+tt.want+foot, noteEscapes.ReplaceAllString(got, ""))
		})
	}
}

// Failure prevented: a note that will not go away, or one that says nothing is
// left to fix while the desktop app still cannot find ox.
func TestUnrecordedNoteAfterAFix(t *testing.T) {
	claude := nativeimport.AgentClaude
	at := func(h int) time.Time { return time.Date(2026, 12, 1, h, 0, 0, 0, time.UTC) }
	missed := coverageSession{agent: claude, cause: "ox_off_path", started: at(1)}
	desktop := coverageSession{agent: claude, cause: "ox_off_path", entrypoint: "claude-desktop", started: at(1)}
	recorded := coverageSession{agent: claude, recorded: true, started: at(2)}

	assert.Nil(t, unrecordedNote(nil, "/bin", "zsh"), "no sessions")
	assert.Nil(t, unrecordedNote([]coverageSession{recorded}, "/bin", "zsh"), "nothing missed")
	imported := missed
	imported.imported = true
	assert.Nil(t, unrecordedNote([]coverageSession{imported}, "/bin", "zsh"), "uploaded since")

	note := unrecordedNote([]coverageSession{missed, recorded}, "/bin", "zsh")
	require.Len(t, note.Groups, 1)
	assert.Empty(t, note.Groups[0].Fix)
	assert.Equal(t, "Claude Code could not find ox on its PATH. Later sessions were recorded.", note.Groups[0].Reason)

	note = unrecordedNote([]coverageSession{desktop, recorded}, "/bin", "zsh")
	require.Len(t, note.Groups, 1)
	assert.NotEmpty(t, note.Groups[0].Fix, "a terminal recording does not fix the desktop app's PATH")

	inApp := recorded
	inApp.entrypoint = "claude-desktop"
	note = unrecordedNote([]coverageSession{desktop, inApp}, "/bin", "zsh")
	require.Len(t, note.Groups, 1)
	assert.Empty(t, note.Groups[0].Fix, "the app recorded since")

	unexplained := coverageSession{agent: claude, cause: "unknown", started: at(1)}
	note = unrecordedNote([]coverageSession{unexplained, recorded}, "/bin", "zsh")
	require.Len(t, note.Groups, 1)
	assert.Equal(t, "Later sessions were recorded.", note.Groups[0].Reason, "nothing left to explain")
}

// Failure prevented: a coworker who runs ox status straight after a session
// that was not recorded and is told nothing.
func TestScanSessionCoverageNow(t *testing.T) {
	f := newCoverageFixture(t)
	path := f.add(t, pastSession{agent: nativeimport.AgentClaude, id: "11111111-1111-4111-8111-111111111111",
		start: time.Now().Add(-time.Minute), prompt: "fix it", reply: "done"})
	require.NoError(t, os.Chtimes(path, time.Now(), time.Now()))

	now, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)
	require.NoError(t, err)
	assert.Len(t, now, 1)

	settled, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), true)
	require.NoError(t, err)
	assert.Empty(t, settled, "the telemetry count waits for it to finish")

	require.NotNil(t, unrecordedSessions(context.Background(), f.projectRoot, false))
	t.Setenv("OX_SESSION_RECORDING", "manual")
	assert.Nil(t, unrecordedSessions(context.Background(), f.projectRoot, false), "not recording is then a choice")
}

// Failure prevented: telling a coworker to trust hooks that are turned off, so
// trusting them changes nothing.
func TestCodexReadiness(t *testing.T) {
	issue := func(findings string) []adapterprotocol.DiagnoseIssue {
		return []adapterprotocol.DiagnoseIssue{{Slug: "codex:hook-readiness-project",
			Detail: "/repo/disabled/.codex/hooks.json\n" + findings + "\nRun /hooks in Codex to review and enable the hooks you trust."}}
	}
	assert.Equal(t, "hooks_untrusted", codexReadiness(issue("No saved trust for SessionStart, Stop.")))
	assert.Equal(t, "hooks_untrusted", codexReadiness(issue("SessionStart changed")))
	assert.Equal(t, "hooks_blocked", codexReadiness(issue("SessionStart disabled")))
	assert.Equal(t, "hooks_blocked", codexReadiness(issue("Hooks disabled. Review features.hooks = false in /c.")))
	assert.Equal(t, "unknown", codexReadiness(nil))
	other := adapterprotocol.DiagnoseIssue{Slug: "codex:version", Detail: "a version is disabled"}
	assert.Equal(t, "hooks_untrusted", codexReadiness(append([]adapterprotocol.DiagnoseIssue{other}, issue("SessionStart changed")...)),
		"another finding listed first says nothing about the hooks")
}

// Failure prevented: a session recorded into a long-running recording, filed
// under an old date, reported as not recorded.
func TestScanSessionCoverageFindsAnOldRecording(t *testing.T) {
	f := newCoverageFixture(t)
	const id = "11111111-1111-4111-8111-111111111111"
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: id, start: time.Now().Add(-24 * time.Hour), prompt: "fix it", reply: "done"})
	capture := filepath.Join(f.ledgerPath, ".sageox", "cache", "sessions", "2026-01-01T00-00-t-OxAbCd", "raw.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(capture), 0o755))
	require.NoError(t, os.WriteFile(capture, []byte(jsonLine(t, map[string]any{"type": "header",
		"metadata": map[string]any{"agent_type": "claude-code", "native_sessions": []any{map[string]any{"id": id}}}})+"\n"), 0o600))

	sessions, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)

	require.NoError(t, err)
	require.Len(t, sessions, 1)
	assert.True(t, sessions[0].recorded)
}

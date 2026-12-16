package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Customer promise: every prompt I send reaches my recorded session, and when
// the recording drops some, the stop says so instead of publishing a smaller
// session that looks exactly like a quiet one.
//
// Real end to end except Claude Code itself: the claude-code adapter binary
// reads the transcript, the prompt hook counts each prompt, and stop
// publishes meta.json to the Ledger. The transcript has the record shapes
// Claude Code writes for prompts sent while the agent works (queued_command
// attachments, sageox/ox#2290), and the hooks fire as measured on a real
// machine: ox's prompt hook wired twice, and once more for a background task's
// notice. Failure prevented: the reader dropped 41% of one machine's prompts
// and every check passed, because nothing compared what was sent with what
// was captured.
func TestClaudePromptCapture_QueuedPromptsAreSeenAndCaptured(t *testing.T) {
	logs := captureSlog(t, slog.LevelWarn)
	r := newClaudeRecordingFixture(t)
	const native = "7c1d2e3f-2290-4d6a-9c3e-0d1e2f3a4b5c"
	r.write(native, r.title(native))
	agentID := r.prime(native)

	now := time.Now().UTC()
	ts := func(sec int) string { return now.Add(time.Duration(sec) * time.Second).Format(time.RFC3339Nano) }
	queued := func(sec int, attachment map[string]any) string {
		attachment["type"], attachment["timestamp"] = "queued_command", ts(sec)
		return r.record(native, map[string]any{"type": "attachment", "timestamp": ts(sec), "attachment": attachment})
	}

	r.submitPrompt(agentID, native, "fix the flaky upload test")
	r.append(native,
		r.turn(native, "user", "fix the flaky upload test", now.Add(time.Second)),
		r.turn(native, "assistant", "Looking at the upload test.", now.Add(2*time.Second)))
	r.afterTool(agentID)

	// typed mid-turn: older Claude Code writes no origin
	r.submitPrompt(agentID, native, "also check the retry path")
	r.append(native, queued(3, map[string]any{
		"commandMode": "prompt", "hostsOwnTurn": true, "rowSource": "local",
		"prompt": "also check the retry path",
	}))
	// a background task finishes mid-turn: the hook fires, the person said nothing
	notice := "<task-notification>\n<task-id>b1</task-id>\n<status>completed</status>\n</task-notification>"
	r.submitPrompt(agentID, native, notice)
	r.append(native, queued(4, map[string]any{
		"commandMode": "task-notification", "rowSource": "recorded",
		"origin": map[string]any{"kind": "task-notification", "producer": "session-task"},
		"prompt": notice,
	}))
	// typed mid-turn: newer Claude Code marks the origin human, content-block shape
	r.submitPrompt(agentID, native, "this is the error I see")
	r.append(native,
		queued(5, map[string]any{
			"commandMode": "prompt", "humanTurn": true,
			"origin": map[string]any{"kind": "human"},
			"prompt": []any{map[string]any{"type": "text", "text": "this is the error I see"}},
		}),
		r.turn(native, "assistant", "Both are fixed.", now.Add(6*time.Second)))
	r.afterTool(agentID)

	state := r.recording(agentID)
	require.NotNil(t, state)
	name := session.GetSessionName(state.SessionPath)
	stop := r.stop(agentID)
	require.True(t, stop.Success, "%+v", stop)

	meta, err := lfs.ReadSessionMeta(filepath.Join(r.ledgerPath, "sessions", name))
	require.NoError(t, err)
	captured := -1
	if meta.PromptsCaptured != nil {
		captured = *meta.PromptsCaptured
	}
	gapLines := gapWarnings(logs.String())
	assert.Equal(t, 3, meta.PromptsSeen, "three prompts were sent; duplicate hooks and the task notice are not prompts")
	assert.Equal(t, 3, captured, "every prompt sent is captured (meta prompts_seen=%d prompts_captured=%d; warnings: %q)", meta.PromptsSeen, captured, gapLines)
	assert.Empty(t, gapLines, "a fully captured session raises no gap")
}

// One line, only for a real gap; a recording no prompt hook counted is never
// compared and carries no prompt fields.
func TestNotePromptCapture_WarnsOnlyOnARealGap(t *testing.T) {
	tests := []struct {
		name       string
		seen       int
		captured   int
		wantWarn   bool
		wantFields bool
	}{
		{name: "one of ten missing does not warn", seen: 10, captured: 9, wantFields: true},
		{name: "two of ten missing warns", seen: 10, captured: 8, wantWarn: true, wantFields: true},
		{name: "nothing captured warns", seen: 3, captured: 0, wantWarn: true, wantFields: true},
		{name: "never counted is never compared", seen: 0, captured: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureSlog(t, slog.LevelWarn)
			state := &session.RecordingState{SessionID: "ses_test", AgentType: "claude-code", PromptsSeen: tt.seen}
			result := &agentSessionResult{AgentVersion: "2.1.0"}
			notePromptCapture(t.Context(), state, result, tt.captured)

			lines := gapWarnings(logs.String())
			if tt.wantWarn {
				require.Len(t, lines, 1, "one warning line")
				for _, kv := range []string{"session_id=ses_test", "agent=claude-code", "agent_version=2.1.0",
					fmt.Sprintf("prompts_seen=%d", tt.seen), fmt.Sprintf("prompts_captured=%d", tt.captured)} {
					assert.Contains(t, lines[0], kv)
				}
			} else {
				assert.Empty(t, lines)
			}

			raw, err := json.Marshal(lfs.NewSessionMeta("s", "u", "a", "claude-code", time.Now()).
				PromptCapture(state.PromptsSeen, result.PromptsCaptured).Build())
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &fields))
			_, hasSeen := fields["prompts_seen"]
			_, hasCaptured := fields["prompts_captured"]
			assert.Equal(t, tt.wantFields, hasSeen, "prompts_seen present")
			assert.Equal(t, tt.wantFields, hasCaptured, "prompts_captured present, even when zero")
		})
	}
}

// submitPrompt fires the prompt hook as Claude Code does for one prompt when
// ox's hooks are wired twice, after the pause a person takes between prompts.
func (r *claudeRecordingFixture) submitPrompt(agentID, native, prompt string) {
	r.t.Helper()
	require.NoError(r.t, session.UpdateRecordingStateForAgent(r.projectRoot, agentID, func(s *session.RecordingState) {
		if s.LastPromptAt != nil {
			earlier := s.LastPromptAt.Add(-time.Minute)
			s.LastPromptAt = &earlier
		}
	}))
	stdin, err := json.Marshal(map[string]string{"session_id": native, "transcript_path": filepath.Join(r.bucket, native+".jsonl"),
		"hook_event_name": "UserPromptSubmit", "prompt": prompt})
	require.NoError(r.t, err)
	for range 2 {
		touchRecordingOnPrompt(&HookContext{Phase: phasePrompt, AgentType: "claude-code", ProjectRoot: r.projectRoot,
			Marker: &SessionMarker{AgentID: agentID, AgentSessionID: native}, Input: &agentx.HookInput{SessionID: native, RawBytes: stdin}}, agentID)
	}
}

func gapWarnings(logs string) []string {
	var lines []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, `msg="session capture gap"`) {
			lines = append(lines, line)
		}
	}
	return lines
}

// A stop that reads nothing back still compares. Failure prevented: prompts
// were sent, the recording's read-back held no turns, and the stop reported
// success in silence.
func TestClaudePromptCapture_NothingCapturedStillWarns(t *testing.T) {
	logs := captureSlog(t, slog.LevelWarn)
	r := newClaudeRecordingFixture(t)
	const native = "8e2f3a4b-2302-4d6a-9c3e-0d1e2f3a4b5c"
	// a turn from before the recording began: the transcript names this
	// repository, and the recording reads nothing of it
	r.write(native, r.title(native), r.turn(native, "user", "EARLIER-PROMPT: before recording", time.Now().UTC().Add(-time.Hour)))
	agentID := r.prime(native)

	// two prompts are sent and the transcript holds neither
	r.submitPrompt(agentID, native, "fix the flaky upload test")
	r.submitPrompt(agentID, native, "also check the retry path")

	stop := r.stop(agentID)
	require.True(t, stop.Success, "%+v", stop)
	lines := gapWarnings(logs.String())
	require.Len(t, lines, 1, "the total loss is said once")
	assert.Contains(t, lines[0], "prompts_seen=2")
	assert.Contains(t, lines[0], "prompts_captured=0")
}

// Turns imported with capture-prior belong to the session but were never
// counted by the prompt hook. Failure prevented: an imported prompt made up
// for one the reader dropped, and the stop reported a smaller gap than the
// real one, or none.
func TestClaudePromptCapture_ImportedHistoryDoesNotHideAGap(t *testing.T) {
	logs := captureSlog(t, slog.LevelWarn)
	r := newClaudeRecordingFixture(t)
	const native = "9f3a4b5c-2302-4d6a-9c3e-0d1e2f3a4b5c"
	r.write(native, r.title(native))
	agentID := r.prime(native)

	now := time.Now().UTC()
	r.submitPrompt(agentID, native, "fix the flaky upload test")
	r.append(native,
		r.turn(native, "user", "fix the flaky upload test", now.Add(time.Second)),
		r.turn(native, "assistant", "Looking at the upload test.", now.Add(2*time.Second)))
	r.afterTool(agentID)
	// two more prompts are sent and the transcript holds neither: the loss
	r.submitPrompt(agentID, native, "also check the retry path")
	r.submitPrompt(agentID, native, "and the lock timeout")
	// one prompt and its reply imported into the live recording
	r.capturePrior(agentID)

	state := r.recording(agentID)
	require.NotNil(t, state)
	name := session.GetSessionName(state.SessionPath)
	raw, err := os.ReadFile(filepath.Join(state.SessionPath, "raw.jsonl"))
	require.NoError(t, err)
	require.Contains(t, string(raw), "CAPTURED-PROMPT", "precondition: the imported prompt is in the recording")
	stop := r.stop(agentID)
	require.True(t, stop.Success, "%+v", stop)

	meta, err := lfs.ReadSessionMeta(filepath.Join(r.ledgerPath, "sessions", name))
	require.NoError(t, err)
	require.NotNil(t, meta.PromptsCaptured)
	assert.Equal(t, 3, meta.PromptsSeen)
	assert.Equal(t, 1, *meta.PromptsCaptured, "only the live prompt the reader kept is captured; the imported one was never seen")
	lines := gapWarnings(logs.String())
	require.Len(t, lines, 1, "two of three prompts lost is a gap")
	assert.Contains(t, lines[0], "prompts_captured=1")
}

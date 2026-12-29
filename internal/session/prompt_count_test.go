package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A prompt count that runs ahead of what a person typed reports a loss on
// every session, so each prompt the agent submits on its own, and each
// duplicate of the same hook, must not count. Shapes are the ones measured on
// a real machine: Claude Code fires UserPromptSubmit for task notifications,
// and ox's hooks wired twice run it twice per prompt.
func TestCountPrompt_CountsOnlyWhatAPersonSent(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 3, 4, 10, 0, 0, 0, time.UTC)
	paused := start.Add(-time.Minute)
	tests := []struct {
		name      string
		suspended bool
		prompts   []string
		gaps      []time.Duration // before each prompt after the first
		want      int
	}{
		{name: "typed prompts count", prompts: []string{"fix the flaky upload test", "also check the retry path"}, gaps: []time.Duration{time.Minute}, want: 2},
		{name: "bare slash command does not", prompts: []string{"/compact", " /clear\n"}, gaps: []time.Duration{time.Minute}, want: 0},
		{name: "slash command with a request does", prompts: []string{"/review the auth change"}, want: 1},
		{name: "task notification does not", prompts: []string{"<task-notification>\n<task-id>b1</task-id>\n<status>completed</status>\n</task-notification>"}, want: 0},
		{name: "another session's message does not", prompts: []string{`<agent-message from="other-session">status</agent-message>`}, want: 0},
		{name: "empty prompt does not", prompts: []string{"", "  \n"}, gaps: []time.Duration{time.Minute}, want: 0},
		{name: "paused recording counts nothing", suspended: true, prompts: []string{"fix the flaky upload test"}, want: 0},
		{name: "a second copy of the same hook is one prompt", prompts: []string{"fix it", "fix it"}, gaps: []time.Duration{40 * time.Millisecond}, want: 1},
		{name: "a copy that took the lock first is one prompt", prompts: []string{"fix it", "fix it"}, gaps: []time.Duration{-time.Second}, want: 1},
		{name: "a prompt sent later counts", prompts: []string{"fix it", "now add a test"}, gaps: []time.Duration{promptEchoWindow}, want: 2},
		{name: "different prompts delivered together each count", prompts: []string{"fix it", "now add a test", "and rerun it"}, gaps: []time.Duration{30 * time.Millisecond, 30 * time.Millisecond}, want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var s RecordingState
			if tt.suspended {
				s.SuspendedAt = &paused
			}
			at := start
			for i, prompt := range tt.prompts {
				if i > 0 {
					at = at.Add(tt.gaps[i-1])
				}
				s.CountPrompt(prompt, at)
			}
			assert.Equal(t, tt.want, s.PromptsSeen)
		})
	}
}

// One missing prompt is noise (a prompt racing the stop); two, at a tenth or
// more of what was seen, is a loss.
func TestPromptCaptureGap_Threshold(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		seen, captured int
		wantGap        bool
	}{
		{name: "all captured", seen: 10, captured: 10},
		{name: "one missing", seen: 10, captured: 9},
		{name: "two of ten missing", seen: 10, captured: 8, wantGap: true},
		{name: "two of thirty missing is under a tenth", seen: 30, captured: 28},
		{name: "three of thirty missing is a tenth", seen: 30, captured: 27, wantGap: true},
		{name: "nothing captured", seen: 3, captured: 0, wantGap: true},
		{name: "never counted", seen: 0, captured: 5},
		{name: "more captured than seen", seen: 2, captured: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.wantGap, PromptCaptureGap(tt.seen, tt.captured))
		})
	}
}

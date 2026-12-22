package session

import (
	"strings"
	"time"
)

// promptEchoWindow is how close to the last counted prompt a prompt hook of
// the same length is taken for a second copy of the same hook. A coworker who
// gets ox's hooks from two places (a repo's tracked settings plus user
// settings or --settings) has every UserPromptSubmit run twice, in parallel
// (GH #1844); on one machine that was 100 of 222 prompts. The copies start
// within milliseconds, so 5 s only has to cover process-start skew on a
// loaded machine. Length, not time alone, separates them from distinct
// prompts delivered together (queued prompts, the #2290 loss this count
// exists to catch); two different prompts of equal length this close are
// undercounted, which can hide a gap but never invent one.
const promptEchoWindow = 5 * time.Second

// machinePromptPrefixes open prompts the agent submits on its own behalf.
// Claude Code fires UserPromptSubmit for a background task's completion
// notice too (137 of 143 on one machine), and the reader rightly skips it:
// counting it would report a loss on every session that ran a background task.
var machinePromptPrefixes = []string{"<task-notification>", "<agent-message"}

// CountPrompt counts one prompt the agent's prompt hook reported at at, and
// reports whether it counted. It errs toward undercounting, because a count
// that runs ahead of what a person typed is a false alarm on every session.
// Not counted: a paused recording (its turns are masked from publication), a
// prompt the agent sent on its own, a bare slash command ("/clear",
// "/compact" ask for nothing and the reader writes them as system lines), an
// empty prompt, and a second copy of the same hook (promptEchoWindow).
func (r *RecordingState) CountPrompt(prompt string, at time.Time) bool {
	if r.IsSuspended() || !isPersonPrompt(prompt) {
		return false
	}
	size := len(strings.TrimSpace(prompt))
	if r.LastPromptAt != nil && size == r.LastPromptSize {
		since := at.Sub(*r.LastPromptAt)
		if since > -promptEchoWindow && since < promptEchoWindow {
			return false
		}
	}
	at = at.UTC()
	r.PromptsSeen++
	r.LastPromptAt = &at
	r.LastPromptSize = size
	return true
}

func isPersonPrompt(prompt string) bool {
	p := strings.TrimSpace(prompt)
	if p == "" {
		return false
	}
	for _, prefix := range machinePromptPrefixes {
		if strings.HasPrefix(p, prefix) {
			return false
		}
	}
	return !strings.HasPrefix(p, "/") || strings.ContainsAny(p, " \t\r\n")
}

// CountUserTurns returns how many user turns entries hold: what the reader
// actually captured of the prompts a person sent.
func CountUserTurns(entries []Entry) int {
	n := 0
	for _, e := range entries {
		if e.Type == EntryTypeUser {
			n++
		}
	}
	return n
}

// PromptCaptureGap reports whether a recording that saw seen prompts and holds
// captured user turns lost some. One missing prompt is not a loss worth
// raising (a prompt racing the stop, a slash-like line the reader classes
// differently); two or more, at a tenth or more of what was seen, is.
func PromptCaptureGap(seen, captured int) bool {
	missing := seen - captured
	return missing >= 2 && missing*10 >= seen
}

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Failure prevented: Codex ties a person's approval of a hook to its exact
// text and silently stops running a hook that changed until they approve it
// again. An edit to this text, however small, turns off session recording for
// Codex users, so the text is spelled out here instead of being derived.
func TestHookCommandTextIsPinned(t *testing.T) {
	want := map[string]string{
		"SessionStart":     `if command -v ox >/dev/null 2>&1; then AGENT_ENV=codex ox agent hook SessionStart 2>&1 || true; else echo 'This repo uses SageOx: install https://github.com/sageox/ox for optimized team context.'; fi`,
		"PreToolUse":       `if command -v ox >/dev/null 2>&1; then AGENT_ENV=codex ox agent hook PreToolUse 2>&1 || true; else echo 'This repo uses SageOx: install https://github.com/sageox/ox for optimized team context.'; fi`,
		"PostToolUse":      `if command -v ox >/dev/null 2>&1; then AGENT_ENV=codex ox agent hook PostToolUse 2>&1 || true; else echo 'This repo uses SageOx: install https://github.com/sageox/ox for optimized team context.'; fi`,
		"UserPromptSubmit": `if command -v ox >/dev/null 2>&1; then AGENT_ENV=codex ox agent hook UserPromptSubmit 2>&1 || true; else echo 'This repo uses SageOx: install https://github.com/sageox/ox for optimized team context.'; fi`,
		"Stop":             `if command -v ox >/dev/null 2>&1; then AGENT_ENV=codex ox agent hook Stop 2>&1 || true; else echo 'This repo uses SageOx: install https://github.com/sageox/ox for optimized team context.'; fi`,
		"SessionEnd":       `if command -v ox >/dev/null 2>&1; then AGENT_ENV=codex ox agent hook SessionEnd 2>&1 || true; else echo 'This repo uses SageOx: install https://github.com/sageox/ox for optimized team context.'; fi`,
	}

	got := make(map[string]string, len(codexHookEvents))
	for _, event := range codexHookEvents {
		got[event] = hookCommand(event)
	}
	assert.Equal(t, want, got)
}

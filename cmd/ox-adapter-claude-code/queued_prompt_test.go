package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// queuedPromptTranscript writes a transcript in which the person sends two
// prompts while the agent is working. Claude Code records those as
// queued_command attachments, never as "user" records, alongside a background
// task's completion notice and another session's message, which share the
// attachment type but are not the person speaking.
func queuedPromptTranscript(t *testing.T) string {
	t.Helper()
	assistant := func(ts, text string) map[string]any {
		return map[string]any{"type": "assistant", "timestamp": ts, "message": map[string]any{
			"role": "assistant", "model": "claude-test", "content": []any{textBlock(text)},
		}}
	}
	queued := func(ts string, attachment map[string]any) map[string]any {
		attachment["type"], attachment["timestamp"] = "queued_command", ts
		return map[string]any{"type": "attachment", "timestamp": ts, "sessionId": "s1", "attachment": attachment}
	}
	records := []map[string]any{
		{"type": "user", "timestamp": "2026-03-04T10:00:00Z", "sessionId": "s1", "message": map[string]any{
			"role": "user", "content": "fix the flaky upload test",
		}},
		assistant("2026-03-04T10:00:05Z", "Looking at the upload test."),
		// typed mid-turn: older Claude Code writes no origin
		queued("2026-03-04T10:00:10Z", map[string]any{
			"commandMode": "prompt", "hostsOwnTurn": true, "rowSource": "local",
			"prompt": "also check the retry path",
		}),
		queued("2026-03-04T10:00:12Z", map[string]any{
			"commandMode": "task-notification", "rowSource": "recorded",
			"origin": map[string]any{"kind": "task-notification", "producer": "session-task"},
			"prompt": "<task-notification>\n<task-id>b1</task-id>\n<status>completed</status>\n</task-notification>",
		}),
		queued("2026-03-04T10:00:13Z", map[string]any{
			"commandMode": "prompt", "isMeta": true,
			"origin": map[string]any{"kind": "peer", "name": "other-session"},
			"prompt": `<agent-message from="other-session">peer status update</agent-message>`,
		}),
		// typed mid-turn with a pasted screenshot: newer Claude Code marks the
		// origin human and the prompt takes a message's content-block shape
		queued("2026-03-04T10:00:15Z", map[string]any{
			"commandMode": "prompt", "humanTurn": true, "imagePasteIds": []int{1},
			"origin": map[string]any{"kind": "human"},
			"prompt": []any{textBlock("this is the error I see"), imageBlock("image/png", []byte("\x89PNG\r\n\x1a\nfake-pixels"))},
		}),
		assistant("2026-03-04T10:00:20Z", "Both are fixed."),
	}
	var b strings.Builder
	for _, record := range records {
		line, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A prompt sent while the agent works is the person speaking: it must reach
// the session as a user turn, in order, through both the live (read-page) and
// whole-file (import, finalize) reads. Before this, every such prompt was
// dropped, so a session showed only the prompts that started a turn.
func TestQueuedPromptsAreUserTurns(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		read      func(path string) ([]adapterprotocol.RawEntry, error)
		wantMedia int // whole-file reads leave pasted images out
	}{
		{
			name: "read page",
			read: func(path string) ([]adapterprotocol.RawEntry, error) {
				entries, _, err := readPage(path, 0, maxReadResponseBytes)
				return entries, err
			},
			wantMedia: 1,
		},
		{
			name: "whole file",
			read: func(path string) ([]adapterprotocol.RawEntry, error) {
				entries, _, err := readSessionFile(path)
				return entries, err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			entries, err := tt.read(queuedPromptTranscript(t))
			if err != nil {
				t.Fatal(err)
			}

			var roles, prompts, times []string
			media := 0
			for _, e := range entries {
				switch e.Role {
				case adapterprotocol.RoleMedia:
					media++
					continue
				case adapterprotocol.RoleUser:
					prompts = append(prompts, e.Content)
					times = append(times, e.Timestamp)
				}
				roles = append(roles, e.Role)
			}

			wantPrompts := []string{"fix the flaky upload test", "also check the retry path", "this is the error I see"}
			if !slices.Equal(prompts, wantPrompts) {
				t.Fatalf("user prompts = %q, want %q", prompts, wantPrompts)
			}
			wantTimes := []string{"2026-03-04T10:00:00Z", "2026-03-04T10:00:10Z", "2026-03-04T10:00:15Z"}
			if !slices.Equal(times, wantTimes) {
				t.Fatalf("user prompt times = %q, want %q", times, wantTimes)
			}
			// the queued prompts sit between the replies, where they were sent;
			// the task notice and the peer message add no turn
			wantRoles := []string{"user", "assistant", "user", "user", "assistant"}
			if !slices.Equal(roles, wantRoles) {
				t.Fatalf("roles = %q, want %q", roles, wantRoles)
			}
			if media != tt.wantMedia {
				t.Fatalf("media entries = %d, want %d", media, tt.wantMedia)
			}
		})
	}
}

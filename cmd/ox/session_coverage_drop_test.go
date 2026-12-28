package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/constants"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const droppedNative = "11111111-1111-4111-8111-111111111111"

var longPrompt = strings.Repeat("why does the login page loop back to itself ", 3)

// readFromFixture makes the short-session check read what the fixture wrote.
func readFromFixture(t *testing.T, f *importFixture) {
	t.Helper()
	old := coverageReadNative
	coverageReadNative = f.readNative
	t.Cleanup(func() { coverageReadNative = old })
}

// Failure prevented: a session ox threw away, or would have, reported as not
// recorded; and the opposite, a real miss hidden by that rule.
func TestScanSessionCoverageLeavesOutWhatOxWouldNotKeep(t *testing.T) {
	ranOx := func(t *testing.T, f *importFixture, path string, at time.Time) {
		appendTo(t, path, jsonLine(t, map[string]any{"type": "attachment", "sessionId": droppedNative, "timestamp": at.UTC().Format(time.RFC3339Nano),
			"attachment": map[string]any{"type": "hook_success", "command": constants.OxHookCommandClaudeCodeTemplate, "stdout": "<ox-prime>"}}))
	}
	drop := func(t *testing.T, f *importFixture) {
		require.NoError(t, session.RecordDroppedSessions(f.ledgerPath, []lfs.NativeSession{{ID: droppedNative}}))
	}
	tests := []struct {
		name   string
		prompt string
		start  time.Duration // before now
		setup  func(t *testing.T, f *importFixture, path string, at time.Time)
		want   int
	}{
		{name: "ox discarded or deleted it", prompt: longPrompt, start: time.Hour,
			setup: func(t *testing.T, f *importFixture, _ string, _ time.Time) { drop(t, f) }},
		{name: "it continued after ox dropped it", prompt: longPrompt, start: -time.Hour, want: 1,
			setup: func(t *testing.T, f *importFixture, _ string, _ time.Time) { drop(t, f) }},
		{name: "ox ran, and it is too short to keep", prompt: "say done", start: time.Hour, setup: ranOx},
		{name: "ox ran, and it is worth keeping", prompt: longPrompt, start: time.Hour, setup: ranOx, want: 1},
		{name: "ox never had it, however short", prompt: "say done", start: time.Hour, want: 1},
		{name: "ox session import judged it not to share", prompt: longPrompt, start: time.Hour,
			setup: func(t *testing.T, f *importFixture, path string, _ time.Time) {
				s, err := nativeimport.InspectClaude(path)
				require.NoError(t, err)
				require.NoError(t, loadImportVerdicts(f.ledgerPath).record(s, importVerdict{Size: s.Size, Verdict: "not worth sharing"}))
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCoverageFixture(t)
			readFromFixture(t, f)
			at := time.Now().Add(-tt.start)
			path := f.add(t, pastSession{agent: nativeimport.AgentClaude, id: droppedNative, start: at, prompt: tt.prompt, reply: "done"})
			if tt.setup != nil {
				tt.setup(t, f, path, at)
			}

			got, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)

			require.NoError(t, err)
			assert.Len(t, got, tt.want)
		})
	}
}

// Failure prevented: an upload offered for sessions ox session import refuses.
func TestUnrecordedSessionsOffersNoUploadForShortSessions(t *testing.T) {
	for name, tt := range map[string]struct{ prompt, want string }{
		"too short to keep": {prompt: "say done"},
		"worth keeping":     {prompt: longPrompt, want: unrecordedUpload},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCoverageFixture(t)
			readFromFixture(t, f)
			f.add(t, pastSession{agent: nativeimport.AgentClaude, id: droppedNative, start: time.Now().Add(-time.Hour), prompt: tt.prompt, reply: "done"})

			note := unrecordedSessions(context.Background(), f.projectRoot, false)

			require.NotNil(t, note)
			assert.Equal(t, tt.want, note.UploadCommand)
		})
	}
}

// Failure prevented: after deleting a session, ox status offering to upload it
// again.
func TestDeletedSessionIsNotReportedAsUnrecorded(t *testing.T) {
	f := newCoverageFixture(t)
	f.add(t, pastSession{agent: nativeimport.AgentClaude, id: droppedNative, start: time.Now().Add(-time.Hour), prompt: longPrompt, reply: "done"})
	name := "2026-12-18T00-00-user-OxAbCd"
	dir := filepath.Join(f.ledgerPath, "sessions", name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "meta.json"), []byte(jsonLine(t, map[string]any{
		"version": "1.0", "session_name": name, "agent_type": "claude-code", "native_sessions": []any{map[string]any{"id": droppedNative}}})), 0o600))
	runGit(t, f.ledgerPath, "add", "--sparse", "--", "sessions/"+name)
	runGit(t, f.ledgerPath, "commit", "-qm", "session: "+name)
	t.Chdir(f.projectRoot)
	before, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.True(t, before[0].recorded, "precondition: the Ledger holds it")

	cmd := &cobra.Command{}
	cmd.Flags().Bool("force", true, "")
	require.NoError(t, runAgentSessionDelete(&agentinstance.Instance{AgentID: "OxAbCd"}, cmd, []string{name}))

	after, _, err := scanSessionCoverage(context.Background(), f.projectRoot, time.Now(), false)
	require.NoError(t, err)
	assert.Empty(t, after)
}

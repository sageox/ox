package agentwork

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/stretchr/testify/require"
)

// Failure prevented: live capture kept a recording's proof that it stood in
// the repo after its transcript was truncated, and captured the session's next
// turns in a scratch folder and back in the repo. The daemon's finalize then
// checked the transcript without that proof, found it opening in the scratch
// folder, and held the whole recording back: none of it was published. The
// proof decides here as it did live; a recording without it is still refused.
func TestDaemonRecoveryJudgesATruncatedTranscriptByTheRecordingsProof(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		stoodInRepo bool
		held        bool
	}{
		{"a recording shown to have stood in the repo is published", true, false},
		{"a recording never shown in the repo is still held back", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			outer, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			repo, scratch := filepath.Join(outer, "repo"), filepath.Join(outer, "scratch")
			require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
			require.NoError(t, os.MkdirAll(scratch, 0o755))
			const id = "8c4e2a1f-3d5b-4f7a-9e1c-2b6d8f0a4c7e"
			source := filepath.Join(t.TempDir(), id+".jsonl")
			line := func(cwd string) string {
				return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"message\":{\"role\":\"user\",\"content\":\"turn\"}}\n", id, cwd)
			}
			// truncated: the turns that stood in the repo are gone, and what is
			// left opens in the scratch folder
			require.NoError(t, os.WriteFile(source, []byte(line(scratch)+line(repo)), 0o600))
			snapshot, err := claudesource.Snapshot(source)
			require.NoError(t, err)
			sessionDir := t.TempDir()
			state := session.RecordingState{AgentID: "OxTruncated", SessionID: "ses_truncated", AdapterName: "claude-code", WatchMode: "hook",
				WorkspacePath: repo, SessionPath: sessionDir, SessionFile: source, AgentSessionID: id, StoodInRepo: tc.stoodInRepo}
			writeRecordingState(t, filepath.Join(sessionDir, recordingMarker), state)

			err = validateClaudeRecoverySource(&state, repo, sessionDir, snapshot)

			stored, readErr := session.ReadRecordingStateFile(sessionDir)
			require.NoError(t, readErr)
			if tc.held {
				require.ErrorIs(t, err, claudesource.ErrUntrustedSource)
				require.True(t, stored.SourceRejected)
				return
			}
			require.NoError(t, err, "finalize held back a recording live capture had proven stood in the repo")
			require.False(t, stored.SourceRejected)
		})
	}
}

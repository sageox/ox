package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/paths"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionCommandsRejectInvalidRepoID(t *testing.T) {
	for _, format := range []string{"json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("OX_XDG_DISABLE", "")
			sandboxSessionCache(t)
			projectRoot := t.TempDir()
			t.Setenv("OX_PROJECT_ROOT", projectRoot)
			require.NoError(t, os.Mkdir(filepath.Join(projectRoot, ".sageox"), 0700))

			outside := t.TempDir()
			repoID, err := filepath.Rel(paths.SessionCacheDir(""), outside)
			require.NoError(t, err)
			data, err := json.Marshal(map[string]string{"repo_id": repoID})
			require.NoError(t, err)
			if format == "yaml" {
				data = []byte(fmt.Sprintf("repo_id: %q\n", repoID))
			}
			require.NoError(t, os.WriteFile(filepath.Join(projectRoot, ".sageox", "config."+format), data, 0600))

			// A valid import, including both explicit-plan and assistant fallback
			// content, must fail before creating any session artifacts.
			inst := &agentinstance.Instance{AgentID: "OxTest"}
			input := filepath.Join(t.TempDir(), "input.jsonl")
			for _, isPlan := range []bool{true, false} {
				entry, err := json.Marshal(planHistoryEntry{Type: "assistant", Content: "private planning text", IsPlan: isPlan})
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(input, entry, 0600))
				err = runAgentSessionPlanHistory(inst, []string{"--file", input})
				require.ErrorContains(t, err, "invalid repo_id")
				assert.NoDirExists(t, filepath.Join(outside, "sessions"))
			}

			// Even a confirmed delete must not operate under the escaped root,
			// or silently fall back to the shared default bucket.
			const name = "2026-01-01T00-00-user-OxTest"
			sessionDir := filepath.Join(outside, "sessions", name)
			require.NoError(t, os.MkdirAll(sessionDir, 0700))
			cmd := &cobra.Command{}
			cmd.Flags().Bool("force", true, "")
			err = runAgentSessionDelete(inst, cmd, []string{name})
			require.ErrorContains(t, err, "invalid repo_id")
			assert.DirExists(t, sessionDir)
			assert.NoDirExists(t, paths.SessionCacheDir("default"))
		})
	}
}

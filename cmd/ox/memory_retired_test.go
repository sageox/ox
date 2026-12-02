package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Retired team-memory commands fail like any command that does not exist, even
// on a machine that still exports the old opt-in. A coworker whose shell has
// FEATURE_MEMORY=true must never reach half of the retired pipeline.
//
// Failure prevented: `ox agent <id> distill` answering with an HTTP 400 from a
// server route nothing feeds (sageox/ox#1937). To see the registration half of
// this fail against the old code, run the test with FEATURE_MEMORY=true in the
// shell: the old root command registered `memory` from the environment at start.
func TestRetiredMemoryCommandsAreUnknown(t *testing.T) {
	t.Setenv("FEATURE_MEMORY", "true")
	projectRoot := dispatchTestEnv(t)
	registerTestInstance(t, projectRoot, dispatchAgentID)

	// the root command registered `memory` from the environment at start-up, which
	// a test cannot reproduce in-process, so also pin the tree itself
	for _, child := range rootCmd.Commands() {
		assert.NotEqual(t, "memory", child.Name(), "no `memory` command may be registered")
	}

	t.Run("ox agent <id> distill", func(t *testing.T) {
		_, err := executeRootCLI(t, "agent", dispatchAgentID, "distill")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown command: distill")
		assert.NotContains(t, err.Error(), "Available: distill", "the dispatcher must stop advertising distill")
		assert.NotContains(t, err.Error(), "FEATURE_MEMORY")
	})

	for _, args := range [][]string{
		{"memory", "put", `{"content":"x"}`},
		{"memory", "distill"},
	} {
		t.Run("ox "+strings.Join(args[:2], " "), func(t *testing.T) {
			_, err := executeRootCLI(t, args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), `unknown command "memory"`)
		})
	}
}

// teamCtxWithHistory creates a git checkout at the path ox resolves for the
// fixture's team, holding the memory data an existing team still has on disk,
// and returns its path.
func teamCtxWithHistory(t *testing.T, fx stopLocationTestFixture, withMemory bool) string {
	t.Helper()
	teamPath := config.DefaultTeamContextPath("team_test123", fx.apiServer.URL)
	require.NotEmpty(t, teamPath)
	require.NoError(t, os.MkdirAll(teamPath, 0o755))
	runGit(t, teamPath, "init")
	runGit(t, teamPath, "config", "user.name", "ox-test")
	runGit(t, teamPath, "config", "user.email", "test@test.sageox.ai")
	require.NoError(t, os.WriteFile(filepath.Join(teamPath, "SOUL.md"), []byte("# soul\n"), 0o644))
	if withMemory {
		for rel, content := range map[string]string{
			"MEMORY.md":                               "# Team Memory\n",
			"memory/daily/2026-06-19.md":              "# daily\n",
			"memory/.observations/2026-11-01/a.jsonl": "{\"_meta\":{}}\n",
		} {
			path := filepath.Join(teamPath, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		}
	}
	runGit(t, teamPath, "add", "-A")
	runGit(t, teamPath, "commit", "-m", "seed team context")
	return teamPath
}

// Stopping a recording no longer writes a note into the Team Context.
//
// Failure prevented: every explicit `ox agent session stop` copied a line of
// the session (duration, model, the start of its summary) from the repo's
// session history into the team-wide Team Context, with no opt-in. The
// Team Context checkout must come out of a stop with no new file, no new
// commit and no changed file, and a team with no memory/ directory at all must
// stop just as cleanly.
func TestSessionStop_LeavesTheTeamContextAlone(t *testing.T) {
	tests := []struct {
		name       string
		withMemory bool
	}{
		{name: "team context with legacy memory data", withMemory: true},
		{name: "team context with no memory directory", withMemory: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if testing.Short() {
				t.Skip("short: records and stops a session end to end")
			}
			fx := setupStopLocationTest(t, config.SessionPublishingAuto)
			teamPath := teamCtxWithHistory(t, fx, tt.withMemory)
			headBefore := strings.TrimSpace(runGit(t, teamPath, "rev-parse", "HEAD"))

			oldCfg := cfg
			cfg = &config.Config{}
			t.Cleanup(func() { cfg = oldCfg })
			stdout := captureRealStdout(t, func() {
				require.NoError(t, runAgentSessionStop(fx.inst), "a stop must succeed whether or not memory/ exists")
			})
			require.NotEmpty(t, stdout)

			assert.Equal(t, headBefore, strings.TrimSpace(runGit(t, teamPath, "rev-parse", "HEAD")),
				"stop must not commit to the Team Context")
			assert.Empty(t, strings.TrimSpace(runGit(t, teamPath, "status", "--porcelain", "--untracked-files=all")),
				"stop must leave no new or changed file in the Team Context")
			if !tt.withMemory {
				assert.NoDirExists(t, filepath.Join(teamPath, "memory"), "stop must not create memory/")
			}
		})
	}
}

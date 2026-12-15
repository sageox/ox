package gitserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The .sageox/.gitignore commit starts no background maintenance, even in a
// clone whose own config still asks for it. doctor runs it on a Ledger the
// daemon may not have pulled yet, before the clone's config turns maintenance
// off. Failure prevented: that commit forks a detached repack (#2057).
func TestEnsureCheckoutGitignore_CommitStartsNoMaintenance(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git commit")
	}
	dir := setupGitRepoWithSageox(t)
	runGit(t, dir, "config", "maintenance.auto", "true")
	runGit(t, dir, "config", "maintenance.autoDetach", "false")
	// The test isolation's own maintenance settings must not hide the bug.
	for _, name := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS"} {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
	trace := filepath.Join(t.TempDir(), "trace2.jsonl")
	t.Setenv("GIT_TRACE2_EVENT", trace)

	require.NoError(t, EnsureCheckoutGitignore(dir))

	raw, err := os.ReadFile(trace)
	require.NoError(t, err)
	committed := false
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var event struct {
			Event string   `json:"event"`
			Name  string   `json:"name"`
			Argv  []string `json:"argv"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &event), line)
		committed = committed || event.Event == "cmd_name" && event.Name == "commit"
		if event.Event == "child_start" && len(event.Argv) > 1 && (event.Argv[1] == "maintenance" || event.Argv[1] == "gc") {
			t.Errorf("the .gitignore commit started background maintenance: %s", strings.Join(event.Argv, " "))
		}
	}
	require.True(t, committed, "the trace never saw the .gitignore commit, so it proves nothing")
}

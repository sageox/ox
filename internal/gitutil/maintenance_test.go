package gitutil

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Automatic git maintenance in managed clones (#2057) ---
//
// Since Git 2.54, `git maintenance run --auto` detaches with setsid() and
// drops its lock as it goes. Every sync cycle could then leave another repack
// running in a managed clone, out of reach of the process-group kill, until a
// laptop had hundreds of them.

// maintenanceFixture returns a managed clone one commit behind its origin,
// with automatic maintenance switched on in the clone's own config, and the
// commit the clone is missing. Nothing above the clone may switch it off: the
// test isolation's GIT_CONFIG_COUNT and GIT_CONFIG_PARAMETERS are cleared, so
// a fix that only holds under test isolation fails here. autoDetach is off,
// so a maintenance run that does start finishes in the foreground, shows in
// the trace, and cannot outlive the test.
func maintenanceFixture(t *testing.T) (clone, missing string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	for _, name := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS"} {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	run(t, "", "git", "init", "--bare", "--quiet", "--initial-branch=main", origin)
	// The origin is not under test; its receive-pack must not fork maintenance
	// into a directory the test is about to remove.
	for _, kv := range [][2]string{{"gc.auto", "0"}, {"maintenance.auto", "false"}, {"receive.autogc", "false"}} {
		run(t, origin, "git", "config", kv[0], kv[1])
	}
	writer := filepath.Join(root, "writer")
	run(t, "", "git", "clone", "--quiet", origin, writer)
	addCommit(t, writer, "first.txt", "first", "first")
	run(t, writer, "git", "push", "--quiet", "origin", "HEAD:main")

	clone = filepath.Join(root, "clone")
	run(t, "", "git", "clone", "--quiet", origin, clone)
	run(t, clone, "git", "config", "maintenance.auto", "true")
	run(t, clone, "git", "config", "maintenance.autoDetach", "false")

	addCommit(t, writer, "second.txt", "second", "second")
	run(t, writer, "git", "push", "--quiet", "origin", "HEAD:main")
	missing = strings.TrimSpace(gitOut(t, writer, "rev-parse", "HEAD"))
	return clone, missing
}

// traceGit runs fn with GIT_TRACE2_EVENT on, and returns the git commands
// that ran (by name) and the maintenance or gc processes they started.
func traceGit(t *testing.T, fn func()) (commands, maintenance []string) {
	t.Helper()
	trace := filepath.Join(t.TempDir(), "trace2.jsonl")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	fn()
	require.NoError(t, os.Unsetenv("GIT_TRACE2_EVENT"))
	raw, err := os.ReadFile(trace)
	require.NoError(t, err, "git wrote no trace")
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var event struct {
			Event string   `json:"event"`
			Name  string   `json:"name"`
			Argv  []string `json:"argv"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &event), line)
		switch {
		case event.Event == "cmd_name":
			commands = append(commands, event.Name)
		case event.Event == "child_start" && len(event.Argv) > 1 && (event.Argv[1] == "maintenance" || event.Argv[1] == "gc"):
			maintenance = append(maintenance, strings.Join(event.Argv, " "))
		}
	}
	return commands, maintenance
}

// The fixture is only evidence if git, left alone, does start maintenance
// in it. Failure prevented: a fixture that never triggers maintenance makes
// every test below pass with the suppression removed.
func TestMaintenanceFixture_PlainGitStartsMaintenance(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git fetch and commit")
	}
	clone, _ := maintenanceFixture(t)
	_, maintenance := traceGit(t, func() {
		run(t, clone, "git", "fetch", "--quiet", "origin")
		run(t, clone, "git", "commit", "--allow-empty", "--quiet", "-m", "plain")
	})
	require.NotEmpty(t, maintenance, "plain git started no maintenance, so the fixture proves nothing")
}

// A daemon sync (fetch, then pull --rebase) and a managed write through
// gitutil start no maintenance, even in a clone whose own config asks for it.
// Failure prevented: each sync cycle leaves another detached repack running.
func TestManagedSyncAndWrite_StartNoMaintenance(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git fetch, pull and commit")
	}
	clone, missing := maintenanceFixture(t)
	ctx := context.Background()
	commands, maintenance := traceGit(t, func() {
		out, err := NewNetworkCmd(ctx, "-C", clone, "fetch", "--quiet", "origin").CombinedOutput()
		require.NoError(t, err, string(out))
		out, err = NewNetworkCmd(ctx, "-C", clone, "pull", "--quiet", "--rebase", "origin", "main").CombinedOutput()
		require.NoError(t, err, string(out))
		_, err = RunGit(ctx, clone, "commit", "--allow-empty", "--no-verify", "-m", "managed write")
		require.NoError(t, err)
	})

	// The sync and the write both really ran, and the trace saw them.
	assert.Subset(t, commands, []string{"fetch", "pull", "commit"})
	run(t, clone, "git", "merge-base", "--is-ancestor", missing, "HEAD")
	assert.Equal(t, "managed write", strings.TrimSpace(gitOut(t, clone, "log", "-1", "--format=%s")))
	assert.Empty(t, maintenance, "a managed git command started background maintenance")
}

// A managed clone's own config turns maintenance off for git commands that
// do not go through gitutil. Failure prevented: a direct exec of git in a
// Ledger or Team Context (there are many) still forks a detached repack.
func TestDisableAutoMaintenance_ReachesGitOutsideTheHelpers(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git commit")
	}
	clone, _ := maintenanceFixture(t)
	ctx := context.Background()
	require.NoError(t, DisableAutoMaintenance(ctx, clone))
	assert.Equal(t, "false", strings.TrimSpace(gitOut(t, clone, "config", "--local", "maintenance.auto")))
	// Already off: nothing to change, and still no error.
	require.NoError(t, DisableAutoMaintenance(ctx, clone))

	_, maintenance := traceGit(t, func() {
		run(t, clone, "git", "commit", "--allow-empty", "--quiet", "-m", "outside the helpers")
	})
	assert.Empty(t, maintenance, "a plain git commit in a managed clone started background maintenance")
}

// A clone whose config cannot be written reports it instead of claiming
// success. Failure prevented: the daemon logs nothing while every git command
// outside the helpers keeps starting maintenance.
func TestDisableAutoMaintenance_ReportsAFailedWrite(t *testing.T) {
	err := DisableAutoMaintenance(context.Background(), filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "maintenance.auto=false")
}

// An inherited GIT_DIR names some other repository, and git lets it win over
// -C. Failure prevented: a daemon started from a git hook, or from a shell
// with GIT_DIR set, switches off maintenance in the developer's own project
// and leaves the managed clone as it was.
func TestDisableAutoMaintenance_IgnoresInheritedGitDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	managed := filepath.Join(root, "managed")
	user := filepath.Join(root, "user")
	for _, dir := range []string{managed, user} {
		run(t, "", "git", "init", "--quiet", dir)
	}
	t.Setenv("GIT_DIR", filepath.Join(user, ".git"))

	require.NoError(t, DisableAutoMaintenance(context.Background(), managed))
	require.NoError(t, os.Unsetenv("GIT_DIR"))

	assert.Equal(t, "false", strings.TrimSpace(gitOut(t, managed, "config", "--local", "maintenance.auto")))
	out, err := exec.Command("git", "-C", user, "config", "--local", "--get", "maintenance.auto").Output()
	assert.Error(t, err, "the user's repository gained maintenance.auto=%s", strings.TrimSpace(string(out)))
}

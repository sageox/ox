//go:build !short

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useRealCodexAdapter makes ox ask the shipped Codex adapter, which owns where
// Codex keeps hooks, with an empty Codex home of its own.
func useRealCodexAdapter(t *testing.T, f *importFixture) {
	t.Helper()
	t.Setenv("OX_ADAPTER_PATH", filepath.Dir(buildCodexCaptureAdapter(t)))
	require.NoError(t, os.MkdirAll(filepath.Join(f.codexHome, "sessions"), 0o755)) // how the adapter sees Codex
	t.Cleanup(func() { adapters.Unregister("codex") })
}

func installCodexHooksAt(t *testing.T, root, scope string) {
	t.Helper()
	adapter, err := resolveExternalAdapter("codex")
	require.NoError(t, err)
	_, err = adapter.InstallHooks(root, scope)
	require.NoError(t, err)
}

// linkedWorktree adds a second checkout of the project, as a coworker does to
// work on a branch.
func linkedWorktree(t *testing.T, f *importFixture) string {
	t.Helper()
	worktree := filepath.Join(t.TempDir(), "branch")
	runGit(t, f.projectRoot, "worktree", "add", "-q", "-b", "branch", worktree)
	resolved, err := filepath.EvalSymlinks(worktree)
	require.NoError(t, err)
	return resolved
}

// Failure prevented: in a linked worktree, where Codex reads the main
// checkout's hooks, ox reporting them missing when they are there, or there
// when Codex cannot load them.
func TestCodexHooksStateInALinkedWorktree(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, main, worktree string)
		want  string
	}{
		{name: "no hooks anywhere", want: "hooks_not_installed"},
		{name: "hooks only in the worktree, where Codex does not look", want: "hooks_not_installed",
			setup: func(t *testing.T, _, worktree string) { installCodexHooksAt(t, worktree, "project") }},
		{name: "main checkout hooks, not yet trusted", want: "hooks_untrusted",
			setup: func(t *testing.T, main, worktree string) {
				installCodexHooksAt(t, main, "project")
				require.NoError(t, os.MkdirAll(filepath.Join(worktree, ".codex"), 0o755))
			}},
		{name: "main checkout hooks, worktree without .codex", want: "hooks_blocked",
			setup: func(t *testing.T, main, _ string) { installCodexHooksAt(t, main, "project") }},
		{name: "user hooks, not yet trusted", want: "hooks_untrusted",
			setup: func(t *testing.T, _, _ string) { installCodexHooksAt(t, "", "user") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCoverageFixture(t)
			useRealCodexAdapter(t, f)
			worktree := linkedWorktree(t, f)
			if tt.setup != nil {
				tt.setup(t, f.projectRoot, worktree)
			}

			assert.Equal(t, tt.want, codexHooksState(worktree))
		})
	}
}

// Failure prevented: a fix that changes nothing. Installing project hooks in a
// linked worktree writes where Codex does not read, and trust is given where
// the hooks are.
func TestUnrecordedNoteGivesAWorktreeFixThatWorksThere(t *testing.T) {
	codexNote := func(t *testing.T, root string) (cause, fix, command string) {
		t.Helper()
		note := unrecordedSessions(context.Background(), root, false)
		require.NotNil(t, note)
		require.Len(t, note.Groups, 1)
		return note.Groups[0].Cause, note.Groups[0].Fix, note.Groups[0].Command
	}
	f := newCoverageFixture(t)
	readFromFixture(t, f)
	useRealCodexAdapter(t, f)
	worktree := linkedWorktree(t, f)
	f.add(t, pastSession{agent: nativeimport.AgentCodex, id: "01a0ee54-4491-70e1-b771-3c5d2e8f9a10",
		start: time.Now().Add(-time.Hour), prompt: longPrompt, reply: "done", cwd: worktree})

	_, _, command := codexNote(t, f.projectRoot)
	assert.Equal(t, "ox integrate install --codex", command, "in the main checkout")
	_, _, command = codexNote(t, worktree)
	assert.Equal(t, "ox integrate install --codex --user", command, "in a linked worktree")

	installCodexHooksAt(t, f.projectRoot, "project")
	require.NoError(t, os.MkdirAll(filepath.Join(worktree, ".codex"), 0o755))
	cause, fix, _ := codexNote(t, worktree)
	require.Equal(t, "hooks_untrusted", cause)
	assert.Contains(t, fix, "main checkout")
	// its own trust entry, if it has one, wins over the main checkout's
	assert.Contains(t, fix, "marks this worktree untrusted")
}

// Failure prevented: ox telling a coworker to install hooks that are there,
// because it could not read Codex's hooks file.
func TestCodexHooksStateSaysUnknownWhenItCannotRead(t *testing.T) {
	f := newCoverageFixture(t)
	useRealCodexAdapter(t, f)
	require.NoError(t, os.MkdirAll(filepath.Join(f.projectRoot, ".codex", "hooks.json"), 0o755))

	assert.Equal(t, "unknown", codexHooksState(f.projectRoot))
}

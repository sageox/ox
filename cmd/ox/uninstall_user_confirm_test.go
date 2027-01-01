package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: user-level uninstall runs without consent, or takes the
// user's own plugins and git hooks down with ox's.
func TestUninstallUser_RemovesOnlyOxFilesAfterConsent(t *testing.T) {
	tests := []struct {
		name        string
		force       bool
		stdin       string
		wantRemoved bool
	}{
		{name: "declined", stdin: "n\n"},
		{name: "no answer"},
		{name: "accepted", stdin: "y\n", wantRemoved: true},
		{name: "forced", force: true, wantRemoved: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home) // the home directory on Windows
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			plugins := filepath.Join(home, ".config", "opencode", "plugin")
			hooks := filepath.Join(home, ".config", "git", "hooks")
			oxPlugin := filepath.Join(plugins, "ox-prime.ts")
			oxHook := filepath.Join(hooks, "post-checkout")
			mine := []string{
				filepath.Join(plugins, "mine.ts"),
				filepath.Join(hooks, "pre-commit"),
				filepath.Join(home, ".claude", "CLAUDE.md"),
			}
			writeFixtureFile(t, oxPlugin, "// ox\n")
			writeFixtureFile(t, oxHook, "#!/bin/sh\nox agent prime\n")
			for _, p := range mine {
				writeFixtureFile(t, p, "my own notes\n")
			}
			prev := uninstallForce
			uninstallForce = tt.force
			t.Cleanup(func() { uninstallForce = prev })
			answerStdin(t, tt.stdin)

			var err error
			out := ansi.Strip(captureStdoutForPlanCLI(t, func() { err = removeUserIntegrationsWithConfirmation() }))

			require.NoError(t, err)
			assert.Contains(t, out, oxPlugin, "the user must see what will be removed")
			assert.Contains(t, out, oxHook)
			for _, p := range []string{oxPlugin, oxHook} {
				_, statErr := os.Stat(p)
				assert.Equal(t, tt.wantRemoved, os.IsNotExist(statErr), p)
			}
			for _, p := range mine {
				got, readErr := os.ReadFile(p)
				require.NoError(t, readErr, "user file removed: %s", p)
				assert.Equal(t, "my own notes\n", string(got))
			}
		})
	}
}

// Failure prevented: a machine with nothing installed is prompted or errors.
func TestUninstallUser_NothingInstalled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // the home directory on Windows
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	var err error
	out := ansi.Strip(captureStdoutForPlanCLI(t, func() { err = removeUserIntegrationsWithConfirmation() }))

	require.NoError(t, err)
	assert.Contains(t, out, "No user-level SageOx integrations found.")
}

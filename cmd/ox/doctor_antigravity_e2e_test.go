//go:build !short

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agyhooks "github.com/sageox/ox/internal/hooks/antigravity"
)

// TestDoctor_SetsUpAntigravityInSageoxProject runs plain `ox doctor` in a repo
// already on SageOx, for a coworker who has agy installed but never ran
// `ox integrate install --antigravity`. Customer promise: one `ox doctor`
// installs ox's agy hooks and then ox's status line in agy, and reports both.
// Failure prevented: doctor never runs the Antigravity checks, or runs the
// status line check before the hooks exist, so agy shows no ox line until a
// second run.
func TestDoctor_SetsUpAntigravityInSageoxProject(t *testing.T) {
	sandboxDoctorEnv(t)
	settings := isolateAgy(t, true) // HOME and agy's store are temp dirs
	// os.UserHomeDir reads USERPROFILE on Windows, which isolateAgy leaves set
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	buildAgyAdapter(t)
	require.NoError(t, os.WriteFile(settings, []byte(realAgySettings), 0o600))
	project := testGitRepo(t)
	t.Chdir(project)
	createFreshSageoxStructure(t, project)

	var categories []checkCategory
	silenceStdout(t, func() {
		var err error
		categories, err = runDoctorChecks(context.Background(), doctorOptions{forceYes: true})
		require.NoError(t, err)
	})

	found := map[string]checkResult{}
	for _, cat := range categories {
		for _, c := range cat.checks {
			if c.name == antigravityHooksCheckName || c.name == antigravityStatusLineCheckName {
				found[c.name] = c
			}
		}
	}
	hooks, ok := found[antigravityHooksCheckName]
	require.True(t, ok, "ox doctor reports the Antigravity hooks check")
	assert.True(t, hooks.passed, "%s / %s", hooks.message, hooks.detail)
	assert.Equal(t, "installed (project)", hooks.message)
	line, ok := found[antigravityStatusLineCheckName]
	require.True(t, ok, "ox doctor reports the Antigravity status line check")
	assert.True(t, line.passed, "%s / %s", line.message, line.detail)
	assert.Equal(t, "installed ox status line", line.message, "the same run installs the line once the hooks exist")

	assert.FileExists(t, filepath.Join(project, ".agents", "hooks.json"))
	got := readAgySettings(t, settings)
	assert.Equal(t, agyhooks.StatusLineCurrent, agyhooks.ClassifyStatusLine(got), "agy shows ox's status line")
	assert.Contains(t, string(got["futureSetting"]), "three", "agy's own settings survive")
}

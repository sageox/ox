//go:build unix && !short

package main

import (
	"bytes"
	"testing"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/skillmanager"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunAgentPrime_WaitsOutAnotherSessionReconcilingSkills runs prime in a
// checkout whose skill inventory is stale while another ox process holds the
// reconcile lock, and releases the lock once prime starts waiting. That is two
// coding agent sessions starting together in a new worktree: both reconcile,
// and one loses the lock.
// Failure prevented: the session that loses fails prime with "another ox
// process is reconciling this repository". No caller runs prime again before
// the coworker's first prompt, so the session is neither primed nor recorded
// when that prompt arrives.
func TestRunAgentPrime_WaitsOutAnotherSessionReconcilingSkills(t *testing.T) {
	env := initializedE2E(t)
	_, err := reconcileSelectedSkills(env.Root, []adapterprotocol.SkillTarget{{
		Key: "claude-project", Root: ".claude/skills",
		Format: adapterprotocol.SkillFormatAgentSkillsV1,
		Scope:  adapterprotocol.SkillScopeProject,
	}})
	require.NoError(t, err, "harness setup: selecting a skills target must succeed")
	setLockRevision(t, env.Root, "revision-from-an-older-release")

	release := holdFlock(t, fileutil.LockPath(skillmanager.LockPath(env.Root)))
	waits := 0
	prevWaiting := skillReconcileWaiting
	t.Cleanup(func() { skillReconcileWaiting = prevWaiting })
	skillReconcileWaiting = func() { waits++; release() }

	var buf bytes.Buffer
	cmd := agentPrimeCmd
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	require.NoError(t, cmd.Flags().Set("agent", "claude-code"))
	require.NoError(t, cmd.Flags().Set("format", "json"))
	t.Cleanup(func() {
		_ = cmd.Flags().Set("agent", "")
		_ = cmd.Flags().Set("format", "")
		cmd.SetOut(nil)
		cmd.SetErr(nil)
	})

	require.NoError(t, runAgentPrime(cmd, nil), "prime must wait for the other process, not fail the session start")
	assert.Equal(t, 1, waits, "prime should have found the lock held once, then free")
	assert.Contains(t, buf.String(), "\"agent_id\"", "a session that waited must still be primed")
}

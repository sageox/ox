package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/ledger"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: the coworker list shows dead agents as active, drops live
// ones, or loses which agent spawned which.
func TestAgentListCmd_ShowsLiveCoworkersOnly(t *testing.T) {
	project := setupSessionTestProject(t)
	t.Chdir(project)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir()) // no daemon to ask

	run := func() string {
		var err error
		out := captureStdoutForPlanCLI(t, func() { err = runAgentList(&cobra.Command{}, nil) })
		require.NoError(t, err)
		return ansi.Strip(out)
	}
	assert.Contains(t, run(), "No active AI coworkers.")

	store, err := getInstanceStore(project)
	require.NoError(t, err)
	add := func(id, parent, kind string, pid int) {
		require.NoError(t, store.Add(&agentinstance.Instance{
			AgentID: id, ServerSessionID: "oxsid_" + id, AgentType: kind, ParentPID: pid,
			ParentAgentID: parent, CreatedAt: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(time.Hour),
		}))
	}
	add("OxDead", "", "cursor", 0)
	assert.Contains(t, run(), "No active AI coworkers.")

	add("OxKid1", "OxMom1", "codex", os.Getpid())
	add("OxMom1", "", "claude-code", os.Getpid())

	out := run()
	assert.Contains(t, out, "Active AI coworkers (2):")
	assert.NotContains(t, out, "OxDead")
	parentAt, childAt := strings.Index(out, "OxMom1"), strings.Index(out, "└OxKid1")
	require.True(t, parentAt >= 0 && childAt > parentAt, "child must be nested under its parent:\n%s", out)
	assert.Contains(t, out, "claude-code")
}

// Failure prevented: murmur status reports an old topic as current, tells a
// rate-limited coworker it may publish, or hides team-wide murmurs.
func TestMurmurStatusCmd_LatestPerCoworker(t *testing.T) {
	project, ledgerDir, teamDir := t.TempDir(), t.TempDir(), t.TempDir()
	writeFixtureFile(t, filepath.Join(project, ".sageox", "config.json"), `{"config_version":"2","team_id":"team_m"}`)
	mustRunGit(t, project, "init", "-q")
	require.NoError(t, config.SaveLocalConfig(project, &config.LocalConfig{
		Ledger:       &config.LedgerConfig{Path: ledgerDir},
		TeamContexts: []config.TeamContext{{TeamID: "team_m", Path: teamDir}},
	}))
	t.Chdir(project)
	t.Setenv("SAGEOX_AGENT_ID", "OxMine")

	now := time.Now().UTC()
	write := func(dir, id, agent, topic string, at time.Time) {
		_, err := ledger.WriteMurmur(dir, ledger.MurmurFile{
			ID: id, Timestamp: at, AgentID: agent, Topic: topic, Content: topic + " text",
			PrincipalID: "person@test.sageox.ai",
		})
		require.NoError(t, err)
	}
	write(ledgerDir, "m1", "OxAaaa", "old-topic", now.Add(-10*time.Minute))
	write(ledgerDir, "m2", "OxAaaa", "new-topic", now.Add(-9*time.Minute))
	write(teamDir, "m3", "OxMine", "mine-now", now)

	run := func(asJSON bool) string {
		root := &cobra.Command{}
		root.PersistentFlags().Bool("json", asJSON, "")
		buf := &bytes.Buffer{}
		root.SetOut(buf)
		var err error
		out := captureStdoutForPlanCLI(t, func() { err = runMurmurStatus(root, nil) })
		require.NoError(t, err)
		return buf.String() + ansi.Strip(out)
	}

	var got murmurStatusOutput
	require.NoError(t, json.Unmarshal([]byte(run(true)), &got))
	assert.Equal(t, "OxMine", got.YourAgentID)
	assert.Equal(t, "ledger+team", got.Source)
	require.Len(t, got.Agents, 2)
	assert.Equal(t, "OxMine", got.Agents[0].AgentID, "your own row comes first")
	assert.False(t, got.Agents[0].Ready)
	assert.NotEqual(t, "ready", got.Agents[0].NextEligible)
	assert.Equal(t, "new-topic", got.Agents[1].LastTopic)
	assert.True(t, got.Agents[1].Ready)

	text := run(false)
	assert.Contains(t, text, "OxMine ★")
	assert.Contains(t, text, "new-topic")
	assert.Contains(t, text, "9m ago")
	assert.NotContains(t, text, "old-topic")
	assert.NotContains(t, text, "@test.sageox.ai", "the table shows the local part only")
}

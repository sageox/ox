package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a piped plan is lost or saved outside the session being
// recorded, or an empty pipe writes an empty plan and reports success.
func TestSessionPlanCmd_SavesPipedPlan(t *testing.T) {
	plan := "## Plan\n\n```mermaid\ngraph TD; A-->B\n```\n"
	for _, recording := range []bool{true, false} {
		t.Run(map[bool]string{true: "into active recording", false: "without recording"}[recording], func(t *testing.T) {
			_, state := setupLogTest(t)
			agentID := "OxLog1"
			if !recording {
				agentID = "OxNone"
			}
			answerStdin(t, plan)

			var err error
			out := captureStdoutForPlanCLI(t, func() { err = runAgentSessionPlan(&agentinstance.Instance{AgentID: agentID}) })
			require.NoError(t, err)

			var got sessionPlanOutput
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			assert.True(t, got.Success)
			assert.Equal(t, 1, got.DiagramCount)
			saved, err := os.ReadFile(got.PlanPath)
			require.NoError(t, err)
			assert.Equal(t, plan, string(saved))
			assert.Equal(t, recording, filepath.Dir(got.PlanPath) == state.SessionPath)
		})
	}
	t.Run("empty input refused", func(t *testing.T) {
		_, state := setupLogTest(t)
		answerStdin(t, "  \n")

		err := runAgentSessionPlan(&agentinstance.Instance{AgentID: "OxLog1"})

		require.ErrorContains(t, err, "no plan content provided")
		assert.NoFileExists(t, filepath.Join(state.SessionPath, ledgerFilePlan))
	})
}

// Failure prevented: a subagent's completion never reaches its parent session,
// so the parent's session omits the delegated work.
func TestSubagentCmd_CompleteThenList(t *testing.T) {
	_, state := setupLogTest(t)
	parent := &agentinstance.Instance{AgentID: "OxLog1"}
	answerStdin(t, `{"summary":"from stdin","entry_count":7,"duration_ms":1500}`)

	var err error
	out := captureStdoutForPlanCLI(t, func() {
		err = runAgentSessionSubagentComplete(&agentinstance.Instance{AgentID: "OxSub1", Model: "model-a"},
			[]string{"--summary", "flag wins \x1b[31mred"})
	})
	require.NoError(t, err)
	var done subagentCompleteOutput
	require.NoError(t, json.Unmarshal([]byte(out), &done))
	assert.Equal(t, state.SessionPath, done.ParentSessionPath)
	assert.Equal(t, "OxSub1", done.SubagentID)
	assert.Contains(t, done.Message, "#1")

	out = captureStdoutForPlanCLI(t, func() { err = runAgentSessionSubagentList(parent) })
	require.NoError(t, err)
	var list struct {
		Count     int                       `json:"count"`
		Subagents []session.SubagentSession `json:"subagents"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &list))
	require.Equal(t, 1, list.Count)
	assert.Equal(t, 7, list.Subagents[0].EntryCount)
	assert.Equal(t, int64(1500), list.Subagents[0].DurationMs)
	assert.Equal(t, "model-a", list.Subagents[0].Model)
	assert.Contains(t, list.Subagents[0].Summary, "flag wins")

	cfg.Text = true
	out = captureStdoutForPlanCLI(t, func() { err = runAgentSessionSubagentList(parent) })
	require.NoError(t, err)
	assert.Contains(t, out, "1. OxSub1 - flag wins")
	assert.NotContains(t, out, "\x1b[31m", "untrusted summaries must not emit terminal escapes")
}

// Failure prevented: completion or listing with no session to attach to
// reports success.
func TestSubagentCmd_RefusesWithoutRecording(t *testing.T) {
	project := setupSessionTestProject(t)
	t.Chdir(project)
	setTestCfg(t)
	answerStdin(t, "")

	err := runAgentSessionSubagentComplete(&agentinstance.Instance{AgentID: "OxSub1"}, nil)
	require.ErrorContains(t, err, "parent session path required")

	err = runAgentSessionSubagentList(&agentinstance.Instance{AgentID: "OxSub1"})
	require.ErrorContains(t, err, "no active recording")

	err = runAgentSessionSubagentComplete(&agentinstance.Instance{AgentID: "OxSub1"},
		[]string{"--parent", filepath.Join(project, strings.Repeat("x", 8))})
	require.ErrorContains(t, err, "does not exist")
}

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/codedb/store"
	"github.com/sageox/ox/internal/errkind"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a disabled, unauthorized or failing search is reported as
// "no results", or a successful one loses bubbles the server left out.
func TestKBQueryCmd(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"caps":{"max_k":50},"groups":[{"kb_id":"kb_a","status":"empty","hits":[]}]}`))
	}))
	defer srv.Close()
	t.Setenv("SAGEOX_ENDPOINT", srv.URL)
	t.Chdir(t.TempDir())

	run := func(asJSON bool, mode string, args ...string) (string, error) {
		root := &cobra.Command{}
		root.PersistentFlags().Bool("json", asJSON, "")
		cmd := &cobra.Command{}
		cmd.Flags().String("scope", "team", "")
		cmd.Flags().String("mode", mode, "")
		cmd.Flags().Int("k", 0, "")
		cmd.Flags().String("path", "", "")
		root.AddCommand(cmd)
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetContext(t.Context())
		err := runKBQuery(cmd, args)
		return buf.String(), err
	}

	out, err := run(true, "hybrid", "kb_a", "kb_b", "kb_a", "retry policy")
	require.NoError(t, err)
	var got kbQueryJSONOutput
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got.Groups, 1)
	require.Len(t, got.Missing, 1, "a bubble the server omitted must be named")
	assert.Equal(t, "kb_b", got.Missing[0].KBID)

	_, err = run(false, "fuzzy", "kb_a", "q")
	require.ErrorContains(t, err, "invalid --mode")

	status = http.StatusNotFound
	out, err = run(true, "hybrid", "kb_a", "q")
	require.NoError(t, err)
	var unavailable struct{ Status string }
	require.NoError(t, json.Unmarshal([]byte(out), &unavailable))
	assert.Equal(t, "unavailable", unavailable.Status)
	_, err = run(false, "hybrid", "kb_a", "q")
	require.Error(t, err, "text mode must not exit 0 when search is off")

	status = http.StatusUnauthorized
	_, err = run(false, "hybrid", "kb_a", "q")
	require.ErrorContains(t, err, "ox login")
	assert.Equal(t, errkind.Auth, errkind.Of(err))
}

// newCodeDBProject builds a git project holding an index with two open PRs.
func newCodeDBProject(t *testing.T) {
	t.Helper()
	project := t.TempDir()
	mustRunGit(t, project, "init", "-q")
	dbDir := filepath.Join(project, ".sageox", "cache", "codedb")
	require.NoError(t, os.MkdirAll(dbDir, 0o755))
	s, err := store.Open(dbDir)
	require.NoError(t, err)
	now := time.Now().Unix()
	for _, pr := range []struct {
		number  int
		updated int64
	}{{1, now - 3600}, {2, now - 20*24*3600}} {
		_, err = s.Exec(`INSERT INTO pull_requests (number, title, body, author, state, labels, created_at, updated_at, url)
			VALUES (?, 'T', '', 'person', 'open', '[]', ?, ?, '')`, pr.number, now-30*24*3600, pr.updated)
		require.NoError(t, err)
	}
	require.NoError(t, s.Close())
	t.Chdir(project)
}

func codeCmdWith(flags map[string]string) (*cobra.Command, *bytes.Buffer) {
	cmd := &cobra.Command{}
	cmd.Flags().Int("limit", 20, "")
	cmd.Flags().String("sort", "stalled", "")
	cmd.Flags().String("state", "open", "")
	cmd.Flags().String("since", "7d", "")
	cmd.Flags().Bool("pretty", false, "")
	for name, value := range flags {
		_ = cmd.Flags().Set(name, value)
	}
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	return cmd, buf
}

// Failure prevented: PR triage ranks the wrong PR first, ignores --limit, or
// accepts a typo'd sort and returns a misleading order.
func TestCodePRsCmd(t *testing.T) {
	newCodeDBProject(t)

	cmd, buf := codeCmdWith(map[string]string{"sort": "STALLED", "limit": "1"})
	require.NoError(t, runCodePRs(cmd, nil))
	var got triagePRResponse
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
	assert.Equal(t, "stalled", got.Sort)
	require.Len(t, got.Results, 1)
	assert.Equal(t, 2, got.Results[0].Number, "most idle PR first")

	cmd, buf = codeCmdWith(map[string]string{"state": "merged"})
	require.NoError(t, runCodePRs(cmd, nil))
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
	assert.Zero(t, got.Total)
	assert.Contains(t, got.Guidance, "No PRs matched")

	for flag, want := range map[string]string{"sort": "invalid --sort", "state": "invalid --state"} {
		cmd, _ = codeCmdWith(map[string]string{flag: "bogus"})
		require.ErrorContains(t, runCodePRs(cmd, nil), want)
	}
}

// Failure prevented: the activity feed drops events in the window or includes
// ones outside it.
func TestCodeActivityCmd(t *testing.T) {
	newCodeDBProject(t)

	cmd, buf := codeCmdWith(map[string]string{"since": "2d"})
	require.NoError(t, runCodeActivity(cmd, nil))
	var events []struct {
		Type   string `json:"type"`
		Number int    `json:"number"`
	}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &events))
	require.Len(t, events, 1, buf.String())
	assert.Equal(t, "pull_request", events[0].Type)
	assert.Equal(t, 1, events[0].Number)

	cmd, _ = codeCmdWith(map[string]string{"since": "banana"})
	require.ErrorContains(t, runCodeActivity(cmd, nil), "invalid --since")
}

// Failure prevented: with no index, an agent gets an empty result it reads as
// "nothing happened" instead of being told to index.
func TestCodeCmds_WithoutIndex(t *testing.T) {
	project := t.TempDir()
	mustRunGit(t, project, "init", "-q")
	t.Chdir(project)
	for name, run := range map[string]func(*cobra.Command, []string) error{"prs": runCodePRs, "activity": runCodeActivity} {
		t.Setenv("SAGEOX_AGENT_ID", "")
		cmd, _ := codeCmdWith(nil)
		require.ErrorContains(t, run(cmd, nil), "ox code index", name)

		t.Setenv("SAGEOX_AGENT_ID", "OxAaaa")
		cmd, buf := codeCmdWith(nil)
		require.NoError(t, run(cmd, nil), name)
		var got indexNotReadyResponse
		require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
		assert.Equal(t, indexStatusNotIndexed, got.Status, name)
	}
}

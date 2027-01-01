package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: the deprecated `session show` shows another session's or
// truncated content, or reports a missing one as success.
func TestSessionShowLegacy(t *testing.T) {
	project := setupSessionTestProject(t)
	t.Chdir(project)
	store, _, err := newSessionStore()
	require.NoError(t, err)
	name := "2026-01-05T10-30-person-Oxaaaa"
	dir := filepath.Join(store.BasePath(), name)
	writeWaitTranscript(t, dir, "Oxaaaa", time.Now())

	run := func(input string, raw bool, limit int, args ...string) (string, error) {
		cmd := &cobra.Command{}
		cmd.Flags().String("input", input, "")
		cmd.Flags().Bool("raw", raw, "")
		cmd.Flags().Bool("metadata", false, "")
		cmd.Flags().Bool("latest", false, "")
		cmd.Flags().Int("limit", limit, "")
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		err := runSessionShowLegacy(cmd, args)
		return ansi.Strip(buf.String()), err
	}
	decode := func(out string) sessionShowData {
		var got sessionShowData
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		return got
	}

	out, err := run(filepath.Join(dir, "raw.jsonl"), true, 0)
	require.NoError(t, err)
	got := decode(out)
	require.NotNil(t, got.Metadata)
	assert.Equal(t, "Oxaaaa", got.Metadata.AgentID)
	require.Len(t, got.Entries, 2)
	assert.Equal(t, "Make the pod upload its sessions before it goes away.", got.Entries[0]["content"])

	out, err = run("", true, 1, name)
	require.NoError(t, err)
	assert.Len(t, decode(out).Entries, 1, "--limit applies")

	// the formatted view, on the message shape SessionWriter.WriteEntry stores
	writeFixtureFile(t, filepath.Join(dir, "raw.jsonl"), `{"type":"header","metadata":{"version":"1.0","agent_id":"Oxaaaa"}}`+"\n"+
		`{"type":"message","data":{"role":"user","content":"ship the pod fix"}}`+"\n")
	out, err = run("", false, 0, name)
	require.NoError(t, err)
	assert.Contains(t, out, "Oxaaaa")
	assert.Contains(t, out, "ship the pod fix")

	_, err = run(filepath.Join(dir, "absent.jsonl"), false, 0)
	require.ErrorContains(t, err, "file not found")
	_, err = run("", false, 0, "2026-01-05T10-30-person-Oxzzzz")
	require.ErrorContains(t, err, "not found")

	out, err = run("", false, 0)
	require.NoError(t, err)
	assert.Contains(t, out, "No sessions found.")
}

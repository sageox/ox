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
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/pkg/sessionsummary"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: --dry-run over the whole ledger rewrites recordings, or
// under-reports which sessions hold secrets or could not be scanned.
func TestRegenerateAllRedact_DryRunReportsWithoutWriting(t *testing.T) {
	ledgerDir := t.TempDir()
	sessionsDir := filepath.Join(ledgerDir, "sessions")
	secret := "AKIA" + "IOSFODNN7EXAMPLE"
	add := func(name, content string) string {
		dir := filepath.Join(sessionsDir, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, lfs.WriteSessionMeta(dir, lfs.NewSessionMeta(name, "person", "OxAaaa", "codex", time.Now()).Build()))
		raw := `{"type":"header","metadata":{"version":"1.0"}}` + "\n" + `{"type":"user","content":"` + content + `"}` + "\n"
		writeFixtureFile(t, filepath.Join(dir, "raw.jsonl"), raw)
		return filepath.Join(dir, "raw.jsonl")
	}
	dirty := add("s-dirty", "key "+secret)
	add("s-clean", "hello")
	writeFixtureFile(t, filepath.Join(sessionsDir, "s-broken", "meta.json"), "{not json")
	writeFixtureFile(t, filepath.Join(sessionsDir, "no-meta", "raw.jsonl"), "{}\n")
	before, err := os.ReadFile(dirty)
	require.NoError(t, err)

	out := captureStdoutForPlanCLI(t, func() {
		err = regenerateAllSessionsRedact(t.TempDir(), ledgerDir, sessionsDir, session.NewRedactor(), true)
	})

	require.NoError(t, err)
	// fixed messages: a failure must not print the key
	assert.True(t, strings.Contains(out, "3 sessions scanned, 1 would be affected, 1 failed"), "wrong summary line")
	assert.False(t, strings.Contains(out, secret), "the key was printed")
	after, err := os.ReadFile(dirty)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(before, after), "a dry run rewrote the recording")
}

// Failure prevented: the leaked-diagnostic repair destroys a good title, loses
// the diagnostic, writes during --dry-run, or touches clean sessions.
func TestRepairMetaSummaryCmd(t *testing.T) {
	leak := lfs.LeakySummaryPrefixes[0] + " model output"
	newLedger := func() string {
		ledgerDir := t.TempDir()
		add := func(name, title, summary string) {
			dir := filepath.Join(ledgerDir, "sessions", name)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			meta := lfs.NewSessionMeta(name, "person", "OxAaaa", "codex", time.Now()).Build()
			meta.Title, meta.Summary = title, summary
			// written directly: the guarded writer refuses leaky strings
			writeMetaFixture(t, dir, meta)
		}
		add("recoverable", "Good title", leak)
		writeFixtureFile(t, filepath.Join(ledgerDir, "sessions", "recoverable", "summary.json"),
			`{"title":"Recovered title","summary":"Recovered summary"}`)
		add("unrecoverable", "Real title", leak)
		add("healthy", "Fine", "Fine summary")
		return ledgerDir
	}
	run := func(ledgerDir string, dryRun bool) (string, error) {
		cmd := &cobra.Command{}
		cmd.Flags().Bool("dry-run", dryRun, "")
		cmd.Flags().String("ledger", ledgerDir, "")
		var err error
		out := captureStdoutForPlanCLI(t, func() { err = runSessionRepairMetaSummary(cmd, nil) })
		return ansi.Strip(out), err
	}
	meta := func(ledgerDir, name string) *lfs.SessionMeta {
		m, err := lfs.ReadSessionMeta(filepath.Join(ledgerDir, "sessions", name))
		require.NoError(t, err)
		return m
	}

	dry := newLedger()
	out, err := run(dry, true)
	require.NoError(t, err)
	assert.Contains(t, out, "would repair 2 session(s); 1 already clean; 0 errored (of 3 total)")
	assert.Equal(t, leak, meta(dry, "recoverable").Summary, "dry run must not write")

	real := newLedger()
	out, err = run(real, false)
	require.NoError(t, err)
	assert.Contains(t, out, "fixed recoverable (recovered from summary.json)")
	assert.Contains(t, out, "repaired 2 session(s)")
	got := meta(real, "recoverable")
	assert.Equal(t, "Recovered title", got.Title)
	assert.Equal(t, "Recovered summary", got.Summary)
	assert.Equal(t, sessionsummary.SummaryStatusOK, got.SummaryStatus)
	got = meta(real, "unrecoverable")
	assert.Equal(t, "Real title", got.Title, "only the leaky field is cleared")
	assert.Empty(t, got.Summary)
	assert.Equal(t, leak, got.ValidationError)
	assert.Equal(t, sessionsummary.SummaryStatusFailedValidation, got.SummaryStatus)
	assert.Equal(t, "Fine summary", meta(real, "healthy").Summary)

	out, err = run(t.TempDir(), false)
	require.NoError(t, err)
	assert.Contains(t, out, "nothing to repair")
}

func writeMetaFixture(t *testing.T, dir string, meta *lfs.SessionMeta) {
	t.Helper()
	data, err := json.Marshal(meta)
	require.NoError(t, err)
	writeFixtureFile(t, filepath.Join(dir, "meta.json"), string(data))
}

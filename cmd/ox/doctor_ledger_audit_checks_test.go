package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newAuditProject builds a git project whose local config points at a
// git-shaped ledger directory, and makes the project the working directory.
func newAuditProject(t *testing.T) (project, ledgerDir string) {
	t.Helper()
	project, ledgerDir = t.TempDir(), t.TempDir()
	mustRunGit(t, project, "init", "-q")
	mustRunGit(t, ledgerDir, "init", "-q")
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".sageox", "config.json"),
		[]byte(`{"config_version":"2","repo_id":"repo_auditfixture"}`), 0o644))
	require.NoError(t, config.SaveLocalConfig(project, &config.LocalConfig{
		Ledger: &config.LedgerConfig{Path: ledgerDir},
	}))
	t.Chdir(project)
	return project, ledgerDir
}

func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

// Failure prevented: quarantined session bytes are forgotten because doctor
// stays green, or the warning omits which session needs the cleanup command.
func TestAuditDoctor_RedactionDebtCheck(t *testing.T) {
	_, ledgerDir := newAuditProject(t)

	clean := checkLedgerRedactionDebt(false)
	assert.True(t, clean.passed && !clean.warning, "no markers must pass cleanly: %+v", clean)

	marker, err := json.Marshal(redactionDebtRecord{
		SessionName:     "2026-05-12T10-00-person-Oxaaaa",
		Findings:        []redactionDebtFinding{{Detector: "aws_access_key", Filename: "notes.md", Line: 3}},
		QuarantinePaths: []redactionDebtLocation{{From: "a", To: "b"}},
	})
	require.NoError(t, err)
	debtDir := filepath.Join(ledgerDir, ".sageox", "cache", "redaction-debt")
	writeFixtureFile(t, filepath.Join(debtDir, "one.json"), string(marker))
	writeFixtureFile(t, filepath.Join(debtDir, "broken.json"), "{not json")

	got := checkLedgerRedactionDebt(true)
	assert.True(t, got.warning, "debt is a warning, not a failure: %+v", got)
	assert.Contains(t, got.message, "1 session(s) quarantined")
	assert.Contains(t, got.message, "1 marker(s) unreadable")
	assert.Contains(t, got.detail, "ox session redact --session 2026-05-12T10-00-person-Oxaaaa")
	assert.Contains(t, got.detail, "aws_access_key")
	assert.Contains(t, got.detail, "redaction-debt/broken.json")
	assert.FileExists(t, filepath.Join(debtDir, "one.json"), "the check must not consume markers, even with --fix")
}

// Failure prevented: a ledger holding a credential reports healthy, the report
// reprints the secret, or incomplete coverage is reported as a clean bill.
func TestAuditDoctor_LedgerSecretScanVerdicts(t *testing.T) {
	secret := "AKIA" + "IOSFODNN7EXAMPLE"
	tests := []struct {
		name       string
		raw        string
		wantPassed bool
		wantMsg    []string
	}{
		{"clean", `{"type":"user","content":"hello"}` + "\n", true,
			[]string{"scanned 1 session recording file(s) across 1 session(s)", "no credential patterns found"}},
		{"leaked key", `{"type":"user","content":"key ` + secret + `"}` + "\n", false,
			[]string{"found 1 credential pattern(s) across 1 distinct detectors", "sessions/sess-a/raw.jsonl"}},
		{"content that cannot be hydrated", "version https://git-lfs.github.com/spec/v1\noid sha256:" +
			"0000000000000000000000000000000000000000000000000000000000000000" + "\nsize 12\n", false,
			[]string{"scan coverage is incomplete"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ledgerDir := newAuditProject(t)
			raw := filepath.Join(ledgerDir, "sessions", "sess-a", "raw.jsonl")
			writeFixtureFile(t, raw, tt.raw)

			got := checkLedgerSecrets(true)

			assert.Equal(t, tt.wantPassed, got.passed)
			for _, want := range tt.wantMsg {
				assert.True(t, strings.Contains(got.message, want), "message lacks %q", want)
			}
			// fixed messages from here on: a failure must not print the key either
			assert.False(t, strings.Contains(got.message+got.detail, secret), "matched bytes must never be printed")
			after, err := os.ReadFile(raw)
			require.NoError(t, err)
			assert.True(t, tt.raw == string(after), "audit must not rewrite the ledger")
		})
	}
}

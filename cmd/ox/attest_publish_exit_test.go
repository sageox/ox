package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/attestpublication"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/stretchr/testify/require"
)

// attestTestToken is the stored credential; a diagnostic that echoes it proves
// the output redacts it.
const attestTestToken = "private-test-token"

// attestPublishExit mirrors main: a typed exit error carries its own code and
// any other error exits 1 through the default error printer.
func attestPublishExit(err error) int {
	if err == nil {
		return 0
	}
	var exit *commandExitError
	if errors.As(err, &exit) {
		return exit.ExitCode
	}
	return 1
}

// TestAttestPublishExitCodes drives the command against a journaled run whose
// next status read returns the case's status, so each terminal state is reached
// through the real resume path rather than a stubbed publisher.
func TestAttestPublishExitCodes(t *testing.T) {
	source := repoPath("..", "..", "internal", "attestpublication", "contract", "testdata", "conformance", "valid", "run-all-outcomes.json")
	raw, err := os.ReadFile(source)
	require.NoError(t, err)
	rejection := []any{map[string]any{"code": "evidence_invalid", "message": "run.json failed validation near " + attestTestToken}}
	wantRejection := []any{map[string]any{"code": "evidence_invalid", "message": "run.json failed validation near [redacted]"}}

	for _, tc := range []struct {
		name        string
		status      string
		diagnostics []any
		json        bool
		timeout     time.Duration
		wantExit    int
		// wantDiagnostics is nil when the JSON must omit the key.
		wantDiagnostics []any
		// wantGuidance is a substring of the JSON guidance; empty means omitted.
		wantGuidance string
		wantText     []string
		wantError    string
	}{
		{name: "published exits 0", status: "published", json: true, wantExit: 0},
		{name: "rejected exits 3 and still prints JSON with diagnostics", status: "rejected", diagnostics: rejection, json: true, wantExit: 3, wantDiagnostics: wantRejection, wantGuidance: "do not retry"},
		{name: "rejected text output lists diagnostics", status: "rejected", diagnostics: rejection, wantExit: 3, wantText: []string{"is rejected\n", "Diagnostic evidence_invalid: run.json failed validation near [redacted]\n"}},
		{name: "deleted exits non-zero but not 3", status: "deleted", json: true, wantExit: 1, wantGuidance: "deleted on SageOx"},
		{name: "timeout exits non-zero but not 3", status: "processing", json: true, timeout: 50 * time.Millisecond, wantExit: 1, wantError: "did not finish within --timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			export, out := t.TempDir(), t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(export, "run.json"), raw, 0o600))
			pkg, err := attestpublication.BuildPackage(export, filepath.Join(out, "attest-run.zip"))
			require.NoError(t, err)
			journal, err := attestpublication.NewPendingJournal(pkg)
			require.NoError(t, err)
			journal.RunID = "bdd_00000000-0000-7000-8000-000000000001"
			journal.Completed = true
			journalPath := filepath.Join(out, "attest-upload.json")
			require.NoError(t, attestpublication.SaveJournal(journalPath, journal))
			diagnostics := tc.diagnostics
			if diagnostics == nil {
				diagnostics = []any{}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
					"run_id": journal.RunID, "status": tc.status,
					"source_run_id": pkg.Run.SourceRunID, "corpus_key": pkg.Run.Corpus.Key,
					"created_at": "2026-01-01T00:00:00Z", "diagnostics": diagnostics,
				}})
			}))
			t.Cleanup(server.Close)
			t.Setenv("SAGEOX_TOKEN", "")
			t.Setenv("SAGEOX_ENDPOINT", server.URL)
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			project := testGitRepo(t)
			requireSageoxDir(t, project)
			require.NoError(t, config.SaveProjectConfig(project, &config.ProjectConfig{RepoID: "repo_attest_exit", Endpoint: server.URL}))
			require.NoError(t, auth.SaveTokenForEndpoint(server.URL, &auth.StoredToken{AccessToken: attestTestToken, ExpiresAt: time.Now().Add(time.Hour)}))
			t.Chdir(project)

			cmd := attestBoundaryCommand(export, out)
			require.NoError(t, cmd.Flags().Set("json", fmt.Sprint(tc.json)))
			require.NoError(t, cmd.Flags().Set("timeout", tc.timeout.String()))
			var output bytes.Buffer
			cmd.SetOut(&output)
			runErr := runAttestPublish(cmd, nil)

			require.Equal(t, tc.wantExit, attestPublishExit(runErr), "exit code; error: %v", runErr)
			require.NotContains(t, output.String(), attestTestToken)
			if tc.wantError != "" {
				require.ErrorIs(t, runErr, context.DeadlineExceeded)
				require.ErrorContains(t, runErr, tc.wantError)
				require.ErrorContains(t, runErr, "rerunning with the same --out resumes it")
				require.Empty(t, output.String(), "a publish that never reached a terminal status has no result to print")
				return
			}
			if !tc.json {
				for _, want := range tc.wantText {
					require.Contains(t, output.String(), want)
				}
				return
			}
			var result map[string]any
			require.NoError(t, json.Unmarshal(output.Bytes(), &result), "stdout must be the JSON result even on a non-zero exit")
			guidance, _ := result["guidance"].(string)
			delete(result, "guidance")
			if tc.wantGuidance == "" {
				require.Empty(t, guidance, "a published run needs no guidance")
			} else {
				require.Contains(t, guidance, tc.wantGuidance)
			}
			want := map[string]any{"run_id": journal.RunID, "status": tc.status, "archive_sha256": pkg.ArchiveSHA256, "journal": journalPath}
			if tc.wantDiagnostics != nil {
				want["diagnostics"] = tc.wantDiagnostics
			}
			require.Equal(t, want, result)
		})
	}
}

func TestAttestPublishRejectsNegativeTimeout(t *testing.T) {
	cmd := attestBoundaryCommand(t.TempDir(), filepath.Join(t.TempDir(), "publication"))
	require.NoError(t, cmd.Flags().Set("timeout", "-1s"))
	require.ErrorContains(t, runAttestPublish(cmd, nil), "--timeout must be zero")
}

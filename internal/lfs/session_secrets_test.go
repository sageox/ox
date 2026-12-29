package lfs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/secretguard"
	"github.com/stretchr/testify/require"
)

func TestUploadSessionFilesMandatorySecretGuard(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		refreshFails  bool
	}{
		{"capture bypass", `{"content":"` + "AKIA" + "QWERTYUIOPASDFGH" + `"}`, false},
		{"bare password", `{"tool_output":"command output: PASSWORD=` + "fablefable" + `"}`, false},
		{"bare token", `{"tool_output":"command output: TOKEN=` + "bud" + `"}`, false},
		{"prefixed token", `{"tool_output":"command output: API_TOKEN=` + "bud" + `"}`, false},
		{"prefixed password", `{"tool_output":"command output: DATABASE_PASSWORD=` + "fablefable" + `"}`, false},
		{"split helm import", `helm template --set extraEnv[0].name=AWS_SECRET_ACCESS_KEY --set extraEnv[0].value=fabricated-session-secret-value`, false},
		{"fresh catalog required", `{"content":"ordinary notes"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useBundledSessionRules(t)
			if tc.refreshFails {
				original := currentSessionRules
				currentSessionRules = func(context.Context) (*secretguard.RuleSet, error) { return nil, errors.New("catalog unavailable") }
				t.Cleanup(func() { currentSessionRules = original })
			}
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; w.WriteHeader(500) }))
			defer server.Close()
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "raw.jsonl"), []byte(tc.content), 0600))
			refs, err := UploadSessionFilesContext(context.Background(), NewClient(server.URL, "testuser", "testtoken"), dir, nil)
			require.Error(t, err)
			require.Nil(t, refs)
			require.Zero(t, requests, "no upload action may be requested before a complete clean scan")
			data, readErr := os.ReadFile(filepath.Join(dir, "raw.jsonl"))
			require.NoError(t, readErr)
			require.Equal(t, tc.content, string(data), "held content must remain recoverable locally")
		})
	}
}

func TestUploadSessionFilesEnforcesNewUpstreamRule(t *testing.T) {
	useBundledSessionRules(t)
	rules, err := secretguard.NewRules([]byte("[[rules]]\nid='future-format'\nregex='future_[a-z]+'\n"))
	require.NoError(t, err)
	original := currentSessionRules
	currentSessionRules = func(context.Context) (*secretguard.RuleSet, error) { return rules, nil }
	t.Cleanup(func() { currentSessionRules = original })
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.md"), []byte("future_synthetic"), 0600))
	_, err = UploadSessionFilesContext(context.Background(), nil, dir, nil)
	require.ErrorContains(t, err, "publication refused")
}

// A current catalog is the bundled one plus what upstream added since; after
// the bundled check, the upload validates only the additions.
// Failure prevented: that narrower second check drops a rule the bundled
// catalog lacks, and a credential format added after this release uploads.
func TestUploadSessionFilesRefusesWhatOnlyCurrentRulesCatch(t *testing.T) {
	data, err := os.ReadFile("../secretguard/gitleaks.toml")
	require.NoError(t, err)
	rules, err := secretguard.NewRules(append(data, "\n[[rules]]\nid = \"future-format\"\nregex = '''future_[a-z]{8}'''\n"...))
	require.NoError(t, err)
	original := currentSessionRules
	currentSessionRules = func(context.Context) (*secretguard.RuleSet, error) { return rules, nil }
	t.Cleanup(func() { currentSessionRules = original })
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; w.WriteHeader(500) }))
	defer server.Close()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.md"), []byte("ordinary notes, then future_qzxwvjkp"), 0600))
	_, err = UploadSessionFilesContext(context.Background(), NewClient(server.URL, "testuser", "testtoken"), dir, nil)
	require.ErrorContains(t, err, "LFS publication refused")
	require.Zero(t, requests, "no upload action may be requested before the current rules pass")
}

// A refusal names the file it refused, under either catalog, and never echoes
// the matched bytes.
// Failure prevented: LFS reconcile logs a nameless "publication refused", every
// Ledger push stays rejected as "LFS objects are missing", and the coworker has
// no way to find which session to redact.
func TestPrepareUploadsRefusalNamesTheFile(t *testing.T) {
	const secret = "AKIA" + "QWERTYUIOPASDFGH"
	for _, tc := range []struct {
		name, path, content string
		currentOnly         bool
	}{
		{"bundled catalog", "sessions/2026-01-01T00-00-avery-OxAAAA/raw.jsonl", `{"content":"` + secret + `"}`, false},
		{"current-only rule", "data/plans/2026-01-01-plan/plan.html", "notes future_qzxwvjkp", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useBundledSessionRules(t)
			if tc.currentOnly {
				data, err := os.ReadFile("../secretguard/gitleaks.toml")
				require.NoError(t, err)
				rules, err := secretguard.NewRules(append(data, "\n[[rules]]\nid = \"future-format\"\nregex = '''future_[a-z]{8}'''\n"...))
				require.NoError(t, err)
				original := currentSessionRules
				currentSessionRules = func(context.Context) (*secretguard.RuleSet, error) { return rules, nil }
				t.Cleanup(func() { currentSessionRules = original })
			}
			_, err := prepareUploads(context.Background(), map[string][]byte{
				"sessions/clean/summary.md": []byte("ordinary notes"),
				tc.path:                     []byte(tc.content),
			})
			require.ErrorContains(t, err, "LFS publication refused for "+tc.path)
			require.NotContains(t, err.Error(), secret)
			require.NotContains(t, err.Error(), "future_qzxwvjkp")
		})
	}
}

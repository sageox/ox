package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHandleDiagnose_HooksMissing_OffersSafeFixViaOx verifies the
// droid:hooks-missing issue is repairable via the "ox" dispatch path, not the
// external adapter binary — ox-adapter-droid as argv[0] is rejected by
// adapterFixArgvAllowlist in cmd/ox/doctor_adapters.go, so a FixArgv naming it
// would silently downgrade to display-only under `ox doctor --fix`.
// Failure prevented: FixSafe=true with an argv[0] the auto-fix path refuses,
// making the "safe, automatic" repair never actually run.
func TestHandleDiagnose_HooksMissing_OffersSafeFixViaOx(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // never read the real ~/.factory in a test
	repoRoot := t.TempDir()

	res, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repoRoot})
	require.NoError(t, err)

	issue := issueBySlugDroid(res.Issues, "droid:hooks-missing")
	if issue == nil {
		t.Fatalf("expected droid:hooks-missing, got %+v", res.Issues)
	}
	assert.True(t, issue.FixSafe)
	assert.Equal(t, []string{"ox", "integrate", "install", "--droid"}, issue.FixArgv,
		"argv[0] must be \"ox\" — ox-adapter-droid is not in the auto-fix allowlist")
}

func issueBySlugDroid(issues []adapterprotocol.DiagnoseIssue, slug string) *adapterprotocol.DiagnoseIssue {
	for i := range issues {
		if issues[i].Slug == slug {
			return &issues[i]
		}
	}
	return nil
}

func TestHandleDiagnose_ReportsUnsafeProjectSettingsSymlink(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".factory", "sessions"), 0o755))
	t.Setenv("HOME", home)

	for _, component := range []string{".factory", filepath.Join(".factory", "settings.json")} {
		t.Run(component, func(t *testing.T) {
			repo, outside := t.TempDir(), t.TempDir()
			victim := filepath.Join(outside, "settings.json")
			require.NoError(t, os.WriteFile(victim, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"ox agent hook Stop"}]}]}}`), 0o600))
			link, target := filepath.Join(repo, component), victim
			if component == ".factory" {
				target = outside
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}

			res, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repo})
			require.NoError(t, err)
			assert.False(t, res.OK)
			require.Len(t, res.Issues, 1)
			issue := res.Issues[0]
			assert.Equal(t, "droid:hooks-unsafe-path", issue.Slug)
			assert.Equal(t, "warning", issue.Severity)
			assert.Contains(t, issue.Detail, filepath.Join(repo, ".factory", "settings.json"))
			assert.Contains(t, issue.Detail, "symlink")
			assert.Empty(t, issue.Fix)
			assert.Empty(t, issue.FixArgv)
			assert.False(t, issue.FixSafe)
		})
	}
}

func TestHandleDiagnose_HealthyProjectSettings(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".factory", "sessions"), 0o755))
	t.Setenv("HOME", home)

	repo := t.TempDir()
	settingsPath := filepath.Join(repo, ".factory", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(settingsPath), 0o755))
	require.NoError(t, os.WriteFile(settingsPath, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"ox agent hook Stop"}]}]}}`), 0o600))

	res, err := handleDiagnose(adapterprotocol.DiagnoseParams{RepoRoot: repo})
	require.NoError(t, err)
	assert.True(t, res.OK)
	assert.Empty(t, res.Issues)
}

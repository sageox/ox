package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: doctor reports GC healthy while a team checkout is dirty,
// hides which files block it, or removes them (un-pushed observations).
func TestGCBlockedCheck_ReportsBlockingFilesWithoutTouchingThem(t *testing.T) {
	tests := []struct {
		name        string
		files       []string
		wantWarning bool
		wantMessage string
		wantDetail  []string
	}{
		{"clean", nil, false, "all team contexts clean", nil},
		{"only .sageox", []string{".sageox/state.json"}, true, "blocked by .sageox/ files",
			[]string{"Team A", ".sageox/", "ox doctor --fix"}},
		{"observations", []string{".observations/one.jsonl"}, true, "uncommitted changes blocking GC",
			[]string{".observations/", "do not delete"}},
		{"user files", []string{"notes.md"}, true, "uncommitted changes blocking GC",
			[]string{"notes.md", "manual review"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			project, team := t.TempDir(), t.TempDir()
			mustRunGit(t, project, "init", "-q")
			mustRunGit(t, team, "init", "-q")
			for _, f := range tt.files {
				writeFixtureFile(t, filepath.Join(team, f), "x")
			}
			writeFixtureFile(t, filepath.Join(project, ".sageox", "config.json"), `{"config_version":"2"}`)
			require.NoError(t, config.SaveLocalConfig(project, &config.LocalConfig{
				TeamContexts: []config.TeamContext{{TeamID: "team_a", TeamName: "Team A", Path: team}},
			}))
			t.Chdir(project)

			got := checkGCBlockedByUntracked(true)

			assert.Equal(t, tt.wantWarning, got.warning, "%+v", got)
			assert.Contains(t, got.message, tt.wantMessage)
			for _, want := range tt.wantDetail {
				assert.Contains(t, got.detail, want)
			}
			for _, f := range tt.files {
				assert.FileExists(t, filepath.Join(team, f))
			}
		})
	}
}

// Failure prevented: migrating a sibling-directory ledger loses local work, or
// leaves the config pointing at the abandoned copy.
func TestSiblingLedgerMigration_KeepsLocalData(t *testing.T) {
	tests := []struct {
		name      string
		newExists bool
		dirtyOld  bool
		want      bool
		oldKept   bool
	}{
		{name: "moves uncommitted work to the new location", dirtyOld: true, want: true},
		{name: "keeps both when old copy is dirty", newExists: true, dirtyOld: true, oldKept: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OX_XDG_ENABLE", "1")
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			project := t.TempDir()
			mustRunGit(t, project, "init", "-q")
			writeFixtureFile(t, filepath.Join(project, ".sageox", "config.json"), `{"config_version":"2","repo_id":"repo_siblingfixture"}`)
			oldPath := filepath.Join(t.TempDir(), "ledger")
			writeFixtureFile(t, filepath.Join(oldPath, ".keep"), "")
			mustRunGit(t, oldPath, "init", "-q")
			mustRunGit(t, oldPath, "add", ".keep")
			mustRunGit(t, oldPath, "-c", "user.name=T", "-c", "user.email=t@test.sageox.ai", "commit", "-qm", "seed")
			if tt.dirtyOld {
				writeFixtureFile(t, filepath.Join(oldPath, "sessions", "s1", "raw.jsonl"), "precious")
			}
			newPath := config.DefaultLedgerPath("repo_siblingfixture", endpoint.GetForProject(project))
			require.NotEmpty(t, newPath)
			if tt.newExists {
				writeFixtureFile(t, filepath.Join(newPath, ".keep"), "")
				mustRunGit(t, newPath, "init", "-q")
			}
			localCfg := &config.LocalConfig{}

			var got bool
			captureStdoutForPlanCLI(t, func() {
				got = fixSiblingLedgerStructure(project, localCfg, repoPathIssue{repoType: "ledger", path: oldPath})
			})

			assert.Equal(t, tt.want, got)
			if tt.oldKept {
				assert.Equal(t, "precious", readFixtureFile(t, filepath.Join(oldPath, "sessions", "s1", "raw.jsonl")))
				assert.Nil(t, localCfg.Ledger, "config must not switch while both copies need review")
				return
			}
			assert.NoDirExists(t, oldPath)
			require.NotNil(t, localCfg.Ledger)
			assert.Equal(t, newPath, localCfg.Ledger.Path)
			if tt.dirtyOld {
				assert.Equal(t, "precious", readFixtureFile(t, filepath.Join(newPath, "sessions", "s1", "raw.jsonl")))
			}
		})
	}
}

func readFixtureFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

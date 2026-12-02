//go:build !short

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The legacy team-memory feature is retired: prime no longer inlines MEMORY.md,
// counts memory/daily|weekly|monthly files, or tells a coworker to record
// observations. These tests drive the real prime in every output format against
// a Team Context that still carries the old memory data, because existing teams
// keep that data on disk and prime must neither show it nor fail on it.
//
// Failure prevented: prime promising a team memory that never fills (an empty
// MEMORY.md template inlined into every session), and a retired `ox memory put`
// directive reaching a coworker that can no longer run it.

const (
	memoryMarker = "LEGACY-MEMORY-MARKER-7f3a"
	soulMarker   = "SOUL-POINTER-MARKER"
	ruleMarker   = "ALWAYS-RULE-STILL-LOADS"
)

// retiredPrimeStrings are fragments the retired memory pieces emitted. None may
// appear in any format, whatever the Team Context holds.
var retiredPrimeStrings = []string{
	memoryMarker,
	"## Team Memory",
	"### MEMORY.md",
	"<memory>",
	"memory_content",
	"memory_daily",
	"memory_weekly",
	"memory_monthly",
	"observation_guide_hint",
	"observation_directive",
	"Observation Recording",
	"ox memory put",
	"Progressive Disclosure",
	"memory/daily/",
	"memory files", // the mount provenance count
}

func TestPrime_NeverShowsRetiredTeamMemory(t *testing.T) {
	files := func(names ...string) map[string]string {
		all := map[string]string{
			"MEMORY.md":                  "# Team Memory\n\n" + memoryMarker + "\n- a durable team fact\n",
			"memory/daily/2026-06-19.md": "# daily\n",
			"memory/weekly/2026-W14.md":  "# weekly\n",
			"memory/monthly/2026-04.md":  "# monthly\n",
			"memory/GUIDE.md":            "# Guide\n",
			"SOUL.md":                    "# Soul\n" + soulMarker + "\n",
		}
		picked := map[string]string{}
		for _, name := range names {
			picked[name] = all[name]
		}
		return picked
	}

	tests := []struct {
		name  string
		files map[string]string
		env   string // FEATURE_MEMORY, the retired opt-in
		soul  bool
	}{
		{name: "no memory files at all", files: files()},
		{name: "MEMORY.md only", files: files("MEMORY.md")},
		{name: "daily, weekly and monthly files without MEMORY.md", files: files("memory/daily/2026-06-19.md", "memory/weekly/2026-W14.md", "memory/monthly/2026-04.md")},
		{name: "GUIDE.md only", files: files("memory/GUIDE.md")},
		{name: "everything, with the retired opt-in set", env: "true", soul: true,
			files: files("MEMORY.md", "memory/daily/2026-06-19.md", "memory/weekly/2026-W14.md", "memory/monthly/2026-04.md", "memory/GUIDE.md", "SOUL.md")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv("FEATURE_MEMORY", tt.env)
			}
			env := initializedE2E(t)

			teamDir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(teamDir, "agents", "rules"), 0o755))
			rule := "---\nname: keep-rules\ndescription: a rule prime must keep loading\nvisibility: always\n---\n\n# Keep rules\n\n" + ruleMarker + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(teamDir, "agents", "rules", "keep-rules.md"), []byte(rule), 0o644))
			for rel, content := range tt.files {
				path := filepath.Join(teamDir, filepath.FromSlash(rel))
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			}
			localCfg := fmt.Sprintf("\n[[team_contexts]]\nteam_id = %q\nteam_name = %q\nslug = %q\npath = %q\nlast_sync = 0001-01-01T00:00:00Z\n",
				env.TeamID, "E2E Team", "e2e-team", teamDir)
			require.NoError(t, os.WriteFile(filepath.Join(env.Root, ".sageox", "config.local.toml"), []byte(localCfg), 0o600))

			for _, format := range []string{"text", "xml", "json"} {
				t.Run(format, func(t *testing.T) {
					out := runPrimeInFormat(t, format)

					for _, retired := range retiredPrimeStrings {
						assert.NotContains(t, out, retired, "%s prime still carries a retired memory piece", format)
					}
					assert.Contains(t, out, ruleMarker, "%s prime must keep loading the team's always-rules", format)
					if tt.soul && format != "xml" {
						// SOUL.md stays a reference pointer; the XML form never carried it
						assert.Contains(t, out, filepath.Join(teamDir, "SOUL.md"), "%s prime must still point at SOUL.md", format)
					}
				})
			}

			// prime only reads: the Team Context data stays exactly as it was
			for rel, content := range tt.files {
				got, err := os.ReadFile(filepath.Join(teamDir, filepath.FromSlash(rel)))
				require.NoError(t, err, "prime must not delete %s", rel)
				assert.Equal(t, content, string(got), "prime must not rewrite %s", rel)
			}
		})
	}
}

// runPrimeInFormat runs the real prime command in one output format and returns
// everything it printed.
func runPrimeInFormat(t *testing.T, format string) string {
	t.Helper()
	var buf bytes.Buffer
	cmd := agentPrimeCmd
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	require.NoError(t, cmd.Flags().Set("agent", "claude-code"))
	switch format {
	case "text":
		require.NoError(t, cmd.Flags().Set("text", "true"))
	default:
		require.NoError(t, cmd.Flags().Set("format", format))
	}
	t.Cleanup(func() {
		_ = cmd.Flags().Set("agent", "")
		_ = cmd.Flags().Set("format", "")
		_ = cmd.Flags().Set("text", "false")
		cmd.SetOut(nil)
		cmd.SetErr(nil)
	})
	require.NoError(t, runAgentPrime(cmd, nil), "prime must succeed in %s format", format)
	out := buf.String()
	require.NotEmpty(t, out)
	require.False(t, strings.HasPrefix(strings.TrimSpace(out), "Error"), out)
	return out
}

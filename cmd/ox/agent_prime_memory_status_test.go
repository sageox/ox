package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/runtime"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blankMemoryTemplate is the MEMORY.md a new team context starts with, before
// the first distill. Priming inlined it, so a trial user saw an empty document
// and could not tell "off" from "nothing yet".
const blankMemoryTemplate = `# Team Memory

<!-- This file is maintained by SageOx's memory pipeline. -->
<!-- It contains the team's accumulated wisdom, distilled from daily observations. -->
<!-- As your team records observations and the distillation pipeline runs, -->
<!-- this file will grow with decisions, patterns, and lessons learned. -->
`

func TestIsBlankMemoryTemplate(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{"empty", "", true},
		{"whitespace", "  \n\n\t\n", true},
		{"the shipped template", blankMemoryTemplate, true},
		{"heading only", "# Team Memory\n", true},
		{"multi-line comment", "# Team Memory\n<!--\nnotes for the pipeline\n-->\n", true},
		{"template plus a decision", blankMemoryTemplate + "\n- Ship small PRs.\n", false},
		{"text beside a comment", "<!-- hidden --> We use slog.\n", false},
		{"no heading, plain text", "We use slog.\n", false},
		// a leading # is a heading only when a space follows it
		{"issue reference is not a heading", "#1937 distill fixed\n", false},
		{"numbered rule", "#1 rule: ship small PRs\n", false},
		{"hash tag is not a heading", "# Team Memory\n#decision use slog\n", false},
		{"deep heading", "###### Notes\n", true},
		// an unterminated comment must never hide the text after it
		{"unterminated comment", "# Team Memory\n<!-- oops\n- real decision\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isBlankMemoryTemplate(tt.content))
		})
	}
}

// loadTeamMemory is where the blank template used to become MemoryContent.
func TestLoadTeamMemory_BlankTemplateIsNotInlined(t *testing.T) {
	tests := []struct {
		name        string
		memoryMD    *string // nil: no file
		wantContent bool
	}{
		{"blank template", ptr(blankMemoryTemplate), false},
		{"no MEMORY.md", nil, false},
		{"real memory", ptr(blankMemoryTemplate + "\n- Ship small PRs.\n"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.memoryMD != nil {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte(*tt.memoryMD), 0o644))
			}
			info := &teamContextInfo{}
			loadTeamMemory(info, dir)
			assert.Equal(t, tt.wantContent, info.MemoryContent != "")
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestTeamMemoryStatus(t *testing.T) {
	tests := []struct {
		name    string
		feature string
		info    teamContextInfo
		want    string
	}{
		{"off and empty", "", teamContextInfo{}, "not_enabled"},
		{"on and empty", "true", teamContextInfo{}, "empty"},
		{"on with content", "true", teamContextInfo{MemoryContent: "- a decision"}, ""},
		{"off with content still shows it", "", teamContextInfo{MemoryContent: "- a decision"}, ""},
		{"on, no MEMORY.md, but daily summaries exist", "true", teamContextInfo{MemoryDaily: []string{"2026-12-01.md"}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("FEATURE_MEMORY", tt.feature)
			assert.Equal(t, tt.want, teamMemoryStatus(&tt.info))
		})
	}
}

// What the AI coworker reads at prime: a plain status, not a blank template.
func TestPrimeOutput_MemoryStatusReplacesBlankTemplate(t *testing.T) {
	tests := []struct {
		name   string
		status string
		want   string
	}{
		{"off", "not_enabled", "memory not enabled"},
		{"empty", "empty", "no team memory yet"},
	}
	for _, tt := range tests {
		t.Run(tt.name+"/xml", func(t *testing.T) {
			var buf bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&buf)
			_, err := outputAgentPrimeXML(cmd, agentPrimeOutput{
				AgentID:     "Oxabcd",
				Status:      "fresh",
				TeamContext: &teamContextInfo{TeamID: "team-1", TeamName: "Acme", MemoryStatus: tt.status},
			})
			require.NoError(t, err)

			out := buf.String()
			assert.Contains(t, out, tt.want)
			assert.NotContains(t, out, "maintained by SageOx's memory pipeline")
			assert.Equal(t, 1, strings.Count(out, "<memory"), "one memory element")
		})
		t.Run(tt.name+"/text", func(t *testing.T) {
			var buf bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&buf)
			emitTeamMemorySection(cmd, &teamContextInfo{MemoryStatus: tt.status})

			out := buf.String()
			assert.Contains(t, out, "## Team Memory")
			assert.Contains(t, out, tt.want)
		})
	}
}

// Real memory is still inlined and no status line competes with it.
func TestPrimeOutput_RealMemoryHasNoStatusLine(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	_, err := outputAgentPrimeXML(cmd, agentPrimeOutput{
		AgentID:     "Oxabcd",
		Status:      "fresh",
		TeamContext: &teamContextInfo{TeamID: "team-1", TeamName: "Acme", MemoryContent: "- Ship small PRs."},
	})
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "- Ship small PRs.")
	assert.NotContains(t, out, "memory not enabled")
	assert.NotContains(t, out, "no team memory yet")
}

// A blank template on the mounted drive must not fill the gap a blank checkout
// leaves; otherwise the template reaches prime through the second source.
func TestMountedBlankTemplateIsNotInlined(t *testing.T) {
	sources, checkout, mount := twoSources(t)
	writeTeamFile(t, checkout, "MEMORY.md", blankMemoryTemplate)
	writeTeamFile(t, mount, "MEMORY.md", blankMemoryTemplate)

	info := &teamContextInfo{}
	loadTeamMemory(info, checkout)
	added := fillTeamMemoryGapsFromMount(info, sources)

	assert.Empty(t, info.MemoryContent)
	assert.Zero(t, added, "a blank template is not a contribution")
}

// ReadFirstLines caps the read. A header of comments longer than the cap must
// not make the file look blank when memory follows it.
func TestLongHeaderDoesNotHideMemory(t *testing.T) {
	long := "# Team Memory\n" + strings.Repeat("<!-- scaffold -->\n", 300) + "- Ship small PRs.\n"

	t.Run("checkout", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte(long), 0o644))
		info := &teamContextInfo{}
		loadTeamMemory(info, dir)
		assert.Contains(t, info.MemoryContent, "- Ship small PRs.", "memory after a long header is still memory")
	})
	t.Run("mounted drive", func(t *testing.T) {
		sources, _, mount := twoSources(t)
		writeTeamFile(t, mount, "MEMORY.md", long)
		info := &teamContextInfo{}
		assert.NotZero(t, fillTeamMemoryGapsFromMount(info, sources))
		assert.Contains(t, info.MemoryContent, "- Ship small PRs.")
	})
	t.Run("a long blank file is still blank", func(t *testing.T) {
		dir := t.TempDir()
		blank := "# Team Memory\n" + strings.Repeat("<!-- scaffold -->\n", 300)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte(blank), 0o644))
		info := &teamContextInfo{}
		loadTeamMemory(info, dir)
		assert.Empty(t, info.MemoryContent)
	})
}

// A team is configured but neither the checkout nor a mount exists yet. Off is
// still true there; "empty" is not, because nothing was read.
func TestMissingSourcesStillSayMemoryIsOff(t *testing.T) {
	tests := []struct {
		name    string
		feature string
		want    string
	}{
		{"off", "", memoryStatusNotEnabled},
		{"on: nothing was read, so nothing is claimed", "true", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OX_PERSIST_DISK", "1")
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("FEATURE_MEMORY", tt.feature)
			t.Setenv(filesMountEnv, "")
			runtime.Reset()
			t.Cleanup(runtime.Reset)

			projectRoot := createInitializedProjectWithConfig(t, &config.ProjectConfig{
				ProjectID: "test_project",
				TeamID:    "team_missing",
				TeamName:  "Team Missing",
				Endpoint:  filesMountTestEndpoint,
			})

			require.NoError(t, config.SaveLocalConfig(projectRoot, &config.LocalConfig{
				TeamContexts: []config.TeamContext{{
					TeamID: "team_missing", TeamName: "Team Missing",
					Path: filepath.Join(t.TempDir(), "never-cloned"),
				}},
			}))

			info := discoverTeamContextWithFallback(projectRoot, "", false)
			require.NotNil(t, info)
			assert.Equal(t, tt.want, info.MemoryStatus)
		})
	}
}

// Only the scaffold at the top is trimmed. A code example further down keeps
// its comment-shaped text and its blank lines, exactly as the team wrote it.
func TestMemoryExcerptTrimsOnlyTheLeadingScaffold(t *testing.T) {
	body := "- Use this shape:\n\n```html\n<!-- keep me -->\n\n<div></div>\n```\n"
	long := "# Team Memory\n" + strings.Repeat("<!-- scaffold -->\n\n", 300) + "## Decisions\n" + body

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte(long), 0o644))
	info := &teamContextInfo{}
	loadTeamMemory(info, dir)

	assert.Contains(t, info.MemoryContent, body, "the body is kept byte for byte")
	assert.Contains(t, info.MemoryContent, "## Decisions", "headings stay")
	assert.NotContains(t, info.MemoryContent, "scaffold", "the leading scaffold is gone")
}

// MEMORY.md is shared team content. The blank check reads a bounded window, and
// a file it cannot finish reading is shown, not declared blank.
func TestLongBlankTailIsBoundedAndNotDeclaredBlank(t *testing.T) {
	huge := "# Team Memory\n" + strings.Repeat("<!-- scaffold -->\n", 300) +
		strings.Repeat("\n", 2*memoryScanBudget)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte(huge), 0o644))

	info := &teamContextInfo{}
	loadTeamMemory(info, dir)

	assert.NotEmpty(t, info.MemoryContent, "blank is not proven past the budget, so the prefix is shown")
}

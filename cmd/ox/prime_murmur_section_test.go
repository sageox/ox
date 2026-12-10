package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/extensions/rulecatalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Auto mode reads the committed instruction file, not hook output, so the
// section has to be there once, in every file Claude Code loads.
func TestEnsureOxPrimeMarker_AsksForMurmurs(t *testing.T) {
	const own = "# Team notes\n"
	tests := []struct {
		name    string
		files   map[string]string // "->X" makes a symlink to X
		config  string
		wantHas map[string]int // sections per file after two runs
		linked  bool           // CLAUDE.md must end up a link to AGENTS.md
	}{
		{name: "new repo", wantHas: map[string]int{"AGENTS.md": 1}, linked: true},
		{name: "AGENTS.md without CLAUDE.md", files: map[string]string{"AGENTS.md": own}, wantHas: map[string]int{"AGENTS.md": 1}, linked: true},
		{name: "link checked out as a text file", files: map[string]string{"AGENTS.md": own, "CLAUDE.md": "AGENTS.md"}, wantHas: map[string]int{"AGENTS.md": 1, "CLAUDE.md": 0}},
		{name: "symlinked CLAUDE.md gets one copy", files: map[string]string{"AGENTS.md": own, "CLAUDE.md": "->AGENTS.md"}, wantHas: map[string]int{"AGENTS.md": 1}, linked: true},
		{name: "two real files", files: map[string]string{"AGENTS.md": own, "CLAUDE.md": own}, wantHas: map[string]int{"AGENTS.md": 1, "CLAUDE.md": 1}},
		{name: "CLAUDE.md that imports AGENTS.md", files: map[string]string{"AGENTS.md": own, "CLAUDE.md": "@AGENTS.md\n"}, wantHas: map[string]int{"AGENTS.md": 1, "CLAUDE.md": 0}},
		{name: "team removed the text, kept the marker", files: map[string]string{"AGENTS.md": own + OxMurmurMarker + "\n"}, wantHas: map[string]int{"AGENTS.md": 0}},
		{name: "team wrote its own section", files: map[string]string{"AGENTS.md": own + rulecatalog.MurmurHeading + "\n\nOurs.\n"}, wantHas: map[string]int{"AGENTS.md": 1}},
		{name: "project set murmuring to manual", files: map[string]string{"AGENTS.md": own}, config: `{"murmuring":"manual"}`, wantHas: map[string]int{"AGENTS.md": 0}},
		{name: "unreadable project config", files: map[string]string{"AGENTS.md": own}, config: `{not json`, wantHas: map[string]int{"AGENTS.md": 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
				content, ok := tt.files[name]
				if !ok {
					continue
				}
				if target, link := strings.CutPrefix(content, "->"); link {
					require.NoError(t, os.Symlink(target, filepath.Join(dir, name)))
					continue
				}
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0644))
			}
			if tt.config != "" {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, ".sageox"), 0755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".sageox", "config.json"), []byte(tt.config), 0644))
			}

			_, err := EnsureOxPrimeMarker(dir)
			require.NoError(t, err)
			changed, err := EnsureOxPrimeMarker(dir)
			require.NoError(t, err)
			assert.False(t, changed, "second run must not write")

			for name, want := range tt.wantHas {
				content, err := os.ReadFile(filepath.Join(dir, name))
				require.NoError(t, err)
				assert.Equal(t, want, strings.Count(string(content), rulecatalog.MurmurHeading), "%s:\n%s", name, content)
			}
			if tt.linked {
				target, err := os.Readlink(filepath.Join(dir, "CLAUDE.md"))
				require.NoError(t, err)
				assert.Equal(t, "AGENTS.md", target)
			}
		})
	}
}

func TestAddMurmurSection(t *testing.T) {
	section := rulecatalog.MurmurSection()

	t.Run("goes above the footer", func(t *testing.T) {
		out, changed := addMurmurSection("# Notes\n\n"+OxPrimeLine+"\n", section)
		require.True(t, changed)
		assert.Equal(t, "# Notes\n\n"+OxMurmurMarker+"\n"+section+"\n"+OxPrimeLine+"\n", out)
	})

	t.Run("keeps CRLF line endings", func(t *testing.T) {
		out, changed := addMurmurSection("# Notes\r\n", section)
		require.True(t, changed)
		assert.NotContains(t, strings.ReplaceAll(out, "\r\n", ""), "\n")
	})
}

func TestEnsureMurmurSection_LeavesReadOnlyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")
	require.NoError(t, os.WriteFile(path, []byte("# Notes\n"), 0444))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	written, err := ensureMurmurSection(root)
	require.NoError(t, err)
	assert.Empty(t, written)
}

// Doctor is the way to get the section in place before a session starts, so it
// must add it even when both prime markers are already there.
func TestDoctorFixAddsMurmurSection(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	t.Chdir(dir)
	path := filepath.Join(dir, "AGENTS.md")
	require.NoError(t, os.WriteFile(path, []byte(OxPrimeCheckBlock+"\n"+OxPrimeLine+"\n"), 0644))

	checkAgentsIntegrationWithFix(io.Discard, true)

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(content), rulecatalog.MurmurHeading)
}

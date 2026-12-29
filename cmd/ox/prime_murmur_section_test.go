package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/extensions/rulecatalog"
	"github.com/sageox/ox/internal/config"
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
		assert.Equal(t, "# Notes\n\n"+OxMurmurMarker+"\n"+section+oxMurmurEndMarker+"\n\n"+OxPrimeLine+"\n", out)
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

// init force-adds what it reports as changed, so adding the section to a
// gitignored file must not turn it into a change: that would publish it.
func TestInjectOxPrime_MurmurSectionDoesNotStageIgnoredFile(t *testing.T) {
	for name, ignored := range map[string]bool{"ignored": true, "not ignored": false} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			initGitRepo(t, dir)
			if ignored {
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("CLAUDE.md\n"), 0644))
			}
			path := filepath.Join(dir, "CLAUDE.md")
			require.NoError(t, os.WriteFile(path, []byte(OxPrimeCheckBlock+"\nprivate note\n\n"+OxPrimeLine+"\n"), 0644))

			results, err := injectOxPrime(dir)
			require.NoError(t, err)

			want := injectedUpgrade
			if ignored {
				want = alreadyPresent
			}
			require.NotEmpty(t, results)
			assert.Equal(t, fileInjectionResult{file: "CLAUDE.md", status: want}, results[0])
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(content), rulecatalog.MurmurHeading, "this machine still gets the section")
		})
	}
}

// Uninstall takes back what ox wrote and nothing the team wrote around it.
func TestRemoveInstructionFileMarkers_RemovesMurmurSection(t *testing.T) {
	const before, after = "# Team notes\n\nOurs.\n", "## Later\n\nAlso ours.\n"
	section := rulecatalog.MurmurSection()
	remove := func(t *testing.T, content string) string {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "AGENTS.md")
		require.NoError(t, os.WriteFile(path, []byte(content), 0644))
		_, err := RemoveInstructionFileMarkers(dir)
		require.NoError(t, err)
		out, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(out)
	}

	for _, eol := range []string{"\n", "\r\n"} {
		t.Run("written then removed "+strings.NewReplacer("\r", "CR", "\n", "LF").Replace(eol), func(t *testing.T) {
			written, changed := addMurmurSection(strings.ReplaceAll(before, "\n", eol), section)
			require.True(t, changed)
			out := remove(t, written+eol+strings.ReplaceAll(after, "\n", eol))
			assert.NotContains(t, out, "ox:murmur")
			assert.NotContains(t, out, rulecatalog.MurmurHeading)
			plain := strings.ReplaceAll(out, "\r\n", "\n")
			assert.Contains(t, plain, before)
			assert.Contains(t, plain, after)
		})
	}

	t.Run("a file that is mostly the section", func(t *testing.T) {
		written, changed := addMurmurSection("# Notes\n", section)
		require.True(t, changed)
		assert.Equal(t, "# Notes\n", remove(t, written))
	})

	t.Run("no closing marker keeps the text", func(t *testing.T) {
		out := remove(t, before+"\n"+OxMurmurMarker+"\n"+after)
		assert.NotContains(t, out, OxMurmurMarker)
		assert.Contains(t, out, after)
	})
}

// The committed section asks every clone to murmur, so prime has to take that
// back for someone who turned murmurs off.
func TestMurmurDirective(t *testing.T) {
	for name, tt := range map[string]struct{ user, project, want string }{
		"default":            {want: "Murmuring is ENABLED"},
		"teammate opted out": {user: "murmur_send: manual\n", want: "do not run `ox murmur`"},
		"project opted out":  {project: `{"murmur_send":"manual"}`, want: "do not run `ox murmur`"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			userConfig := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(userConfig, []byte(tt.user), 0600))
			t.Setenv(config.EnvUserConfig, userConfig)
			if tt.project != "" {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, ".sageox"), 0755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".sageox", "config.json"), []byte(tt.project), 0644))
			}
			assert.Contains(t, murmurDirective(dir, "OxTest"), tt.want)
		})
	}
}

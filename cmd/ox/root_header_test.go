package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/ui"
)

func TestRootHelpHeader(t *testing.T) {
	tests := []struct {
		name      string
		art       []string
		wantRows  int
		wantLogo  bool
		textStart int // row the name line sits on
	}{
		{name: "text alone", art: nil, wantRows: 2, textStart: 0},
		{name: "mark beside text", art: ui.RenderMark(), wantRows: ui.MarkRows, wantLogo: true, textStart: (ui.MarkRows - 2) / 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := strings.Split(strings.TrimSuffix(ansi.Strip(rootHelpHeader(tt.art)), "\n"), "\n")
			if len(rows) != tt.wantRows {
				t.Fatalf("rows = %d, want %d:\n%s", len(rows), tt.wantRows, strings.Join(rows, "\n"))
			}
			if !strings.Contains(rows[tt.textStart], "ox - Shared team context") {
				t.Errorf("row %d = %q, want the name line", tt.textStart, rows[tt.textStart])
			}
			if !strings.Contains(rows[tt.textStart+1], "Making agentic engineering multiplayer.") {
				t.Errorf("row %d = %q, want the tagline", tt.textStart+1, rows[tt.textStart+1])
			}
			for i, row := range rows {
				if w := ansi.StringWidth(row); w > 80 {
					t.Errorf("row is %d columns, over 80: %q", w, row)
				}
				if tt.wantLogo && !strings.HasPrefix(row, ansi.Strip(tt.art[i])) {
					t.Errorf("row %d = %q, does not start with mark row %q", i, row, ansi.Strip(tt.art[i]))
				}
			}
		})
	}
}

func TestRootHeaderArt_NotForPipes(t *testing.T) {
	// a bytes.Buffer is not a terminal: a pipe, a redirect, an AI coworker
	if art := rootHeaderArt(rootCmd, &bytes.Buffer{}); art != nil {
		t.Fatalf("got art for a non-terminal writer")
	}
}

func TestRootHeaderWidthBeside_FitsIn80(t *testing.T) {
	if w := rootHeaderWidthBeside(ui.RenderMark()); w > 80 {
		t.Fatalf("header with mark is %d columns, over 80", w)
	}
}

// TestRootHeaderArtFor_FollowsTheNewLogoRollout verifies bare `ox` draws the
// mark only once the `new_logo` rollout is on, and still only for a person.
// Failure prevented: the CLI showing the v5 mark before launch, while the web
// and desktop apps still show the old logo, or never showing it after.
func TestRootHeaderArtFor_FollowsTheNewLogoRollout(t *testing.T) {
	person := loginArtEnv{StdoutTerminal: true, Interactive: true, Profile: colorprofile.TrueColor}

	assert.Nil(t, rootHeaderArtFor(person, 80), "rollout off: the plain header")

	person.NewLogo = true
	art := rootHeaderArtFor(person, 80)
	require.Len(t, art, ui.MarkRows, "rollout on: the mark, one string per row")
	assert.Contains(t, ansi.Strip(art[2]), "⣿", "something is drawn")

	assert.Nil(t, rootHeaderArtFor(person, 60), "too narrow for both: the plain header")
	agent := person
	agent.AgentContext = true
	assert.Nil(t, rootHeaderArtFor(agent, 80), "an AI coworker gets the plain header even with the rollout on")
}

// TestHelpArtEnv_FollowsTheOutputOptions verifies help reads --quiet, --json,
// --no-input and --no-interactive itself, since Cobra renders help before the
// pre-run hook that normally applies them.
// Failure prevented: `ox --quiet --help` or `ox --json --help` drawing the
// mark at a color terminal with the rollout on.
func TestHelpArtEnv_FollowsTheOutputOptions(t *testing.T) {
	person := loginArtEnv{StdoutTerminal: true, Interactive: true, Profile: colorprofile.TrueColor, NewLogo: true}

	tests := []struct {
		name    string
		base    config.Config
		args    []string
		wantArt bool
	}{
		{name: "plain help keeps the mark", wantArt: true},
		{name: "--quiet", args: []string{"--quiet"}},
		{name: "-q", args: []string{"-q"}},
		{name: "--json", args: []string{"--json"}},
		{name: "--no-input", args: []string{"--no-input"}},
		{name: "--no-interactive", args: []string{"--no-interactive"}},
		{name: "quiet from the environment", base: config.Config{Quiet: true}},
		{name: "CI from the environment", base: config.Config{NoInteractive: true}},
		{name: "a flag set to false overrides the environment", base: config.Config{Quiet: true}, args: []string{"--quiet=false"}, wantArt: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := pflag.NewFlagSet("ox", pflag.ContinueOnError)
			fs.BoolP("quiet", "q", false, "")
			fs.Bool("json", false, "")
			fs.Bool("no-interactive", false, "")
			fs.Bool("no-input", false, "")
			require.NoError(t, fs.Parse(tt.args))

			art := rootHeaderArtFor(helpArtEnv(person, &tt.base, fs), 80)
			assert.Equal(t, tt.wantArt, art != nil)
		})
	}
}

// TestRootPersistentFlags_CarryTheHelpArtOptions verifies the real root flag
// set has every option helpArtEnv reads, so a renamed flag cannot silently
// stop reaching the help header.
func TestRootPersistentFlags_CarryTheHelpArtOptions(t *testing.T) {
	for _, name := range []string{"quiet", "json", "no-interactive", "no-input"} {
		assert.NotNil(t, rootCmd.PersistentFlags().Lookup(name), "root flag --%s", name)
	}
}

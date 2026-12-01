package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckSlugOxInPath_Registered(t *testing.T) {
	check := GetDoctorCheck(CheckSlugOxInPath)
	require.NotNil(t, check, "ox-in-path check should be registered")
	assert.Equal(t, "ox in PATH", check.Name)
	assert.Equal(t, "Ecosystem", check.Category)
	assert.Equal(t, FixLevelConfirm, check.FixLevel,
		"the fix edits ~/.zshenv; it must never be FixLevelAuto or Suggested")
}

// Plain `ox doctor --fix` is often run by an AI coworker, so it must not edit
// a dotfile. Only a person naming the check does (--fix-slug ox-in-path).
// Failure prevented: an unattended --fix rewrites ~/.zshenv.
func TestCheckSlugOxInPath_PlainFixLeavesDotfilesAlone(t *testing.T) {
	tests := []struct {
		name string
		opts doctorOptions
		want bool
	}{
		{"report only", doctorOptions{}, false},
		{"plain --fix", doctorOptions{fix: true}, false},
		{"--fix-slug naming another check", doctorOptions{fix: true, fixSlugs: []string{"ledger-path"}}, false},
		{"--fix-slug naming this check", doctorOptions{fix: true, fixSlugs: []string{CheckSlugOxInPath}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.opts.shouldFix(CheckSlugOxInPath))
		})
	}
}

func TestCheckSlugOxInPath_RunDoesNotPanic(t *testing.T) {
	check := GetDoctorCheck(CheckSlugOxInPath)
	require.NotNil(t, check)

	// exact state depends on the real environment running `go test`; the
	// state machine itself is covered exhaustively in
	// internal/doctor/checks/ox_in_path_test.go. This only proves the
	// registered closure wires through end to end without panicking.
	result := check.Run(false)
	assert.Equal(t, "ox in PATH", result.name)
	assert.False(t, !result.passed && !result.skipped,
		"should never be a hard failure -- an inconclusive probe must skip, not fail")
}

func TestCheckSlugAdapterSiblings_Registered(t *testing.T) {
	check := GetDoctorCheck(CheckSlugAdapterSiblings)
	require.NotNil(t, check, "adapter-siblings check should be registered")
	assert.Equal(t, "Adapter binaries", check.Name)
	assert.Equal(t, "Ecosystem", check.Category)
	assert.Equal(t, FixLevelCheckOnly, check.FixLevel)
}

// The Ecosystem category ran the check with fix hardcoded to false, so
// `ox doctor --fix-slug ox-in-path` reported the warning and wrote nothing.
// Failure prevented: the documented repair command does not repair.
// skipIfSystemPathHasOx skips a test that relies on the hook shell NOT finding
// ox: the check probes with the fixed PATH /usr/bin:/bin:/usr/sbin:/sbin, and an
// ox in one of those directories (a package install) would end the fix early.
func skipIfSystemPathHasOx(t *testing.T) {
	t.Helper()
	for _, dir := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		if _, err := os.Stat(filepath.Join(dir, "ox")); err == nil {
			t.Skipf("an ox in %s means the hook shell already finds one", dir)
		}
	}
}

func TestRunOxInPathCheck_FixSlugReachesTheFix(t *testing.T) {
	skipIfSystemPathHasOx(t)
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is required: the check probes the hook shell")
	}
	for name, tc := range map[string]struct {
		opts      doctorOptions
		wantBlock bool
	}{
		"report only":                  {opts: doctorOptions{}},
		"plain --fix":                  {opts: doctorOptions{fix: true}},
		"--fix-slug naming this check": {opts: doctorOptions{fix: true, fixSlugs: []string{CheckSlugOxInPath}}, wantBlock: true},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("SHELL", zsh)
			t.Setenv("ZDOTDIR", "")
			t.Setenv("SAGEOX_NO_MODIFY_PATH", "")

			runOxInPathCheck(tc.opts)

			zshenv := filepath.Join(home, ".zshenv")
			if tc.wantBlock {
				data, err := os.ReadFile(zshenv)
				require.NoError(t, err)
				assert.Contains(t, string(data), "# >>> ox >>>")
			} else {
				assert.NoFileExists(t, zshenv)
			}
		})
	}
}

// The repair edits a machine-level file, so it must run from anywhere: outside
// a git repository, and before login. The setup gate used to answer first.
// Failure prevented: the install script and README point at
// `ox doctor --fix-slug ox-in-path`, and it prints "Not inside a git repository".
func TestDoctorFixSlugOxInPath_RunsOutsideAnyRepository(t *testing.T) {
	skipIfSystemPathHasOx(t)
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is required: the check probes the hook shell")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", zsh)
	t.Setenv("ZDOTDIR", "")
	t.Setenv("SAGEOX_NO_MODIFY_PATH", "")
	t.Chdir(t.TempDir()) // not a git repository

	var out bytes.Buffer
	doctorCmd.SetOut(&out)
	t.Cleanup(func() {
		doctorCmd.SetOut(nil)
		_ = doctorCmd.Flags().Set("fix-slug", "")
		doctorCmd.Flags().Lookup("fix-slug").Changed = false
	})
	require.NoError(t, doctorCmd.Flags().Set("fix-slug", CheckSlugOxInPath))
	// the summary view hides a passing check's message, which is where the
	// restart and undo instructions are
	require.NoError(t, doctorCmd.Flags().Set("verbose", "true"))
	t.Cleanup(func() {
		_ = doctorCmd.Flags().Set("verbose", "false")
		doctorCmd.Flags().Lookup("verbose").Changed = false
	})

	_ = doctorCmd.RunE(doctorCmd, nil)

	assert.NotContains(t, out.String(), "Not inside a git repository")
	assert.Contains(t, out.String(), "added ", "the repair's message must reach the user")
	assert.Contains(t, out.String(), ".zshenv")
	data, readErr := os.ReadFile(filepath.Join(home, ".zshenv"))
	require.NoError(t, readErr, out.String())
	assert.Contains(t, string(data), "# >>> ox >>>")
}

func TestMachineLevelOptions_PassesVerboseThrough(t *testing.T) {
	t.Cleanup(func() {
		_ = doctorCmd.Flags().Set("verbose", "false")
		doctorCmd.Flags().Lookup("verbose").Changed = false
	})
	assert.False(t, machineLevelOptions(doctorCmd, []string{CheckSlugOxInPath}).verbose)

	require.NoError(t, doctorCmd.Flags().Set("verbose", "true"))
	opts := machineLevelOptions(doctorCmd, []string{CheckSlugOxInPath})

	assert.True(t, opts.verbose, "--verbose must reach the renderer")
	assert.True(t, opts.fix)
	assert.Equal(t, []string{CheckSlugOxInPath}, opts.fixSlugs)
}

func TestMachineLevelFixOnly(t *testing.T) {
	tests := []struct {
		slugs []string
		want  bool
	}{
		{nil, false},
		{[]string{CheckSlugOxInPath}, true},
		{[]string{CheckSlugOxInPath, CheckSlugOxInPath}, true},
		{[]string{CheckSlugOxInPath, "ledger-path"}, false}, // the other slug needs a project
		{[]string{"ledger-path"}, false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, machineLevelFixOnly(tt.slugs), "%v", tt.slugs)
	}
}

// Plain `ox doctor --fix` skips a NamedFixOnly check, so a hint that sends the
// user there leaves the warning in place.
// Failure prevented: the summary tells the user to run a command that repairs
// nothing, and the same warning comes back.
func TestFixableSlugsHint_NamesTheSlugWhenOnlyANamedFixIsPending(t *testing.T) {
	pathOnly := []fixSlugInfo{{slug: CheckSlugOxInPath, fixLevel: FixLevelConfirm, name: "ox in PATH"}}
	hint := fixableSlugsHint(pathOnly)
	assert.Contains(t, hint, "ox doctor --fix-slug "+CheckSlugOxInPath)
	assert.NotContains(t, hint, "ox doctor --fix`", "plain --fix would not apply it")

	mixed := append([]fixSlugInfo{{slug: "config-json", fixLevel: FixLevelSuggested, name: "config"}}, pathOnly...)
	hint = fixableSlugsHint(mixed)
	assert.Contains(t, hint, "ox doctor --fix`", "the rest are fixed by plain --fix")
	assert.Contains(t, hint, "ox doctor --fix-slug "+CheckSlugOxInPath)

	ordinary := []fixSlugInfo{{slug: "config-json", fixLevel: FixLevelSuggested, name: "config"}}
	assert.NotContains(t, fixableSlugsHint(ordinary), "--fix-slug")
}

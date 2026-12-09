package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/doctor/checks"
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
	runAsInstalledOx(t)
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
	runAsInstalledOx(t)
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

	// no --verbose: this is the command the installer and README print
	_ = doctorCmd.RunE(doctorCmd, nil)

	assert.NotContains(t, out.String(), "Not inside a git repository")
	assert.Contains(t, out.String(), "added ", "the repair's message must reach the user")
	assert.Contains(t, out.String(), ".zshenv")
	assert.Contains(t, out.String(), "To undo", "the default view must say how to undo the edit")
	data, readErr := os.ReadFile(filepath.Join(home, ".zshenv"))
	require.NoError(t, readErr, out.String())
	assert.Contains(t, string(data), "# >>> ox >>>")
}

// After a repair the check passes, and the summary view hides a passing
// check's message. That message is the only place that says what changed in
// ~/.zshenv, to restart the AI coding tool, and how to undo the edit.
// Failure prevented: `ox doctor --fix-slug ox-in-path` edits a dotfile and
// prints only "All checks passed".
func TestDoctorFixSlugOxInPath_ShowsTheRepairWithoutVerbose(t *testing.T) {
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
	t.Chdir(t.TempDir())

	// an ox the real hook-shell probe can find once ~/.zshenv names its directory.
	// The check writes the real path, and macOS links the temp root elsewhere.
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	binDir := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	ox := filepath.Join(binDir, "ox")
	require.NoError(t, os.WriteFile(ox, []byte("#!/bin/sh\n"), 0o755))
	old := newOxInPathCheck
	newOxInPathCheck = func() *checks.OxInPathCheck {
		return checks.NewOxInPathCheckForTest(
			func(string) (string, error) { return "", exec.ErrNotFound },
			nil, // the real probe: a non-interactive zsh reading ~/.zshenv
			func() (string, error) { return ox, nil })
	}
	t.Cleanup(func() { newOxInPathCheck = old })

	var out bytes.Buffer
	doctorCmd.SetOut(&out)
	t.Cleanup(func() {
		doctorCmd.SetOut(nil)
		_ = doctorCmd.Flags().Set("fix-slug", "")
		doctorCmd.Flags().Lookup("fix-slug").Changed = false
	})
	require.NoError(t, doctorCmd.Flags().Set("fix-slug", CheckSlugOxInPath))

	require.NoError(t, doctorCmd.RunE(doctorCmd, nil), out.String())

	data, readErr := os.ReadFile(filepath.Join(home, ".zshenv"))
	require.NoError(t, readErr, out.String())
	assert.Contains(t, string(data), binDir, "the repair writes the block")
	assert.Contains(t, out.String(), "added "+binDir, "the default view must say what changed")
	assert.Contains(t, out.String(), "restart your AI coding tool")
	assert.Contains(t, out.String(), "To undo")
}

// runAsInstalledOx makes the command run the real check and the real probe as an
// installed `ox`. The test binary is named otherwise, and the repair saves no
// directory for a file that is not named `ox`.
func runAsInstalledOx(t *testing.T) {
	t.Helper()
	ox := filepath.Join(t.TempDir(), "ox")
	require.NoError(t, os.WriteFile(ox, []byte("#!/bin/sh\n"), 0o755))
	old := newOxInPathCheck
	newOxInPathCheck = func() *checks.OxInPathCheck {
		return checks.NewOxInPathCheckForTest(
			func(string) (string, error) { return "", exec.ErrNotFound },
			nil,
			func() (string, error) { return ox, nil })
	}
	t.Cleanup(func() { newOxInPathCheck = old })
}

// stubOxInPathCheck makes the command run the real check against an ox it
// cannot find in the hook shell, without starting a shell.
func stubOxInPathCheck(t *testing.T) {
	t.Helper()
	old := newOxInPathCheck
	newOxInPathCheck = func() *checks.OxInPathCheck {
		return checks.NewOxInPathCheckForTest(
			func(string) (string, error) { return "", exec.ErrNotFound },
			func(context.Context, string, string) (string, error) { return "", checks.ErrNotFoundInShell },
			func() (string, error) { return "/opt/ox/bin/ox", nil })
	}
	t.Cleanup(func() { newOxInPathCheck = old })
}

func doctorJSON(t *testing.T, run func()) JSONDoctorOutput {
	t.Helper()
	oldCfg := cfg
	cfg = &config.Config{JSON: true}
	t.Cleanup(func() { cfg = oldCfg })
	var out bytes.Buffer
	doctorCmd.SetOut(&out)
	t.Cleanup(func() { doctorCmd.SetOut(nil) })

	run()

	var got JSONDoctorOutput
	require.NoError(t, json.Unmarshal(out.Bytes(), &got), out.String())
	require.Len(t, got.Categories, 1, out.String())
	require.Len(t, got.Categories[0].Checks, 1, out.String())
	return got
}

// `ox doctor --json` names the check by slug and lists its repair in
// available_fixes only when that repair can change the result. A person who
// opted out, or a repair that already ran, gets the steps instead.
// Failure prevented: the machine-level JSON has no slug, or doctor tells a
// person who set SAGEOX_NO_MODIFY_PATH=1 to run the repair that refuses to run.
func TestOxInPathJSON_OffersTheRepairOnlyWhereItCanRun(t *testing.T) {
	tests := []struct {
		name        string
		optOut      bool
		run         func()
		wantOffered bool
	}{
		{
			name:        "ox doctor, ~/.zshenv writable",
			run:         func() { displayDoctorResults(doctorCmd, ecosystemOxInPath(doctorOptions{}), doctorOptions{}) },
			wantOffered: true,
		},
		{
			name:   "ox doctor, opted out",
			optOut: true,
			run:    func() { displayDoctorResults(doctorCmd, ecosystemOxInPath(doctorOptions{}), doctorOptions{}) },
		},
		{
			name:   "ox doctor --fix-slug ox-in-path, opted out",
			optOut: true,
			run:    func() { _ = runMachineLevelDoctor(doctorCmd, []string{CheckSlugOxInPath}) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("SHELL", "/bin/zsh")
			t.Setenv("ZDOTDIR", "")
			t.Setenv("SAGEOX_NO_MODIFY_PATH", "")
			if tt.optOut {
				t.Setenv("SAGEOX_NO_MODIFY_PATH", "1")
			}
			stubOxInPathCheck(t)

			got := doctorJSON(t, tt.run)

			check := got.Categories[0].Checks[0]
			assert.Equal(t, "warning", check.Status, check.Message)
			assert.Equal(t, CheckSlugOxInPath, check.Slug, "the slug still names the check")
			if tt.wantOffered {
				assert.Equal(t, string(FixLevelConfirm), check.FixLevel)
				require.Len(t, got.AvailableFixes, 1)
				assert.Equal(t, CheckSlugOxInPath, got.AvailableFixes[0].Slug)
			} else {
				assert.Equal(t, string(FixLevelCheckOnly), check.FixLevel)
				assert.Empty(t, got.AvailableFixes, "the repair cannot run here")
			}
			assert.NoFileExists(t, filepath.Join(home, ".zshenv"))
		})
	}
}

// ecosystemOxInPath builds the Ecosystem category the way a full doctor run does.
func ecosystemOxInPath(opts doctorOptions) []checkCategory {
	return enrichWithFixMetadata([]checkCategory{{name: "Ecosystem", checks: []checkResult{runOxInPathCheck(opts)}}})
}

// The summary tells the person what to run next. For a repair that cannot run
// here it must not name that repair.
// Failure prevented: an opted-out person runs the suggested command and gets
// the same warning back.
func TestDoctorFixSlugOxInPath_DoesNotSuggestItselfWhenOptedOut(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("ZDOTDIR", "")
	t.Setenv("SAGEOX_NO_MODIFY_PATH", "1")
	stubOxInPathCheck(t)

	var out bytes.Buffer
	doctorCmd.SetOut(&out)
	t.Cleanup(func() { doctorCmd.SetOut(nil) })
	_ = runMachineLevelDoctor(doctorCmd, []string{CheckSlugOxInPath})

	assert.Contains(t, out.String(), "SAGEOX_NO_MODIFY_PATH is set", "the reason reaches the person")
	assert.NotContains(t, out.String(), "--fix-slug "+CheckSlugOxInPath)
	assert.NotContains(t, out.String(), "[confirm]")
}

func TestMachineLevelOptions_AlwaysUsesTheFullView(t *testing.T) {
	opts := machineLevelOptions([]string{CheckSlugOxInPath})

	assert.True(t, opts.verbose, "the summary view hides the repair's message")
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

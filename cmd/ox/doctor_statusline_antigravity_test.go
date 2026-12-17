package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/constants"
	agyhooks "github.com/sageox/ox/internal/hooks/antigravity"
)

// agyResult is the part of a checkResult a case asserts.
type agyResult struct {
	passed, skipped, warning bool
	message                  string
}

// TestCheckAntigravityStatusLine walks every state of ox's status line in
// agy's user-wide settings, with and without fix. Failure prevented: a
// coworker whose agy hooks predate the status line never gets it; doctor
// "repairs" a coworker's own agy status line away; `statusline off` leaves
// ox's line in agy; or doctor rewrites an agy settings file it cannot parse.
func TestCheckAntigravityStatusLine(t *testing.T) {
	const (
		current = `{"statusLine":{"type":"command","command":"` + constants.OxStatuslineCommandAntigravity + `","padding":0,"enabled":true,"stack_with_default":true},"model":"gemini-3-pro"}`
		stale   = `{"statusLine":{"type":"command","command":"ox statusline","padding":2},"model":"gemini-3-pro"}`
		foreign = `{"statusLine":{"type":"command","command":"starship statusline"},"model":"gemini-3-pro"}`
		// a coworker's own command that also calls ox is theirs, not ox's
		composite = `{"statusLine":{"type":"command","command":"starship prompt; ox statusline"},"model":"gemini-3-pro"}`
		none      = `{"model":"gemini-3-pro","futureSetting":{"nested":[1]}}`
		broken    = `{"statusLine": {`
	)

	tests := []struct {
		name     string
		noAgy    bool   // agy's CLI data dir does not exist
		file     string // settings.json content; "" writes no file
		dirFile  bool   // a directory where settings.json belongs (unreadable)
		off      bool   // ox config set statusline off
		noHooks  bool   // ox's agy hooks not installed
		fix      bool
		want     agyResult
		after    agyhooks.StatusLineState // state on disk afterwards
		keepFile bool                     // file must be byte-identical afterwards
	}{
		{name: "agy not installed", noAgy: true, want: agyResult{skipped: true, message: "not installed"}},
		{name: "agy not installed, fix", noAgy: true, fix: true, want: agyResult{skipped: true, message: "not installed"}},

		{name: "hooks not installed", file: none, noHooks: true, want: agyResult{skipped: true, message: "hooks not installed"}, after: agyhooks.StatusLineMissing, keepFile: true},
		{name: "hooks not installed, fix", file: none, noHooks: true, fix: true, want: agyResult{skipped: true, message: "hooks not installed"}, after: agyhooks.StatusLineMissing, keepFile: true},

		{name: "on, current", file: current, want: agyResult{passed: true, message: "ox status line installed"}, after: agyhooks.StatusLineCurrent, keepFile: true},
		{name: "on, current, fix", file: current, fix: true, want: agyResult{passed: true, message: "ox status line installed"}, after: agyhooks.StatusLineCurrent, keepFile: true},

		{name: "on, missing", file: none, want: agyResult{message: "status line missing"}, after: agyhooks.StatusLineMissing, keepFile: true},
		{name: "on, missing, fix", file: none, fix: true, want: agyResult{passed: true, message: "installed ox status line"}, after: agyhooks.StatusLineCurrent},
		{name: "on, no settings file, fix", file: "", fix: true, want: agyResult{passed: true, message: "installed ox status line"}, after: agyhooks.StatusLineCurrent},
		{name: "on, stale", file: stale, want: agyResult{message: "status line stale"}, after: agyhooks.StatusLineStale, keepFile: true},
		{name: "on, stale, fix", file: stale, fix: true, want: agyResult{passed: true, message: "installed ox status line"}, after: agyhooks.StatusLineCurrent},

		{name: "foreign", file: foreign, want: agyResult{passed: true, message: "custom statusLine kept"}, after: agyhooks.StatusLineForeign, keepFile: true},
		{name: "foreign, fix", file: foreign, fix: true, want: agyResult{passed: true, message: "custom statusLine kept"}, after: agyhooks.StatusLineForeign, keepFile: true},
		{name: "composite with ox, fix", file: composite, fix: true, want: agyResult{passed: true, message: "custom statusLine kept"}, after: agyhooks.StatusLineForeign, keepFile: true},
		{name: "off, composite with ox, fix", file: composite, off: true, fix: true, want: agyResult{passed: true, message: "custom statusLine kept"}, after: agyhooks.StatusLineForeign, keepFile: true},
		{name: "off, foreign, fix", file: foreign, off: true, fix: true, want: agyResult{passed: true, message: "custom statusLine kept"}, after: agyhooks.StatusLineForeign, keepFile: true},

		{name: "off, absent", file: none, off: true, want: agyResult{passed: true, message: "statusline on to show it"}, after: agyhooks.StatusLineMissing, keepFile: true},
		{name: "off, absent, fix", file: none, off: true, fix: true, want: agyResult{passed: true, message: "statusline on to show it"}, after: agyhooks.StatusLineMissing, keepFile: true},
		{name: "off, present", file: current, off: true, want: agyResult{message: "off but still installed"}, after: agyhooks.StatusLineCurrent, keepFile: true},
		{name: "off, present, fix", file: current, off: true, fix: true, want: agyResult{passed: true, message: "removed ox status line"}, after: agyhooks.StatusLineMissing},
		// the line is removed even when no hooks remain to justify it
		{name: "off, stale, hooks gone, fix", file: stale, off: true, noHooks: true, fix: true, want: agyResult{passed: true, message: "removed ox status line"}, after: agyhooks.StatusLineMissing},

		{name: "malformed", file: broken, want: agyResult{passed: true, warning: true, message: "cannot read"}, keepFile: true},
		{name: "malformed, fix", file: broken, fix: true, want: agyResult{passed: true, warning: true, message: "cannot read"}, keepFile: true},
		{name: "unreadable, fix", dirFile: true, fix: true, want: agyResult{passed: true, warning: true, message: "cannot read"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := isolateAgy(t, !tt.noAgy)
			if tt.off {
				// before the file is written: setting off removes ox's line itself,
				// so a line still there means it was changed from elsewhere
				require.NoError(t, SetConfigValue("statusline", "off", ConfigLevelUser, ""))
			}
			if tt.file != "" {
				require.NoError(t, os.WriteFile(path, []byte(tt.file), 0o600))
			}
			if tt.dirFile {
				require.NoError(t, os.MkdirAll(path, 0o700))
			}

			res := checkAntigravityStatusLineAt(tt.fix, func() bool { return !tt.noHooks })

			assert.Equal(t, tt.want.passed, res.passed, "passed: %s", res.message)
			assert.Equal(t, tt.want.skipped, res.skipped, "skipped: %s", res.message)
			assert.Equal(t, tt.want.warning, res.warning, "warning: %s", res.message)
			assert.Contains(t, res.message, tt.want.message)
			if !tt.want.passed && !tt.want.skipped {
				assert.Contains(t, res.detail, path, "a failure names the file")
			}
			if tt.want.warning {
				assert.Contains(t, res.detail, path, "a warning names the file")
			}

			if tt.noAgy {
				assert.NoDirExists(t, filepath.Dir(path), "doctor never creates agy config")
				return
			}
			if tt.keepFile {
				if tt.file == "" {
					assert.NoFileExists(t, path)
				} else {
					got, err := os.ReadFile(path)
					require.NoError(t, err)
					assert.Equal(t, tt.file, string(got), "file must be untouched")
				}
			}
			if tt.file != broken && !tt.dirFile && (tt.file != "" || tt.fix) {
				got := readAgySettings(t, path)
				assert.Equal(t, tt.after, agyhooks.ClassifyStatusLine(got), "status line on disk")
				if tt.file != "" {
					assert.Contains(t, string(got["model"]), "gemini-3-pro", "agy's own settings survive")
				}
			}
			if tt.fix && tt.want.passed && !tt.keepFile {
				again := checkAntigravityStatusLineAt(false, func() bool { return !tt.noHooks })
				// with no hooks left, a clean agy is out of scope rather than passed
				assert.Equal(t, !tt.noHooks, again.passed, "a repaired line passes the next run: %s", again.message)
				assert.Equal(t, tt.noHooks, again.skipped, again.message)
			}
		})
	}
}

// TestCheckAntigravityStatusLine_RepairFailsOnReadOnlySettings proves a
// repair that cannot write agy's settings is reported as failed. Failure
// prevented: `ox doctor` reports ox's line installed (or removed) when agy's
// settings directory is read-only, so the coworker never learns why agy does
// not show it, or still runs it after `ox config set statusline off`.
func TestCheckAntigravityStatusLine_RepairFailsOnReadOnlySettings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permission bits do not stop writes on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	const (
		current = `{"statusLine":{"type":"command","command":"` + constants.OxStatuslineCommandAntigravity + `","padding":0,"enabled":true,"stack_with_default":true},"model":"gemini-3-pro"}`
		none    = `{"model":"gemini-3-pro"}`
	)
	tests := []struct {
		name  string
		file  string
		off   bool
		after agyhooks.StatusLineState
	}{
		{name: "install with the setting on", file: none, after: agyhooks.StatusLineMissing},
		{name: "remove with the setting off", file: current, off: true, after: agyhooks.StatusLineCurrent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := isolateAgy(t, true)
			if tt.off {
				require.NoError(t, SetConfigValue("statusline", "off", ConfigLevelUser, ""))
			}
			require.NoError(t, os.WriteFile(path, []byte(tt.file), 0o600))
			store := filepath.Dir(path)
			require.NoError(t, os.Chmod(store, 0o500))
			t.Cleanup(func() { _ = os.Chmod(store, 0o700) })

			res := checkAntigravityStatusLineAt(true, func() bool { return true })

			assert.False(t, res.passed, "a repair that wrote nothing must not pass: %s", res.message)
			assert.False(t, res.skipped, res.message)
			assert.False(t, res.warning, res.message)
			assert.Equal(t, "repair failed", res.message)
			assert.NotEmpty(t, res.detail, "the failure says why")
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tt.file, string(got), "settings are untouched")
			assert.Equal(t, tt.after, agyhooks.ClassifyStatusLine(readAgySettings(t, path)))
		})
	}
}

// TestCheckAntigravityStatusLine_RealHooksCheck drives the doctor check
// through the real antigravity adapter's hook check. Customer promise: after
// `ox integrate install --antigravity` deleting ox's line from agy's settings
// is caught by `ox doctor` and repaired by its fix; with no ox hooks installed
// doctor leaves agy alone.
func TestCheckAntigravityStatusLine_RealHooksCheck(t *testing.T) {
	path := isolateAgy(t, true)
	buildAgyAdapter(t)
	require.NoError(t, os.WriteFile(path, []byte(realAgySettings), 0o600))
	t.Chdir(t.TempDir()) // not this repo: its own agy hooks must not count

	res := checkAntigravityStatusLine(true)
	assert.True(t, res.skipped, "no ox hooks: %s", res.message)
	assert.Equal(t, agyhooks.StatusLineMissing, agyhooks.ClassifyStatusLine(readAgySettings(t, path)))

	origAgy, origUser := integrateAntigravityFlag, integrateUserFlag
	t.Cleanup(func() { integrateAntigravityFlag, integrateUserFlag = origAgy, origUser })
	integrateAntigravityFlag, integrateUserFlag = true, true
	silenceStdout(t, func() {
		require.NoError(t, runIntegrateInstall(integrateInstallCmd, nil))
	})
	require.True(t, checkAntigravityStatusLine(false).passed)

	// the coworker (or agy) drops the line
	_, err := removeAntigravityStatusLine()
	require.NoError(t, err)

	res = checkAntigravityStatusLine(false)
	assert.False(t, res.passed)
	assert.Contains(t, res.message, "missing")

	res = checkAntigravityStatusLine(true)
	assert.True(t, res.passed, res.message)
	got := readAgySettings(t, path)
	assert.Equal(t, agyhooks.StatusLineCurrent, agyhooks.ClassifyStatusLine(got))
	assert.Contains(t, string(got["futureSetting"]), "three", "agy's own settings survive")
}

// TestCheckAntigravityStatusLine_Registered proves `ox doctor --fix
// antigravity-status-line` resolves and auto-fixes like the Claude check.
func TestCheckAntigravityStatusLine_Registered(t *testing.T) {
	dc := GetDoctorCheck(CheckSlugAgyStatusLine)
	require.NotNil(t, dc)
	assert.Equal(t, FixLevelAuto, dc.FixLevel)
	assert.Equal(t, GetDoctorCheck(CheckSlugClaudeStatusLine).FixLevel, dc.FixLevel)
}

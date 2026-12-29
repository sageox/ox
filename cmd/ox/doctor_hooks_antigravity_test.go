package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agyhooks "github.com/sageox/ox/internal/hooks/antigravity"
)

// fakeAgyAgent stands in for AntigravityAgent so the state table needs no
// adapter subprocess.
type fakeAgyAgent struct {
	cli, project           bool
	projectHooks, usrHooks bool
	installErr             error
	userHooksErr           error
	installs               []bool // the `user` argument of each Install call
}

func (f *fakeAgyAgent) Name() string { return "Antigravity" }
func (f *fakeAgyAgent) Install(user bool) error {
	f.installs = append(f.installs, user)
	if f.installErr != nil {
		return f.installErr
	}
	if user {
		f.usrHooks = true
	} else {
		f.projectHooks = true
	}
	return nil
}
func (f *fakeAgyAgent) UserHooksErr() error  { return f.userHooksErr }
func (f *fakeAgyAgent) Uninstall(bool) error { return nil }
func (f *fakeAgyAgent) HasHooks(user bool) bool {
	if user {
		return f.usrHooks
	}
	return f.projectHooks
}
func (f *fakeAgyAgent) List() map[string]bool { return nil }
func (f *fakeAgyAgent) Detect() bool          { return f.cli || f.project }
func (f *fakeAgyAgent) DetectProject() bool   { return f.project }
func (f *fakeAgyAgent) DetectCLI() bool       { return f.cli }
func (f *fakeAgyAgent) SupportsHooks() bool   { return true }

// sageoxProject returns a directory `config.IsInitialized` accepts.
func sageoxProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".sageox", "config.json"), []byte("{}"), 0o644))
	return root
}

// TestCheckAntigravityHooks walks every state of ox's agy hooks. Failure
// prevented: a coworker who starts using agy in a repo already on SageOx gets
// no recording and no status line until they learn to run
// `ox integrate install --antigravity`; or doctor writes agy hooks into a repo
// that is not on SageOx, or over hooks that are already there.
func TestCheckAntigravityHooks(t *testing.T) {
	initialized := sageoxProject(t)
	plain := t.TempDir()

	tests := []struct {
		name        string
		agent       fakeAgyAgent
		gitRoot     string
		fix         bool
		adapterErr  error
		wantWarning bool
		wantPassed  bool
		wantSkipped bool
		wantMessage string
		wantInstall []bool
	}{
		{name: "agy not detected", gitRoot: initialized, fix: true, wantSkipped: true, wantMessage: "Antigravity not detected"},
		{name: "project hooks installed", agent: fakeAgyAgent{cli: true, projectHooks: true}, gitRoot: initialized, fix: true,
			wantPassed: true, wantMessage: "installed (project)"},
		{name: "user hooks installed", agent: fakeAgyAgent{cli: true, usrHooks: true}, gitRoot: initialized, fix: true,
			wantPassed: true, wantMessage: "installed (user)"},
		{name: "user hooks cover a repo not on SageOx", agent: fakeAgyAgent{cli: true, usrHooks: true}, gitRoot: plain, fix: true,
			wantPassed: true, wantMessage: "installed (user)"},
		{name: "repo not on SageOx, fix", agent: fakeAgyAgent{cli: true}, gitRoot: plain, fix: true,
			wantSkipped: true, wantMessage: "not in a SageOx project"},
		{name: "outside a repo, fix", agent: fakeAgyAgent{cli: true}, gitRoot: "", fix: true,
			wantSkipped: true, wantMessage: "not in a SageOx project"},
		{name: "agy installed, no hooks, no fix", agent: fakeAgyAgent{cli: true}, gitRoot: initialized,
			wantMessage: "not installed"},
		{name: "agy installed, no hooks, fix", agent: fakeAgyAgent{cli: true}, gitRoot: initialized, fix: true,
			wantPassed: true, wantMessage: "installed (project)", wantInstall: []bool{false}},
		{name: "agy config in repo only, fix", agent: fakeAgyAgent{project: true}, gitRoot: initialized, fix: true,
			wantPassed: true, wantMessage: "installed (project)", wantInstall: []bool{false}},
		{name: "adapter missing, fix", agent: fakeAgyAgent{cli: true}, gitRoot: initialized, fix: true,
			adapterErr: errors.New(`adapter "antigravity" not found`), wantPassed: true, wantWarning: true,
			wantMessage: "Antigravity adapter not found"},
		{name: "adapter missing, repo not on SageOx", agent: fakeAgyAgent{cli: true}, gitRoot: plain, fix: true,
			adapterErr: errors.New(`adapter "antigravity" not found`), wantSkipped: true, wantMessage: "not in a SageOx project"},
		{name: "adapter missing, agy not detected", gitRoot: initialized, fix: true,
			adapterErr: errors.New(`adapter "antigravity" not found`), wantSkipped: true, wantMessage: "Antigravity not detected"},
		// "could not look" must not read as "none": the unreadable file may hold ox's hooks
		{name: "user hooks unreadable, fix", agent: fakeAgyAgent{cli: true, userHooksErr: errors.New("read /home/devon/.gemini/config/hooks.json: invalid character")},
			gitRoot: initialized, fix: true, wantPassed: true, wantWarning: true, wantMessage: "cannot read user hooks"},
		{name: "user hooks unreadable, project hooks installed", agent: fakeAgyAgent{cli: true, projectHooks: true, userHooksErr: errors.New("read hooks.json: invalid character")},
			gitRoot: initialized, fix: true, wantPassed: true, wantMessage: "installed (project)"},
		{name: "install fails", agent: fakeAgyAgent{cli: true, installErr: errors.New("adapter not found")}, gitRoot: initialized, fix: true,
			wantMessage: "install failed", wantInstall: []bool{false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := tt.agent
			res := checkAntigravityHooksFor(&agent, tt.gitRoot, tt.fix, func() error { return tt.adapterErr })
			assert.Equal(t, antigravityHooksCheckName, res.name)
			assert.Equal(t, tt.wantPassed, res.passed, "passed: %s / %s", res.message, res.detail)
			assert.Equal(t, tt.wantSkipped, res.skipped, "skipped: %s", res.message)
			assert.Equal(t, tt.wantWarning, res.warning, "warning: %s", res.message)
			assert.Equal(t, tt.wantMessage, res.message)
			assert.Equal(t, tt.wantInstall, agent.installs, "Install calls (user argument)")
			if !tt.wantPassed && !tt.wantSkipped && tt.agent.installErr == nil {
				assert.Contains(t, res.detail, "ox integrate install --antigravity")
			}
			if tt.wantWarning && tt.adapterErr != nil {
				assert.Contains(t, res.detail, "ox-adapter-antigravity", "the warning names the missing adapter")
			}
			if tt.wantWarning && tt.agent.userHooksErr != nil {
				assert.Contains(t, res.detail, tt.agent.userHooksErr.Error(), "the warning names the unreadable file")
			}
			if tt.wantPassed && len(tt.wantInstall) > 0 {
				again := checkAntigravityHooksFor(&agent, tt.gitRoot, false, func() error { return nil })
				assert.True(t, again.passed, "installed hooks pass the next run: %s", again.message)
			}
		})
	}
}

// TestCheckAntigravityHooks_DoctorInstallsHooksAndStatusLine drives the real
// adapter. Customer promise: in a repo already on SageOx, a coworker with agy
// installed runs `ox doctor` and gets ox's agy hooks and ox's status line in
// agy, with no `ox integrate install --antigravity`. Failure also prevented:
// `ox doctor --fix-slug antigravity-hooks` rewrites agy's user-wide settings,
// which only the antigravity-status-line check may change.
func TestCheckAntigravityHooks_DoctorInstallsHooksAndStatusLine(t *testing.T) {
	settings := isolateAgy(t, true)
	buildAgyAdapter(t)
	require.NoError(t, os.WriteFile(settings, []byte(realAgySettings), 0o600))
	gitRoot := sageoxProject(t)
	initTestGitRepo(t, gitRoot)
	t.Chdir(gitRoot)

	// the registered checks are what `ox doctor --fix-slug <slug>` runs
	hooksCheck := GetDoctorCheck(CheckSlugAgyHooks)
	statusLineCheck := GetDoctorCheck(CheckSlugAgyStatusLine)
	require.NotNil(t, hooksCheck)
	require.NotNil(t, statusLineCheck)

	res := hooksCheck.Run(false)
	require.False(t, res.skipped, "agy's data directory exists, so agy is detected: %s", res.message)
	assert.False(t, res.passed, "no hooks yet: %s", res.message)
	assert.NoFileExists(t, filepath.Join(gitRoot, ".agents", "hooks.json"), "a check without fix writes nothing")

	silenceStdout(t, func() { res = hooksCheck.Run(true) })
	require.True(t, res.passed, "%s / %s", res.message, res.detail)
	assert.FileExists(t, filepath.Join(gitRoot, ".agents", "hooks.json"),
		"ox doctor must install ox's agy hooks in a SageOx project")
	before, err := os.ReadFile(settings)
	require.NoError(t, err)
	assert.Equal(t, realAgySettings, string(before),
		"the hooks repair leaves agy's user-wide settings to the status line check")

	// plain `ox doctor` runs the status line check next, now that hooks exist
	res = statusLineCheck.Run(true)
	require.True(t, res.passed, "%s / %s", res.message, res.detail)
	got := readAgySettings(t, settings)
	assert.Equal(t, agyhooks.StatusLineCurrent, agyhooks.ClassifyStatusLine(got),
		"ox doctor must show ox's status line in agy")
	assert.Contains(t, string(got["futureSetting"]), "three", "agy's own settings survive")

	assert.True(t, checkAntigravityHooks(false).passed, "installed hooks pass the next run")
	assert.True(t, checkAntigravityStatusLine(false).passed, "the status line check agrees")
}

// TestCheckAntigravityHooks_UnreadableUserHooks drives the real adapter.
// Failure prevented: an agy user hooks file ox cannot parse reads as "no
// hooks", so `ox doctor` installs project hooks over it and reports a clean
// install without naming the broken file.
func TestCheckAntigravityHooks_UnreadableUserHooks(t *testing.T) {
	isolateAgy(t, true) // HOME is a temp dir: the real ~/.gemini is never read
	// os.UserHomeDir reads USERPROFILE on Windows, which isolateAgy leaves set
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	buildAgyAdapter(t)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	// this test writes a broken hooks file: never into a real home directory
	require.Equal(t, os.Getenv("HOME"), home, "home must be the isolated temp dir")
	userHooks := filepath.Join(home, ".gemini", "config", "hooks.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(userHooks), 0o755))
	require.NoError(t, os.WriteFile(userHooks, []byte(`{"sageox": {`), 0o600))
	gitRoot := sageoxProject(t)
	initTestGitRepo(t, gitRoot)
	t.Chdir(gitRoot)

	var res checkResult
	silenceStdout(t, func() { res = checkAntigravityHooks(true) })
	assert.True(t, res.warning, "an unreadable user hooks file is reported: %s", res.message)
	assert.Equal(t, "cannot read user hooks", res.message)
	assert.Contains(t, res.detail, userHooks, "the warning names the file")
	assert.NoFileExists(t, filepath.Join(gitRoot, ".agents", "hooks.json"),
		"doctor does not install over a user hooks file it could not read")
	got, err := os.ReadFile(userHooks)
	require.NoError(t, err)
	assert.Equal(t, `{"sageox": {`, string(got), "the user hooks file is untouched")
}

// TestCheckAntigravityHooks_Registered proves plain `ox doctor` applies the
// install: an unregistered check is fixed only under --fix.
func TestCheckAntigravityHooks_Registered(t *testing.T) {
	dc := GetDoctorCheck(CheckSlugAgyHooks)
	require.NotNil(t, dc)
	assert.Equal(t, FixLevelAuto, dc.FixLevel)
	assert.True(t, doctorOptions{}.shouldFix(CheckSlugAgyHooks), "plain `ox doctor` installs the hooks")
}

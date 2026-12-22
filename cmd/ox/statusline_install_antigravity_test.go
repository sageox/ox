package main

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sageox/agentx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/constants"
	agyhooks "github.com/sageox/ox/internal/hooks/antigravity"
	"github.com/sageox/ox/internal/session/adapters"
)

// isolateAgy gives the test its own home, user config and agy store, and
// returns agy's settings.json path. The store directory exists unless
// withStore is false, which is a coworker who does not use agy.
func isolateAgy(t *testing.T, withStore bool) string {
	t.Helper()
	isolateUserConfig(t)
	t.Setenv("HOME", t.TempDir())
	store := filepath.Join(t.TempDir(), "antigravity-cli")
	if withStore {
		require.NoError(t, os.MkdirAll(store, 0o700))
	}
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", store)
	// no adapter: a hooks check must not find a developer's real one
	t.Setenv("OX_ADAPTER_PATH", t.TempDir())
	adapters.Unregister("antigravity")
	t.Cleanup(func() { adapters.Unregister("antigravity") })
	return filepath.Join(store, "settings.json")
}

func readAgySettings(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	m, err := agyhooks.ParseSettings(data)
	require.NoError(t, err)
	return m
}

// realAgySettings is shaped like a settings.json agy writes, with a key no
// current agy has, as a newer agy would add.
const realAgySettings = `{
  "$schema": "https://antigravity.google/schemas/cli-settings.json",
  "model": "gemini-3-pro",
  "permissions": {"allow": ["run_command(go test *)"], "deny": []},
  "trustedWorkspaces": ["/Users/devon/src/app"],
  "usageIndicators": true,
  "futureSetting": {"nested": [1, "two", {"three": 3}]}
}
`

// --- A. Install and idempotence ---

// TestSyncAntigravityStatusLine_InstallsOnce proves the sync installs ox's
// line and a second run writes nothing. Failure prevented: no status line in
// agy, or a rewrite of agy's settings on every session start.
func TestSyncAntigravityStatusLine_InstallsOnce(t *testing.T) {
	path := isolateAgy(t, true)

	changed, err := syncAntigravityStatusLine("", agyHooksInstalled)
	require.NoError(t, err)
	assert.True(t, changed)
	m := readAgySettings(t, path)
	assert.Equal(t, agyhooks.StatusLineCurrent, agyhooks.ClassifyStatusLine(m))
	var line map[string]any
	require.NoError(t, json.Unmarshal(m[agyhooks.StatusLineKey], &line))
	assert.Equal(t, map[string]any{
		"type": "command", "command": constants.OxStatuslineCommandAntigravity, "stack_with_default": true,
	}, line)
	assert.NotContains(t, string(mustRead(t, path)), "\\u0026", "the shell command must be written unescaped")

	if runtime.GOOS != "windows" { // Windows has no POSIX mode bits
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	before := mustRead(t, path)
	changed, err = syncAntigravityStatusLine("", agyHooksInstalled)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, before, mustRead(t, path))

	state, gotPath, agyInstalled, err := antigravityStatusLineState()
	require.NoError(t, err)
	assert.Equal(t, agyhooks.StatusLineCurrent, state, "the state read must see the line just installed")
	assert.Equal(t, path, gotPath)
	assert.True(t, agyInstalled)
}

// TestSyncAntigravityStatusLine_NeedsOxHooks proves ox does not install its
// line for a coworker whose agy has no ox hooks. Failure prevented: an ox row
// in agy for someone who never set ox up there.
func TestSyncAntigravityStatusLine_NeedsOxHooks(t *testing.T) {
	path := isolateAgy(t, true)
	changed, err := syncAntigravityStatusLine("", agyHooksCheck)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.NoFileExists(t, path)
}

// TestSyncAntigravityStatusLine_NoAgyNoFile proves ox never creates agy
// config for a coworker who does not use agy.
func TestSyncAntigravityStatusLine_NoAgyNoFile(t *testing.T) {
	path := isolateAgy(t, false)
	changed, err := syncAntigravityStatusLine("", agyHooksInstalled)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.NoDirExists(t, filepath.Dir(path))

	state, _, agyInstalled, err := antigravityStatusLineState()
	require.NoError(t, err)
	assert.False(t, agyInstalled)
	assert.Equal(t, agyhooks.StatusLineMissing, state)
}

// --- B. The coworker's settings survive ---

// TestSyncAntigravityStatusLine_PreservesUnknownKeys is the tolerant-reader
// test: agy's file with a key ox has never seen keeps every key and value.
// Failure prevented: ox wiping a coworker's agy permissions or model.
func TestSyncAntigravityStatusLine_PreservesUnknownKeys(t *testing.T) {
	path := isolateAgy(t, true)
	require.NoError(t, os.WriteFile(path, []byte(realAgySettings), 0o600))
	want, err := agyhooks.ParseSettings([]byte(realAgySettings))
	require.NoError(t, err)

	changed, err := syncAntigravityStatusLine("", agyHooksInstalled)
	require.NoError(t, err)
	require.True(t, changed)

	got := readAgySettings(t, path)
	for k, v := range want {
		assert.JSONEq(t, string(v), string(got[k]), "key %s", k)
	}
	assert.Len(t, got, len(want)+1, "only statusLine is added")
}

// TestSyncAntigravityStatusLine_ForeignKept proves a status line ox did not
// write survives install and removal.
func TestSyncAntigravityStatusLine_ForeignKept(t *testing.T) {
	path := isolateAgy(t, true)
	for _, body := range []string{
		`{"statusLine":{"type":"command","command":"~/bin/mine.sh","padding":1},"model":"x"}`,
		`{"statusLine":true}`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		changed, err := syncAntigravityStatusLine("", agyHooksInstalled)
		require.NoError(t, err)
		assert.False(t, changed)
		changed, err = removeAntigravityStatusLine()
		require.NoError(t, err)
		assert.False(t, changed)
		assert.Equal(t, body, string(mustRead(t, path)))
	}
}

// TestSyncAntigravityStatusLine_MalformedLeftAlone proves a file ox cannot
// parse is reported and left byte-identical. Failure prevented: ox replacing
// a half-written agy settings file with only its own key.
func TestSyncAntigravityStatusLine_MalformedLeftAlone(t *testing.T) {
	path := isolateAgy(t, true)
	body := []byte(`{"model": "gemini", "permissions": {`)
	require.NoError(t, os.WriteFile(path, body, 0o600))

	_, err := syncAntigravityStatusLine("", agyHooksInstalled)
	require.Error(t, err)
	assert.Contains(t, err.Error(), path)
	_, err = removeAntigravityStatusLine()
	require.Error(t, err)
	assert.Equal(t, body, mustRead(t, path))

	_, _, _, err = antigravityStatusLineState()
	assert.Error(t, err, "classify must not report an unreadable file as missing")
}

// TestSyncAntigravityStatusLine_UnreadableIsAnError proves a settings path ox
// cannot read is an error, not "no status line".
func TestSyncAntigravityStatusLine_UnreadableIsAnError(t *testing.T) {
	path := isolateAgy(t, true)
	require.NoError(t, os.MkdirAll(path, 0o700)) // a directory where the file belongs
	_, err := syncAntigravityStatusLine("", agyHooksInstalled)
	require.Error(t, err)
	_, _, _, err = antigravityStatusLineState()
	require.Error(t, err)
}

// TestAntigravityStatusLine_UninspectableStoreIsAnError proves that agy's data
// directory ox cannot inspect is an error, not "agy not installed". Failure
// prevented: doctor skipping with "Antigravity CLI not installed", and the
// install or removal silently doing nothing, when ox never looked.
func TestAntigravityStatusLine_UninspectableStoreIsAnError(t *testing.T) {
	cases := []struct {
		name       string
		breakStore func(t *testing.T, store string)
	}{
		{
			// portable: a stray file where agy's directory belongs
			name: "a file where the store belongs",
			breakStore: func(t *testing.T, store string) {
				require.NoError(t, os.WriteFile(store, []byte("not a directory"), 0o600))
			},
		},
		{
			name: "a parent ox may not search",
			breakStore: func(t *testing.T, store string) {
				// os.Chmod does not deny access on Windows, and root ignores it
				if runtime.GOOS == "windows" {
					t.Skip("os.Chmod cannot make a directory unsearchable on Windows")
				}
				if os.Geteuid() == 0 {
					t.Skip("root ignores directory permissions")
				}
				require.NoError(t, os.MkdirAll(store, 0o700))
				parent := filepath.Dir(store)
				require.NoError(t, os.Chmod(parent, 0o000))
				t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
				_, err := os.Stat(store)
				require.ErrorIs(t, err, fs.ErrPermission, "the store must really be unreadable")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateAgy(t, false)
			t.Setenv("USERPROFILE", os.Getenv("HOME"))
			store := filepath.Join(t.TempDir(), "locked", "antigravity-cli")
			require.NoError(t, os.MkdirAll(filepath.Dir(store), 0o700))
			t.Setenv("ANTIGRAVITY_APP_DATA_DIR", store)
			tc.breakStore(t, store)

			_, _, agyInstalled, err := antigravityStatusLineState()
			require.Error(t, err)
			assert.Contains(t, err.Error(), store, "the error names agy's directory")
			assert.False(t, agyInstalled)

			_, err = syncAntigravityStatusLine("", agyHooksInstalled)
			require.Error(t, err, "an install must not report success")
			_, err = removeAntigravityStatusLine()
			require.Error(t, err, "a removal must not report success")

			res := checkAntigravityStatusLineAt(false, func() bool { return true })
			assert.True(t, res.warning, "doctor warns instead of skipping: %s", res.message)
			assert.False(t, res.skipped, res.message)
		})
	}
}

// --- C. The statusline setting ---

// TestSyncAntigravityStatusLine_OffRemoves proves `statusline off` removes
// ox's line (and only it), and installs nothing.
func TestSyncAntigravityStatusLine_OffRemoves(t *testing.T) {
	path := isolateAgy(t, true)
	_, err := syncAntigravityStatusLine("", agyHooksInstalled)
	require.NoError(t, err)

	require.NoError(t, SetConfigValue("statusline", "off", ConfigLevelUser, ""))
	m := readAgySettings(t, path)
	assert.Equal(t, agyhooks.StatusLineMissing, agyhooks.ClassifyStatusLine(m))

	changed, err := syncAntigravityStatusLine("", agyHooksInstalled)
	require.NoError(t, err)
	assert.False(t, changed, "off installs nothing")
}

// TestSyncAntigravityStatusLine_CoworkerCommandCallingOxKept drives the sync
// both ways over a status line the coworker wrote that also calls ox. Customer
// promise: ox never replaces or removes a status line you set yourself, even
// one that runs ox next to your own prompt.
func TestSyncAntigravityStatusLine_CoworkerCommandCallingOxKept(t *testing.T) {
	path := isolateAgy(t, true)
	doc := []byte(`{"model":"gemini","statusLine":{"type":"command","command":"starship prompt; ox statusline","padding":1}}`)
	require.NoError(t, os.WriteFile(path, doc, 0o600))
	same := func(when string) {
		t.Helper()
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, string(doc), string(got), "%s must leave the coworker's status line as it is", when)
	}

	changed, err := syncAntigravityStatusLine("", agyHooksInstalled)
	require.NoError(t, err)
	assert.False(t, changed)
	same("installing ox's agy hooks")

	require.NoError(t, SetConfigValue("statusline", "off", ConfigLevelUser, ""))
	changed, err = syncAntigravityStatusLine("", agyHooksInstalled)
	require.NoError(t, err)
	assert.False(t, changed)
	same("turning ox's status line off")

	changed, err = removeAntigravityStatusLine()
	require.NoError(t, err)
	assert.False(t, changed)
	same("uninstalling ox's agy hooks")
}

// TestSyncAntigravityStatusLine_StaleUpgraded proves an older ox line is
// brought current with the coworker's own choices kept.
func TestSyncAntigravityStatusLine_StaleUpgraded(t *testing.T) {
	path := isolateAgy(t, true)
	require.NoError(t, os.WriteFile(path,
		[]byte(`{"statusLine":{"type":"command","command":"ox statusline","padding":2,"enabled":true,"stack_with_default":false}}`), 0o600))
	changed, err := syncAntigravityStatusLine("", agyHooksInstalled)
	require.NoError(t, err)
	assert.True(t, changed)
	var line map[string]any
	require.NoError(t, json.Unmarshal(readAgySettings(t, path)[agyhooks.StatusLineKey], &line))
	assert.Equal(t, constants.OxStatuslineCommandAntigravity, line["command"])
	assert.Equal(t, float64(2), line["padding"])
	assert.Equal(t, false, line["stack_with_default"])
}

// --- D. Session start ---

// TestRunAntigravityAgentHook_SessionStartInstallsStatusLine proves a
// teammate who clones a repo with ox's agy hooks gets the line on their first
// agy session, and the hook's stdout stays a single JSON object.
func TestRunAntigravityAgentHook_SessionStartInstallsStatusLine(t *testing.T) {
	path := isolateAgy(t, true)
	require.NoError(t, os.WriteFile(path, []byte(realAgySettings), 0o600))
	repo := t.TempDir()
	require.NoError(t, config.SaveProjectConfig(repo, &config.ProjectConfig{
		ConfigVersion: config.CurrentConfigVersion,
		RepoID:        "repo_test",
	}))
	origPrime := primeForHook
	t.Cleanup(func() { primeForHook = origPrime })
	primeForHook = func(_ string, _ *HookContext, _ io.Writer) error { return nil }

	// Marshaled, not concatenated: a Windows temp path holds backslashes.
	raw, err := json.Marshal(map[string]string{
		"conversationId": "cccccccc-3333-4333-8333-cccccccccccc",
		"cwd":            repo,
	})
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, runAntigravityAgentHook("SessionStart", &agentx.HookInput{RawBytes: raw}, &out))
	assert.Equal(t, "{}\n", out.String(), "the hook's stdout must stay one JSON object")
	assert.Equal(t, agyhooks.StatusLineCurrent, agyhooks.ClassifyStatusLine(readAgySettings(t, path)))
}

// --- E. The real command surface ---

// buildAgyAdapter builds the real ox-adapter-antigravity into its own
// OX_ADAPTER_PATH directory.
func buildAgyAdapter(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("short: builds the real Antigravity adapter")
	}
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "ox-adapter-antigravity"), "./cmd/ox-adapter-antigravity")
	build.Dir = repoPath("..", "..")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	t.Setenv("OX_ADAPTER_PATH", dir)
	adapters.Unregister("antigravity")
}

// TestIntegrateAntigravity_StatusLineFollowsInstallAndSetting drives the
// commands a coworker runs. Customer promise: after `ox integrate install
// --antigravity` the ox status line shows in agy below agy's own, `ox config
// set statusline off|on` takes it away and back at once, and uninstalling
// ox's agy hooks removes it, all without disturbing the rest of agy's
// settings.
func TestIntegrateAntigravity_StatusLineFollowsInstallAndSetting(t *testing.T) {
	path := isolateAgy(t, true)
	buildAgyAdapter(t)
	require.NoError(t, os.WriteFile(path, []byte(realAgySettings), 0o600))

	origAgy, origUser := integrateAntigravityFlag, integrateUserFlag
	t.Cleanup(func() { integrateAntigravityFlag, integrateUserFlag = origAgy, origUser })
	integrateAntigravityFlag, integrateUserFlag = true, true

	silenceStdout(t, func() {
		require.NoError(t, runIntegrateInstall(integrateInstallCmd, nil))
	})
	require.Equal(t, agyhooks.StatusLineCurrent, agyhooks.ClassifyStatusLine(readAgySettings(t, path)),
		"ox integrate install --antigravity must show ox's status line in agy")
	assert.Contains(t, string(readAgySettings(t, path)["permissions"]), "go test", "agy's own settings survive")

	silenceStdout(t, func() {
		require.NoError(t, configSetCmd.RunE(configSetCmd, []string{"statusline", "off"}))
	})
	assert.Equal(t, agyhooks.StatusLineMissing, agyhooks.ClassifyStatusLine(readAgySettings(t, path)),
		"ox config set statusline off must remove the line at once")

	silenceStdout(t, func() {
		require.NoError(t, configSetCmd.RunE(configSetCmd, []string{"statusline", "on"}))
	})
	assert.Equal(t, agyhooks.StatusLineCurrent, agyhooks.ClassifyStatusLine(readAgySettings(t, path)),
		"ox config set statusline on must bring it back while ox's agy hooks are installed")

	silenceStdout(t, func() {
		require.NoError(t, runIntegrateUninstall(integrateUninstallCmd, nil))
	})
	got := readAgySettings(t, path)
	assert.Equal(t, agyhooks.StatusLineMissing, agyhooks.ClassifyStatusLine(got),
		"uninstalling ox's user-wide agy hooks removes its line")
	assert.Contains(t, string(got["futureSetting"]), "three", "agy's own settings survive")
}

// TestInitAntigravity_InstallsStatusLineOutsideRepo drives `ox init`'s hook
// step with agy selected. Customer promise: choosing Antigravity in ox init
// shows ox's status line in agy, and agy's user-wide settings file is never
// staged into the repo.
func TestInitAntigravity_InstallsStatusLineOutsideRepo(t *testing.T) {
	path := isolateAgy(t, true)
	buildAgyAdapter(t)
	require.NoError(t, os.WriteFile(path, []byte(realAgySettings), 0o600))
	gitRoot := t.TempDir()
	initTestGitRepo(t, gitRoot)
	t.Chdir(gitRoot)

	var installed, stageOnly []string
	silenceStdout(t, func() {
		installed, stageOnly = installAgentHooks(gitRoot, true, map[string]bool{"antigravity": true})
	})
	assert.FileExists(t, filepath.Join(gitRoot, ".agents", "hooks.json"))
	assert.Equal(t, agyhooks.StatusLineCurrent, agyhooks.ClassifyStatusLine(readAgySettings(t, path)),
		"ox init with Antigravity selected must show ox's status line in agy")
	for _, p := range append(installed, stageOnly...) {
		assert.NotContains(t, p, "settings.json", "agy's settings are outside the repo and never staged")
	}

	// Project-scope hooks only: the setting must find them through the adapter
	// check for this repo, not only through user-wide hooks.
	silenceStdout(t, func() {
		require.NoError(t, configSetCmd.RunE(configSetCmd, []string{"statusline", "off"}))
	})
	require.Equal(t, agyhooks.StatusLineMissing, agyhooks.ClassifyStatusLine(readAgySettings(t, path)))
	silenceStdout(t, func() {
		require.NoError(t, configSetCmd.RunE(configSetCmd, []string{"statusline", "on"}))
	})
	assert.Equal(t, agyhooks.StatusLineCurrent, agyhooks.ClassifyStatusLine(readAgySettings(t, path)),
		"statusline on inside a repo with ox's project-scope agy hooks must bring the line back")
}

// --- F. Failure paths ---

// TestAntigravityStatusLine_NoHomeIsAnError proves that with no home
// directory and no ANTIGRAVITY_APP_DATA_DIR every entry point reports that it
// cannot find agy's settings. Failure prevented: ox reporting "no status line"
// (and doing nothing, silently) when it never looked.
func TestAntigravityStatusLine_NoHomeIsAnError(t *testing.T) {
	isolateAgy(t, true)
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")

	_, err := syncAntigravityStatusLine("", agyHooksInstalled)
	require.ErrorIs(t, err, errAgySettingsUnavailable)
	_, err = removeAntigravityStatusLine()
	require.ErrorIs(t, err, errAgySettingsUnavailable)
	state, path, agyInstalled, err := antigravityStatusLineState()
	require.ErrorIs(t, err, errAgySettingsUnavailable)
	assert.Equal(t, agyhooks.StatusLineMissing, state)
	assert.Empty(t, path)
	assert.False(t, agyInstalled)
}

// TestAntigravityStatusLineState_StoreWithoutSettingsFile proves agy's data
// directory without a settings.json reads as agy installed with no status
// line, not as an error and not as agy absent.
func TestAntigravityStatusLineState_StoreWithoutSettingsFile(t *testing.T) {
	want := isolateAgy(t, true)
	state, path, agyInstalled, err := antigravityStatusLineState()
	require.NoError(t, err)
	assert.Equal(t, agyhooks.StatusLineMissing, state)
	assert.Equal(t, want, path)
	assert.True(t, agyInstalled)
}

// TestAntigravityHooks_AdapterFailureLeavesStatusLineAlone proves a failed
// hook install or uninstall is returned and does not touch agy's status line.
// Failure prevented: an ox row in agy with no ox hooks behind it, or a line
// removed while ox's hooks are still installed.
func TestAntigravityHooks_AdapterFailureLeavesStatusLineAlone(t *testing.T) {
	path := isolateAgy(t, true) // no adapter on OX_ADAPTER_PATH
	require.NoError(t, os.WriteFile(path, []byte(realAgySettings), 0o600))
	require.Error(t, installAntigravityHooks(true))
	assert.Equal(t, realAgySettings, string(mustRead(t, path)), "a failed install must not add ox's line")

	_, err := syncAntigravityStatusLine("", agyHooksInstalled)
	require.NoError(t, err)
	before := mustRead(t, path)
	require.Error(t, uninstallAntigravityHooks(true))
	assert.Equal(t, before, mustRead(t, path), "a failed uninstall must keep ox's line")
}

// TestAntigravityHooks_StatusLineFailureIsAWarning drives install and
// uninstall through the real adapter over an agy settings file ox cannot
// parse. Customer promise: the hooks that record the session still install and
// uninstall, the coworker is told the status line could not be updated, and
// the file is left as it was.
func TestAntigravityHooks_StatusLineFailureIsAWarning(t *testing.T) {
	path := isolateAgy(t, true)
	buildAgyAdapter(t)
	body := []byte(`{"model": "gemini", "permissions": {`)
	require.NoError(t, os.WriteFile(path, body, 0o600))

	var err error
	stderr := captureStderr(t, func() { err = installAntigravityHooks(true) })
	require.NoError(t, err, "a status line failure must not fail the hook install")
	assert.Contains(t, stderr, "Could not set up the ox status line in Antigravity")
	assert.True(t, hasAntigravityHooks(true), "the hooks are installed")
	assert.Equal(t, body, mustRead(t, path))

	stderr = captureStderr(t, func() { err = uninstallAntigravityHooks(true) })
	require.NoError(t, err, "a status line failure must not fail the hook uninstall")
	assert.Contains(t, stderr, "Could not remove the ox status line from Antigravity")
	assert.False(t, hasAntigravityHooks(true), "the hooks are removed")
	assert.Equal(t, body, mustRead(t, path))
}

// TestInitAntigravity_StatusLineFailureIsAWarning drives `ox init`'s hook
// step over an agy settings file ox cannot parse. Customer promise: ox init
// still installs the agy hooks that record sessions, says the status line
// could not be set up, and leaves agy's file as it was.
func TestInitAntigravity_StatusLineFailureIsAWarning(t *testing.T) {
	path := isolateAgy(t, true)
	buildAgyAdapter(t)
	body := []byte(`{"model": "gemini", "permissions": {`)
	require.NoError(t, os.WriteFile(path, body, 0o600))
	gitRoot := t.TempDir()
	initTestGitRepo(t, gitRoot)
	t.Chdir(gitRoot)

	stderr := captureStderr(t, func() {
		silenceStdout(t, func() {
			installAgentHooks(gitRoot, true, map[string]bool{"antigravity": true})
		})
	})
	assert.FileExists(t, filepath.Join(gitRoot, ".agents", "hooks.json"), "the hooks are installed")
	assert.Contains(t, stderr, "Could not set up the ox status line in Antigravity")
	assert.Equal(t, body, mustRead(t, path))
}

// TestApplyStatuslineSetting_AgyFailureWarns proves `ox config set
// statusline` tells the coworker when agy's line could not be updated, and
// leaves the file it could not parse as it was.
func TestApplyStatuslineSetting_AgyFailureWarns(t *testing.T) {
	path := isolateAgy(t, true)
	body := []byte(`{"statusLine": `)
	require.NoError(t, os.WriteFile(path, body, 0o600))

	stderr := captureStderr(t, applyStatuslineSetting)
	assert.Contains(t, stderr, "could not update the Antigravity status line")
	assert.Equal(t, body, mustRead(t, path))
}

// TestRunAntigravityAgentHook_StatusLineFailureStaysOffStdout proves a
// session-start sync that fails is logged only. Failure prevented: an error
// line on the hook's stdout, which agy would read as a broken hook response.
func TestRunAntigravityAgentHook_StatusLineFailureStaysOffStdout(t *testing.T) {
	path := isolateAgy(t, true)
	body := []byte(`{"model": "gemini", "permissions": {`)
	require.NoError(t, os.WriteFile(path, body, 0o600))
	repo := t.TempDir()
	require.NoError(t, config.SaveProjectConfig(repo, &config.ProjectConfig{
		ConfigVersion: config.CurrentConfigVersion,
		RepoID:        "repo_test",
	}))
	origPrime := primeForHook
	t.Cleanup(func() { primeForHook = origPrime })
	primeForHook = func(_ string, _ *HookContext, _ io.Writer) error { return nil }

	raw, err := json.Marshal(map[string]string{
		"conversationId": "dddddddd-4444-4444-8444-dddddddddddd",
		"cwd":            repo,
	})
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, runAntigravityAgentHook("SessionStart", &agentx.HookInput{RawBytes: raw}, &out))
	assert.Equal(t, "{}\n", out.String(), "the hook's stdout must stay one JSON object")
	assert.Equal(t, body, mustRead(t, path))
}

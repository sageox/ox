package main

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/skillmanager"
	"github.com/sageox/ox/internal/testguard"
)

// These pin the edges of the second-machine join and the machine sync it
// shares with first-time init: the paths a happy-path clone never takes, where
// a silent success would leave a machine that looks set up and is not.

func keepInitFlags(t *testing.T) {
	t.Helper()
	quiet, ep := initQuiet, initEndpointFlag
	t.Cleanup(func() { initQuiet, initEndpointFlag = quiet, ep })
}

func writeJoinConfig(t *testing.T, repo, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".sageox", "config.json"), []byte(body), 0o644))
}

func TestConflictDetail_NamesEachFileAndTheOneRepair(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, exec.Command("git", "-C", repo, "init", "-q").Run())
	conflicts := []skillmanager.Conflict{{Path: ".claude/skills/mine/SKILL.md", Reason: skillmanager.ReasonUnrecordedSkill}}

	detail := conflictDetail(repo, conflicts)

	assert.Contains(t, detail, ".claude/skills/mine/SKILL.md — ox has no record of writing it on this machine")
	assert.Contains(t, detail, ". ox left these files as they are")
	assert.Empty(t, describeSkillConflictsIn(repo, nil), "no conflicts: nothing to describe")
}

func TestErrJoinWouldEditCommitted_NamesEveryPath(t *testing.T) {
	err := &errJoinWouldEditCommitted{paths: []string{".gitignore", ".sageox/skills.lock.json"}}

	assert.Equal(t, "restoring AI coworker assets would change committed files: .gitignore, .sageox/skills.lock.json", err.Error())
}

// A repository reached through a symlink is still the same working tree.
func TestWorkTreeRel_ResolvesASymlinkedRootAndRejectsOutsidePaths(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	link := filepath.Join(parent, "link")
	require.NoError(t, os.Symlink(real, link))

	rel, ok := workTreeRel(link, filepath.Join(real, "hooks", "pre-commit"))
	assert.True(t, ok)
	assert.Equal(t, filepath.Join("hooks", "pre-commit"), rel)

	rel, ok = workTreeRel(real, filepath.Join(parent, "elsewhere"))
	assert.False(t, ok)
	assert.Empty(t, rel)
}

// A hooks directory that is a dangling link could land a write anywhere, so the
// join must treat it as if it lands in the working tree and skip it.
func TestHookAliasesWorkTree_ADanglingHooksDirectoryCounts(t *testing.T) {
	repo := t.TempDir()
	hooksDir := filepath.Join(repo, "hooks-link")
	require.NoError(t, os.Symlink(filepath.Join(repo, "missing"), hooksDir))

	assert.True(t, hookAliasesWorkTree(repo, hooksDir, filepath.Join(hooksDir, "pre-commit")))
}

func TestRunInitJoin_AnUnreadableConfigIsAnError(t *testing.T) {
	repo := t.TempDir()
	writeJoinConfig(t, repo, "{not json")

	err := runInitJoin(repo)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "load .sageox/config.json")
}

func TestRunInitJoin_RefusesAnInvalidEndpointFlag(t *testing.T) {
	keepInitFlags(t)
	t.Setenv(endpoint.EnvVar, "")
	repo := t.TempDir()
	writeJoinConfig(t, repo, `{"repo_id":"repo_01jfk3mab0000000000000000","team_id":"team_x"}`)
	initEndpointFlag = "   "

	err := runInitJoin(repo)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --endpoint value")
	assert.Empty(t, os.Getenv(endpoint.EnvVar), "a rejected flag must not be exported")
}

// The person's own --endpoint is honored, and still compared with the repo's:
// opting in to one host must not silently join a repo that names another.
func TestRunInitJoin_UsesTheEndpointFlagAndStillComparesIt(t *testing.T) {
	keepInitFlags(t)
	t.Setenv(endpoint.EnvVar, "")
	repo := t.TempDir()
	writeJoinConfig(t, repo, `{"repo_id":"repo_01jfk3mab0000000000000000","endpoint":"https://repo-host.test.sageox.ai"}`)
	initQuiet = false
	initEndpointFlag = "https://my-host.test.sageox.ai"

	var err error
	stdout := captureStdoutForPlanCLI(t, func() { err = runInitJoin(repo) })

	require.Error(t, err)
	assert.Equal(t, "https://my-host.test.sageox.ai", os.Getenv(endpoint.EnvVar))
	assert.Contains(t, stdout, "This repo is already set up with SageOx. Setting up this machine.")
	assert.Contains(t, stdout, "repo-host.test.sageox.ai")
}

func TestEnsureGitCommitHooks_SaysWhenTheHooksCannotBeInstalled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file in place of .git/hooks fails differently on Windows")
	}
	repo := t.TempDir()
	require.NoError(t, exec.Command("git", "-C", repo, "init", "-q").Run())
	hooks := filepath.Join(repo, ".git", "hooks")
	require.NoError(t, os.RemoveAll(hooks))
	require.NoError(t, os.WriteFile(hooks, []byte("not a directory"), 0o644))

	stderr := captureStderr(t, func() { ensureGitCommitHooks(repo, true) })

	assert.Contains(t, stderr, "Could not install git commit hooks")
}

// syncEnv isolates the daemon socket and the API endpoint, and points the
// credential fetch at a server that refuses it, so nothing reaches a real
// daemon or SageOx.
func syncEnv(t *testing.T) (repo string, client *api.RepoClient) {
	t.Helper()
	keepInitFlags(t)
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("XDG_RUNTIME_DIR", testguard.ShortTempDir(t))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv(config.EnvUserConfig, filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("NO_COLOR", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	t.Setenv(endpoint.EnvVar, srv.URL)

	repo = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".sageox"), 0o755))
	require.NoError(t, exec.Command("git", "-C", repo, "init", "-q").Run())
	t.Chdir(repo)
	_ = os.Remove(daemon.SocketPath())
	return repo, api.NewRepoClient()
}

// startFakeSyncDaemon answers pings with success and sync requests with
// syncOK, the two calls the machine sync makes.
func startFakeSyncDaemon(t *testing.T, syncOK bool) {
	t.Helper()
	sock := daemon.SocketPath()
	require.NoError(t, os.MkdirAll(filepath.Dir(sock), 0o700))
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close(); _ = os.Remove(sock) })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				line, _ := bufio.NewReader(conn).ReadBytes('\n')
				var msg daemon.Message
				_ = json.Unmarshal(line, &msg)
				resp := daemon.Response{Success: true}
				if msg.Type == daemon.MsgTypeSync && !syncOK {
					resp = daemon.Response{Success: false, Error: "sync refused"}
				}
				out, _ := json.Marshal(resp)
				_, _ = conn.Write(append(out, '\n'))
			}()
		}
	}()
}

func TestSyncMachineWithTeam_AsksTheRunningDaemonToSync(t *testing.T) {
	for _, tc := range []struct {
		name   string
		syncOK bool
	}{{"accepted", true}, {"refused", false}} {
		t.Run(tc.name, func(t *testing.T) {
			repo, client := syncEnv(t)
			startFakeSyncDaemon(t, tc.syncOK)
			initAutoStartDaemon = func() error {
				t.Fatal("a running daemon must not be started again")
				return nil
			}
			t.Cleanup(func() { initAutoStartDaemon = autoStartDaemon })

			synced := syncMachineWithTeam(client, filepath.Join(repo, ".sageox"), "repo_x", false)

			assert.Equal(t, tc.syncOK, synced)
		})
	}
}

func TestSyncMachineWithTeam_StartsTheDaemonThenAsksItToSync(t *testing.T) {
	for _, tc := range []struct {
		name   string
		syncOK bool
	}{{"accepted", true}, {"refused", false}} {
		t.Run(tc.name, func(t *testing.T) {
			repo, client := syncEnv(t)
			started := false
			initAutoStartDaemon = func() error {
				started = true
				startFakeSyncDaemon(t, tc.syncOK)
				return nil
			}
			t.Cleanup(func() { initAutoStartDaemon = autoStartDaemon })

			synced := syncMachineWithTeam(client, filepath.Join(repo, ".sageox"), "repo_x", false)

			assert.True(t, started)
			assert.Equal(t, tc.syncOK, synced)
		})
	}
}

// A daemon that starts but does not answer within the wait is not a failure:
// its own timer syncs later, and the person is told where to look.
func TestSyncMachineWithTeam_SaysSyncContinuesWhenTheDaemonIsSlow(t *testing.T) {
	repo, client := syncEnv(t)
	initQuiet = false
	initAutoStartDaemon = func() error { return nil } // started, never answers
	t.Cleanup(func() { initAutoStartDaemon = autoStartDaemon })
	prevPoll := initDaemonReadyPoll
	initDaemonReadyPoll = 5 * time.Millisecond
	t.Cleanup(func() { initDaemonReadyPoll = prevPoll })

	var synced bool
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdoutForPlanCLI(t, func() {
			synced = syncMachineWithTeam(client, filepath.Join(repo, ".sageox"), "repo_x", false)
		})
	})

	assert.False(t, synced)
	assert.Contains(t, stdout+stderr, "Background sync starting")
}

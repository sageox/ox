package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/stretchr/testify/require"
)

// Tests for devin-plugin/bin/ox-devin-hook, driven as Devin drives it: event
// JSON on stdin, a fake ox on PATH, and a gated personal SAGEOX_TOKEN that only
// reaches commands Devin runs (save-token), never the hook itself.

const hookTestToken = "hooktest-token-7f3a9c2e81d4"

type hookEnv struct {
	t     *testing.T
	home  string
	state string
	repo  string
	sf    string
}

func newHookEnv(t *testing.T) *hookEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("short: runs the bash hook with git and python3 subprocesses")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the Devin hook targets Linux VMs")
	}
	for _, bin := range []string{"bash", "python3", "git", "flock"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	t.Parallel()
	root := t.TempDir()
	e := &hookEnv{t: t, home: filepath.Join(root, "home"), state: filepath.Join(root, "state")}
	e.repo = filepath.Join(e.home, "repos", "proj")
	e.sf = filepath.Join(root, "session.jsonl")
	if err := os.MkdirAll(filepath.Join(e.repo, ".sageox"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.repo, ".sageox", "config.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", e.repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	// Fake ox: the policy follows OX_SESSION_RECORDING, as ox's effective config does.
	// prime leaves a background process behind, as the real ox daemon does.
	fakeOx := `#!/bin/sh
case "$1 $2" in
  "config get")
    [ "${OX_SESSION_RECORDING:-}" = unreadable ] && exit 1
    [ "${OX_SESSION_RECORDING:-}" = failed ] && { echo '{"value":"auto"}'; exit 1; }
    printf '{"value":"%s"}\n' "${OX_SESSION_RECORDING:-auto}" ;;
  "agent prime") sleep 120 </dev/null >/dev/null 2>&1 & echo 'agent_id="OxTest1"' ;;
  "status --json") echo '{}' ;;
  "agent OxTest1") case "$3 $4" in
    "session start") printf 'start %s\n' "$PWD" >> "$FAKE_SESSION_FILE.calls"; printf '{"session_file":"%s"}\n' "$FAKE_SESSION_FILE" ;;
    "session stop") printf 'stop %s\n' "$PWD" >> "$FAKE_SESSION_FILE.calls"; if [ -n "${FAKE_STOP_OUT:-}" ]; then printf '%s\n' "$FAKE_STOP_OUT"; else echo '"entry_count": 2,'; fi ;;
  esac ;;
esac
`
	bin := filepath.Join(e.home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fakecli.WriteFile(filepath.Join(bin, "ox"), []byte(fakeOx), 0o755); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *hookEnv) run(dir string, extraEnv []string, stdin string, args ...string) (string, int) {
	e.t.Helper()
	// Other tests in this package chdir, so locate the hook from this file.
	_, self, _, _ := runtime.Caller(0)
	hook := filepath.Join(filepath.Dir(self), "..", "..", "devin-plugin", "bin", "ox-devin-hook")
	cmd := exec.Command("bash", append([]string{hook}, args...)...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	env := []string{}
	for _, kv := range os.Environ() { // safe: HOME, token and project selectors are filtered below
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "HOME", "SAGEOX_TOKEN", "OX_SESSION_RECORDING", "OX_SESSION_PUBLISHING", "OX_PROJECT_ROOT", "DEVIN_PROJECT_DIR", "CLAUDE_PROJECT_DIR", "OX_DEVIN_STATE":
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "HOME="+e.home, "OX_DEVIN_STATE="+e.state, "FAKE_SESSION_FILE="+e.sf)
	cmd.Env = append(cmd.Env, extraEnv...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	// Don't wait on output pipes a leftover background process may hold open.
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	code := 0
	if errors.Is(err, exec.ErrWaitDelay) {
		e.t.Fatalf("hook left a background process holding its output: %v", err)
	}
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return out.String(), code
}

func postToolUse(t *testing.T, output string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"session_id":    "devin-hooktest",
		"tool_name":     "exec",
		"tool_input":    map[string]any{"command": "env", "env": map[string]string{"SAGEOX_TOKEN": "secret:personal:SAGEOX_TOKEN"}},
		"tool_response": map[string]any{"output": output},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (e *hookEnv) requireNoPending() {
	e.t.Helper()
	raw, err := os.ReadFile(filepath.Join(e.state, "devin-hooktest", "pending.jsonl"))
	if !os.IsNotExist(err) {
		require.NoError(e.t, err)
		require.Empty(e.t, string(raw), "unauthorized events must not remain queued")
	}
}

// TestDevinHookSaveTokenRejectsUnresolvedSecret verifies save-token refuses an
// unset token or a bare secret reference.
// Failure prevented: hooks authenticate with "secret:personal:..." and every upload fails.
func TestDevinHookSaveTokenRejectsUnresolvedSecret(t *testing.T) {
	e := newHookEnv(t)
	for _, env := range [][]string{nil, {"SAGEOX_TOKEN=secret:personal:SAGEOX_TOKEN"}} {
		if out, code := e.run(e.repo, env, "", "save-token", "devin-hooktest"); code != 1 {
			t.Fatalf("env %v: exit %d, want 1: %s", env, code, out)
		}
	}
	if _, err := os.Stat(filepath.Join(e.state, "devin-hooktest", "token")); !os.IsNotExist(err) {
		t.Fatalf("token cached from an unresolved secret: %v", err)
	}
}

// TestDevinHookSaveTokenCachesTokenAndRepo verifies save-token caches the token
// owner-only, never prints it, and keeps the session inside the state dir.
// Failure prevented: the token leaks to other users, to output, or outside STATE_ROOT.
func TestDevinHookSaveTokenCachesTokenAndRepo(t *testing.T) {
	e := newHookEnv(t)
	out, code := e.run(e.repo, []string{"SAGEOX_TOKEN=" + hookTestToken}, "", "save-token", "devin-hooktest/../x")
	if code != 0 || strings.Contains(out, hookTestToken) {
		t.Fatalf("exit %d, output %q", code, out)
	}
	dir := filepath.Join(e.state, "devin-hooktestx")
	fi, err := os.Stat(filepath.Join(dir, "token"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("token mode %v, want 0600", fi.Mode().Perm())
	}
	repo, _ := os.ReadFile(filepath.Join(dir, "repo"))
	want, _ := filepath.EvalSymlinks(e.repo)
	if got, _ := filepath.EvalSymlinks(strings.TrimSpace(string(repo))); got != want {
		t.Fatalf("repo = %q, want %q", repo, e.repo)
	}
}

// A tokenless tool call may run in a secondary checkout. Its buffering policy
// must not prevent save-token from choosing the intended recording repo.
func TestDevinHookSaveTokenSelectsRepoAfterBuffering(t *testing.T) {
	t.Parallel()
	for _, sameRepo := range []bool{false, true} {
		name := "different repo"
		if sameRepo {
			name = "same repo"
		}
		t.Run(name, func(t *testing.T) {
			e := newHookEnv(t)
			secondary := filepath.Join(e.home, "repos", "shared-lib")
			require.NoError(t, os.MkdirAll(filepath.Join(secondary, ".sageox"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(secondary, ".sageox", "config.json"), []byte("{}"), 0o644))
			out, err := exec.Command("git", "init", "-q", secondary).CombinedOutput()
			require.NoError(t, err, "%s", out)
			captureRepo := secondary
			if sameRepo {
				captureRepo = e.repo
			}
			payload, err := json.Marshal(map[string]any{
				"session_id":    "devin-hooktest",
				"tool_name":     "exec",
				"tool_input":    map[string]string{"workdir": captureRepo},
				"tool_response": map[string]string{"output": "buffered-checkout-content"},
			})
			require.NoError(t, err)
			e.run("/", nil, string(payload), "PostToolUse")
			dir := filepath.Join(e.state, "devin-hooktest")
			pending, err := os.ReadFile(filepath.Join(dir, "pending.jsonl"))
			require.NoError(t, err)
			require.Contains(t, string(pending), "buffered-checkout-content")

			status, code := e.run(e.repo, []string{"SAGEOX_TOKEN=" + hookTestToken}, "", "save-token", "devin-hooktest")
			require.Zero(t, code, "%s", status)
			repo, err := os.ReadFile(filepath.Join(dir, "repo"))
			require.NoError(t, err)
			want, err := filepath.EvalSymlinks(e.repo)
			require.NoError(t, err)
			require.Equal(t, want, strings.TrimSpace(string(repo)))
			if !sameRepo {
				e.requireNoPending()
			}

			e.run("/", nil, postToolUse(t, "live-primary-content"), "PostToolUse")
			recording, err := os.ReadFile(e.sf)
			require.NoError(t, err)
			require.Contains(t, string(recording), "live-primary-content")
			if sameRepo {
				require.Contains(t, string(recording), "buffered-checkout-content")
			} else {
				require.NotContains(t, string(recording), "buffered-checkout-content")
			}

			// Refreshing credentials elsewhere must not retarget an active recording.
			status, code = e.run(secondary, []string{"SAGEOX_TOKEN=" + hookTestToken}, "", "save-token", "devin-hooktest")
			require.Zero(t, code, "%s", status)
			e.run("/", nil, `{"session_id":"devin-hooktest"}`, "Stop")
			calls, err := os.ReadFile(e.sf + ".calls")
			require.NoError(t, err)
			require.Equal(t, "start "+want+"\nstop "+want+"\n", string(calls))
		})
	}
}

// Plaintext credentials without a workdir must start and stop in the buffered
// checkout, but cannot override an uninitialized project or a current opt-out.
func TestDevinHookPlaintextTokenUsesPendingRepo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, policy         string
		uninitializedProject bool
		wantRecording        bool
	}{
		{"authorized", "auto", false, true},
		{"uninitialized project", "auto", true, false},
		{"manual", "manual", false, false},
		{"disabled", "disabled", false, false},
		{"unreadable", "unreadable", false, false},
		{"failed lookup", "failed", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newHookEnv(t)
			payload, err := json.Marshal(map[string]any{
				"session_id":    "devin-hooktest",
				"tool_name":     "exec",
				"tool_input":    map[string]string{"workdir": e.repo},
				"tool_response": map[string]string{"output": "buffered-checkout-content"},
			})
			require.NoError(t, err)
			e.run("/", []string{"DEVIN_PROJECT_DIR=/"}, string(payload), "PostToolUse")
			dir := filepath.Join(e.state, "devin-hooktest")
			pending, err := os.ReadFile(filepath.Join(dir, "pending.jsonl"))
			require.NoError(t, err)
			require.Contains(t, string(pending), "buffered-checkout-content")
			_, err = os.Stat(filepath.Join(dir, "repo"))
			require.True(t, os.IsNotExist(err), "buffering must not select the recording repo")

			project := "/"
			if tc.uninitializedProject {
				project = filepath.Join(e.home, "repos", "uninitialized")
				out, err := exec.Command("git", "init", "-q", project).CombinedOutput()
				require.NoError(t, err, "%s", out)
			}
			env := []string{"DEVIN_PROJECT_DIR=" + project, "OX_SESSION_RECORDING=" + tc.policy}
			payload, err = json.Marshal(map[string]any{
				"session_id":    "devin-hooktest",
				"tool_name":     "exec",
				"tool_input":    map[string]any{"injected_env": map[string]string{"SAGEOX_TOKEN": hookTestToken}},
				"tool_response": map[string]string{"output": "live-checkout-content " + hookTestToken},
			})
			require.NoError(t, err)
			e.run("/", env, string(payload), "PostToolUse")
			e.run("/", env, `{"session_id":"devin-hooktest"}`, "Stop")
			e.requireNoPending()
			if !tc.wantRecording {
				_, err := os.Stat(e.sf)
				require.True(t, os.IsNotExist(err), "a denied or uninitialized repo must not record")
				_, err = os.Stat(e.sf + ".calls")
				require.True(t, os.IsNotExist(err), "a denied or uninitialized repo must not start")
				return
			}
			recording, err := os.ReadFile(e.sf)
			require.NoError(t, err)
			require.Contains(t, string(recording), "buffered-checkout-content")
			require.Contains(t, string(recording), "live-checkout-content [REDACTED]")
			require.NotContains(t, string(recording), hookTestToken)
			want, err := filepath.EvalSymlinks(e.repo)
			require.NoError(t, err)
			calls, err := os.ReadFile(e.sf + ".calls")
			require.NoError(t, err)
			require.Equal(t, "start "+want+"\nstop "+want+"\n", string(calls))
		})
	}
}

// TestDevinHookSaveTokenInUninitializedRepoClearsPendingRepo verifies that
// after buffering in one checkout, running save-token in an uninitialized
// checkout clears pending_repo so a later tool call without a workdir does
// not start or stop a recording in the old checkout.
func TestDevinHookSaveTokenInUninitializedRepoClearsPendingRepo(t *testing.T) {
	e := newHookEnv(t)
	uninit := filepath.Join(e.home, "repos", "uninitialized-app")
	require.NoError(t, os.MkdirAll(uninit, 0o755))
	out, err := exec.Command("git", "init", "-q", uninit).CombinedOutput()
	require.NoError(t, err, "%s", out)

	env := []string{"DEVIN_PROJECT_DIR=/"}
	payload, err := json.Marshal(map[string]any{
		"session_id":    "devin-hooktest",
		"tool_name":     "exec",
		"tool_input":    map[string]string{"workdir": e.repo},
		"tool_response": map[string]string{"output": "buffered-in-shared-lib"},
	})
	require.NoError(t, err)
	e.run("/", env, string(payload), "PostToolUse")

	status, code := e.run(uninit, []string{"SAGEOX_TOKEN=" + hookTestToken}, "", "save-token", "devin-hooktest")
	require.Zero(t, code, "%s", status)
	require.Contains(t, status, "not a SageOx-initialized repo")
	e.requireNoPending()

	e.run("/", env, postToolUse(t, "hintless-after-save-token"), "PostToolUse")
	e.run("/", env, `{"session_id":"devin-hooktest"}`, "Stop")

	_, err = os.Stat(e.sf)
	require.True(t, os.IsNotExist(err), "purged checkout must not receive recordings")
	_, err = os.Stat(e.sf + ".calls")
	require.True(t, os.IsNotExist(err), "purged checkout must not start or stop recordings")
}

// TestDevinHookSaveTokenReportsRecordingStatus verifies save-token's one-line
// status, which Devin relays to the user, matches what will actually happen.
// Failure prevented: the user is told the session is recording when it was run
// outside an initialized repo, recording is turned off, or the policy is unreadable.
func TestDevinHookSaveTokenReportsRecordingStatus(t *testing.T) {
	e := newHookEnv(t)
	for _, tc := range []struct {
		name, dir, policy, want string
	}{
		{"initialized repo", e.repo, "auto", "is being recorded"},
		{"recording disabled", e.repo, "disabled", "session recording is disabled"},
		{"uninitialized dir", e.home, "auto", "not a SageOx-initialized repo"},
		{"policy unreadable", e.repo, "unreadable", "recording status is unknown"},
	} {
		env := []string{"SAGEOX_TOKEN=" + hookTestToken, "OX_SESSION_RECORDING=" + tc.policy}
		out, code := e.run(tc.dir, env, "", "save-token", "devin-"+strings.ReplaceAll(tc.name, " ", "-"))
		if code != 0 || !strings.Contains(out, tc.want) {
			t.Errorf("%s: exit %d, output %q, want %q", tc.name, code, out, tc.want)
		}
	}
}

// TestDevinHookRequestsTokenOnce verifies a tokenless session is asked once to
// run save-token, even when Devin's project dir is "/" and no workdir is known,
// and that a recording opt-out suppresses the request.
// Failure prevented: gated-secret users are never recorded, are nagged every
// call, or opted-out users are asked to hand over their token.
func TestDevinHookRequestsTokenOnce(t *testing.T) {
	e := newHookEnv(t)
	env := []string{"DEVIN_PROJECT_DIR=/"}
	out, _ := e.run("/", append(env, "OX_SESSION_RECORDING=disabled"), postToolUse(t, "x"), "PostToolUse")
	if out != "" {
		t.Fatalf("opted-out session was asked for its token: %s", out)
	}
	out, _ = e.run("/", env, postToolUse(t, "x"), "PostToolUse")
	var reply struct {
		HookSpecificOutput struct{ AdditionalContext string } `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &reply); err != nil || !strings.Contains(reply.HookSpecificOutput.AdditionalContext, "save-token devin-hooktest") {
		t.Fatalf("no save-token request: %v %q", err, out)
	}
	if out, _ = e.run("/", env, postToolUse(t, "x"), "PostToolUse"); out != "" {
		t.Fatalf("token requested twice: %s", out)
	}
}

// TestDevinHookRedactsTokenInBufferedEvents verifies a token echoed before
// save-token is scrubbed when the buffered event joins the recording.
// Failure prevented: the user's token is uploaded to the team Ledger.
func TestDevinHookRedactsTokenInBufferedEvents(t *testing.T) {
	e := newHookEnv(t)
	env := []string{"DEVIN_PROJECT_DIR=" + e.repo}
	e.run("/", env, postToolUse(t, "before SAGEOX_TOKEN="+hookTestToken), "PostToolUse")
	pending, err := os.ReadFile(filepath.Join(e.state, "devin-hooktest", "pending.jsonl"))
	require.NoError(t, err)
	var captured map[string]any
	require.NoError(t, json.Unmarshal(pending, &captured))
	require.Equal(t, "auto", captured["recording_policy"])
	require.NotEmpty(t, captured["timestamp"])
	if out, code := e.run(e.repo, []string{"SAGEOX_TOKEN=" + hookTestToken}, "", "save-token", "devin-hooktest"); code != 0 {
		t.Fatalf("save-token: %d %s", code, out)
	}
	e.run("/", env, postToolUse(t, "after SAGEOX_TOKEN="+hookTestToken), "PostToolUse")
	rec, err := os.ReadFile(e.sf)
	if err != nil {
		t.Fatalf("no recording: %v", err)
	}
	if strings.Contains(string(rec), hookTestToken) {
		t.Fatalf("token in recording:\n%s", strings.ReplaceAll(string(rec), hookTestToken, "<TOKEN>"))
	}
	if n := strings.Count(string(rec), "[REDACTED]"); n != 2 {
		t.Fatalf("want 2 redacted entries (buffered + live), got %d:\n%s", n, rec)
	}
	var flushed map[string]any
	require.NoError(t, json.Unmarshal(bytes.Split(rec, []byte("\n"))[0], &flushed))
	require.Equal(t, captured["timestamp"], flushed["timestamp"], "do not bypass ox's recording start-time filter")
	e.requireNoPending()
}

// Capture consent must not depend on credentials or publishing mode. Check the
// entire generic-adapter input handed to session stop: denied content must not
// reach either local finalization or the Ledger upload path.
func TestDevinHookDoesNotReplayOptedOutEvents(t *testing.T) {
	t.Parallel()
	for _, publishing := range []string{"auto", "manual"} {
		for _, policy := range []string{"manual", "disabled", "unreadable", "failed"} {
			t.Run(publishing+"/"+policy, func(t *testing.T) {
				e := newHookEnv(t)
				env := []string{"DEVIN_PROJECT_DIR=" + e.repo, "OX_SESSION_PUBLISHING=" + publishing}
				denied := append(append([]string{}, env...), "OX_SESSION_RECORDING="+policy)
				for _, event := range []struct{ name, payload string }{
					{"UserPromptSubmit", `{"session_id":"devin-hooktest","prompt":"opted-out prompt"}`},
					{"PostToolUse", postToolUse(t, "opted-out tool output")},
					{"Stop", `{"session_id":"devin-hooktest"}`},
				} {
					// Even a previously authorized queue is purged on opt-out,
					// including Stop before a token or recording exists.
					e.run("/", env, postToolUse(t, "pending before opt-out"), "PostToolUse")
					pending, err := os.ReadFile(filepath.Join(e.state, "devin-hooktest", "pending.jsonl"))
					require.NoError(t, err)
					require.NotEmpty(t, pending)
					e.run("/", denied, event.payload, event.name)
					e.requireNoPending()
				}

				// Token arrival while still opted out must also discard a queue.
				e.run("/", env, postToolUse(t, "pending before token"), "PostToolUse")
				_, code := e.run(e.repo, append(denied, "SAGEOX_TOKEN="+hookTestToken), "", "save-token", "devin-hooktest")
				require.Zero(t, code)
				e.run("/", denied, postToolUse(t, "opted-out with token"), "PostToolUse")
				e.requireNoPending()
				_, err := os.Stat(e.sf)
				require.True(t, os.IsNotExist(err), "opted-out content must not start a recording")

				e.run("/", env, postToolUse(t, "after opt-in"), "PostToolUse")
				e.run("/", env, `{"session_id":"devin-hooktest"}`, "Stop")
				rec, err := os.ReadFile(e.sf)
				require.NoError(t, err)
				var entry map[string]any
				// Unmarshal also asserts there is exactly one entry, with no replay.
				require.NoError(t, json.Unmarshal(rec, &entry))
				require.Equal(t, "after opt-in", entry["content"])
				log, err := os.ReadFile(filepath.Join(e.state, "hook.log"))
				require.NoError(t, err)
				require.Contains(t, string(log), "stop agent=OxTest1 rc=0")
			})
		}
	}
}

func TestDevinHookDropsEventsWithoutKnownRepo(t *testing.T) {
	e := newHookEnv(t)
	for _, token := range []string{"", hookTestToken} {
		env := []string{"DEVIN_PROJECT_DIR=/", "SAGEOX_TOKEN=" + token}
		e.run("/", env, `{"session_id":"devin-hooktest","prompt":"unknown repo prompt"}`, "UserPromptSubmit")
		e.run("/", env, postToolUse(t, "unknown repo tool output"), "PostToolUse")
		e.requireNoPending()
	}
	env := []string{"DEVIN_PROJECT_DIR=" + e.repo, "SAGEOX_TOKEN=" + hookTestToken}
	e.run("/", env, postToolUse(t, "known repo"), "PostToolUse")
	rec, err := os.ReadFile(e.sf)
	require.NoError(t, err)
	var entry map[string]any
	require.NoError(t, json.Unmarshal(rec, &entry))
	require.Equal(t, "known repo", entry["content"])
}

func TestDevinHookDropsPendingEventsWithoutAutoConsent(t *testing.T) {
	e := newHookEnv(t)
	dir := filepath.Join(e.state, "devin-hooktest")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	var pending bytes.Buffer
	for _, policy := range []string{"", "manual", "disabled"} {
		entry := map[string]string{"type": "user", "content": "legacy or opted-out event", "timestamp": time.Now().UTC().Format(time.RFC3339Nano)}
		if policy != "" {
			entry["recording_policy"] = policy
		}
		require.NoError(t, json.NewEncoder(&pending).Encode(entry))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pending.jsonl"), pending.Bytes(), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pending_repo"), []byte(e.repo), 0o600))
	env := []string{"DEVIN_PROJECT_DIR=" + e.repo, "SAGEOX_TOKEN=" + hookTestToken}
	e.run("/", env, postToolUse(t, "authorized live event"), "PostToolUse")
	rec, err := os.ReadFile(e.sf)
	require.NoError(t, err)
	var entry map[string]any
	require.NoError(t, json.Unmarshal(rec, &entry))
	require.Equal(t, "authorized live event", entry["content"])
	e.requireNoPending()
}

// TestDevinHookStopUploadsAfterOxSpawnsDaemon verifies the turn-end upload
// runs even when starting the recording left a long-lived ox process behind.
// Failure prevented: the daemon inherits the session lock, every Stop times
// out on it silently, and no session ever uploads.
func TestDevinHookStopUploadsAfterOxSpawnsDaemon(t *testing.T) {
	e := newHookEnv(t)
	if out, code := e.run(e.repo, []string{"SAGEOX_TOKEN=" + hookTestToken}, "", "save-token", "devin-hooktest"); code != 0 {
		t.Fatalf("save-token: %d %s", code, out)
	}
	e.run("/", nil, postToolUse(t, "hello"), "PostToolUse")
	start := time.Now()
	e.run("/", nil, `{"session_id":"devin-hooktest"}`, "Stop")
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("Stop took %s; it waited on a lock held by ox's background process", d)
	}
	log, err := os.ReadFile(filepath.Join(e.state, "hook.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "stop agent=OxTest1 rc=0") {
		t.Fatalf("Stop did not upload; hook.log:\n%s", log)
	}
}

// TestDevinHookStopHandsDevinTheSummaryPrompt verifies Stop passes ox's
// summary_prompt back to Devin, as Claude Code and Codex run it, and that the
// summarizing turn is neither recorded nor asked to summarize again.
// Failure prevented: Devin sessions reach SageOx with no title or summary, or
// Devin loops summarizing its own summary turns.
func TestDevinHookStopHandsDevinTheSummaryPrompt(t *testing.T) {
	e := newHookEnv(t)
	if out, code := e.run(e.repo, []string{"SAGEOX_TOKEN=" + hookTestToken}, "", "save-token", "devin-hooktest"); code != 0 {
		t.Fatalf("save-token: %d %s", code, out)
	}
	stopOut := func(entries int) string {
		b, _ := json.Marshal(map[string]any{"success": true, "entry_count": entries, "summary_prompt": "# Summarize Session\nrun ox session push-summary"})
		return "warning: whispers {not json}\n" + string(b)
	}
	stop := `{"session_id":"devin-hooktest","stop_hook_active":false}`
	reentered := `{"session_id":"devin-hooktest","stop_hook_active":true}`

	e.run("/", nil, postToolUse(t, "hello"), "PostToolUse")
	out, _ := e.run("/", []string{"FAKE_STOP_OUT=" + stopOut(5)}, stop, "Stop")
	var reply struct{ Decision, Reason string }
	if err := json.Unmarshal([]byte(out), &reply); err != nil || reply.Decision != "block" {
		t.Fatalf("Stop did not block for the summary: %v %q", err, out)
	}
	for _, want := range []string{"# Summarize Session", "secret:personal:SAGEOX_TOKEN", e.repo} {
		if !strings.Contains(reply.Reason, want) {
			t.Errorf("reason lacks %q:\n%s", want, reply.Reason)
		}
	}

	before, err := os.ReadFile(e.sf)
	require.NoError(t, err)
	require.Contains(t, string(before), "hello", "the turn before the summary was not recorded")
	e.run("/", nil, postToolUse(t, "summarizing"), "PostToolUse")
	after, err := os.ReadFile(e.sf)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after), "summary turn was recorded")
	if out, _ := e.run("/", []string{"FAKE_STOP_OUT=" + stopOut(5)}, reentered, "Stop"); out != "" {
		t.Fatalf("summary turn asked to summarize again: %s", out)
	}

	// A trivial turn and a re-entered Stop both end without a summary turn.
	e.run("/", nil, `{"session_id":"devin-hooktest","prompt":"next"}`, "UserPromptSubmit")
	if out, _ := e.run("/", []string{"FAKE_STOP_OUT=" + stopOut(1)}, stop, "Stop"); out != "" {
		t.Fatalf("trivial turn asked for a summary: %s", out)
	}
	e.run("/", nil, postToolUse(t, "again"), "PostToolUse")
	if out, _ := e.run("/", []string{"FAKE_STOP_OUT=" + stopOut(5)}, reentered, "Stop"); out != "" {
		t.Fatalf("re-entered Stop asked for a summary: %s", out)
	}
	log, _ := os.ReadFile(filepath.Join(e.state, "hook.log"))
	if n := strings.Count(string(log), "stop agent=OxTest1 rc=0"); n != 3 {
		t.Fatalf("want 3 uploads (summary turn skipped), got %d:\n%s", n, log)
	}
}

// TestDevinHookRecordsOnlyTheChatMessage verifies a user entry holds what the
// person wrote, not Devin's <received_chat_message> wrapper or injected context.
// Failure prevented: Activity shows "<received_chat_message from=..." as the
// session's text when no summary was written.
func TestDevinHookRecordsOnlyTheChatMessage(t *testing.T) {
	e := newHookEnv(t)
	if out, code := e.run(e.repo, []string{"SAGEOX_TOKEN=" + hookTestToken}, "", "save-token", "devin-hooktest"); code != 0 {
		t.Fatalf("save-token: %d %s", code, out)
	}
	prompt := "[Image 1]\n\n<received_chat_message from=\"Madhur\" source=\"web\" message_id=\"event-1\">\n" +
		"fix the &lt;received_chat_message> text\nATTACHMENT:\"https://app.devin.ai/attachments/abc/Clean%20Shot%26copy.png?download=1&next=/a/b\"\n" +
		"<!-- downloaded to /home/ubuntu/attachments/abc/Clean_Shot.png -->\n</received_chat_message>\n\n" +
		"<rules type=\"always-on\">team rules</rules>\n" +
		"<received_chat_message from=\"Madhur\" source=\"web\" message_id=\"event-2\">option 3 ATTACHMENT:\"https://[HOST]/a.png\" ATTACHMENT:\"https://user:hunter2@example.com\" ATTACHMENT:\"//user:hunter2@example.com\"</received_chat_message>"
	b, err := json.Marshal(map[string]string{"session_id": "devin-hooktest", "prompt": prompt})
	require.NoError(t, err)
	e.run("/", nil, string(b), "UserPromptSubmit")
	e.run("/", nil, `{"session_id":"devin-hooktest","prompt":"plain prompt from the Devin CLI"}`, "UserPromptSubmit")
	quoted := "Fix this example: <received_chat_message>hello</received_chat_message>. Add a test."
	b, err = json.Marshal(map[string]string{"session_id": "devin-hooktest", "prompt": quoted})
	require.NoError(t, err)
	e.run("/", nil, string(b), "UserPromptSubmit")

	raw, err := os.ReadFile(e.sf)
	require.NoError(t, err)
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var entry struct{ Type, Content string }
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		if entry.Type == "user" {
			got = append(got, entry.Content)
		}
	}
	require.Equal(t, []string{
		"fix the <received_chat_message> text\n[attachment: Clean Shot&copy.png]\n\noption 3 [attachment: a.png] [attachment: file] [attachment: file]",
		"plain prompt from the Devin CLI",
		quoted,
	}, got)
}

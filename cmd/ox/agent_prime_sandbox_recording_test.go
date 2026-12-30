package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/prime"
	"github.com/sageox/ox/internal/session"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: under a Codex workspace-write sandbox the Ledger is
// outside the writable roots, so recording cannot start, yet prime printed a
// generic "startup failed, run ox doctor" (which fails the same way inside the
// sandbox) and called recording "available" in the same breath (sageox/ox#2251).
// Prime must name the cause and the recovery, and the recovery must work: the
// same coworker primes again with write access and gets a recording.
func TestPrimeReportsASandboxBlockedRecordingAndRecoversOutsideIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows: chmod cannot make a directory unwritable")
	}
	projectRoot := primeLedgerFixture(t)
	const agentID = "OxPrimeSandbox"

	// the folder new recordings go in for this fixture (no explicit endpoint,
	// so not the Ledger cache); a sandbox denies exactly this mkdir
	repoID := config.GetRepoID(projectRoot)
	require.NotEmpty(t, repoID)
	sessionsDir := filepath.Join(session.GetContextPath(repoID), "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	require.NoError(t, os.Chmod(sessionsDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(sessionsDir, 0o755) })
	// assert the isolation rather than assume it: root ignores mode bits
	if probe := os.Mkdir(filepath.Join(sessionsDir, "probe"), 0o755); probe == nil {
		t.Skip("this user can write a 0555 directory (root?); the sandbox cannot be simulated")
	}

	blocked := startSessionRecording(projectRoot, agentID, "codex", inheritedParent{}, "", "codex-thread-1")
	require.NotNil(t, blocked, "a failed start must still report a status")
	assert.False(t, blocked.Recording)
	assert.Equal(t, prime.StartErrorWriteDenied, blocked.StartError)
	assert.Contains(t, blocked.UserNotification, "outside the sandbox")
	assert.Contains(t, blocked.UserNotification, "read-only mount", "a sandbox is not the only cause; the other remedy is named too")
	// This fixture records into the ox cache, not the Ledger: advice that names
	// only the Ledger sends the user to fix a folder that was never blocked.
	assert.Contains(t, blocked.UserNotification, "ox cache", "the remedy names both places a recording can live")
	assert.Contains(t, blocked.UserNotification, "affects recording only", "says the failure is limited to recording")
	// recording starts before team context is discovered: never claim it loaded
	assert.NotContains(t, blocked.UserNotification, "Team context loaded")
	active, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	assert.Nil(t, active, "a blocked start must leave no recording behind")

	// recovery: the same coworker primes again, now allowed to write
	require.NoError(t, os.Chmod(sessionsDir, 0o755))
	recovered := startSessionRecording(projectRoot, agentID, "codex", inheritedParent{}, "", "codex-thread-1")
	require.NotNil(t, recovered)
	assert.True(t, recovered.Recording, "priming again with write access must start the recording")
	assert.Empty(t, recovered.StartError)
	active, err = session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, active, "the recovered recording must exist on disk")
}

// Failure prevented: a permission failure in any of its spellings fell to the
// generic notice, which sends a sandboxed coworker to 'ox doctor', and that
// fails for the same reason.
func TestRecordingStartErrorCode_ClassifiesEveryWriteDenial(t *testing.T) {
	path := "/data/sageox/ledgers/x/.sageox/cache/sessions/s"
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"EPERM from a sandbox", fmt.Errorf("create session dir=%s: %w", path, &fs.PathError{Op: "mkdir", Path: path, Err: syscall.EPERM}), prime.StartErrorWriteDenied},
		{"EACCES from mode bits", fmt.Errorf("create session dir=%s: %w", path, &fs.PathError{Op: "mkdir", Path: path, Err: syscall.EACCES}), prime.StartErrorWriteDenied},
		{"EROFS from a read-only mount", fmt.Errorf("create session dir=%s: %w", path, &fs.PathError{Op: "mkdir", Path: path, Err: syscall.EROFS}), prime.StartErrorWriteDenied},
		{"held session folder", fmt.Errorf("%w: path=/y", session.ErrHeldSessionPath), prime.StartErrorHeldSessionPath},
		{"quarantined session folder", fmt.Errorf("%w: path=/y", session.ErrQuarantinedSessionPath), prime.StartErrorQuarantinedPath},
		{"anything else", errors.New("disk on fire"), prime.StartErrorStartupFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, recordingStartErrorCode(tc.err))
			notice := notRecordingNotice(tc.err)
			assert.Contains(t, notice, "Not recording")
			assert.NotContains(t, notice, path, "the notice never carries error text")
		})
	}
}

// Failure prevented: when recording failed, <session-context> simply omitted
// the recording attribute, which reads the same as a healthy prime, so a
// coworker had no machine-readable sign that only priming succeeded.
func TestPrimeXML_SessionContextStatesRecordingOutcome(t *testing.T) {
	re := regexp.MustCompile(`<session-context[^>]*>`)
	cases := []struct {
		name    string
		session *sessionStatus
		want    []string
		notWant []string
	}{
		{
			name:    "start failed in a sandbox",
			session: &sessionStatus{Recording: false, StartError: prime.StartErrorWriteDenied},
			want:    []string{`recording="false"`, `recording_error="write_denied"`},
			notWant: []string{`recording="true"`},
		},
		{
			name:    "not recording, no failure",
			session: &sessionStatus{Recording: false},
			want:    []string{`recording="false"`},
			notWant: []string{`recording="true"`, `recording_error=`},
		},
		{
			name:    "recording",
			session: &sessionStatus{Recording: true, Mode: "auto"},
			want:    []string{`recording="true"`},
			notWant: []string{`recording="false"`, `recording_error=`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&buf)
			_, err := outputAgentPrimeXML(cmd, agentPrimeOutput{AgentID: "Oxtest", Status: "fresh", Session: tc.session})
			require.NoError(t, err)
			tag := re.FindString(buf.String())
			require.NotEmpty(t, tag, "prime must render <session-context>")
			for _, w := range tc.want {
				assert.Contains(t, tag, w)
			}
			for _, w := range tc.notWant {
				assert.NotContains(t, tag, w)
			}
		})
	}
}

// Failure prevented: --text output listed "Session recording: available" after
// a failed start, above the notice saying it failed, so a coworker relaying the
// summary line told the user nothing was wrong.
func TestPrimeText_FailedStartNeverReadsAvailable(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	require.NoError(t, outputAgentPrimeText(cmd, agentPrimeOutput{
		AgentID: "Oxtest", Status: "fresh",
		Session: &sessionStatus{Recording: false, StartError: prime.StartErrorWriteDenied},
	}))
	got := buf.String()
	assert.Contains(t, got, "- Session recording: failed to start")
	assert.NotContains(t, got, "Session recording: available")
}

// Failure prevented: signed out and sandboxed, prime said "Session recording is
// active locally" in the same output as the notice that recording failed.
func TestPrimeSignedOutWithAFailedStartNeverClaimsLocalRecording(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows: chmod cannot make a directory unwritable")
	}
	projectRoot := primeLedgerFixture(t)
	sessionsDir := filepath.Join(session.GetContextPath(config.GetRepoID(projectRoot)), "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	require.NoError(t, os.Chmod(sessionsDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(sessionsDir, 0o755) })
	if probe := os.Mkdir(filepath.Join(sessionsDir, "probe"), 0o755); probe == nil {
		t.Skip("this user can write a 0555 directory (root?); the sandbox cannot be simulated")
	}
	t.Setenv("FEATURE_AUTH", "true")
	t.Setenv("SAGEOX_TOKEN", "")
	t.Setenv("CODEX_THREAD_ID", "codex-signed-out-thread")

	cmd := &cobra.Command{}
	cmd.Flags().String("agent", "codex", "")
	cmd.Flags().String("format", "json", "")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	withStdin(t, "", func() { require.NoError(t, runAgentPrime(cmd, nil)) })

	var result agentPrimeOutput
	require.NoError(t, json.Unmarshal(out.Bytes(), &result), out.String())
	require.Equal(t, "degraded", result.Status, "the signed-out path is the one under test")
	require.NotNil(t, result.Session)
	assert.Equal(t, prime.StartErrorWriteDenied, result.Session.StartError)
	assert.NotContains(t, result.Message, "active locally")

	// --text prints UserNotices only: the recovery must be there, or the text
	// relay says "see the notice below" and shows none
	var lifted bool
	for _, n := range result.UserNotices {
		lifted = lifted || (n.Type == "session-skipped" && n.Message == result.Session.UserNotification)
	}
	assert.True(t, lifted, "the recovery notice reaches the text renderer: %+v", result.UserNotices)
}

// The --text relay names the recording state the coworker tells the user.
// Failure prevented: a failed start relayed as "available", which reads as
// "nothing went wrong", or a live recording not reported as active.
func TestOutputAgentPrimeText_RecordingLineMatchesTheStart(t *testing.T) {
	for _, tt := range []struct {
		name    string
		session *sessionStatus
		want    string
	}{
		{"recording", &sessionStatus{Recording: true}, "- Session recording: active\n"},
		{"failed start", &sessionStatus{StartError: prime.StartErrorWriteDenied}, "- Session recording: failed to start (see the notice below)\n"},
		{"not started", nil, "- Session recording: available (`ox agent session start`)\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&buf)
			require.NoError(t, outputAgentPrimeText(cmd, agentPrimeOutput{AgentID: "Oxtest", Status: "fresh", Session: tt.session}))
			assert.Contains(t, buf.String(), tt.want)
		})
	}
}

// The other half of the signed-out promise: a recording that did start is
// still claimed, so the coworker knows its data waits for sign-in.
func TestPrimeSignedOutWithAWorkingStartSaysRecordingIsLocal(t *testing.T) {
	primeLedgerFixture(t)
	t.Setenv("FEATURE_AUTH", "true")
	t.Setenv("SAGEOX_TOKEN", "")
	t.Setenv("CODEX_THREAD_ID", "codex-signed-out-working")

	cmd := &cobra.Command{}
	cmd.Flags().String("agent", "codex", "")
	cmd.Flags().String("format", "json", "")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	withStdin(t, "", func() { require.NoError(t, runAgentPrime(cmd, nil)) })

	var result agentPrimeOutput
	require.NoError(t, json.Unmarshal(out.Bytes(), &result), out.String())
	require.Equal(t, "degraded", result.Status, "the signed-out path is the one under test")
	require.NotNil(t, result.Session, out.String())
	require.True(t, result.Session.Recording, "test setup: the start must succeed")
	assert.Contains(t, result.Message, "Session recording is active locally")
}

// A re-prime must report the stored pause, not tell the user capture is active.
// Signed-out prime has a separate notification path that must agree too.
func TestPrimeReportsSuspensionUntilExplicitResume(t *testing.T) {
	for _, signedOut := range []bool{false, true} {
		t.Run(fmt.Sprintf("signed_out=%t", signedOut), func(t *testing.T) {
			projectRoot := primeLedgerFixture(t)
			t.Setenv("FEATURE_AUTH", fmt.Sprint(signedOut))
			t.Setenv("SAGEOX_TOKEN", "")
			t.Setenv("CODEX_THREAD_ID", "codex-prime-suspended")
			t.Setenv("OX_PROJECT_ROOT", projectRoot)
			run := func() agentPrimeOutput {
				cmd := &cobra.Command{}
				cmd.Flags().String("agent", "codex", "")
				cmd.Flags().String("format", "json", "")
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&bytes.Buffer{})
				withStdin(t, "", func() { require.NoError(t, runAgentPrime(cmd, nil)) })
				var result agentPrimeOutput
				decoder := json.NewDecoder(&out)
				decoder.DisallowUnknownFields()
				require.NoError(t, decoder.Decode(&result))
				require.NotNil(t, result.Session)
				return result
			}
			initial := run()
			require.True(t, initial.Session.Recording)
			require.False(t, initial.Session.Suspended)
			now := time.Now().UTC()
			require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, initial.AgentID, func(s *session.RecordingState) {
				s.SuspendedAt = &now
				s.Lifecycle = append(s.Lifecycle, session.LifecycleEvent{Action: session.LifecycleActionPause, At: now})
			}))
			paused := run()
			require.Equal(t, initial.AgentID, paused.AgentID)
			assert.True(t, paused.Session.Recording, "the bridge still owns this recording")
			assert.True(t, paused.Session.Suspended)
			notice := paused.UserNotification
			if signedOut {
				notice = paused.Message
			}
			assert.Contains(t, notice, "suspended")
			assert.Contains(t, notice, "New content is excluded from sharing")
			assert.Contains(t, notice, "may remain in local caches")
			assert.NotContains(t, notice, "not captured")
			assert.NotContains(t, notice, "recording: active")
			assert.NotContains(t, notice, "active locally")
			var text, xml bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&text)
			require.NoError(t, outputAgentPrimeText(cmd, paused))
			assert.Contains(t, text.String(), "Session recording: suspended")
			assert.Contains(t, text.String(), "Session: Suspended")
			assert.Contains(t, text.String(), "New content is excluded from sharing")
			assert.Contains(t, text.String(), "may remain in local caches")
			assert.NotContains(t, text.String(), "not captured")
			assert.NotContains(t, text.String(), "Session: Recording")
			cmd.SetOut(&xml)
			_, err := outputAgentPrimeXML(cmd, paused)
			require.NoError(t, err)
			assert.Contains(t, xml.String(), `suspended="true"`)
			assert.Contains(t, xml.String(), "New content is excluded from sharing")
			assert.Contains(t, xml.String(), "may remain in local caches")
			assert.NotContains(t, xml.String(), "not captured")
			assert.NotContains(t, xml.String(), "Recording active.")
			assert.Contains(t, buildHumanSummary(paused), "**Session:** Suspended")
			assert.Contains(t, buildHumanSummary(paused), "excluded from sharing")
			assert.Contains(t, buildHumanSummary(paused), "local caches may retain it")
			assert.NotContains(t, buildHumanSummary(paused), "not captured")
			state, err := session.LoadRecordingStateForAgent(projectRoot, initial.AgentID)
			require.NoError(t, err)
			require.True(t, state.IsSuspended(), "reporting must not resume capture")
			require.NoError(t, runAgentSessionResume(&agentinstance.Instance{AgentID: initial.AgentID}, nil))
			resumed := run()
			assert.Equal(t, initial.AgentID, resumed.AgentID)
			assert.True(t, resumed.Session.Recording)
			assert.False(t, resumed.Session.Suspended)
			assert.NotContains(t, resumed.UserNotification, "suspended")
			assert.NotContains(t, resumed.Message, "suspended")
			if signedOut {
				assert.Contains(t, resumed.Message, "recording is active locally")
			} else {
				assert.Contains(t, resumed.UserNotification, "Session recording: active")
			}
			text.Reset()
			cmd.SetOut(&text)
			require.NoError(t, outputAgentPrimeText(cmd, resumed))
			assert.Contains(t, text.String(), "Session: Recording")
			assert.NotContains(t, text.String(), "Session: Suspended")
			xml.Reset()
			cmd.SetOut(&xml)
			_, err = outputAgentPrimeXML(cmd, resumed)
			require.NoError(t, err)
			assert.Contains(t, xml.String(), "Recording active.")
			assert.NotContains(t, xml.String(), `suspended="true"`)
			assert.Contains(t, buildHumanSummary(resumed), "**Session:** Recording")
		})
	}
}

package main

// session_end_sync.go: finishing a recording at SessionEnd on a machine that
// may not outlive the coding agent (sageox/ox#1314).
//
// handleEnd normally marks the recording stopped and hands it to the daemon.
// That handoff only helps when the daemon keeps running after the agent: an
// Amp orb pauses minutes after its agent goes idle (freezing the daemon with
// it), and Claude Code Cloud and Devin tear the machine down. There the hook
// runs the explicit `ox agent <id> session stop` instead, the one path that
// uploads before it returns, and needs neither the daemon nor an LLM CLI.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/proc"
	"github.com/sageox/ox/internal/selfexec"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/pipeline"
	"github.com/spf13/cobra"
)

var (
	// errSessionStopNotLaunched: the stop never ran, so the recording is as
	// handleEnd found it and the daemon handoff can still take it.
	errSessionStopNotLaunched = errors.New("session stop could not be launched")

	// errSessionStopFailed: the stop ran and exited non-zero. If it failed
	// before marking the recording stopped, the recording is untouched.
	errSessionStopFailed = errors.New("session stop failed")

	// errSessionStopStillRunning: the stop outlived sessionEndStopWait. It
	// keeps uploading outside the hook's process tree; handleEnd must not
	// touch the recording underneath it.
	errSessionStopStillRunning = errors.New("session stop still running")

	// errSessionUploadFailed: the stop finished but the upload did not. The
	// stop keeps the session in its cache and flags it for `ox doctor`.
	errSessionUploadFailed = errors.New("session upload failed")

	// errSessionHeld: the stop finished and, as session_publishing: manual
	// asks, kept the session on this machine instead of uploading it.
	errSessionHeld = errors.New("session held on this machine")
)

// sessionEndStopWait bounds how long SessionEnd waits for the upload. The
// ox-bridge plugin waits a minute longer (STOP_TIMEOUT_MS), so it sees this
// hook return rather than abandoning it.
const sessionEndStopWait = 3 * time.Minute

// runSessionStopAtEnd is the process boundary, swapped by tests: selfexec
// refuses to re-exec a test binary.
var runSessionStopAtEnd = runSessionStopProcess

// finishRecordingAtEnd uploads the agent's recording before returning.
func finishRecordingAtEnd(projectRoot, agentID string) error {
	return runSessionStopAtEnd(projectRoot, agentID)
}

// stopLeftRecordingUntouched reports whether a failed SessionEnd stop never
// got as far as claiming the recording, so the daemon handoff may still take
// it. A stop that marked the recording owns it: still uploading, or keeping
// it for `ox doctor` after a failed upload. Handing that one over would
// stamp a second stop onto a session already written.
func stopLeftRecordingUntouched(err error, projectRoot, agentID string) bool {
	if errors.Is(err, errSessionStopNotLaunched) {
		return true
	}
	return errors.Is(err, errSessionStopFailed) && !session.HasExplicitStop(projectRoot, agentID)
}

// runAgentSessionStopCommand is `ox agent <id> session stop`. With
// --agent-ended (sessionStopCommand sets it), a completed stop also clears
// its explicit-stop signal: the agent ended and the coworker did not ask to
// stop recording, so a later prime for this agent records again. The stop
// clears it itself because it may outlive the hook that started it.
func runAgentSessionStopCommand(cmd *cobra.Command, inst *agentinstance.Instance) error {
	agentEnded, _ := cmd.Flags().GetBool("agent-ended")
	if !agentEnded {
		// the person ended this session themselves: final, never reopened
		markManualLiveStop(inst.AgentID)
	}
	if err := runAgentSessionStop(inst); err != nil {
		return err
	}
	if agentEnded {
		if projectRoot, err := findProjectRoot(); err == nil {
			session.ConsumeExplicitStop(projectRoot, inst.AgentID)
		}
	}
	return nil
}

// runSessionStopProcess runs `ox agent <id> session stop --agent-ended`,
// waits up to sessionEndStopWait, and reads whether the upload landed. The
// child inherits the environment, so it sees the same venue (AMP_ORB, ...)
// and also refuses to defer to the daemon.
func runSessionStopProcess(projectRoot, agentID string) error {
	oxPath, err := selfexec.Path()
	if err != nil {
		return fmt.Errorf("%w: %w", errSessionStopNotLaunched, err)
	}
	return runSessionStopWith(oxPath, projectRoot, agentID, sessionEndStopWait)
}

// runSessionStopWith runs the stop with the given ox executable.
func runSessionStopWith(oxPath, projectRoot, agentID string, wait time.Duration) error {
	sweepAbandonedStopDirs(time.Now())
	// files, not pipes: the stop keeps writing after this hook is killed or
	// returns. One directory holds them and the stop's exit status.
	dir, err := os.MkdirTemp("", stopDirPattern)
	if err != nil {
		return fmt.Errorf("%w: %w", errSessionStopNotLaunched, err)
	}
	defer os.RemoveAll(dir)
	out, err := os.Create(filepath.Join(dir, "result.json"))
	if err != nil {
		return fmt.Errorf("%w: %w", errSessionStopNotLaunched, err)
	}
	defer out.Close()
	diag, err := os.Create(filepath.Join(dir, "stderr.log"))
	if err != nil {
		return fmt.Errorf("%w: %w", errSessionStopNotLaunched, err)
	}
	defer diag.Close()

	cmd := sessionStopCommand(oxPath, projectRoot, agentID)
	cmd.Stdout = out
	cmd.Stderr = diag
	if err := waitForSessionStop(cmd, filepath.Join(dir, "exit-status"), wait); err != nil {
		// the exit status alone does not say why the stop failed
		if errors.Is(err, errSessionStopFailed) {
			if said, readErr := os.ReadFile(diag.Name()); readErr == nil {
				if tail := stopDiagnosticsTail(said); tail != "" {
					err = fmt.Errorf("%w: %s", err, tail)
				}
			}
		}
		return err
	}
	printed, err := os.ReadFile(out.Name())
	if err != nil {
		return fmt.Errorf("read session stop output: %w", err)
	}
	outcome := sessionStopOutcome(printed)
	// A failed upload still exits 0 and says why only on stderr, which this
	// hook deletes on return. Keep the reason in the hook log, or the next
	// failure in an orb is as blind as the first one (sageox/ox#1425).
	if errors.Is(outcome, errSessionUploadFailed) {
		if said, readErr := os.ReadFile(diag.Name()); readErr == nil {
			if tail := stopDiagnosticsTail(said); tail != "" {
				outcome = fmt.Errorf("%w: %s", outcome, tail)
			}
		}
	}
	return outcome
}

// stopDirPattern names the folder each SessionEnd hook keeps its stop's
// output and exit status in.
const stopDirPattern = "ox-session-stop-*"

// sweepAbandonedStopDirs removes stop folders that killed hooks left behind.
// Claude Code kills the hook about 1.5 s in (sageox/ox#1936), so the hook's
// deferred cleanup never runs, and the stop's output can carry the session's
// summary. A live hook's folder is never older than sessionEndStopWait, so
// twice that is safely abandoned. Lstat: a symlink is never followed.
func sweepAbandonedStopDirs(now time.Time) {
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), stopDirPattern))
	for _, dir := range matches {
		info, err := os.Lstat(dir)
		if err == nil && info.IsDir() && now.Sub(info.ModTime()) > 2*sessionEndStopWait {
			_ = os.RemoveAll(dir)
		}
	}
}

// sessionUploadRetryWaits are the pauses between attempts when a session's
// Ledger upload fails on a host the daemon won't outlive (an Amp orb).
// Nothing else retries there before the host pauses: the daemon freezes with
// it, and ox doctor runs only after it wakes. A real orb session sat unpushed
// for 23 minutes that way (sageox/ox#1425). Three attempts in all, each wait
// jittered to between half and one and a half times its base, fit well
// inside the SessionEnd hook's wait (sessionEndStopWait).
var sessionUploadRetryWaits = []time.Duration{2 * time.Second, 6 * time.Second}

// uploadSessionBeforeHostEnds runs upload once and, when the daemon won't
// outlive this host, retries a failure that another attempt could fix. The
// upload is safe to repeat: it keeps the session ID in meta.json and
// re-publishes a pointer commit a failed push left behind
// (uploadSessionToLedgerWithEffects, commitAndPushLedger). Retrying here
// replaces the daemon's retry rather than adding a second layer, because
// that daemon is frozen by the time it would run.
func uploadSessionBeforeHostEnds(sessionName string, daemonOutlivesHost bool, upload func() error, sleep func(time.Duration)) error {
	err := upload()
	if err == nil || daemonOutlivesHost {
		return err
	}
	for i, base := range sessionUploadRetryWaits {
		if !retryableSessionUploadError(err) {
			return err
		}
		wait := base/2 + rand.N(base)
		slog.Warn("session upload failed, retrying before the host pauses",
			"session", sessionName, "attempt", i+2, "wait_ms", wait.Milliseconds(), "error", err)
		sleep(wait)
		if err = upload(); err == nil {
			slog.Info("session upload succeeded on retry", "session", sessionName, "attempt", i+2)
			return nil
		}
	}
	return err
}

// retryableSessionUploadError reports whether another attempt could succeed.
// Read-only access, revoked or expired credentials, and a session deleted on
// SageOx fail the same way every time.
func retryableSessionUploadError(err error) bool {
	return !errors.Is(err, api.ErrReadOnly) && !errors.Is(err, errSessionDeletedOnServer) && !pipeline.IsAuthRelatedError(err.Error())
}

// stopDiagnosticsMax bounds how much of the stop's stderr a hook log line carries.
const stopDiagnosticsMax = 400

// stopDiagnosticsTail is the end of what the stop wrote to stderr, on one line.
func stopDiagnosticsTail(said []byte) string {
	text := strings.Join(strings.Fields(string(ansiEscape.ReplaceAll(said, nil))), " ")
	if len(text) > stopDiagnosticsMax {
		text = "…" + text[len(text)-stopDiagnosticsMax:]
	}
	return text
}

// ansiEscape matches the SGR color sequences a terminal-bound writer emits.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// sessionStopPoll is how often the hook checks whether the stop has ended. The
// stop is not this hook's child, so there is no Wait to block on. 50 ms keeps
// the hook's return within a blink of the stop's, and the checks cost nothing
// next to an upload that takes seconds.
const sessionStopPoll = 50 * time.Millisecond

// waitForSessionStop starts the stop outside this hook's process tree and
// waits up to wait for it. On timeout the stop keeps running: it owns the
// recording. The hook waits rather than returning at once because a host that
// ends with the agent (an Amp orb) pauses when the hook returns, and the
// upload must finish before that.
func waitForSessionStop(cmd *exec.Cmd, statusPath string, wait time.Duration) error {
	if err := proc.StartOrphaned(cmd, statusPath); err != nil {
		return fmt.Errorf("%w: %w", errSessionStopNotLaunched, err)
	}
	deadline := time.Now().Add(wait)
	for {
		code, done, err := proc.OrphanedExitStatus(statusPath)
		switch {
		case err != nil:
			// it ran, so it may have marked the recording
			return fmt.Errorf("%w: %w", errSessionStopFailed, err)
		case done && code != 0:
			return fmt.Errorf("%w: exit status %d", errSessionStopFailed, code)
		case done:
			return nil
		case time.Now().After(deadline):
			return errSessionStopStillRunning
		}
		time.Sleep(sessionStopPoll)
	}
}

// sessionStopOutcome reads the JSON `session stop` printed. Stop exits 0
// when the upload fails (it keeps the session, flags it for `ox doctor`, and
// says so in upload_warning) and when the session is held (it stays on this
// machine, as session_publishing: manual asks). Whispers may be printed ahead
// of the JSON, which always starts on a line of its own.
func sessionStopOutcome(printed []byte) error {
	// the child runs with color off; strip any that a forced profile let through
	printed = ansiEscape.ReplaceAll(printed, nil)
	start := bytes.LastIndex(printed, []byte("\n{"))
	if start < 0 {
		start = bytes.IndexByte(printed, '{')
	}
	if start < 0 {
		return fmt.Errorf("session stop printed no result")
	}
	var result pipeline.StopOutput
	if err := json.NewDecoder(bytes.NewReader(printed[start:])).Decode(&result); err != nil {
		return fmt.Errorf("parse session stop result: %w", err)
	}
	// a held stop also names the session in upload_warning, for `ox session upload`
	if result.Held {
		return errSessionHeld
	}
	if result.UploadWarning != "" {
		return fmt.Errorf("%w: %s", errSessionUploadFailed, result.UploadWarning)
	}
	return nil
}

// sessionStopCommand builds the stop. waitForSessionStop starts it outside
// this hook's process tree, so an agent that kills the hook's tree at its own
// timeout (Claude Code's SessionEnd hook, sageox/ox#1936) does not kill the
// upload with it. It is told the agent ended, so it does not suppress the
// agent's next recording. It inherits the venue (AMP_ORB, ...) with color
// forced off, because its output is parsed: OX_COLOR_PROFILE outranks
// CLICOLOR_FORCE and NO_COLOR, and NO_COLOR covers anything that reads only
// that.
func sessionStopCommand(oxPath, projectRoot, agentID string) *exec.Cmd {
	cmd := exec.Command(oxPath, "agent", agentID, "session", "stop", "--agent-ended")
	cmd.Dir = projectRoot
	cmd.Env = append(os.Environ(), "OX_COLOR_PROFILE=ascii", "NO_COLOR=1")
	return cmd
}

// sessionEndAgentID names the agent whose recording SessionEnd finishes. The
// session marker, written at prime and keyed by the native session id, is the
// usual source. Amp has no hook stdin of its own: the ox-bridge plugin sends
// the thread URL it builds from Amp's base URL, which prime keyed the marker
// by when Amp exported it as AMP_THREAD_URL. When that lookup misses, match
// the live recording whose native session ids name the same thread.
func sessionEndAgentID(ctx *HookContext) string {
	if ctx.Marker != nil && ctx.Marker.AgentID != "" {
		return ctx.Marker.AgentID
	}
	if ctx.Input == nil || ctx.Input.SessionID == "" {
		return ""
	}
	want := nativeThreadKey(ctx.Input.SessionID)
	// recordings this machine started: a marker a repository or Ledger writer
	// controls can name any thread
	states, err := session.LoadLocalRecordingStates(ctx.ProjectRoot)
	if err != nil {
		return ""
	}
	for _, s := range states {
		if s.StoppedAt != nil {
			continue
		}
		if nativeThreadKey(s.AgentSessionID) == want {
			return s.AgentID
		}
		for _, native := range s.NativeSessions {
			if nativeThreadKey(native.ID) == want {
				return s.AgentID
			}
		}
	}
	return ""
}

// nativeThreadKey reduces a native session id to what identifies the thread:
// an Amp thread URL (https://ampcode.com/threads/T-...) and its bare id
// compare equal, whatever host or trailing slash the URL carries.
func nativeThreadKey(id string) string {
	id = strings.TrimRight(strings.TrimSpace(id), "/")
	if i := strings.LastIndex(id, "/threads/"); i >= 0 {
		return id[i+len("/threads/"):]
	}
	return id
}

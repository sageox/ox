//go:build !short

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/daemon/agentwork"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/pkg/adapterruntime"
	"github.com/stretchr/testify/require"
)

// appendCodexAt writes one Codex message stamped at when.
func appendCodexAt(t *testing.T, sessionPath, role, content string, when time.Time) {
	t.Helper()
	f, err := os.OpenFile(sessionPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	defer f.Close()
	contentType := "input_text"
	if role == "assistant" {
		contentType = "output_text"
	}
	require.NoError(t, json.NewEncoder(f).Encode(map[string]any{
		"timestamp": when.UTC().Format(time.RFC3339Nano),
		"type":      "response_item",
		"payload": map[string]any{
			"type": "message", "role": role,
			"content": []map[string]any{{"type": contentType, "text": content}},
		},
	}))
}

// pausedCodexRecording is a Codex recording with one turn captured and pinned,
// an uncaptured turn from before a real `session pause`, and the instance.
func pausedCodexRecording(t *testing.T) (projectRoot, sourceFile, rawPath string, inst *agentinstance.Instance) {
	t.Helper()
	return pausedRecordingOf(t, &testCodexAdapter{})
}

// unboundAdapter reads the Codex fixture under the name of a coworker whose
// transcripts carry no repository binding, so a missing one can still be
// recovered from the cache.
type unboundAdapter struct{ testCodexAdapter }

func (a *unboundAdapter) Name() string { return "droid" }

func pausedRecordingOf(t *testing.T, adapter interface {
	adapters.Adapter
	adapters.IncrementalReader
}) (projectRoot, sourceFile, rawPath string, inst *agentinstance.Instance) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("SAGEOX_DAEMON", "false")
	projectRoot = setupIncrementalTest(t)
	t.Chdir(projectRoot)
	previousCfg := cfg
	cfg = &config.Config{Text: true}
	t.Cleanup(func() { cfg = previousCfg })
	adapters.Register(adapter)
	t.Cleanup(func() { adapters.Unregister(adapter.Name()) })
	sourceFile = writeCodexSessionFile(t, os.Getenv("HOME"), projectRoot)
	if adapter.Name() == "droid" {
		// recovery reads a transcript only from under its own adapter's root
		dir := filepath.Join(os.Getenv("HOME"), ".factory", "sessions")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		moved := filepath.Join(dir, filepath.Base(sourceFile))
		require.NoError(t, os.Rename(sourceFile, moved))
		sourceFile = moved
	}
	inst = &agentinstance.Instance{AgentID: "OxPaused", AgentType: adapter.Name()}
	state, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID: inst.AgentID, AdapterName: adapter.Name(), SessionFile: sourceFile,
		WorkspacePath: projectRoot, WatchMode: "tail", ParentPID: os.Getpid(),
	})
	require.NoError(t, err)
	require.NoError(t, writeRawHeader(projectRoot, state))
	rawPath = filepath.Join(state.SessionPath, "raw.jsonl")
	// the recording starts in the past and each turn is stamped seconds before the next
	// step, so "turn before pause" never depends on clock resolution or a sleep
	base := time.Now().Add(-time.Minute)
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) {
		s.StartedAt = base
	}))
	appendCodexAt(t, sourceFile, "user", "captured turn", base.Add(10*time.Second))
	prefix, offset, err := adapter.ReadFromOffset(sourceFile, 0)
	require.NoError(t, err)
	require.Len(t, prefix, 1)
	require.NoError(t, appendRedactedEntries(rawPath, session.ConvertRawEntries(prefix)))
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) {
		s.SourceOffset, s.EntryCount = offset, len(prefix)
		s.CursorMark, err = session.NewCursorMark(s, offset)
	}))
	require.NoError(t, err)
	appendCodexAt(t, sourceFile, "user", "pre-pause turn", base.Add(20*time.Second))
	return projectRoot, sourceFile, rawPath, inst
}

// replaceCodexSession atomically swaps the transcript for one whose first
// record is longer, which moves every byte behind the capture cursor.
func replaceCodexSession(t *testing.T, sourceFile string) {
	t.Helper()
	data, err := os.ReadFile(sourceFile)
	require.NoError(t, err)
	lines := strings.SplitAfterN(string(data), "\n", 2)
	lines[0] = strings.Replace(lines[0], `"type":"session_meta"`, `"type":"session_meta","padding":"`+strings.Repeat("x", 300)+`"`, 1)
	require.NoError(t, os.WriteFile(sourceFile+".replacement", []byte(lines[0]+lines[1]), 0o644))
	require.NoError(t, os.Rename(sourceFile+".replacement", sourceFile))
}

// The real commands, end to end: pause, the session file replaced under the
// cursor, then `session stop`. The stop does not refuse; it closes the pause
// where it stands and reconciles by time, so the turn written before the pause
// is published, the turn written during it is not, and what was captured stays
// once.
func TestSessionStopOfAPausedRecordingWithAReplacedSessionFile(t *testing.T) {
	projectRoot, sourceFile, rawPath, inst := pausedCodexRecording(t)
	require.NoError(t, runAgentSessionPause(inst, nil))
	appendCodexAt(t, sourceFile, "user", "pause-time turn", time.Now().Add(time.Minute))
	replaceCodexSession(t, sourceFile)

	require.NoError(t, runAgentSessionStop(inst))

	stored, err := session.ReadSessionFromPath(rawPath)
	require.NoError(t, err)
	var contents []string
	for _, entry := range stored.Entries {
		if text, ok := entry["content"].(string); ok {
			contents = append(contents, text)
		}
	}
	require.Equal(t, []string{"captured turn", "pre-pause turn"}, contents)
	require.False(t, session.IsRecordingForAgent(projectRoot, inst.AgentID), "the recording was finalized")
}

// recoverySweep is the daemon's recovery of the agent's recording, as it runs
// when it finds one stopped and owing its tail.
func recoverySweep(t *testing.T, inst *agentinstance.Instance, sessionPath string) {
	t.Helper()
	ledgerPath := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(sessionPath))))
	agentwork.NewSessionFinalizeHandlerForTest(nil).DetectOrphanedForAgent(ledgerPath, inst.AgentID, 0)
}

func rawContents(t *testing.T, rawPath string) []string {
	t.Helper()
	stored, err := session.ReadSessionFromPath(rawPath)
	require.NoError(t, err)
	var contents []string
	for _, entry := range stored.Entries {
		if text, ok := entry["content"].(string); ok {
			contents = append(contents, text)
		}
	}
	return contents
}

// A stop is one-way. A paused stop that fails after the publication mask (here
// the hold marker cannot be saved, in manual-publishing mode) leaves the cache
// unmasked and consistent with its checkpoint, the stop durable with its tail
// owed, and the stop marker in place. Recovery then finishes it: the turn from
// before the pause is published once and the paused entry never is.
func TestAPausedStopThatFailsAfterTheMaskIsFinishedByRecovery(t *testing.T) {
	projectRoot, sourceFile, rawPath, inst := pausedCodexRecording(t)
	require.NoError(t, runAgentSessionPause(inst, nil))
	state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	// an entry the cache holds from while the recording was paused (a manual
	// one, stamped before the unread turn, as a native capture could not leave)
	require.NoError(t, appendRedactedEntries(rawPath, []session.Entry{{Type: session.EntryTypeUser, Content: "PAUSED ENTRY", Timestamp: state.StartedAt}}))
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) { s.EntryCount++ }))
	replaceCodexSession(t, sourceFile)
	original := writeSessionHold
	writeSessionHold = func(string, session.HoldReason, string) error { return errors.New("disk full") }
	t.Cleanup(func() { writeSessionHold = original })

	err = runAgentSessionStop(inst)

	require.ErrorContains(t, err, "hold session on this machine")
	require.ErrorContains(t, err, "recovery will finish it")
	require.NoFileExists(t, rawPath+".publication", "the staged mask is gone")
	require.Contains(t, rawContents(t, rawPath), "PAUSED ENTRY", "the cache is unmasked, as the checkpoint counts it")
	kept, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.NotNil(t, kept)
	require.NotNil(t, kept.StoppedAt, "the stop is durable")
	require.True(t, kept.FinalDrainPending, "its tail is owed to recovery")
	require.Len(t, rawContents(t, rawPath), kept.EntryCount, "the cache is consistent with its checkpoint")
	require.True(t, session.HasExplicitStop(projectRoot, inst.AgentID), "the stop marker stays")

	recoverySweep(t, inst, state.SessionPath)

	contents := rawContents(t, rawPath)
	require.Equal(t, []string{"captured turn", "pre-pause turn"}, contents, "the turn from before the pause once, the paused entry never")
	require.False(t, session.IsRecordingForAgent(projectRoot, inst.AgentID), "recovery finished it")
}

// A stop whose final drain stays deferred does not give capture back: the
// hook is refused, the stop marker stays, and what the agent writes afterwards
// is not captured. Recovery finishes the stop up to where it was taken.
func TestAnUnpausedStopWhoseDrainStaysDeferredCapturesNothingMore(t *testing.T) {
	projectRoot, sourceFile, rawPath, inst := pausedCodexRecording(t)
	state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.NoError(t, os.Rename(sourceFile, sourceFile+".unavailable")) // the transcript cannot be read

	err = runAgentSessionStop(inst)

	require.ErrorContains(t, err, "recording state preserved")
	require.True(t, session.HasExplicitStop(projectRoot, inst.AgentID))
	kept, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.NotNil(t, kept.StoppedAt)
	require.True(t, kept.FinalDrainPending)

	// the agent goes on writing; nothing after the stop is captured
	require.NoError(t, os.Rename(sourceFile+".unavailable", sourceFile))
	appendCodexAt(t, sourceFile, "user", "after the stop", time.Now().Add(time.Hour))
	capture, err := session.CaptureHookEntries(t.Context(), projectRoot, inst.AgentID, state.SessionPath, state.SessionID, session.HookCaptureOptions{})
	require.NoError(t, err)
	require.Equal(t, session.HookStatusNotCapturing, capture.Status)
	require.Equal(t, []string{"captured turn"}, rawContents(t, rawPath))

	recoverySweep(t, inst, state.SessionPath)

	require.Equal(t, []string{"captured turn", "pre-pause turn"}, rawContents(t, rawPath), "up to the stop, not past it")
}

// `session resume` on a stopped recording does not pretend capture is back; a
// new `session start` records a new conversation beside the one recovery still
// owes.
func TestResumeAfterAFailedStopRefusesAndStartRecordsAgain(t *testing.T) {
	projectRoot, sourceFile, _, inst := pausedCodexRecording(t)
	old, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.NoError(t, os.Rename(sourceFile, sourceFile+".unavailable"))
	require.Error(t, runAgentSessionStop(inst))

	err = runAgentSessionResume(inst, nil)
	require.EqualError(t, err, "This recording was stopped and will be finished by recovery. Run `ox agent "+inst.AgentID+" session start` to record again.")

	require.NoError(t, os.Rename(sourceFile+".unavailable", sourceFile))
	captureStdoutForPlanCLI(t, func() { require.NoError(t, runAgentSessionStart(inst, nil)) })
	fresh, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.NotEqual(t, old.SessionID, fresh.SessionID, "a new recording")
	require.Nil(t, fresh.StoppedAt)
	require.False(t, session.HasExplicitStop(projectRoot, inst.AgentID), "an explicit start re-enables recording")
}

// Cache-only recovery refuses a recording whose stop left its tail owed: the
// cache holds only the prefix, and clearing the marker would leave the daemon
// no checkpoint to read the tail from once the transcript is readable. The
// coworker may explicitly give the tail up; otherwise the daemon finishes it.
func TestCacheOnlyRecoveryKeepsARecordingThatOwesItsTail(t *testing.T) {
	stoppedWithTheTranscriptGone := func(t *testing.T) (projectRoot, sourceFile string, inst *agentinstance.Instance, sessionPath string) {
		projectRoot, sourceFile, _, inst = pausedRecordingOf(t, &unboundAdapter{})
		state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
		require.NoError(t, err)
		require.NoError(t, os.Rename(sourceFile, sourceFile+".unavailable"))
		require.Error(t, runAgentSessionStop(inst))
		return projectRoot, sourceFile, inst, state.SessionPath
	}

	t.Run("refused, the recording kept, then the daemon recovers the tail", func(t *testing.T) {
		projectRoot, sourceFile, inst, sessionPath := stoppedWithTheTranscriptGone(t)

		err := runAgentSessionRecover(inst)
		require.ErrorContains(t, err, "still owes turns")
		require.ErrorContains(t, err, "--abandon-unread-tail")
		kept, loadErr := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
		require.NoError(t, loadErr)
		require.NotNil(t, kept, "the marker is kept")
		require.True(t, kept.FinalDrainPending)

		require.NoError(t, os.Rename(sourceFile+".unavailable", sourceFile))
		recoverySweep(t, inst, sessionPath)
		require.Equal(t, []string{"captured turn", "pre-pause turn"}, rawContents(t, filepath.Join(sessionPath, "raw.jsonl")))
	})

	t.Run("an explicit opt-in publishes the prefix and gives the tail up", func(t *testing.T) {
		projectRoot, _, inst, sessionPath := stoppedWithTheTranscriptGone(t)
		abandonUnreadTail = true
		t.Cleanup(func() { abandonUnreadTail = false })

		captureStdoutForPlanCLI(t, func() { require.NoError(t, runAgentSessionRecover(inst)) })

		require.False(t, session.IsRecordingForAgent(projectRoot, inst.AgentID))
		require.Equal(t, []string{"captured turn"}, rawContents(t, filepath.Join(sessionPath, "raw.jsonl")))
	})
}

// A Codex transcript binds its recording to a repository, so with the
// transcript gone nothing proves who owns the captured turns. Giving the tail
// up does not answer that: the cache stays on this machine, unquarantined, and
// the daemon finishes the recording when the transcript is back.
func TestCacheOnlyRecoveryOfCodexWaitsForItsTranscript(t *testing.T) {
	for _, abandon := range []bool{false, true} {
		t.Run(fmt.Sprintf("abandon the tail %v", abandon), func(t *testing.T) {
			projectRoot, sourceFile, rawPath, inst := pausedCodexRecording(t)
			require.NoError(t, os.Rename(sourceFile, sourceFile+".unavailable"))
			require.Error(t, runAgentSessionStop(inst))
			abandonUnreadTail = abandon
			t.Cleanup(func() { abandonUnreadTail = false })

			err := runAgentSessionRecover(inst)
			require.ErrorIs(t, err, adapterruntime.ErrUnboundSource)
			require.ErrorContains(t, err, "cache preserved for manual review")
			require.Equal(t, []string{"captured turn"}, rawContents(t, rawPath))
			kept, loadErr := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
			require.NoError(t, loadErr)
			require.NotNil(t, kept, "the marker is kept")
			require.True(t, kept.FinalDrainPending)
			require.False(t, kept.SourceRejected, "a missing transcript is not a foreign one")

			require.NoError(t, os.Rename(sourceFile+".unavailable", sourceFile))
			recoverySweep(t, inst, filepath.Dir(rawPath))
			require.Equal(t, []string{"captured turn", "pre-pause turn"}, rawContents(t, rawPath))
		})
	}
}

// A one-pass (generic) recording whose session was written complete and whose
// hold then could not be saved is stopped with no tail owed: recovery finishes
// the hold from its manual publishing mode, where a debt would send it to read a
// source a generic adapter cannot read incrementally.
func TestAGenericStopThatFailsItsHoldOwesNoTail(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("SAGEOX_DAEMON", "false")
	projectRoot := setupIncrementalTest(t) // session_publishing: manual
	t.Chdir(projectRoot)
	previousCfg := cfg
	cfg = &config.Config{Text: true}
	t.Cleanup(func() { cfg = previousCfg })
	inst := &agentinstance.Instance{AgentID: "OxGeneric", AgentType: "generic"}
	dropFile := filepath.Join(t.TempDir(), "drop.jsonl")
	require.NoError(t, os.WriteFile(dropFile, nil, 0o600))
	state, err := session.StartRecording(projectRoot, session.StartRecordingOptions{AgentID: inst.AgentID, AdapterName: "generic", SessionFile: dropFile})
	require.NoError(t, err)
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) { s.StartedAt = s.StartedAt.Add(-time.Hour) }))
	require.NoError(t, runAgentSessionLog(io.Discard, inst, []string{"--role", "user", "--content", "a generic turn"}))
	original := writeSessionHold
	writeSessionHold = func(string, session.HoldReason, string) error { return errors.New("disk full") }
	t.Cleanup(func() { writeSessionHold = original })

	err = runAgentSessionStop(inst)

	require.ErrorContains(t, err, "hold session on this machine")
	kept, loadErr := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, loadErr)
	require.NotNil(t, kept)
	require.NotNil(t, kept.StoppedAt, "the stop is durable")
	require.False(t, kept.FinalDrainPending, "the capture was complete: nothing is owed")
	require.Equal(t, config.SessionPublishingManual, kept.PublishingMode, "recovery finishes the hold")

	writeSessionHold = original // the hold can be written now
	// its owner has exited
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, inst.AgentID, func(s *session.RecordingState) { s.ParentPID = 99999999 }))
	recoverySweep(t, inst, state.SessionPath)
	require.True(t, session.IsHeld(state.SessionPath), "the daemon finished the hold")
}

// A paused stop that cannot read its source is deferred with the pause closed
// in the same write as the stop. Recovery, with the source restored and the
// cursor matching what was captured, keeps the unread turn from before the
// pause and drops the one written during it.
func TestAPausedStopThatCannotReadItsSourceIsFinishedByRecovery(t *testing.T) {
	projectRoot, sourceFile, rawPath, inst := pausedCodexRecording(t) // "pre-pause turn" is unread
	state, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.NoError(t, runAgentSessionPause(inst, nil))
	appendCodexAt(t, sourceFile, "user", "pause-time turn", time.Now().Add(time.Minute))
	require.NoError(t, os.Rename(sourceFile, sourceFile+".unavailable"))
	require.Error(t, runAgentSessionStop(inst))

	kept, err := session.LoadRecordingStateForAgent(projectRoot, inst.AgentID)
	require.NoError(t, err)
	require.Nil(t, kept.SuspendedAt, "the pause was closed with the stop")
	last := kept.Lifecycle[len(kept.Lifecycle)-1]
	require.Equal(t, session.LifecycleActionStop, last.Action)
	require.Equal(t, pauseClosedByStop, last.Reason)

	require.NoError(t, os.Rename(sourceFile+".unavailable", sourceFile))
	recoverySweep(t, inst, state.SessionPath)

	require.Equal(t, []string{"captured turn", "pre-pause turn"}, rawContents(t, rawPath))
}

func TestHandleEnd_PausedAmpTailIsFinishedByDaemonRecovery(t *testing.T) {
	f := newAmpThreadFixture(t)
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: orbPrompt, At: time.Now()})
	state := f.prime(t)
	f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: orbReply, At: time.Now()})
	inst := &agentinstance.Instance{AgentID: f.agentID}
	require.NoError(t, runAgentSessionPause(inst, nil))
	f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: "private paused reply", At: state.StartedAt.Add(time.Nanosecond)})
	clearFinalizeEnv(t)
	require.True(t, daemonOutlivesSession(), "exercise the persistent-host hook, not the synchronous orb stop")

	f.sendSessionEnd(t)
	kept, err := session.LoadRecordingStateForAgent(f.projectRoot, f.agentID)
	require.NoError(t, err)
	require.NotNil(t, kept)
	require.NotNil(t, kept.StoppedAt)
	require.True(t, kept.FinalDrainPending)
	var logs bytes.Buffer
	handler := agentwork.NewSessionFinalizeHandlerForTest(slog.New(slog.NewTextHandler(&logs, nil)))
	ledgerPath := filepath.Join(t.TempDir(), getRepoIDOrDefault(f.projectRoot))
	handler.DetectOrphanedForAgent(ledgerPath, inst.AgentID, 0)

	require.Equal(t, []string{orbPrompt, orbReply}, rawContents(t, filepath.Join(state.SessionPath, "raw.jsonl")), "%s", logs.String())
	require.False(t, session.IsRecordingForAgent(f.projectRoot, f.agentID), "the daemon must finish the deferred hook drain")
}

func TestSessionStop_AmpInheritedPauseNeverPublishesTheOpeningPrompt(t *testing.T) {
	for _, terminal := range []string{"manual", "hook recovery"} {
		for _, resumed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/resumed=%t", terminal, resumed), func(t *testing.T) {
				f := newAmpThreadFixture(t)
				require.NoError(t, session.MarkExplicitPause(f.projectRoot, f.agentID, 0, session.PauseAnchor{}))
				f.appendSidecar(t, ampSidecarLine{Type: "user", Content: "private inherited prompt", At: time.Now()})
				state := f.prime(t)
				require.True(t, state.InheritedPause)
				require.True(t, state.IsSuspended())
				f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: "private inherited reply", At: time.Now()})
				inst := &agentinstance.Instance{AgentID: f.agentID}
				if resumed {
					require.NoError(t, runAgentSessionResume(inst, nil))
					f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: orbReply, At: time.Now()})
				}

				if terminal == "manual" {
					require.NoError(t, runAgentSessionStopCommand(stopCommandFlags(false), inst))
				} else {
					clearFinalizeEnv(t)
					f.sendSessionEnd(t)
					var logs bytes.Buffer
					handler := agentwork.NewSessionFinalizeHandlerForTest(slog.New(slog.NewTextHandler(&logs, nil)))
					ledgerPath := filepath.Join(t.TempDir(), getRepoIDOrDefault(f.projectRoot))
					handler.DetectOrphanedForAgent(ledgerPath, inst.AgentID, 0)
					require.False(t, session.IsRecordingForAgent(f.projectRoot, f.agentID), "%s", logs.String())
				}

				contents := rawContents(t, filepath.Join(state.SessionPath, "raw.jsonl"))
				if resumed {
					require.Equal(t, []string{orbReply}, contents)
				} else {
					require.Empty(t, contents, "stopping does not consent to the prompt written before prime inherited the pause")
				}
			})
		}
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/prime"
	oxruntime "github.com/sageox/ox/internal/runtime"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/pipeline"
)

// Customer promise (sageox/ox#1318): an Amp thread lands in the Ledger whole.
// Its session holds the prompt that started it, and a reply the coworker sends
// after the orb's idle end lands as a session continued from the first, with
// no turn in both.
//
// Red-first (verified while authoring): with the recording reading the sidecar
// from its start and dropping entries older than the recording, both tests
// fail on "the session must hold the prompt": ox-bridge.ts writes each prompt
// at agent.start, before `ox agent prime` starts the recording.

const (
	earlierPrompt  = "What does the billing service retry on?"
	followUpPrompt = "Now add a unit test for retryIdempotent"
	followUpReply  = "Added TestRetryIdempotent covering the three retryable status codes."
)

// newAmpThreadFixture is an Amp orb with the bridge installed and automatic
// recording on, before any prime.
func newAmpThreadFixture(t *testing.T) *orbSessionFixture {
	t.Helper()
	f := newOrbLedgerFixture(t)
	t.Setenv("AMP_ORB", "1")
	oxruntime.Reset()
	oxConfigSetRepo(t, "session_recording", "auto")
	// the repository is set up for Amp, so its integration reads as installed
	require.NoError(t, os.WriteFile(filepath.Join(f.projectRoot, "AGENTS.md"),
		[]byte("<!-- ox:prime:amp:start -->\nox agent prime\n<!-- ox:prime:amp:end -->\n"), 0o644))
	return f
}

// prime starts the thread's recording the way `ox agent prime` does in an
// Amp orb, and keys the thread's session marker by its URL.
func (f *orbSessionFixture) prime(t *testing.T) *session.RecordingState {
	t.Helper()
	prior, _ := ReadSessionMarker(orbThreadURL)
	status := startSessionRecording(f.projectRoot, f.agentID, "amp", inheritedParent{}, recordingSessionIDFromMarker(prior), orbThreadURL)
	require.NotNil(t, status)
	require.True(t, status.Recording, "prime must record the thread")
	state, err := session.LoadRecordingStateForAgent(f.projectRoot, f.agentID)
	require.NoError(t, err)
	require.NotNil(t, state)
	require.NoError(t, WriteSessionMarker(&SessionMarker{
		AgentID: f.agentID, AgentSessionID: orbThreadURL, RecordingSessionID: state.SessionID, PrimedAt: time.Now(),
	}))
	return state
}

// uploadedSession is a raw.jsonl the LFS store received.
type uploadedSession struct {
	raw           string
	continuedFrom string
}

// uploaded returns every raw.jsonl the LFS store received, keyed by the
// session ID in its header.
func (f *orbSessionFixture) uploaded(t *testing.T) map[string]uploadedSession {
	t.Helper()
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	sessions := map[string]uploadedSession{}
	for _, data := range f.store.objects {
		first, _, _ := strings.Cut(string(data), "\n")
		var header struct {
			Type     string `json:"type"`
			Metadata struct {
				SessionID     string `json:"session_id"`
				ContinuedFrom string `json:"continued_from_session_id"`
			} `json:"metadata"`
		}
		if json.Unmarshal([]byte(first), &header) != nil || header.Type != "header" {
			continue // not a raw.jsonl
		}
		sessions[header.Metadata.SessionID] = uploadedSession{raw: string(data), continuedFrom: header.Metadata.ContinuedFrom}
	}
	return sessions
}

func TestSessionEnd_AmpThreadKeepsThePromptThatStartedIt(t *testing.T) {
	f := newAmpThreadFixture(t)
	now := time.Now().UTC()
	f.appendSidecar(t,
		// a turn that finished before anything primed belongs to no session
		ampSidecarLine{Type: "user", Content: earlierPrompt, At: now.Add(-30 * time.Minute)},
		ampSidecarLine{Type: "assistant", Content: "It retries on 429, 502 and 503.", At: now.Add(-29 * time.Minute)},
		// ox-bridge.ts writes the prompt at agent.start; the model then primes
		ampSidecarLine{Type: "user", Content: orbPrompt, At: now.Add(-20 * time.Second)},
		ampSidecarLine{Type: "tool_use", Content: `{"cmd":"ox agent prime"}`, At: now.Add(-2 * time.Second)},
	)
	state := f.prime(t)
	f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: orbReply, At: time.Now().Add(time.Second)})

	f.sendSessionEnd(t)

	require.Len(t, remoteSessionDirs(t, f.barePath), 1, "the session must reach the Ledger")
	raw := f.uploaded(t)[state.SessionID].raw
	assert.Contains(t, raw, orbPrompt, "the session must hold the prompt that started the thread")
	assert.Contains(t, raw, orbReply)
	assert.NotContains(t, raw, earlierPrompt, "a turn from before the prime is not part of this session")
}

func TestSessionStop_AmpPausedTailPublishesWithoutRecovery(t *testing.T) {
	for _, agentEnded := range []bool{false, true} {
		t.Run(fmt.Sprintf("agent_ended=%t", agentEnded), func(t *testing.T) {
			f := newAmpThreadFixture(t)
			f.appendSidecar(t,
				ampSidecarLine{Type: "user", Content: earlierPrompt, At: time.Now().Add(-time.Hour)},
				ampSidecarLine{Type: "user", Content: orbPrompt, At: time.Now()},
			)
			state := f.prime(t)
			f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: orbReply, At: time.Now()})
			inst := &agentinstance.Instance{AgentID: f.agentID}
			captureRealStdout(t, func() {
				require.NoError(t, runAgentSessionPause(inst, nil))
			})
			// Its timestamp predates pause: the measured native position, rather
			// than a clock assumption, must keep this private row out.
			f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: "private paused reply", At: state.StartedAt.Add(time.Nanosecond)})

			captureRealStdout(t, func() {
				require.NoError(t, runAgentSessionStopCommand(stopCommandFlags(agentEnded), inst))
			})

			require.False(t, session.IsRecordingForAgent(f.projectRoot, f.agentID), "stop must finish without a recovery sweep")
			rawPath := filepath.Join(state.SessionPath, "raw.jsonl")
			stored, err := session.ReadSessionFromPath(rawPath)
			require.NoError(t, err)
			var contents []string
			for _, entry := range stored.Entries {
				if text, ok := entry["content"].(string); ok {
					contents = append(contents, text)
				}
			}
			require.Equal(t, []string{orbPrompt, orbReply}, contents, "published entries: %#v", stored.Entries)
			published, err := os.ReadFile(rawPath)
			require.NoError(t, err)
			require.Equal(t, string(published), f.uploaded(t)[state.SessionID].raw, "the Ledger upload must contain the checked public recording")
			require.Len(t, remoteSessionDirs(t, f.barePath), 1)
		})
	}
}

// The old recording may still be live when the model primes a new prompt.
// Its stop must neither take that prompt nor lose the reply written later.
func TestSessionEnd_AmpReplyDuringIdleStop(t *testing.T) {
	f := newAmpThreadFixture(t)
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: orbPrompt, At: time.Now()})
	first := f.prime(t)
	f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: orbReply, At: time.Now()})
	info, err := os.Stat(f.sidecar)
	require.NoError(t, err)
	boundary := strings.TrimSuffix(f.sidecar, ".jsonl") + ampPromptOffsetSuffix
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: followUpPrompt, At: time.Now()})
	require.NoError(t, os.WriteFile(boundary, []byte(fmt.Sprint(info.Size())), 0o600))
	require.Equal(t, first.SessionID, f.prime(t).SessionID)
	assert.FileExists(t, boundary, "finding an old recording does not claim the next prompt")
	t.Setenv("OX_AMP_END_OFFSET", fmt.Sprintf("%s:%d", nativeThreadKey(orbThreadURL), info.Size()))
	f.sendSessionEnd(t)
	t.Setenv("OX_AMP_END_OFFSET", "")
	second := f.prime(t)
	f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: followUpReply, At: time.Now()})
	f.sendSessionEnd(t)
	uploads := f.uploaded(t)
	require.Len(t, uploads, 2)
	assert.Contains(t, uploads[first.SessionID].raw, orbReply)
	assert.NotContains(t, uploads[first.SessionID].raw, followUpPrompt)
	assert.Contains(t, uploads[second.SessionID].raw, followUpPrompt)
	assert.Contains(t, uploads[second.SessionID].raw, followUpReply)
}

func TestSessionEnd_AmpReplyAfterIdleEndIsAContinuedSession(t *testing.T) {
	f := newAmpThreadFixture(t)
	now := time.Now().UTC()
	f.appendSidecar(t,
		ampSidecarLine{Type: "user", Content: orbPrompt, At: now.Add(-20 * time.Second)},
		ampSidecarLine{Type: "tool_use", Content: `{"cmd":"ox agent prime"}`, At: now.Add(-2 * time.Second)},
	)
	first := f.prime(t)
	f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: orbReply, At: time.Now().Add(time.Second)})
	f.sendSessionEnd(t) // the thread went idle: ox-bridge.ts ended its session

	// Devon replies in the same thread. ox-bridge.ts writes the prompt, then
	// primes quietly with the thread's URL.
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: followUpPrompt, At: time.Now()})
	second := f.prime(t)
	f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: followUpReply, At: time.Now().Add(time.Second)})
	f.sendSessionEnd(t)

	firstName, secondName := filepath.Base(first.SessionPath), filepath.Base(second.SessionPath)
	require.NotEqual(t, firstName, secondName, "a continuation must use its own folder")
	assert.ElementsMatch(t, []string{firstName, secondName}, remoteSessionDirs(t, f.barePath))
	assert.Equal(t, first.SessionID, remoteMeta(t, f.barePath, firstName).SessionID)
	assert.Equal(t, second.SessionID, remoteMeta(t, f.barePath, secondName).SessionID)

	sessions := f.uploaded(t)
	require.Len(t, sessions, 2, "the reply lands as a session of its own")
	firstRaw, secondRaw := sessions[first.SessionID].raw, sessions[second.SessionID].raw
	assert.Contains(t, firstRaw, orbPrompt)
	assert.Contains(t, firstRaw, orbReply)
	assert.NotContains(t, firstRaw, followUpPrompt)
	assert.Contains(t, secondRaw, followUpPrompt, "the session must hold the prompt sent after the idle end")
	assert.Contains(t, secondRaw, followUpReply)
	assert.NotContains(t, secondRaw, orbPrompt, "no turn lands in both sessions")
	assert.NotContains(t, secondRaw, orbReply, "no turn lands in both sessions")
	assert.Equal(t, first.SessionID, sessions[second.SessionID].continuedFrom,
		"the reply's session is linked as continued from the first")

	// The daemon's tail watcher starts at the same offset, so a thread that
	// records in tail mode starts at the reply's prompt too.
	sidecar, err := os.ReadFile(f.sidecar)
	require.NoError(t, err)
	require.True(t, second.StartOffsetKnown)
	assert.True(t, strings.HasPrefix(string(sidecar[second.StartOffset:]), `{"content":"`+followUpPrompt),
		"the continued recording starts at the reply's prompt, got %q", sidecar[second.StartOffset:])
}

// One sidecar holds a thread wherever it is continued. Failure prevented: a
// thread recorded in one project and continued in another put the second
// project's prompts and output in the first one's Ledger.
func TestSessionEnd_AmpTurnsFromAnotherProjectStayOut(t *testing.T) {
	const otherPrompt, otherReply = "Why does the other project fail?", "Its config is missing."
	f := newAmpThreadFixture(t)
	other := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(other, ".git"), 0o755))
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: orbPrompt, At: time.Now(), Cwd: f.projectRoot})
	state := f.prime(t)
	f.appendSidecar(t,
		ampSidecarLine{Type: "assistant", Content: orbReply, At: time.Now().Add(time.Second), Cwd: f.projectRoot},
		ampSidecarLine{Type: "user", Content: otherPrompt, At: time.Now().Add(2 * time.Second), Cwd: other},
		ampSidecarLine{Type: "assistant", Content: otherReply, At: time.Now().Add(3 * time.Second), Cwd: other},
		ampSidecarLine{Type: "user", Content: followUpPrompt, At: time.Now().Add(4 * time.Second), Cwd: f.projectRoot},
	)

	f.sendSessionEnd(t)

	raw := f.uploaded(t)[state.SessionID].raw
	assert.Contains(t, raw, orbPrompt)
	assert.Contains(t, raw, orbReply)
	assert.Contains(t, raw, followUpPrompt, "capture resumes when the thread comes back")
	assert.NotContains(t, raw, otherPrompt)
	assert.NotContains(t, raw, otherReply)
}

// A live summary of an Amp session covers what its stop will upload: the
// prompt that started the thread, and no turn from before the prime.
func TestSessionSummarize_AmpRecordingStartsAtItsPrompt(t *testing.T) {
	f := newAmpThreadFixture(t)
	now := time.Now().UTC()
	f.appendSidecar(t,
		ampSidecarLine{Type: "user", Content: earlierPrompt, At: now.Add(-30 * time.Minute)},
		ampSidecarLine{Type: "user", Content: orbPrompt, At: now.Add(-20 * time.Second)},
	)
	f.prime(t)
	f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: orbReply, At: time.Now().Add(time.Second)})

	printed := captureRealStdout(t, func() {
		require.NoError(t, runAgentSessionSummarize(&agentinstance.Instance{AgentID: f.agentID}, nil))
	})

	dec := json.NewDecoder(bytes.NewReader(printed))
	dec.DisallowUnknownFields()
	var out pipeline.SummarizeOutput
	require.NoError(t, dec.Decode(&out), "summarize prints its JSON result: %s", printed)
	assert.Equal(t, 2, out.EntryCount, "the prompt and the reply")
	assert.Contains(t, out.Summary, "1 user messages, 1 assistant responses")
	assert.NotContains(t, out.Summary, "What does the billing", "the topic comes from this session's prompt")
}

func TestSessionSummarize_AmpInheritedPauseIgnoresOversizedHistory(t *testing.T) {
	f := newAmpThreadFixture(t)
	// Nine valid 8 MiB entries exceed the external adapter's 64 MiB response
	// limit. Earlier recordings must not consume the current summary's budget.
	history := strings.Repeat("old history ", (8*1024*1024)/len("old history "))
	for range 9 {
		f.appendSidecar(t, ampSidecarLine{Type: "user", Content: history, At: time.Now().Add(-time.Hour)})
	}
	require.NoError(t, session.MarkExplicitPause(f.projectRoot, f.agentID, 0, session.PauseAnchor{}))
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: "private inherited prompt", At: time.Now()})
	state := f.prime(t)
	require.True(t, state.InheritedPause)
	require.Greater(t, state.StartOffset, int64(64*1024*1024))
	inst := &agentinstance.Instance{AgentID: f.agentID}
	require.NoError(t, runAgentSessionResume(inst, nil))
	f.appendSidecar(t,
		ampSidecarLine{Type: "user", Content: followUpPrompt, At: time.Now()},
		ampSidecarLine{Type: "assistant", Content: followUpReply, At: time.Now()},
	)

	printed := captureRealStdout(t, func() {
		require.NoError(t, runAgentSessionSummarize(inst, nil))
	})
	dec := json.NewDecoder(bytes.NewReader(printed))
	dec.DisallowUnknownFields()
	var out pipeline.SummarizeOutput
	require.NoError(t, dec.Decode(&out))
	require.Equal(t, 2, out.EntryCount, "only the resumed exchange belongs to the summary")
	require.Contains(t, out.Summary, followUpPrompt)
	require.NotContains(t, out.Summary, "private inherited prompt")
}

// TestAgentPrime_AmpBridgeOffsetKeepsTheFirstTurn: the ox-bridge plugin
// primes a thread's first prompt, but a second prompt reaches the sidecar
// before the prime starts the recording. The recording must start at the
// prompt the plugin named, so the first turn is kept, and nothing before it.
// Failure prevented: a thread whose model never primes loses its first turn
// (sageox/ox#2247), or replays turns from before the plugin saw the thread.
func TestAgentPrime_AmpBridgeOffsetKeepsTheFirstTurn(t *testing.T) {
	f := newAmpThreadFixture(t)
	now := time.Now().UTC()
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: earlierPrompt, At: now.Add(-30 * time.Minute)})
	before, err := os.ReadFile(f.sidecar)
	require.NoError(t, err)
	f.appendSidecar(t,
		ampSidecarLine{Type: "user", Content: orbPrompt, At: now.Add(-20 * time.Second)},
		ampSidecarLine{Type: "assistant", Content: orbReply, At: now.Add(-10 * time.Second)},
		ampSidecarLine{Type: "user", Content: followUpPrompt, At: now},
	)
	t.Setenv(envAmpPromptOffset, fmt.Sprint(len(before)))

	state := f.prime(t)

	sidecar, err := os.ReadFile(f.sidecar)
	require.NoError(t, err)
	require.True(t, state.StartOffsetKnown)
	assert.EqualValues(t, len(before), state.StartOffset, "the recording starts at the prompt the plugin named")
	assert.True(t, strings.HasPrefix(string(sidecar[state.StartOffset:]), `{"content":"`+orbPrompt),
		"got %q", sidecar[state.StartOffset:])
}

// TestAgentPrime_AmpModelPrimeUsesTheBridgeBoundary: the bridge's first prime
// failed, and the model's own prime, which carries no offset, wins the
// recording lock after a second prompt. It must still start at the first
// prompt the bridge left beside the sidecar.
// Failure prevented: the thread's first turn is silently left out when the
// model primes before the bridge's retry (sageox/ox#2247).
func TestAgentPrime_AmpModelPrimeUsesTheBridgeBoundary(t *testing.T) {
	f := newAmpThreadFixture(t)
	now := time.Now().UTC()
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: earlierPrompt, At: now.Add(-30 * time.Minute)})
	before, err := os.ReadFile(f.sidecar)
	require.NoError(t, err)
	f.appendSidecar(t,
		ampSidecarLine{Type: "user", Content: orbPrompt, At: now.Add(-20 * time.Second)},
		ampSidecarLine{Type: "assistant", Content: orbReply, At: now.Add(-10 * time.Second)},
		ampSidecarLine{Type: "user", Content: followUpPrompt, At: now},
	)
	boundary := strings.TrimSuffix(f.sidecar, ".jsonl") + ampPromptOffsetSuffix
	require.NoError(t, os.WriteFile(boundary, []byte(fmt.Sprint(len(before))), 0o600))
	t.Setenv(envAmpPromptOffset, "")

	state := f.prime(t)

	require.True(t, state.StartOffsetKnown)
	assert.EqualValues(t, len(before), state.StartOffset, "the model's prime starts at the line the bridge left")
	assert.NoFileExists(t, boundary, "a live recording holds that turn, so the bridge must not start there again")
}

// TestAgentPrime_AmpRecordingTurnedOnSkipsTurnsFromWhileItWasOff: the
// bridge left a turn's start line while recording was disabled, so prime
// declined. Once recording is turned on, the next prime must start at the
// current prompt, not the line from while recording was off.
// Failure prevented: turning recording on uploads turns the coworker held
// back while it was off (sageox/ox#2247).
func TestAgentPrime_AmpRecordingTurnedOnSkipsTurnsFromWhileItWasOff(t *testing.T) {
	f := newAmpThreadFixture(t)
	now := time.Now().UTC()
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: orbPrompt, At: now.Add(-20 * time.Second)})
	boundary := strings.TrimSuffix(f.sidecar, ".jsonl") + ampPromptOffsetSuffix
	require.NoError(t, os.WriteFile(boundary, []byte("0"), 0o600))
	t.Setenv(envAmpPromptOffset, "")
	oxConfigSetRepo(t, "session_recording", "disabled")

	status := startSessionRecording(f.projectRoot, f.agentID, "amp", inheritedParent{}, "", orbThreadURL)

	data, err := json.Marshal(prime.Output{Session: status})
	require.NoError(t, err)
	require.Contains(t, string(data), `"declined":true`, "the bridge must recognize a decline without a boundary file")
	f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: orbReply, At: now.Add(-10 * time.Second)})
	before, err := os.ReadFile(f.sidecar)
	require.NoError(t, err)
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: followUpPrompt, At: now})
	oxConfigSetRepo(t, "session_recording", "auto")

	state := f.prime(t)

	require.True(t, state.StartOffsetKnown)
	assert.EqualValues(t, len(before), state.StartOffset, "the recording starts at the prompt after recording was turned on")
}

// TestAgentPrime_AmpStopStillUploadingKeepsTheFollowUpLine: a follow-up
// primes while the idle end's stop still owns the recording, so prime
// declines for now. The follow-up's start line must stay for the bridge's
// retry once the upload finishes.
// Failure prevented: a follow-up during a slow idle upload belongs to neither
// recording (sageox/ox#2247).
func TestAgentPrime_AmpStopStillUploadingKeepsTheFollowUpLine(t *testing.T) {
	f := newAmpThreadFixture(t)
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: orbPrompt, At: time.Now().UTC()})
	f.prime(t)
	require.NoError(t, session.MarkExplicitStop(f.projectRoot, f.agentID)) // the idle end's stop
	boundary := strings.TrimSuffix(f.sidecar, ".jsonl") + ampPromptOffsetSuffix
	require.NoError(t, os.WriteFile(boundary, []byte("0"), 0o600))

	status := startSessionRecording(f.projectRoot, f.agentID, "amp", inheritedParent{}, "", orbThreadURL)

	require.Nil(t, status, "the stop still owns the recording")
	assert.FileExists(t, boundary, "the follow-up's line stays for the retry")
}

// TestAgentPrime_AmpManualStopSkipsTheNextTurn: the coworker stopped the
// recording and it finished uploading, so the next prime consumes the stop
// and declines. The prime after that must start at its own prompt, not at
// the turn the stop kept out.
// Failure prevented: the turn after a manual stop is recorded anyway
// (sageox/ox#2247).
func TestAgentPrime_AmpManualStopSkipsTheNextTurn(t *testing.T) {
	f := newAmpThreadFixture(t)
	now := time.Now().UTC()
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: orbPrompt, At: now.Add(-20 * time.Second)})
	require.NoError(t, session.MarkExplicitStop(f.projectRoot, f.agentID))
	boundary := strings.TrimSuffix(f.sidecar, ".jsonl") + ampPromptOffsetSuffix
	require.NoError(t, os.WriteFile(boundary, []byte("0"), 0o600))
	t.Setenv(envAmpPromptOffset, "")

	status := startSessionRecording(f.projectRoot, f.agentID, "amp", inheritedParent{}, "", orbThreadURL)

	require.NotNil(t, status)
	assert.True(t, status.Declined, "the bridge must not retry a consumed stop")
	assert.False(t, status.Recording, "the stop keeps this turn out")
	f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: orbReply, At: now.Add(-10 * time.Second)})
	before, err := os.ReadFile(f.sidecar)
	require.NoError(t, err)
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: followUpPrompt, At: now})

	state := f.prime(t)

	require.True(t, state.StartOffsetKnown)
	assert.EqualValues(t, len(before), state.StartOffset, "the recording starts at the prompt after the stopped turn")
}

// TestBridgePromptOffset_FallsBackUnlessItNamesAPromptLine: an offset that is
// not the start of a complete prompt line is ignored, and the recording
// starts at the last prompt as before.
func TestBridgePromptOffset_FallsBackUnlessItNamesAPromptLine(t *testing.T) {
	const meta = `{"type":"session_meta","session_id":"T-1"}` + "\n"
	const prompt = `{"type":"user","content":"rename the retry helper"}` + "\n"
	const reply = `{"type":"assistant","content":"done"}` + "\n"
	sidecar := filepath.Join(t.TempDir(), "T-1.jsonl")
	require.NoError(t, os.WriteFile(sidecar, []byte(meta+prompt+reply+`{"type":"user","con`), 0o600))
	for _, tc := range []struct {
		name   string
		value  string
		want   int64
		wantOK bool
	}{
		{"the prompt's line", fmt.Sprint(len(meta)), int64(len(meta)), true},
		{"unset", "", 0, false},
		{"not a number", "abc", 0, false},
		{"negative", "-1", 0, false},
		{"inside a line", fmt.Sprint(len(meta) + 3), 0, false},
		{"a reply's line", fmt.Sprint(len(meta + prompt)), 0, false},
		{"a partial last line", fmt.Sprint(len(meta + prompt + reply)), 0, false},
		{"past the end", "100000", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envAmpPromptOffset, tc.value)
			got, ok := bridgePromptOffset(sidecar)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestBridgePromptOffset_MissingSidecarFallsBack: an offset for a sidecar
// that is gone names no prompt line.
func TestBridgePromptOffset_MissingSidecarFallsBack(t *testing.T) {
	t.Setenv(envAmpPromptOffset, "0")
	_, ok := bridgePromptOffset(filepath.Join(t.TempDir(), "T-gone.jsonl"))
	assert.False(t, ok)
}

// TestAgentPrime_AmpConcurrentPrimesShareOneCoworkerAndRecording: the
// ox-bridge plugin and the model prime a thread at the same time. Both must
// get the thread's one AI coworker, and only one recording may start.
// Failure prevented: two recordings for one thread, the second marker write
// orphaning the first (sageox/ox#2247).
func TestAgentPrime_AmpConcurrentPrimesShareOneCoworkerAndRecording(t *testing.T) {
	f := newAmpThreadFixture(t)
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: orbPrompt, At: time.Now().UTC()})

	const primes = 8
	ids := make([]string, primes)
	errs := make([]error, primes)
	var wg sync.WaitGroup
	for i := range primes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids[i], _, errs[i] = reserveAmpAgentID(orbThreadURL, fmt.Sprintf("OxRace%d", i))
		}()
	}
	wg.Wait()
	for i := range primes {
		require.NoError(t, errs[i])
		assert.Equal(t, ids[0], ids[i], "every prime of the thread records as one AI coworker")
	}

	statuses := make([]*sessionStatus, primes)
	for i := range primes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i] = startSessionRecording(f.projectRoot, ids[0], "amp", inheritedParent{}, "", orbThreadURL)
		}()
	}
	wg.Wait()
	for i := range primes {
		require.NotNil(t, statuses[i])
		assert.True(t, statuses[i].Recording, "a prime that finds the recording live reports it")
	}
	states, err := session.LoadLocalRecordingStates(f.projectRoot)
	require.NoError(t, err)
	assert.Len(t, states, 1, "one thread, one recording")
}

// runQuietPrime runs `ox agent prime --format json` the way ox-bridge.ts does
// after an idle end: no hook payload, AGENT_ENV=amp, the thread's URL in
// AMP_THREAD_URL, and only the printed JSON read back.
func runQuietPrime(t *testing.T, threadURL string) prime.Output {
	t.Helper()
	t.Setenv("AGENT_ENV", "amp")
	t.Setenv("AMP_THREAD_URL", threadURL)
	var stdout bytes.Buffer
	cmd := agentPrimeCmd
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	// agentPrimeCmd is shared by the package's tests: put the flag back as found
	format := cmd.Flags().Lookup("format")
	require.NotNil(t, format)
	priorFormat, priorChanged := format.Value.String(), format.Changed
	require.NoError(t, cmd.Flags().Set("format", "json"))
	t.Cleanup(func() {
		_ = format.Value.Set(priorFormat)
		format.Changed = priorChanged
		cmd.SetOut(nil)
		cmd.SetErr(nil)
	})
	require.NoError(t, runAgentPrime(cmd, nil))
	var out prime.Output
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &out), "prime prints its JSON result: %s", stdout.String())
	return out
}

// Amp sends ox no hooks while a thread runs, so only the daemon's watcher can
// read its turns before the end. Failure prevented: with Amp installed the
// recording waited for hooks that never came, and the session never went live.
func TestAgentPrime_AmpThreadIsFollowedByTheDaemon(t *testing.T) {
	f := newAmpThreadFixture(t)
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: orbPrompt, At: time.Now()})
	t.Chdir(f.projectRoot)
	require.NoError(t, installAmpHooks(false))
	require.True(t, hasAmpHooks(false), "the repository must read as set up for Amp")

	assert.Equal(t, "tail", f.prime(t).WatchMode)
}

// A thread continued in a new Amp keeps its recording. Failure prevented: the
// recording still named the Amp that had exited, so the daemon stopped
// following it and finalized it while the thread went on.
func TestAgentPrime_AmpThreadContinuedInANewProcessTakesOverItsRecording(t *testing.T) {
	f := newAmpThreadFixture(t)
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: orbPrompt, At: time.Now()})
	first := f.prime(t)
	exited := exec.Command("true")
	require.NoError(t, exited.Run())
	require.NoError(t, session.UpdateRecordingStateForAgent(f.projectRoot, f.agentID, func(s *session.RecordingState) {
		s.ParentPID, s.ParentStartTime = exited.Process.Pid, 0
		s.WatchMode = "hook" // as an older ox recorded it
	}))
	t.Setenv("OX_PARENT_PID", strconv.Itoa(os.Getpid()))

	// the daemon's watcher holds the capture lock for as long as it follows the
	// thread, which outlives the Amp that exited: a takeover must not wait for it
	var continued *session.RecordingState
	require.NoError(t, fileutil.WithFileLock(t.Context(), filepath.Join(first.SessionPath, "raw.jsonl"), func() error {
		continued = f.prime(t)
		return nil
	}))

	assert.Equal(t, first.SessionID, continued.SessionID)
	assert.True(t, continued.IsAgentAlive(), "the recording must name the Amp that runs the thread now")
	assert.Equal(t, "tail", continued.WatchMode)
	assert.Equal(t, first.StartOffset, continued.StartOffset)
}

// The model's own prime on a laptop, where Amp's shell names no thread and the
// thread cannot be told from its sidecar. The bridge records the thread, so
// this prime must not start a second recording with nothing to read.
func TestAgentPrime_AmpWithoutAThreadStartsNoRecording(t *testing.T) {
	f := newAmpThreadFixture(t)

	status := startSessionRecording(f.projectRoot, f.agentID, "amp", inheritedParent{}, "", "")

	require.NotNil(t, status)
	assert.False(t, status.Recording)
	assert.False(t, status.Declined, "nothing was declined: the bridge still records the thread")
	states, err := session.LoadLocalRecordingStates(f.projectRoot)
	require.NoError(t, err)
	assert.Empty(t, states)
}

// The bridge's quiet re-prime is a real prime: it reuses the thread's AI
// coworker, links the new session as continued from the one that ended,
// starts it at the reply's prompt, and says it is recording, which is all
// ox-bridge.ts reads from it.
func TestAgentPrime_AmpQuietRePrimeContinuesTheThread(t *testing.T) {
	f := newAmpThreadFixture(t)
	now := time.Now().UTC()
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: orbPrompt, At: now.Add(-20 * time.Second)})
	first := f.prime(t)
	f.appendSidecar(t, ampSidecarLine{Type: "assistant", Content: orbReply, At: time.Now().Add(time.Second)})
	f.sendSessionEnd(t)
	f.appendSidecar(t, ampSidecarLine{Type: "user", Content: followUpPrompt, At: time.Now()})

	out := runQuietPrime(t, orbThreadURL)

	require.NotNil(t, out.Session, "prime must report the recording")
	assert.True(t, out.Session.Recording, "ox-bridge.ts counts the resume only when prime says it records")
	assert.Equal(t, f.agentID, out.AgentID, "the thread keeps its AI coworker")
	second, err := session.LoadRecordingStateForAgent(f.projectRoot, f.agentID)
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.NotEqual(t, first.SessionID, second.SessionID)
	assert.Equal(t, first.SessionID, second.ContinuedFromSessionID, "linked as continued from the session that ended")
	sidecar, err := os.ReadFile(f.sidecar)
	require.NoError(t, err)
	require.True(t, second.StartOffsetKnown)
	assert.True(t, strings.HasPrefix(string(sidecar[second.StartOffset:]), `{"content":"`+followUpPrompt),
		"the new session starts at the reply's prompt")
}

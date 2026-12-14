package main

// session_amp.go: where an Amp recording starts in its thread's sidecar
// (sageox/ox#1318).
//
// Amp keeps no transcript; the ox-bridge plugin
// (cmd/ox-adapter-amp/plugin/ox-bridge.ts) appends a thread's turns to
// ~/.cache/amp/ox-sessions/<thread-id>.jsonl, writing the coworker's prompt
// at agent.start. The model runs `ox agent prime` only after that, so a
// recording that starts at prime time, or at the sidecar's end, misses the
// prompt that made the model prime. A recording that starts at the
// sidecar's beginning repeats every earlier turn of the thread, which is
// what a re-prime after the orb's idle end would do. So an Amp recording
// starts at the line of the prompt in progress.

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
)

// reserveAmpAgentID returns the AI coworker the thread's marker names, or
// records candidate as that coworker when it names none. The read and the
// write happen under the marker lock, so primes of one thread that run at
// the same time all get the same coworker (sageox/ox#2247).
func reserveAmpAgentID(threadURL, candidate string) (string, *SessionMarker, error) {
	var agentID string
	marker, err := UpdateSessionMarker(threadURL, func(m *SessionMarker) error {
		if m.AgentID == "" {
			m.AgentID = candidate
		}
		agentID = m.AgentID
		return nil
	})
	return agentID, marker, err
}

// ampRecordingStart finds the thread's sidecar and the byte offset its
// recording starts at. ok is false when either is unknown; the recording
// then starts as before, and the stop looks the sidecar up itself.
//
// When the ox-bridge plugin runs the prime, it names the line of the prompt
// that triggered it in envAmpPromptOffset. A second prompt may already follow
// that line, so the plugin's offset, not the last prompt, keeps the first
// turn (sageox/ox#2247). Without it, or when it does not name a prompt line,
// the recording starts at the last prompt as before.
func ampRecordingStart(projectRoot, agentID, threadURL string) (sidecar string, offset int64, ok bool) {
	// Only a named thread can identify this recording's sidecar.
	if threadURL == "" {
		return "", 0, false
	}
	sidecar, err := ampSidecar(projectRoot, agentID, threadURL)
	if err != nil {
		slog.Debug("amp sidecar not found at prime, the stop will look it up", "agent_id", agentID, "error", err)
		return "", 0, false
	}
	if offset, ok := bridgePromptOffset(sidecar); ok {
		return sidecar, offset, true
	}
	offset, err = ampPromptOffset(sidecar)
	if err != nil {
		slog.Warn("amp sidecar unreadable at prime, recording from the prime instead", "agent_id", agentID, "error", err)
		return "", 0, false
	}
	return sidecar, offset, true
}

// ampSidecar finds the ox-bridge sidecar of the thread at threadURL.
func ampSidecar(projectRoot, agentID, threadURL string) (string, error) {
	adapter, err := adapters.GetAdapter(string(agentx.AgentTypeAmp))
	if err != nil {
		return "", err
	}
	return adapter.FindSessionFile(adapters.SessionLookup{
		RepoRoot:       projectRoot,
		AgentID:        agentID,
		AgentSessionID: threadURL,
		Since:          time.Now().Add(-5 * time.Minute),
	})
}

// envAmpPromptOffset is internal: the ox-bridge plugin sets it for the prime
// it runs, to the byte offset of the first prompt line since the thread's
// last session ended. Not a setting.
const envAmpPromptOffset = "OX_AMP_PROMPT_OFFSET"

// ampPromptOffsetSuffix names the file the plugin keeps beside a thread's
// sidecar with the same offset, for primes it does not run.
const ampPromptOffsetSuffix = ".prompt-offset"

// bridgePromptOffset returns the offset the plugin named, when it is the
// start of a complete prompt line in the sidecar.
func bridgePromptOffset(sidecar string) (int64, bool) {
	v := os.Getenv(envAmpPromptOffset)
	if v == "" {
		// The model's own prime: the bridge leaves the pending start line
		// beside the sidecar, so a model prime that wins the recording lock
		// still keeps the first turn (sageox/ox#2247).
		data, err := os.ReadFile(strings.TrimSuffix(sidecar, ".jsonl") + ampPromptOffsetSuffix)
		if err != nil {
			return 0, false
		}
		v = strings.TrimSpace(string(data))
	}
	offset, err := strconv.ParseInt(v, 10, 64)
	if err != nil || offset < 0 {
		return 0, false
	}
	f, err := os.Open(sidecar)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if offset > 0 {
		// the byte before a line start ends the previous line
		prev := make([]byte, 1)
		if _, err := f.ReadAt(prev, offset-1); err != nil || prev[0] != '\n' {
			return 0, false
		}
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, false
	}
	line, err := bufio.NewReader(f).ReadBytes('\n')
	if err != nil {
		return 0, false
	}
	var entry struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "user" {
		return 0, false
	}
	return offset, true
}

// ampDeclinesForGood reports whether prime will decline to record this turn
// by the coworker's choice: recording is off or manual, or they stopped it
// and no recording is left to upload, so prime consumes the stop. A stop
// still uploading declines the turn only until it finishes.
func ampDeclinesForGood(projectRoot, agentID string) bool {
	if !config.ResolveSessionRecording(projectRoot).IsAuto() {
		return true
	}
	if !session.HasExplicitStop(projectRoot, agentID) {
		return false
	}
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	return err == nil && state == nil
}

// clearAmpPromptBoundary removes the start line the bridge left beside the
// thread's sidecar. Prime calls it once a recording of the thread is live, or
// once it declines the turn for good (ampDeclinesForGood). A live recording
// holds that turn, and a declined one must stay unrecorded, so the bridge must
// not start a later recording there: it would repeat turns already uploaded,
// or record turns the coworker kept out (sageox/ox#2247).
func clearAmpPromptBoundary(projectRoot, agentID, threadURL string) {
	sidecar, err := ampSidecar(projectRoot, agentID, threadURL)
	if err != nil {
		return
	}
	path := strings.TrimSuffix(sidecar, ".jsonl") + ampPromptOffsetSuffix
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Debug("amp prompt boundary not removed", "agent_id", agentID, "error", err)
	}
}

// ampPromptOffset returns the byte offset of the last prompt line in an
// ox-bridge sidecar, or the end of its complete lines when it holds no
// prompt. A partial last line is still being written and is never a start.
func ampPromptOffset(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	r := bufio.NewReader(f)
	var end int64
	prompt := int64(-1)
	for {
		line, err := r.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
		var entry struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &entry) == nil && entry.Type == "user" {
			prompt = end
		}
		end += int64(len(line))
	}
	if prompt < 0 {
		return end, nil
	}
	return prompt, nil
}

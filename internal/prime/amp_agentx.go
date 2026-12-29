package prime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/agentx/agents"
	// Registers upstream's Amp before the init below replaces it.
	_ "github.com/sageox/agentx/setup"
)

func init() {
	_ = agentx.DefaultRegistry.Register(&ampAgent{AmpAgent: agents.NewAmpAgent()})
}

// ampAgent is agentx's Amp plus what Amp's shell looks like on a laptop. Amp
// exports AGENT=amp and AI_AGENT=amp there, and AMP_CURRENT_THREAD_ID in an
// interactive session only: under `amp -x` nothing names the thread (Amp
// 0.0.1793592041). agentx v0.1.15 knows none of these.
type ampAgent struct {
	*agents.AmpAgent
}

var (
	_ agentx.VenueDetector        = (*ampAgent)(nil)
	_ agentx.RuntimeDetector      = (*ampAgent)(nil)
	_ agentx.LifecycleEventMapper = (*ampAgent)(nil)
)

// DetectVenue reports an orb or a laptop's Amp shell. AGENT is a venue signal,
// not a runtime one, because every process started from that shell inherits it:
// another agent run there must still win with its own marker.
func (a *ampAgent) DetectVenue(ctx context.Context, env agentx.Environment) (bool, error) {
	if ampShell(env) {
		return true, nil
	}
	return a.AmpAgent.DetectVenue(ctx, env)
}

func (a *ampAgent) Detect(ctx context.Context, env agentx.Environment) (bool, error) {
	if ampShell(env) {
		return true, nil
	}
	return a.AmpAgent.Detect(ctx, env)
}

// SessionID returns the thread's URL, the key the ox-bridge plugin's own prime
// records it by. When Amp's shell does not name the thread, it is the one whose
// sidecar shows this ox command running.
func (a *ampAgent) SessionID(env agentx.Environment) string {
	if id := a.AmpAgent.SessionID(env); id != "" || !ampShell(env) {
		return id
	}
	threadID := strings.TrimSpace(env.GetEnv("AMP_CURRENT_THREAD_ID"))
	if threadID == "" {
		threadID = ampThreadRunningOx(env)
	}
	// a thread id is one URL path segment, as agentx requires of AMP_THREAD_ID
	if threadID == "" || strings.ContainsAny(threadID, "/?# ") {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(env.GetEnv("AMP_URL")), "/")
	if base == "" {
		base = "https://ampcode.com"
	}
	return base + "/threads/" + threadID
}

func ampShell(env agentx.Environment) bool {
	return env.GetEnv("AGENT") == "amp"
}

const (
	// ox reads the sidecar moments after the plugin wrote the call. The slack
	// covers a permission prompt; an older call was left by an Amp that died.
	ampRunningCallMaxAge = 5 * time.Minute
	// The running call is the sidecar's last lines. The bound keeps a long
	// thread, whose tool results can be large, from being read whole.
	ampSidecarTailBytes = 256 << 10
)

var oxAgentCommand = regexp.MustCompile(`\box(\.exe)?\s+agent\b`)

// ampThreadRunningOx returns the thread that is running an `ox agent` command
// in this folder. The ox-bridge plugin writes a tool call to the thread's
// sidecar before Amp runs it. It returns "" unless exactly one thread matches:
// a wrong thread would mix two people's conversations.
func ampThreadRunningOx(env agentx.Environment) string {
	home, err := env.HomeDir()
	if err != nil || home == "" {
		return ""
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	dir := filepath.Join(home, ".cache", "amp", "ox-sessions")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	found := ""
	for _, e := range entries {
		threadID, ok := strings.CutSuffix(e.Name(), ".jsonl")
		if !ok {
			continue
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) > ampRunningCallMaxAge {
			continue
		}
		if !ampSidecarRunsOx(filepath.Join(dir, e.Name()), cwd) {
			continue
		}
		if found != "" {
			return ""
		}
		found = threadID
	}
	return found
}

// ampSidecarRunsOx reports whether the sidecar holds an `ox agent` call, made
// in cwd, that has no result yet.
func ampSidecarRunsOx(path, cwd string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > ampSidecarTailBytes {
		if _, err := f.Seek(-ampSidecarTailBytes, io.SeekEnd); err != nil {
			return false
		}
	}
	running := map[string]bool{}
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			break // the end, or a last line still being written
		}
		var entry struct {
			Type      string    `json:"type"`
			ToolInput string    `json:"tool_input"`
			Cwd       string    `json:"cwd"` // the workspace, where a call without a workdir runs
			CallID    string    `json:"call_id"`
			Timestamp time.Time `json:"timestamp"`
		}
		if json.Unmarshal(bytes.TrimSpace(line), &entry) != nil {
			continue // the seek can land inside a line
		}
		switch entry.Type {
		case "tool_use":
			if time.Since(entry.Timestamp) <= ampRunningCallMaxAge && runsOxIn(entry.ToolInput, entry.Cwd, cwd) {
				running[entry.CallID] = true
			}
		case "tool_result":
			delete(running, entry.CallID)
		}
	}
	return len(running) > 0
}

// runsOxIn reports whether a shell call's input runs `ox agent` in cwd. Its
// workdir is optional and resolves against the workspace.
func runsOxIn(toolInput, workspace, cwd string) bool {
	var input struct {
		Command string `json:"command"`
		Workdir string `json:"workdir"`
	}
	if json.Unmarshal([]byte(toolInput), &input) != nil || !oxAgentCommand.MatchString(input.Command) {
		return false
	}
	dir := input.Workdir
	if !filepath.IsAbs(dir) {
		if workspace == "" {
			return false
		}
		dir = filepath.Join(workspace, dir)
	}
	if dir == cwd {
		return true
	}
	// one folder can be spelled two ways (macOS's /var and /private/var)
	a, aErr := os.Stat(dir)
	b, bErr := os.Stat(cwd)
	return aErr == nil && bErr == nil && os.SameFile(a, b)
}

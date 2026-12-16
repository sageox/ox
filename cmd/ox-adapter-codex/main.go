// ox-adapter-codex is the external adapter binary for OpenAI Codex CLI sessions.
//
// Codex stores sessions as JSONL in ~/.codex/sessions/YYYY/MM/DD/.
// Entry types: session_meta, turn_context, response_item, event_msg.
// Only response_item carries conversation data.
package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

const (
	adapterName    = "codex"
	adapterDisplay = "OpenAI Codex CLI"
	adapterVersion = "0.1.0"
)

func main() {
	adapterruntime.Run(adapterConfig)
}

// adapterConfig is the one-shot/serve dispatch table for this binary. It is a
// package-level var (rather than inlined in main) so tests can drive it
// through adapterruntime.RunWithArgs the same way the real CLI dispatch
// does — exercising the actual wiring, not just the handler functions in
// isolation. See TestReadFromOffset_WiredInOneShotMode.
var adapterConfig = adapterruntime.Config{
	Info:            handleInfo,
	Detect:          handleDetect,
	InstallHooks:    handleInstallHooks,
	CheckHooks:      handleCheckHooks,
	UninstallHooks:  handleUninstallHooks,
	InstallSkills:   handleInstallSkills,
	CheckSkills:     handleCheckSkills,
	UninstallSkills: handleUninstallSkills,
	FindSession:     handleFindSession,
	Read:            handleRead,
	ReadMetadata:    handleReadMetadata,
	ReadFromOffset:  handleReadFromOffset,
	ImportSession:   handleImportSession,
	Diagnose:        handleDiagnose,
	Serve:           handleServe,
}

// handleReadFromOffset is the one-shot mode handler for read-from-offset. The
// serve-mode handler lives in serve.go (srv.OnReadFromOffset) — one-shot and
// serve mode are separate registrations. This one was missing, so every
// one-shot invocation (Codex's PostToolUse hook shells out to `ox agent
// hook`, a fresh subprocess per call) returned "read-from-offset not
// implemented" and silently dropped every turn written since the last
// persisted offset.
//
// pending is nil: a one-shot subprocess has no state to carry across a
// resume boundary from an earlier invocation (that only matters for serve
// mode's persistent pendingCallStore), so this merges within the single
// batch just read, identical to handleRead's one-shot merge.
func handleReadFromOffset(p adapterprotocol.ReadFromOffsetParams) (*adapterprotocol.ReadFromOffsetResult, error) {
	if p.SessionFile == "" {
		return nil, fmt.Errorf("--session-file is required")
	}
	entries, newOffset, err := readCodexFromOffset(p.SessionFile, p.Offset)
	if err != nil {
		return nil, err
	}
	// Leave pre-recording calls separate. The writer still needs them to
	// suppress credential results, but a later result has its own timestamp.
	start := 0
	if p.RecordingStart != "" {
		at, err := time.Parse(time.RFC3339Nano, p.RecordingStart)
		if err != nil {
			return nil, fmt.Errorf("invalid recording start: %w", err)
		}
		for i, e := range entries {
			if !parseTS(e.Timestamp).After(at) {
				start = i + 1
			}
		}
	}
	merged := append(entries[:start], mergeToolEntries(entries[start:], nil)...)
	return &adapterprotocol.ReadFromOffsetResult{Entries: merged, NewOffset: newOffset}, nil
}

func handleInfo() (*adapterprotocol.InfoResponse, error) {
	return &adapterprotocol.InfoResponse{
		ProtocolVersion: adapterprotocol.ProtocolVersion,
		Name:            adapterName,
		DisplayName:     adapterDisplay,
		Version:         adapterVersion,
		Type:            adapterprotocol.TypeSession,
		Capabilities:    adapterprotocol.CodexCapabilities,
		HookEnvValues:   []string{"codex"},
		SkillTargets: []adapterprotocol.SkillTarget{{
			Key: "agents-project", Root: ".agents/skills",
			Format: adapterprotocol.SkillFormatAgentSkillsV1, Scope: adapterprotocol.SkillScopeProject,
			LinkPolicy: adapterprotocol.SkillLinkPolicyReject,
		}},
		ServeMode: true,
	}, nil
}

func handleFindSession(p adapterprotocol.FindSessionParams) (*adapterprotocol.FindSessionResult, error) {
	sessionFile, err := findCodexSession(p.RepoRoot, p.AgentID, p.Since, p.AgentSessionID)
	if errors.Is(err, errNoTranscript) {
		return &adapterprotocol.FindSessionResult{}, nil
	} else if err != nil {
		return nil, fmt.Errorf("session not found: %w", err)
	}
	var offset int64
	if info, err := os.Stat(sessionFile); err == nil {
		offset = info.Size()
	}
	return &adapterprotocol.FindSessionResult{SessionFile: sessionFile, Offset: offset}, nil
}

func handleImportSession(p adapterprotocol.ImportSessionParams) (*adapterprotocol.ImportSessionResult, error) {
	if p.SessionID == "" {
		return nil, fmt.Errorf("--session-id is required")
	}

	sessionsDir, err := codexSessionsDir()
	if err != nil {
		return nil, err
	}

	path, err := findCodexBySessionID(sessionsDir, p.SessionID)
	if err != nil {
		return nil, fmt.Errorf("session %q not found: %w", p.SessionID, err)
	}

	entries, err := readCodexFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading session: %w", err)
	}
	merged := mergeToolEntries(entries, nil)

	meta := extractCodexMetadata(path)

	return &adapterprotocol.ImportSessionResult{
		Metadata: meta,
		Entries:  merged,
	}, nil
}

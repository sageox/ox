// ox-adapter-antigravity is the external adapter binary for Antigravity (agy)
// sessions, including Gemini 4 Neon chats running via Conductor ACP or the
// standalone Antigravity CLI / desktop app.
//
// Antigravity writes append-only JSONL transcripts to:
//
//	~/.gemini/antigravity-cli/brain/<uuid>/.system_generated/logs/transcript.jsonl
//
// and records conversation-to-workspace ownership in conversation_summaries.db.
package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

const (
	adapterName    = "antigravity"
	adapterDisplay = "Antigravity"
	adapterVersion = "0.1.0"
)

func main() {
	adapterruntime.Run(adapterConfig)
}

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
	CapturePrior:    handleCapturePrior,
	Diagnose:        handleDiagnose,
	Serve:           handleServe,
}

func handleInfo() (*adapterprotocol.InfoResponse, error) {
	return &adapterprotocol.InfoResponse{
		ProtocolVersion: adapterprotocol.ProtocolVersion,
		Name:            adapterName,
		DisplayName:     adapterDisplay,
		Version:         adapterVersion,
		Type:            adapterprotocol.TypeSession,
		Capabilities:    adapterprotocol.AntigravityCapabilities,
		HookEnvValues:   []string{"antigravity", "agy"},
		RequiredEnv: []string{
			"AGENT_ENV",
			"ANTIGRAVITY_AGENT",
			"ANTIGRAVITY_CONVERSATION_ID",
			"ANTIGRAVITY_APP_DATA_DIR",
			"ANTIGRAVITY_LS_VERSION",
		},
		SkillTargets: []adapterprotocol.SkillTarget{{
			Key:        "agents-project",
			Root:       ".agents/skills",
			Format:     adapterprotocol.SkillFormatAgentSkillsV1,
			Scope:      adapterprotocol.SkillScopeProject,
			LinkPolicy: adapterprotocol.SkillLinkPolicyReject,
		}},
		ServeMode: true,
	}, nil
}

func handleFindSession(p adapterprotocol.FindSessionParams) (*adapterprotocol.FindSessionResult, error) {
	sessionFile, err := findAntigravitySession(p.RepoRoot, p.AgentID, p.Since, p.AgentSessionID)
	if errors.Is(err, errNoTranscript) {
		return &adapterprotocol.FindSessionResult{}, nil
	} else if err != nil {
		return nil, fmt.Errorf("session not found: %w", err)
	}
	var offset int64
	if info, err := os.Stat(sessionFile); err == nil {
		offset = info.Size()
	}
	return &adapterprotocol.FindSessionResult{
		SessionFile: sessionFile,
		Offset:      offset,
	}, nil
}

func handleReadFromOffset(p adapterprotocol.ReadFromOffsetParams) (*adapterprotocol.ReadFromOffsetResult, error) {
	if p.SessionFile == "" {
		return nil, fmt.Errorf("--session-file is required")
	}
	entries, newOffset, err := readAntigravityFromOffset(p.SessionFile, p.Offset)
	if err != nil {
		return nil, err
	}
	return &adapterprotocol.ReadFromOffsetResult{
		Entries:   entries,
		NewOffset: newOffset,
	}, nil
}

func handleImportSession(p adapterprotocol.ImportSessionParams) (*adapterprotocol.ImportSessionResult, error) {
	if p.SessionID == "" {
		return nil, fmt.Errorf("--session-id is required")
	}
	path, err := findAntigravitySession(p.RepoRoot, "", "", p.SessionID)
	if err != nil {
		return nil, fmt.Errorf("session %q not found: %w", p.SessionID, err)
	}
	entries, meta, err := readAntigravityFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading session: %w", err)
	}
	return &adapterprotocol.ImportSessionResult{
		Metadata: meta,
		Entries:  entries,
	}, nil
}

func handleCapturePrior(p adapterprotocol.CapturePriorParams) (*adapterprotocol.CapturePriorResult, error) {
	sessionID := p.SessionID
	if sessionID == "" {
		sessionID = strings.TrimSpace(os.Getenv("ANTIGRAVITY_CONVERSATION_ID"))
	}
	if sessionID == "" {
		return nil, fmt.Errorf("--session-id or ANTIGRAVITY_CONVERSATION_ID is required for Antigravity capture-prior")
	}
	path, err := findAntigravitySession(p.RepoRoot, "", "", sessionID)
	if err != nil {
		return nil, fmt.Errorf("session not found: %w", err)
	}
	entries, meta, err := readAntigravityFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading session: %w", err)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no entries found in session")
	}
	return &adapterprotocol.CapturePriorResult{
		Entries:   entries,
		Metadata:  meta,
		AgentType: adapterName,
		SessionID: sessionID,
	}, nil
}

// ox-adapter-claude-code is the external adapter binary for Claude Code sessions.
//
// It implements the ox adapter protocol, handling session file discovery,
// transcript parsing, hook installation, and diagnostics for Claude Code.
// The daemon spawns this binary in serve mode for active sessions, or
// one-shot for info/detect/hooks/diagnose.
package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

const (
	adapterName    = "claude-code"
	adapterDisplay = "Claude Code"
	adapterVersion = "0.1.0"
)

func main() {
	adapterruntime.Run(adapterruntime.Config{
		Info:            handleInfo,
		Detect:          handleDetect,
		InstallHooks:    handleInstallHooks,
		CheckHooks:      handleCheckHooks,
		UninstallHooks:  handleUninstallHooks,
		Read:            handleRead,
		ReadMetadata:    handleReadMetadata,
		Diagnose:        handleDiagnose,
		InstallSkills:   handleInstallSkills,
		CheckSkills:     handleCheckSkills,
		UninstallSkills: handleUninstallSkills,
		FindSession:     handleFindSession,
		ReadFromOffset:  handleReadFromOffset,
		ImportSession:   handleImportSession,
		CapturePrior:    handleCapturePrior,
		Serve:           handleServe,
	})
}

// handleReadFromOffset is the one-shot mode handler for read-from-offset.
// The serve-mode handler lives in serve.go (srv.OnReadFromOffset). Hook
// invocations of the adapter are one-shot — a fresh subprocess per Claude
// Code PostToolUse — so they go through Config.ReadFromOffset here, not
// through the serve-mode pipeline. This wiring was missing, which caused
// issue #519: every hook returned "read-from-offset not implemented" and
// raw.jsonl stayed header-only.
func handleReadFromOffset(p adapterprotocol.ReadFromOffsetParams) (*adapterprotocol.ReadFromOffsetResult, error) {
	if p.SessionFile == "" {
		return nil, fmt.Errorf("--session-file is required")
	}
	entries, newOffset, err := readFromOffset(p.SessionFile, p.Offset)
	if err != nil {
		return nil, err
	}
	return &adapterprotocol.ReadFromOffsetResult{
		Entries:   entries,
		NewOffset: newOffset,
	}, nil
}

func handleInfo() (*adapterprotocol.InfoResponse, error) {
	return &adapterprotocol.InfoResponse{
		ProtocolVersion: adapterprotocol.ProtocolVersion,
		Name:            adapterName,
		DisplayName:     adapterDisplay,
		Version:         adapterVersion,
		Type:            adapterprotocol.TypeSession,
		Capabilities:    adapterprotocol.ClaudeCodeCapabilities,
		HookEnvValues:   []string{"claude-code"},
		SkillTargets: []adapterprotocol.SkillTarget{{
			Key: "claude-project", Root: ".claude/skills",
			Format: adapterprotocol.SkillFormatAgentSkillsV1, Scope: adapterprotocol.SkillScopeProject,
			LinkPolicy: adapterprotocol.SkillLinkPolicyReject,
		}},
		RuleTargets: []adapterprotocol.SkillTarget{{
			Key: "claude-rules", Root: ".claude/rules",
			Format: adapterprotocol.RuleFormatMarkdownV1, Scope: adapterprotocol.SkillScopeProject,
			LinkPolicy: adapterprotocol.SkillLinkPolicyReject,
		}},
		ServeMode: true,
	}, nil
}

func handleFindSession(p adapterprotocol.FindSessionParams) (*adapterprotocol.FindSessionResult, error) {
	sessionFile, offset, err := findSessionFile(p.RepoRoot, p.AgentID, p.Since, p.AgentSessionID, parseSessionSince(p.StartedAt))
	if errors.Is(err, errNoTranscript) {
		return &adapterprotocol.FindSessionResult{}, nil
	} else if err != nil {
		return nil, fmt.Errorf("session not found: %w", err)
	}
	return &adapterprotocol.FindSessionResult{
		SessionFile: sessionFile,
		Offset:      offset,
	}, nil
}

func handleImportSession(p adapterprotocol.ImportSessionParams) (*adapterprotocol.ImportSessionResult, error) {
	if p.SessionID == "" {
		return nil, fmt.Errorf("--session-id is required")
	}

	// use the existing find logic with the session ID as the native identifier
	path, _, err := findSessionFile(p.RepoRoot, "", "", p.SessionID, time.Time{})
	if err != nil {
		return nil, fmt.Errorf("session %q not found: %w", p.SessionID, err)
	}

	entries, meta, err := readSessionFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading session: %w", err)
	}

	return &adapterprotocol.ImportSessionResult{
		Metadata: meta,
		Entries:  entries,
	}, nil
}

func handleCapturePrior(p adapterprotocol.CapturePriorParams) (*adapterprotocol.CapturePriorResult, error) {
	// find the session file (direct lookup if session ID provided, else most recent)
	path, _, err := findSessionFile(p.RepoRoot, "", "", p.SessionID, time.Time{})
	if err != nil {
		return nil, fmt.Errorf("session not found: %w", err)
	}

	// taken before the read: the fence below reads the file again by path, and
	// must have judged the same file the entries came from
	before, err := claudesource.Snapshot(path)
	if err != nil {
		return nil, fmt.Errorf("reading session: %w", err)
	}
	entries, meta, err := readSessionFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading session: %w", err)
	}
	// the ownership check accepts a session that stood in the repo and later cd'd
	// into another project; that project's turns are merged into this repo's
	// recording through WriteRaw, past the raw writer's fence, so they are
	// passed over here, by the same evidence live capture uses
	entries, err = withoutOtherProjects(path, p.RepoRoot, entries)
	if err != nil {
		return nil, err
	}
	if err := sameTranscript(path, before); err != nil {
		return nil, err
	}

	if len(entries) == 0 {
		return nil, fmt.Errorf("no entries found in session")
	}

	// extract session ID from the file path if not provided
	resolvedID := p.SessionID
	if resolvedID == "" {
		base := filepath.Base(path)
		resolvedID = strings.TrimSuffix(base, ".jsonl")
	}

	return &adapterprotocol.CapturePriorResult{
		Entries:   entries,
		Metadata:  meta,
		AgentType: adapterName,
		SessionID: resolvedID,
	}, nil
}

// withoutOtherProjects drops the entries written in a record of the transcript
// at path that stood inside another project (claudesource.OtherProjectRecords).
// A title rides with the place the session last stood, so one revised during
// another project's work goes with it. Once any record is passed over, an entry
// with no record position cannot be placed, so it is dropped too. A transcript
// that cannot be judged right now is an error: history is never handed back
// unfenced.
func withoutOtherProjects(path, repoRoot string, entries []adapterprotocol.RawEntry) ([]adapterprotocol.RawEntry, error) {
	var to int64
	for _, e := range entries {
		to = max(to, e.End)
	}
	records, err := otherProjectRecords(path, repoRoot, 0, to, false)
	if err != nil {
		return nil, fmt.Errorf("check the session for another project's turns: %w", err)
	}
	if len(records) == 0 {
		return entries, nil
	}
	kept := make([]adapterprotocol.RawEntry, 0, len(entries))
	for _, e := range entries {
		if e.Start == nil || records[*e.Start] {
			continue
		}
		kept = append(kept, e)
	}
	log.Printf("capture-prior: passed over another project's turns: entries_read=%d entries_skipped=%d records_skipped=%d", len(entries), len(entries)-len(kept), len(records))
	return kept, nil
}

// otherProjectRecords is claudesource.OtherProjectRecords. It is a variable
// only so a test can rewrite the transcript while the fence reads it.
var otherProjectRecords = claudesource.OtherProjectRecords

// sameTranscript refuses a transcript rewritten or replaced since before was
// taken: the entries and the fence that filtered them would then describe two
// files, and offsets of one say nothing about the records of the other. Growth
// of the same file is Claude Code appending and leaves the read prefix alone.
func sameTranscript(path string, before os.FileInfo) error {
	after, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("recheck session: %w", err)
	}
	if !os.SameFile(before, after) || after.Size() < before.Size() ||
		(after.Size() == before.Size() && !after.ModTime().Equal(before.ModTime())) {
		return fmt.Errorf("session file changed while it was read; try again")
	}
	return nil
}

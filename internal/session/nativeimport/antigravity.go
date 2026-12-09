package nativeimport

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sageox/ox/internal/session/antigravitypaths"
)

// AntigravityDiscovery holds top-level Antigravity transcripts and how many
// child subagent threads were excluded during discovery.
type AntigravityDiscovery struct {
	Paths     []string
	Subagents int
}

// AntigravityAppDataDirs returns the Antigravity app data directories on this
// machine (honoring $ANTIGRAVITY_APP_DATA_DIR first).
func AntigravityAppDataDirs() ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil && os.Getenv("ANTIGRAVITY_APP_DATA_DIR") == "" {
		return nil, err
	}
	return antigravitypaths.AppDataDirs(home), nil
}

// DiscoverAntigravity finds regular transcript.jsonl files under each app data
// directory's brain/<uuid>/.system_generated/logs/ directory. Symlinks and
// child subagent conversations are skipped.
func DiscoverAntigravity(appDataDirs []string) (AntigravityDiscovery, error) {
	var out AntigravityDiscovery
	seenPaths := map[string]bool{}
	seenSubagents := map[string]bool{}

	for _, appDir := range appDataDirs {
		if appDir == "" {
			continue
		}
		brainDir := filepath.Join(filepath.Clean(appDir), "brain")
		entries, err := os.ReadDir(brainDir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return out, err
		}

		subagents := map[string]bool{}
		if summaries, listErr := antigravitypaths.ListSummaries(appDir); listErr == nil {
			for _, s := range summaries {
				if s.IsSubagent() {
					subagents[s.ConversationID] = true
				}
			}
		}

		for _, entry := range entries {
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			convID := entry.Name()
			if err := antigravitypaths.ValidateConversationID(convID); err != nil {
				continue
			}
			tPath, err := antigravitypaths.TranscriptPath(appDir, convID)
			if err != nil {
				continue
			}
			if err := antigravitypaths.ValidateTranscriptNoSymlink(appDir, tPath); err != nil {
				continue
			}
			info, statErr := os.Lstat(tPath)
			if statErr != nil || !info.Mode().IsRegular() {
				continue
			}
			if subagents[convID] {
				if !seenSubagents[convID] {
					seenSubagents[convID] = true
					out.Subagents++
				}
				continue
			}
			if !seenPaths[tPath] {
				seenPaths[tPath] = true
				out.Paths = append(out.Paths, tPath)
			}
		}
	}

	sort.Strings(out.Paths)
	return out, nil
}

type agyImportRecord struct {
	Type      string `json:"type"`
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
}

// InspectAntigravity reads one Antigravity transcript structurally and joins it
// with its workspace_uris metadata in conversation_summaries.db.
func InspectAntigravity(path string) (Session, error) {
	convID, ok := antigravitypaths.ConversationIDFromTranscriptPath(path)
	if !ok {
		return Session{}, fmt.Errorf("transcript path has no Antigravity conversation ID")
	}
	appDir, ok := antigravitypaths.AppDataDirFromTranscriptPath(path)
	if !ok {
		return Session{}, fmt.Errorf("cannot derive Antigravity app data directory")
	}

	s := Session{
		Agent:    AgentAntigravity,
		NativeID: convID,
		Path:     path,
	}

	cwds := cwdSet{}
	summary, found, err := antigravitypaths.LookupSummary(appDir, convID)
	if err != nil {
		return Session{}, fmt.Errorf("lookup conversation summary: %w", err)
	}
	if found {
		if summary.HasInvalidWorkspace {
			return Session{}, fmt.Errorf("conversation summary contains an unverified workspace URI")
		}
		for _, ws := range summary.WorkspacePaths {
			cwds.add(ws)
		}
		s.Internal = summary.IsSubagent()
		s.InFlight = summary.Status == antigravitypaths.StatusRunning
	}

	info, err := readRecords(path, func(lineNo int, line []byte) error {
		var rec agyImportRecord
		if json.Unmarshal(line, &rec) != nil {
			return fmt.Errorf("invalid JSON at line %d", lineNo)
		}
		s.observe(parseTimestamp(rec.CreatedAt))
		switch rec.Type {
		case "USER_INPUT":
			if strings.TrimSpace(rec.Content) != "" {
				s.Prompts++
			}
		case "PLANNER_RESPONSE":
			if strings.TrimSpace(rec.Content) != "" {
				s.Replies++
			}
		case "GENERIC", "SYSTEM_MESSAGE":
			if strings.Contains(rec.Content, "<session-context") {
				s.Markers = append(s.Markers, ParseMarkers(rec.Content)...)
			}
		}
		return nil
	})
	if err != nil {
		return Session{}, err
	}

	s.Size = info.Size()
	s.ModTime = info.ModTime()
	s.CWDs = cwds.sorted()
	if s.StartedAt.IsZero() {
		return Session{}, fmt.Errorf("transcript has no timestamps")
	}
	return s, nil
}

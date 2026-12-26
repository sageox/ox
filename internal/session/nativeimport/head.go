package nativeimport

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// headBytes bounds how far FirstCWD looks. A Codex session_meta line carries
// the coworker's instructions and runs to tens of kilobytes.
const headBytes = 1 << 20

// NativeIDFromPath is the session ID a Claude Code or Codex file is named for,
// or "" when its name holds none.
func NativeIDFromPath(path string) string {
	base := filepath.Base(path)
	if id := strings.TrimSuffix(base, ".jsonl"); IsNativeID(id) {
		return id
	}
	if match := rolloutID.FindStringSubmatch(base); match != nil {
		return match[1]
	}
	return ""
}

// FirstCWD is the working directory a Claude Code or Codex session names
// first, read from the head of its file, or "" when the head names none. It
// lets a caller skip another project's session without reading all of it.
func FirstCWD(path string) string {
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	rd := bufio.NewReader(io.LimitReader(f, headBytes))
	for {
		line, readErr := rd.ReadBytes('\n')
		var rec struct {
			SessionID string `json:"sessionId"` // Claude Code; absent from Codex
			CWD       string `json:"cwd"`       // Claude Code
			Payload   struct {
				CWD string `json:"cwd"` // Codex
			} `json:"payload"`
		}
		// A resumed or forked transcript opens with a copy of the conversation it
		// continues. Its working directory is not this session's.
		if json.Unmarshal(line, &rec) == nil && (rec.SessionID == "" || rec.SessionID == id) {
			if rec.CWD != "" {
				return rec.CWD
			}
			if rec.Payload.CWD != "" {
				return rec.Payload.CWD
			}
		}
		if readErr != nil {
			return ""
		}
	}
}

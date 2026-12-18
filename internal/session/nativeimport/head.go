package nativeimport

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
)

// headBytes bounds how far FirstCWD looks. A Codex session_meta line carries
// the coworker's instructions and runs to tens of kilobytes.
const headBytes = 1 << 20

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
	rd := bufio.NewReader(io.LimitReader(f, headBytes))
	for {
		line, readErr := rd.ReadBytes('\n')
		var rec struct {
			CWD     string `json:"cwd"` // Claude Code
			Payload struct {
				CWD string `json:"cwd"` // Codex
			} `json:"payload"`
		}
		if json.Unmarshal(line, &rec) == nil {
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

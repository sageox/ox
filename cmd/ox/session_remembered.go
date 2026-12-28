package main

import (
	"log/slog"
	"path/filepath"

	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
)

// rememberRemovedSessions notes which native sessions these recording folders
// held, before the coworker's removal of them, so that ox status does not later
// report them as never recorded, and offer to upload them.
func rememberRemovedSessions(ledgerPath string, sessionDirs ...string) {
	var natives []lfs.NativeSession
	for _, dir := range sessionDirs {
		if meta, err := lfs.ReadSessionMeta(dir); err == nil {
			natives = append(natives, meta.NativeSessions...)
		}
		// a recording not yet uploaded names them in its own header and footers
		if capture, ok := readCaptureIdentity(filepath.Join(dir, "raw.jsonl")); ok {
			natives = append(natives, capture.natives...)
		}
	}
	if err := session.RecordDroppedSessions(ledgerPath, natives); err != nil {
		// the coworker asked for the removal: go ahead, and say what it costs
		slog.Warn("could not remember a removed session; ox status may report it as unrecorded", "error", err)
	}
}

// currentLedgerPath is the Ledger ox status reads that list from, or "".
func currentLedgerPath() string {
	root, err := findProjectRoot()
	if err != nil {
		return ""
	}
	return importLedgerPath(root)
}

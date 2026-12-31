package main

import (
	"errors"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/nativeimport"
)

// rememberDeletedSessions notes, before the coworker's `session delete` or
// `session remove` of these recording folders, the sessions they held, so that
// ox status stays quiet about them and ox session import leaves them unselected
// for good. It writes the record abort writes: in the Ledger's cache, or beside
// the recordings when there is no clone or its record cannot be written.
func rememberDeletedSessions(sessionDirs ...string) {
	root, err := findProjectRoot()
	if err == nil {
		records := []string{pendingAbortRecordPath(getRepoIDOrDefault(root))}
		if ledgerPath := importLedgerPath(root); ledgerPath != "" {
			records = append([]string{abortedSessionsPath(ledgerPath)}, records...)
		}
		err = recordDeletedSessions(records, sessionDirs, time.Now().UTC())
	}
	if err != nil {
		// the coworker asked for the removal: go ahead, and say what it costs
		slog.Warn("could not remember a deleted session; ox session import may select it again", "error", err)
	}
}

// recordDeletedSessions writes what each folder names to the first record that
// takes it.
func recordDeletedSessions(recordPaths, sessionDirs []string, at time.Time) error {
	if len(sessionDirs) == 0 {
		return nil
	}
	// read every folder first: the record's lock is not held while doing so
	type recording struct {
		name, sessionID string
		natives         []abortedNative
	}
	recordings := make([]recording, len(sessionDirs))
	for i, dir := range sessionDirs {
		// its own header and footers, for one not yet uploaded
		sessionID, natives := localIdentityOfSession(dir)
		if meta, err := lfs.ReadSessionMeta(dir); err == nil {
			natives = append(natives, nativeSessionsOfMeta(meta)...)
			if id := meta.EffectiveSessionID(); id != "" {
				sessionID = id
			}
		}
		recordings[i] = recording{name: filepath.Base(dir), sessionID: sessionID, natives: natives}
	}
	var errs []error
	for _, path := range recordPaths {
		err := updateAbortRecord(path, func(record *abortedSessions) {
			for _, r := range recordings {
				entry := abortedSession{Recording: r.name, AbortedAt: at, Removed: true, Deleted: true}
				record.discard(entry, r.sessionID, r.natives, &abortRecordKeys{})
			}
		})
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// rememberPrunedSessions notes which native sessions these recording folders
// held, before `session prune` removes them, so that ox status does not later
// report them as never recorded, and ox session import does not select them.
// Pruning clears out old copies rather than disowning them, so the list forgets
// after 30 days, and a session that continues counts again.
func rememberPrunedSessions(sessionDirs ...string) {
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
	root, err := findProjectRoot()
	if err == nil {
		lists := removedListDirs(importLedgerPath(root), getRepoIDOrDefault(root))
		err = session.RecordDroppedSessions(lists[0], natives)
	}
	if err != nil {
		slog.Warn("could not remember a pruned session; ox status may report it as unrecorded", "error", err)
	}
}

// removedListDirs lists where this repo's list of removed sessions can be, the
// one that takes new entries first: the Ledger clone, and beside the recordings,
// where removals made with no clone stay, as abort records do.
func removedListDirs(ledgerPath, repoID string) []string {
	beside := paths.SessionCacheDir(repoID)
	if ledgerPath == "" {
		return []string{beside}
	}
	return []string{ledgerPath, beside}
}

// removedSessions is when ox last pruned or dropped each native session of
// this repo. The coworker's own deletes are in the abort record.
func removedSessions(ledgerPath, repoID string) map[string]time.Time {
	removed := map[string]time.Time{}
	for _, dir := range removedListDirs(ledgerPath, repoID) {
		for id, at := range session.DroppedSessions(dir) {
			if at.After(removed[id]) {
				removed[id] = at
			}
		}
	}
	return removed
}

// removedSince reports that ox removed a recording of s, and s has not
// continued since.
func removedSince(removed map[string]time.Time, s nativeimport.Session) bool {
	at, ok := removed[s.NativeID]
	return ok && !s.LastActivity.After(at.Add(time.Minute))
}

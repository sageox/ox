package session

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/sessionid"
)

// TakenByAnotherID reports whether the session in ledgerSessionDir, finished or
// still a draft, is a different one from sessionID.
func TakenByAnotherID(ledgerSessionDir, sessionID string) bool {
	meta, err := lfs.ReadSessionMeta(ledgerSessionDir)
	return err == nil && sessionID != "" && meta.SessionID != "" && meta.SessionID != sessionID
}

// LeaveTakenName renames a recording's cache folder when a different session
// already has its name in the Ledger, and returns where the recording now is.
// Folder names carry only the minute, so two sessions can share one; publishing
// refuses to overwrite, and without a new name the recording is never uploaded.
//
// Only a recording whose upload is still owed moves, or one a push already put
// in the folder named with its ID. Any other can carry an ID in its transcript
// that differs from its own page's, and moving it would publish it twice.
func LeaveTakenName(cacheDir, ledgerPath string) (string, error) {
	name := filepath.Base(cacheDir)
	sessions := filepath.Join(ledgerPath, "sessions")
	if _, err := os.Lstat(filepath.Join(sessions, name, "meta.json")); err != nil {
		return cacheDir, nil // nothing has the name: skip reading the transcript
	}
	id := PendingUploadID(cacheDir)
	if id == "" {
		id = ReadHeaderSessionID(filepath.Join(cacheDir, rawFilename))
		moved, err := lfs.ReadSessionMeta(filepath.Join(sessions, sessionid.UniqueFolderName(name, id)))
		if id == "" || err != nil || moved.SessionID != id {
			return cacheDir, nil
		}
	}
	// By name across every cache: a hold on another copy would not follow the
	// new name, and the transcript the user held back would be published.
	if IsHeld(cacheDir) || IsHeldInLedger(ledgerPath, name) || !TakenByAnotherID(filepath.Join(sessions, name), id) {
		return cacheDir, nil
	}
	if _, err := os.Lstat(recordingStatePath(cacheDir)); !errors.Is(err, fs.ErrNotExist) {
		return cacheDir, err // still recording: its writer holds this path
	}
	unique := sessionid.UniqueFolderName(name, id)
	if unique == "" {
		return cacheDir, nil
	}
	moved := filepath.Join(filepath.Dir(cacheDir), unique)
	if _, err := os.Lstat(moved); !errors.Is(err, fs.ErrNotExist) {
		return cacheDir, errors.Join(fmt.Errorf("session folder %s already exists", unique), err)
	}
	if err := os.Rename(cacheDir, moved); err != nil {
		return cacheDir, err
	}
	if HasNeedsSummaryMarker(moved) { // it names the folder the summary goes to
		if err := WriteNeedsSummaryMarker(moved, filepath.Join(moved, rawFilename), filepath.Join(sessions, unique)); err != nil {
			slog.Warn("summary marker still names the old session folder", "session", unique, "error", err)
		}
	}
	return moved, nil
}

// nameTaken reports whether a new recording at sessionPath would share its
// folder with an earlier one: a transcript still in the cache, or a session in
// the Ledger the cache belongs to.
func nameTaken(sessionPath string) bool {
	paths := []string{filepath.Join(sessionPath, rawFilename)}
	// <ledger>/.sageox/cache/sessions/<name>; elsewhere this finds nothing
	cache := filepath.Dir(filepath.Dir(sessionPath))
	if filepath.Base(cache) == "cache" && filepath.Base(filepath.Dir(cache)) == ".sageox" {
		ledger := filepath.Dir(filepath.Dir(cache))
		paths = append(paths, filepath.Join(ledger, "sessions", filepath.Base(sessionPath), "meta.json"))
	}
	for _, path := range paths {
		if _, err := os.Lstat(path); err == nil {
			return true
		}
	}
	return false
}

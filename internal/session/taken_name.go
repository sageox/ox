package session

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/sessionid"
)

// PublishedUnderAnotherID reports whether the finished session in
// ledgerSessionDir is a different one from sessionID.
func PublishedUnderAnotherID(ledgerSessionDir, sessionID string) bool {
	meta, err := lfs.ReadSessionMeta(ledgerSessionDir)
	return err == nil && sessionID != "" && !meta.IsDraft() && meta.SessionID != "" && meta.SessionID != sessionID
}

// LeaveTakenName renames a recording's cache folder when a different session
// is already published under its name, and returns where the recording now is.
// Folder names carry only the minute, so two sessions can share one; publishing
// refuses to overwrite, and without a new name the recording is never uploaded.
//
// Only a recording whose upload is still owed moves. A published one can carry
// an ID in its transcript that differs from its page's, and moving it would
// publish it twice.
func LeaveTakenName(cacheDir, ledgerPath string) (string, error) {
	id := PendingUploadID(cacheDir)
	name := filepath.Base(cacheDir)
	if id == "" || IsHeld(cacheDir) || !PublishedUnderAnotherID(filepath.Join(ledgerPath, "sessions", name), id) {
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

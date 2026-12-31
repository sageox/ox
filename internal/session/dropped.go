package session

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/lfs"
)

// Dropped sessions are native AI coworker sessions ox recorded and then removed
// on purpose: below the quality threshold, or pruned by the coworker. The list
// stays on this machine, so they are not later reported as never recorded. A
// coworker's delete is not listed here: the abort record holds it for good.

type droppedSessions struct {
	Sessions map[string]time.Time `json:"sessions"` // native session ID -> when it was dropped
}

// droppedKept is how long an entry is worth keeping.
const droppedKept = 30 * 24 * time.Hour

func droppedSessionsPath(ledgerPath string) string {
	return filepath.Join(ledgerPath, ".sageox", "cache", "dropped-sessions.json")
}

// RecordDroppedSessions notes that ox has just dropped these native sessions.
func RecordDroppedSessions(ledgerPath string, natives []lfs.NativeSession) error {
	if ledgerPath == "" || len(natives) == 0 {
		return nil
	}
	path := droppedSessionsPath(ledgerPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return updateDropped(path, func(list *droppedSessions) {
		now := time.Now().UTC()
		for _, native := range natives {
			if native.ID != "" {
				list.Sessions[native.ID] = now
			}
		}
	})
}

// DroppedSessions returns when ox dropped each native session. A missing or
// unreadable list reads as empty. An entry past its 30 days is removed from the
// file here, so the list does not outlive them when nothing more is dropped.
func DroppedSessions(ledgerPath string) map[string]time.Time {
	if ledgerPath == "" {
		return map[string]time.Time{}
	}
	path := droppedSessionsPath(ledgerPath)
	list := readDropped(path)
	if forgetExpired(&list) {
		_ = updateDropped(path, func(*droppedSessions) {}) // best effort; the answer below is right either way
	}
	return list.Sessions
}

func readDropped(path string) droppedSessions {
	var list droppedSessions
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &list)
	}
	if list.Sessions == nil {
		list.Sessions = map[string]time.Time{}
	}
	return list
}

// forgetExpired removes what is older than droppedKept and reports whether it
// removed any.
func forgetExpired(list *droppedSessions) bool {
	removed := false
	for id, at := range list.Sessions {
		if time.Since(at) > droppedKept {
			delete(list.Sessions, id)
			removed = true
		}
	}
	return removed
}

// updateDropped rereads the list under its lock, applies change, forgets what
// has expired, and writes it back.
func updateDropped(path string, change func(*droppedSessions)) error {
	return fileutil.WithFileLockTimeout(context.Background(), path, 5*time.Second, func() error {
		list := readDropped(path)
		change(&list)
		forgetExpired(&list)
		return fileutil.AtomicWriteJSON(path, list, 0o600)
	})
}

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
// on purpose: below the quality threshold, or deleted by the coworker. The list
// stays on this machine, so they are not later reported as never recorded.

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
	return fileutil.WithFileLockTimeout(context.Background(), path, 5*time.Second, func() error {
		list := droppedSessions{Sessions: DroppedSessions(ledgerPath)}
		now := time.Now().UTC()
		for id, at := range list.Sessions {
			if now.Sub(at) > droppedKept {
				delete(list.Sessions, id)
			}
		}
		for _, native := range natives {
			if native.ID != "" {
				list.Sessions[native.ID] = now
			}
		}
		return fileutil.AtomicWriteJSON(path, list, 0o600)
	})
}

// DroppedSessions returns when ox dropped each native session. A missing or
// unreadable list reads as empty.
func DroppedSessions(ledgerPath string) map[string]time.Time {
	var list droppedSessions
	if ledgerPath != "" {
		if data, err := os.ReadFile(droppedSessionsPath(ledgerPath)); err == nil {
			_ = json.Unmarshal(data, &list)
		}
	}
	if list.Sessions == nil {
		list.Sessions = map[string]time.Time{}
	}
	return list.Sessions
}

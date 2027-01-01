package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/paths"
)

// rebuildableLedgerCache names the .sageox/cache entries ox recreates from the
// Ledger itself, or that only remember what was already shown. Anything not
// listed keeps the old Ledger, so a cache added later is safe by default.
var rebuildableLedgerCache = []string{
	".anti-entropy.lock", "artifact-nudged", "brief-uses", "codedb", "github_sync",
	"plan-mode-hint", "sacred-deletion-alerted", "summary-input", "sync-state.json", "whisper",
}

// retireOldLedger deletes the Ledger clone at oldPath once newPath has replaced
// it. Cached recordings move to newPath, which uploads them from there. It
// returns why the old clone has to stay, having moved nothing, when it holds
// anything else that exists nowhere else.
func retireOldLedger(oldPath, newPath string) (keep []string, err error) {
	keep, err = gitUnrestorable(oldPath)
	// the cache is gitignored as a whole; its entries are judged one by one below
	keep = slices.DeleteFunc(keep, func(reason string) bool { return reason == "!! .sageox/cache/" })
	if err != nil {
		return keep, err
	}
	// queues kept inside .git, which git status never shows
	for _, queue := range []string{ledger.PlanPushPendingDir, ledger.PlanReviewPendingDir, ".git/sageox-murmur-outbox"} {
		if held, err := holdsFiles(filepath.Join(oldPath, queue)); err != nil {
			return keep, err
		} else if held {
			keep = append(keep, "work waiting to be sent: "+queue)
		}
	}
	// anyone who can push could have tracked a link here, and the move would
	// write wherever it points
	for _, clone := range []string{oldPath, newPath} {
		err := paths.CheckNoSymlinksBelow(clone, filepath.Join(clone, ".sageox", "cache", "sessions"))
		if errors.Is(err, paths.ErrSymlinkInCache) {
			return append(keep, err.Error()), nil
		} else if err != nil {
			return keep, err
		}
	}
	cache := filepath.Join(oldPath, ".sageox", "cache")
	entries, err := os.ReadDir(cache)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return keep, err
	}
	for _, entry := range entries {
		if entry.Name() == "sessions" || slices.Contains(rebuildableLedgerCache, entry.Name()) {
			continue
		}
		if held, err := holdsFiles(filepath.Join(cache, entry.Name())); err != nil {
			return keep, err
		} else if held {
			keep = append(keep, "local data: .sageox/cache/"+entry.Name())
		}
	}
	recordings, err := sessionCacheDirs(oldPath)
	if err != nil {
		return keep, err
	}
	newSessions := filepath.Join(newPath, ".sageox", "cache", "sessions")
	for _, dir := range recordings {
		name := filepath.Base(dir)
		if _, err := os.Lstat(filepath.Join(dir, ".recording.json")); !errors.Is(err, fs.ErrNotExist) {
			// its hooks write to this path
			keep = append(keep, "a recording that has not ended: "+name)
		} else if _, err := os.Lstat(filepath.Join(newSessions, name)); !errors.Is(err, fs.ErrNotExist) {
			keep = append(keep, "a recording the new location also has: "+name)
		}
	}
	if len(recordings) > 0 && !sameLedgerRemote(oldPath, newPath) {
		// the folder is found by the project's name, which another project may have had
		keep = append(keep, "recordings of a Ledger with a different remote")
	}
	if len(keep) > 0 {
		return keep, nil
	}

	if len(recordings) > 0 {
		if err := os.MkdirAll(newSessions, 0o755); err != nil {
			return nil, err
		}
		for _, dir := range recordings {
			if err := os.Rename(dir, filepath.Join(newSessions, filepath.Base(dir))); err != nil {
				return nil, fmt.Errorf("move recording: %w", err)
			}
		}
		slog.Info("moved recordings out of the old ledger", "from", oldPath, "to", newPath, "count", len(recordings))
	}
	// fails if a recording started here meanwhile
	if err := os.Remove(filepath.Join(cache, "sessions")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return nil, os.RemoveAll(oldPath)
}

// sameLedgerRemote reports whether both clones are of one Ledger. A remote it
// cannot read is never the same: a recording must not reach another team.
func sameLedgerRemote(a, b string) bool {
	remoteA, errA := backupGit(a, "remote", "get-url", "origin")
	remoteB, errB := backupGit(b, "remote", "get-url", "origin")
	return errA == nil && errB == nil && len(remoteA) == 1 && len(remoteB) == 1 &&
		normalizeGitURLForCompare(remoteA[0]) == normalizeGitURLForCompare(remoteB[0])
}

// holdsFiles reports whether path is, or contains, anything but directories.
func holdsFiles(path string) (bool, error) {
	files, err := backupFiles(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return len(files) > 0, err
}

// printKeptLedger tells the coworker why both copies stay.
func printKeptLedger(oldPath string, keep []string, err error) {
	slog.Warn("old ledger kept", "path", oldPath, "reasons", len(keep), "error", err)
	fmt.Println("  Keeping both copies: the old ledger holds work that exists nowhere else.")
	const shown = 5
	for _, reason := range keep[:min(len(keep), shown)] {
		fmt.Printf("    %s\n", strings.TrimSpace(reason))
	}
	if len(keep) > shown {
		fmt.Printf("    and %d more\n", len(keep)-shown)
	}
	if err != nil {
		fmt.Printf("    Could not finish: %v\n", err)
	}
	fmt.Println("  Nothing was deleted. Once that work is sent, 'ox doctor --fix' removes the old copy.")
	fmt.Println()
}

package daemon

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/paths"
)

// outboxEntry is one queued murmur read back from the outbox: its on-disk path
// and the decoded payload the daemon needs to commit it.
type outboxEntry struct {
	path    string
	payload MurmurPayload
}

// MurmurOutboxDir returns the outbox directory for a given ledger/team-context
// checkout root. It lives in the checkout's own .git directory: git never
// materializes tracked content there, so remote repository content cannot plant
// queue entries, and the CLI and daemon agree on it whatever their cache
// environment. Checkouts without a real .git directory use a pending queue in
// persistent daemon state. Do not read or migrate
// the old .sageox/cache/murmur-outbox queue inside the checkout.
func MurmurOutboxDir(targetDir string) string {
	targetDir = murmurOutboxTarget(targetDir)
	if info, err := os.Lstat(filepath.Join(targetDir, ".git")); err == nil && info.IsDir() {
		return filepath.Join(targetDir, murmurOutboxGitDir)
	}
	return murmurPendingDir(targetDir)
}

func murmurOutboxTarget(targetDir string) string {
	if abs, err := filepath.Abs(targetDir); err == nil {
		targetDir = abs
	}
	// A CLI may address the same registered workspace through a local alias.
	if real, err := filepath.EvalSymlinks(targetDir); err == nil {
		targetDir = real
	} else if parent, err := filepath.EvalSymlinks(filepath.Dir(targetDir)); err == nil {
		// Keep the cache key stable while GC has temporarily renamed the clone.
		targetDir = filepath.Join(parent, filepath.Base(targetDir))
	}
	return filepath.Clean(targetDir)
}

// murmurOutboxGitDir is checkout-relative so GC reclones can carry it over.
const murmurOutboxGitDir = ".git/sageox-murmur-outbox"

func murmurOutboxCacheDir(cleanTarget string) string {
	return murmurOutboxDirUnder(paths.DaemonCacheDir(), cleanTarget)
}

func murmurPendingDir(cleanTarget string) string {
	return murmurOutboxDirUnder(paths.PersistentStateDir(), cleanTarget)
}

func murmurOutboxDataDir(cleanTarget string) string {
	return murmurOutboxDirUnder(paths.DataDir(), cleanTarget)
}

func murmurOutboxDirUnder(dir, cleanTarget string) string {
	sum := sha256.Sum256([]byte(cleanTarget))
	return filepath.Join(dir, "murmur-outbox", fmt.Sprintf("%x", sum))
}

// murmurOutboxDirs also reads the former data and cache queues until its entries drain.
// All fallback locations may have used the absolute alias before the clone
// created the target's parent and made symlink resolution possible.
func murmurOutboxDirs(targetDir string) []string {
	dirs := []string{MurmurOutboxDir(targetDir)}
	resolved := murmurOutboxTarget(targetDir)
	absolute, err := filepath.Abs(targetDir)
	if err != nil {
		absolute = filepath.Clean(targetDir)
	}
	for _, candidate := range []string{
		murmurPendingDir(resolved), murmurPendingDir(absolute),
		murmurOutboxDataDir(resolved), murmurOutboxDataDir(absolute),
		murmurOutboxCacheDir(resolved), murmurOutboxCacheDir(absolute),
	} {
		if !slices.Contains(dirs, candidate) {
			dirs = append(dirs, candidate)
		}
	}
	return dirs
}

// WriteOutboxMurmur persists a murmur payload to the outbox so it survives a
// daemon-unavailable miss. The file is named after the murmur id (the base of
// RelPath, e.g. "<id>.json"), so re-queuing the same murmur is idempotent.
func WriteOutboxMurmur(targetDir string, p MurmurPayload) error {
	return writeOutboxMurmur(MurmurOutboxDir(targetDir), p)
}

// WritePendingOutboxMurmur keeps a note outside a checkout that is still cloning
// or being swapped. The CLI and daemon may have different cache and data
// homes even when sharing a configured Ledger.
func WritePendingOutboxMurmur(targetDir string, p MurmurPayload) error {
	return writeOutboxMurmur(murmurPendingDir(murmurOutboxTarget(targetDir)), p)
}

func writeOutboxMurmur(dir string, p MurmurPayload) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create murmur outbox dir: %w", err)
	}
	data, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal outbox murmur: %w", err)
	}
	name := filepath.Base(p.RelPath) // "<id>.json"
	if name == "" || name == "." || name == string(filepath.Separator) {
		return fmt.Errorf("invalid murmur rel_path %q", p.RelPath)
	}
	return fileutil.AtomicWriteBytes(filepath.Join(dir, name), data, 0o600)
}

// ReadOutboxMurmurs returns all queued murmurs for a target. Unreadable or
// malformed files are skipped (best-effort) rather than failing the whole drain.
func ReadOutboxMurmurs(targetDir string) ([]outboxEntry, error) {
	dirs := murmurOutboxDirs(targetDir)
	entries, err := readOutboxDir(dirs[0])
	if err != nil {
		return nil, err
	}
	// The pre-clone fallback is secondary: a damaged one must not hold back
	// the checkout's own queue.
	for _, dir := range dirs[1:] {
		found, err := readOutboxDir(dir)
		if err != nil {
			slog.Warn("skipping unreadable murmur outbox fallback", "dir", dir, "error", err)
			continue
		}
		entries = append(entries, found...)
	}
	return entries, nil
}

func readOutboxDir(dir string) ([]outboxEntry, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read murmur outbox dir: %w", err)
	}

	var entries []outboxEntry
	for _, f := range files {
		if !f.Type().IsRegular() || filepath.Ext(f.Name()) != ".json" {
			continue
		}
		full := filepath.Join(dir, f.Name())
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		var p MurmurPayload
		if err := json.Unmarshal(data, &p); err != nil {
			continue // skip malformed
		}
		entries = append(entries, outboxEntry{path: full, payload: p})
	}
	return entries, nil
}

// RemoveOutboxMurmur deletes a drained outbox file. A missing file is not an error.
func RemoveOutboxMurmur(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

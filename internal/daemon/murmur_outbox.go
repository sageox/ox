package daemon

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/gitutil"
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
	if hasCheckoutGitDir(targetDir) {
		return filepath.Join(targetDir, murmurOutboxGitDir)
	}
	return murmurPendingDir(targetDir)
}

// hasCheckoutGitDir reports whether dir has a real .git directory, the
// condition for using the checkout's own queue.
func hasCheckoutGitDir(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil && info.IsDir()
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

func murmurOutboxDirUnder(dir, cleanTarget string) string {
	sum := sha256.Sum256([]byte(cleanTarget))
	return filepath.Join(dir, "murmur-outbox", fmt.Sprintf("%x", sum))
}

// murmurOutboxDirs also reads the pending queue and the cache queue older
// releases wrote. Either may be keyed by the absolute alias, because a note
// queued before the clone created the target's parent could not resolve it.
func murmurOutboxDirs(targetDir string) []string {
	dirs := []string{MurmurOutboxDir(targetDir)}
	resolved := murmurOutboxTarget(targetDir)
	absolute, err := filepath.Abs(targetDir)
	if err != nil {
		absolute = filepath.Clean(targetDir)
	}
	for _, candidate := range []string{
		murmurPendingDir(resolved), murmurPendingDir(absolute),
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
//
// The queue goes inside .git only for a cloned checkout (a partial clone may
// be deleted and retried), and only the queue
// directory itself is created there. GC can move the checkout aside at any
// moment, and recreating its path would block the swap that installs the new
// clone. Anything that cannot use the checkout queue uses the pending queue.
func WriteOutboxMurmur(targetDir string, p MurmurPayload) error {
	target := murmurOutboxTarget(targetDir)
	if hasCheckoutGitDir(target) && gitutil.IsGitRepo(target) {
		dir := filepath.Join(target, murmurOutboxGitDir)
		if err := os.Mkdir(dir, 0o700); err == nil || errors.Is(err, fs.ErrExist) {
			if err := writeOutboxFile(dir, p); err == nil {
				return nil
			}
		}
	}
	return WritePendingOutboxMurmur(targetDir, p)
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
	return writeOutboxFile(dir, p)
}

func writeOutboxFile(dir string, p MurmurPayload) error {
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
// An unreadable queue does not hide the others: a writer that cannot use the
// checkout queue falls back to the pending queue, which must still drain. The
// error reports the first queue that could not be read.
func ReadOutboxMurmurs(targetDir string) ([]outboxEntry, error) {
	var entries []outboxEntry
	var firstErr error
	for _, dir := range murmurOutboxDirs(targetDir) {
		found, err := readOutboxDir(dir)
		if err != nil {
			slog.Warn("skipping unreadable murmur outbox", "dir", dir, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		entries = append(entries, found...)
	}
	return entries, firstErr
}

func readOutboxDir(dir string) ([]outboxEntry, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		// A file in the queue's place, or a .git that is a worktree link,
		// cannot hold queued notes.
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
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

// RemoveQueuedMurmur deletes every queued copy of murmur id for targetDir and
// reports whether it found one. The caller must hold gitutil.WithRepoLock on
// targetDir: the drain checks its entry under that lock before it writes, so a
// note removed here can never be committed afterwards.
func RemoveQueuedMurmur(targetDir, id string) (bool, error) {
	if id == "" || id != filepath.Base(id) || strings.HasPrefix(id, ".") {
		return false, fmt.Errorf("invalid murmur id %q", id)
	}
	removed := false
	var errs []error
	for _, dir := range murmurOutboxDirs(targetDir) {
		err := os.Remove(filepath.Join(dir, id+".json"))
		switch {
		case err == nil:
			removed = true
		case !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR):
			errs = append(errs, fmt.Errorf("remove queued murmur: %w", err))
		}
	}
	return removed, errors.Join(errs...)
}

// movePendingMurmursOutOfCheckout moves the notes queued inside checkoutDir's
// .git to targetDir's pending queue, for a checkout replaced without GC's
// carry-over. checkoutDir is targetDir itself, or the backup it was moved to.
// Each note is written to the pending queue before its source is removed, so
// a failure leaves at most a duplicate, which the id-named queue absorbs.
func movePendingMurmursOutOfCheckout(checkoutDir, targetDir string) error {
	src := filepath.Join(murmurOutboxTarget(checkoutDir), murmurOutboxGitDir)
	entries, err := readOutboxDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := WritePendingOutboxMurmur(targetDir, e.payload); err != nil {
			return err
		}
		if err := RemoveOutboxMurmur(e.path); err != nil {
			return err
		}
	}
	return nil
}

// RemoveOutboxMurmur deletes a drained outbox file. A missing file is not an error.
func RemoveOutboxMurmur(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

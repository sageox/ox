package ledger

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DefaultMurmurWindowHours is the default rolling sparse checkout window.
const DefaultMurmurWindowHours = 12

// MaxMurmurWindowHours is the hard cap — murmurs older than 24h are always ignored.
const MaxMurmurWindowHours = 24

// MurmurFile is the JSON schema for a murmur file stored in the ledger.
type MurmurFile struct {
	SchemaVersion string            `json:"schema_version"`           // "1"
	ID            string            `json:"id"`                       // UUIDv7
	Timestamp     time.Time         `json:"timestamp"`                // when the murmur was created
	AgentID       string            `json:"agent_id,omitempty"`       // which agent instance
	AgentType     string            `json:"agent_type,omitempty"`     // "claude-code", etc.
	PrincipalID   string            `json:"principal_id,omitempty"`   // who the agent works for
	PrincipalType string            `json:"principal_type,omitempty"` // "human", or "ai" for the AI coworker a team token acts as
	Topic         string            `json:"topic"`                    // freeform slug
	Importance    string            `json:"importance"`               // "critical", "normal", "ambient"
	Content       string            `json:"content"`                  // the spoken message
	Metadata      map[string]string `json:"metadata,omitempty"`       // optional structured context
	Tags          []string          `json:"tags,omitempty"`
	Scope         string            `json:"scope,omitempty"` // "ledger" or "team" (informational)

	// PrincipalDisplay is the AI coworker's name, set only when PrincipalType is "ai".
	PrincipalDisplay string `json:"principal_display,omitempty"`
}

// UnmarshalJSON decodes a murmur file whose metadata values need not be JSON
// strings. Every writer, ox and SageOx's server alike, writes metadata values
// as strings. This is defensive tolerance: a writer that sends a number or an
// array (an older or misbehaving one) must not make the whole file
// unreadable. A number or boolean keeps its JSON text, an array of strings
// and numbers becomes a comma-separated list (the metadata["files"]
// convention), and an object or nested array is dropped.
func (m *MurmurFile) UnmarshalJSON(data []byte) error {
	type murmurFields MurmurFile // no methods, so decoding it cannot recurse
	var decoded struct {
		murmurFields
		Metadata map[string]json.RawMessage `json:"metadata,omitempty"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*m = MurmurFile(decoded.murmurFields)
	m.Metadata = murmurMetadataStrings(decoded.Metadata)
	return nil
}

// murmurMetadataStrings converts decoded metadata values to the strings
// MurmurFile.Metadata holds. JSON null stays the empty string, as it was when
// metadata decoded straight into a string map.
func murmurMetadataStrings(raw map[string]json.RawMessage) map[string]string {
	if raw == nil {
		return nil
	}
	out := make(map[string]string, len(raw))
	for key, value := range raw {
		if text, ok := murmurMetadataScalar(value); ok {
			out[key] = text
			continue
		}
		var items []json.RawMessage
		if json.Unmarshal(value, &items) != nil {
			continue // an object: no string form a reader could rely on
		}
		var parts []string
		for _, item := range items {
			if text, ok := murmurMetadataScalar(item); ok && text != "" {
				parts = append(parts, text)
			}
		}
		out[key] = strings.Join(parts, ",")
	}
	return out
}

// murmurMetadataScalar returns the string form of a JSON string, number,
// boolean, or null value, and false for an array or object.
func murmurMetadataScalar(value json.RawMessage) (string, bool) {
	var decoded any
	if json.Unmarshal(value, &decoded) != nil {
		return "", false
	}
	switch v := decoded.(type) {
	case nil:
		return "", true
	case string:
		return v, true
	case bool, float64:
		return strings.TrimSpace(string(value)), true
	default:
		return "", false
	}
}

// MurmurDateHourDir returns the relative directory path for murmurs at a given time.
// Format: data/murmurs/YYYY-MM-DD/HH/
func MurmurDateHourDir(t time.Time) string {
	return filepath.Join("data", "murmurs", t.Format("2006-01-02"), fmt.Sprintf("%02d", t.Hour()))
}

// MurmurFilePath returns the relative path for a murmur file.
// Format: data/murmurs/YYYY-MM-DD/HH/<id>.json
func MurmurFilePath(t time.Time, id string) string {
	return filepath.Join(MurmurDateHourDir(t), id+".json")
}

// ComputeMurmurDataPaths generates sparse checkout paths for the last N hours.
// Returns paths like "data/murmurs/2026-03-22/14/" for each hour in the window.
// Correctly handles date boundary crossing (e.g., window spanning midnight).
func ComputeMurmurDataPaths(hours int) []string {
	now := time.Now().UTC()
	seen := make(map[string]bool)
	var paths []string

	for i := 0; i < hours; i++ {
		t := now.Add(-time.Duration(i) * time.Hour)
		p := MurmurDateHourDir(t) + "/"
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}

	return paths
}

// WriteMurmur writes a murmur file to the given base directory.
// Creates the hourly partition directory if needed. Returns the relative path
// of the written file within baseDir.
func WriteMurmur(baseDir string, m MurmurFile) (string, error) {
	if m.SchemaVersion == "" {
		m.SchemaVersion = "1"
	}

	relPath := MurmurFilePath(m.Timestamp, m.ID)

	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal murmur: %w", err)
	}

	if err := WriteMurmurRaw(baseDir, relPath, data); err != nil {
		return "", err
	}

	return relPath, nil
}

// WriteMurmurRaw writes pre-serialized murmur JSON to the given relative path within baseDir.
// Used by the daemon when the CLI delegates file I/O via IPC rather than writing to disk itself.
// Rejects symlinks, including links to other files inside the workspace (e.g. .git/config).
func WriteMurmurRaw(baseDir, relPath string, data []byte) error {
	if !filepath.IsLocal(relPath) {
		return fmt.Errorf("murmur path must be relative and within the workspace")
	}
	relPath = filepath.Clean(relPath)
	if !strings.HasPrefix(filepath.ToSlash(relPath), "data/murmurs/") {
		return fmt.Errorf("murmur path must be under data/murmurs/")
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return fmt.Errorf("open murmur workspace: %w", err)
	}
	defer func() { _ = root.Close() }()

	// Pin each directory before descending. OpenRoot alone allows in-root
	// symlinks; Lstat plus SameFile verifies that the opened handle is the
	// actual directory we inspected, not a link substituted between calls.
	for _, name := range strings.Split(filepath.Dir(relPath), string(filepath.Separator)) {
		if err := root.Mkdir(name, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create murmur dir: %w", err)
		}
		info, err := root.Lstat(name)
		if err != nil {
			return fmt.Errorf("inspect murmur dir: %w", err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("murmur directory %q is not a real directory", name)
		}
		next, err := root.OpenRoot(name)
		if err != nil {
			return fmt.Errorf("open murmur dir: %w", err)
		}
		opened, err := next.Stat(".")
		if err != nil || !os.SameFile(info, opened) {
			_ = next.Close()
			return fmt.Errorf("murmur directory %q changed while opening", name)
		}
		_ = root.Close()
		root = next
	}

	name := filepath.Base(relPath)
	info, err := root.Lstat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect murmur file: %w", err)
	}
	if err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("murmur destination is not a regular file")
	}

	// Exclusive creation cannot follow a link. Rename replaces the directory
	// entry, never its target, even if a link appears after Lstat above. All
	// operations stay relative to the verified, open parent directory.
	tmpName := ".murmur-" + rand.Text()
	f, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create murmur file: %w", err)
	}
	defer func() { _ = root.Remove(tmpName) }()
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write murmur: %w", err)
	}
	if err := root.Rename(tmpName, name); err != nil {
		return fmt.Errorf("replace murmur: %w", err)
	}
	return nil
}

// MostRecentMurmurTime returns the timestamp of the most recent murmur file
// from the given agent in the current hour partition. Returns zero time if none found.
func MostRecentMurmurTime(baseDir, agentID string) time.Time {
	now := time.Now().UTC()
	dir := filepath.Join(baseDir, "data", "murmurs", now.Format("2006-01-02"), fmt.Sprintf("%02d", now.Hour()))

	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}
	}

	var latest time.Time
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var m MurmurFile
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		if m.AgentID == agentID && m.Timestamp.After(latest) {
			latest = m.Timestamp
		}
	}
	return latest
}

// ErrMurmurNotFound means no file for the murmur exists in the search window.
var ErrMurmurNotFound = errors.New("not found")

// FindMurmur locates a murmur file by ID within the last 24 hours.
// Returns the relative path of the file, an error wrapping ErrMurmurNotFound
// when no such file exists, or the lookup error when it cannot tell. An
// unreadable hour does not stop the search: the note may be in another one.
func FindMurmur(baseDir, murmurID string) (string, error) {
	now := time.Now().UTC()
	var lookupErr error
	for i := 0; i < MaxMurmurWindowHours; i++ {
		t := now.Add(-time.Duration(i) * time.Hour)
		relPath := MurmurFilePath(t, murmurID)
		fullPath := filepath.Join(baseDir, relPath)
		_, err := os.Stat(fullPath)
		if err == nil {
			return relPath, nil
		}
		if lookupErr == nil && !errors.Is(err, fs.ErrNotExist) {
			lookupErr = fmt.Errorf("look up murmur %s: %w", murmurID, err)
		}
	}
	if lookupErr != nil {
		return "", lookupErr
	}
	return "", fmt.Errorf("murmur %s %w in the last %d hours", murmurID, ErrMurmurNotFound, MaxMurmurWindowHours)
}

// ReadMurmursInWindow reads all murmur files within the given time window.
// Skips invalid JSON files without error (best-effort).
// baseDir is the root of the ledger or team context checkout.
// windowHours is clamped to MaxMurmurWindowHours (24h) — older murmurs are always ignored.
func ReadMurmursInWindow(baseDir string, windowHours int) ([]MurmurFile, error) {
	return readMurmursInWindow(baseDir, windowHours, false)
}

// ReadMurmursInWindowStrict is the honesty-sensitive variant used when an
// unavailable cache must be distinguishable from a genuinely empty window.
// Missing hourly directories remain normal; unexpected read or JSON errors are
// returned instead of silently converted to no murmurs.
func ReadMurmursInWindowStrict(baseDir string, windowHours int) ([]MurmurFile, error) {
	return readMurmursInWindow(baseDir, windowHours, true)
}

func readMurmursInWindow(baseDir string, windowHours int, strict bool) ([]MurmurFile, error) {
	if windowHours > MaxMurmurWindowHours {
		windowHours = MaxMurmurWindowHours
	}
	now := time.Now().UTC()
	cutoff := now.Add(-time.Duration(windowHours) * time.Hour)
	var murmurs []MurmurFile
	var readErrs []error

	for i := 0; i < windowHours; i++ {
		t := now.Add(-time.Duration(i) * time.Hour)
		dir := filepath.Join(baseDir, MurmurDateHourDir(t))

		entries, err := os.ReadDir(dir)
		if err != nil {
			if strict && !errors.Is(err, os.ErrNotExist) {
				readErrs = append(readErrs, fmt.Errorf("read murmur directory %s: %w", dir, err))
			}
			// Missing hourly directories are normal in both modes; unreadable
			// directories remain fail-open in the default mode.
			continue
		}

		for _, entry := range entries {
			if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
				continue
			}

			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				if strict && !errors.Is(err, os.ErrNotExist) {
					readErrs = append(readErrs, fmt.Errorf("read murmur %s: %w", entry.Name(), err))
				}
				continue
			}

			var m MurmurFile
			if err := json.Unmarshal(data, &m); err != nil {
				if strict {
					readErrs = append(readErrs, fmt.Errorf("parse murmur %s: %w", entry.Name(), err))
				}
				continue // skip invalid JSON
			}

			// enforce hard 24h cap even if the file is within the hourly directory window
			if m.Timestamp.Before(cutoff) {
				continue
			}
			murmurs = append(murmurs, m)
		}
	}

	return murmurs, errors.Join(readErrs...)
}

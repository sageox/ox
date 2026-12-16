package adapterruntime

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// ErrUnboundSource means native discovery cannot establish source ownership.
var ErrUnboundSource = errors.New("native session source is not bound to the recording")

// ValidateSessionSource enforces the identity requirements for Gemini, Amp and Codex.
// An empty path checks discovery prerequisites; a discovered or persisted path
// must be checked again before use. Other adapters retain their own validators.
func ValidateSessionSource(adapter, path, nativeID, repoRoot string) error {
	switch adapter {
	case "codex":
		return validateCodexSource(path, repoRoot)
	case "gemini":
		// Gemini's projectHash is opaque: neither its bucket name, recency,
		// nor an Ox AgentID in conversation text proves repository ownership.
		// Until a trusted repo-to-hash mapping is available, even a matching
		// native UUID is insufficient to import this transcript.
		return fmt.Errorf("%w: Gemini repository ownership cannot be verified", ErrUnboundSource)
	case "amp":
		id := AmpThreadID(nativeID)
		if id == "" {
			return fmt.Errorf("%w: Amp requires a native thread ID", ErrUnboundSource)
		}
		if err := ValidateSessionID(id); err != nil {
			return fmt.Errorf("%w: %w", ErrUnboundSource, err)
		}
		if path != "" {
			if filepath.Base(path) != id+".jsonl" {
				return fmt.Errorf("%w: Amp sidecar does not match native thread ID", ErrUnboundSource)
			}
			resolved, err := filepath.EvalSymlinks(path)
			if errors.Is(err, fs.ErrNotExist) {
				// A removed sidecar yields no new entries; its name still binds
				// the turns captured from it before it disappeared.
				return nil
			}
			if err != nil {
				return fmt.Errorf("%w: resolve Amp sidecar: %w", ErrUnboundSource, err)
			}
			if filepath.Base(resolved) != id+".jsonl" {
				return fmt.Errorf("%w: Amp sidecar does not match native thread ID", ErrUnboundSource)
			}
		}
	}
	return nil
}

// Codex thread IDs are inherited by child shells even when they change repos.
// Only the transcript's leading session_meta binds it to the recording repo.
func validateCodexSource(path, repoRoot string) error {
	if path == "" {
		return nil // discovery has not found a transcript yet
	}
	if repoRoot == "" {
		return fmt.Errorf("%w: Codex requires a recording repository", ErrUnboundSource)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("%w: open Codex session: %w", ErrUnboundSource, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	if scanner.Scan() {
		var meta struct {
			Type    string `json:"type"`
			Payload *struct {
				CWD string `json:"cwd"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &meta); err == nil &&
			meta.Type == "session_meta" && meta.Payload != nil && codexCWDInRepository(meta.Payload.CWD, repoRoot) {
			return nil
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("%w: read Codex session metadata: %w", ErrUnboundSource, err)
	}
	return fmt.Errorf("%w: Codex session is not bound to repository %s", ErrUnboundSource, repoRoot)
}

// A subdirectory belongs to this recording only if walking its physical path
// reaches the recording root without crossing another checkout/project boundary.
// Resolve symlinks before walking so a link into another repo cannot bind it.
func codexCWDInRepository(cwd, repoRoot string) bool {
	if !filepath.IsAbs(cwd) || !filepath.IsAbs(repoRoot) {
		return false
	}
	if cwd == repoRoot {
		return true
	}
	root, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return false
	}
	dir, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return false
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	for {
		if dir == root {
			return true
		}
		for _, marker := range []string{".git", ".sageox"} {
			if _, err := os.Lstat(filepath.Join(dir, marker)); !errors.Is(err, fs.ErrNotExist) {
				return false // another checkout, or a boundary we cannot examine
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// AmpThreadID reduces AMP_THREAD_URL to the ID used to name its sidecar.
// Bare IDs pass through; callers must validate the result before using a path.
func AmpThreadID(id string) string {
	u, err := url.Parse(strings.TrimSpace(id))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return id
	}
	path := strings.TrimSuffix(u.Path, "/")
	i := strings.LastIndex(path, "/threads/")
	if i < 0 {
		return id
	}
	return path[i+len("/threads/"):]
}

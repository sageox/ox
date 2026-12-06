package adapters

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

const adapterBinaryPrefix = "ox-adapter-"

// executableFunc is a seam over os.Executable for tests -- see
// discovery_test.go, which cannot control what path the real test binary
// reports.
var executableFunc = os.Executable

// BundledAdapterDirs returns the directory (or directories, if ox is
// reached through a symlink) containing the currently-running ox binary --
// the location official installs (brew, install.sh) promise to co-locate
// every ox-adapter-* binary in. Exported so doctor checks can verify that
// promise directly, without duplicating the symlink-resolution logic.
//
// os.Executable() returns the path as invoked, WITHOUT resolving symlinks
// (see $(go env GOROOT)/src/os/executable_darwin.go, which only
// absolutizes a relative path). So a symlinked launcher -- e.g.
// /usr/local/bin/ox -> ~/go/bin/ox -- makes the unresolved dir
// /usr/local/bin, while the adapter siblings actually live in ~/go/bin
// next to the real binary. Both dirs are returned so neither placement
// silently loses every ox-adapter-* binary.
func BundledAdapterDirs() []string {
	var dirs []string

	exe, err := executableFunc()
	if err != nil {
		return dirs
	}

	unresolvedDir := filepath.Dir(exe)
	dirs = append(dirs, unresolvedDir)

	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		if resolvedDir := filepath.Dir(resolved); resolvedDir != unresolvedDir {
			dirs = append(dirs, resolvedDir)
		}
	}
	// EvalSymlinks error (e.g. broken symlink) falls back to the
	// unresolved dir already appended above -- never drop it.

	return dirs
}

// AdapterDirs returns the ordered list of directories to scan for adapter binaries.
// Priority: OX_ADAPTER_PATH (highest), bundled dir(s), user local dir.
func AdapterDirs() []string {
	var dirs []string

	// highest priority: OX_ADAPTER_PATH env var (colon-separated)
	if envPath := os.Getenv("OX_ADAPTER_PATH"); envPath != "" {
		dirs = append(dirs, filepath.SplitList(envPath)...)
	}

	// bundled: same directory (or directories) as the ox binary
	dirs = append(dirs, BundledAdapterDirs()...)

	// user local: platform-specific
	switch runtime.GOOS {
	case "darwin", "linux":
		if home, err := os.UserHomeDir(); err == nil {
			dirs = append(dirs, filepath.Join(home, ".local", "share", "ox", "adapters"))
		}
	case "windows":
		if appData := os.Getenv("LOCALAPPDATA"); appData != "" {
			dirs = append(dirs, filepath.Join(appData, "ox", "adapters"))
		}
	}

	return dirs
}

// DiscoverExternalAdapters scans known directories for ox-adapter-* binaries,
// calls info on each, and returns successfully discovered adapters.
//
// The returned adapters are not yet registered. The caller decides whether
// to register them (and whether they supersede built-in adapters).
func DiscoverExternalAdapters() []*ExternalAdapter {
	dirs := AdapterDirs()
	seen := make(map[string]bool) // track adapter names to avoid duplicates

	var adapters []*ExternalAdapter

	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			// directory doesn't exist or is unreadable — not an error
			continue
		}

		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasPrefix(name, adapterBinaryPrefix) {
				continue
			}

			// extract adapter name from binary name
			adapterName := strings.TrimPrefix(name, adapterBinaryPrefix)
			// on Windows, strip .exe suffix
			adapterName = strings.TrimSuffix(adapterName, ".exe")

			if adapterName == "" {
				continue
			}

			// skip if we already found this adapter in a higher-priority dir
			if seen[adapterName] {
				continue
			}

			binaryPath := filepath.Join(dir, name)
			ea := loadExternalAdapter(binaryPath)
			if ea == nil {
				continue
			}

			seen[adapterName] = true
			adapters = append(adapters, ea)
			slog.Debug("discovered external adapter",
				"name", ea.info.Name,
				"path", binaryPath,
				"type", ea.info.Type,
				"version", ea.info.Version,
			)
		}
	}

	return adapters
}

// loadExternalAdapter runs info on one adapter binary and returns it, or nil
// when the binary is not executable, its info fails, or its protocol is too old.
func loadExternalAdapter(binaryPath string) *ExternalAdapter {
	// exec searches PATH for a name with no directory, which a "." entry in
	// OX_ADAPTER_PATH joins to; "./" keeps it the listed file. Not made
	// absolute: Abs cleans ".." against $PWD, which a symlinked working
	// directory makes a different place from the directory listed.
	if filepath.Base(binaryPath) == binaryPath {
		binaryPath = "." + string(filepath.Separator) + binaryPath
	}
	fi, err := os.Stat(binaryPath)
	if err != nil {
		slog.Debug("adapter binary stat failed", "path", binaryPath, "error", err)
		return nil
	}
	if fi.Mode()&0111 == 0 {
		slog.Warn("adapter binary not executable", "path", binaryPath)
		return nil
	}
	ea, err := NewExternalAdapter(binaryPath)
	if err != nil {
		slog.Warn("adapter info failed", "path", binaryPath, "error", err)
		return nil
	}
	if ea.info.ProtocolVersion < adapterprotocol.ProtocolVersion {
		slog.Warn("adapter protocol version too old",
			"adapter", ea.info.Name,
			"adapter_version", ea.info.ProtocolVersion,
			"minimum", adapterprotocol.ProtocolVersion,
		)
		return nil
	}
	return ea
}

// findNamedExternalAdapter finds the adapter for name by its binary,
// ox-adapter-<name>, running info on that binary alone. Of the binaries with
// that name it takes the one discovery would: the first that loads, in
// adapter-directory order. name may be an alias; its canonical name is tried
// after it, as lookupAdapter does. It returns nil when there is no such binary
// or the one found reports another name, leaving the answer to discovery.
func findNamedExternalAdapter(name string) Adapter {
	registryMu.RLock()
	found := named[name]
	registryMu.RUnlock()
	if found != nil {
		return found
	}
	candidates := []string{name}
	if canonical := CanonicalAdapterName(name); canonical != name {
		candidates = append(candidates, canonical)
	}
	dirs := AdapterDirs()
	for _, candidate := range candidates {
		if candidate == "" {
			continue // discovery skips a binary with no adapter name
		}
		file := adapterBinaryPrefix + candidate
		for _, dir := range dirs {
			// Matched in the directory's listing, as discovery matches: a name
			// is never joined into a path, and an entry discovery cannot list
			// is skipped as it is there. An empty OX_ADAPTER_PATH entry joined
			// to a file name would name a file in the working directory.
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if entry.IsDir() || strings.TrimSuffix(entry.Name(), ".exe") != file {
					continue
				}
				ea := loadExternalAdapter(filepath.Join(dir, entry.Name()))
				if ea == nil {
					continue
				}
				if ea.Name() != candidate {
					return nil
				}
				registryMu.Lock()
				named[name] = ea
				registryMu.Unlock()
				return ea
			}
		}
	}
	return nil
}

// RegisterExternalAdapters discovers and registers external adapters.
// External adapters with the same name as a built-in adapter take priority:
// the built-in is unregistered and the external adapter replaces it.
// This allows users to override built-in parsing logic by dropping a newer
// adapter binary into a controlled directory (see ADR-006 for allowed paths).
//
// Safe to call multiple times — rediscovery is idempotent since the same
// binary produces the same adapter name.
func RegisterExternalAdapters() error {
	adapters := DiscoverExternalAdapters()

	for _, ea := range adapters {
		name := ea.Name()

		// external takes priority over built-in: the external binary is presumably
		// a newer or more capable version of the same adapter.
		registryMu.Lock()
		if _, exists := registry[name]; exists {
			slog.Info("external adapter supersedes built-in",
				"name", name,
				"path", ea.BinaryPath(),
			)
			delete(registry, name)
		}
		registry[name] = ea
		registryMu.Unlock()
	}

	return nil
}

// ListExternalAdapters returns info about all discovered external adapters
// without registering them. Useful for `ox adapter list`.
func ListExternalAdapters() []ExternalAdapterInfo {
	adapters := DiscoverExternalAdapters()
	infos := make([]ExternalAdapterInfo, len(adapters))
	for i, ea := range adapters {
		infos[i] = ExternalAdapterInfo{
			Name:            ea.info.Name,
			DisplayName:     ea.info.DisplayName,
			Version:         ea.info.Version,
			Type:            ea.info.Type,
			BinaryPath:      ea.binaryPath,
			ProtocolVersion: ea.info.ProtocolVersion,
			Capabilities:    ea.info.Capabilities,
			ServeMode:       ea.info.ServeMode,
		}
	}
	return infos
}

// ExternalAdapterInfo is a summary of a discovered external adapter.
type ExternalAdapterInfo struct {
	Name            string   `json:"name"`
	DisplayName     string   `json:"display_name"`
	Version         string   `json:"version"`
	Type            string   `json:"type"`
	BinaryPath      string   `json:"binary_path"`
	ProtocolVersion int      `json:"protocol_version"`
	Capabilities    []string `json:"capabilities"`
	ServeMode       bool     `json:"serve_mode"`
}

// String implements fmt.Stringer.
func (i ExternalAdapterInfo) String() string {
	return fmt.Sprintf("%s v%s (%s) at %s", i.Name, i.Version, i.Type, i.BinaryPath)
}

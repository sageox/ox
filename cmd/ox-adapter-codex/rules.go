package main

import (
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/internal/fileutil"
)

const (
	codexRulesDir  = "rules"
	codexRulesFile = "sageox.rules"
)

// Exact output from #2093, for comparison only. The marker alone cannot
// distinguish a stock install from a coworker's added or changed rules.
//
//go:embed sageox-v1.rules
var legacyCodexRules string

// A prompt overrides saved approvals and fails under approval_policy=never.
// An allow would grant unsandboxed execution. Leave both decisions to Codex.
// Init only stages and restores paths that still exist, so replace v1 with
// comments instead of deleting it. Fresh installs need no file.
const codexRulesContent = `# ox-managed: sageox-codex-rules v2
# SageOx retired its prompt for ox agent prime. Codex applies your normal policy.
`

// codexUserDir is the directory Codex reads user-wide hooks, config and rules
// from: CODEX_HOME when set, otherwise ~/.codex. An unknown home directory is an
// error: the path would otherwise be relative to wherever the command ran.
func codexUserDir() (string, error) {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("the home directory is unknown")
	}
	return filepath.Join(home, codexUserPath), nil
}

// resolveRulesPath is where Codex loads this scope's command rules from, and
// the directory the path must stay inside. User scope follows CODEX_HOME, which
// Codex reads when set. An unknown home directory is an error: the path would
// otherwise be relative to wherever the command ran.
func resolveRulesPath(repoRoot, scope string) (path, root string, err error) {
	if scope == "user" {
		base, err := codexUserDir()
		if err != nil {
			return "", "", err
		}
		return filepath.Join(base, codexRulesDir, codexRulesFile), base, nil
	}
	if repoRoot == "" {
		log.Println("WARN: resolveRulesPath called with empty repoRoot, falling back to cwd")
		repoRoot, _ = os.Getwd()
	}
	return filepath.Join(repoRoot, codexProjectPath, codexRulesDir, codexRulesFile), repoRoot, nil
}

// escapesScope reports whether any part of path below root is a symlink. A
// repository can point .codex/rules at the user's own rules directory, which
// would turn a project rule into a global one, or make uninstall delete a file
// outside the checkout. Nothing is read, written or removed through a link.
func escapesScope(root, path string) (bool, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true, nil
	}
	current := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil // nothing below this point exists yet
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true, nil
		}
		if current == path && !info.Mode().IsRegular() {
			return false, fmt.Errorf("not a regular file")
		}
	}
	return false, nil
}

// managedRules returns a path only for an unmodified file ox owns.
func managedRules(repoRoot, scope string) (path string, legacy bool, err error) {
	path, root, err := resolveRulesPath(repoRoot, scope)
	if err != nil {
		return "", false, err
	}
	if escaped, err := escapesScope(root, path); err != nil {
		return "", false, fmt.Errorf("checking %s: %w", path, err)
	} else if escaped {
		return "", false, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading %s: %w", path, err)
	}
	// Git can check out the same project rules with CRLF line endings.
	switch strings.ReplaceAll(string(data), "\r\n", "\n") {
	case strings.ReplaceAll(legacyCodexRules, "\r\n", "\n"):
		return path, true, nil
	case codexRulesContent:
		return path, false, nil
	default:
		return "", false, nil
	}
}

// An earlier migration is eligible for staging but needs no working-tree undo.
func installRules(repoRoot, scope string) (path string, written bool, err error) {
	path, legacy, err := managedRules(repoRoot, scope)
	if err != nil || !legacy {
		return path, false, err
	}
	perm := os.FileMode(0o644)
	if scope == "user" {
		perm = 0o600
	}
	if err := fileutil.AtomicWriteBytes(path, []byte(codexRulesContent), perm); err != nil {
		return "", false, fmt.Errorf("writing %s: %w", path, err)
	}
	return path, true, nil
}

func uninstallRules(repoRoot, scope string) (string, error) {
	path, _, err := managedRules(repoRoot, scope)
	if err != nil || path == "" {
		return path, err
	}
	if err := os.Remove(path); err != nil {
		return "", fmt.Errorf("removing %s: %w", path, err)
	}
	return path, nil
}

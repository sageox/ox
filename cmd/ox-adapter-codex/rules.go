package main

import (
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

	// codexRulesMarker is the first line of the file ox owns. Uninstall and
	// refresh touch a file of this name only when it carries the marker, so a
	// person's own rules in the same file are never overwritten or deleted.
	codexRulesMarker = "ox-managed: sageox-codex-rules v1"
)

// codexRulesContent is the command rule ox installs for Codex.
//
// Codex's default sandbox blocks writes outside the workspace and blocks the
// network, and ox writes to ~/.local/share/sageox and .sageox/agent_instances.
// So recording worked on some runs and failed on others. A command that matches
// an "allow" rule runs outside the sandbox without a prompt, which is what these
// few ox commands need.
//
// Rules match whole words from the front of the command. `ox agent <id> ...`
// carries a per-session id as its third word, which a rule cannot wildcard, and
// the `ox agent` prefix would also approve `session delete` and `abort`. So only
// id-free commands are allowed; the rest stay on Codex's normal approval.
//
// The match and not_match lists are checked by Codex when it loads the file, so
// a prefix that stops matching shows up as a load error, not as a silent gap.
const codexRulesContent = "# " + codexRulesMarker + `
# Written by ox (ox init, ox integrate install --codex). ox replaces this file
# when it refreshes the Codex integration and removes it on uninstall; put your
# own rules in another file in this directory.
#
# Why: Codex's default sandbox blocks the writes ox makes to
# ~/.local/share/sageox and .sageox/agent_instances, so priming worked on some
# runs and failed on others. A command that matches an allow rule runs outside
# the sandbox without a prompt. These rules allow only commands that take no
# session id and cannot delete or upload anything (deleting a murmur still asks).
#
# Commands that carry a session id ("ox agent <id> session stop") are left on
# Codex's normal approval: a rule cannot wildcard the id, and the same prefix
# would also approve "session delete". Test with:
#   codex execpolicy check --rules <this file> -- ox agent prime

prefix_rule(
    pattern = ["ox", "agent", "prime"],
    decision = "allow",
    justification = "SageOx: load team context and register this session",
    match = [
        "ox agent prime",
        "ox agent prime --idempotent",
    ],
    not_match = [
        "ox agent Oxa7b3 session stop",
        "ox agent Oxa7b3 session delete abc",
        "ox login",
    ],
)

prefix_rule(
    pattern = ["ox", "murmur"],
    decision = "allow",
    justification = "SageOx: tell teammates what you are working on",
    match = ["ox murmur --topic=wip editing hooks"],
    not_match = ["ox login", "ox session push-summary"],
)

# The strictest matching rule wins, so this keeps Codex's prompt for deleting a
# murmur even though the rule above allows the rest of "ox murmur".
prefix_rule(
    pattern = ["ox", "murmur", "delete"],
    decision = "prompt",
    justification = "SageOx: deleting a murmur removes it for the whole team",
    match = ["ox murmur delete mur_123"],
    not_match = ["ox murmur --topic=wip editing hooks"],
)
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
	}
	return false, nil
}

// isOxRulesFile reports whether data is a rules file ox wrote.
func isOxRulesFile(data []byte) bool {
	return strings.Contains(firstLine(string(data)), codexRulesMarker)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// installRules writes the command rules and returns their path, whether it
// wrote the file or found it current, so init stages it with the hooks. It
// returns "" when a person owns the file or a link leads out of the scope, and
// leaves both alone.
func installRules(repoRoot, scope string) (string, error) {
	path, root, err := resolveRulesPath(repoRoot, scope)
	if err != nil {
		return "", err
	}
	if escaped, err := escapesScope(root, path); err != nil {
		return "", fmt.Errorf("checking %s: %w", path, err)
	} else if escaped {
		log.Printf("WARN: %s is or sits under a symlink; not writing Codex rules", path)
		return "", nil
	}

	existing, err := os.ReadFile(path)
	switch {
	case err == nil:
		if !isOxRulesFile(existing) {
			log.Printf("WARN: %s exists and is not managed by ox; leaving it alone", path)
			return "", nil
		}
		if string(existing) == codexRulesContent {
			return path, nil
		}
	case !errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("reading %s: %w", path, err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	perm := os.FileMode(0o644)
	if scope == "user" {
		perm = 0o600
	}
	// replaced atomically: a refresh that stopped halfway must not leave a
	// truncated file that the next install rejects as not ours
	if err := fileutil.AtomicWriteBytes(path, []byte(codexRulesContent), perm); err != nil {
		return "", fmt.Errorf("writing %s: %w", path, err)
	}
	return path, nil
}

// uninstallRules removes the command rules ox wrote and returns the path when
// it did. A file of the same name without the ox marker, or one reached through
// a symlink, is left in place.
func uninstallRules(repoRoot, scope string) (string, error) {
	path, root, err := resolveRulesPath(repoRoot, scope)
	if err != nil {
		return "", err
	}
	if escaped, err := escapesScope(root, path); err != nil {
		return "", fmt.Errorf("checking %s: %w", path, err)
	} else if escaped {
		log.Printf("WARN: %s is or sits under a symlink; not removing Codex rules", path)
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("reading %s: %w", path, err)
	}
	if !isOxRulesFile(data) {
		return "", nil
	}
	if err := os.Remove(path); err != nil {
		return "", fmt.Errorf("removing %s: %w", path, err)
	}
	return path, nil
}

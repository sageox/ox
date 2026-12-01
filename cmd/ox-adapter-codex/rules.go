package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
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
// carries a per-session id as its third word, which a rule cannot wildcard, so
// the prefix is `ox agent`. That also lets `ox agent <id> session abort` run
// outside the sandbox; the sandbox never protected those files from ox itself.
//
// The match and not_match lists are checked by Codex when it loads the file, so
// a prefix that stops matching shows up as a load error, not as a silent gap.
const codexRulesContent = "# " + codexRulesMarker + `
# Written by ox (ox init, ox integrate install --codex). ox replaces this file
# when it refreshes the Codex integration and removes it on uninstall; put your
# own rules in another file in this directory.
#
# Why: Codex's default sandbox blocks the writes ox makes to
# ~/.local/share/sageox and .sageox/agent_instances, so session recording worked
# on some runs and failed on others. A command that matches an allow rule runs
# outside the sandbox without a prompt. These rules allow only the ox commands
# that record a session and share its summary.
#
# Rules match whole words from the front of the command. "ox agent <id> ..."
# has a per-session id as its third word, which a rule cannot wildcard, so the
# prefix is "ox agent". Test with:
#   codex execpolicy check --rules <this file> -- ox agent prime

prefix_rule(
    pattern = ["ox", "agent"],
    decision = "allow",
    justification = "SageOx: prime, record the session, send a heartbeat",
    match = [
        "ox agent prime",
        "ox agent Oxa7b3 session start",
        "ox agent Oxa7b3 session stop",
        "ox agent Oxa7b3 heartbeat",
    ],
    not_match = [
        "ox login",
        "ox uninstall",
        "ox session remove abc",
    ],
)

prefix_rule(
    pattern = ["ox", "murmur"],
    decision = "allow",
    justification = "SageOx: tell teammates what you are working on",
    match = ["ox murmur --topic=wip editing hooks"],
    not_match = ["ox login"],
)

prefix_rule(
    pattern = ["ox", "session", "push-summary"],
    decision = "allow",
    justification = "SageOx: upload the session summary to the Ledger",
    match = ["ox session push-summary"],
    not_match = ["ox session remove abc"],
)
`

// resolveRulesPath is where Codex loads this scope's command rules from. An
// unknown home directory is an error: the user-scope path would otherwise be
// relative to wherever the command ran.
func resolveRulesPath(repoRoot, scope string) (string, error) {
	if scope == "user" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", errors.New("the home directory is unknown")
		}
		return filepath.Join(home, codexUserPath, codexRulesDir, codexRulesFile), nil
	}
	if repoRoot == "" {
		log.Println("WARN: resolveRulesPath called with empty repoRoot, falling back to cwd")
		repoRoot, _ = os.Getwd()
	}
	return filepath.Join(repoRoot, codexProjectPath, codexRulesDir, codexRulesFile), nil
}

// isOxRulesFile reports whether data is a rules file ox wrote.
func isOxRulesFile(data []byte) bool {
	return strings.Contains(firstLine(string(data)), codexRulesMarker)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// installRules writes the command rules and returns the path when it wrote or
// confirmed them. It returns "" when a person owns the file, which it leaves
// alone.
func installRules(repoRoot, scope string) (string, error) {
	path, err := resolveRulesPath(repoRoot, scope)
	if err != nil {
		return "", err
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
	if err := os.WriteFile(path, []byte(codexRulesContent), perm); err != nil {
		return "", fmt.Errorf("writing %s: %w", path, err)
	}
	return path, nil
}

// uninstallRules removes the command rules ox wrote and reports whether it did.
// A file of the same name without the ox marker is left in place.
func uninstallRules(repoRoot, scope string) (string, error) {
	path, err := resolveRulesPath(repoRoot, scope)
	if err != nil {
		return "", err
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

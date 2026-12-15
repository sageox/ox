package main

import (
	"os"
	"path/filepath"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/codexpaths"
)

const codexHookTrustHint = "In Codex, run /hooks to review and trust the SageOx hooks you approve. With auto-recording on, start a new Codex session and look for its start time in ox session status."

// installCodexHooks delegates to the external ox-adapter-codex binary.
func installCodexHooks(user bool) error {
	return installExternalAdapterHooks("codex", user)
}

// uninstallCodexHooks delegates to the external ox-adapter-codex binary.
func uninstallCodexHooks(user bool) error {
	return uninstallExternalAdapterHooks("codex", user)
}

// hasCodexHooks delegates to the external ox-adapter-codex binary.
func hasCodexHooks(user bool) bool {
	return checkExternalAdapterHooks("codex", user)
}

// listCodexHooks returns the installation status of Codex CLI hooks.
func listCodexHooks() map[string]bool {
	return listExternalAdapterHooks("codex")
}

// codexHookLocation reports installation for this checkout. Keep this separate
// from hasCodexHooks, which uninstall uses to target a specific file.
func codexHookLocation(adapter *adapters.ExternalAdapter, gitRoot string) (string, bool) {
	if status, err := adapter.CheckHooks("", "user"); err == nil && status.Installed {
		return "user", true
	}
	if gitRoot == "" {
		return "", false
	}
	root := codexpaths.ProjectHookRoot(gitRoot)
	status, err := adapter.CheckHooks(root, "project")
	if err != nil || !status.Installed {
		if root != gitRoot {
			return "run ox integrate install --codex in the main checkout and ensure this worktree has a .codex directory, or run ox integrate install --codex --user", false
		}
		return "", false
	}
	if root == gitRoot {
		return "project", true
	}
	// Codex discovers a worktree layer before reading main's hooks.
	if info, err := os.Stat(filepath.Join(gitRoot, ".codex")); err != nil || !info.IsDir() {
		return "main checkout only, worktree missing .codex", false
	}
	return "main checkout", true
}

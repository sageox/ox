package main

import (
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
	status, err := adapter.CheckHooks("", "user")
	if err != nil {
		return "cannot inspect user hooks", false
	}
	if status.Installed {
		return "user", true
	}
	if gitRoot == "" {
		return "", false
	}
	root := codexpaths.ProjectHookRoot(gitRoot)
	status, err = adapter.CheckHooks(root, "project")
	if err != nil {
		return "cannot inspect project hooks", false
	}
	if root == gitRoot {
		if status.Installed {
			return "project", true
		}
		return "", false
	}
	// Codex discovers a worktree layer before reading main's hooks.
	layer, err := codexpaths.HasProjectLayer(gitRoot)
	if err != nil {
		return "cannot inspect worktree .codex", false
	}
	if !status.Installed {
		return "run ox integrate install --codex in the main checkout and ensure this worktree has a .codex directory, or run ox integrate install --codex --user", false
	}
	if !layer {
		return "main checkout only, worktree missing .codex", false
	}
	return "main checkout", true
}

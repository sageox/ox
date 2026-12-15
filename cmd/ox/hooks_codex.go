package main

import (
	"strings"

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

// Report installation and inspection problems independently: a broken user
// file must not hide project hooks, or vice versa. Uninstall checks one file
// at a time with hasExternalAdapterHooksToRemove instead.
func codexHookLocation(adapter *adapters.ExternalAdapter, gitRoot string) (location, warning string) {
	var installed, problems []string
	for _, scope := range []string{"user", "project"} {
		root := ""
		if scope == "project" {
			if gitRoot == "" {
				continue
			}
			root = codexpaths.ProjectHookRoot(gitRoot)
		}
		status, err := adapter.CheckHooks(root, scope)
		if err != nil {
			problems = append(problems, "cannot inspect "+scope+" hooks")
			continue
		}
		if scope == "user" || root == gitRoot {
			if status.Installed {
				installed = append(installed, scope)
			}
			continue
		}
		// Codex discovers a worktree layer before reading main's hooks.
		layer, err := codexpaths.HasProjectLayer(gitRoot)
		switch {
		case err != nil:
			problems = append(problems, "cannot inspect worktree .codex")
		case layer && status.Installed:
			installed = append(installed, "main checkout")
		case len(installed) > 0 || len(problems) > 0:
			// Only suggest project setup if user hooks are known to be absent.
			continue
		case status.Installed:
			return "", "main checkout only, worktree missing .codex"
		default:
			return "", "run ox integrate install --codex in the main checkout and ensure this worktree has a .codex directory, or run ox integrate install --codex --user"
		}
	}
	return strings.Join(installed, " and "), strings.Join(problems, ", ")
}

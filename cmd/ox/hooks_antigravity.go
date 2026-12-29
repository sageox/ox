package main

import (
	"fmt"

	"github.com/sageox/ox/internal/cli"
)

// installAntigravityHooks delegates to the external ox-adapter-antigravity
// binary, then installs ox's status line in agy's user-wide settings. A status
// line failure is a warning: the hooks are what record the session.
func installAntigravityHooks(user bool) error {
	if err := installExternalAdapterHooks("antigravity", user); err != nil {
		return err
	}
	if _, err := syncAntigravityStatusLine("", agyHooksInstalled); err != nil {
		cli.PrintWarning(fmt.Sprintf("Could not set up the ox status line in Antigravity: %v", err))
	}
	return nil
}

// uninstallAntigravityHooks delegates to the external ox-adapter-antigravity
// binary. A user-scope uninstall also removes ox's status line from agy's
// user-wide settings; a project-scope one leaves it, because other repos may
// still have ox's agy hooks.
func uninstallAntigravityHooks(user bool) error {
	if err := uninstallExternalAdapterHooks("antigravity", user); err != nil {
		return err
	}
	if user {
		if _, err := removeAntigravityStatusLine(); err != nil {
			cli.PrintWarning(fmt.Sprintf("Could not remove the ox status line from Antigravity: %v", err))
		}
	}
	return nil
}

// hasAntigravityHooks delegates to the external ox-adapter-antigravity binary.
func hasAntigravityHooks(user bool) bool {
	return checkExternalAdapterHooks("antigravity", user)
}

// listAntigravityHooks returns the installation status of Antigravity hooks.
func listAntigravityHooks() map[string]bool {
	return listExternalAdapterHooks("antigravity")
}

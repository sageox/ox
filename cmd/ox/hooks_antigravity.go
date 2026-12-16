package main

// installAntigravityHooks delegates to the external ox-adapter-antigravity binary.
func installAntigravityHooks(user bool) error {
	return installExternalAdapterHooks("antigravity", user)
}

// uninstallAntigravityHooks delegates to the external ox-adapter-antigravity binary.
func uninstallAntigravityHooks(user bool) error {
	return uninstallExternalAdapterHooks("antigravity", user)
}

// hasAntigravityHooks delegates to the external ox-adapter-antigravity binary.
func hasAntigravityHooks(user bool) bool {
	return checkExternalAdapterHooks("antigravity", user)
}

// listAntigravityHooks returns the installation status of Antigravity hooks.
func listAntigravityHooks() map[string]bool {
	return listExternalAdapterHooks("antigravity")
}

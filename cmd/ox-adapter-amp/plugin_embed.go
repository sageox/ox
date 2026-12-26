// plugin_embed.go bundles the canonical ox-bridge Amp plugin into the
// adapter binary. The plugin is installed user-globally — Amp loads it
// for every project automatically, so it doesn't pollute individual repos.
package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

//go:embed plugin/ox-bridge.ts
var oxBridgePluginSrc []byte

const bridgePluginFile = "ox-bridge.ts"

// shippedBridgePluginDigests lists the SHA-256 of every ox-bridge.ts ox has
// shipped, oldest first, ending with the embedded one. An installed file that
// matches an earlier entry is ox's own and safe to replace. Anything else is a
// coworker's edit or a newer ox's plugin, which this binary cannot tell apart,
// so install-hooks never overwrites it.
//
// Append on every change to ox-bridge.ts and never remove an entry: installs of
// a dropped version would stop being refreshed. A test enforces the last entry.
var shippedBridgePluginDigests = []string{
	"e43f61fe8a4af6234399b8279108a181e01bc990b8b625fe8268649b748188ed",
	"4b5be62fe653d34fb44614eab4df1fed3f0a2e3f875b21aa5fec9d7cb6837b1e",
	"008f37af3f64834853e126ca82072ef602d96494bb8228ad8f1d735b963aeedc",
	"7c6ad887b696b91c7fc441f07a6db27640f12ce516ae90b0731eeff58ebf5425",
	"77df0834d022922b3b4c2001825e92cee6cd33adf0111f47b0824d93ffa10a68",
	"de7b092ff25e515b93269ccf8d715be5056ba952b68de7dd17be390f7317242d",
	"52c679363723c6e1874516352a944ec250a2def77ae6d5efe3b41e8481906776",
	"0501f5b394c853c2958794437ef4b0552c00eb3c82d0d2913e29358d6953bdd2",
	"0f770c6a05b3dac5fa24757262da3cd3aacafbd29f809e532a82f25d141bacac",
}

// bridgePluginDigest hashes src with LF line endings: before .gitattributes
// pinned the plugin to LF, an ox built from a Windows checkout installed it with
// CRLF, and line endings alone are not an edit worth keeping.
func bridgePluginDigest(src []byte) string {
	sum := sha256.Sum256(bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n")))
	return hex.EncodeToString(sum[:])
}

// shippedBridgePlugin reports whether src is a plugin ox shipped, unmodified.
func shippedBridgePlugin(src []byte) bool {
	return slices.Contains(shippedBridgePluginDigests, bridgePluginDigest(src))
}

// userBridgePluginPath returns where Amp loads the bridge plugin from: the
// system plugin dir, $XDG_CONFIG_HOME/amp/plugins/ox-bridge.ts when
// XDG_CONFIG_HOME is set, else ~/.config/amp/plugins/ox-bridge.ts on every
// platform (%USERPROFILE%\.config\amp\plugins\ on Windows). See "System
// plugins" in https://ampcode.com/docs/customize/plugins.
//
// This is the only place that decides the path; install-hooks writes here
// and diagnose checks here, so the two cannot disagree.
//
// A relative XDG_CONFIG_HOME is ignored, as the XDG Base Directory spec
// requires. os.UserConfigDir is deliberately not used: it answers
// ~/Library/Application Support on macOS and %AppData% on Windows, neither of
// which Amp reads.
func userBridgePluginPath() (string, error) {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" && filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "amp", "plugins", bridgePluginFile), nil
	}
	return homeBridgePluginPath()
}

// homeBridgePluginPath returns ~/.config/amp/plugins/ox-bridge.ts regardless
// of XDG_CONFIG_HOME. Before ox honored XDG_CONFIG_HOME it always installed
// here, so diagnose uses it to find a copy Amp never loads.
//
// Returns an error rather than silently producing a cwd-relative path
// when the home directory cannot be resolved, so install-hooks won't
// drop the plugin in the wrong location. Tries os.UserHomeDir first
// (honors $HOME on unix, $USERPROFILE on windows), falls back to $HOME
// directly for environments where UserHomeDir is unhappy.
func homeBridgePluginPath() (string, error) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "amp", "plugins", bridgePluginFile), nil
	}
	if home := os.Getenv("HOME"); home != "" {
		return filepath.Join(home, ".config", "amp", "plugins", bridgePluginFile), nil
	}
	return "", fmt.Errorf("cannot determine user home directory")
}

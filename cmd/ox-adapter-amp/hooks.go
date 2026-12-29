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
	"github.com/sageox/ox/pkg/adapterprotocol"
)

// ampPrimeMarkerStart / End are the Amp-specific block markers. Each
// adapter uses a unique pair so installs/uninstalls don't collide across
// adapters that share AGENTS.md. See #527.
const ampPrimeMarkerStart = "<!-- ox:prime:amp:start -->"
const ampPrimeMarkerEnd = "<!-- ox:prime:amp:end -->"

// ampLegacyPrimeMarkerStart / End are the pre-#527 generic markers. Kept
// for backward-compat detection: check matches both; uninstall removes
// both. New installs only emit the unique markers.
const ampLegacyPrimeMarkerStart = "<!-- ox:prime:start -->"
const ampLegacyPrimeMarkerEnd = "<!-- ox:prime:end -->"

// universalPrimeMarker mirrors OxPrimeMarker in cmd/ox/prime_marker.go, which
// `ox init` and `ox agent prime` keep in AGENTS.md for every AI coworker.
const universalPrimeMarker = "<!-- ox:prime -->"

// ampPrimeBlock is the content injected into AGENTS.md for Amp CLI.
// Amp auto-loads AGENTS.md from the project root on every session.
//
// NOTE: the prime command is intentionally adapter-agnostic — no hardcoded
// AGENT_ENV=<adapter> prefix. AGENTS.md is often shared across agents, so
// any block that mis-routes AGENT_ENV poisons sessions running a different
// coding agent. Runtime detection in agentx.CurrentAgent handles agent
// identification correctly. See #527.
var ampPrimeBlock = ampPrimeMarkerStart + "\n" +
	"## SageOx Team Context\n" +
	"\n" +
	"This project uses [SageOx](https://sageox.ai) for team context. Run the following command at the start of every session to load team knowledge:\n" +
	"\n" +
	"```bash\n" +
	"ox agent prime\n" +
	"```\n" +
	"\n" +
	"This provides architectural decisions, coding conventions, and session history from your team.\n" +
	ampPrimeMarkerEnd

// ampBlockAlreadyPresent reports whether AGENTS.md already carries an Amp
// prime block under either the current or legacy marker pair. Legacy
// markers are recognized so pre-#527 installations are treated as
// "installed" and we don't stack a second block on top of them.
func ampBlockAlreadyPresent(content string) bool {
	return strings.Contains(content, ampPrimeMarkerStart) ||
		strings.Contains(content, ampLegacyPrimeMarkerStart)
}

// primeInstructionPresent reports whether AGENTS.md already tells Amp to prime.
// The universal line counts: Amp reads all of AGENTS.md, so an Amp block beside
// it only repeats the instruction, and `ox doctor --fix` removes that block
// (checkAdapterPrimeBlocks), so requiring it makes the two fight.
func primeInstructionPresent(content string) bool {
	return strings.Contains(content, universalPrimeMarker) || ampBlockAlreadyPresent(content)
}

func handleInstallHooks(p adapterprotocol.HookParams) (*adapterprotocol.InstallHooksResponse, error) {
	if p.Scope == "user" {
		return &adapterprotocol.InstallHooksResponse{
			Installed: false,
		}, fmt.Errorf("amp does not support user-level hooks (no user-level AGENTS.md)")
	}

	// Settle everything that can refuse the plugin before writing AGENTS.md: an
	// error returns no FilesWritten, so ox init would neither report nor stage
	// an edit made first.
	bridgePath, err := userBridgePluginPath()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve plugin path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(bridgePath), 0755); err != nil {
		return nil, fmt.Errorf("failed to create plugin dir: %w", err)
	}
	ours, err := mayWriteBridgePlugin(bridgePath)
	if err != nil {
		return nil, err
	}

	// Project: AGENTS.md marker block (idempotent).
	agentsPath := resolveAgentsMDPath(p.RepoRoot)
	root, err := os.OpenRoot(filepath.Dir(agentsPath))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	existing, err := root.ReadFile("AGENTS.md")
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to read AGENTS.md: %w", err)
	}
	content := string(existing)
	// only what this install wrote: ox init stages these paths, so naming an
	// untouched AGENTS.md would stage the person's own edits
	var written []string
	if !primeInstructionPresent(content) {
		var newContent string
		if content == "" {
			newContent = ampPrimeBlock + "\n"
		} else {
			newContent = strings.TrimRight(content, "\n") + "\n\n" + ampPrimeBlock + "\n"
		}
		if err := fileutil.AtomicWriteBytesInRoot(root, "AGENTS.md", []byte(newContent), 0644); err != nil {
			return nil, fmt.Errorf("failed to write AGENTS.md: %w", err)
		}
		written = append(written, agentsPath)
	}

	// User-global: ox-bridge.ts plugin. Installed once per machine
	// regardless of which project triggered install-hooks — Amp loads its
	// system plugin dir for every session, so we don't need (and
	// shouldn't) drop a plugin file into each repo. userBridgePluginPath
	// decides where that dir is.
	if ours {
		if err := fileutil.AtomicWriteBytes(bridgePath, oxBridgePluginSrc, 0644); err != nil {
			return nil, fmt.Errorf("failed to write ox-bridge plugin: %w", err)
		}
		written = append(written, bridgePath)
	} else {
		log.Printf("INFO: left unrecognized ox-bridge plugin in place path=%s", bridgePath)
	}

	return &adapterprotocol.InstallHooksResponse{
		Installed:    true,
		FilesWritten: written,
	}, nil
}

// mayWriteBridgePlugin reports whether install-hooks may write the plugin: there
// is none yet, or the one there is unmodified and shipped by ox. Every install
// route comes through here, including repairs of unrelated findings, so this is
// what keeps a coworker's edit or a newer ox's plugin from being replaced.
func mayWriteBridgePlugin(path string) (bool, error) {
	src, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to read the installed ox-bridge plugin: %w", err)
	}
	return shippedBridgePlugin(src), nil
}

func handleCheckHooks(p adapterprotocol.HookParams) (*adapterprotocol.CheckHooksResponse, error) {
	if p.Scope == "user" {
		return &adapterprotocol.CheckHooksResponse{Installed: false, Scope: p.Scope}, nil
	}

	agentsPath := resolveAgentsMDPath(p.RepoRoot)
	root, err := os.OpenRoot(filepath.Dir(agentsPath))
	if err != nil {
		return &adapterprotocol.CheckHooksResponse{Installed: false, Scope: p.Scope}, nil
	}
	defer root.Close()
	data, err := root.ReadFile("AGENTS.md")
	if err != nil {
		return &adapterprotocol.CheckHooksResponse{Installed: false, Scope: p.Scope}, nil
	}

	content := string(data)
	return &adapterprotocol.CheckHooksResponse{
		// both halves: without the plugin Amp primes but no session is recorded
		Installed: primeInstructionPresent(content) && bridgePluginInstalled(),
		Scope:     p.Scope,
		HookFiles: []string{agentsPath},
		// uninstall removes Amp's own block even where Amp is not ready
		HasOwnedHooks: ampBlockAlreadyPresent(content),
	}, nil
}

func handleUninstallHooks(p adapterprotocol.HookParams) (*adapterprotocol.UninstallHooksResponse, error) {
	if p.Scope == "user" {
		return &adapterprotocol.UninstallHooksResponse{Uninstalled: true}, nil
	}

	// Only project-scope state is touched here. The user-global bridge
	// plugin is intentionally left in place — other repos on the same
	// machine may still be using it.
	agentsPath := resolveAgentsMDPath(p.RepoRoot)
	root, err := os.OpenRoot(filepath.Dir(agentsPath))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, err := root.ReadFile("AGENTS.md")
	if err != nil {
		if os.IsNotExist(err) {
			return &adapterprotocol.UninstallHooksResponse{Uninstalled: true}, nil
		}
		return nil, fmt.Errorf("failed to read AGENTS.md: %w", err)
	}

	content := string(data)
	cleaned := removePrimeBlock(content, ampPrimeMarkerStart, ampPrimeMarkerEnd)
	cleaned = removePrimeBlock(cleaned, ampLegacyPrimeMarkerStart, ampLegacyPrimeMarkerEnd)

	if cleaned == content {
		return &adapterprotocol.UninstallHooksResponse{Uninstalled: true}, nil
	}

	if strings.TrimSpace(cleaned) == "" {
		if err := root.Remove("AGENTS.md"); err != nil {
			return nil, fmt.Errorf("failed to remove empty AGENTS.md: %w", err)
		}
	} else {
		if err := fileutil.AtomicWriteBytesInRoot(root, "AGENTS.md", []byte(cleaned), 0644); err != nil {
			return nil, fmt.Errorf("failed to write AGENTS.md: %w", err)
		}
	}

	return &adapterprotocol.UninstallHooksResponse{
		Uninstalled:   true,
		FilesModified: []string{agentsPath},
	}, nil
}

// bridgePluginInstalled reports whether the ox-bridge plugin is a file where Amp
// loads it. diagnoseBridgePlugin explains why when it is not.
func bridgePluginInstalled() bool {
	path, err := userBridgePluginPath()
	if err != nil {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func resolveAgentsMDPath(repoRoot string) string {
	if repoRoot == "" {
		log.Println("WARN: resolveAgentsMDPath called with empty repoRoot, falling back to cwd")
		repoRoot, _ = os.Getwd()
	}
	return filepath.Join(repoRoot, "AGENTS.md")
}

// removePrimeBlock strips one start...end block (inclusive) from content,
// collapsing surrounding blank lines so no orphan whitespace remains.
// Returns content unchanged if either marker is absent, or if no end
// marker appears AFTER the start marker (which would indicate an orphan
// end marker earlier in the file — hand-edits, partial pastes, merge
// accidents can all produce this; we refuse to operate rather than
// silently delete arbitrary content between an orphan end and a real
// start). CodeRabbit review on #543.
func removePrimeBlock(content, startMarker, endMarker string) string {
	startIdx := strings.Index(content, startMarker)
	if startIdx == -1 {
		return content
	}
	// search for endMarker AFTER the start marker so an orphan end marker
	// earlier in the file can't form an inverted range
	rel := strings.Index(content[startIdx+len(startMarker):], endMarker)
	if rel == -1 {
		return content
	}
	endIdx := startIdx + len(startMarker) + rel + len(endMarker)

	before := strings.TrimRight(content[:startIdx], "\n")
	after := strings.TrimLeft(content[endIdx:], "\n")

	switch {
	case before == "" && after == "":
		return ""
	case before == "":
		return after + "\n"
	case after == "":
		return before + "\n"
	default:
		return before + "\n\n" + after + "\n"
	}
}

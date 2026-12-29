package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/sageox/ox/pkg/adapterprotocol"
)

type hookState struct {
	Enabled     *bool  `toml:"enabled"`
	TrustedHash string `toml:"trusted_hash"`
}

type hookPreferences struct {
	states         map[string]hookState
	problem        string
	projectTrusted bool
	missingLayer   bool
}

// Only the user layer can persist trust. Project features can override the
// user default, but a repository must never be able to vouch for its hooks.
func readHookPreferences(userDir, repoRoot, mainRoot string) hookPreferences {
	var prefs hookPreferences
	if userDir == "" {
		return hookPreferences{problem: "Cannot locate Codex user settings."}
	}
	var hasCurrentFlag bool
	for _, scope := range []string{"user", "project"} {
		path := filepath.Join(userDir, codexConfigFile)
		if scope == "project" {
			if repoRoot == "" || !prefs.projectTrusted {
				continue
			}
			path = resolveConfigPath(repoRoot, scope)
		}
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		var cfg struct {
			Projects map[string]struct {
				TrustLevel string `toml:"trust_level"`
			}
			Features struct {
				Hooks  *bool `toml:"hooks"`
				Legacy *bool `toml:"codex_hooks"`
			}
			Hooks struct {
				State map[string]hookState
			}
		}
		if err != nil || toml.Unmarshal(data, &cfg) != nil {
			prefs.problem = "Cannot verify hook settings in " + path + "."
			return prefs
		}
		if scope == "user" {
			prefs.states = cfg.Hooks.State
			// Codex looks up the worktree first, then the shared repository.
			level := cfg.Projects[repoRoot].TrustLevel
			if level == "" {
				level = cfg.Projects[mainRoot].TrustLevel
			}
			prefs.projectTrusted = level == "trusted"
		}
		// Codex gives the current key priority over the deprecated alias.
		key, enabled := "hooks", cfg.Features.Hooks
		if enabled != nil {
			hasCurrentFlag = true
		} else if !hasCurrentFlag {
			key, enabled = "codex_hooks", cfg.Features.Legacy
		}
		if enabled != nil {
			prefs.problem = ""
			if !*enabled {
				prefs.problem = "Hooks disabled. Review features." + key + " = false in " + path + "."
			}
		}
	}
	return prefs
}

// Match codex-rs/hooks/src/engine/discovery.rs (hook_hash, 0.177.4) for
// commands emitted by this adapter. Codex hashes sorted compact JSON with
// defaults filled in, one handler per group, and no HTML escaping.
func hookHash(event string, group codexHookEntry, hook codexHook) string {
	handler := map[string]any{"async": false, "timeout": 600}
	if err := json.Unmarshal(hook.raw, &handler); err != nil {
		return ""
	}
	if event == "session_end" {
		handler["timeout"] = min(3, max(1, hook.Timeout))
	}
	identity := map[string]any{"event_name": event, "hooks": []any{handler}}
	if _, ok := group.raw["matcher"]; ok && event != "stop" && event != "user_prompt_submit" {
		identity["matcher"] = group.Matcher
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(identity); err != nil {
		return ""
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(bytes.TrimSpace(buf.Bytes())))
}

var hookEventKeys = map[string]string{
	"SessionStart": "session_start", "PreToolUse": "pre_tool_use",
	"PostToolUse": "post_tool_use", "UserPromptSubmit": "user_prompt_submit",
	"Stop": "stop", "SessionEnd": "session_end",
}

func (prefs hookPreferences) hookReadiness(path, scope string, hooks map[string][]codexHookEntry) *adapterprotocol.DiagnoseIssue {
	var findings, missing []string
	found := false
	for _, event := range codexHookEvents {
		for i, group := range hooks[event] {
			for j, hook := range group.Hooks {
				if !isOxCommand(hook.Command) {
					continue
				}
				found = true
				name := hookEventKeys[event]
				state := prefs.states[fmt.Sprintf("%s:%s:%d:%d", path, name, i, j)]
				switch {
				case state.Enabled != nil && !*state.Enabled:
					findings = append(findings, event+" disabled")
				case state.TrustedHash == "":
					missing = append(missing, event)
				case state.TrustedHash != hookHash(name, group, hook):
					findings = append(findings, event+" changed")
				}
			}
		}
	}
	if !found {
		return nil
	}
	if len(missing) > 0 {
		findings = append(findings, "No saved trust for "+strings.Join(missing, ", ")+".")
	}
	if prefs.problem != "" {
		findings = []string{prefs.problem}
	}
	if prefs.missingLayer {
		findings = append(findings, "This worktree needs a .codex directory to load the main checkout's hooks. Restore it or choose user hooks with ox integrate install --codex --user.")
	} else if scope != "user" && !prefs.projectTrusted {
		findings = append(findings, "Check that you trust this project in Codex.")
	}
	if len(findings) == 0 {
		return nil
	}
	review := "Run /hooks in Codex"
	if scope == "main checkout" {
		review += " from the main checkout"
	}
	return &adapterprotocol.DiagnoseIssue{
		Slug:     "codex:hook-readiness-" + strings.ReplaceAll(scope, " ", "-"),
		Severity: "warning",
		Title:    "Check SageOx hooks (" + scope + ")",
		Detail: path + "\n" + strings.Join(findings, "\n") +
			"\n" + review + " to review and enable the hooks you trust." +
			"\nA runner may manage trust at launch. With auto-recording on, start a new Codex session and match its start time in ox session status.",
	}
}

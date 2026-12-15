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

// Only the user layer can persist trust. Project features can override the
// user default, but a repository must never be able to vouch for its hooks.
func hookPreferences(userDir, repoRoot string) (map[string]hookState, string) {
	if userDir == "" {
		return nil, "Cannot locate Codex user settings."
	}
	var states map[string]hookState
	var disabled string
	var hasCurrentFlag bool
	for _, scope := range []string{"user", "project"} {
		path := filepath.Join(userDir, codexConfigFile)
		if scope == "project" {
			if repoRoot == "" {
				continue
			}
			path = resolveConfigPath(repoRoot, scope)
		}
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		var cfg struct {
			Features struct {
				Hooks  *bool `toml:"hooks"`
				Legacy *bool `toml:"codex_hooks"`
			}
			Hooks struct {
				State map[string]hookState
			}
		}
		if err != nil || toml.Unmarshal(data, &cfg) != nil {
			return nil, "Cannot verify hook settings in " + path + "."
		}
		if scope == "user" {
			states = cfg.Hooks.State
		}
		// Codex gives the current key priority over the deprecated alias.
		key, enabled := "hooks", cfg.Features.Hooks
		if enabled != nil {
			hasCurrentFlag = true
		} else if !hasCurrentFlag {
			key, enabled = "codex_hooks", cfg.Features.Legacy
		}
		if enabled != nil {
			disabled = ""
			if !*enabled {
				disabled = "Hooks disabled. Review features." + key + " = false in " + path + "."
			}
		}
	}
	return states, disabled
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

func hookReadiness(path, scope string, hooks map[string][]codexHookEntry, states map[string]hookState, problem string) *adapterprotocol.DiagnoseIssue {
	var blocked []string
	for _, event := range codexHookEvents {
		if problem != "" && eventHasOxHook(hooks[event]) {
			blocked = append(blocked, problem)
			break
		}
		for i, group := range hooks[event] {
			for j, hook := range group.Hooks {
				if !isOxCommand(hook.Command) {
					continue
				}
				name := hookEventKeys[event]
				state := states[fmt.Sprintf("%s:%s:%d:%d", path, name, i, j)]
				switch {
				case state.Enabled != nil && !*state.Enabled:
					blocked = append(blocked, event+" disabled")
				case state.TrustedHash == "":
					blocked = append(blocked, event+" untrusted")
				case state.TrustedHash != hookHash(name, group, hook):
					blocked = append(blocked, event+" changed")
				}
			}
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	review := "Run /hooks in Codex"
	if scope == "main checkout" {
		review += " from the main checkout"
	}
	return &adapterprotocol.DiagnoseIssue{
		Slug:     "codex:hook-readiness-" + strings.ReplaceAll(scope, " ", "-"),
		Severity: "warning",
		Title:    "Installed SageOx hooks need review (" + scope + ")",
		Detail: path + "\n" + strings.Join(blocked, ", ") +
			"\n" + review + " to review and enable only the SageOx hooks you trust." +
			"\nWith auto-recording on, start a new Codex session and check ox session status.",
	}
}

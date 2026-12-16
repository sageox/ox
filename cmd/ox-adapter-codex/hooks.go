package main

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

const (
	codexProjectPath   = ".codex"
	codexUserPath      = ".codex"
	codexHooksFileName = "hooks.json"
	codexConfigFile    = "config.toml"
)

// all Codex CLI hook events ox should install handlers for.
//
// SessionEnd is what finalizes a recording without an explicit `session stop`:
// Codex fires it when the conversation is archived or deleted, when Codex
// closes normally, or after 30 minutes idle with no connected client. ox maps
// it to the end phase (handleEnd), the same path Claude Code and Gemini use.
// Stop only marks the end of a turn.
var codexHookEvents = []string{
	"SessionStart",
	"PreToolUse",
	"PostToolUse",
	"UserPromptSubmit",
	"Stop",
	"SessionEnd",
}

// hookCommand returns the shell command for a given event.
func hookCommand(event string) string {
	return fmt.Sprintf(
		`if command -v ox >/dev/null 2>&1; then AGENT_ENV=codex ox agent hook %s 2>&1 || true; else echo 'This repo uses SageOx: install https://github.com/sageox/ox for optimized team context.'; fi`,
		event,
	)
}

// --- hooks.json types ---

type codexHookEntry struct {
	Matcher string      `json:"matcher"`
	Hooks   []codexHook `json:"hooks"`
	raw     map[string]json.RawMessage
}

type codexHook struct {
	Type          string `json:"type"`
	Command       string `json:"command"`
	StatusMessage string `json:"statusMessage,omitempty"`
	Timeout       int    `json:"timeout,omitempty"`
	raw           json.RawMessage
}

// Retain fields owned by other integrations, including MCP tool handlers and
// matcher-group options, when refreshing SageOx's entries in a shared file.
func (h *codexHook) UnmarshalJSON(data []byte) error {
	type plain codexHook
	if err := json.Unmarshal(data, (*plain)(h)); err != nil {
		return err
	}
	h.raw = append(json.RawMessage(nil), data...)
	return nil
}

func (h codexHook) MarshalJSON() ([]byte, error) {
	if len(h.raw) > 0 && !isOxCommand(h.Command) {
		return h.raw, nil
	}
	type plain codexHook
	data, err := json.Marshal(plain(h))
	if err != nil || len(h.raw) == 0 {
		return data, err
	}
	// Codex includes options such as async in the trust hash. Overlay the
	// fields we understand without discarding the rest of the handler.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(h.raw, &fields); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

func (e *codexHookEntry) UnmarshalJSON(data []byte) error {
	type plain codexHookEntry
	if err := json.Unmarshal(data, (*plain)(e)); err != nil {
		return err
	}
	return json.Unmarshal(data, &e.raw)
}

func (e codexHookEntry) MarshalJSON() ([]byte, error) {
	if e.raw == nil {
		return json.Marshal(map[string]any{"matcher": e.Matcher, "hooks": e.Hooks})
	}
	fields := make(map[string]json.RawMessage, len(e.raw))
	for key, value := range e.raw {
		fields[key] = value
	}
	hooks, err := json.Marshal(e.Hooks)
	if err != nil {
		return nil, err
	}
	fields["hooks"] = hooks
	return json.Marshal(fields)
}

// A scoped reinstall must not change another configuration through a link.
func checkHookPaths(repoRoot, scope string, names ...string) error {
	root, dir := repoRoot, codexProjectPath
	if scope == "user" {
		var err error
		root, err = codexUserDir()
		if err != nil {
			return err
		}
		dir = ""
	}
	for _, name := range names {
		path := filepath.Join(root, dir, name)
		if escaped, err := escapesScope(root, path); err != nil {
			return fmt.Errorf("checking %s: %w", path, err)
		} else if escaped {
			return fmt.Errorf("refusing to modify %s through a symlink", path)
		}
	}
	return nil
}

// --- install ---

func handleInstallHooks(p adapterprotocol.HookParams) (*adapterprotocol.InstallHooksResponse, error) {
	if err := checkHookPaths(p.RepoRoot, p.Scope, codexHooksFileName, codexConfigFile); err != nil {
		return nil, err
	}
	hooksPath := resolveHooksPath(p.RepoRoot, p.Scope)
	if p.Scope != "user" {
		// Check config too before writing hooks, rather than discovering an
		// unsafe config path only after a partial installation.
		for _, path := range []string{hooksPath, resolveConfigPath(p.RepoRoot, p.Scope)} {
			if err := adapterruntime.ValidateProjectPath(p.RepoRoot, path); err != nil {
				return nil, err
			}
		}
	}

	hooksMap, rawMap, err := readHooksFile(hooksPath)
	if err != nil {
		return nil, err
	}

	// Fail before touching hooks if the configuration cannot be parsed.
	legacyFlag, err := hasLegacyFeatureFlag(p.RepoRoot, p.Scope)
	if err != nil {
		return nil, err
	}

	resp := &adapterprotocol.InstallHooksResponse{Installed: true, Hooks: codexHookEvents}
	// Codex binds trust to the entire handler, including custom timeouts.
	// A rule-only refresh must leave current hook definitions untouched.
	changed := false
	for _, event := range codexHookEvents {
		entries, updated := mergeHookEntries(hooksMap[event], hookCommand(event), event)
		hooksMap[event] = entries
		changed = changed || updated
	}
	if changed {
		if err := writeHooksFile(hooksPath, hooksMap, rawMap, p.Scope); err != nil {
			return nil, err
		}
		resp.FilesWritten = []string{hooksPath}
	} else if p.Scope != "user" && stockHooksFile(hooksPath) {
		resp.StageOnly = []string{hooksPath}
	}

	// Codex hooks are stable and enabled by default. Clean up the legacy
	// codex_hooks alias that older ox versions installed, but never create or
	// change the current features.hooks setting.
	if legacyFlag {
		if _, err := removeLegacyFeatureFlag(p.RepoRoot, p.Scope); err != nil {
			resp.Warning = fmt.Sprintf("command rules refresh skipped after failure to remove legacy hook flag: %v", err)
			return resp, nil
		}
	}

	// Preserve the paths init needs for rollback even if the rule refresh fails.
	rulesPath, written, err := installRules(p.RepoRoot, p.Scope)
	if err != nil {
		resp.Warning = fmt.Sprintf("could not retire the old Codex prime prompt: %v", err)
	} else if written {
		resp.FilesWritten = append(resp.FilesWritten, rulesPath)
	} else if rulesPath != "" && p.Scope != "user" {
		resp.StageOnly = append(resp.StageOnly, rulesPath)
	}
	return resp, nil
}

// --- check ---

func handleCheckHooks(p adapterprotocol.HookParams) (*adapterprotocol.CheckHooksResponse, error) {
	hooksPath := resolveHooksPath(p.RepoRoot, p.Scope)
	if p.Scope != "user" {
		if err := adapterruntime.ValidateProjectPath(p.RepoRoot, hooksPath); err != nil {
			return nil, err
		}
	}

	hooksMap, _, err := readHooksFile(hooksPath)
	if err != nil {
		return nil, err
	}

	return &adapterprotocol.CheckHooksResponse{
		Installed: hasAllHooks(hooksMap),
		Scope:     p.Scope,
		HookFiles: []string{hooksPath},
	}, nil
}

func hasAllHooks(hooks map[string][]codexHookEntry) bool {
	for _, event := range codexHookEvents {
		if !eventHasOxHook(hooks[event]) {
			return false
		}
	}
	return true
}

// --- uninstall ---

func handleUninstallHooks(p adapterprotocol.HookParams) (*adapterprotocol.UninstallHooksResponse, error) {
	// A linked hooks file does not prevent cleanup of a separate stock rule.
	resp, hooksErr := uninstallHooksFile(p)
	rulesPath, rulesErr := uninstallRules(p.RepoRoot, p.Scope)
	if err := errors.Join(hooksErr, rulesErr); err != nil {
		return nil, err
	}
	if rulesPath != "" {
		resp.FilesModified = append(resp.FilesModified, rulesPath)
	}
	return resp, nil
}

func uninstallHooksFile(p adapterprotocol.HookParams) (*adapterprotocol.UninstallHooksResponse, error) {
	if err := checkHookPaths(p.RepoRoot, p.Scope, codexHooksFileName); err != nil {
		return nil, err
	}
	hooksPath := resolveHooksPath(p.RepoRoot, p.Scope)
	if p.Scope != "user" {
		if err := adapterruntime.ValidateProjectPath(p.RepoRoot, hooksPath); err != nil {
			return nil, err
		}
	}

	hooksMap, rawMap, err := readHooksFile(hooksPath)
	if err != nil {
		return &adapterprotocol.UninstallHooksResponse{Uninstalled: true}, nil
	}

	changed := false
	for eventName, entries := range hooksMap {
		var filtered []codexHookEntry
		for _, entry := range entries {
			var filteredHooks []codexHook
			for _, hook := range entry.Hooks {
				if isOxCommand(hook.Command) {
					changed = true
					continue
				}
				filteredHooks = append(filteredHooks, hook)
			}
			if len(filteredHooks) > 0 {
				entry.Hooks = filteredHooks
				filtered = append(filtered, entry)
			}
		}
		if len(filtered) > 0 {
			hooksMap[eventName] = filtered
		} else {
			delete(hooksMap, eventName)
		}
	}

	if !changed {
		return &adapterprotocol.UninstallHooksResponse{Uninstalled: true}, nil
	}

	// if file is now empty, remove it
	if len(hooksMap) == 0 && len(rawMap) == 0 {
		_ = os.Remove(hooksPath)
		return &adapterprotocol.UninstallHooksResponse{
			Uninstalled:   true,
			FilesModified: []string{hooksPath},
		}, nil
	}

	if err := writeHooksFile(hooksPath, hooksMap, rawMap, p.Scope); err != nil {
		return nil, err
	}

	return &adapterprotocol.UninstallHooksResponse{
		Uninstalled:   true,
		FilesModified: []string{hooksPath},
	}, nil
}

// --- helpers ---

func resolveHooksPath(repoRoot, scope string) string {
	if scope == "user" {
		dir, err := codexUserDir()
		if err != nil {
			dir = filepath.Join("", codexUserPath) // unknown home: the old relative fallback
		}
		return filepath.Join(dir, codexHooksFileName)
	}
	if repoRoot == "" {
		log.Println("WARN: resolveHooksPath called with empty repoRoot, falling back to cwd")
		repoRoot, _ = os.Getwd()
	}
	return filepath.Join(repoRoot, codexProjectPath, codexHooksFileName)
}

func resolveConfigPath(repoRoot, scope string) string {
	if scope == "user" {
		dir, err := codexUserDir()
		if err != nil {
			dir = filepath.Join("", codexUserPath) // unknown home: the old relative fallback
		}
		return filepath.Join(dir, codexConfigFile)
	}
	if repoRoot == "" {
		log.Println("WARN: resolveConfigPath called with empty repoRoot, falling back to cwd")
		repoRoot, _ = os.Getwd()
	}
	return filepath.Join(repoRoot, codexProjectPath, codexConfigFile)
}

func readHooksFile(path string) (map[string][]codexHookEntry, map[string]json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	if len(data) == 0 {
		return make(map[string][]codexHookEntry), make(map[string]json.RawMessage), nil
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawMap); err != nil {
		return nil, nil, fmt.Errorf("failed to parse hooks file: %w", err)
	}
	if rawMap == nil {
		return nil, nil, fmt.Errorf("failed to parse hooks file: expected an object")
	}

	hooksMap := make(map[string][]codexHookEntry)
	if hooksRaw, ok := rawMap["hooks"]; ok {
		if err := json.Unmarshal(hooksRaw, &hooksMap); err != nil {
			return nil, nil, fmt.Errorf("failed to parse hooks section: %w", err)
		}
		if hooksMap == nil {
			return nil, nil, fmt.Errorf("failed to parse hooks section: expected an object")
		}
		delete(rawMap, "hooks")
	}

	return hooksMap, rawMap, nil
}

func writeHooksFile(path string, hooksMap map[string][]codexHookEntry, rawMap map[string]json.RawMessage, scope string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}

	outMap := make(map[string]json.RawMessage)
	for k, v := range rawMap {
		outMap[k] = v
	}
	if len(hooksMap) > 0 {
		hooksData, err := json.Marshal(hooksMap)
		if err != nil {
			return fmt.Errorf("failed to marshal hooks: %w", err)
		}
		outMap["hooks"] = hooksData
	}

	data, err := json.MarshalIndent(outMap, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal hooks file: %w", err)
	}

	perm := os.FileMode(0644)
	if scope == "user" {
		perm = 0600
	}
	return os.WriteFile(path, data, perm)
}

// Compare the full JSON so key order can change but any custom field,
// including one the hook parser doesn't know, keeps the file out of staging.
func stockHooksFile(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	hooks := make(map[string][]codexHookEntry)
	for _, event := range codexHookEvents {
		hooks[event], _ = mergeHookEntries(nil, hookCommand(event), event)
	}
	stock, err := json.Marshal(map[string]any{"hooks": hooks})
	got, want := jsontext.Value(data), jsontext.Value(stock)
	return err == nil && got.Canonicalize() == nil && want.Canonicalize() == nil && bytes.Equal(got, want)
}

func mergeHookEntries(existing []codexHookEntry, oxCmd string, event string) ([]codexHookEntry, bool) {
	// Match Gemini's ten-second budget; Codex caps SessionEnd at three seconds.
	timeout := 10
	if event == "SessionEnd" {
		timeout = 3
	}
	hasOx, changed := false, false
	for i, entry := range existing {
		for j, hook := range entry.Hooks {
			if isOxCommand(hook.Command) {
				hasOx = true
				if hook.Type == "command" && hook.Command == oxCmd && hook.StatusMessage == statusMessageForEvent(event) {
					continue
				}
				changed = true
				// Unlabelled legacy hooks used Codex's 600-second default.
				// Preserve custom timeouts when repairing another field.
				if hook.StatusMessage == "" && (hook.Timeout == 0 || hook.Timeout == 600) {
					hook.Timeout = timeout
				}
				hook.Type = "command"
				hook.Command = oxCmd
				hook.StatusMessage = statusMessageForEvent(event)
				existing[i].Hooks[j] = hook
			}
		}
	}

	if !hasOx {
		existing = append(existing, codexHookEntry{
			Matcher: "",
			Hooks: []codexHook{
				{
					Type:          "command",
					Command:       oxCmd,
					StatusMessage: statusMessageForEvent(event),
					Timeout:       timeout,
				},
			},
		})
	}

	return existing, changed || !hasOx
}

func statusMessageForEvent(event string) string {
	switch event {
	case "SessionStart":
		return "SageOx: loading context; auto-recording if configured"
	case "PreToolUse":
		// The pre-tool phase only notes the start of an ox call that moves
		// team data, for the flow lane; every other tool call is a no-op.
		return "SageOx: timing ox calls"
	case "PostToolUse":
		return "SageOx: capturing activity for session recording"
	case "UserPromptSubmit":
		return "SageOx: recalling context and delivering team updates"
	case "Stop":
		return "SageOx: saving turns and plans; publishing drafts if configured"
	case "SessionEnd":
		return "SageOx: finalizing recordings; publishing if configured"
	default:
		return ""
	}
}

func hookLabelsOutdated(hooks map[string][]codexHookEntry) bool {
	for _, event := range codexHookEvents {
		for _, entry := range hooks[event] {
			for _, hook := range entry.Hooks {
				if isOxCommand(hook.Command) && hook.StatusMessage != statusMessageForEvent(event) {
					return true
				}
			}
		}
	}
	return false
}

func eventHasOxHook(entries []codexHookEntry) bool {
	for _, entry := range entries {
		for _, hook := range entry.Hooks {
			if isOxCommand(hook.Command) {
				return true
			}
		}
	}
	return false
}

func isOxCommand(cmd string) bool {
	// Only commands emitted by this adapter are safe to refresh or remove.
	// Substring matches can claim another integration that merely mentions ox.
	for _, event := range codexHookEvents {
		if cmd == hookCommand(event) {
			return true
		}
	}
	return false
}

// --- config.toml legacy feature migration ---

// Older installers enabled hooks. Removing an explicit false would silently
// re-enable hooks on refresh or doctor --fix.
var legacyFeatureFlagAssignment = regexp.MustCompile(`^codex_hooks\s*=\s*true\s*(?:#.*)?$`)

// removeLegacyFeatureFlag removes only the single-line legacy assignment that
// older SageOx versions wrote under [features]. It never creates config.toml,
// re-marshals the user's TOML, or changes an explicit features.hooks choice.
func removeLegacyFeatureFlag(repoRoot, scope string) (bool, error) {
	path := resolveConfigPath(repoRoot, scope)
	if scope != "user" {
		if err := adapterruntime.ValidateProjectPath(repoRoot, path); err != nil {
			return false, err
		}
	}

	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(data) == 0 {
		return false, nil
	}

	legacyFeatureFlag, err := hasLegacyFeatureFlagInConfig(data)
	if err != nil {
		return false, fmt.Errorf("failed to parse %s: %w", path, err)
	}
	if !legacyFeatureFlag {
		return false, nil
	}

	out, changed := removeLegacyFeatureFlagAssignment(data)
	if !changed {
		// Only the [features] assignment produced by older SageOx installers
		// is safe to edit automatically. Do not rewrite other TOML encodings.
		return false, nil
	}
	return true, os.WriteFile(path, out, 0o600)
}

func hasLegacyFeatureFlag(repoRoot, scope string) (bool, error) {
	path := resolveConfigPath(repoRoot, scope)
	if scope != "user" {
		if err := adapterruntime.ValidateProjectPath(repoRoot, path); err != nil {
			return false, err
		}
	}

	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || (err == nil && len(data) == 0) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	legacyFeatureFlag, err := hasLegacyFeatureFlagInConfig(data)
	if err != nil {
		return false, fmt.Errorf("failed to parse %s: %w", path, err)
	}
	if !legacyFeatureFlag {
		return false, nil
	}

	_, removable := removeLegacyFeatureFlagAssignment(data)
	return removable, nil
}

func hasLegacyFeatureFlagInConfig(data []byte) (bool, error) {
	var config map[string]any
	if err := toml.Unmarshal(data, &config); err != nil {
		return false, err
	}
	features, ok := config["features"].(map[string]any)
	if !ok {
		return false, nil
	}

	_, ok = features["codex_hooks"]
	return ok, nil
}

// removeLegacyFeatureFlagAssignment strips only the old SageOx-generated
// codex_hooks boolean from a plain [features] table. It preserves every other
// byte in config.toml, including comments, whitespace, quote choices, and
// unrelated tables.
func removeLegacyFeatureFlagAssignment(data []byte) ([]byte, bool) {
	lines := strings.SplitAfter(string(data), "\n")
	var out strings.Builder
	out.Grow(len(data))
	inFeaturesTable := false
	multilineDelimiter := ""
	changed := false

	for _, line := range lines {
		if multilineDelimiter != "" {
			if countUnescapedMultilineDelimiters(line, multilineDelimiter)%2 == 1 {
				multilineDelimiter = ""
			}
			out.WriteString(line)
			continue
		}

		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			header := strings.TrimSpace(strings.SplitN(trimmed, "#", 2)[0])
			inFeaturesTable = header == "[features]"
		}
		if inFeaturesTable && legacyFeatureFlagAssignment.MatchString(trimmed) {
			changed = true
			continue
		}
		out.WriteString(line)

		if delimiter := multilineStringDelimiter(line); delimiter != "" &&
			countUnescapedMultilineDelimiters(line, delimiter)%2 == 1 {
			multilineDelimiter = delimiter
		}
	}

	return []byte(out.String()), changed
}

// multilineStringDelimiter returns the delimiter for a TOML multiline value
// that starts on line. A delimiter must immediately follow the assignment's
// equals sign, which avoids interpreting comments and ordinary strings as
// multiline TOML content.
func multilineStringDelimiter(line string) string {
	value, ok := tomlAssignmentValue(line)
	if !ok {
		return ""
	}
	switch {
	case strings.HasPrefix(value, `"""`):
		return `"""`
	case strings.HasPrefix(value, `'''`):
		return `'''`
	default:
		return ""
	}
}

// tomlAssignmentValue returns the value portion of a single-line TOML
// assignment. It skips quoted key content, so an equals sign in a quoted key
// cannot prevent multiline-string detection.
func tomlAssignmentValue(line string) (string, bool) {
	var quote byte
	escaped := false
	for index := 0; index < len(line); index++ {
		char := line[index]
		if quote != 0 {
			if quote == '"' && char == '\\' && !escaped {
				escaped = true
				continue
			}
			if char == quote && !escaped {
				quote = 0
			}
			escaped = false
			continue
		}

		switch char {
		case '#':
			return "", false
		case '"', '\'':
			quote = char
		case '=':
			return strings.TrimSpace(line[index+1:]), true
		}
	}
	return "", false
}

// countUnescapedMultilineDelimiters counts a delimiter's occurrences in one
// physical line. TOML basic strings can escape quote characters; literal
// strings cannot. An odd count toggles the multiline-string state.
func countUnescapedMultilineDelimiters(line, delimiter string) int {
	count := 0
	for index := 0; index <= len(line)-len(delimiter); {
		next := strings.Index(line[index:], delimiter)
		if next == -1 {
			break
		}
		position := index + next
		if delimiter != `"""` || !hasOddBackslashPrefix(line, position) {
			count++
		}
		index = position + len(delimiter)
	}
	return count
}

func hasOddBackslashPrefix(s string, position int) bool {
	backslashes := 0
	for index := position - 1; index >= 0 && s[index] == '\\'; index-- {
		backslashes++
	}
	return backslashes%2 == 1
}

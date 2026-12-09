// hooks.go installs ox's lifecycle hooks into Antigravity's hooks.json.
//
// Antigravity hooks schema (per Antigravity Customization System docs/hooks.md):
//
//   - Project hooks: <repoRoot>/.agents/hooks.json
//   - User hooks:    ~/.gemini/config/hooks.json
//
// hooks.json maps top-level hook group names to event definitions. SageOx owns
// the single top-level key "sageox", leaving every other hook group untouched:
//
//	{
//	  "sageox": {
//	    "SessionStart":  [{"type":"command","command":"...","timeout":15}],
//	    "PreInvocation": [{"type":"command","command":"...","timeout":10}],
//	    "PostToolUse":   [{"matcher":"*","hooks":[{"type":"command","command":"...","timeout":10}]}],
//	    "Stop":          [{"type":"command","command":"...","timeout":10}]
//	  }
//	}
//
// Note the two critical Antigravity contract rules:
//  1. SessionStart, PreInvocation, and Stop use flat handler arrays, while
//     PostToolUse uses grouped {matcher, hooks} objects.
//  2. Every hook command must print a valid JSON object to stdout (empty "{}"
//     when no action is taken) and timeouts are measured in seconds.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/pkg/adapterprotocol"
)

const (
	sageoxHookKey         = "sageox"
	oxHookMarker          = "ox agent hook"
	startHookTimeoutSec   = 15
	defaultHookTimeoutSec = 10
)

var agyHookEvents = []string{
	"SessionStart",
	"PreInvocation",
	"PostToolUse",
	"Stop",
}

func agyHookCommand(event string) string {
	return fmt.Sprintf(
		`if command -v ox >/dev/null 2>&1; then AGENT_ENV=antigravity ox agent hook %s 2>/dev/null || echo '{}'; else echo '{}'; fi`,
		event,
	)
}

func buildSageoxHookGroup() map[string]any {
	return map[string]any{
		"SessionStart": []any{
			map[string]any{
				"type":    "command",
				"command": agyHookCommand("SessionStart"),
				"timeout": startHookTimeoutSec,
			},
		},
		"PreInvocation": []any{
			map[string]any{
				"type":    "command",
				"command": agyHookCommand("PreInvocation"),
				"timeout": defaultHookTimeoutSec,
			},
		},
		"PostToolUse": []any{
			map[string]any{
				"matcher": "*",
				"hooks": []any{
					map[string]any{
						"type":    "command",
						"command": agyHookCommand("PostToolUse"),
						"timeout": defaultHookTimeoutSec,
					},
				},
			},
		},
		"Stop": []any{
			map[string]any{
				"type":    "command",
				"command": agyHookCommand("Stop"),
				"timeout": defaultHookTimeoutSec,
			},
		},
	}
}

func resolveHooksPath(repoRoot, scope string) (string, error) {
	if scope == "user" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		return filepath.Join(home, ".gemini", "config", "hooks.json"), nil
	}
	if repoRoot == "" {
		return "", fmt.Errorf("repo_root is required for project scope")
	}
	return filepath.Join(repoRoot, ".agents", "hooks.json"), nil
}

func handleInstallHooks(p adapterprotocol.HookParams) (*adapterprotocol.InstallHooksResponse, error) {
	hooksPath, err := resolveHooksPath(p.RepoRoot, p.Scope)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o755); err != nil {
		return nil, fmt.Errorf("create hooks directory: %w", err)
	}

	err = fileutil.WithFileLock(context.Background(), hooksPath, func() error {
		doc, err := loadHooksDoc(hooksPath)
		if err != nil {
			if os.IsNotExist(err) {
				doc = make(map[string]any)
			} else {
				return fmt.Errorf("read %s: %w", hooksPath, err)
			}
		}
		doc[sageoxHookKey] = buildSageoxHookGroup()
		return writeHooksDoc(hooksPath, doc)
	})
	if err != nil {
		return nil, err
	}

	return &adapterprotocol.InstallHooksResponse{
		Installed:    true,
		FilesWritten: []string{hooksPath},
		Hooks:        append([]string(nil), agyHookEvents...),
	}, nil
}

func handleCheckHooks(p adapterprotocol.HookParams) (*adapterprotocol.CheckHooksResponse, error) {
	hooksPath, err := resolveHooksPath(p.RepoRoot, p.Scope)
	if err != nil {
		return nil, err
	}

	doc, err := loadHooksDoc(hooksPath)
	if err != nil {
		return &adapterprotocol.CheckHooksResponse{
			Installed: false,
			Scope:     p.Scope,
		}, nil
	}

	group, ok := doc[sageoxHookKey].(map[string]any)
	if !ok {
		return &adapterprotocol.CheckHooksResponse{
			Installed: false,
			Scope:     p.Scope,
			HookFiles: []string{hooksPath},
		}, nil
	}

	hasOwned := false
	allPresent := true
	for _, event := range agyHookEvents {
		v, present := group[event]
		if !present || !eventHasOxHook(event, v) {
			allPresent = false
		} else {
			hasOwned = true
		}
	}

	return &adapterprotocol.CheckHooksResponse{
		Installed:     allPresent,
		HasOwnedHooks: hasOwned,
		Scope:         p.Scope,
		HookFiles:     []string{hooksPath},
	}, nil
}

func handleUninstallHooks(p adapterprotocol.HookParams) (*adapterprotocol.UninstallHooksResponse, error) {
	hooksPath, err := resolveHooksPath(p.RepoRoot, p.Scope)
	if err != nil {
		return nil, err
	}

	if _, err := os.Stat(hooksPath); os.IsNotExist(err) {
		return &adapterprotocol.UninstallHooksResponse{Uninstalled: true}, nil
	}

	modified := false
	err = fileutil.WithFileLock(context.Background(), hooksPath, func() error {
		doc, err := loadHooksDoc(hooksPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("read %s: %w", hooksPath, err)
		}
		if _, exists := doc[sageoxHookKey]; !exists {
			return nil
		}
		delete(doc, sageoxHookKey)
		modified = true
		if len(doc) == 0 {
			if rmErr := os.Remove(hooksPath); rmErr != nil && !os.IsNotExist(rmErr) {
				return rmErr
			}
			return nil
		}
		return writeHooksDoc(hooksPath, doc)
	})
	if err != nil {
		return nil, err
	}

	resp := &adapterprotocol.UninstallHooksResponse{Uninstalled: true}
	if modified {
		resp.FilesModified = []string{hooksPath}
	}
	return resp, nil
}

func eventHasOxHook(event string, raw any) bool {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return false
	}
	if event == "PostToolUse" || event == "PreToolUse" {
		for _, item := range items {
			group, ok := item.(map[string]any)
			if !ok {
				continue
			}
			handlers, ok := group["hooks"].([]any)
			if !ok {
				continue
			}
			if handlersContainOx(handlers) {
				return true
			}
		}
		return false
	}
	return handlersContainOx(items)
}

func handlersContainOx(handlers []any) bool {
	for _, h := range handlers {
		m, ok := h.(map[string]any)
		if !ok {
			continue
		}
		if cmd, ok := m["command"].(string); ok && strings.Contains(cmd, oxHookMarker) {
			return true
		}
	}
	return false
}

func loadHooksDoc(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc == nil {
		doc = make(map[string]any)
	}
	return doc, nil
}

func writeHooksDoc(path string, doc map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return err
	}
	return fileutil.AtomicWriteBytes(path, buf.Bytes(), 0o600)
}

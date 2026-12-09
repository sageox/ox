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
	"errors"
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
	projectHooksDirRel    = ".agents"
	projectHooksRel       = ".agents/hooks.json"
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

// openProjectHooksRoot opens repoRoot as a confined os.Root and rejects
// symlinks on .agents or .agents/hooks.json so project-scope hook operations
// cannot escape repoRoot even under concurrent filesystem modifications.
func openProjectHooksRoot(repoRoot string) (*os.Root, string, error) {
	if repoRoot == "" {
		return nil, "", fmt.Errorf("repo_root is required for project scope")
	}
	root, err := os.OpenRoot(repoRoot)
	if err != nil {
		return nil, "", fmt.Errorf("open project root %s: %w", repoRoot, err)
	}
	if err := validateProjectHooksNoSymlinkInRoot(root); err != nil {
		_ = root.Close()
		return nil, "", err
	}
	return root, filepath.Join(filepath.Clean(repoRoot), ".agents", "hooks.json"), nil
}

func validateProjectHooksNoSymlinkInRoot(root *os.Root) error {
	for _, rel := range []string{projectHooksDirRel, projectHooksRel} {
		info, err := root.Lstat(rel)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect %s: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink in project hooks path %s", rel)
		}
	}
	return nil
}

func resolveUserHooksPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".gemini", "config", "hooks.json"), nil
}

func handleInstallHooks(p adapterprotocol.HookParams) (*adapterprotocol.InstallHooksResponse, error) {
	if p.Scope == "user" {
		hooksPath, err := resolveUserHooksPath()
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(hooksPath), 0o755); err != nil {
			return nil, fmt.Errorf("create hooks directory: %w", err)
		}
		err = fileutil.WithFileLock(context.Background(), hooksPath, func() error {
			doc, err := loadHooksDoc(hooksPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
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

	root, hooksPath, err := openProjectHooksRoot(p.RepoRoot)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	if mkErr := root.Mkdir(projectHooksDirRel, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
		return nil, fmt.Errorf("create hooks directory: %w", mkErr)
	}
	if err := validateProjectHooksNoSymlinkInRoot(root); err != nil {
		return nil, err
	}

	err = fileutil.WithFileLock(context.Background(), hooksPath, func() error {
		if err := validateProjectHooksNoSymlinkInRoot(root); err != nil {
			return err
		}
		doc, err := loadHooksDocInRoot(root)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				doc = make(map[string]any)
			} else {
				return fmt.Errorf("read %s: %w", hooksPath, err)
			}
		}
		doc[sageoxHookKey] = buildSageoxHookGroup()
		return writeHooksDocInRoot(root, doc)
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
	var (
		hooksPath string
		doc       map[string]any
		err       error
	)
	if p.Scope == "user" {
		hooksPath, err = resolveUserHooksPath()
		if err != nil {
			return nil, err
		}
		doc, err = loadHooksDoc(hooksPath)
	} else {
		var root *os.Root
		root, hooksPath, err = openProjectHooksRoot(p.RepoRoot)
		if err != nil {
			return nil, err
		}
		defer func() { _ = root.Close() }()
		doc, err = loadHooksDocInRoot(root)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &adapterprotocol.CheckHooksResponse{
				Installed: false,
				Scope:     p.Scope,
			}, nil
		}
		return nil, fmt.Errorf("read %s: %w", hooksPath, err)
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
	if p.Scope == "user" {
		hooksPath, err := resolveUserHooksPath()
		if err != nil {
			return nil, err
		}
		if _, err := os.Lstat(hooksPath); errors.Is(err, os.ErrNotExist) {
			return &adapterprotocol.UninstallHooksResponse{Uninstalled: true}, nil
		}
		modified := false
		err = fileutil.WithFileLock(context.Background(), hooksPath, func() error {
			doc, err := loadHooksDoc(hooksPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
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
				if rmErr := os.Remove(hooksPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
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

	root, hooksPath, err := openProjectHooksRoot(p.RepoRoot)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	if _, err := root.Lstat(projectHooksRel); errors.Is(err, os.ErrNotExist) {
		return &adapterprotocol.UninstallHooksResponse{Uninstalled: true}, nil
	}

	modified := false
	err = fileutil.WithFileLock(context.Background(), hooksPath, func() error {
		if err := validateProjectHooksNoSymlinkInRoot(root); err != nil {
			return err
		}
		doc, err := loadHooksDocInRoot(root)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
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
			if rmErr := root.Remove(projectHooksRel); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return rmErr
			}
			return nil
		}
		return writeHooksDocInRoot(root, doc)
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

func parseHooksDoc(data []byte) (map[string]any, error) {
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc == nil {
		doc = make(map[string]any)
	}
	return doc, nil
}

func loadHooksDoc(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseHooksDoc(data)
}

func loadHooksDocInRoot(root *os.Root) (map[string]any, error) {
	data, err := root.ReadFile(projectHooksRel)
	if err != nil {
		return nil, err
	}
	return parseHooksDoc(data)
}

func encodeHooksDoc(doc map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeHooksDoc(path string, doc map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := encodeHooksDoc(doc)
	if err != nil {
		return err
	}
	return fileutil.AtomicWriteBytes(path, data, 0o600)
}

func writeHooksDocInRoot(root *os.Root, doc map[string]any) error {
	data, err := encodeHooksDoc(doc)
	if err != nil {
		return err
	}
	return fileutil.AtomicWriteBytesInRoot(root, projectHooksRel, data, 0o600)
}

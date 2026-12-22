package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/sageox/ox/internal/fileutil"
	agyhooks "github.com/sageox/ox/internal/hooks/antigravity"
	"github.com/sageox/ox/internal/session/antigravitypaths"
	"github.com/sageox/ox/pkg/adapterprotocol"
)

// agy reads statusLine only from its user-wide settings.json, so ox's line
// there is shared by every repo the coworker opens in agy. ox installs it when
// ox's agy hooks are installed (for the current repo or user-wide), removes it
// when the coworker turns the status line off, and never touches a status line
// someone else put there. The file belongs to agy: ox rewrites only statusLine
// and keeps every other key.

// agySettingsPerm is the mode agy itself gives its settings.json.
const agySettingsPerm os.FileMode = 0o600

// agyHooksPresence says how syncAntigravityStatusLine learns whether ox's agy
// hooks are installed.
type agyHooksPresence int

const (
	// agyHooksCheck asks the antigravity adapter (a subprocess), for the
	// project at gitRoot and at user scope.
	agyHooksCheck agyHooksPresence = iota
	// agyHooksInstalled skips the check: the caller just installed the hooks,
	// or is running inside one of them.
	agyHooksInstalled
)

// errAgySettingsUnavailable means ox could not resolve where agy keeps its
// settings (no home directory and no override).
var errAgySettingsUnavailable = errors.New("cannot locate Antigravity CLI settings")

// antigravityStatusLineSettingsPath returns agy's user-wide settings.json.
func antigravityStatusLineSettingsPath() (string, error) {
	home, _ := os.UserHomeDir()
	path := antigravitypaths.CLISettingsPath(home)
	if path == "" {
		return "", errAgySettingsUnavailable
	}
	return path, nil
}

// agyStoreExists reports whether agy's data directory exists. Only a
// directory that does not exist is absence: one ox cannot inspect, or a file
// in its place, is an error, so it never reads as "agy not installed".
func agyStoreExists(dir string) (bool, error) {
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", dir, err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%s is not a directory", dir)
	}
	return true, nil
}

// antigravityStatusLineState classifies ox's status line in agy's settings.
// agyInstalled is false when agy's data directory does not exist; the state is
// then StatusLineMissing and nothing should be done about it. A settings file
// that cannot be read or parsed is returned as an error, never as "missing".
func antigravityStatusLineState() (state agyhooks.StatusLineState, path string, agyInstalled bool, err error) {
	path, err = antigravityStatusLineSettingsPath()
	if err != nil {
		return agyhooks.StatusLineMissing, "", false, err
	}
	if exists, err := agyStoreExists(filepath.Dir(path)); err != nil || !exists {
		return agyhooks.StatusLineMissing, path, false, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return agyhooks.StatusLineMissing, path, true, nil
	}
	if err != nil {
		return agyhooks.StatusLineMissing, path, true, fmt.Errorf("read %s: %w", path, err)
	}
	rawMap, err := agyhooks.ParseSettings(data)
	if err != nil {
		return agyhooks.StatusLineMissing, path, true, fmt.Errorf("parse %s: %w", path, err)
	}
	return agyhooks.ClassifyStatusLine(rawMap), path, true, nil
}

// syncAntigravityStatusLine brings agy's status line in line with the
// coworker's statusline setting: on installs or upgrades ox's line when ox's
// agy hooks are installed, off removes ox's line. It does nothing when agy's
// data directory does not exist, so ox never creates agy config for a
// coworker who does not use agy. A foreign status line is never touched, and
// a settings file that fails to parse is left byte-identical and returned as
// an error. It reports whether the file changed.
func syncAntigravityStatusLine(gitRoot string, hooks agyHooksPresence) (bool, error) {
	if statuslineEnabled() {
		return updateAntigravityStatusLine(func(state agyhooks.StatusLineState) bool {
			if state == agyhooks.StatusLineCurrent || state == agyhooks.StatusLineForeign {
				return false
			}
			return hooks == agyHooksInstalled || antigravityHooksInstalledFor(gitRoot)
		}, true)
	}
	return removeAntigravityStatusLine()
}

// removeAntigravityStatusLine deletes ox's line from agy's settings, whatever
// the statusline setting, and reports whether the file changed.
func removeAntigravityStatusLine() (bool, error) {
	return updateAntigravityStatusLine(func(state agyhooks.StatusLineState) bool {
		return state == agyhooks.StatusLineCurrent || state == agyhooks.StatusLineStale
	}, false)
}

// updateAntigravityStatusLine runs one locked read-modify-write of agy's
// settings. want decides, from the current state, whether to write; install
// picks ensure over remove.
func updateAntigravityStatusLine(want func(agyhooks.StatusLineState) bool, install bool) (bool, error) {
	path, err := antigravityStatusLineSettingsPath()
	if err != nil {
		return false, err
	}
	if exists, err := agyStoreExists(filepath.Dir(path)); err != nil || !exists {
		return false, err
	}
	changed := false
	err = fileutil.WithFileLock(context.Background(), path, func() error {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("read %s: %w", path, err)
		}
		rawMap, err := agyhooks.ParseSettings(data)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		if !want(agyhooks.ClassifyStatusLine(rawMap)) {
			return nil
		}
		if install {
			changed, err = agyhooks.EnsureOxStatusLine(rawMap)
			if err != nil {
				return fmt.Errorf("set status line: %w", err)
			}
		} else {
			changed = agyhooks.RemoveOxStatusLine(rawMap)
		}
		if !changed {
			return nil
		}
		out, err := agyhooks.MarshalSettings(rawMap)
		if err != nil {
			return err
		}
		return fileutil.AtomicWriteBytes(path, out, agySettingsPerm)
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// antigravityHooksInstalledFor reports whether ox's agy hooks are installed
// for the project at gitRoot or user-wide. It asks the antigravity adapter,
// which is a subprocess: callers on a hook's hot path pass agyHooksInstalled
// instead.
func antigravityHooksInstalledFor(gitRoot string) bool {
	ea, err := resolveExternalAdapter("antigravity")
	if err != nil {
		return false
	}
	installed := func(res *adapterprotocol.CheckHooksResponse, err error) bool {
		return err == nil && res != nil && res.Installed
	}
	if gitRoot != "" && installed(ea.CheckHooks(gitRoot, "project")) {
		return true
	}
	return installed(ea.CheckHooks("", "user"))
}

// ensureAntigravityStatusLine is the agy session-start sync: the hook that
// calls it is ox's, so the adapter check is skipped. Log-only, like
// ensureClaudeStatusLine: a failure must not reach the hook's stdout.
func ensureAntigravityStatusLine() {
	if _, err := syncAntigravityStatusLine("", agyHooksInstalled); err != nil {
		slog.Warn("hook: update Antigravity status line failed", "error", err)
	}
}

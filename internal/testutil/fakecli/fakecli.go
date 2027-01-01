// Package fakecli writes shell scripts that stand in for real programs in
// tests (git, claude, a git hook) without paying macOS's first-launch scan.
//
// macOS malware-scans every executable file the first time it runs: about
// 200 ms each, one at a time for the whole machine, so neither t.Parallel nor
// more processes help. A script written and run once costs 50 times what
// running an already-scanned one does.
package fakecli

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/sageox/ox/internal/testutil/sharedtmp"
)

// BodySuffix names the file holding the script, next to its launcher link. Read
// path+BodySuffix to get back what WriteFile was given.
const BodySuffix = ".script"

// launcherMode is read-only, so a test that writes through its link fails
// instead of changing every other test's launcher.
const launcherMode os.FileMode = 0o555

// WriteFile is os.WriteFile for a shell script the test will execute. path
// becomes a symlink to a launcher shared by every test process, which sources
// path+".script". The script still sees path as $0 and its own arguments.
//
// Use os.WriteFile when the code under test reads, replaces or changes the mode
// of the file instead of running it: os.Chmod follows the link to the launcher.
// A body without a shell shebang, and any file on Windows, is written as is.
func WriteFile(path string, body []byte, perm os.FileMode) error {
	line, _, _ := bytes.Cut(body, []byte("\n"))
	if runtime.GOOS == "windows" || !isShell(line) {
		return os.WriteFile(path, body, perm)
	}
	launcher, err := launcherFor(line)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+BodySuffix, body, perm&^0o111|0o400); err != nil {
		return err
	}
	// Rewriting a script keeps its link; anything else at path is replaced.
	if target, err := os.Readlink(path); err == nil && target == launcher {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Symlink(launcher, path)
}

func isShell(shebang []byte) bool {
	switch string(bytes.TrimSpace(shebang)) {
	case "#!/bin/sh", "#!/bin/bash", "#!/usr/bin/env bash", "#!/usr/bin/env sh":
		return true
	}
	return false
}

// launcherFor returns the shared launcher for one interpreter line, creating it
// on first use. Parallel test processes share it, and so share one scan.
func launcherFor(shebang []byte) (string, error) {
	content := fmt.Appendf(nil, "%s\n. \"$0%s\"\n", bytes.TrimSpace(shebang), BodySuffix)
	shared, err := sharedtmp.Dir()
	if err != nil {
		return "", err
	}
	launcher := filepath.Join(shared, fmt.Sprintf("fakecli-%x", sha256.Sum256(content))[:24])
	if info, err := os.Stat(launcher); err == nil {
		// Refuse, never repair: every test process shares this file, so a changed
		// mode breaks fakes elsewhere and a silent fix would hide the test that did it.
		if info.Mode().Perm() != launcherMode {
			return "", fmt.Errorf("fakecli launcher %s has mode %v, want %v: a test called os.Chmod on a fake; write that one with os.WriteFile, then delete the launcher", launcher, info.Mode().Perm(), launcherMode)
		}
		return launcher, nil
	}
	// Rename into place: another process may be running the launcher already.
	staged, err := os.CreateTemp(shared, "fakecli-staged-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(staged.Name()) }()
	_, writeErr := staged.Write(content)
	if err := errors.Join(writeErr, staged.Chmod(launcherMode), staged.Close()); err != nil {
		return "", err
	}
	return launcher, os.Rename(staged.Name(), launcher)
}

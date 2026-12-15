// Package codexpaths resolves where Codex keeps its data: $CODEX_HOME, or
// .codex in the user's home. The adapter, ox's native import and the daemon's
// session-path checks share it, so a session one of them finds is never
// searched for, or refused, under another root by the next.
package codexpaths

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// ErrNoHome is a Codex home that cannot be resolved: no CODEX_HOME, and no
// user home directory to default under.
var ErrNoHome = errors.New("codex home: CODEX_HOME is unset and there is no user home directory")

// Home is Codex's data directory: $CODEX_HOME made absolute when set,
// otherwise .codex under userHome. CODEX_HOME is trusted configuration this
// process inherited; adapter IPC can neither supply nor widen it.
func Home(userHome string) (string, error) {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return filepath.Abs(dir)
	}
	if userHome == "" {
		return "", ErrNoHome
	}
	return filepath.Join(userHome, ".codex"), nil
}

// SessionsDir is where Codex writes its session rollouts under Home.
func SessionsDir(userHome string) (string, error) {
	home, err := Home(userHome)
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "sessions"), nil
}

// HasProjectLayer checks whether Codex can discover a .codex directory here.
// An inspection error is not evidence that a project needs installation.
func HasProjectLayer(root string) (bool, error) {
	if root == "" {
		return false, nil
	}
	info, err := os.Stat(filepath.Join(root, ".codex"))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, errors.New(".codex is not a directory")
	}
	return true, nil
}

// ProjectHookRoot returns the checkout Codex reads project hook declarations
// from. In a linked worktree, ordinary settings still come from the worktree.
// Only use this for diagnosis, never to redirect an install or uninstall.
func ProjectHookRoot(root string) string {
	if root == "" {
		return root
	}
	if info, err := os.Lstat(filepath.Join(root, ".git")); err != nil || !info.Mode().IsRegular() {
		return root
	}
	cmd := exec.Command("git", "-C", root, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	// An inherited GIT_DIR (for example from a Git hook) overrides -C.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return key == "GIT_DIR" || key == "GIT_COMMON_DIR" || key == "GIT_WORK_TREE" ||
			key == "GIT_OBJECT_DIRECTORY" || key == "GIT_INDEX_FILE"
	})
	out, err := cmd.Output()
	// A standalone --separate-git-dir checkout has a .git file too, but
	// only a linked worktree has a private directory distinct from common.
	private, common, ok := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\n")
	if err != nil || !ok || private == common || !filepath.IsAbs(common) || filepath.Base(common) != ".git" {
		return root
	}
	return filepath.Dir(common)
}

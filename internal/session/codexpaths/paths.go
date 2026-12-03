// Package codexpaths resolves where Codex keeps its data: $CODEX_HOME, or
// .codex in the user's home. The adapter, ox's native import and the daemon's
// session-path checks share it, so a session one of them finds is never
// searched for, or refused, under another root by the next.
package codexpaths

import (
	"errors"
	"os"
	"path/filepath"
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

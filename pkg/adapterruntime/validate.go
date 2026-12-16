package adapterruntime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ValidateProjectPath rejects paths outside root and symlinks in every path
// component below it, including dangling links. The checkout root itself may
// be a symlink. Missing components are allowed so installers can create them.
// This is a preflight check, not protection against concurrent path changes.
func ValidateProjectPath(root, path string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return fmt.Errorf("project path %q is not below %q", path, root)
	}

	current := root
	parts := strings.Split(rel, string(filepath.Separator))
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("checking project path %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("project path %q contains a symlink", current)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return fmt.Errorf("project path %q is not a directory", current)
		}
	}
	return nil
}

// ValidateSessionID checks that a session ID is safe to use in file path
// construction. It rejects path traversal attempts (../, absolute paths)
// and path separators that could escape the intended directory.
func ValidateSessionID(id string) error {
	if id == "" {
		return nil
	}
	if strings.Contains(id, "..") {
		return fmt.Errorf("invalid session ID: contains path traversal")
	}
	if strings.ContainsAny(id, "/\\") {
		return fmt.Errorf("invalid session ID: contains path separator")
	}
	return nil
}

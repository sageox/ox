package config

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// validateLocalConfigSource keeps repository-supplied content out of the local
// config. An ignore rule alone does not prevent a repository from tracking it.
func validateLocalConfigSource(projectRoot string) error {
	root, err := filepath.Abs(projectRoot)
	if err != nil {
		return fmt.Errorf("resolve local config root: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve local config root: %w", err)
	}

	// A tracked .sageox symlink or a config symlink could otherwise redirect
	// the read to repository content not covered by the index query below.
	for _, path := range []string{
		filepath.Join(root, sageoxDir),
		filepath.Join(root, sageoxDir, localConfigFilename),
	} {
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("check local config source: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlinked local config source: %s", path)
		}
	}

	// Local config is also used outside Git repositories. Locate a .git
	// directory or worktree file first, so an index/permission/Git failure in
	// an actual repository cannot be mistaken for an untracked config.
	gitRoot := root
	for {
		if _, err := os.Lstat(filepath.Join(gitRoot, ".git")); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("check local config repository: %w", err)
		}
		parent := filepath.Dir(gitRoot)
		if parent == gitRoot {
			return nil
		}
		gitRoot = parent
	}

	configPath, err := filepath.Rel(gitRoot, filepath.Join(root, sageoxDir, localConfigFilename))
	if err != nil {
		return fmt.Errorf("resolve local config path: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	configDir := filepath.ToSlash(filepath.Dir(configPath))
	// Hooks can inherit GIT_DIR, GIT_WORK_TREE or an alternate GIT_INDEX_FILE.
	// These checks must inspect the repository's own index and HEAD instead.
	env := []string{}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES":
		case "GIT_LITERAL_PATHSPECS", "GIT_GLOB_PATHSPECS", "GIT_NOGLOB_PATHSPECS", "GIT_ICASE_PATHSPECS":
		default:
			env = append(env, entry)
		}
	}
	for _, args := range [][]string{
		{"ls-files", "--cached", "-z"},
		// Include HEAD paths removed from the index by git rm --cached. Until
		// that removal is committed, the file can still be repository-supplied.
		// Unlike a direct HEAD query, diff --cached also supports unborn repos.
		{"diff", "--cached", "--name-only", "--no-renames", "--no-ext-diff", "--ignore-submodules=none", "-z"},
	} {
		args = append(args, "--", ":(icase,literal)"+configDir)
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", gitRoot}, args...)...)
		cmd.Dir = gitRoot
		cmd.WaitDelay = time.Second
		cmd.Env = env
		output, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("check whether local config is tracked: %w", err)
		}
		for _, tracked := range strings.Split(string(output), "\x00") {
			// A gitlink at .sageox can supply config.local.toml via a submodule,
			// even though the parent index does not list that file individually.
			if strings.EqualFold(tracked, filepath.ToSlash(configPath)) || strings.EqualFold(tracked, configDir) {
				return fmt.Errorf("refusing tracked local config %s: remove it from Git's index and commit the removal; local configuration must remain machine-local", configPath)
			}
		}
	}
	return nil
}

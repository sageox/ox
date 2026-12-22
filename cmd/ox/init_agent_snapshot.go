package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sageox/ox/internal/skillmanager"
)

// agentConfigDirs are the repo directories AI coworker installers write to.
// The snapshot reads them in full. An adapter that writes somewhere else is
// still covered for files directly inside any hidden directory, and for any
// file git tracks (see trackInstalledFiles).
var agentConfigDirs = []string{
	".agents", ".claude", ".clinerules", ".codex", ".cursor", ".devin",
	".factory", ".gemini", ".kiro", ".omp", ".opencode", ".windsurf",
}

// maxAgentSnapshotSize skips the content of large files, such as a user's skill
// assets, so init does not hold them in memory. Everything ox and its adapters
// rewrite is small text. A skipped file is still known to have existed, so
// rollback never deletes it.
const maxAgentSnapshotSize = 1 << 20

// agentFile is one file as it was before the installers ran.
type agentFile struct {
	content []byte
	mode    os.FileMode
	saved   bool // false for symlinks and files too large or impossible to read
}

// snapshotAgentFiles records every file the installers may overwrite or delete.
//
// It must run before installAgentHooks: adapters say which files they touch only
// after writing them. Symlinks are recorded but not followed, because restoring
// through one could rewrite a file outside the repository.
func snapshotAgentFiles(gitRoot string) map[string]agentFile {
	files := map[string]agentFile{}
	add := func(path string) {
		info, err := os.Lstat(path)
		if err != nil || info.IsDir() || pathHasSymlink(gitRoot, filepath.Dir(path)) {
			return
		}
		f := agentFile{mode: info.Mode().Perm()}
		if info.Mode().IsRegular() && info.Size() <= maxAgentSnapshotSize {
			content, err := os.ReadFile(path)
			f.content, f.saved = content, err == nil
		}
		files[path] = f
	}

	entries, _ := os.ReadDir(gitRoot)
	for _, entry := range entries {
		name, path := entry.Name(), filepath.Join(gitRoot, entry.Name())
		switch {
		case !entry.IsDir():
			if strings.EqualFold(filepath.Ext(name), ".md") {
				add(path)
			}
		case slices.Contains(agentConfigDirs, name):
			_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil //nolint:nilerr // an unreadable directory hides only its own files
				}
				if !d.IsDir() {
					add(p)
					return nil
				}
				// .claude/worktrees holds whole checkouts, .opencode holds node_modules
				if _, err := os.Lstat(filepath.Join(p, ".git")); err == nil || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			})
		case strings.HasPrefix(name, ".") && name != ".git" && name != ".sageox":
			children, _ := os.ReadDir(path)
			for _, child := range children {
				add(filepath.Join(path, child.Name()))
			}
		}
	}
	// ox's record of the skill files it wrote. It has to go back together with
	// the skills, or the next reconcile takes the restored ones for user edits.
	add(skillmanager.LockPath(gitRoot))
	add(skillmanager.StatePath(gitRoot))
	return files
}

// agentSnapshotCovers reports whether snapshotAgentFiles would have seen the
// repo-relative path, so that its absence there proves the file is new.
func agentSnapshotCovers(rel string) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	switch {
	case parts[0] == ".sageox": // only ox's own files are written here
		return true
	case len(parts) == 1:
		return strings.EqualFold(filepath.Ext(rel), ".md")
	default:
		return slices.Contains(agentConfigDirs, parts[0]) || (len(parts) == 2 && strings.HasPrefix(parts[0], "."))
	}
}

// unreportedInstallPaths are files the installers write without listing them.
func unreportedInstallPaths(gitRoot string, selectedAgents map[string]bool) []string {
	paths := []string{skillmanager.LockPath(gitRoot), skillmanager.StatePath(gitRoot)}
	for _, f := range scopedIgnoreFiles() {
		paths = append(paths, filepath.Join(gitRoot, f.Dir, ".gitignore"))
	}
	if selectedAgents["claude-code"] {
		paths = append(paths, getLocalClaudeSettingsPath(gitRoot))
	}
	return paths
}

// trackInstalledFiles compares the installers' work with the snapshot taken
// before it: a file that existed is restored on rollback, one that did not is
// removed. Call it right after installAgentHooks, before init can wait on a
// prompt, so that only the installers' changes are found. A file they left alone
// is not tracked, and edits the user saves to it later survive a rollback.
func (t *initTracker) trackInstalledFiles(before map[string]agentFile, installed []string, selectedAgents map[string]bool) {
	written := slices.Concat(installed, unreportedInstallPaths(t.gitRoot, selectedAgents))
	for _, path := range written {
		if _, err := os.Lstat(path); err != nil {
			continue
		}
		if old, existed := lookupAgentFile(before, path); existed {
			if !old.unchanged(path) {
				t.trackSavedFile(path, old)
			}
			continue
		}
		// Behind a symlink, or outside the snapshot's reach and tracked by git,
		// the file may be the user's. Leaving it is safer than deleting it.
		if pathHasSymlink(t.gitRoot, path) {
			continue
		}
		rel, err := filepath.Rel(t.gitRoot, path)
		if err != nil {
			continue
		}
		if !agentSnapshotCovers(rel) {
			if tracked, err := gitTracksPath(t.gitRoot, rel); err != nil || tracked {
				continue
			}
		}
		t.trackCreatedFile(path)
	}
	// Installers never report what they delete, such as a retired command or a
	// settings.local.json that held only old ox hooks.
	for path, old := range before {
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			t.trackSavedFile(path, old)
		}
	}
}

// lookupAgentFile finds path in the snapshot. On a case-insensitive disk an
// adapter may report AGENTS.md for the user's agents.md.
func lookupAgentFile(before map[string]agentFile, path string) (agentFile, bool) {
	if f, ok := before[path]; ok {
		return f, true
	}
	info, err := os.Lstat(path)
	if err != nil {
		return agentFile{}, false
	}
	for other, f := range before {
		if !strings.EqualFold(other, path) {
			continue
		}
		if otherInfo, err := os.Lstat(other); err == nil && os.SameFile(info, otherInfo) {
			return f, true
		}
	}
	return agentFile{}, false
}

func (f agentFile) unchanged(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != f.mode {
		return false
	}
	content, err := os.ReadFile(path)
	return err == nil && string(content) == string(f.content)
}

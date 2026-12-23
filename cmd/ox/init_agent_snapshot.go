package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sageox/ox/internal/skillmanager"
)

// agentConfigDirs are the repo directories AI coworker installers write to.
// The snapshot reads them in full, together with every directory that has an
// ox-managed ignore file. Other hidden directories are read one level deep.
var agentConfigDirs = []string{
	".agents", ".claude", ".clinerules", ".codex", ".cursor", ".devin",
	".factory", ".gemini", ".kiro", ".omp", ".opencode", ".windsurf",
}

// maxAgentSnapshotSize skips the content of large files, such as a user's skill
// assets, so init does not hold them in memory. A skipped file is still known to
// have existed, so rollback never deletes it.
const maxAgentSnapshotSize = 1 << 20

// agentSettingsExts are the formats installers merge into. They are saved
// whatever their size: the installer reads the whole file too.
var agentSettingsExts = []string{".json", ".toml", ".md", ".rules"}

// agentFile is one file as it was before the installers ran.
type agentFile struct {
	content []byte
	mode    os.FileMode
	saved   bool // false for symlinks and files too large or impossible to read
}

// agentSnapshot is the state of the agent files before the installers ran.
type agentSnapshot struct {
	files    map[string]agentFile
	dirModes map[string]os.FileMode
	unread   []string        // directories that existed but were not read
	checked  map[string]bool // paths looked up one by one, even in an unread directory
}

// snapshotAgentFiles records every file the installers may overwrite or delete.
//
// It must run before installAgentHooks: adapters say which files they touch only
// after writing them. Symlinks are recorded but not followed, because restoring
// through one could rewrite a file outside the repository.
func snapshotAgentFiles(gitRoot string) agentSnapshot {
	s := agentSnapshot{
		files:    map[string]agentFile{},
		dirModes: map[string]os.FileMode{},
		checked:  map[string]bool{},
	}
	agentDirs := slices.Clone(agentConfigDirs)
	for _, f := range scopedIgnoreFiles() {
		agentDirs = append(agentDirs, f.Dir)
	}
	s.read(gitRoot, "", agentDirs)
	for _, path := range unreportedInstallPaths(gitRoot) {
		s.checked[path] = true
		if !pathHasSymlink(gitRoot, filepath.Dir(path)) {
			s.add(path, true)
		}
	}
	return s
}

// read records the files in the repo-relative directory rel. It descends into
// the agent directories, and stops one level down in other hidden ones. Names are
// compared without case: on a case-insensitive disk .CODEX is Codex's directory.
func (s *agentSnapshot) read(gitRoot, rel string, agentDirs []string) {
	dir := filepath.Join(gitRoot, rel)
	entries, err := os.ReadDir(dir)
	if err != nil {
		s.unread = append(s.unread, dir)
		return
	}
	if info, err := os.Lstat(dir); err == nil {
		s.dirModes[dir] = info.Mode().Perm()
	}
	for _, entry := range entries {
		name, path := entry.Name(), filepath.Join(dir, entry.Name())
		if !entry.IsDir() {
			// at the root only instruction files are an installer's business
			s.add(path, rel != "" || strings.EqualFold(filepath.Ext(name), ".md"))
			continue
		}
		child := filepath.ToSlash(filepath.Join(rel, name))
		wanted := rel == "" && strings.HasPrefix(name, ".") && name != ".git" && name != ".sageox"
		for _, agentDir := range agentDirs {
			wanted = wanted || strings.EqualFold(child, agentDir) || hasPrefixFold(child, agentDir+"/") || hasPrefixFold(agentDir, child+"/")
		}
		// .claude/worktrees holds whole checkouts, .opencode holds node_modules
		if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil || name == "node_modules" || !wanted {
			s.unread = append(s.unread, path)
			continue
		}
		s.read(gitRoot, child, agentDirs)
	}
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func (s *agentSnapshot) add(path string, save bool) {
	info, err := os.Lstat(path)
	if err != nil || info.IsDir() {
		return
	}
	f := agentFile{mode: info.Mode().Perm()}
	small := info.Size() <= maxAgentSnapshotSize || slices.Contains(agentSettingsExts, strings.ToLower(filepath.Ext(path)))
	if save && small && info.Mode().IsRegular() {
		content, err := os.ReadFile(path)
		f.content, f.saved = content, err == nil
	}
	s.files[path] = f
}

// provesNew reports whether path, which is not in the snapshot, did not exist
// when it was taken. Inside a directory nobody read there is no such proof.
func (s *agentSnapshot) provesNew(path string) bool {
	return s.checked[path] || !slices.ContainsFunc(s.unread, func(dir string) bool {
		return hasPrefixFold(path, dir+string(filepath.Separator))
	})
}

// unreportedInstallPaths are files the installers write without listing them.
// The lock and state are ox's record of the skill files it wrote. They go back
// together with the skills, or the next reconcile takes the restored ones for
// user edits.
func unreportedInstallPaths(gitRoot string) []string {
	paths := []string{skillmanager.LockPath(gitRoot), skillmanager.StatePath(gitRoot), getLocalClaudeSettingsPath(gitRoot)}
	for _, f := range scopedIgnoreFiles() {
		paths = append(paths, filepath.Join(gitRoot, f.Dir, ".gitignore"))
	}
	return paths
}

// trackInstalledFiles compares the installers' work with the snapshot taken
// before it: a file that existed is restored on rollback, one that provably did
// not is removed, and any other is left as it is. Call it right after
// installAgentHooks, before init can wait on a prompt, so that only the
// installers' changes are found. A file they left alone is not tracked, and
// edits the user saves to it later survive a rollback.
func (t *initTracker) trackInstalledFiles(before agentSnapshot, installed []string) {
	t.dirModes = before.dirModes
	for _, path := range slices.Concat(installed, unreportedInstallPaths(t.gitRoot)) {
		if _, err := os.Lstat(path); err != nil {
			continue
		}
		if original, old, existed := before.lookup(path); existed {
			if !old.unchanged(original) {
				t.trackSavedFile(original, old)
			}
			continue
		}
		// behind a symlink the file may be outside the repository
		if before.provesNew(path) && !pathHasSymlink(t.gitRoot, path) {
			t.trackCreatedFile(path)
		}
	}
	// Installers never report what they delete, such as a retired command or a
	// settings.local.json that held only old ox hooks.
	for path, old := range before.files {
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			t.trackSavedFile(path, old)
		}
	}
}

// lookup finds path in the snapshot, and the name it had there. On a
// case-insensitive disk an adapter may report AGENTS.md for the user's agents.md.
func (s *agentSnapshot) lookup(path string) (string, agentFile, bool) {
	if f, ok := s.files[path]; ok {
		return path, f, true
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", agentFile{}, false
	}
	for other, f := range s.files {
		if !strings.EqualFold(other, path) {
			continue
		}
		if otherInfo, err := os.Lstat(other); err == nil && os.SameFile(info, otherInfo) {
			return other, f, true
		}
	}
	return "", agentFile{}, false
}

// unchanged never opens a file that is not a regular one: a link to a pipe or a
// device would make init wait forever.
func (f agentFile) unchanged(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !f.saved || !info.Mode().IsRegular() || info.Mode().Perm() != f.mode {
		return false
	}
	content, err := os.ReadFile(path)
	return err == nil && string(content) == string(f.content)
}

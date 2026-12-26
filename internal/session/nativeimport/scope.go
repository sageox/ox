package nativeimport

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sageox/ox/internal/session/claudesource"
)

// Membership says whether a session's working directories belong to the repo.
type Membership int

const (
	OtherRepo  Membership = iota // no directory is in this repo
	ThisRepo                     // every directory is in this repo
	MixedRepos                   // some are, some are not: never imported
)

// dirVerdict places one working directory relative to this repository.
type dirVerdict int

const (
	dirOther   dirVerdict = iota // another project's, or cannot be shown not to be
	dirMine                      // inside one of this repository's checkouts
	dirNeutral                   // a shared notes folder: no one's work
)

// Scope decides whether working directories belong to one repository: the one
// whose git common dir they resolve to. That covers every worktree, including
// worktrees that have since been deleted.
type Scope struct {
	commonDir string   // this repo's git common dir, resolved
	roots     []string // main worktree and every registered worktree, resolved
	cache     map[string]dirVerdict
}

// NewScope resolves repoRoot's git common dir and its worktrees.
func NewScope(repoRoot string) (*Scope, error) {
	out, err := exec.Command("git", "-C", repoRoot, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return nil, fmt.Errorf("resolve git common dir: %w", err)
	}
	common := resolvePath(strings.TrimSpace(string(out)))
	s := &Scope{commonDir: common, cache: map[string]dirVerdict{}}
	if filepath.Base(common) == ".git" {
		s.roots = append(s.roots, filepath.Dir(common))
	}
	// Registered worktrees, including ones deleted without `git worktree remove`.
	entries, _ := os.ReadDir(filepath.Join(common, "worktrees"))
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(common, "worktrees", entry.Name(), "gitdir"))
		if err != nil {
			continue
		}
		if dotGit := strings.TrimSpace(string(data)); dotGit != "" {
			s.roots = append(s.roots, resolvePath(filepath.Dir(dotGit)))
		}
	}
	return s, nil
}

// Classify reports whether every directory belongs to this repository. The
// notes folder the Claude desktop app shares between sessions counts for
// neither side: it is no project, so it holds no one else's work.
// recorded must contain only workspaces ox recorded for this native ID.
func (s *Scope) Classify(cwds []string, recorded ...string) Membership {
	return s.classify(cwds, recorded, false)
}

// ClassifyStrict is Classify without the Claude Desktop shared notes exemption.
func (s *Scope) ClassifyStrict(cwds []string, recorded ...string) Membership {
	return s.classify(cwds, recorded, true)
}

func (s *Scope) classify(cwds, recorded []string, strict bool) Membership {
	mine, other := false, false
	for _, dir := range cwds {
		v := s.place(dir)
		// Never cache a session-specific verdict by directory. Worktree
		// managers reuse paths, even across repositories.
		if v == dirMine || (slices.Contains(recorded, dir) && vanishedWorkspace(dir)) {
			mine = true
		} else if strict || v != dirNeutral {
			other = true
		}
	}
	switch {
	case mine && other:
		return MixedRepos
	case mine:
		return ThisRepo
	default:
		return OtherRepo
	}
}

// A local recording can vouch for its exact missing root only outside
// surviving checkouts. Existing directories always need Git's own proof.
func vanishedWorkspace(dir string) bool {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return false
	}
	ancestor, err := nearestExistingAncestor(dir)
	if err != nil || ancestor == dir || ancestor == "" {
		return false
	}
	// A symlink may now redirect the recorded path into another tree.
	if resolved, err := filepath.EvalSymlinks(ancestor); err != nil || resolved != ancestor {
		return false
	}
	_, found, err := commonDirForChecked(ancestor)
	return err == nil && !found
}

// Elsewhere reports a working directory that is another project's. A session
// that starts there is never wholly this repository's.
func (s *Scope) Elsewhere(dir string) bool { return s.place(dir) == dirOther }

func (s *Scope) place(dir string) dirVerdict {
	if v, ok := s.cache[dir]; ok {
		return v
	}
	v := dirOther
	switch {
	case s.resolve(dir):
		v = dirMine
	// a cwd with ".." is cleaned before its links are resolved, which can land
	// somewhere other than the folder it names, so only a canonical one counts
	case filepath.IsAbs(dir) && filepath.Clean(dir) == dir && claudesource.InSharedNotesFolder(resolvePath(dir)):
		v = dirNeutral
	}
	s.cache[dir] = v
	return v
}

// resolve asks the directory itself when it still exists, because a nested
// repository under this one's tree is not this repository. When a directory no
// longer exists, it first checks the nearest existing ancestor's Git ownership
// so a deleted subdirectory inside a surviving nested checkout cannot fall
// back to the enclosing checkout's prefix; only vanished paths outside any
// surviving Git checkout (such as a deleted linked worktree) fall back to
// s.roots.
func (s *Scope) resolve(dir string) bool {
	if !filepath.IsAbs(dir) || slices.Contains(strings.Split(filepath.ToSlash(dir), "/"), "..") {
		return false
	}
	_, statErr := os.Stat(dir)
	if statErr == nil {
		common, ok, err := commonDirForChecked(dir)
		return err == nil && ok && common == s.commonDir
	}
	if !errors.Is(statErr, fs.ErrNotExist) {
		return false
	}
	clean := resolvePath(dir)
	sep := string(filepath.Separator)
	matchedRoot := ""
	for _, root := range s.roots {
		if clean == root || strings.HasPrefix(clean, root+sep) {
			if len(root) > len(matchedRoot) {
				matchedRoot = root
			}
		}
	}
	if matchedRoot == "" {
		return false
	}
	ancestor, ancErr := nearestExistingAncestor(dir)
	if ancErr != nil {
		return false
	}
	resolvedAncestor, err := filepath.EvalSymlinks(ancestor)
	if err != nil {
		return false
	}
	// If the nearest surviving ancestor is strictly above the deleted
	// registered worktree root, the worktree itself was removed while still
	// registered to this repo (even if it lived inside another checkout).
	if resolvedAncestor != matchedRoot && !strings.HasPrefix(resolvedAncestor, matchedRoot+sep) {
		return true
	}
	// Otherwise the ancestor lies inside our surviving checkout: verify its
	// Git ownership so a deleted subdirectory of a surviving nested foreign
	// checkout fails closed instead of inheriting this checkout's prefix.
	common, ok, gitErr := commonDirForChecked(ancestor)
	return gitErr == nil && ok && common == s.commonDir
}

func nearestExistingAncestor(dir string) (string, error) {
	for cur := filepath.Clean(dir); ; {
		// Stop at dangling links too. Resolving them must fail closed.
		_, err := os.Lstat(cur)
		if err == nil {
			return cur, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", nil
		}
		cur = parent
	}
}

// commonDirFor walks up from dir to the nearest .git and returns its common
// dir, failing closed on inspection errors (e.g. EACCES or dangling .git).
func commonDirFor(dir string) (string, bool) {
	common, ok, err := commonDirForChecked(dir)
	if err != nil {
		return "", false
	}
	return common, ok
}

// commonDirForChecked walks up from dir to the nearest .git and returns its
// common dir, without running git: a main checkout's .git directory is its own
// common dir, and a worktree's .git file points at a gitdir whose commondir
// leads back. Inspection errors (e.g. EACCES or a dangling .git symlink)
// propagate so callers fail closed instead of climbing to an enclosing repo.
func commonDirForChecked(dir string) (string, bool, error) {
	for current := resolvePath(dir); ; current = filepath.Dir(current) {
		dotGit := filepath.Join(current, ".git")
		_, lerr := os.Lstat(dotGit)
		if lerr != nil {
			if !errors.Is(lerr, fs.ErrNotExist) {
				return "", false, lerr
			}
			if parent := filepath.Dir(current); parent == current {
				return "", false, nil
			}
			continue
		}
		info, err := os.Stat(dotGit)
		if err != nil {
			return "", false, err
		}
		if info.IsDir() {
			return resolvePath(dotGit), true, nil
		}
		common, ok := commonDirFromFile(dotGit, current)
		if !ok {
			return "", false, fmt.Errorf("invalid gitdir file %s", dotGit)
		}
		return common, true, nil
	}
}

func commonDirFromFile(dotGit, base string) (string, bool) {
	f, err := os.Open(dotGit)
	if err != nil {
		return "", false
	}
	defer f.Close()
	line, _ := bufio.NewReader(f).ReadString('\n')
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	if !ok {
		return "", false
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(base, gitdir)
	}
	data, err := os.ReadFile(filepath.Join(gitdir, "commondir"))
	if err != nil {
		return resolvePath(gitdir), true // a submodule-style gitdir is its own common dir
	}
	common := strings.TrimSpace(string(data))
	if !filepath.IsAbs(common) {
		common = filepath.Join(gitdir, common)
	}
	return resolvePath(common), true
}

func resolvePath(p string) string {
	p = filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	// A deleted directory cannot be resolved; resolve its nearest existing
	// ancestor so /tmp vs /private/tmp style aliases still compare equal.
	parent, rest := filepath.Dir(p), filepath.Base(p)
	if parent == p {
		return p
	}
	return filepath.Join(resolvePath(parent), rest)
}

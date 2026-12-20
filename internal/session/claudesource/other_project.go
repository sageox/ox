package claudesource

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// inOtherProject reports whether cwd, a folder outside the repository
// (judgeCwd said cwdForeign), stands inside another project: the nearest
// folder at or above it that holds a project marker (a .git of any kind, a
// .sageox config; see mayBeProject) is not a checkout of this repository.
// captureRule and releaseRule keep such work out of this repo's Ledger, so a
// session that cds there has those turns passed over, while a folder of no
// project (a parent folder, /tmp) is the session's own.
//
// It fails closed: a cwd that cannot be placed, or a marker that cannot be
// looked at, counts as another project's. Skipping costs one excursion's
// turns; capturing could hand another project's work to this repo's team.
func inOtherProject(repoRoot, cwd string, rule ownershipRule) bool {
	resolved, err := resolveVanished(cwd, true)
	if err != nil {
		return true
	}
	for dir := resolved; ; {
		if mayBeProject(dir) {
			// the nearest marker decides: this repo's own checkout (the repo
			// root, a linked worktree of it) holds nothing foreign above it
			own, err := withinRepo(repoRoot, dir, rule)
			return err != nil || !own
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// OtherProjectRecords returns where each record begins, among the records of
// the Claude transcript at path that lie in [from, to), whose cwd stands
// outside the repository at repoRoot and inside another project
// (inOtherProject). Capture passes over exactly these: a session that began in
// the repo stays one session wherever it cds (ValidateRead), but another
// project's turns never reach this repo's team-visible Ledger, and capture
// resumes when the session comes back. released judges as a person's release
// does (releaseRule), where a clone nested in the repo that is no Ox project
// counts as the repo's own.
//
// A line with no cwd, or one that is not JSON, names no place and is kept:
// every capture path has already refused a read whose turn lacks a valid cwd.
// A cwd that cannot be judged right now is an error, as it is for the checks,
// so the caller retries instead of keeping or dropping a turn it cannot place.
func OtherProjectRecords(path, repoRoot string, from, to int64, released bool) (map[int64]bool, error) {
	if to <= from {
		return nil, nil
	}
	rule := captureRule
	if released {
		rule = releaseRule
	}
	repoRoot, err := resolveVanished(filepath.Clean(repoRoot), false)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve Claude source repository root: %s", ErrUncheckable, err.Error())
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open Claude source: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only

	other := make(map[string]bool) // by cwd
	var skipped map[int64]bool
	r := bufio.NewReaderSize(io.NewSectionReader(f, from, to-from), 64<<10)
	for at := from; ; {
		// no line cap: a line holding a screenshot can pass 1 MiB
		line, readErr := r.ReadBytes('\n')
		start := at
		at += int64(len(line))
		var meta struct {
			Cwd string `json:"cwd"`
		}
		if len(line) > 0 && json.Unmarshal(line, &meta) == nil && meta.Cwd != "" {
			skip, judged := other[meta.Cwd]
			if !judged {
				verdict, judgeErr := judgeCwd(repoRoot, meta.Cwd, rule)
				if verdict == cwdUnknown {
					return nil, judgeErr
				}
				skip = verdict == cwdForeign && inOtherProject(repoRoot, meta.Cwd, rule)
				other[meta.Cwd] = skip
			}
			if skip {
				if skipped == nil {
					skipped = make(map[int64]bool)
				}
				skipped[start] = true
			}
		}
		if errors.Is(readErr, io.EOF) {
			return skipped, nil
		}
		if readErr != nil {
			return nil, fmt.Errorf("read Claude source: %w", readErr)
		}
	}
}

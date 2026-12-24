package claudesource

import (
	"bufio"
	"bytes"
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
	if _, err := os.Lstat(resolved); err != nil {
		// deleted or moved since the turn ran: its markers went with it, so
		// finding none now says nothing about whether it was a checkout then.
		// Nothing recorded at the time says it was a plain folder, so it
		// counts as another project's, like a marker that cannot be read.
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
// the Claude transcript at path that lie in [from, to), that stand outside the
// repository at repoRoot and inside another project (inOtherProject). Capture
// passes over exactly these: a session that began in the repo stays one
// session wherever it cds (ValidateRead), but another project's turns never
// reach this repo's team-visible Ledger, and capture resumes when the session
// comes back. released judges as a person's release does (releaseRule), where
// a clone nested in the repo that is no Ox project counts as the repo's own.
//
// A record stands at its cwd. One with none of its own (the ai-title Claude
// Code rewrites as the work changes, bookkeeping records) stands where the
// session last stood: the newest record before it that has one, looked for
// before from too (cwdBefore). A title revised during an excursion names that
// project's work, so it is passed over with the excursion's turns. With no
// such record anywhere behind it, the next record with a cwd decides; with
// none at all, or when the look behind gives up before the top of the file,
// it is passed over: a lost title costs a name, a kept one could disclose
// another project's work. The look behind runs only for such records at the
// start of the read: a read that opens on a turn naming its own cwd never
// depends on a folder the session left before it, which may since have become
// impossible to look at. A line that is not JSON names no place and is kept:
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
	judge := func(cwd string) (bool, error) {
		if skip, judged := other[cwd]; judged {
			return skip, nil
		}
		verdict, judgeErr := judgeCwd(repoRoot, cwd, rule)
		if verdict == cwdUnknown {
			return false, judgeErr
		}
		skip := verdict == cwdForeign && inOtherProject(repoRoot, cwd, rule)
		other[cwd] = skip
		return skip, nil
	}
	var skipped map[int64]bool
	skip := func(start int64) {
		if skipped == nil {
			skipped = make(map[int64]bool)
		}
		skipped[start] = true
	}
	// where the session stands: placed once a record with a cwd is met
	inOther, placed := false, false
	var unplaced []int64 // records with no cwd met before the session was placed
	// placeOpening decides the records with no cwd that open the read, once one
	// with a cwd is met (next says whether it is another project's; hasNext is
	// false at the end of the read). Where the session stood before from
	// decides; failing that, next does, but only when nothing at all came
	// before: a look behind that gave up at its bound knows nothing of where
	// the session stood, and a later turn in the repo must not vouch for them.
	placeOpening := func(next, hasNext bool) error {
		if len(unplaced) == 0 {
			return nil
		}
		cwd, exhausted, err := cwdBefore(f, from)
		if err != nil {
			return fmt.Errorf("read Claude source: %w", err)
		}
		pass := true
		switch {
		case cwd != "":
			if pass, err = judge(cwd); err != nil {
				return err
			}
		case !exhausted && hasNext:
			pass = next
		}
		if pass {
			for _, s := range unplaced {
				skip(s)
			}
		}
		unplaced = nil
		return nil
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, from, to-from), 64<<10)
	for at := from; ; {
		// no line cap: a line holding a screenshot can pass 1 MiB
		line, readErr := r.ReadBytes('\n')
		start := at
		at += int64(len(line))
		var meta struct {
			Cwd string `json:"cwd"`
		}
		if len(line) > 0 && json.Unmarshal(line, &meta) == nil {
			switch {
			case meta.Cwd != "":
				if inOther, err = judge(meta.Cwd); err != nil {
					return nil, err
				}
				if !placed {
					if err := placeOpening(inOther, true); err != nil {
						return nil, err
					}
					placed = true
				}
				if inOther {
					skip(start)
				}
			case !placed:
				unplaced = append(unplaced, start)
			case inOther:
				skip(start)
			}
		}
		if errors.Is(readErr, io.EOF) {
			if err := placeOpening(false, false); err != nil {
				return nil, err
			}
			return skipped, nil
		}
		if readErr != nil {
			return nil, fmt.Errorf("read Claude source: %w", readErr)
		}
	}
}

// OtherProjectLines is OtherProjectRecords for an Amp sidecar, where ox's own
// plugin stamps every line with its cwd. So each line answers for itself, and
// one without a cwd, written by an older plugin, is kept as it was before.
func OtherProjectLines(path, repoRoot string, from, to int64, released bool) (map[int64]bool, error) {
	rule := captureRule
	if released {
		rule = releaseRule
	}
	repoRoot, err := resolveVanished(filepath.Clean(repoRoot), false)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve source repository root: %s", ErrUncheckable, err.Error())
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open Amp sidecar: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only

	other := make(map[string]bool) // by cwd
	skipped := make(map[int64]bool)
	r := bufio.NewReaderSize(io.NewSectionReader(f, from, to-from), 64<<10)
	for at := from; ; {
		line, readErr := r.ReadBytes('\n')
		start := at
		at += int64(len(line))
		var meta struct {
			Cwd string `json:"cwd"`
		}
		if json.Unmarshal(line, &meta) == nil && meta.Cwd != "" {
			skip, judged := other[meta.Cwd]
			if !judged {
				verdict, err := judgeCwd(repoRoot, meta.Cwd, rule)
				if verdict == cwdUnknown {
					return nil, err
				}
				skip = verdict == cwdForeign && inOtherProject(repoRoot, meta.Cwd, rule)
				other[meta.Cwd] = skip
			}
			if skip {
				skipped[start] = true
			}
		}
		if errors.Is(readErr, io.EOF) {
			return skipped, nil
		}
		if readErr != nil {
			return nil, fmt.Errorf("read Amp sidecar: %w", readErr)
		}
	}
}

// maxStandingLookBehind bounds how far before a read cwdBefore looks for the
// session's last place. Claude Code stamps a cwd on every turn, so it is
// almost always the record just before; 8 MiB still reaches past a turn
// carrying pasted screenshots. Past it, where the session stood is unknown,
// and the records that needed it are passed over (OtherProjectRecords).
const maxStandingLookBehind = 8 << 20

// cwdBefore returns the cwd of the newest record that ends at or before
// offset, a record boundary, and has one. With none, exhausted tells the two
// reasons apart: false when the search reached the top of the file (nothing
// before names a place), true when it gave up after maxStandingLookBehind
// bytes (something before may, unread). It reads backward in growing steps,
// parsing only whole lines that name a cwd.
func cwdBefore(f io.ReaderAt, offset int64) (cwd string, exhausted bool, err error) {
	step := int64(64 << 10)
	var buf []byte // [pos, offset) minus the lines already looked at; whole lines but the first
	for pos := offset; pos > 0; step *= 2 {
		if offset-pos >= maxStandingLookBehind {
			return "", true, nil
		}
		n := min(step, pos, maxStandingLookBehind-(offset-pos))
		pos -= n
		chunk := make([]byte, n, n+int64(len(buf)))
		if _, err := f.ReadAt(chunk, pos); err != nil {
			return "", false, err
		}
		buf = append(chunk, buf...)
		for len(buf) > 0 {
			body := bytes.TrimSuffix(buf, []byte{'\n'})
			i := bytes.LastIndexByte(body, '\n')
			if i < 0 && pos > 0 {
				break // the line may begin before pos
			}
			line := body[i+1:]
			if bytes.Contains(line, []byte(`"cwd"`)) {
				var meta struct {
					Cwd string `json:"cwd"`
				}
				if json.Unmarshal(line, &meta) == nil && meta.Cwd != "" {
					return meta.Cwd, false, nil
				}
			}
			buf = buf[:i+1]
		}
	}
	return "", false, nil
}

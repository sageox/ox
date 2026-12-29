// Package claudesource verifies that Claude's native JSONL belongs to one repo.
package claudesource

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

// ErrUntrustedSource means a complete record proves the source cannot belong
// to this recording. It should be preserved locally, not retried or uploaded.
var ErrUntrustedSource = errors.New("claude source has untrusted ownership")

// ErrUncheckable means ownership cannot be decided right now: a directory the
// session visited cannot be resolved, or the source changed while it was read.
// It proves nothing about the recording, so callers retry or, for a capture
// already validated batch by batch, finalize it anyway.
var ErrUncheckable = errors.New("claude source ownership cannot be checked")

// ErrSourceGone means the native session file itself no longer exists. It is
// distinct from a vanished directory the session once visited, which is judged
// by where it stood.
var ErrSourceGone = errors.New("claude source file is gone")

// ErrSourceChanged means the file passed its ownership and session checks but
// is not the file the caller saw before reading it: replaced at the same path,
// rewritten, or shrunk. It is always also ErrUncheckable. Unlike an ownership
// failure, reading it again once it settles can succeed.
var ErrSourceChanged = errors.New("claude source changed while it was read")

// errNonCanonicalCwd marks a vanished cwd whose text cannot be trusted to name a
// place: Claude records canonical paths, so one with "..", "." or doubled
// separators was not written by it.
var errNonCanonicalCwd = errors.New("cwd is not in canonical form")

// ForeignCwdReason is the text an ErrUntrustedSource carries when the session
// worked somewhere that may hold another project's work. It survives the
// adapter's process boundary as text, where errors.Is cannot follow it.
const ForeignCwdReason = "cwd outside repo"

// GoneCwdNote follows a ForeignCwdReason whose folder no longer exists, so a
// coworker does not go looking for it. It is refused for where it stood.
const GoneCwdNote = "which no longer exists"

// ownershipRule says whether a git clone nested in the repo counts as the repo's own.
type ownershipRule int

const (
	// captureRule applies to everything ox does on its own: a clone nested in the
	// repository is another project, whatever the repository's .gitignore says.
	// No rule in a file decides that another repository's turns go into this
	// repository's shared Ledger.
	captureRule ownershipRule = iota
	// releaseRule applies only to a person's explicit
	// 'ox agent <id> session recover --release-quarantine': a clone nested in the
	// repository counts as the repository's own, because the person chose to
	// publish its work here (sageox/ox#2083). A clone that is an Ox project has its
	// own Ledger and still does not count.
	releaseRule
)

// Validate checks every complete native record before discovery or final upload.
// A partial trailing record is left for the next read, like the native reader.
func Validate(path, repoRoot, sessionID string) error {
	return validate(path, repoRoot, sessionID, 0, true, captureRule)
}

// Snapshot records the native file identity before a separate adapter process
// reads it. Comparing after validation prevents validating a replacement file
// while importing entries read from the previous one.
func Snapshot(path string) (os.FileInfo, error) { return os.Stat(path) }

// Recording is what a read's ownership check knows of the recording the read
// is for.
type Recording struct {
	// Start is where the recording began in the file: only a turn of the
	// conversation from there on can show it stood in the repo before a read.
	Start int64
	// StoodInRepo is an earlier capture's proof, kept on the recording, that
	// one of its own turns stood in the repo. It outlives the bytes that showed
	// it: a transcript truncated or replaced since holds no such turn, and the
	// session's later turns outside the repo are still its own.
	StoodInRepo bool
}

// ValidateRead checks ownership and that the path still names the read source.
// Growth on the same inode is normal while Claude appends; a rewrite or
// replacement is not, so callers retry rather than attribute unchecked bytes.
func ValidateRead(path, repoRoot, sessionID string, rec Recording, offset int64, full bool, before os.FileInfo) error {
	return validateRead(path, repoRoot, sessionID, rec, offset, full, before, captureRule)
}

// Report is what a check saw that did not stop it. Both counts are of records
// after the recording's conversation had already stood in the repository.
type Report struct {
	// OutsideRepo counts the records whose cwd stood outside the repository and
	// outside any other project (a parent folder, /tmp): the session's own
	// turns after a cd elsewhere, which are captured like any other.
	OutsideRepo int
	// FirstOutside names the first such cwd, and when the session stood there.
	FirstOutside string
	// InOtherProject counts the records whose cwd stood inside another project
	// (another checkout, another Ox project): that project's work, which
	// capture passes over record by record (OtherProjectRecords).
	InOtherProject int
	// StoodInRepo says the check found the recording had stood in the repo:
	// told so (Recording.StoodInRepo), or shown it by one of its own turns.
	// Capture keeps it on the recording with the cursor it commits.
	StoodInRepo bool
}

// ValidateReadReport is ValidateRead that also reports the turns outside the
// repository it accepted, so capture can say so.
func ValidateReadReport(path, repoRoot, sessionID string, rec Recording, offset int64, full bool, before os.FileInfo) (Report, error) {
	return validateReadReport(path, repoRoot, sessionID, rec, offset, full, before, captureRule)
}

func validateRead(path, repoRoot, sessionID string, rec Recording, offset int64, full bool, before os.FileInfo, rule ownershipRule) error {
	_, err := validateReadReport(path, repoRoot, sessionID, rec, offset, full, before, rule)
	return err
}

func validateReadReport(path, repoRoot, sessionID string, rec Recording, offset int64, full bool, before os.FileInfo, rule ownershipRule) (Report, error) {
	var report Report
	var err error
	if full {
		report, err = validateReport(path, repoRoot, sessionID, Recording{StoodInRepo: rec.StoodInRepo}, 0, true, rule)
	} else {
		report, err = validateReport(path, repoRoot, sessionID, rec, offset, false, rule)
	}
	if err != nil {
		return report, err
	}
	after, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return report, fmt.Errorf("%w: %w", ErrSourceGone, err)
	}
	if err != nil {
		return report, err
	}
	if before == nil || !os.SameFile(before, after) || after.Size() < before.Size() ||
		(after.Size() == before.Size() && !after.ModTime().Equal(before.ModTime())) {
		return report, fmt.Errorf("%w: %w; retry without advancing cursor", ErrUncheckable, ErrSourceChanged)
	}
	return report, nil
}

// ValidateRecorded checks the part of a native file a recording can have
// captured: everything from rec.Start, where the recording began. Turns before
// it were never imported, so a directory visited then says nothing about this
// recording. A recording that began at the top of the file also requires the
// file to carry repository metadata at all, unless rec.StoodInRepo already
// proves the recording stood there: a stop or finalize after the transcript
// was truncated must judge the recording as its live capture did.
func ValidateRecorded(path, repoRoot, sessionID string, rec Recording, before os.FileInfo) error {
	return validateRead(path, repoRoot, sessionID, rec, rec.Start, rec.Start <= 0, before, captureRule)
}

// ValidateRecordedForRelease is ValidateRecorded for a person's explicit release
// of a held-back recording, and for nothing else. It also counts as the
// repository's own a git clone nested in it that is not an Ox project (see
// releaseRule). It asks git nothing.
func ValidateRecordedForRelease(path, repoRoot, sessionID string, startOffset int64, before os.FileInfo) error {
	return validateRead(path, repoRoot, sessionID, Recording{Start: startOffset}, startOffset, startOffset <= 0, before, releaseRule)
}

// ValidateFrom checks only records read since offset before they are written to
// raw.jsonl. Discovery verifies the prefix, and finalization rechecks the whole
// file; a cursor alone cannot prove that the native file was not rewritten.
func ValidateFrom(path, repoRoot, sessionID string, offset int64) error {
	return validate(path, repoRoot, sessionID, offset, false, captureRule)
}

// ValidateStartedAt checks what a recording with no start boundary in this file,
// only the time it began, can have captured: the records from RecordingStart
// on, as ValidateRecorded checks them from a boundary. A conversation resumed
// from another folder holds that folder's turns before then, which the
// recording never imports. A recording that began at the top of the file, or a
// zero startedAt, gets the whole-file check.
func ValidateStartedAt(path, repoRoot, sessionID string, startedAt time.Time) error {
	start, err := RecordingStart(path, startedAt)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrSourceGone, err)
	}
	if err != nil {
		return err
	}
	return validate(path, repoRoot, sessionID, start, start <= 0, captureRule)
}

// RecordingStart returns where a recording that began at startedAt starts in
// the Claude transcript at path: at the first complete record stamped after
// startedAt, or past the last complete record when none is yet. It is 0, the
// top of the file, when no record is stamped at or before startedAt (the
// recording began before anything was stamped) and for the zero time. Records
// with no timestamp (titles, bookkeeping) decide nothing: they fall on
// whichever side of the start the stamped records around them put it.
func RecordingStart(path string, startedAt time.Time) (int64, error) {
	if startedAt.IsZero() {
		return 0, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }() // read-only

	// no line cap: a line holding a screenshot can pass 1 MiB, and stopping at
	// it would start the recording there
	reader := bufio.NewReaderSize(f, 64<<10)
	var offset int64
	stampedBefore := false
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			break // a record still being written is not complete
		}
		if err != nil {
			return 0, err
		}
		var record struct {
			Timestamp string `json:"timestamp"`
		}
		if json.Unmarshal(line, &record) == nil {
			if at, err := time.Parse(time.RFC3339Nano, record.Timestamp); err == nil {
				if at.After(startedAt) {
					break
				}
				stampedBefore = true
			}
		}
		offset += int64(len(line))
	}
	if !stampedBefore {
		return 0, nil
	}
	return offset, nil
}

// validate checks from offset, which is where the recording began or a point
// no earlier turn may vouch for: the check judges the session by its own
// records from there.
func validate(path, repoRoot, sessionID string, offset int64, requireInitialIdentity bool, rule ownershipRule) error {
	_, err := validateReport(path, repoRoot, sessionID, Recording{Start: offset}, offset, requireInitialIdentity, rule)
	return err
}

func validateReport(path, repoRoot, sessionID string, rec Recording, offset int64, requireInitialIdentity bool, rule ownershipRule) (Report, error) {
	var report Report
	if !filepath.IsAbs(repoRoot) {
		return report, fmt.Errorf("claude source repository root must be absolute")
	}
	// A workspace that has since been archived or deleted is placed where it
	// stood, like a deleted cwd: its absence is not a reason to stop checking.
	repoRoot, err := resolveVanished(filepath.Clean(repoRoot), false)
	if err != nil {
		// the cause is quoted as text on purpose: wrapping it would carry
		// fs.ErrNotExist (or a permission error) up as if the native file were gone
		return report, fmt.Errorf("%w: resolve Claude source repository root: %s", ErrUncheckable, err.Error())
	}
	fileID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if sessionID != "" && fileID != sessionID {
		return report, fmt.Errorf("%w: session ID does not match filename", ErrUntrustedSource)
	}

	seenCwd, seenID := false, false
	// a shared notes folder says nothing about whose session this is, so it can
	// only ride along with a session that also stood in the repo
	neutralCwd := ""
	// Claude Code writes a resumed or forked conversation to a new file named
	// for its new session ID, and opens it with a copy of the conversation it
	// continues, whose records keep the earlier session's ID. Another ID is
	// therefore allowed only in that leading block: once a record carries the
	// file's own ID, a different one means the file mixes sessions. A scan from
	// an offset cannot see where the block ended, so it allows none.
	inherited, sawInherited := offset == 0, false
	checkedCwd := make(map[string]cwdVerdict)
	otherProject := make(map[string]bool) // by foreign cwd
	// Ownership is decided where the recording began: once one of its own turns
	// has stood in the repo, a later cd is the same person's session and never
	// stops its capture. A turn in a folder of no project (a parent folder,
	// /tmp) is captured; one inside another project (another checkout, another
	// Ox project) is that project's work, kept out of this repo's Ledger record
	// by record (OtherProjectRecords) without holding back the rest. Before
	// then, a turn outside the repo is refused as always: the session began
	// elsewhere, or the file opens with turns a resumed conversation brought
	// from another folder. stoodInRepo is learned from this scan, or once, from
	// the recording's own records before offset (never an earlier recording's
	// in the same file), when the scan starts past them and meets a turn
	// outside the repo, or from the recording itself (Recording.StoodInRepo),
	// when an earlier capture saw it in a transcript since truncated. A
	// person's release (releaseRule) has no such allowance: it widens nothing
	// an automatic check would refuse.
	stoodInRepo := rule == captureRule && rec.StoodInRepo
	lookedBack := stoodInRepo || offset <= rec.Start
	var lookBackErr error
	// ownershipErr is proof the source is foreign and ends the scan. A cwd that
	// cannot be checked only defers: the scan goes on, because a later turn may
	// still prove the session crossed repositories.
	var ownershipErr, deferredErr error
	_, _, _, err = adapterruntime.TailJSONLWithStats(path, offset, func(line []byte) ([]adapterprotocol.RawEntry, error) {
		if ownershipErr != nil {
			return nil, nil
		}
		var meta struct {
			Type      string          `json:"type"`
			Cwd       json.RawMessage `json:"cwd"`
			SessionID json.RawMessage `json:"sessionId"`
			Timestamp json.RawMessage `json:"timestamp"`
		}
		if err := json.Unmarshal(line, &meta); err != nil {
			// The adapter skips malformed JSON too. Rejecting the entire file
			// would strand all later, valid turns after a single torn line.
			return nil, nil
		}
		var cwd, id string
		if len(meta.Cwd) > 0 && string(meta.Cwd) != "null" {
			// a cwd is where a process stood, so it is absolute; a relative one
			// is malformed metadata, never a folder a later turn may cd to
			if err := json.Unmarshal(meta.Cwd, &cwd); err != nil || cwd == "" || !filepath.IsAbs(cwd) {
				ownershipErr = fmt.Errorf("%w: invalid cwd metadata", ErrUntrustedSource)
				return nil, nil
			}
		}
		if len(meta.SessionID) > 0 && string(meta.SessionID) != "null" {
			if err := json.Unmarshal(meta.SessionID, &id); err != nil || id == "" {
				ownershipErr = fmt.Errorf("%w: invalid session ID metadata", ErrUntrustedSource)
				return nil, nil
			}
		}
		switch {
		case id == "":
		case id == fileID:
			inherited, seenID = false, true
		case inherited:
			sawInherited = true
		default:
			ownershipErr = fmt.Errorf("%w: session ID changed", ErrUntrustedSource)
			return nil, nil
		}
		if cwd != "" {
			verdict, checked := checkedCwd[cwd]
			if !checked {
				var judgeErr error
				verdict, judgeErr = judgeCwd(repoRoot, cwd, rule)
				checkedCwd[cwd] = verdict
				if verdict == cwdUnknown && deferredErr == nil {
					deferredErr = judgeErr
				}
			}
			// classified apart from the verdict: the look back (stoodInRepoBefore)
			// caches verdicts too, and a cwd it judged first must still count as
			// another project's when it is one
			if _, classified := otherProject[cwd]; verdict == cwdForeign && !classified {
				otherProject[cwd] = inOtherProject(repoRoot, cwd, rule)
			}
			switch verdict {
			case cwdForeign:
				if rule == captureRule && !stoodInRepo && !lookedBack {
					lookedBack = true
					stoodInRepo, lookBackErr = stoodInRepoBefore(path, repoRoot, fileID, rec.Start, offset, rule, checkedCwd)
				}
				if rule == captureRule && !stoodInRepo && lookBackErr != nil {
					// where the session began cannot be told right now: retry
					// rather than hold back a session that may be this repo's
					if deferredErr == nil {
						deferredErr = lookBackErr
					}
					return nil, nil
				}
				where := describeCwd(cwd, meta.Timestamp)
				if rule == captureRule && stoodInRepo {
					if otherProject[cwd] {
						report.InOtherProject++
					} else {
						report.OutsideRepo++
						if report.FirstOutside == "" {
							report.FirstOutside = where
						}
					}
					break
				}
				if _, statErr := os.Lstat(cwd); errors.Is(statErr, fs.ErrNotExist) {
					where += ", " + GoneCwdNote
				}
				ownershipErr = fmt.Errorf("%w: %s: %s", ErrUntrustedSource, ForeignCwdReason, where)
				return nil, nil
			case cwdOwned:
				seenCwd = true
				if id == fileID {
					stoodInRepo = true
				}
			case cwdNeutral:
				if neutralCwd == "" {
					neutralCwd = describeCwd(cwd, meta.Timestamp)
				}
			}
		}
		if (meta.Type == "user" || meta.Type == "assistant") && (cwd == "" || id == "") {
			ownershipErr = fmt.Errorf("%w: turn has missing ownership metadata", ErrUntrustedSource)
		}
		return nil, nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return report, fmt.Errorf("%w: %w", ErrSourceGone, err)
	}
	if err != nil {
		return report, err
	}
	if ownershipErr != nil {
		return report, ownershipErr
	}
	if deferredErr != nil {
		return report, deferredErr
	}
	if sawInherited && !seenID {
		// a copy with nothing after it may be the start of a resumed session,
		// or another session's file under this name: wait for a turn of its own
		return report, fmt.Errorf("claude source holds only the conversation it continues")
	}
	// a recording already shown to have stood in the repo needs no turn of
	// this file to show it again: a truncated transcript may hold none
	knownOwned := rule == captureRule && rec.StoodInRepo
	if requireInitialIdentity && !seenCwd && !knownOwned && neutralCwd != "" {
		return report, fmt.Errorf("%w: %s: %s, and never in the repo", ErrUntrustedSource, ForeignCwdReason, neutralCwd)
	}
	if requireInitialIdentity && ((!seenCwd && !knownOwned) || (sessionID != "" && !seenID)) {
		return report, fmt.Errorf("claude source has invalid or missing repository metadata")
	}
	report.StoodInRepo = stoodInRepo
	return report, nil
}

// stoodInRepoBefore reports whether a turn of the conversation in path (one
// carrying the file's own session ID) stood in the repository in the complete
// records that end at or before end. It stops at the first such turn, so a
// check deep in a long transcript reads only up to where the session began,
// and it parses only lines that name the file's ID: a resumed conversation's
// copied turns, which carry the earlier session's ID, are skipped unparsed.
// Its error is set only when it found no such turn and a directory it met
// could not be judged, or the file could not be read.
func stoodInRepoBefore(path, repoRoot, fileID string, from, end int64, rule ownershipRule, checkedCwd map[string]cwdVerdict) (bool, error) {
	if end <= from {
		return false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }() // read-only

	needle := []byte(strconv.Quote(fileID))
	reader := bufio.NewReaderSize(io.NewSectionReader(f, from, end-from), 64<<10)
	var uncheckable error
	for {
		// no line cap: a line holding a screenshot can pass 1 MiB
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return false, uncheckable // a record cut by end is not complete
		}
		if err != nil {
			return false, err
		}
		if !bytes.Contains(line, needle) {
			continue
		}
		var meta struct {
			Cwd       string `json:"cwd"`
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(line, &meta) != nil || meta.SessionID != fileID || meta.Cwd == "" {
			continue
		}
		verdict, checked := checkedCwd[meta.Cwd]
		var judgeErr error
		if !checked {
			verdict, judgeErr = judgeCwd(repoRoot, meta.Cwd, rule)
			checkedCwd[meta.Cwd] = verdict
		}
		if verdict == cwdUnknown && uncheckable == nil {
			// a verdict the forward scan cached as unknown is just as unknown
			// here: where the session stood cannot be told, so the check retries
			// rather than hold back a session that may have stood in the repo
			uncheckable = judgeErr
			if uncheckable == nil {
				uncheckable = fmt.Errorf("%w: cannot verify Claude source cwd %q", ErrUncheckable, meta.Cwd)
			}
		}
		if verdict == cwdOwned {
			return true, nil
		}
	}
}

type cwdVerdict int

const (
	cwdUnknown cwdVerdict = iota
	cwdOwned
	cwdForeign
	cwdNeutral // a shared notes folder: it is no project, so it holds no one else's work
)

// describeCwd names a cwd and, when the record carries a valid one, when the
// session first stood there, so a coworker can find the turn in the transcript.
// Both reach a terminal, so neither is printed raw.
func describeCwd(cwd string, timestamp json.RawMessage) string {
	var stamp string
	_ = json.Unmarshal(timestamp, &stamp)
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return strconv.Quote(cwd)
	}
	return fmt.Sprintf("%q (first at %s)", cwd, at.Format(time.RFC3339Nano))
}

// judgeCwd decides whether a directory a session visited lies inside the repo.
// The error is set only for cwdUnknown.
func judgeCwd(repoRoot, cwd string, rule ownershipRule) (cwdVerdict, error) {
	// A directory the session visited may be gone by now (a build directory, an
	// archived workspace). Where it stood is still decidable, so it is judged by
	// its resolved location; only a path that cannot be resolved at all defers,
	// rather than permanently quarantining an uncheckable filesystem state.
	resolved, err := resolveVanished(cwd, true)
	if errors.Is(err, errNonCanonicalCwd) {
		return cwdForeign, nil
	}
	if err != nil {
		return cwdUnknown, fmt.Errorf("%w: cannot verify Claude source cwd: %s", ErrUncheckable, err.Error())
	}
	inside, err := withinRepo(repoRoot, resolved, rule)
	if err != nil {
		// a marker that cannot be looked at (a directory that is readable but not
		// searchable, an I/O error) proves nothing about ownership: defer
		return cwdUnknown, fmt.Errorf("%w: cannot verify Claude source cwd: %s", ErrUncheckable, err.Error())
	}
	if inside {
		return cwdOwned, nil
	}
	if InSharedNotesFolder(resolved) {
		return cwdNeutral, nil
	}
	return cwdForeign, nil
}

// projectMarkers name what makes a directory a project of its own: a git
// checkout of any kind, or an initialized Ox project.
var projectMarkers = []string{".git", filepath.Join(".sageox", "config.json"), filepath.Join(".sageox", "config.yaml")}

// sharedNotesRoot names the folder where the Claude desktop app keeps the notes
// that sessions it starts from one another share: one subfolder per session,
// inside the app's own data folder. A variable so tests can point it elsewhere.
var sharedNotesRoot = func() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "Claude", "side-session-notes"), nil
}

// InSharedNotesFolder reports whether dir, absolute and symlink-resolved, lies
// inside one of the Claude desktop app's shared notes folders. The app adds
// that folder to a session as a second working directory, so a session can end
// up standing in it without having crossed into another repository.
//
// It is the only folder outside the repo that counts as neutral. Any folder
// with no project markers would also cover it, but an unmarked folder says
// nothing about whether its owner agreed to share it with this repo's team, and
// a project whose markers are missing or unreadable would pass as one. A known
// place fails the safe way: a folder it does not name keeps the session on this
// machine instead of uploading someone else's work.
func InSharedNotesFolder(dir string) bool {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return false
	}
	root, err := sharedNotesRoot()
	if err != nil {
		return false
	}
	// resolved like dir was, and by where it stands when the app has not made it yet
	if root, err = resolveVanished(root, false); err != nil {
		return false
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	// Walk from dir up to the notes root, the root included, by counting steps:
	// on a filesystem that ignores case the two spellings may never compare
	// equal, and a walk that waits for them to would not end.
	for d, left := dir, strings.Count(rel, string(os.PathSeparator))+2; left > 0; d, left = filepath.Dir(d), left-1 {
		// a checkout or Ox project put inside a notes folder is still a project
		if mayBeProject(d) {
			return false
		}
		// dir is resolved, so a link left in it is one that could not be
		// followed: where it led cannot be looked at, so it is not vouched for
		if info, err := os.Lstat(d); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

// mayBeProject reports whether dir is a checkout or an Ox project, or cannot be
// looked at closely enough to rule that out.
func mayBeProject(dir string) bool {
	for _, marker := range projectMarkers {
		if _, err := os.Lstat(filepath.Join(dir, marker)); !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

// resolveVanished resolves symlinks in the longest prefix of path that still
// exists and re-attaches the part that does not, so a deleted directory is
// placed where it stood rather than left unknown. With strict set, a vanished
// part that is not written in canonical form is refused: lexical text can only
// stand in for a place when it is unambiguous.
func resolveVanished(path string, strict bool) (string, error) {
	if !filepath.IsAbs(path) {
		return path, nil // withinRepo refuses relative paths
	}
	// resolve the path as written: EvalSymlinks follows ".." physically, which
	// cleaning it first would not
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if strict && path != filepath.Clean(path) {
		return "", errNonCanonicalCwd
	}
	var vanished []string
	for dir := filepath.Clean(path); ; {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			for i := len(vanished) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, vanished[i])
			}
			return resolved, nil
		}
		parent := filepath.Dir(dir)
		if !errors.Is(err, fs.ErrNotExist) || parent == dir {
			return "", err
		}
		if _, statErr := os.Lstat(dir); statErr == nil {
			// the entry exists but leads nowhere: a symlink whose target is gone
			// says nothing about where the session actually stood
			return "", err
		}
		vanished = append(vanished, filepath.Base(dir))
		dir = parent
	}
}

// withinRepo reports whether cwd, already symlink-resolved, lies inside
// repoRoot, or inside another checkout of the same repository, and outside any
// nested repository.
func withinRepo(repoRoot, cwd string, rule ownershipRule) (bool, error) {
	if !filepath.IsAbs(cwd) {
		return false, nil
	}
	root := repoRoot
	if !isWithin(repoRoot, cwd) {
		other, err := checkoutContaining(repoRoot, cwd)
		if err != nil || other == "" {
			return false, err
		}
		root = other
	}
	return outsideNestedRepos(repoRoot, root, cwd, rule)
}

func isWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// checkoutContaining returns the checkout of repoRoot's repository, other than
// repoRoot, that holds cwd: a linked worktree outside the main checkout (such
// as one under ~/.claude-worktrees or beside the repo), or the main checkout
// when repoRoot is a linked worktree. Git's own registry in the common dir
// names them, so a worktree that has since been deleted still counts, as it
// does for 'ox session import'. A checkout that still exists must point back
// at this repository. "" means no checkout of this repository holds cwd.
func checkoutContaining(repoRoot, cwd string) (string, error) {
	commonDir, ok, err := gitCommonDir(repoRoot)
	if err != nil || !ok {
		return "", err
	}
	type checkout struct {
		root string
		main bool
	}
	var checkouts []checkout
	if filepath.Base(commonDir) == ".git" {
		checkouts = append(checkouts, checkout{root: filepath.Dir(commonDir), main: true})
	}
	entries, err := os.ReadDir(filepath.Join(commonDir, "worktrees"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	for _, entry := range entries {
		registry := filepath.Join(commonDir, "worktrees", entry.Name())
		data, readErr := os.ReadFile(filepath.Join(registry, "gitdir"))
		if errors.Is(readErr, fs.ErrNotExist) {
			continue
		}
		if readErr != nil {
			return "", readErr
		}
		dotGit := strings.TrimSpace(string(data))
		if dotGit == "" {
			continue
		}
		// git 2.48+ (--relative-paths) records it relative to the registry dir
		if !filepath.IsAbs(dotGit) {
			dotGit = filepath.Join(registry, dotGit)
		}
		checkouts = append(checkouts, checkout{root: filepath.Dir(filepath.Clean(dotGit))})
	}

	best := ""
	for _, c := range checkouts {
		root, resolveErr := resolveVanished(c.root, false)
		if resolveErr != nil || root == repoRoot || !isWithin(root, cwd) || len(root) <= len(best) {
			continue
		}
		if _, statErr := os.Lstat(root); statErr == nil {
			if owned, ownErr := checkoutOfRepo(repoRoot, commonDir, root, c.main); ownErr != nil {
				return "", ownErr
			} else if !owned {
				continue
			}
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return "", statErr
		}
		best = root
	}
	return best, nil
}

// checkoutOfRepo reports whether the existing directory root is still the
// checkout git's registry says it is: the main checkout whose .git directory
// is the common dir, or a linked worktree whose .git file points back into it.
func checkoutOfRepo(repoRoot, commonDir, root string, main bool) (bool, error) {
	if !main {
		info, err := os.Lstat(filepath.Join(root, ".git"))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.IsDir() {
			// a clone now stands where the worktree was registered
			return false, nil
		}
		owner, err := classifyGitlink(repoRoot, root)
		return owner == ownWorktree, err
	}
	dotGit, err := filepath.EvalSymlinks(filepath.Join(root, ".git"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return dotGit == commonDir, nil
}

// outsideNestedRepos reports whether nothing between cwd and root, a checkout
// of repoRoot's repository that holds cwd, makes cwd part of another project.
func outsideNestedRepos(repoRoot, root, cwd string, rule ownershipRule) (bool, error) {
	// A nested clone, another repository's worktree, or an initialized Ox project
	// owns its own ledger; containment in the parent's filesystem tree does not
	// imply ownership. A linked worktree of this repo (where Claude Code desktop
	// runs sessions, under .claude/worktrees) is this repo checked out again. Only
	// "not there" counts as absence: any other failure to look (EACCES, I/O) is an
	// error, because a marker that cannot be seen cannot be ruled out.
	for dir := cwd; dir != root; {
		for _, marker := range projectMarkers {
			info, err := os.Lstat(filepath.Join(dir, marker))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return false, fmt.Errorf("inspect %s: %w", filepath.Join(dir, marker), err)
			}
			// A clone nested in the repository is another project at capture, even
			// one the repository's .gitignore covers. Only a person's release counts
			// it as this repo's (see releaseRule), and never one that is an Ox project.
			if marker == ".git" && info.IsDir() && rule == releaseRule {
				ox, oxErr := hasOxConfig(dir)
				if oxErr != nil {
					return false, oxErr
				}
				if !ox {
					break // released into this repo, like a linked worktree of it
				}
			}
			// a submodule or linked worktree of this repo has a .git file that
			// points back into this repo's own git dir
			if marker == ".git" && info.Mode().IsRegular() {
				owner, ownErr := classifyGitlink(repoRoot, dir)
				if ownErr != nil {
					return false, ownErr
				}
				if owner == ownWorktree {
					break // its .sageox config is this repo's own, checked out again
				}
				if owner == ownSubmodule {
					continue // a submodule can still be an Ox project of its own
				}
			}
			return false, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false, nil // do not spin if a malformed root never matches
		}
		dir = parent
	}
	return true, nil
}

// hasOxConfig reports whether dir is an initialized Ox project. Any failure to
// look other than "not there" is an error: a marker that cannot be seen cannot
// be ruled out.
func hasOxConfig(dir string) (bool, error) {
	for _, name := range []string{"config.json", "config.yaml"} {
		_, err := os.Lstat(filepath.Join(dir, ".sageox", name))
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("inspect %s: %w", filepath.Join(dir, ".sageox", name), err)
		}
	}
	return false, nil
}

type gitlinkOwner int

const (
	foreignGitlink gitlinkOwner = iota
	ownSubmodule                // a submodule of this repo or of one of its worktrees
	ownWorktree                 // a linked worktree of this repo
)

// classifyGitlink places the git dir that dir's .git file names inside
// repoRoot's git common dir, the way git lays them out: modules/<name> is a
// submodule, worktrees/<name> a linked worktree, and worktrees/<name>/modules/
// <name> a submodule of one. Anything else stays foreign: another repository's
// git dir, a gitlink to nowhere (a pruned worktree), or one that names some
// other directory. A file that cannot be read is an error, not a verdict.
func classifyGitlink(repoRoot, dir string) (gitlinkOwner, error) {
	gitdir, ok, err := readGitlink(filepath.Join(dir, ".git"))
	if err != nil || !ok {
		return foreignGitlink, err
	}
	gitdir, err = filepath.EvalSymlinks(gitdir)
	if errors.Is(err, fs.ErrNotExist) {
		return foreignGitlink, nil // a gitlink to nowhere cannot be vouched for
	}
	if err != nil {
		return foreignGitlink, err
	}
	commonDir, ok, err := gitCommonDir(repoRoot)
	if err != nil || !ok {
		return foreignGitlink, err
	}
	rel, err := filepath.Rel(commonDir, gitdir)
	if err != nil {
		return foreignGitlink, nil
	}
	parts := strings.Split(rel, string(os.PathSeparator))
	switch {
	case parts[0] == "modules" && len(parts) > 1,
		parts[0] == "worktrees" && len(parts) > 3 && parts[2] == "modules":
		return ownSubmodule, nil
	case parts[0] == "worktrees" && len(parts) == 2:
		return ownWorktree, nil
	}
	return foreignGitlink, nil
}

// gitCommonDir returns repoRoot's git common dir, symlink-resolved. A main
// checkout's .git directory is its own. When repoRoot is itself a linked
// worktree or a submodule, its .git file names its git dir, and a worktree's git
// dir has a commondir file leading back to the shared one. ok is false when the
// git dir names nothing usable, which can vouch for no gitlink.
func gitCommonDir(repoRoot string) (dir string, ok bool, err error) {
	dir = filepath.Join(repoRoot, ".git")
	if info, statErr := os.Lstat(dir); statErr == nil && info.Mode().IsRegular() {
		if dir, ok, err = readGitlink(dir); err != nil || !ok {
			return "", false, err
		}
		data, readErr := os.ReadFile(filepath.Join(dir, "commondir"))
		switch {
		case readErr == nil:
			common := strings.TrimSpace(string(data))
			if !filepath.IsAbs(common) {
				common = filepath.Join(dir, common)
			}
			dir = common
		case !errors.Is(readErr, fs.ErrNotExist):
			return "", false, readErr
		}
	}
	dir, err = filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return dir, true, nil
}

// readGitlink returns the absolute git dir a ".git" file points at. ok is false
// for a file that is not a gitlink; err is set when it could not be read.
func readGitlink(path string) (target string, ok bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if len(data) > 4096 {
		return "", false, nil
	}
	target, ok = strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return "", false, nil
	}
	target = strings.TrimSpace(target)
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}
	return target, true, nil
}

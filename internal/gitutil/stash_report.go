package gitutil

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// StashEntry is one line of `git stash list`.
type StashEntry struct {
	Ref     string // stash@{N}; N shifts as entries are added or dropped
	SHA     string // stable identity of the parked changes
	Subject string // reflog message: "autostash" for git's own, else "WIP on ..."
}

// stashListTimeout bounds the local read. It never takes the caller's deadline:
// a pull that timed out must still be able to report what it stranded.
const stashListTimeout = 10 * time.Second

// ListStashes returns the stash list, newest first.
func ListStashes(ctx context.Context, repoPath string) ([]StashEntry, error) {
	listCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stashListTimeout)
	defer cancel()
	// \x1f cannot appear in a ref, a sha or a stash subject git generates
	out, err := RunGit(listCtx, repoPath, "stash", "list", "--format=%gd%x1f%H%x1f%gs")
	if err != nil {
		return nil, fmt.Errorf("list stashes: %w", err)
	}
	var entries []StashEntry
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		parts := strings.SplitN(line, "\x1f", 3)
		if len(parts) != 3 {
			continue
		}
		entries = append(entries, StashEntry{Ref: parts[0], SHA: parts[1], Subject: parts[2]})
	}
	return entries, nil
}

// IsAutostash reports whether e is a working-tree change that
// `pull --autostash` / `rebase --autostash` (or ox's own leftover restore)
// could not put back and parked in the stash list instead.
func (e StashEntry) IsAutostash() bool {
	return e.Subject == "autostash" || e.Subject == leftoverAutostashMessage
}

// reportedStashes holds repo+sha of every stash already warned about in this
// process, so a stash warns at most once however many watches see it.
var reportedStashes sync.Map

// shellQuote single-quotes s for a POSIX shell, so a pasted hint keeps a path
// with spaces, quotes or metacharacters as one argument.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// StashWatch reports autostashes that appear in the stash list after it was
// created. Create it before the whole operation that may strand one and call
// Report at every exit: an entry is reported once, however many times Report
// runs, so a flow with several exits (a pull, then conflict resolution, then
// an autostash restore) can report on each without repeating itself.
type StashWatch struct {
	repoPath string
	known    map[string]struct{}
	// baselineOK is false when the first listing failed. Every existing
	// autostash would then look new, so nothing is reported rather than
	// raising a false alarm; the doctor check is the backstop.
	baselineOK bool
}

// WatchStashes snapshots the stash list as the baseline.
func WatchStashes(ctx context.Context, repoPath string) *StashWatch {
	w := &StashWatch{repoPath: repoPath, known: map[string]struct{}{}}
	entries, err := ListStashes(ctx, repoPath)
	if err != nil {
		return w
	}
	w.baselineOK = true
	for _, e := range entries {
		w.known[e.SHA] = struct{}{}
	}
	return w
}

// Report logs a WARN for every autostash in the stash list that was not in the
// baseline and was not reported before, and returns them. git stores an
// autostash there only when it could not re-apply it, so each one is changes
// that exist nowhere else. Detection only: nothing is applied, dropped or
// moved, so the stash stays recoverable with `git stash show`.
func (w *StashWatch) Report(ctx context.Context, op string, logger *slog.Logger) []StashEntry {
	if w == nil || !w.baselineOK {
		return nil
	}
	after, err := ListStashes(ctx, w.repoPath)
	if err != nil {
		return nil
	}
	var stranded []StashEntry
	for _, e := range after {
		if _, seen := w.known[e.SHA]; seen || !e.IsAutostash() {
			continue
		}
		w.known[e.SHA] = struct{}{}
		// nested watches (a pull's, and the abort inside its timeout recovery)
		// each see the same stash; the first to report it owns the warning
		if _, dup := reportedStashes.LoadOrStore(w.repoPath+"\x00"+e.SHA, struct{}{}); dup {
			continue
		}
		stranded = append(stranded, e)
		if logger != nil {
			logger.Warn("autostash left in the stash list; its changes are not in the working tree",
				"op", "autostash_stranded", "repo", w.repoPath, "during", op,
				"stash_ref", e.Ref, "stash_sha", e.SHA,
				"recover", "git -C "+shellQuote(w.repoPath)+" stash show --name-only "+e.Ref)
		}
	}
	return stranded
}

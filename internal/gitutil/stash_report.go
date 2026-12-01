package gitutil

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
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

// ReportStrandedAutostash logs a WARN for every autostash that is in the stash
// list now but was not in before, and returns them. git stores an autostash
// there only when it could not re-apply it, so each one is changes that exist
// nowhere else. Detection only: nothing is applied, dropped or moved, so the
// stash stays recoverable with `git stash show --name-only <stash_ref>`.
//
// Take before with ListStashes ahead of the operation that may strand one
// (a pull, a rebase abort or quit). A failed list on either side reports
// nothing rather than guessing; the doctor check is the backstop.
func ReportStrandedAutostash(ctx context.Context, repoPath string, before []StashEntry, op string, logger *slog.Logger) []StashEntry {
	after, err := ListStashes(ctx, repoPath)
	if err != nil {
		return nil
	}
	known := make(map[string]struct{}, len(before))
	for _, e := range before {
		known[e.SHA] = struct{}{}
	}
	var stranded []StashEntry
	for _, e := range after {
		if _, seen := known[e.SHA]; seen || !e.IsAutostash() {
			continue
		}
		stranded = append(stranded, e)
		if logger != nil {
			logger.Warn("autostash left in the stash list; its changes are not in the working tree",
				"op", "autostash_stranded", "repo", repoPath, "during", op,
				"stash_ref", e.Ref, "stash_sha", e.SHA,
				"recover", "git -C "+repoPath+" stash show --name-only "+e.Ref)
		}
	}
	return stranded
}

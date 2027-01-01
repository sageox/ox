package main

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
)

func init() {
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSessionUncommitted,
		Name:        "uncommitted session files",
		Category:    "Sessions",
		FixLevel:    FixLevelSuggested,
		Description: "Detects session files in ledger that were never committed",
		Run:         checkSessionUncommitted,
	})
}

// checkSessionUncommitted looks for session files in the ledger working
// directory that were written but never git-committed. This can happen when
// session stop partially fails after writing files but before committing.
func checkSessionUncommitted(fix bool) checkResult {
	const name = "uncommitted session files"

	gitRoot := findGitRoot()
	if gitRoot == "" {
		return SkippedCheck(name, "no git root", "")
	}

	if !config.IsInitialized(gitRoot) {
		return SkippedCheck(name, "not initialized", "")
	}

	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck(name, "no ledger", "")
	}

	if !isGitRepo(ledgerPath) {
		return SkippedCheck(name, "ledger not a git repo", "")
	}

	output, err := exec.Command("git", "-C", ledgerPath, "status", "--porcelain", "sessions/").Output()
	if err != nil {
		return SkippedCheck(name, "git status failed", err.Error())
	}

	trimmed := strings.TrimSpace(string(output))
	if trimmed == "" {
		return PassedCheck(name, "no uncommitted session files")
	}

	lines := strings.Split(trimmed, "\n")
	count := len(lines)

	if !fix {
		return WarningCheck(name,
			fmt.Sprintf("%d uncommitted session file(s)", count),
			"run `ox doctor --fix` to commit and push")
	}

	return fixSessionUncommitted(ledgerPath, count)
}

// fixSessionUncommitted stages, commits, and pushes uncommitted session files.
func fixSessionUncommitted(ledgerPath string, count int) checkResult {
	const name = "uncommitted session files"

	// No EnsureGitignoreBeforeCommit: the commit below takes only sessions/, so
	// the root .gitignore the guard stages would stay staged, and then every
	// daemon sparse-checkout refresh fails (#1369).

	// stage per file through the pointer guard: hydrated artifacts must not be committed as raw content (#1174)
	// hold and refusal markers are checked inside the lock during staging and again right before commit (#1864)
	ctx := context.Background()
	report := &gitutil.LedgerCommitReport{}
	var withheldUnstaged []string
	err := gitutil.WithRepoLock(ctx, ledgerPath, func() error {
		staged, err := newSessionStageGuard(ledgerPath, filepath.Join(ledgerPath, "sessions")).
			withholdFunc(func(sessionName string) bool { return isSessionWithheld(ledgerPath, sessionName) }).
			stage(ctx)
		if err != nil {
			return err
		}
		withheldUnstaged = staged.Withheld
		if len(staged.Stage) == 0 {
			return nil
		}
		var commitErr error
		report, commitErr = commitDoctorLedger(ctx, ledgerPath, "recover uncommitted sessions", "sessions/", excludeStaleRawPathspec)
		return commitErr
	})
	if gitutil.IsRepoLockBusy(err) {
		return SkippedCheck(name, "ledger busy with another ox process", "Rerun `ox doctor --fix` in a moment")
	}
	if err != nil {
		return FailedCheck(name, "commit failed", fmt.Sprintf("session commit error: %s", err))
	}
	if !report.Committed {
		if len(report.Held) > 0 {
			msg := heldSummary(report)
			detail := heldDetail(report, ledgerPath)
			if extra := extraWithheld(report, withheldUnstaged); len(extra) > 0 {
				r := withheldSessionsWarning(name, "", extra)
				msg += "; " + r.message
				detail += "\n       " + r.detail
			}
			return WarningCheck(name, msg, detail)
		}
		if len(withheldUnstaged) > 0 {
			return withheldSessionsWarning(name, "", withheldUnstaged)
		}
		return PassedCheck(name, "nothing safe to commit after staging")
	}

	if err := gitutil.PushWithRetry(context.Background(), ledgerPath, gitutil.PushOpts{
		ImmutablePaths:      true, // the Ledger never renames paths
		AutoResolvePrefixes: ledger.AutoResolvePrefixes,
		RetryBackoff:        pushRetryBackoff,
	}); err != nil {
		msg := fmt.Sprintf("committed %d file(s) but push failed", count)
		detail := fmt.Sprintf("push error: %s", err)
		if len(report.Held) > 0 {
			msg += "; " + heldSummary(report)
			detail += "\n       " + heldDetail(report, ledgerPath)
		}
		if extra := extraWithheld(report, withheldUnstaged); len(extra) > 0 {
			r := withheldSessionsWarning(name, "", extra)
			msg += "; " + r.message
			detail += "\n       " + r.detail
		}
		return WarningCheck(name, msg, detail)
	}

	if len(report.Held) > 0 {
		res := heldWarning(name, "committed and pushed the rest", report, ledgerPath)
		if extra := extraWithheld(report, withheldUnstaged); len(extra) > 0 {
			r := withheldSessionsWarning(name, "", extra)
			res.message += "; " + r.message
			res.detail += "\n       " + r.detail
		}
		return res
	}
	if len(withheldUnstaged) > 0 {
		return withheldSessionsWarning(name, "committed and pushed the other session files", withheldUnstaged)
	}
	return PassedCheck(name, fmt.Sprintf("committed and pushed %d session file(s)", count))
}

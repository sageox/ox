package main

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/sageox/ox/internal/gitutil"
)

// allButPlansPathspec is the whole Ledger except data/plans/. A plan file
// still uncommitted there can be an author's unsaved edit, or a plan write
// waiting on its retry, such as a large plan.html whose upload failed. The
// plan's own writers commit it (its save, lifecycle events, review records,
// and their retries in `ox plan flush-pending`), so a commit of whatever else
// is staged leaves it alone, staged or not (#1409).
//
// A set-aside stale transcript (session.IsStaleRaw) is left out too: it can
// hold what a redaction removed, and the snapshot would publish it unchecked
// because its name is not a session artifact's.
var allButPlansPathspec = []string{":/", ":(exclude)data/plans", excludeStaleRawPathspec}

const excludeStaleRawPathspec = ":(exclude,glob)sessions/*/raw.jsonl.stale-*"

// commitLedgerSnapshot commits the ledger index, all but data/plans/
// (allButPlansPathspec), as an immutable, pre-validated tree, closing the
// validation↔commit TOCTOU that a plain `git add` + validate + `git commit`
// pair leaves open (PR #811 review, Greptile P1; PR #910 review, CodeRabbit).
// The engine now lives in gitutil.CommitLedgerSnapshot — see that function's
// doc comment for the write-tree → validate → sacred-guard → commit-tree →
// update-ref rationale.
func commitLedgerSnapshot(ctx context.Context, ledgerPath, message string) (bool, error) {
	return gitutil.CommitLedgerSnapshot(ctx, ledgerPath, message, allButPlansPathspec...)
}

// commitSessionSnapshot is commitLedgerSnapshot for one session's stop,
// summary or retry. The index is shared by every session on the machine, so
// when something staged by another one is refused, this session is committed
// alone rather than failing with it. The refused entries stay staged for the
// repair that owns them. This session's own refusal still fails.
func commitSessionSnapshot(ctx context.Context, ledgerPath, sessionName, message string) (bool, error) {
	committed, err := commitLedgerSnapshot(ctx, ledgerPath, message)
	if err == nil {
		return committed, nil
	}
	// .gitignore: left staged, it blocks the daemon's sparse refresh (#1369)
	committed, ownErr := gitutil.CommitLedgerSnapshot(ctx, ledgerPath, message,
		fmt.Sprintf(":(literal)sessions/%s", sessionName), "sessions/.gitignore", ".gitignore", excludeStaleRawPathspec)
	if ownErr != nil {
		return false, ownErr
	}
	slog.WarnContext(ctx, "other staged Ledger content refused; committed this session alone",
		"session", sessionName, "error", err)
	return committed, nil
}

// clearAbandonedLedgerLocks removes lock files a crashed git left behind, which
// would otherwise fail every git add until a daemon pull sweeps them. Lock
// files a live git may hold are kept. The caller holds the repo lock.
func clearAbandonedLedgerLocks(ledgerPath string) {
	removed, errs := gitutil.RemoveStaleLockFiles(filepath.Join(ledgerPath, ".git"))
	if len(removed) > 0 || len(errs) > 0 {
		slog.Info("swept abandoned git locks before staging", "ledger", ledgerPath, "removed", removed, "errors", errs)
	}
}

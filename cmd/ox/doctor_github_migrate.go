package main

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
)

const CheckSlugGitHubDataMigration = "github-data-migration"

func init() {
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitHubDataMigration,
		Name:        "GitHub data migration",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelSuggested,
		Description: "Renames legacy GitHub data filenames to content-hash format and deletes corrupted files with conflict markers",
		Run:         func(fix bool) checkResult { return checkGitHubDataMigration(fix) },
	})
}

// checkGitHubDataMigration checks for legacy-format GitHub data files
// and migrates them on --fix.
func checkGitHubDataMigration(fix bool) checkResult {
	const name = "GitHub data migration"

	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return SkippedCheck(name, "no ledger found", "")
	}

	// Scan to see if there's anything to do
	legacyFiles, corruptedFiles, scanErr := ledger.ScanLegacyGitHubFiles(ledgerPath)
	if scanErr != nil {
		return FailedCheck(name, "scan failed", fmt.Sprintf("error: %v", scanErr))
	}

	if len(legacyFiles) == 0 && len(corruptedFiles) == 0 {
		return PassedCheck(name, "no legacy or corrupted files found")
	}

	if !fix {
		msg := fmt.Sprintf("%d legacy, %d corrupted", len(legacyFiles), len(corruptedFiles))
		return WarningCheck(name, msg, "run `ox doctor --fix` to migrate legacy files and delete corrupted ones")
	}

	return fixGitHubDataMigration(context.Background(), ledgerPath)
}

// fixGitHubDataMigration renames legacy files, deletes corrupted ones, and
// commits the result, all under one hold of the repo lock. The lock is taken
// before the first file changes: with it taken after, a timeout left renamed
// files uncommitted and the next `ox doctor --fix` found nothing to migrate.
func fixGitHubDataMigration(ctx context.Context, ledgerPath string) checkResult {
	const name = "GitHub data migration"
	logger := slog.Default()

	var migrated, deleted int
	var committed bool
	var migrateErr, commitErr error
	lockErr := gitutil.WithRepoLock(ctx, ledgerPath, func() error {
		migrated, deleted, migrateErr = ledger.MigrateLegacyGitHubFiles(ledgerPath, logger)
		if migrateErr != nil || (migrated == 0 && deleted == 0) {
			return nil
		}
		committed = true
		commitErr = commitGitHubMigrationLocked(ctx, ledgerPath, migrated, deleted)
		return nil
	})
	switch {
	case lockErr != nil:
		return FailedCheck(name, "ledger busy, nothing was changed; re-run `ox doctor --fix`", fmt.Sprintf("error: %v", lockErr))
	case migrateErr != nil:
		return FailedCheck(name, "migration failed", fmt.Sprintf("error: %v", migrateErr))
	case !committed:
		return PassedCheck(name, "no legacy files found")
	case commitErr != nil:
		return FailedCheck(name, "migration succeeded but commit failed", fmt.Sprintf("error: %v", commitErr))
	}

	msg := fmt.Sprintf("migrated %d file(s)", migrated)
	if deleted > 0 {
		msg += fmt.Sprintf(", deleted %d corrupted", deleted)
	}
	return PassedCheck(name, msg)
}

// commitGitHubMigrationLocked stages the migration's changes under data/github/
// and commits everything staged except plans (commitLedgerSnapshot): the ignore
// entry and untracking EnsureGitignoreBeforeCommit stages land with it, and a
// staged plan edit stays staged (#1442). The caller holds the repo lock.
func commitGitHubMigrationLocked(ctx context.Context, ledgerPath string, migrated, deleted int) error {
	gitserver.EnsureGitignoreBeforeCommit(ledgerPath)

	// stage only the github data directory — not the entire ledger
	githubDataDir := filepath.Join("data", "github")
	addCmd := exec.Command("git", "-C", ledgerPath, "add", "--sparse", "-A", githubDataDir)
	if output, err := addCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git add: %w: %s", err, strings.TrimSpace(string(output)))
	}

	commitMsg := fmt.Sprintf("ox doctor: migrate %d legacy GitHub data file(s)", migrated)
	if deleted > 0 {
		commitMsg += fmt.Sprintf(", delete %d corrupted", deleted)
	}
	_, err := commitLedgerSnapshot(ctx, ledgerPath, commitMsg)
	return err
}

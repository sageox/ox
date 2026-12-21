package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/spf13/cobra"
)

var murmurDeleteCmd = &cobra.Command{
	Use:   "delete <murmur-id>",
	Short: "Delete a murmur by ID",
	Long: `Remove a murmur from the ledger or team context.

The murmur ID can be found via 'ox murmur list --json'.

Examples:
  ox murmur delete 019d3201-87d2-7693-a6ef-aba37863fd18
  ox murmur delete 019d3201-87d2-7693-a6ef-aba37863fd18 --scope=team`,
	Args: cobra.ExactArgs(1),
	RunE: runMurmurDelete,
}

func init() {
	murmurCmd.AddCommand(murmurDeleteCmd)
	murmurDeleteCmd.Flags().String("scope", "ledger", "scope: ledger (this repo) or team (all repos)")
}

func runMurmurDelete(cmd *cobra.Command, args []string) error {
	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("not in a SageOx project: %w", err)
	}

	murmurID := args[0]
	scope, _ := cmd.Flags().GetString("scope")

	target, err := resolveMurmurTarget(projectRoot, scope)
	if err != nil {
		return err
	}
	if target.waitingForLedger {
		return errkind.Errorf(errkind.NotInitialized, "Ledger is not cloned. Run 'ox doctor --fix' or wait for the daemon to clone it.")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	find := func() (string, error) { return ledger.FindMurmur(target.path, murmurID) }
	if err := commitMurmurDeletion(ctx, target.path, murmurID, find); err != nil {
		return err
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Murmur deleted: %s\n", murmurID)
	return nil
}

// murmurDeleteGitTimeout bounds the preflight and rm once the repo lock is held.
const murmurDeleteGitTimeout = 30 * time.Second

// commitMurmurDeletion deletes a murmur under the repo lock, so the commit
// cannot move the branch under a daemon sync rebase (sageox/ox#1541). Under
// that lock it looks the note up with find, removes every queued copy, then
// removes and commits the Ledger copy when one exists. Looking up under the
// lock matters: the daemon's drain commits queued notes under the same lock,
// so a note it commits is always found here, and a note dequeued here is
// never committed by it. ctx bounds only the lock wait. Snapshot validation
// has no fixed deadline, like session upload, because the index may contain
// many other staged sessions.
func commitMurmurDeletion(ctx context.Context, targetDir, murmurID string, find func() (string, error)) error {
	return gitutil.WithRepoLock(ctx, targetDir, func() error {
		gitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), murmurDeleteGitTimeout)
		defer cancel()
		if err := gitutil.IsSafeForGitOps(targetDir); err != nil {
			return err
		}
		if unmerged, err := gitutil.HasUnmergedEntries(gitCtx, targetDir); err != nil {
			return err
		} else if unmerged {
			return fmt.Errorf("cannot commit Ledger with unresolved conflicts (run 'ox doctor --fix')")
		}
		relPath, findErr := find()
		// Only a definite miss may make this a queue-only delete; a failed
		// lookup could hide a Ledger copy that would then survive.
		if findErr != nil && !errors.Is(findErr, ledger.ErrMurmurNotFound) {
			return findErr
		}
		dequeued, err := daemon.RemoveQueuedMurmur(targetDir, murmurID)
		if err != nil {
			return err
		}
		if findErr != nil {
			if dequeued {
				return nil // the note existed only in the queue
			}
			return findErr
		}
		if _, err := gitutil.RunGit(gitCtx, targetDir, "rm", "-f", relPath); err != nil {
			return fmt.Errorf("git rm: %w", err)
		}
		if _, err := commitLedgerSnapshot(context.WithoutCancel(gitCtx), targetDir, fmt.Sprintf("murmur: delete %s", murmurID)); err != nil {
			return fmt.Errorf("git commit: %w", err)
		}
		return nil
	})
}

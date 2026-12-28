package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/session"
	"github.com/spf13/cobra"
)

var sessionRemoveCmd = &cobra.Command{
	Use:   "remove <filename>",
	Short: "Remove a session",
	Long: `Remove a session from the local cache or ledger.

The filename can be a full filename or a partial match.
Use 'ox session list' to see available sessions.

Searches both local cache and ledger for matching sessions.
Ledger removal requires --force or interactive confirmation
since it affects all coworkers.

Examples:
  ox session remove 2026-01-05T10-30-ryan-Oxa7b3.jsonl
  ox session remove Oxa7b3    # partial match by agent ID
  ox session remove --all     # remove all local sessions (with confirmation)`,
	Args: cobra.MaximumNArgs(1),
	RunE: runSessionRemove,
}

// Future: add session editing capability
// This could be implemented as:
// 1. Cloud feature via SageOx dashboard for collaborative editing
// 2. Local 'ox dashboard' server at localhost:1729 with browser UI
// 3. Export to markdown for manual editing, then re-import
// For now, users can manually edit JSONL files if needed.

func init() {
	sessionCmd.AddCommand(sessionRemoveCmd)
	sessionRemoveCmd.Flags().Bool("all", false, "Remove all local sessions (requires confirmation)")
	sessionRemoveCmd.Flags().Bool("force", false, "Skip confirmation prompts")
}

// sessionMatch tracks where a matching session was found.
type sessionMatch struct {
	info       session.SessionInfo
	isLocal    bool
	isLedger   bool
	ledgerPath string
}

func runSessionRemove(cmd *cobra.Command, args []string) error {
	removeAll, _ := cmd.Flags().GetBool("all")
	force, _ := cmd.Flags().GetBool("force")

	store, _, err := newSessionStore()
	if err != nil {
		return err
	}

	if removeAll {
		return removeAllSessions(store, force)
	}

	if len(args) == 0 {
		return fmt.Errorf("please specify a session filename or use --all\nRun 'ox session list' to see available sessions")
	}

	return removeSessionByPattern(store, args[0], force)
}

// removeAllSessions removes all local sessions with confirmation.
// Does not touch ledger sessions — use pattern matching for that.
func removeAllSessions(store *session.Store, force bool) error {
	sessions, err := store.ListSessions()
	if err != nil {
		return fmt.Errorf("failed to list sessions: %w", err)
	}

	if len(sessions) == 0 {
		fmt.Println("No sessions to remove.")
		return nil
	}

	// confirm unless force flag is set
	if !force {
		confirmed, confirmErr := cli.ConfirmYesNoRequired(fmt.Sprintf("This will remove %d local session(s). Continue?", len(sessions)), false, false)
		if confirmErr != nil {
			return confirmErr
		}
		if !confirmed {
			fmt.Println("Canceled.")
			return nil
		}
	}

	dirs := make([]string, len(sessions))
	for i, t := range sessions {
		dirs[i] = store.GetSessionPath(t.SessionName)
	}
	rememberRemovedSessions(currentLedgerPath(), dirs...)

	var removed int
	for _, t := range sessions {
		if err := store.Delete(t.SessionName); err != nil {
			fmt.Printf("  Warning: failed to remove %s: %v\n", t.SessionName, err)
		} else {
			removed++
		}
	}

	cli.PrintSuccess(fmt.Sprintf("Removed %d session(s)", removed))
	return nil
}

// removeSessionByPattern removes sessions matching the pattern from local cache and/or ledger.
func removeSessionByPattern(store *session.Store, pattern string, force bool) error {
	// search local sessions
	localSessions, err := store.ListAllSessions()
	if err != nil {
		return fmt.Errorf("failed to list sessions: %w", err)
	}

	// build matches map keyed by session name
	matchMap := make(map[string]*sessionMatch)
	for _, t := range localSessions {
		name := t.SessionName
		if name == "" {
			name = t.Filename
		}
		if strings.Contains(name, pattern) {
			matchMap[name] = &sessionMatch{
				info:    t,
				isLocal: true,
			}
		}
	}

	// search ledger sessions
	ledgerPath, ledgerErr := resolveLedgerPath()
	if ledgerErr == nil {
		ledgerStore, storeErr := session.NewStore(ledgerPath)
		if storeErr == nil {
			ledgerSessions, listErr := ledgerStore.ListAllSessions()
			if listErr != nil {
				slog.Debug("list_ledger_sessions", "err", listErr)
			}
			for _, ls := range ledgerSessions {
				name := ls.SessionName
				if name == "" {
					name = ls.Filename
				}
				if !strings.Contains(name, pattern) {
					continue
				}
				// A draft placeholder is not a removable session (ADR-029) —
				// it belongs to a recording that is very likely still LIVE.
				// Before drafts, a pattern could not match a live session in
				// the ledger at all; now it can, and removing it would delete
				// the running recording's local copy alongside the placeholder.
				// `ox agent session abort` is the command for discarding a
				// live session, and it removes the placeholder itself.
				if ls.Draft {
					slog.Debug("skip_draft_placeholder", "session", name)
					continue
				}
				if existing, ok := matchMap[name]; ok {
					existing.isLedger = true
					existing.ledgerPath = ledgerPath
				} else {
					matchMap[name] = &sessionMatch{
						info:       ls,
						isLedger:   true,
						ledgerPath: ledgerPath,
					}
				}
			}
		} else {
			slog.Debug("skip_ledger_search", "err", storeErr)
		}
	} else {
		slog.Debug("ledger_unavailable", "err", ledgerErr)
	}

	// convert to slice
	var matches []*sessionMatch
	for _, m := range matchMap {
		matches = append(matches, m)
	}

	if len(matches) == 0 {
		return fmt.Errorf("no sessions found matching %q\nRun 'ox session list' to see available sessions", pattern)
	}

	// separate local-only and ledger matches for different confirmation flows
	hasLedger := false
	for _, m := range matches {
		if m.isLedger {
			hasLedger = true
			if err := refuseLedgerDeleteForTeamToken(findGitRoot(), m.ledgerPath, matchName(m)); err != nil {
				return err
			}
			break
		}
	}

	// if multiple matches, show them and ask user to be more specific
	if len(matches) > 1 && !force {
		fmt.Printf("Multiple sessions match %q:\n", pattern)
		for _, m := range matches {
			name := matchName(m)
			location := locationLabel(m)
			fmt.Printf("  %s  %s\n", name, cli.StyleDim.Render(location))
		}
		fmt.Println("\nPlease provide a more specific pattern or use --force to remove all matches.")
		return nil
	}

	// always show what will be removed when using --force with multiple matches
	if force && len(matches) > 1 {
		fmt.Printf("Removing %d sessions matching %q:\n", len(matches), pattern)
		for _, m := range matches {
			fmt.Printf("  %s  %s\n", matchName(m), cli.StyleDim.Render(locationLabel(m)))
		}
	}

	// ledger deletions always require explicit confirmation (--force or interactive)
	if hasLedger && !force {
		var ledgerNames []string
		for _, m := range matches {
			if m.isLedger {
				ledgerNames = append(ledgerNames, matchName(m))
			}
		}
		prompt := fmt.Sprintf("Remove %s from ledger? This affects all coworkers and cannot be undone", strings.Join(ledgerNames, ", "))
		confirmed, confirmErr := cli.ConfirmYesNoRequired(prompt, false, false)
		if confirmErr != nil {
			return confirmErr
		}
		if !confirmed {
			fmt.Println("Canceled.")
			return nil
		}
	} else if !force && !hasLedger {
		// local-only single match confirmation
		confirmed, confirmErr := cli.ConfirmYesNoRequired(fmt.Sprintf("Remove %s?", matchName(matches[0])), false, false)
		if confirmErr != nil {
			return confirmErr
		}
		if !confirmed {
			fmt.Println("Canceled.")
			return nil
		}
	}

	var dirs []string
	for _, m := range matches {
		if m.isLocal {
			dirs = append(dirs, store.GetSessionPath(matchName(m)))
		}
	}
	// batchDeleteSessionsFromLedger remembers what it removes from the Ledger
	rememberRemovedSessions(currentLedgerPath(), dirs...)

	// delete from local cache
	var localRemoved int
	for _, m := range matches {
		if !m.isLocal {
			continue
		}
		name := matchName(m)
		if err := store.Delete(name); err != nil {
			fmt.Printf("  Warning: failed to remove %s locally: %v\n", name, err)
		} else {
			localRemoved++
		}
	}

	// batch-delete from ledger: collect all session names, single commit + push
	var ledgerRemoved int
	if hasLedger {
		var ledgerSessionNames []string
		var ledgerBase string
		for _, m := range matches {
			if m.isLedger {
				ledgerSessionNames = append(ledgerSessionNames, matchName(m))
				ledgerBase = m.ledgerPath
			}
		}
		if len(ledgerSessionNames) > 0 {
			removed, err := batchDeleteSessionsFromLedger(ledgerBase, ledgerSessionNames)
			ledgerRemoved = removed
			if err != nil {
				fmt.Printf("  Warning: ledger removal error: %v\n", err)
			}
		}
	}

	// print summary
	total := localRemoved + ledgerRemoved
	if total == 0 {
		return fmt.Errorf("failed to remove any sessions")
	}

	if len(matches) == 1 {
		location := removedLocationLabel(localRemoved > 0, ledgerRemoved > 0)
		cli.PrintSuccess(fmt.Sprintf("Removed %s %s", matchName(matches[0]), location))
	} else {
		var parts []string
		if localRemoved > 0 {
			parts = append(parts, fmt.Sprintf("%d local", localRemoved))
		}
		if ledgerRemoved > 0 {
			parts = append(parts, fmt.Sprintf("%d from ledger", ledgerRemoved))
		}
		cli.PrintSuccess(fmt.Sprintf("Removed %s", strings.Join(parts, ", ")))
	}

	return nil
}

// matchName returns the display name for a session match.
func matchName(m *sessionMatch) string {
	if m.info.SessionName != "" {
		return m.info.SessionName
	}
	return m.info.Filename
}

// locationLabel returns a human-readable label for where a session exists.
func locationLabel(m *sessionMatch) string {
	if m.isLocal && m.isLedger {
		return "(local + ledger)"
	}
	if m.isLedger {
		return "(ledger)"
	}
	return "(local)"
}

// removedLocationLabel returns a label for the removal summary.
func removedLocationLabel(local, ledger bool) string {
	if local && ledger {
		return "(local + ledger)"
	}
	if ledger {
		return "(ledger)"
	}
	return "(local)"
}

// batchDeleteSessionsFromLedger removes multiple sessions from the ledger in a
// single git commit + push. Returns the count of successfully staged removals.
// Uses pushLedger() for push with pull --rebase retry on conflict.
func batchDeleteSessionsFromLedger(ledgerPath string, sessionNames []string) (int, error) {
	ctx := context.Background()
	var staged []string
	var remembered []abortRecordKeys
	// rm + commit under the repo lock, so the commit cannot move the branch
	// under a daemon sync rebase (sageox/ox#1541); pushLedger takes it itself
	if err := gitutil.WithRepoLock(ctx, ledgerPath, func() error {
		if err := gitutil.IsSafeForGitOps(ledgerPath); err != nil {
			return err
		}
		if unmerged, err := gitutil.HasUnmergedEntries(ctx, ledgerPath); err != nil {
			return err
		} else if unmerged {
			return fmt.Errorf("ledger has unresolved conflicts; run ox doctor --fix")
		}
		for _, name := range sessionNames {
			if err := session.ValidateDraftSessionName(name); err != nil {
				slog.Warn("skip_invalid_session_name", "session", name, "err", err)
				continue
			}
			// Remember the removal first, so the import does not offer the
			// session again; a failure to remember never stops the removal.
			added, recErr := rememberRemoval(ledgerPath, name)
			if recErr != nil {
				slog.Warn("record_removed_session", "session", name, "err", recErr)
			}
			if _, err := gitutil.RunGit(ctx, ledgerPath, "rm", "-r", "--force", "--", ":(literal)sessions/"+name); err != nil {
				slog.Warn("git_rm_session", "session", name, "err", err)
				undoAbortRecord(added)
				continue
			}
			staged = append(staged, name)
			remembered = append(remembered, added)
		}

		if len(staged) == 0 {
			return fmt.Errorf("no sessions could be staged for removal")
		}

		// single commit for all removals
		commitMsg := fmt.Sprintf("session: delete %d session(s)", len(staged))
		if len(staged) == 1 {
			commitMsg = fmt.Sprintf("session: delete %s", staged[0])
		}
		_, err := gitutil.CommitLedgerSessionDeletion(ctx, ledgerPath, commitMsg, staged, allButPlansPathspec...)
		if err != nil {
			// nothing was removed, so take back what was remembered, before
			// the lock is released: another removal that takes it next must
			// see the record as this one left it, not as this one is about
			// to undo it
			for _, added := range remembered {
				undoAbortRecord(added)
			}
		}
		return err
	}); err != nil {
		return 0, err
	}

	// push with retry (pull --rebase --autostash on conflict)
	if err := pushLedger(context.Background(), ledgerPath); err != nil {
		return 0, fmt.Errorf("push: %w", err)
	}

	return len(staged), nil
}

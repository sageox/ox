package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/spf13/cobra"
)

// sessionDeleteOutput is the JSON output format for session delete.
type sessionDeleteOutput struct {
	Status       string `json:"status"`
	SessionName  string `json:"session_name"`
	AgentID      string `json:"agent_id"`
	LocalDelete  bool   `json:"local_deleted"`
	LedgerDelete bool   `json:"ledger_deleted"`
	Warning      string `json:"warning,omitempty"`
}

// runAgentSessionDelete deletes a completed session from the local cache and ledger.
// Unlike abort (which discards an active recording), delete removes a finished session.
//
// Confirmation behavior:
//   - Interactive terminal: prompts user with y/N confirmation
//   - Non-interactive (agent/pipe): requires --force flag
//
// Usage: ox agent <id> session delete <session-name> [--force]
func runAgentSessionDelete(inst *agentinstance.Instance, cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("session name required\nUsage: ox agent %s session delete <session-name>", inst.AgentID)
	}

	sessionName := args[0]
	// ".." would name the Ledger root, so the delete would become
	// `git rm -r --force .` and push it to the team.
	if err := session.ValidateDraftSessionName(sessionName); err != nil {
		return err
	}

	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("could not find project root: %w", err)
	}

	// build session store to verify the session exists locally
	projCfg, err := config.LoadProjectConfig(projectRoot)
	if err != nil {
		return err
	}
	repoID := projCfg.RepoID
	if repoID == "" {
		repoID = "default"
	}
	contextPath := session.GetContextPath(repoID)

	var store *session.Store
	var localExists bool
	if contextPath != "" {
		store, err = session.NewStore(contextPath)
		if err == nil {
			sessionPath := store.GetSessionPath(sessionName)
			if info, statErr := os.Stat(sessionPath); statErr == nil && info.IsDir() {
				localExists = true
			}
		}
	}

	// check ledger for the session
	ledgerPath, ledgerErr := resolveLedgerPath()
	var ledgerSessionDir string
	var ledgerExists bool
	if ledgerErr == nil {
		ledgerSessionDir = filepath.Join(ledgerPath, "sessions", sessionName)
		if info, statErr := os.Stat(ledgerSessionDir); statErr == nil && info.IsDir() {
			ledgerExists = true
			// A draft placeholder in the ledger means the recording is very
			// likely still LIVE (ADR-029). `session delete` is for removing a
			// finished, uploaded session; deleting a live one here would take
			// out the running recording's local copy too. Refuse and point at
			// abort, which is the command that handles a live session and
			// removes the placeholder as part of discarding it.
			if meta, metaErr := lfs.ReadSessionMeta(ledgerSessionDir); metaErr == nil && meta.IsDraft() {
				return fmt.Errorf("session %q is still recording (only a draft placeholder is published)\nUse 'ox agent %s session abort %s --force' to discard it", sessionName, inst.AgentID, sessionName)
			}
		}
	}

	if !localExists && !ledgerExists {
		return fmt.Errorf("session not found: %s\nRun 'ox session list' to see available sessions", sessionName)
	}
	if ledgerExists {
		if err := refuseLedgerDeleteForTeamToken(projectRoot, ledgerPath, sessionName); err != nil {
			return err
		}
	}

	// confirmation: interactive terminal prompts, non-interactive requires --force
	forceFlag := cmd.Flag("force") != nil && cmd.Flag("force").Value.String() == "true"
	if !forceFlag {
		if cli.IsInteractive() {
			if !cli.ConfirmYesNo(fmt.Sprintf("Delete session %q? This cannot be undone", sessionName), false) {
				fmt.Println("Canceled.")
				return nil
			}
		} else {
			return fmt.Errorf("session delete is destructive and cannot be undone\nPass --force to confirm: ox agent %s session delete %s --force", inst.AgentID, sessionName)
		}
	}

	var localDeleted, ledgerDeleted bool
	var warning string

	// Read first: which native sessions this recording held. Written down before
	// anything is removed, so a push that fails after the Ledger commit, or a
	// crash, cannot leave the session deleted and unremembered. A recording that
	// then survives is still recorded, and the list is not consulted for it.
	var natives []lfs.NativeSession
	if ledgerExists {
		if meta, metaErr := lfs.ReadSessionMeta(ledgerSessionDir); metaErr == nil {
			natives = meta.NativeSessions
		}
	}
	if len(natives) == 0 && localExists && store != nil {
		if stored, readErr := store.ReadSession(sessionName); readErr == nil && stored.Meta != nil {
			natives = stored.Meta.NativeSessions
		}
	}
	if err := session.RecordDroppedSessions(ledgerPath, natives); err != nil {
		// the coworker asked for the delete: go ahead, and say what it costs
		slog.Warn("could not remember a deleted session; ox status may report it as unrecorded", "session", sessionName, "error", err)
	}

	// delete from local cache
	if localExists && store != nil {
		if deleteErr := store.DeleteSession(sessionName); deleteErr != nil {
			slog.Warn("failed to delete session from local cache", "session", sessionName, "error", deleteErr)
			warning = fmt.Sprintf("local delete failed: %v", deleteErr)
		} else {
			localDeleted = true
		}
	}

	// delete from ledger (git rm, commit, push)
	if ledgerExists {
		if deleteErr := deleteSessionFromLedger(ledgerPath, sessionName, ledgerSessionDir); deleteErr != nil {
			slog.Warn("failed to delete session from ledger", "session", sessionName, "error", deleteErr)
			if warning != "" {
				warning += "; "
			}
			warning += fmt.Sprintf("ledger delete failed: %v", deleteErr)
		} else {
			ledgerDeleted = true
		}
	}

	output := sessionDeleteOutput{
		Status:       "deleted",
		SessionName:  sessionName,
		AgentID:      inst.AgentID,
		LocalDelete:  localDeleted,
		LedgerDelete: ledgerDeleted,
		Warning:      warning,
	}

	if cfg.Text || cfg.Review {
		if localDeleted && ledgerDeleted {
			fmt.Printf("Session %q deleted from local cache and ledger.\n", sessionName)
		} else if localDeleted {
			fmt.Printf("Session %q deleted from local cache.\n", sessionName)
		} else if ledgerDeleted {
			fmt.Printf("Session %q deleted from ledger.\n", sessionName)
		}
		if warning != "" {
			fmt.Fprintf(os.Stderr, "warning: %s\n", warning)
		}
		if cfg.Review {
			fmt.Println()
			fmt.Println("--- Machine Output ---")
		} else {
			return nil
		}
	}

	return cli.PrintJSONTo(os.Stdout, output)
}

// refuseLedgerDeleteForTeamToken refuses to remove a session from the Ledger
// under a team token, which only SAGEOX_TOKEN can hold; a person deletes it on
// the web. The token is read at its own endpoint, so a project on another
// endpoint cannot skip this. With no ledgerPath the link names the session.
func refuseLedgerDeleteForTeamToken(projectRoot, ledgerPath, sessionName string) error {
	if !auth.EnvTokenIsTeamFamily(auth.EnvTokenEndpoint()) {
		return nil
	}
	where := "on the web"
	if projCfg, err := config.LoadProjectConfig(projectRoot); err == nil {
		sessionID := ""
		if ledgerPath != "" {
			if meta, metaErr := lfs.ReadSessionMeta(filepath.Join(ledgerPath, "sessions", sessionName)); metaErr == nil {
				sessionID = meta.EffectiveSessionID()
			}
		}
		if url := firstNonEmpty(buildConversationURL(projCfg, sessionID), buildSessionURL(projCfg, sessionName)); url != "" {
			where += ": " + url
		}
	}
	return errkind.Errorf(errkind.Auth, "session %q is in the Ledger, and a team token cannot delete it\nDelete it %s", sessionName, where)
}

// deleteSessionFromLedger removes the session folder from the ledger git repo,
// commits the removal, and pushes. NEVER uses --force push.
func deleteSessionFromLedger(ledgerPath, sessionName, sessionDir string) error {
	if err := session.ValidateDraftSessionName(sessionName); err != nil {
		return err
	}
	ctx := context.Background()
	// rm + commit under the repo lock, so the commit cannot move the branch
	// under a daemon sync rebase (sageox/ox#1541); the push takes it itself
	commitMsg := fmt.Sprintf("session: delete %s", sessionName)
	if err := gitutil.WithRepoLock(ctx, ledgerPath, func() error {
		if err := gitutil.IsSafeForGitOps(ledgerPath); err != nil {
			return err
		}
		if unmerged, err := gitutil.HasUnmergedEntries(ctx, ledgerPath); err != nil {
			return err
		} else if unmerged {
			return fmt.Errorf("ledger has unresolved conflicts; run ox doctor --fix")
		}
		if _, err := gitutil.RunGit(ctx, ledgerPath, "rm", "-r", "--force", "--", ":(literal)sessions/"+sessionName); err != nil {
			return fmt.Errorf("git rm: %w", err)
		}
		_, err := gitutil.CommitLedgerSessionDeletion(ctx, ledgerPath, commitMsg, []string{sessionName}, allButPlansPathspec...)
		return err
	}); err != nil {
		return err
	}

	// push with retry — no --force: ledger history must never be rewritten
	if err := gitutil.PushWithRetry(context.Background(), ledgerPath, gitutil.PushOpts{
		ImmutablePaths:      true, // the Ledger never renames paths
		AutoResolvePrefixes: ledger.AutoResolvePrefixes,
	}); err != nil {
		return fmt.Errorf("git push: %w", err)
	}

	return nil
}

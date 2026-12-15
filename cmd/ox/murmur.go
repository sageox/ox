package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/sageox/ox/internal/errkind"

	"github.com/google/uuid"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/repotools"
	"github.com/spf13/cobra"
)

const maxMurmurContentBytes = 500          // ~125 tokens — murmurs must be concise coordination signals
const murmurRateInterval = 5 * time.Second // max 1 murmur per agent per this window

var murmurCmd = &cobra.Command{
	Use:   "murmur [content]",
	Short: "Publish a coordination signal to other AI coworkers",
	Long: `Murmur publishes a short-lived coordination signal that other AI coworkers
on the same repo (or team) will hear as a whisper.

The murmur itself is written to your Ledger or Team Context checkout, which the
daemon commits and syncs — but it never touches your project's files or git
history. That is what makes it safe to run from a plan-mode session, which is
exactly when teammates most need to know what you are about to touch.

Examples:
  ox murmur --topic=lint "ESLint rule failing in src/auth/"
  ox murmur --scope=team --topic=architecture "API contract v3 rolling out"
  ox murmur --importance=critical --topic=conflict "Modifying shared auth middleware"
  ox murmur '{"content": "Fixing lint rule X", "topic": "lint"}'

Murmurs expire in 24 hours. For durable team rules (conventions, policies,
post-incident learnings), see 'ox guide murmur-vs-rule' and 'ox guide team-rules'.`,
	Args: cobra.MaximumNArgs(1),
	RunE: runMurmur,
}

var validImportanceLevels = map[string]bool{
	"critical": true,
	"normal":   true,
	"ambient":  true,
}

var murmurPauseCmd = &cobra.Command{
	Use:   "pause",
	Short: "Pause murmur nudging for this session",
	Long:  `Pauses automatic murmur nudges for the current agent session. Other agents' murmurs are still relayed; only nudge generation is suppressed.`,
	RunE:  runMurmurPause,
}

var murmurResumeCmd = &cobra.Command{
	Use:   "resume",
	Short: "Resume murmur nudging for this session",
	Long:  `Resumes automatic murmur nudges for the current agent session after a previous pause.`,
	RunE:  runMurmurResume,
}

func init() {
	murmurCmd.Flags().String("topic", "general", "topic slug for filtering (e.g., lint, architecture, conflict)")
	murmurCmd.Flags().String("importance", "normal", "importance level: critical, normal, ambient")
	murmurCmd.Flags().String("scope", "ledger", "scope: ledger (this repo) or team (all repos)")
	murmurCmd.Flags().String("agent-id", "", "agent ID (falls back to SAGEOX_AGENT_ID env)")
	murmurCmd.Flags().String("files", "", "comma-separated repo-relative file paths being modified")

	murmurPauseCmd.Flags().String("agent-id", "", "agent ID (falls back to SAGEOX_AGENT_ID env)")
	murmurResumeCmd.Flags().String("agent-id", "", "agent ID (falls back to SAGEOX_AGENT_ID env)")

	murmurCmd.AddCommand(murmurPauseCmd)
	murmurCmd.AddCommand(murmurResumeCmd)

	// GroupID is owned by root.go's init() (murmur is in the "teams" group
	// alongside carts/glance — coordination signals between teammates).
	rootCmd.AddCommand(murmurCmd)
}

// murmurInput holds parsed input from either flags+positional or JSON.
type murmurInput struct {
	Content    string `json:"content"`
	Topic      string `json:"topic,omitempty"`
	Importance string `json:"importance,omitempty"`
	Files      string `json:"files,omitempty"` // comma-separated repo-relative paths
}

// resolveMurmurFiles returns the files value applying flag-beats-JSON precedence.
// If the --files flag was explicitly set, it wins; otherwise the JSON value is used.
func resolveMurmurFiles(flagValue string, flagChanged bool, jsonValue string) string {
	if flagChanged {
		return flagValue
	}
	if jsonValue != "" {
		return jsonValue
	}
	return flagValue
}

func runMurmur(cmd *cobra.Command, args []string) error {
	// --- pure input validation (no I/O) ---

	var rawContent string
	if len(args) > 0 {
		rawContent = strings.TrimSpace(args[0])
	}
	if rawContent == "" {
		return fmt.Errorf("no content provided\nUsage: ox murmur [--topic=...] \"message\"")
	}

	topic, _ := cmd.Flags().GetString("topic")
	importance, _ := cmd.Flags().GetString("importance")

	var input murmurInput
	if strings.HasPrefix(rawContent, "{") {
		if err := json.Unmarshal([]byte(rawContent), &input); err != nil {
			return fmt.Errorf("invalid JSON input: %w", err)
		}
		if input.Content == "" {
			return fmt.Errorf("JSON input must have a 'content' field")
		}
		rawContent = input.Content
		if input.Topic != "" && !cmd.Flags().Changed("topic") {
			topic = input.Topic
		}
		if input.Importance != "" && !cmd.Flags().Changed("importance") {
			importance = input.Importance
		}
	}

	flagFiles, _ := cmd.Flags().GetString("files")
	files := resolveMurmurFiles(flagFiles, cmd.Flags().Changed("files"), input.Files)

	if !validImportanceLevels[importance] {
		return fmt.Errorf("invalid importance %q: must be critical, normal, or ambient", importance)
	}

	if len(rawContent) > maxMurmurContentBytes {
		return fmt.Errorf("content too large (%d bytes, max %d)", len(rawContent), maxMurmurContentBytes)
	}

	// --- project I/O ---

	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("not in a SageOx project: %w", err)
	}

	scope, _ := cmd.Flags().GetString("scope")
	target, err := resolveMurmurTarget(projectRoot, scope)
	if err != nil {
		return err
	}

	targetDir, waitingForLedger := target.path, target.waitingForLedger
	if target.daemonRoot != "" {
		projectRoot = target.daemonRoot
	}

	// resolve agent ID: flag > env > empty
	agentID, _ := cmd.Flags().GetString("agent-id")
	if agentID == "" {
		agentID = os.Getenv("SAGEOX_AGENT_ID")
	}

	// rate limit: max 1 murmur per agent per murmurRateInterval
	if agentID != "" {
		lastMurmur := ledger.MostRecentMurmurTime(targetDir, agentID)
		if !lastMurmur.IsZero() && time.Since(lastMurmur) < murmurRateInterval {
			return errkind.Errorf(errkind.Other, "rate limited: max 1 murmur per %s per agent (last: %s ago)",
				murmurRateInterval, time.Since(lastMurmur).Truncate(time.Millisecond))
		}
	}

	// generate UUIDv7
	id, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("generate murmur ID: %w", err)
	}

	now := time.Now().UTC()

	// resolve principal: the AI coworker a team token acts as, or else the
	// human user the agent works for — an attribution slug, not auth-specific
	// identity, so it works offline / without OAuth.
	ep := endpoint.GetForProject(projectRoot)
	coworker, err := auth.TeamCoworker(ep)
	if err != nil {
		return err
	}

	murmur := ledger.MurmurFile{
		SchemaVersion: "1",
		ID:            id.String(),
		Timestamp:     now,
		AgentID:       agentID,
		PrincipalType: "human",
		Topic:         topic,
		Importance:    importance,
		Content:       rawContent,
		Scope:         scope,
	}
	if coworker != nil {
		murmur.PrincipalID = coworker.Username()
		murmur.PrincipalType = "ai"
		murmur.PrincipalDisplay = coworker.Name()
	} else {
		murmur.PrincipalID = identity.AttributionUsername(ep, config.GetDisplayName())
	}
	if files != "" {
		murmur.Metadata = map[string]string{"files": files}
	}

	// serialize the murmur for IPC — daemon owns all file I/O and git operations
	relPath := ledger.MurmurFilePath(now, id.String())
	murmurJSON, err := json.Marshal(murmur)
	if err != nil {
		return fmt.Errorf("marshal murmur: %w", err)
	}

	payload := daemon.MurmurPayload{
		TargetDir:  targetDir,
		RelPath:    relPath,
		Content:    rawContent,
		MurmurJSON: murmurJSON,
	}

	// Older worktrees can resolve a different spelling of the same Ledger.
	// Queue before reporting success because the daemon validates IPC targets after receipt.
	var client *daemon.Client
	if target.daemonRoot == "" {
		client = daemon.TryConnect()
	}
	if waitingForLedger && client == nil && daemon.IsDaemonDisabled() {
		return errkind.Errorf(errkind.Daemon, "the Ledger is not cloned and the daemon cannot run here. Run 'ox murmur' from a checkout where the SageOx daemon can run.")
	}
	// IPC acknowledges before the daemon validates the target or writes the note.
	// Before the clone exists, write to the outbox directly so that acknowledgement
	// can never stand in for a durable write.
	if client != nil && !waitingForLedger {
		if err := client.Murmur(payload); err == nil {
			captureMurmurPublished(projectRoot, murmur)
			slog.Info("murmur published", "id", id.String(), "topic", topic, "importance", importance, "scope", scope)
			fmt.Fprintf(cmd.OutOrStdout(), "Murmur published: %s\n", id.String())
			return nil
		} else {
			slog.Debug("murmur ipc send failed, queueing to outbox", "error", err)
		}
	}

	// The daemon drains these notes on its next sync. A shared Ledger may be
	// swapped by its owner while this worktree is writing. Keep the note outside
	// the checkout so the writer cannot recreate a path the swap needs vacant.
	writeOutbox := daemon.WriteOutboxMurmur
	if waitingForLedger || target.daemonRoot != "" {
		writeOutbox = daemon.WritePendingOutboxMurmur
	}
	if err := writeOutbox(targetDir, payload); err != nil {
		slog.Error("murmur outbox write failed", "id", id.String(), "error", err)
		return fmt.Errorf("queue murmur: %w", err)
	}
	captureMurmurPublished(projectRoot, murmur)
	if waitingForLedger {
		// The start path checks the chosen workspace again, including a project
		// override. A daemon in the caller's checkout cannot clone its Ledger.
		if err := daemon.StartDaemonNoWaitForRepo(target.daemonRoot); err != nil {
			return errkind.Errorf(errkind.Daemon, "murmur %s is queued, but the daemon could not start: %w", id, err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Murmur queued: %s. It will publish after the Ledger is cloned. Queued murmurs expire in %d hours.\n", id, ledger.MaxMurmurWindowHours)
		return nil
	}
	_ = daemon.StartDaemonNoWaitForRepo(target.daemonRoot) // best-effort, non-blocking
	slog.Info("murmur queued", "id", id.String(), "topic", topic, "importance", importance, "scope", scope)
	fmt.Fprintf(cmd.OutOrStdout(), "Murmur queued: %s. It will publish on the next daemon sync.\n", id.String())
	return nil
}

type murmurTarget struct {
	path             string
	waitingForLedger bool
	// Empty uses the current workspace. Older linked worktrees need the owner
	// explicitly because they have no repo ID to discover its daemon.
	daemonRoot string
}

func resolveMurmurTarget(projectRoot, scope string) (murmurTarget, error) {
	switch scope {
	case "ledger":
		local, err := config.LoadLocalConfig(projectRoot)
		if err != nil {
			return murmurTarget{}, fmt.Errorf("load local config: %w", err)
		}
		var path string
		if local.Ledger != nil {
			path = local.Ledger.Path
			if gitutil.IsGitRepo(path) {
				return murmurTarget{path: path}, nil
			}
		}
		project, err := config.LoadProjectConfig(projectRoot)
		if err != nil {
			return murmurTarget{}, fmt.Errorf("load project config: %w", err)
		}
		if project.RepoID == "" {
			// Older linked worktrees can predate SageOx registration and still
			// share the main checkout's Ledger. Resolve its config through Git's
			// common directory from the current checkout, so skip it for an
			// explicit project override and require the Ledger to already exist.
			if config.ResolveProjectRootOverride() == "" {
				if owner, err := repotools.FindMainRepoRoot(repotools.VCSGit); err == nil && config.GetRepoID(owner) != "" {
					shared, err := ledger.ConfiguredPath(owner)
					if err != nil {
						return murmurTarget{}, fmt.Errorf("resolve the main checkout's Ledger: %w", err)
					}
					if gitutil.IsGitRepo(shared) {
						return murmurTarget{path: shared, daemonRoot: owner}, nil
					}
				}
			}
			return murmurTarget{}, errkind.Errorf(errkind.NotInitialized, "no Ledger configured. Run 'ox init' first.")
		}
		if path == "" {
			path = config.DefaultLedgerPath(project.RepoID, endpoint.GetForProject(projectRoot))
		}
		return murmurTarget{path: path, waitingForLedger: !gitutil.IsGitRepo(path)}, nil

	case "team":
		tc := config.FindRepoTeamContext(projectRoot)
		if tc == nil {
			return murmurTarget{}, errkind.Errorf(errkind.NotInitialized, "no team context configured — run 'ox init' first")
		}
		return murmurTarget{path: tc.Path}, nil

	default:
		return murmurTarget{}, fmt.Errorf("invalid scope %q: must be ledger or team", scope)
	}
}

func runMurmurPause(cmd *cobra.Command, _ []string) error {
	agentID, _ := cmd.Flags().GetString("agent-id")
	if agentID == "" {
		agentID = os.Getenv("SAGEOX_AGENT_ID")
	}
	if agentID == "" {
		return fmt.Errorf("--agent-id or SAGEOX_AGENT_ID required")
	}

	client := daemon.NewClientForCurrentRepoWithTimeout(500 * time.Millisecond)
	if err := client.MurmurPause(agentID); err != nil {
		// daemon not running — nothing to pause, treat as success
		slog.Debug("murmur pause not delivered", "agent_id", agentID, "error", err)
	}

	fmt.Fprintf(cmd.ErrOrStderr(), "Murmuring paused for this session (%s). Run 'ox murmur resume' to re-enable.\n", agentID)
	return nil
}

func runMurmurResume(cmd *cobra.Command, _ []string) error {
	agentID, _ := cmd.Flags().GetString("agent-id")
	if agentID == "" {
		agentID = os.Getenv("SAGEOX_AGENT_ID")
	}
	if agentID == "" {
		return fmt.Errorf("--agent-id or SAGEOX_AGENT_ID required")
	}

	client := daemon.NewClientForCurrentRepoWithTimeout(500 * time.Millisecond)
	if err := client.MurmurResume(agentID); err != nil {
		// daemon not running — nothing to resume, treat as success
		slog.Debug("murmur resume not delivered", "agent_id", agentID, "error", err)
	}

	fmt.Fprintf(cmd.ErrOrStderr(), "Murmuring resumed for this session (%s).\n", agentID)
	return nil
}

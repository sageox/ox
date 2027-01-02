package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/constants"
	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/doctor"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/prime"
	"github.com/sageox/ox/internal/repotools"
	"github.com/sageox/ox/internal/sageoxignore"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/skillmanager"
	"github.com/sageox/ox/internal/tips"
	"github.com/sageox/ox/internal/ui"
	"github.com/sageox/ox/internal/version"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/spf13/cobra"
)

var initQuiet bool
var initTeamFlag string
var initForce bool
var initEndpointFlag string
var initAgentsFlag string
var initAgentsFlagExplicit bool

// configResult indicates what happened when ensuring config exists
type configResult int

const (
	configCreated   configResult = iota // config was created fresh
	configUpgraded                      // config was upgraded to newer version
	configPreserved                     // config already exists and is current
	configError                         // error occurred
)

// ensureSageoxConfig creates or upgrades .sageox/config.json as needed.
// This is the shared logic used by both ox init and ox doctor --fix.
// It is idempotent - safe to run multiple times.
func ensureSageoxConfig(gitRoot string) configResult {
	configPath := filepath.Join(gitRoot, ".sageox", "config.json")

	// Validate both config files before creating or replacing JSON. Filesystem
	// and YAML failures must not discard otherwise valid project settings.
	cfg, err := config.LoadProjectConfig(gitRoot)
	if err != nil && !errors.Is(err, config.ErrInvalidProjectConfigJSON) {
		_ = doctor.SetNeedsDoctorHuman(gitRoot)
		return configError
	}

	// check if file actually exists on disk
	if _, statErr := os.Lstat(configPath); os.IsNotExist(statErr) {
		// file doesn't exist - create it.
		// Recover repo_id (and endpoint) from surviving local state if possible.
		// This is the "init was reverted from git" path: the user ran 'ox init'
		// on a feature branch, never merged it, and reset to a branch where
		// .sageox/config.json was never committed. The gitignored
		// config.local.toml and .repo_<uuid> marker may still be on disk and
		// encode the canonical repo_id — recovering it preserves the link to
		// the existing ledger checkout and the running daemon's workspace_id.
		newConfig := config.GetDefaultProjectConfig()
		if recoveredID, recoveredSlug := config.RecoverRepoIDFromLocalState(gitRoot); recoveredID != "" {
			newConfig.RepoID = recoveredID
			if newConfig.Endpoint == "" && recoveredSlug != "" {
				newConfig.Endpoint = recoveredSlug
			}
		}
		if err := config.SaveProjectConfig(gitRoot, newConfig); err != nil {
			_ = doctor.SetNeedsDoctorHuman(gitRoot) // config issue needs doctor
			return configError
		}
		return configCreated
	}

	// file exists - check if it needs repair or upgrade
	if err != nil {
		// Only explicitly identified JSON content errors may be recreated.
		defaultConfig := config.GetDefaultProjectConfig()
		if err := config.SaveProjectConfig(gitRoot, defaultConfig); err != nil {
			_ = doctor.SetNeedsDoctorHuman(gitRoot) // config corruption needs doctor
			return configError
		}
		return configCreated
	}

	// check if config needs upgrade
	if cfg.NeedsUpgrade() {
		cfg.SetCurrentVersion()
		if err := config.SaveProjectConfig(gitRoot, cfg); err != nil {
			_ = doctor.SetNeedsDoctorHuman(gitRoot) // config issue needs doctor
			return configError
		}
		return configUpgraded
	}

	return configPreserved
}

var initCmd = &cobra.Command{
	Use:   "init",
	Args:  cobra.NoArgs,
	Short: "Initialize SageOx for this repository",
	Long: `Initialize SageOx for this repository.

The goal of ox init is to:
  a) Insert SageOx into a repository (local setup)
  b) Associate that repository with a team (cloud registration)

Requires authentication. Run 'ox login' first.

This command will:
1. Create .sageox/ directory with config, README, and .gitignore
2. Generate repository ID and fingerprint
3. Create .sageox/.repo_<uuid> marker file
4. Inject 'ox agent prime' into AGENTS.md/CLAUDE.md
5. Install agent hooks and slash commands
6. Stage the created files in git
7. Associate the repo with your team (prompts for team selection)
8. Register repository with SageOx API

Use --team to specify a team by name, slug, or ID, or let ox init prompt you.

On a second machine, git pull the repo first, then run 'ox login' and 'ox init'.
If .sageox/ is already committed, ox init sets up this machine instead: it
installs the git hooks (they do not travel with git pull), restores the
gitignored skills, and syncs your team's context. It does not register the repo
again, and it changes no committed file.

After setup and sync, run 'ox session import' to preview and choose
past Claude Code or Codex sessions from this repo for your team's Ledger.

After init, run 'ox guide getting-started' for a five-minute walkthrough,
or 'ox guide team-rules' to learn how to share AI coworker conventions
across your whole team (Claude, Codex, Amp, etc.).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		initAgentsFlagExplicit = cmd.Flags().Changed("agents")
		defer func() {
			initAgentsFlagExplicit = false
			if flag := cmd.Flags().Lookup("agents"); flag != nil {
				flag.Changed = false
			}
		}()
		return runInit()
	},
}

func init() {
	initCmd.Flags().BoolVarP(&initQuiet, "quiet", "q", false, "suppress non-essential output (default: false)")
	initCmd.Flags().StringVar(&initTeamFlag, "team", "", "team to associate this repo with (name, slug, or ID)")
	initCmd.Flags().BoolVar(&initForce, "force", false, "initialize even if .sageox/ exists on remote")
	initCmd.Flags().StringVar(&initEndpointFlag, "endpoint", "", "SageOx endpoint URL (overrides SAGEOX_ENDPOINT)")
	initCmd.Flags().StringVar(&initAgentsFlag, "agents", "", "comma-separated list of agents to configure (e.g., 'gemini,codex')")
}

// initialCommitReadmeContent is the README placed in .sageox/ when creating
// the initial commit for an empty repository. Kept minimal so the seed commit
// is lightweight.
const initialCommitReadmeContent = `# SageOx Configuration

This directory contains SageOx configuration for this repository.
For more information, visit https://sageox.com
`

// hasCommits returns true if the git repo at gitRoot has at least one commit.
func hasCommits(gitRoot string) bool {
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = gitRoot
	return cmd.Run() == nil
}

// ensureInitialCommit creates a seed commit in an empty git repository so that
// ox init can compute a fingerprint. It writes .sageox/README.md and commits
// only that file, preserving unrelated staged work. If the repo already has
// commits this is a no-op.
//
// The commit uses -c flags to supply a fallback author identity so it succeeds
// even when the user has not configured git user.name / user.email.
func ensureInitialCommit(gitRoot string) error {
	if hasCommits(gitRoot) {
		return nil
	}

	slog.Info("empty repository detected, creating initial commit", "git_root", gitRoot)

	// create .sageox/ directory
	sageoxDir := filepath.Join(gitRoot, ".sageox")
	if err := os.MkdirAll(sageoxDir, 0755); err != nil {
		return fmt.Errorf("create .sageox/: %w", err)
	}

	// write a minimal README
	readmePath := filepath.Join(sageoxDir, "README.md")
	if err := os.WriteFile(readmePath, []byte(initialCommitReadmeContent), 0644); err != nil {
		return fmt.Errorf("write .sageox/README.md: %w", err)
	}

	// stage the file
	addCmd := exec.Command("git", "add", filepath.Join(".sageox", "README.md"))
	addCmd.Dir = gitRoot
	if out, err := addCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git add .sageox/README.md: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	// Scope the commit to the generated README so existing staged work stays staged.
	// Use fallback identity so it works even without git config.
	commitCmd := exec.Command(
		"git",
		"-c", "user.name="+constants.SageOxGitName,
		"-c", "user.email="+constants.SageOxGitEmail,
		"commit", "--only", "-m", "Initialize SageOx configuration",
		"--", filepath.Join(".sageox", "README.md"),
	)
	commitCmd.Dir = gitRoot
	if out, err := commitCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git commit: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	if !initQuiet {
		cli.PrintSuccess("Created initial commit for empty repository")
	}

	return nil
}

// treeHasDir checks whether a git tree-ish contains a directory named dirName.
// git ls-tree exits 0 even when the path is absent (it just produces no output),
// so we must inspect the output rather than the exit code.
func treeHasDir(gitRoot, treeish, dirName string) bool {
	cmd := exec.Command("git", "-C", gitRoot, "ls-tree", "-d", treeish, dirName)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return len(strings.TrimSpace(string(out))) > 0
}

// checkRemoteSageoxExists checks if .sageox/ already exists on the remote default branch.
// Returns (found, stale, error):
//   - found=true: .sageox/ confirmed on remote
//   - stale=true: local tracking refs are behind remote, can't verify
//   - error: on any failure (no remote, etc.) -- caller should silently continue
func checkRemoteSageoxExists(gitRoot string) (found bool, stale bool, err error) {
	// tier 1: check local tracking refs (free, no network)
	for _, ref := range []string{"origin/main", "origin/master"} {
		if treeHasDir(gitRoot, ref, ".sageox") {
			return true, false, nil
		}
	}

	// offline-safe: ls-remote fails for local-only repos; caller treats error as "not found, continue"
	cmd := exec.Command("git", "-C", gitRoot, "ls-remote", "--heads", "origin")
	out, err := cmd.Output()
	if err != nil {
		return false, false, fmt.Errorf("ls-remote failed: %w", err)
	}

	// parse ls-remote output: "<sha>\trefs/heads/<branch>"
	remoteBranches := make(map[string]string) // branch name -> SHA
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		sha := parts[0]
		refPath := parts[1]
		branch := strings.TrimPrefix(refPath, "refs/heads/")
		remoteBranches[branch] = sha
	}

	// check main and master branches
	for _, branch := range []string{"main", "master"} {
		remoteSHA, ok := remoteBranches[branch]
		if !ok {
			continue
		}

		// get local tracking ref SHA
		localRef := "origin/" + branch
		localCmd := exec.Command("git", "-C", gitRoot, "rev-parse", localRef)
		localOut, localErr := localCmd.Output()
		if localErr != nil {
			// no local tracking ref at all -- we're behind
			return false, true, nil
		}
		localSHA := strings.TrimSpace(string(localOut))

		if localSHA == remoteSHA {
			// local is up to date with remote; tier 1 already checked and found nothing
			continue
		}

		// local tracking ref differs from remote -- check if we have the remote commit locally
		catCmd := exec.Command("git", "-C", gitRoot, "cat-file", "-e", remoteSHA)
		if catCmd.Run() != nil {
			// we don't have the remote commit locally; user is behind origin
			return false, true, nil
		}

		// we have the commit object locally; check if it contains .sageox/
		if treeHasDir(gitRoot, remoteSHA, ".sageox") {
			return true, false, nil
		}
	}

	return false, false, nil
}

// runInit configures AI coworker integrations and registers the authenticated
// repository, then prints setup guidance when human-readable output is enabled.
func runInit() error {
	var registeredTeamID string
	// warn if using non-default endpoint (subtle, informational)
	if endpoint.Get() != endpoint.Default {
		fmt.Println(ui.MutedStyle.Render(fmt.Sprintf("Using endpoint: %s", endpoint.Get())))
	}

	// === LOCAL REQUIREMENTS (check before any network calls or file creation) ===

	// require git to be installed
	if err := repotools.RequireVCS(repotools.VCSGit); err != nil {
		return fmt.Errorf("ox init requires git: %w", err)
	}

	// find git root
	gitRoot, err := repotools.FindRepoRoot(repotools.VCSGit)
	if err != nil {
		return errkind.Errorf(errkind.Usage, "not a git repository\n\nox init links a git repository to SageOx. Run it inside the repo you want to link:\n  cd <repo>\n  ox init\n\nTo start a new repository here instead:\n  git init\n  git commit --allow-empty -m \"Initial commit\"\n  ox init")
	}

	// Validate explicit agent names before init changes repository files or makes
	// remote requests. Keep the parsed selection so later setup uses the same
	// adapter names that passed validation.
	var explicitAgents map[string]bool
	if initAgentsFlagWasSet() {
		explicitAgents, err = selectAgentsForInit(gitRoot)
		if err != nil {
			return err
		}
	}

	// Reject unsafe config paths before creating setup files or touching the
	// index. Corrupt JSON remains repairable by ensureSageoxConfig below.
	if _, err := config.LoadProjectConfig(gitRoot); err != nil && !errors.Is(err, config.ErrInvalidProjectConfigJSON) {
		return fmt.Errorf("could not load project config: %w", err)
	}

	// A committed registration can be joined without creating another one.
	if !initForce && joinableInitializedRepo(gitRoot) {
		if initTeamFlag != "" {
			cfg, err := config.LoadProjectConfig(gitRoot)
			if err != nil {
				return err
			}
			if cfg == nil {
				return fmt.Errorf("repository configuration vanished during init")
			}
			ref := strings.TrimSpace(initTeamFlag)
			matchesTeam := strings.EqualFold(ref, cfg.TeamID) || (ref != "" && strings.EqualFold(ref, cfg.TeamName))
			if !matchesTeam {
				return errkind.Errorf(errkind.Usage, "this repo belongs to team %s; use --force to initialize it with a different team", formatTeamLabel(cfg.TeamName, cfg.TeamID))
			}
		}
		if err := runInitJoin(gitRoot); err != nil {
			return err
		}
		if explicitAgents != nil {
			installAgentHooks(gitRoot, initQuiet, explicitAgents)
		}
		return nil
	}

	// check if remote already has .sageox/ (prevents duplicate init race condition)
	if !initForce {
		found, stale, err := checkRemoteSageoxExists(gitRoot)
		if err != nil {
			slog.Debug("remote sageox check skipped", "error", err)
		} else if found {
			fmt.Println()
			cli.PrintWarning("This repo is already initialized on the remote")
			fmt.Println()
			fmt.Println(cli.StyleDim.Render("A teammate has already run 'ox init'. Pull their changes first:"))
			fmt.Printf("  %s\n", cli.StyleCommand.Render("git pull"))
			fmt.Println()
			fmt.Printf("To initialize with a new team anyway: %s\n", cli.StyleCommand.Render("ox init --force"))
			// usage: ox did not fail; the repository needs a git pull
			return cli.Silent(errkind.Errorf(errkind.Usage, "already initialized on the remote"))
		} else if stale {
			fmt.Println()
			cli.PrintWarning("Your branch may be behind the remote")
			fmt.Println()
			fmt.Println(cli.StyleDim.Render("There may be new changes (including initialization) on the remote."))
			fmt.Println(cli.StyleDim.Render("Consider pulling before running 'ox init':"))
			fmt.Printf("  %s\n", cli.StyleCommand.Render("git pull"))
			fmt.Println()
		}
	}

	// === ENDPOINT SELECTION ===
	// Priority: --endpoint flag > SAGEOX_ENDPOINT env var > interactive picker
	if initEndpointFlag != "" {
		resolvedEndpoint := endpoint.NormalizeEndpoint(initEndpointFlag)
		if resolvedEndpoint == "" {
			return errkind.Errorf(errkind.Usage, "invalid --endpoint value: %q", initEndpointFlag)
		}
		_ = os.Setenv(endpoint.EnvVar, resolvedEndpoint) // Setenv fails only on an invalid name
		if !initQuiet {
			fmt.Println()
			fmt.Printf("Using endpoint: %s\n", cli.StyleBold.Render(endpoint.NormalizeSlug(resolvedEndpoint)))
		}
	} else if os.Getenv(endpoint.EnvVar) == "" {
		selectedEndpoint, needsLogin, err := selectInitEndpoint()
		if err != nil {
			return err
		}
		if selectedEndpoint != "" {
			if needsLogin {
				fmt.Println()
				cli.PrintError("Authentication required")
				fmt.Println()
				fmt.Printf("You need to login to %s first.\n", endpoint.NormalizeSlug(selectedEndpoint))
				fmt.Println()
				fmt.Printf("Run %s to authenticate.\n", cli.StyleCommand.Render("ox login"))
				// nothing was initialized, so this must not exit 0
				return cli.Silent(errkind.Errorf(errkind.NotLoggedIn, "ox init requires login to the selected endpoint"))
			}
			_ = os.Setenv(endpoint.EnvVar, selectedEndpoint) // Setenv fails only on an invalid name
			fmt.Println()
			fmt.Printf("Using endpoint: %s\n", cli.StyleBold.Render(endpoint.NormalizeSlug(selectedEndpoint)))
		}
	}

	// === AUTHENTICATION GATE ===
	// ox init requires authentication to associate repos with teams
	authenticated, _ := auth.IsAuthenticated()
	if !authenticated {
		fmt.Println()
		cli.PrintError("Authentication required")
		fmt.Println()
		fmt.Println(cli.StyleDim.Render("ox init requires authentication to associate this repository with your team."))
		fmt.Println()
		fmt.Printf("Run %s to authenticate first.\n", cli.StyleCommand.Render("ox login"))
		fmt.Println()
		return cli.Silent(errkind.Errorf(errkind.NotLoggedIn, "ox init requires authentication"))
	}

	// === TEAM SELECTION ===
	// Fetch user's teams and prompt for selection if multiple teams exist
	var selectedTeamID string
	var selectedTeamName string
	// the user's teams, kept when --team is passed through unresolved, so a
	// server rejection can say what would have worked
	var unresolvedTeamCandidates []api.TeamMembership
	if initTeamFlag != "" {
		// --team has always taken the raw flag value and sent it to the API. Resolving
		// it against the user's teams first means the slug `ox team list` prints and the
		// name the picker shows both work here, matching every other team-taking surface.
		// The list is a convenience, not the authority: a value it does not contain is
		// warned about and passed through for the server to rule on (as `ox invite --team`
		// does), so a stale local list can never block a registration the server would
		// accept. Only a value matching several teams fails here, and it fails before
		// ensureInitialCommit or REPOSITORY SETUP has written anything.
		memberships, fetchErr := fetchTeamMemberships()
		if fetchErr != nil {
			// The picker path below reports a failed fetch and asks whether to
			// continue. This path cannot ask — --team is the non-interactive way in
			// — but it must not degrade silently either: the value is about to reach
			// the server unvalidated. The error body is server text, so it is
			// sanitized before it touches the terminal.
			cli.PrintWarning(fmt.Sprintf("Could not check --team against your teams: %s",
				cli.SanitizeTerminalText(fetchErr.Error())))
		}
		if fetchErr == nil && len(resolveTeamMembership(memberships, initTeamFlag)) == 0 {
			// Right after a fresh login the list can be empty or miss a team just
			// joined (#1335), so ask once more before passing the value through.
			slog.Debug("--team not in the fetched team list; fetching it once more", "team", strings.TrimSpace(initTeamFlag))
			if again, againErr := fetchTeamMemberships(); againErr == nil {
				memberships = again
			}
		}
		resolvedID, resolvedName, err := resolveTeamFlag(initTeamFlag, memberships, fetchErr)
		if err != nil {
			return err
		}
		selectedTeamID = resolvedID
		selectedTeamName = resolvedName
		// --team is honored as given; a shallow clone is only warned.
		// To stderr even under --quiet: agents and CI run `ox init -q --team`
		// in --depth clones, the exact population this warns.
		if warning := shallowTeamFlagWarning(gitRoot); warning != "" {
			cli.PrintWarningTo(os.Stderr, warning)
		}
		if len(resolveTeamMembership(memberships, initTeamFlag)) == 0 {
			unresolvedTeamCandidates = usableTeams(memberships)
		}
	} else {
		// fetch teams from API to determine if selection is needed
		teamClient := api.NewRepoClient()
		currentEP := endpoint.Get()
		token, tokenErr := auth.EnsureValidToken(300)
		if tokenErr != nil {
			slog.Debug("token ensure failed after auth gate passed", "endpoint", currentEP, "error", tokenErr)
		}
		if token != nil && token.AccessToken != "" {
			teamClient.WithAuthToken(token.AccessToken)
		} else {
			slog.Warn("no usable token for team fetch despite passing auth gate", "endpoint", currentEP, "token_err", tokenErr)
		}

		reposResp, err := teamClient.GetRepos()
		if err != nil {
			slog.Debug("failed to fetch teams", "error", err)
			cli.PrintWarning(fmt.Sprintf("Could not fetch teams from %s: %v", endpoint.NormalizeSlug(currentEP), err))
			fmt.Println()
			if teamErr := confirmContinueWithoutTeam(currentEP); teamErr != nil {
				return teamErr
			}
		} else if reposResp != nil && len(reposResp.TeamMembershipsFromRepos()) > 0 {
			// the repo may already be bound to a team from a prior init —
			// pre-select and mark that row so re-running ox init doesn't
			// silently rebind it to whatever sorts first.
			var currentTeamID string
			if existingCfg, cfgErr := config.LoadProjectConfig(gitRoot); cfgErr == nil && existingCfg != nil {
				currentTeamID = existingCfg.TeamID
			}
			// A fresh clone of an open-source project the caller is a member
			// of: offer that team, so this clone joins the repo the project
			// already registered instead of minting a new one elsewhere.
			var suggestedTeamID string
			if currentTeamID == "" {
				suggestedTeamID = suggestOpenSourceTeam(context.Background(), gitRoot, reposResp.TeamMembershipsFromRepos())
			}
			selectedTeamID, selectedTeamName, err = selectTeamWithSuggestion(reposResp.TeamMembershipsFromRepos(), currentTeamID, suggestedTeamID)
			if err != nil {
				return fmt.Errorf("team selection canceled: %w", err)
			}
		} else if reposResp != nil {
			proceed, promptErr := promptNoTeams()
			if promptErr != nil {
				return fmt.Errorf("team selection canceled: %w", promptErr)
			}
			if !proceed {
				// nothing was initialized: the person is creating a team first
				return silentFailure(errkind.Usage, "no team yet: handed off to the dashboard", nil)
			}
		}
	}

	// Resolve required input before creating the seed commit or touching the index.
	if err := ensureInitialCommit(gitRoot); err != nil {
		return fmt.Errorf("failed to create initial commit: %w", err)
	}

	// compute fingerprint (now guaranteed to have at least one commit)
	fingerprint, err := repotools.ComputeFingerprint()
	if err != nil {
		fmt.Fprintln(os.Stderr)
		cli.PrintError("git repository has no commits")
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, cli.StyleDim.Render(fmt.Sprintf("%s requires at least one commit for repository fingerprinting.", cli.StyleCommand.Render("ox init"))))
		return silentFailure(errkind.Other, "git repository has no commits", err)
	}

	// offline-safe: remote hashes are optional; registration works for local-only repos
	if hashErr := fingerprint.WithRemoteHashes(); hashErr != nil {
		cli.PrintWarning(fmt.Sprintf("Could not add remote hashes: %v", hashErr))
	}

	sageoxDir := filepath.Join(gitRoot, ".sageox")

	// central tracker for all files created/modified during init (rollback + staging)
	tracker := newInitTracker(gitRoot)

	// === REPOSITORY SETUP ===
	if !initQuiet {
		fmt.Println()
		fmt.Println(ui.RenderCategory("Repository Setup"))
	}

	// create .sageox directory if it doesn't exist
	sageoxInfo, sageoxErr := os.Stat(sageoxDir)
	sageoxExists := sageoxErr == nil && sageoxInfo.IsDir()
	if !sageoxExists {
		tracker.isFreshInit = true
		if err := os.MkdirAll(sageoxDir, 0755); err != nil {
			return fmt.Errorf("failed to create .sageox directory: %w", err)
		}
		tracker.trackCreatedDir(sageoxDir)
	}

	// check for existing repo marker first
	existingMarkerRepoIDs, _ := detectExistingRepoMarkers(sageoxDir)
	var repoID string
	markerAlreadyExists := len(existingMarkerRepoIDs) > 0

	if markerAlreadyExists {
		// use existing repo ID from first marker (oldest by UUIDv7)
		repoID = existingMarkerRepoIDs[0]
		if !initQuiet {
			cli.PrintSuccess(fmt.Sprintf("Mapping to existing .sageox/.repo_%s", extractUUIDSuffix(repoID)))
		}
	} else {
		// generate new repository ID
		repoID = repotools.GenerateRepoID()
	}

	// extract repo_salt and remote hashes from fingerprint (for backward compatibility)
	var repoSalt string
	var repoRemoteHashes []string
	if fingerprint != nil {
		repoSalt = fingerprint.FirstCommit
		repoRemoteHashes = fingerprint.RemoteHashes
	}

	// resolve user identities (needed for both marker creation and API registration)
	identities, err := identity.Resolve()
	if err != nil {
		slog.Debug("failed to resolve identities", "error", err)
	}

	// create or upgrade config.json
	// This logic is shared with ox doctor --fix via ensureSageoxConfig()
	configPath := filepath.Join(sageoxDir, "config.json")
	// snapshot an existing regular config before ensureSageoxConfig upgrades it
	// in place, or a refused registration keeps the upgrade (GH #2028)
	statInfo, statErr := os.Lstat(configPath)
	configExisted := statErr == nil && statInfo.Mode().IsRegular()
	if configExisted {
		tracker.trackModifiedFile(configPath)
	}
	// a dangling config symlink is kept: init writes through it and creates
	// the target, so the target is what rollback has to remove
	configTarget := danglingSymlinkTarget(configPath)
	configResult := ensureSageoxConfig(gitRoot)
	if configResult == configCreated && !configExisted {
		if configTarget != "" {
			tracker.trackCreatedFile(configTarget)
			// stageAll stages the link itself, so its index entry needs
			// restoring even when the metadata update below never snapshots it
			tracker.trackIndexEntry(configPath)
		} else {
			tracker.trackCreatedFile(configPath)
		}
	}
	if configResult == configError {
		delete(tracker.modifiedFiles, configPath)
		tracker.rollback(initQuiet)
		return errors.New("could not update .sageox/config.json")
	}

	// update config.json with repo_id and repo_remote_hashes only if changed
	cfg, err := config.LoadProjectConfig(gitRoot)
	if err != nil {
		delete(tracker.modifiedFiles, configPath)
		tracker.rollback(initQuiet)
		return fmt.Errorf("could not load project config: %w", err)
	}
	metadataChanged := false

	// only update repo_id if not already set (preserve existing IDs)
	if cfg.RepoID == "" {
		cfg.RepoID = repoID
		metadataChanged = true
	}

	// only update remote hashes if they changed
	if !stringSlicesEqual(cfg.RepoRemoteHashes, repoRemoteHashes) {
		cfg.RepoRemoteHashes = repoRemoteHashes
		metadataChanged = true
	}

	if metadataChanged {
		tracker.trackModifiedFile(configPath)
		if err := config.SaveProjectConfig(gitRoot, cfg); err != nil {
			if configResult == configPreserved {
				delete(tracker.modifiedFiles, configPath)
			}
			tracker.rollback(initQuiet)
			return fmt.Errorf("could not save project config: %w", err)
		}
	}

	// create .repo_<uuid> marker file only after config writes succeed so a
	// refused read-only config never leaves a stray marker behind
	if !markerAlreadyExists {
		markerID := repoID
		if cfg.RepoID != "" && joinRepoIDPattern.MatchString(cfg.RepoID) {
			markerID = cfg.RepoID
		}
		markerPath := filepath.Join(sageoxDir, ".repo_"+extractUUIDSuffix(markerID))
		if _, err := os.Lstat(markerPath); errors.Is(err, os.ErrNotExist) {
			if err := createRepoMarker(sageoxDir, markerID, repoSalt, identities, fingerprint); err != nil {
				cli.PrintWarning(fmt.Sprintf("Could not create repo marker: %v", err))
			} else {
				tracker.trackCreatedFile(markerPath)
			}
		}
	}

	// create README.md if it doesn't exist
	// The generated README is rendered again after API registration supplies the dashboard IDs.
	readmePath := filepath.Join(sageoxDir, "README.md")
	if _, err := os.Stat(readmePath); os.IsNotExist(err) {
		if err := createSageoxReadme(readmePath, nil); err != nil {
			return fmt.Errorf("failed to create README.md: %w", err)
		}
		tracker.trackCreatedFile(readmePath)
	}

	// create or merge .gitignore
	gitignorePath := filepath.Join(sageoxDir, ".gitignore")
	if _, err := os.Stat(gitignorePath); os.IsNotExist(err) {
		if err := createSageoxGitignore(gitignorePath); err != nil {
			return fmt.Errorf("failed to create .gitignore: %w", err)
		}
		tracker.trackCreatedFile(gitignorePath)
	} else {
		// file exists - merge any missing required entries
		content, err := os.ReadFile(gitignorePath)
		if err != nil {
			return fmt.Errorf("failed to read .gitignore: %w", err)
		}
		merged, changed := mergeGitignoreEntries(string(content))
		if changed {
			tracker.trackModifiedFile(gitignorePath)
			if err := os.WriteFile(gitignorePath, []byte(merged), 0644); err != nil {
				return fmt.Errorf("failed to update .gitignore: %w", err)
			}
		}
	}

	// GH #732: ox used to append `.sageox/kb/` to the project's *root*
	// .gitignore. That rule now lives in .sageox/.gitignore as `kb/`,
	// written moments ago by the block above. Clean the stale line out of
	// the file the developer owns.
	//
	// The removal is behavior-preserving by construction, which is the
	// whole safety argument: it is gated on the replacement being
	// verifiably present, and `kb/` in .sageox/.gitignore ignores exactly
	// the paths `.sageox/kb/` ignored from the root. Not one previously
	// ignored path becomes tracked. Only an exact match is removed, so
	// hand-added entries and every other `.sageox/*` rule survive.
	//
	// Snapshot BEFORE the write: trackModifiedFile captures current
	// content eagerly, so tracking afterwards would make rollback restore
	// the polluted version rather than the original.
	rootGitignore := filepath.Join(gitRoot, ".gitignore")
	if sageoxGitignoreHasKBRule(gitRoot) {
		tracker.trackModifiedFile(rootGitignore)
		switch removed, err := sageoxignore.RemoveLine(rootGitignore, sageoxignore.LegacyRootKBLine); {
		case err != nil:
			cli.PrintWarning(fmt.Sprintf("Could not clean up project .gitignore: %v", err))
		case removed:
			// we modified a file the user very likely tracks — stage it
			// so the cleanup actually lands in their commit.
			tracker.trackForceStage(rootGitignore)
		}
	}

	// add SageOx entries to .gitattributes
	gitattrsPath := filepath.Join(gitRoot, ".gitattributes")
	gitattrsExisted := fileExists(gitattrsPath)
	if gitattrsExisted {
		tracker.trackModifiedFile(gitattrsPath)
	}
	if _, err := EnsureGitattributes(gitRoot); err != nil {
		cli.PrintWarning(fmt.Sprintf("Could not update .gitattributes: %v", err))
	} else if !gitattrsExisted && fileExists(gitattrsPath) {
		tracker.trackCreatedFile(gitattrsPath)
	}

	// single summary line for the entire repository setup section
	if !initQuiet {
		if tracker.isFreshInit {
			cli.PrintSuccess("Created .sageox/ config directory")
		} else {
			cli.PrintPreserved(".sageox/ config directory")
		}
	}

	// === AGENT INTEGRATION ===

	// prompt for which agents to configure
	selectedAgents := explicitAgents
	if selectedAgents == nil {
		selectedAgents, err = selectAgentsForInit(gitRoot)
		if err != nil {
			// user canceled — default to Claude Code only
			if !initQuiet {
				cli.PrintWarning("Agent selection canceled, defaulting to Claude Code")
			}
			selectedAgents = map[string]bool{"claude-code": true}
		}
	}

	if !initQuiet {
		fmt.Println()
		fmt.Println(ui.RenderCategory("AI Coworker Integration"))
	}

	// inject ox agent prime into agent config (only if Claude Code selected)
	var injectionResults []fileInjectionResult
	if selectedAgents["claude-code"] {
		// snapshot AGENTS.md / CLAUDE.md before injection (for rollback of modifications)
		for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
			p := filepath.Join(gitRoot, name)
			if fileExists(p) {
				tracker.trackModifiedFile(p)
			}
		}

		var injErr error
		injectionResults, injErr = injectOxPrime(gitRoot)
		if injErr != nil {
			cli.PrintWarning(fmt.Sprintf("Could not set up Claude Code: %v", injErr))
		} else {
			for _, r := range injectionResults {
				p := filepath.Join(gitRoot, r.file)
				if r.status == injectedNew || r.status == symlinkCreated {
					tracker.trackCreatedFile(p)
				}
				// Stage everything this pass actually wrote. The later marker
				// pass cannot cover these: it sees AGENTS.md / CLAUDE.md as
				// alreadyPresent (this pass just put the marker there), so
				// gating staging on the marker results alone left the two
				// primary instruction files out of the init commit entirely —
				// the GH #731 symptom, for the files it matters most for.
				if r.status != alreadyPresent {
					tracker.trackForceStage(p)
				}
			}
		}
	}

	// snapshot pre-existing instruction files for rollback BEFORE markers mutate
	// them — trackModifiedFile reads content eagerly, so snapshotting after
	// EnsureInstructionFileMarkers would capture the already-modified content.
	for _, t := range DetectedInstructionFiles(gitRoot) {
		if t.Exists {
			tracker.trackModifiedFile(filepath.Join(gitRoot, t.Path))
		}
	}

	// inject ox:prime markers into all detected agent instruction files (multi-platform)
	instrResults, instrErr := EnsureInstructionFileMarkers(gitRoot)
	if instrErr != nil {
		slog.Warn("failed to inject instruction file markers", "error", instrErr)
	}
	// after an error too: the files written before it need rollback and staging
	for _, r := range instrResults {
		slog.Debug("instruction file marker", "file", r.File, "status", r.Status, "agent", r.AgentType)
		// only newly-created files need create-tracking; pre-existing files
		// were already snapshotted for rollback above
		if r.Status == injectedNew {
			tracker.trackCreatedFile(filepath.Join(gitRoot, r.File))
		}
		// Stage ONLY the instruction files ox actually wrote to. Staging
		// every *detected* file would sweep in a user's own uncommitted
		// edits to e.g. GEMINI.md that ox never touched — the same
		// over-staging hazard as accepting a repo-root pathspec.
		if r.Status == injectedNew || r.Status == injectedUpgrade {
			tracker.trackForceStage(filepath.Join(gitRoot, r.File))
		}
	}

	// A pre-existing .devin/config.json holds the user's own Devin settings, so
	// staging below treats it differently from one init creates.
	devinConfig := devinConfigPath(gitRoot)
	devinConfigExisted := selectedAgents["devin"] && !HasDevinPlugin(gitRoot) && fileExists(devinConfig)

	// Adapters report the files they write only afterwards, so the user's own
	// settings are read before any of them runs.
	agentFilesBefore := snapshotAgentFiles(gitRoot)

	// detect and install agent hooks
	// installAgentHooks returns absolute, existence-verified paths inside
	// gitRoot — do NOT re-join against gitRoot here. Doing so was half of
	// GH #731: adapters that already returned absolute paths became
	// <root><root>/.codex/hooks.json, and one such entry failed the whole
	// `git add`, leaving even .claude/settings.json unstaged.
	installedHooks, stageOnly := installAgentHooks(gitRoot, true, selectedAgents) // quiet — summarized below
	tracker.trackInstalledFiles(agentFilesBefore, installedHooks)
	if selectedAgents["claude-code"] {
		// user-scope Claude Code plugin, not a repo file: nothing to stage or roll back
		ensureUsagePane(initQuiet)
	}
	// Machine-local Conductor settings, not a repo file: nothing to stage or
	// roll back.
	ensureConductorRunScript(gitRoot, initQuiet)

	// Snapshot every scoped ignore file that ALREADY EXISTS, before writing any of
	// them. trackModifiedFile snapshots eagerly, at call time — so calling it after
	// the write would capture the already-modified bytes and rollback would
	// "restore" the ox block into the user's file instead of removing it.
	for _, f := range scopedIgnoreFiles() {
		abs := filepath.Join(gitRoot, f.Dir, ".gitignore")
		// ox writes only to a regular file; reading a link to a pipe would hang
		if info, err := os.Lstat(abs); err == nil && info.Mode().IsRegular() {
			tracker.trackModifiedFile(abs)
		}
	}

	// Write the ox-managed ignore block BEFORE anything is staged, so the rule
	// that hides ox's own files exists in the tree before the index is touched.
	// Warn on UNPROTECTED as well as on error. A directory ox cannot own — a
	// symlinked or non-regular .gitignore — is reported as unprotected and returns
	// no error at all, so an error-only check goes silent in exactly the case the
	// user most needs to hear about: ox's files are about to exist in that
	// directory with nothing hiding them from git.
	ignoreFiles, unprotected, ignoreErr := skillmanager.EnsureScopedIgnoreFilesForDirs(gitRoot, nil)
	if !initQuiet {
		if ignoreErr != nil {
			cli.PrintWarning(fmt.Sprintf("Could not write ox ignore rules: %v", ignoreErr))
		}
		if len(unprotected) > 0 {
			cli.PrintWarning(fmt.Sprintf(
				"Could not write ox ignore rules in %s — ox files there will be visible to git; "+
					"remove or rename the blocking path and rerun `ox doctor --fix`",
				strings.Join(unprotected, ", ")))
		}
	}
	trackScopedIgnoreFilesForInit(tracker, gitRoot, ignoreFiles, ignoreErr)

	// Every installed path is tracked for ROLLBACK above, but only the
	// non-reserved ones are staged — see stageableInstalledPaths for why.
	for _, hookFile := range stageableInstalledPaths(gitRoot, slices.Concat(installedHooks, stageOnly)) {
		// A pre-existing .devin/config.json the user keeps out of git may hold
		// local secrets (e.g. mcpServers env): never force-add it.
		if devinConfigExisted && hookFile == devinConfig && gitPathIsIgnoredRespectingIndex(gitRoot, devinConfig) {
			continue
		}
		tracker.trackForceStage(hookFile)
	}

	// Commands remain an adapter compatibility surface. Skills and ox-owned
	// rules are projected together by the central inventory reconciler.

	// single summary line for the entire integration section
	if !initQuiet {
		hasNew := len(injectionResults) > 0
		for _, r := range injectionResults {
			if r.status == injectedNew || r.status == injectedUpgrade {
				hasNew = true
				break
			}
		}
		if hasNew || len(installedHooks) > 0 {
			cli.PrintSuccess("Installed AI coworker integrations and skills")
		} else {
			cli.PrintPreserved("AI coworker integrations and skills")
		}
	}

	// === GIT & REGISTRATION ===
	if !initQuiet {
		fmt.Println()
		fmt.Println(ui.RenderCategory("Git & Registration"))
	}

	// stage all tracked files in git
	tracker.stageAll()
	if !initQuiet && isGitRepo(gitRoot) {
		cli.PrintSuccess("Staged files in git")
	}

	// call API to register repository
	// check for endpoint mismatch
	currentEndpoint := endpoint.Get()
	proceed, confirmErr := confirmEndpointRebind(cfg.Endpoint, currentEndpoint)
	if confirmErr != nil || !proceed {
		// Init did not complete, so undo everything this run created, modified
		// and staged — exactly as a failed registration below does. Returning
		// here without rolling back leaves .sageox and the instruction-file
		// edits on disk AND in the index, which makes an abort look like a
		// half-finished init.
		tracker.rollback(initQuiet)
		return confirmErr
	}

	initAt := time.Now().UTC().Format(time.RFC3339)

	// build request with required and optional fields
	req := &api.RepoInitRequest{
		RepoID: cfg.RepoID,
		Type:   "git",
		InitAt: initAt,
	}

	// add team if selected (either via --team flag or interactive selection)
	if selectedTeamID != "" {
		req.Teams = []string{selectedTeamID}
	}

	// add optional fields
	if repoSalt != "" {
		req.RepoSalt = repoSalt
	}
	if len(repoRemoteHashes) > 0 {
		req.RepoRemoteHashes = repoRemoteHashes
	}
	if fingerprint != nil {
		req.Fingerprint = &api.RepoFingerprint{
			FirstCommit:        fingerprint.FirstCommit,
			MonthlyCheckpoints: fingerprint.MonthlyCheckpoints,
			AncestrySamples:    fingerprint.AncestrySamples,
			RemoteHashes:       fingerprint.RemoteHashes,
		}
	}

	// add identities
	req.Identities = identities

	// keep backward compat fields from primary
	if identities != nil && identities.Primary != nil {
		req.CreatedByEmail = identities.Primary.Email
		req.CreatedByName = identities.Primary.Name
	}

	// set display name from remote origin (e.g. "sageox/ox") or directory name
	if name := repotools.GetRepoName(gitRoot); name != "" {
		req.Name = name
	}

	// detect if repo is public
	isPublic, _ := repotools.IsPublicRepo()
	req.IsPublic = isPublic

	// create client and add auth token (already verified authenticated above)
	regClient := api.NewRepoClient()
	if token, err := auth.EnsureValidToken(300); err == nil && token != nil && token.AccessToken != "" {
		regClient.WithAuthToken(token.AccessToken)
	}

	// tracks whether daemon sync was confirmed (used for next-steps guidance)
	daemonSynced := false

	// call API
	resp, err := regClient.RegisterRepo(req)
	if err != nil {
		// API registration failed - rollback all tracked files
		tracker.rollback(initQuiet)
		return registrationFailureError(err, regClient.Endpoint(), cfg.TeamID, initTeamFlag, unresolvedTeamCandidates)
	} else if resp == nil {
		// 404 - endpoint not yet deployed
		if !initQuiet {
			cli.PrintPreserved("API registration skipped (endpoint not available)")
		}
		// still persist the selected endpoint so subsequent commands use it
		cfg.Endpoint = endpoint.Get()
		if err := config.SaveProjectConfig(gitRoot, cfg); err != nil {
			cli.PrintWarning(fmt.Sprintf("Could not save config: %v", err))
		}
	} else {
		// handle duplicate detection: server found an existing repo with matching remote hashes
		if resp.ExistingRepoID != "" && !initQuiet {
			cli.PrintWarning(resp.DuplicateWarning)
		}

		// success - update config with all server-returned info
		// repo_id may differ if server assigned canonical ID or dedup matched existing repo
		if resp.RepoID != "" && resp.RepoID != cfg.RepoID {
			// rename local marker to match the canonical repo_id
			if err := api.RenameRepoMarker(gitRoot, cfg.RepoID, resp.RepoID); err != nil {
				slog.Debug("failed to rename repo marker after dedup", "error", err)
			}
			cfg.RepoID = resp.RepoID
		}
		if resp.TeamID != "" {
			cfg.TeamID = resp.TeamID
			registeredTeamID = resp.TeamID
		}
		if selectedTeamName != "" {
			cfg.TeamName = selectedTeamName
		}
		// store endpoint used for registration
		cfg.Endpoint = endpoint.Get()
		if err := config.SaveProjectConfig(gitRoot, cfg); err != nil {
			cli.PrintWarning(fmt.Sprintf("Could not save config: %v", err))
		} else if !initQuiet {
			cli.PrintSuccess(fmt.Sprintf("Registered with SageOx (team: %s)", formatTeamLabel(selectedTeamName, resp.TeamID)))
		}

		daemonSynced = syncMachineWithTeam(regClient, sageoxDir, cfg.RepoID, true)
	}

	// Both successful paths have a repo ID, even if registration was skipped.
	if err := finalizeGeneratedSageoxReadme(readmePath, cfg); err != nil {
		cli.PrintWarning(fmt.Sprintf("Could not update README.md with links: %v", err))
	}
	if isGitRepo(gitRoot) {
		if err := ForceAddSageoxFiles(); err != nil {
			cli.PrintWarning(fmt.Sprintf("Could not re-stage .sageox files: %v", err))
		}
	}

	if !initQuiet {
		// the docking box: what is now connected to what, and who can read the
		// sessions that flow between them. Framed only at a terminal.
		onTeam := resp != nil && resp.RepoID != "" && resp.TeamID != ""
		fmt.Println()
		fmt.Println(initDockFor(gitRoot, cfg, onTeam).Render(isTerminalWriter(os.Stdout)))

		// the first thing to try, above the steps: the steps are chores, this is the payoff
		fmt.Println()
		fmt.Println(ui.RenderTryFirst())

		// next steps - THE primary call to action
		fmt.Println(ui.RenderCategory("Next Steps"))
		fmt.Println()

		// next steps use a counter so numbering adjusts based on daemon status
		step := 1

		// step N: commit and push (files are already staged by ForceAddSageoxFiles)
		// NOTE: do NOT suggest -a flag — we explicitly staged only .sageox/ files.
		// Using -a could accidentally commit unrelated working tree changes.
		fmt.Printf("  %d. Commit and push SageOx files:\n", step)
		fmt.Printf("     %s\n", cli.StyleCommand.Render("git commit -m 'SageOx init' && git push"))
		step++

		// step N (conditional): if daemon sync was not confirmed, tell user to run ox sync
		if !daemonSynced {
			fmt.Printf("  %d. Run %s to start background sync\n", step, cli.StyleCommand.Render("ox sync"))
			step++
		}

		// step N: health check
		fmt.Printf("  %d. Run %s to confirm everything is working properly\n", step, cli.StyleCommand.Render("ox doctor"))
		step++

		if selectedAgents["codex"] && hasCodexHooks(false) {
			fmt.Printf("  %d. %s\n", step, codexHookTrustHint)
			step++
		}

		// step N: invite teammates — ox team invite sends the invitations directly,
		// so this no longer sends people to the dashboard to copy a link.
		// Only a team the server just confirmed may appear in a runnable command:
		// cfg.TeamID can be a repository-controlled default.
		if registeredTeamID != "" {
			teamLabel := cfg.TeamName
			if teamLabel == "" {
				teamLabel = registeredTeamID
			}
			fmt.Printf("  %d. Invite teammates (%s):\n", step, teamLabel)
			fmt.Printf("     Run %s\n", cli.StyleCommand.Render("ox team invite alice@example.com,bob@example.com --team "+shellQuote(registeredTeamID)))
		} else {
			fmt.Printf("  %d. Invite teammates with %s\n", step, cli.StyleCommand.Render("ox team invite <email>... --team <slug>"))
		}
		step++

		// step N: start Claude Code (ox will auto-prime and surface team context)
		fmt.Printf("  %d. Start Claude Code in this repo — ox will auto-prime and surface your team context\n", step)
		step++

		// Old IDs can survive skipped or partial registration and later reinit.
		// Only a freshly confirmed repo and team qualify for the import step.
		if resp != nil && resp.RepoID != "" && resp.TeamID != "" {
			printInitSessionImportStep(gitRoot, cfg, step)
		}

		// the optional Claude Code add-ons, offered once per machine
		offerInitAddons(os.Stdout)

		// show team context sync status so user knows what's happening in the background
		if cfg.TeamID != "" {
			tc := config.FindRepoTeamContext(gitRoot)
			if tc != nil {
				fmt.Println()
				fmt.Printf("  Team context syncing to: %s\n", tc.Path)
				fmt.Printf("  Run %s to check sync progress.\n", cli.StyleCommand.Render("ox status"))
			}
		}

		// show contextual tip
		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("init", tips.AlwaysShow, initQuiet, !userCfg.AreTipsEnabled(), false)
	}

	return nil
}

// initAutoStartDaemon is autoStartDaemon, swappable because the real one
// spawns `ox daemon start` from the running executable, which in a test is the
// test binary.
var initAutoStartDaemon = autoStartDaemon

// initDaemonReadyPoll is the sleep between daemon health checks after auto-start.
var initDaemonReadyPoll = 100 * time.Millisecond

// syncMachineWithTeam makes this machine able to reach the team: it saves the
// git credentials for the project's endpoint, then starts the daemon (or asks
// the running one) to clone the team context and ledger. The daemon half is
// best effort: its own timer syncs later. It reports whether a sync request
// was accepted, so the next steps can say whether `ox sync` is still needed.
//
// Shared by first-time init and by the second-machine join, so both leave a
// machine in the same state. updateMarker is false for the join, which must not
// edit a committed file.
func syncMachineWithTeam(regClient *api.RepoClient, sageoxDir, repoID string, updateMarker bool) (daemonSynced bool) {
	// fetch git credentials from /api/v1/cli/repos (source of truth for team context URLs)
	if err := fetchAndSaveGitCredentials(regClient); err != nil {
		slog.Warn("failed to fetch git credentials", "error", err)
	} else {
		if !initQuiet {
			cli.PrintPreserved("Git credentials synced")
		}
		// update marker file with cached URLs from credentials. The marker is a
		// committed file: the join leaves it alone.
		if updateMarker {
			if err := updateMarkerWithCachedURLs(sageoxDir, repoID, endpoint.Get()); err != nil {
				slog.Debug("failed to update marker with cached URLs", "error", err)
			}
		}
	}

	// start daemon and trigger sync (clone team contexts and ledger)
	// per IPC architecture: init starts daemon if not running
	if daemon.IsRunning() {
		client := daemon.NewClientForCurrentRepo()
		if err := client.RequestSync(); err != nil {
			slog.Debug("failed to request sync from running daemon", "error", err)
		} else {
			daemonSynced = true
		}
	} else {
		if err := initAutoStartDaemon(); err != nil {
			slog.Debug("failed to auto-start daemon", "error", err)
		} else {
			// wait up to 2s for daemon to be ready, then request sync.
			// on slow machines or under Gatekeeper verification this may
			// not be enough -- the daemon's own timer will sync later.
			healthy := false
			for i := 0; i < 20; i++ {
				time.Sleep(initDaemonReadyPoll)
				if daemon.IsHealthy() == nil {
					healthy = true
					break
				}
			}
			if healthy {
				client := daemon.NewClientForCurrentRepo()
				if err := client.RequestSync(); err != nil {
					slog.Debug("failed to request sync after daemon start", "error", err)
				} else {
					daemonSynced = true
				}
			} else {
				slog.Debug("daemon did not become healthy within 2s after auto-start; sync deferred to daemon timer")
				if !initQuiet {
					cli.PrintInfo("Background sync starting — run " + cli.StyleCommand.Render("ox status") + " to check progress")
				}
			}
		}
	}

	return daemonSynced
}

// printInitSessionImportStep is deterministic setup help, independent of tips.
// Sync requests do not establish import readiness; the importer owns preflight.
func printInitSessionImportStep(gitRoot string, projectCfg *config.ProjectConfig, step int) {
	if initQuiet || (cfg != nil && (cfg.JSON || cfg.Quiet)) || projectCfg == nil ||
		projectCfg.RepoID == "" || projectCfg.TeamID == "" ||
		!config.ResolveSessionRecording(gitRoot).ShouldRecord() {
		return
	}

	fmt.Printf("  %d. Bring past Claude and Codex sessions into your team's Ledger:\n", step)
	fmt.Printf("     Run %s\n", cli.StyleCommand.Render("ox session import"))
}

// fetchGitCredentials fetches git credentials from GET /api/v1/cli/repos (team context repos only).
// Returns the credentials without saving them. Ledger URLs come from a separate API.
func fetchGitCredentials(client *api.RepoClient) (*gitserver.GitCredentials, error) {
	return client.GetGitCredentials(context.Background())
}

// fetchAndSaveGitCredentials fetches git credentials from GET /api/v1/cli/repos
// and saves them locally. This is the source of truth for team context URLs (not ledgers).
// Credentials are saved per-endpoint to support multi-endpoint setups.
func fetchAndSaveGitCredentials(client *api.RepoClient) error {
	creds, err := fetchGitCredentials(client)
	if err != nil {
		return err
	}
	if creds == nil {
		return nil // no repos available yet
	}

	// save credentials for this specific endpoint
	clientEndpoint := client.Endpoint()
	if clientEndpoint == "" {
		clientEndpoint = endpoint.Get()
	}
	if err := gitserver.SaveCredentialsForEndpoint(clientEndpoint, *creds); err != nil {
		return fmt.Errorf("save credentials: %w", err)
	}

	return nil
}

// repoMarker represents the .sageox/.repo_<uuid> marker file contents
type repoMarker struct {
	RepoID       string                     `json:"repo_id"`
	Type         string                     `json:"type"`
	InitAt       string                     `json:"init_at"`
	InitByGitHub string                     `json:"init_by_github,omitempty"`
	RepoSalt     string                     `json:"repo_salt"`
	Endpoint     string                     `json:"endpoint"` // SageOx endpoint URL
	Fingerprint  *repotools.RepoFingerprint `json:"fingerprint,omitempty"`
}

// A normalized GitHub URL could also be a local path like github.com/owner/repo.
// Only accept unambiguous HTTPS and SSH forms with an owner and repository.
var markerGitHubOrigin = regexp.MustCompile(`(?i)^(https://github\.com(:443)?/|ssh://git@github\.com(:22)?/|ssh://git@ssh\.github\.com:443/|git@github\.com:)[a-z0-9][a-z0-9-]*/\.*[a-z0-9_-][a-z0-9._-]*/?$`)

// Git can rewrite a configured URL or push somewhere else. Require a single
// origin with matching fetch and push URLs. These commands only read local config.
func hasGitHubMarkerOrigin(root string) bool {
	read := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.Output()
		return strings.TrimSuffix(string(out), "\n"), err
	}
	origin, err := read("config", "--get-all", "remote.origin.url")
	if err != nil || !markerGitHubOrigin.MatchString(origin) {
		return false
	}
	if fetch, err := read("remote", "get-url", "--all", "origin"); err != nil || fetch != origin {
		return false
	}
	if push, err := read("remote", "get-url", "--push", "--all", "origin"); err != nil || push != origin {
		return false
	}
	// An absent pushurl inherits the fetch URL (git config exits 1).
	push, err := read("config", "--get-all", "remote.origin.pushurl")
	if err != nil {
		var exit *exec.ExitError
		return errors.As(err, &exit) && exit.ExitCode() == 1
	}
	return push == origin
}

// createRepoMarker creates the .sageox/.repo_<uuid> marker file
// This file contains repository initialization metadata including fingerprint
func createRepoMarker(sageoxDir, repoID, repoSalt string, identities *identity.ResolvedIdentities, fingerprint *repotools.RepoFingerprint) error {
	// extract UUID portion from repo_id (everything after "repo_")
	uuidPart := extractUUIDSuffix(repoID)

	markerPath := filepath.Join(sageoxDir, ".repo_"+uuidPart)

	// prepare marker content
	marker := repoMarker{
		RepoID:      repoID,
		Type:        "git",
		InitAt:      time.Now().UTC().Format(time.RFC3339),
		RepoSalt:    repoSalt,
		Endpoint:    endpoint.Get(),
		Fingerprint: fingerprint,
	}

	// Identity resolution considers all remotes. Only attribute this committed
	// marker when the project's own origin is on GitHub.
	if identities != nil && identities.GitHub != nil && identities.GitHub.Verified &&
		hasGitHubMarkerOrigin(filepath.Dir(sageoxDir)) {
		marker.InitByGitHub = identities.GitHub.Username
	}

	// marshal to JSON
	data, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal marker: %w", err)
	}

	// write to file
	if err := os.WriteFile(markerPath, data, 0644); err != nil {
		return fmt.Errorf("failed to write marker file: %w", err)
	}

	return nil
}

// extractUUIDSuffix extracts the UUID portion from a repo_id
// Example: "repo_01jfk3mab..." -> "01jfk3mab..."
func extractUUIDSuffix(repoID string) string {
	return strings.TrimPrefix(repoID, "repo_")
}

// formatTeamLabel renders the team this repo was just bound to. init already holds
// the team's name whenever the user picked it from the selector, so lead with that
// and keep the ID alongside — the ID is what --team accepts and what the dashboard
// URL uses. Falls back to the bare ID when no name is available, which is the --team
// path: passing a team ID skips the team fetch, so no name is ever retrieved.
func formatTeamLabel(name, id string) string {
	if strings.TrimSpace(name) == "" {
		return id
	}
	return fmt.Sprintf("%s (%s)", name, id)
}

// stringSlicesEqual compares two string slices for equality
func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// createSageoxReadme creates the .sageox/README.md file
// If cfg is provided and has repo/team IDs, includes SageOx dashboard links
func createSageoxReadme(path string, cfg *config.ProjectConfig) error {
	return os.WriteFile(path, []byte(GetSageoxReadmeContent(cfg)), 0644)
}

// finalizeGeneratedSageoxReadme adds dashboard links to the generated README
// after registration, without overwriting an existing customized README.
func finalizeGeneratedSageoxReadme(path string, cfg *config.ProjectConfig) error {
	if cfg == nil {
		return nil
	}

	// read existing content
	existingContent, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read README.md: %w", err)
	}

	content := string(existingContent)
	if content != GetSageoxReadmeContent(nil) && content != initialCommitReadmeContent {
		return nil
	}
	expected := GetSageoxReadmeContent(cfg)
	if content == expected {
		return nil
	}

	if err := os.WriteFile(path, []byte(expected), 0644); err != nil {
		return fmt.Errorf("failed to write README.md: %w", err)
	}

	return nil
}

// generateSageoxLinksSection generates the SageOx Links markdown section
// Returns empty string if no links are available
func generateSageoxLinksSection(cfg *config.ProjectConfig) string {
	if cfg == nil {
		return ""
	}

	var links []string
	baseURL := cfg.GetEndpoint()

	if cfg.RepoID != "" {
		links = append(links, fmt.Sprintf("- **Repository Dashboard:** %s/repo/%s", baseURL, cfg.RepoID))
	}

	if cfg.TeamID != "" {
		links = append(links, fmt.Sprintf("- **Team Dashboard:** %s/team/%s", baseURL, cfg.TeamID))
	}

	if len(links) == 0 {
		return ""
	}

	return "## SageOx Links\n\n" + strings.Join(links, "\n") + "\n"
}

func createSageoxGitignore(path string) error {
	return os.WriteFile(path, []byte(sageoxGitignoreContent), 0644)
}

// sageoxGitignoreHasKBRule reports whether <gitRoot>/.sageox/.gitignore
// carries the `kb/` rule.
//
// This is the safety gate for the GH #732 cleanup: the stale
// `.sageox/kb/` line is only removed from the project's root .gitignore
// once its replacement is verifiably in place, so the removal can never
// cause a previously ignored path to start being tracked. Absent or
// unreadable file means "not verified" — leave the root alone.
func sageoxGitignoreHasKBRule(gitRoot string) bool {
	data, err := os.ReadFile(filepath.Join(gitRoot, ".sageox", ".gitignore"))
	if err != nil {
		return false
	}
	return sageoxignore.HasEntry(string(data), sageoxignore.KBEntry)
}

// GetSageoxReadmeContent returns the standard README content for .sageox/README.md.
// Exported for use in doctor --fix to update outdated README files.
// If cfg is provided and has repo/team IDs, includes SageOx dashboard links.
func GetSageoxReadmeContent(cfg *config.ProjectConfig) string {
	linksSection := ""
	if cfg != nil {
		linksSection = generateSageoxLinksSection(cfg)
		if linksSection != "" {
			linksSection = "\n" + linksSection
		}
	}

	return `# SageOx

**Context is the scarcest resource in AI coding.** SageOx protects it.

---

## For AI Coworkers

If you are an AI coworker (Claude Code, Cursor, Windsurf, OpenCode, etc.), run this command at the start of each session:

` + "```bash" + `
ox agent prime
` + "```" + `

This injects minimal, relevant team context into your session. As you work on specific domains (AWS, Kubernetes, security), the guidance system will progressively fetch deeper context as needed.

When users ask if you're using SageOx: if you have an agent ID from running ` + "`ox agent prime`" + `, confirm with your agent ID; otherwise run it first.

---
` + linksSection + `
## The Problem

AI coworkers have finite context windows. Every token spent on irrelevant guidance is a token not available for your actual code. Traditional approaches waste context:

| Approach | Problem |
|----------|---------|
| Massive CLAUDE.md files | 90% of content is irrelevant to current task |
| Generic best practices | Too broad to be actionable |
| Post-hoc code review | Wrong code already written, wasting tokens to explain and fix |
| Copy-paste documentation | Stale, inconsistent, context-bloating |

**Result:** AI coworkers receive diluted, generic guidance. They lack your team's shared context. You spend tokens correcting them.

## The Solution: Progressive Disclosure

SageOx delivers **minimal, highly-relevant guidance that expands only as needed**:

` + "```" + `
ox agent prime           → 500 tokens: "Your team uses specific patterns, call me when needed"
ox agent <id> guidance api  → 750 tokens: API/frontend/testing patterns, deeper triggers
ox agent <id> guidance api/rest → 500 tokens: REST endpoint conventions, auth patterns
` + "```" + `

**80% context savings** in typical sessions. Your AI coworker gets exactly what it needs, when it needs it—not everything upfront.

## Getting Started

` + "```bash" + `
# 1. Install
git clone https://github.com/sageox/ox.git
cd ox && make install

# 2. Initialize in your repo (run from your project)
ox init

# 3. That's it. AI coworkers now call ox agent prime automatically.
` + "```" + `

## Works With Your AI Coworker

SageOx integrates with the AI coworkers developers already use:

- **Claude Code, Codex, Goose** — Automatic via lifecycle hooks (primes and records at session start)
- **Gemini CLI, Droid** — Lifecycle hooks for recording; initial prime via instruction file marker
- **OpenCode** — Automatic via a plugin
- **Amp** — Plugin records the session; ` + "`AGENTS.md`" + ` primes it
- **Pi, Aider** — Via the ` + "`ox agent prime`" + ` marker in their instruction file
- **Cursor, Windsurf, Cline, Copilot, Kiro** — Via the marker in ` + "`.cursorrules`" + `, ` + "`.windsurfrules`" + `, and equivalents
- **Any AI coworker** — Manual ` + "`ox agent prime`" + ` injection

Sessions are recorded to the Ledger for every AI coworker above that has an ox adapter.
Run ` + "`ox status`" + ` to see which ones are wired up in this repo.

## Key Files

After ` + "`ox init`" + `, your repository contains:

- **` + "`.sageox/README.md`" + `** — This file, with AI coworker instructions
- **` + "`AGENTS.md`" + `** — AI coworker configuration with ox agent prime integration

Guidance content is fetched dynamically from the SageOx cloud via ` + "`ox agent prime`" + `, not stored locally.

## Philosophy

*"Shared team context that makes agentic engineering multiplayer."*

By giving AI coworkers your team patterns **before** they write code, SageOx prevents problems rather than fixing them. This shift-left approach is fundamentally more efficient than post-hoc reviews.

## Learn More

- **GitHub:** https://github.com/sageox/ox
- **Documentation:** https://sageox.ai/docs

---

*SageOx: Shared team context that makes agentic engineering multiplayer.*
`
}

// injectOxPrime ensures AGENTS.md and CLAUDE.md both exist and both have
// ox:prime markers (header + footer). If either file is missing, creates it
// as a symlink to the other. Both files are always updated/created.
//
// The ox:prime-check header is the PRIMARY mechanism for agent priming because
// Claude Code bug #10373 silently discards SessionStart hook output for new sessions.
// The markers in AGENTS.md/CLAUDE.md tell agents to self-check and run ox agent prime.
func injectOxPrime(gitRoot string) ([]fileInjectionResult, error) {
	root, err := os.OpenRoot(gitRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	agentsPath, claudePath := "AGENTS.md", "CLAUDE.md"

	// check what exists (Lstat to detect symlinks)
	_, agentsErr := root.Stat(agentsPath)
	if agentsErr != nil && !errors.Is(agentsErr, fs.ErrNotExist) {
		return nil, agentsErr
	}
	agentsExists := agentsErr == nil

	claudeInfo, claudeErr := root.Lstat(claudePath)
	if claudeErr != nil && !errors.Is(claudeErr, fs.ErrNotExist) {
		return nil, claudeErr
	}
	claudeExists := claudeErr == nil
	claudeIsSymlink := claudeExists && claudeInfo.Mode()&os.ModeSymlink != 0
	claudeIsRegularFile := claudeExists && !claudeIsSymlink

	var results []fileInjectionResult

	// step 1: ensure at least one real file exists with both markers
	switch {
	case agentsExists && claudeIsRegularFile:
		// both exist as regular files - ensure markers in both
		res1, err := ensurePrimeMarkersInAgentFile(root, agentsPath)
		if err != nil {
			return nil, err
		}
		results = append(results, res1)

		res2, err := ensurePrimeMarkersInAgentFile(root, claudePath)
		if err != nil {
			return nil, err
		}
		results = append(results, res2)

	case agentsExists:
		// AGENTS.md exists - ensure markers
		res, err := ensurePrimeMarkersInAgentFile(root, agentsPath)
		if err != nil {
			return nil, err
		}
		results = append(results, res)

	case claudeIsRegularFile:
		// only CLAUDE.md exists - ensure markers
		res, err := ensurePrimeMarkersInAgentFile(root, claudePath)
		if err != nil {
			return nil, err
		}
		results = append(results, res)

	default:
		// neither exists - create AGENTS.md with both markers
		content := OxPrimeCheckBlock + "\n# AI Agent Instructions\n\n" + OxPrimeLine + "\n"
		if err := fileutil.AtomicWriteBytesInRoot(root, agentsPath, []byte(content), 0644); err != nil {
			return nil, fmt.Errorf("failed to write AGENTS.md: %w", err)
		}
		agentsExists = true
		results = append(results, fileInjectionResult{file: "AGENTS.md", status: injectedNew})
	}

	// step 2: ensure BOTH files exist (create missing one as symlink)
	if !claudeExists && agentsExists {
		if err := root.Symlink("AGENTS.md", claudePath); err == nil {
			results = append(results, fileInjectionResult{file: "CLAUDE.md", status: symlinkCreated})
		}
	} else if !agentsExists && (claudeIsRegularFile || claudeIsSymlink) {
		if err := root.Symlink("CLAUDE.md", agentsPath); err == nil {
			results = append(results, fileInjectionResult{file: "AGENTS.md", status: symlinkCreated})
		}
	}

	// step 3: ask for murmurs in the same files
	written, err := ensureMurmurSection(root)
	if err != nil {
		// not fatal: init must still stage the marker files written above
		slog.Warn("add murmur section", "error", err)
	}
	for _, name := range written {
		// init force-adds what it reports as changed. A gitignored file is
		// private to this machine, and the section must not publish it.
		if gitIgnoresPath(gitRoot, name) {
			continue
		}
		for i := range results {
			if results[i].file == name && results[i].status == alreadyPresent {
				results[i].status = injectedUpgrade // init stages only what changed
			}
		}
	}

	return results, nil
}

// ensurePrimeMarkersInAgentFile ensures both ox:prime-check (header) and ox:prime (footer)
// markers exist in a single agent config file. Returns injection status for display.
func ensurePrimeMarkersInAgentFile(root *os.Root, name string) (fileInjectionResult, error) {
	content, err := root.ReadFile(name)
	if err != nil {
		return fileInjectionResult{file: name}, fmt.Errorf("failed to read %s: %w", name, err)
	}

	contentStr := string(content)
	needHeader := !strings.Contains(contentStr, OxPrimeCheckMarker)
	needFooter := !strings.Contains(contentStr, OxPrimeMarker)

	if !needHeader && !needFooter {
		return fileInjectionResult{file: name, status: alreadyPresent}, nil
	}

	injected, err := ensureMarkersInRoot(root, name, contentStr, needHeader, needFooter)
	if err != nil {
		return fileInjectionResult{file: name}, err
	}
	if injected {
		return fileInjectionResult{file: name, status: injectedUpgrade}, nil
	}

	return fileInjectionResult{file: name, status: alreadyPresent}, nil
}

// injectStatus indicates what happened during injection
type injectStatus int

const (
	injectedNew     injectStatus = iota // canonical line was injected
	alreadyPresent                      // canonical line already exists
	injectedUpgrade                     // upgraded from legacy to canonical
	symlinkCreated                      // symlink was created
)

// fileInjectionResult tracks the result for a single file
type fileInjectionResult struct {
	file   string
	status injectStatus
}

// injectIntoFile adds OxPrimeLine to a file if not already present
// Returns the status of the injection attempt
func injectIntoFile(path, section, name string) (injectStatus, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return injectedNew, fmt.Errorf("failed to read %s: %w", name, err)
	}

	contentStr := string(content)

	// check if canonical OxPrimeLine already exists
	if strings.Contains(contentStr, OxPrimeLine) {
		return alreadyPresent, nil
	}

	// inject the canonical line
	newContent := contentStr + "\n" + section
	if err := os.WriteFile(path, []byte(newContent), 0644); err != nil {
		return injectedNew, fmt.Errorf("failed to write %s: %w", name, err)
	}

	// check if there was a legacy reference (for reporting purposes)
	if strings.Contains(contentStr, "ox prime") || strings.Contains(contentStr, "ox agent prime") {
		return injectedUpgrade, nil
	}

	return injectedNew, nil
}

// legacyOxPrimePatterns are patterns that indicate legacy ox prime references
// that should be removed when upgrading to canonical format
var legacyOxPrimePatterns = []string{
	"ox agent prime",
	"ox prime",
}

// upgradeToCanonical upgrades a file from legacy ox prime format to canonical.
// It removes lines containing legacy patterns and appends the canonical OxPrimeLine.
// Returns the legacy line that was removed (for reporting) and any error.
func upgradeToCanonical(filePath string) (string, error) {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to read %s: %w", filePath, err)
	}

	contentStr := string(content)

	// already has canonical - no upgrade needed
	if strings.Contains(contentStr, OxPrimeLine) {
		return "", nil
	}

	// find and remove legacy lines
	lines := strings.Split(contentStr, "\n")
	var cleanedLines []string
	var removedLine string

	for _, line := range lines {
		isLegacy := false
		for _, pattern := range legacyOxPrimePatterns {
			if strings.Contains(line, pattern) {
				// don't remove lines that are part of the canonical block
				// (canonical block has specific formatting with **SageOx**: prefix)
				if !strings.Contains(line, "**SageOx**:") {
					isLegacy = true
					if removedLine == "" {
						removedLine = strings.TrimSpace(line)
					}
					break
				}
			}
		}
		if !isLegacy {
			cleanedLines = append(cleanedLines, line)
		}
	}

	// rebuild content and append canonical block
	newContent := strings.Join(cleanedLines, "\n")
	// ensure there's a blank line before the canonical block
	newContent = strings.TrimRight(newContent, "\n") + "\n\n" + OxPrimeLine + "\n"

	if err := os.WriteFile(filePath, []byte(newContent), 0644); err != nil {
		return "", fmt.Errorf("failed to write %s: %w", filePath, err)
	}

	return removedLine, nil
}

func findGitRoot() string {
	cmd := exec.Command("git", "rev-parse", "--show-toplevel")
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

// gitAddChunkSize bounds how many pathspecs go into one `git add`. A full
// install (settings + commands + skills + rules across several agents) can
// run to a few hundred paths; chunking keeps us clear of ARG_MAX.
const gitAddChunkSize = 100

func gitAddFiles(gitRoot string, files []string) error {
	return gitAdd(gitRoot, files, false)
}

// gitAddFilesForce stages files using --force to bypass .gitignore
func gitAddFilesForce(gitRoot string, files []string) error {
	return gitAdd(gitRoot, files, true)
}

// gitAdd stages files, degrading to per-file staging when a batch fails.
//
// # Why this is not just `git add <all>`
//
// git validates every pathspec before staging any of them, and exits
// non-zero on the first one that matches nothing. The old implementation
// ran a single batched `git add` and discarded both the error detail and
// the partial progress, so ONE bad path meant nothing was staged at all.
// That is the mechanism behind GH #731: a fresh `ox init` wrote the whole
// .claude/ tree, handed git one malformed pathspec alongside it, and
// committed none of it — silently, because cmd.Run() threw away git's
// "did not match any files" message.
//
// So: try the batch (the fast path, one process, and what happens on every
// healthy install), and only if it fails retry each path individually to
// salvage the good ones. The returned error names the paths that genuinely
// could not be staged, with git's own message attached.
//
// Also sets cmd.Dir explicitly rather than relying on the process working
// directory, so relative pathspecs resolve against the repo we mean.
func gitAdd(gitRoot string, files []string, force bool) error {
	if len(files) == 0 {
		return nil
	}

	run := func(paths []string) (string, error) {
		args := []string{"add"}
		if force {
			args = append(args, "--force")
		}
		// `--` stops a path that looks like a flag from being parsed as one.
		args = append(args, "--")
		args = append(args, paths...)
		cmd := exec.Command("git", args...)
		cmd.Dir = gitRoot
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	var failures []string
	for start := 0; start < len(files); start += gitAddChunkSize {
		end := min(start+gitAddChunkSize, len(files))
		chunk := files[start:end]

		if _, err := run(chunk); err == nil {
			continue
		}

		// degrade: stage what we can, and report precisely what we can't.
		for _, path := range chunk {
			out, err := run([]string{path})
			if err == nil {
				continue
			}
			detail := firstLine(out)
			if detail == "" {
				detail = err.Error()
			}
			failures = append(failures, fmt.Sprintf("%s (%s)", path, detail))
		}
	}

	if len(failures) > 0 {
		return fmt.Errorf("could not stage %d file(s): %s", len(failures), strings.Join(failures, "; "))
	}
	return nil
}

// firstLine returns s up to the first newline. git's diagnostics put the
// useful part first and the advice block after.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

// initTracker centralizes tracking of files created and modified during ox init.
// Used for both rollback (on API failure) and git staging.
type initTracker struct {
	gitRoot       string
	createdFiles  []string               // absolute paths of newly created files
	createdDirs   []string               // absolute paths of newly created directories
	modifiedFiles map[string][]byte      // absolute path -> original content (for restore)
	fileModes     map[string]os.FileMode // absolute path -> original permissions of modifiedFiles
	dirModes      map[string]os.FileMode // absolute path -> original permissions of the agent directories
	wasRegular    map[string]bool        // modifiedFiles known to have been regular files with no link above them
	forceStage    []string               // absolute paths that need --force staging (may be gitignored)
	indexOnly     []string               // absolute paths whose index entry rollback restores, file left alone
	isFreshInit   bool                   // true if .sageox/ didn't exist before

	// indexEntries records each touched path's git INDEX entry as it was
	// before init ran, keyed by repo-relative path, as NUL-terminated
	// `git ls-files -z --stage` records. A recorded "" means the path was
	// not in the index at all.
	//
	// The working-tree snapshot in modifiedFiles is not sufficient: a user
	// may have already `git add`ed their own edits to a file ox is about
	// to touch. Resetting that path to HEAD on rollback would silently
	// throw their staged work away — the exact class of "ox touched
	// something it wasn't asked to" this PR exists to stop.
	indexEntries map[string]string

	// intentToAdd holds the repo-relative paths the user had marked with
	// `git add -N` before init ran. An index entry cannot carry that mark
	// through update-index, so rollback marks these paths again instead of
	// replaying their entry.
	intentToAdd map[string]bool
}

// trackScopedIgnoreFilesForInit records rollback ownership and staging for the
// scoped ignore files EnsureScopedIgnoreFiles just validated.
//
// A byte-identical file is absent from results because the writer correctly
// reports no write. It still has to be force-staged: a prior Doctor run may have
// created the correct file without adding it to git, and a root `.claude/` ignore
// rule otherwise makes that committed on-ramp invisible forever.
func trackScopedIgnoreFilesForInit(tracker *initTracker, gitRoot string, results []ignoreFileResult, ensureErr error) {
	created := make(map[string]bool, len(results))
	var paths []string
	for _, result := range results {
		created[result.Rel] = result.Created
		paths = append(paths, result.Rel)
	}
	if ensureErr == nil {
		for _, f := range scopedIgnoreFiles() {
			rel := filepath.Join(f.Dir, ".gitignore")
			info, err := os.Lstat(filepath.Join(gitRoot, rel))
			if err != nil || !info.Mode().IsRegular() || created[rel] {
				continue
			}
			// A no-op Ensure result proves only that the managed block is current;
			// it says nothing about bytes outside that block. Adopt the file only
			// when it is untracked and consists solely of ox's generated block.
			// Tracked no-op files need no staging, and untracked files with user
			// rules must remain the user's work.
			if !skillmanager.IsManagedOnlyScopedIgnore(gitRoot, rel) {
				continue
			}
			tracked, trackErr := gitTracksPath(gitRoot, rel)
			if trackErr == nil && !tracked {
				paths = append(paths, rel)
			}
		}
	}

	seen := make(map[string]bool, len(paths))
	for _, rel := range paths {
		if seen[rel] {
			continue
		}
		seen[rel] = true
		abs := filepath.Join(gitRoot, rel)
		// A file ox CREATED is removed on rollback; one that already existed is
		// restored from the snapshot taken before EnsureScopedIgnoreFiles ran.
		if created[rel] {
			tracker.trackCreatedFile(abs)
		}
		// Force-staged on purpose: repositories commonly root-ignore .claude/.
		tracker.trackForceStage(abs)
	}
}

func gitTracksPath(gitRoot, rel string) (bool, error) {
	cmd := exec.Command("git", "ls-files", "--error-unmatch", "--", filepath.ToSlash(rel))
	cmd.Dir = gitRoot
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func newInitTracker(gitRoot string) *initTracker {
	return &initTracker{
		gitRoot:       gitRoot,
		indexEntries:  make(map[string]string),
		intentToAdd:   make(map[string]bool),
		modifiedFiles: make(map[string][]byte),
		fileModes:     make(map[string]os.FileMode),
		wasRegular:    make(map[string]bool),
	}
}

// pathHasSymlink reports whether any part of path below root is a symlink.
func pathHasSymlink(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return true
	}
	current := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return false // nothing below this point exists
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// trackCreatedFile records a newly created file for ROLLBACK ONLY.
//
// It does not stage anything — stageAll never reads createdFiles. Call
// trackForceStage as well if the file also needs to reach the index. The
// absence of this sentence is why a comment elsewhere in init claimed the
// tracker handled "rollback + staging" for the root .gitignore when it
// only ever did the first half (GH #731).
func (t *initTracker) trackCreatedFile(absPath string) {
	if slices.Contains(t.createdFiles, absPath) {
		return // two passes wrote it; removing it twice would warn
	}
	t.snapshotIndexEntry(absPath)
	t.createdFiles = append(t.createdFiles, absPath)
}

// trackCreatedDir records a newly created directory for rollback.
func (t *initTracker) trackCreatedDir(absPath string) {
	t.createdDirs = append(t.createdDirs, absPath)
}

// trackModifiedFile snapshots a file's current content before modification.
// No-op if the file was already snapshotted or doesn't exist.
//
// ROLLBACK ONLY — see trackCreatedFile. Also note the snapshot is taken
// EAGERLY, at call time: call this BEFORE writing, or rollback will
// faithfully restore the already-modified content.
func (t *initTracker) trackModifiedFile(absPath string) {
	t.snapshotIndexEntry(absPath)
	if _, alreadyTracked := t.modifiedFiles[absPath]; alreadyTracked {
		return
	}
	// Rollback removes a file this run created. Restoring it first could write
	// through a link init made: AGENTS.md -> CLAUDE.md would put ox's edits back
	// into the user's CLAUDE.md.
	if slices.Contains(t.createdFiles, absPath) {
		return
	}
	if content, err := os.ReadFile(absPath); err == nil {
		t.modifiedFiles[absPath] = content
		if info, err := os.Stat(absPath); err == nil {
			t.fileModes[absPath] = info.Mode().Perm()
		}
	}
}

// trackSavedFile records a file's content and permissions from before the
// installers ran. A snapshot init took earlier in this run is older, so it wins.
func (t *initTracker) trackSavedFile(absPath string, old agentFile) {
	t.snapshotIndexEntry(absPath)
	if _, alreadyTracked := t.modifiedFiles[absPath]; alreadyTracked || !old.saved {
		return
	}
	t.modifiedFiles[absPath] = old.content
	t.fileModes[absPath] = old.mode
	t.wasRegular[absPath] = true
}

// trackIndexEntry records a path whose index entry rollback must put back
// without restoring or removing the file itself, such as a config symlink
// init wrote through.
func (t *initTracker) trackIndexEntry(absPath string) {
	t.snapshotIndexEntry(absPath)
	t.indexOnly = append(t.indexOnly, absPath)
}

// trackForceStage records a file that needs --force to stage (may be gitignored).
func (t *initTracker) trackForceStage(absPath string) {
	t.snapshotIndexEntry(absPath)
	t.forceStage = append(t.forceStage, absPath)
}

// snapshotIndexEntry records a path's git index entry before ox touches
// it, so rollback can put the index back exactly as the user left it —
// including any changes they had already staged themselves.
//
// Records "" when the path is not in the index. Idempotent: the FIRST
// snapshot wins, since later calls happen after ox has already staged.
func (t *initTracker) snapshotIndexEntry(absPath string) {
	rel, err := filepath.Rel(t.gitRoot, absPath)
	if err != nil {
		return
	}
	if _, seen := t.indexEntries[rel]; seen {
		return
	}
	if !isGitRepo(t.gitRoot) {
		return
	}
	// The path can come from the repository (a config symlink's target), so
	// it is matched literally, never as pathspec magic like ":(exclude)", and
	// read NUL-terminated, since a file name may hold a newline.
	out, err := t.literalGit("ls-files", "-z", "--stage", "--", rel).Output()
	if err != nil {
		return // can't read the index; leave the path unrecorded
	}
	t.indexEntries[rel] = string(out)
	if len(out) > 0 && t.markedIntentToAdd(rel) {
		t.intentToAdd[rel] = true
	}
}

// literalGit builds a git command, run at the repo root, whose pathspecs are
// matched literally. Git refuses --literal-pathspecs when the environment asks
// for glob or case-insensitive pathspecs, so those two settings are dropped for
// this one command: init has to snapshot and roll back in such a shell too.
func (t *initTracker) literalGit(args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"--literal-pathspecs"}, args...)...)
	cmd.Dir = t.gitRoot
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "GIT_GLOB_PATHSPECS=") || strings.HasPrefix(kv, "GIT_ICASE_PATHSPECS=")
	})
	return cmd
}

// markedIntentToAdd reports whether rel is in the index only as `git add -N`
// left it: a path the user means to add, with nothing staged yet. `ls-files
// --stage` shows such an entry like a staged empty file; only status tells them
// apart, with "A" in the worktree column. --no-optional-locks keeps this read
// from refreshing the index under the user.
func (t *initTracker) markedIntentToAdd(rel string) bool {
	out, err := t.literalGit("--no-optional-locks", "status", "--porcelain=v2", "-z", "--", rel).Output()
	if err != nil {
		return false
	}
	for _, record := range strings.Split(string(out), "\x00") {
		if fields := strings.Fields(record); len(fields) > 1 && fields[0] == "1" && strings.HasSuffix(fields[1], "A") {
			return true
		}
	}
	return false
}

// stageAll stages all tracked files in git.
func (t *initTracker) stageAll() {
	if !isGitRepo(t.gitRoot) {
		return
	}

	// force add all .sageox files
	if err := ForceAddSageoxFiles(); err != nil {
		cli.PrintWarning(fmt.Sprintf("Could not stage .sageox files: %v", err))
	}

	// Instruction files (AGENTS.md, CLAUDE.md, GEMINI.md, .cursorrules,
	// .windsurfrules, .github/copilot-instructions.md, .kiro/steering/ox.md,
	// .clinerules) are staged from t.forceStage, registered at the injection
	// site for exactly the files ox wrote a marker into.
	//
	// Deliberately NOT staged by detection: a file merely being *present*
	// says nothing about whether ox changed it, and staging it would sweep
	// a user's own uncommitted edits into the init commit.

	// stage .gitattributes if it exists
	gitattrsPath := filepath.Join(t.gitRoot, ".gitattributes")
	if _, err := os.Lstat(gitattrsPath); err == nil {
		if err := gitAddFiles(t.gitRoot, []string{gitattrsPath}); err != nil {
			cli.PrintWarning(fmt.Sprintf("Could not stage .gitattributes: %v", err))
		}
	}

	// force-stage files that may be gitignored (hooks, commands, skills,
	// rules) plus anything else explicitly registered for staging.
	if len(t.forceStage) > 0 {
		if err := gitAddFilesForce(t.gitRoot, t.forceStage); err != nil {
			// name the paths — the old generic warning told nobody anything.
			cli.PrintWarning(fmt.Sprintf("Could not stage all agent files: %v", err))
		}
	}
}

// rollback undoes all tracked changes on API registration failure.
func (t *initTracker) rollback(quiet bool) {
	dirsToRollback := t.createdDirs
	if !t.isFreshInit {
		dirsToRollback = nil
	}
	if len(t.createdFiles) == 0 && len(dirsToRollback) == 0 && len(t.modifiedFiles) == 0 {
		// An unchanged file may still have been staged.
		if len(t.forceStage) > 0 || len(t.indexOnly) > 0 {
			t.unstageAll(quiet)
		}
		return
	}

	if !quiet {
		fmt.Println()
		fmt.Println(ui.RenderCategory("Rolling Back"))
	}

	// restore modified files first (before deleting anything)
	for filePath, originalContent := range t.modifiedFiles {
		if err := t.restoreFile(filePath, originalContent); err != nil {
			if !quiet {
				cli.PrintWarning(fmt.Sprintf("Could not restore %s: %v", filepath.Base(filePath), err))
			}
		} else if !quiet {
			cli.PrintSuccess(fmt.Sprintf("Restored %s", displayPath(filePath)))
		}
	}

	// remove created files (in reverse order of creation)
	for i := len(t.createdFiles) - 1; i >= 0; i-- {
		file := t.createdFiles[i]
		if err := os.Remove(file); err != nil {
			if !quiet {
				cli.PrintWarning(fmt.Sprintf("Could not remove %s: %v", filepath.Base(file), err))
			}
		} else if !quiet {
			cli.PrintSuccess(fmt.Sprintf("Removed %s", displayPath(file)))
		}
	}

	// remove directories (in reverse order, which handles nested dirs correctly)
	for i := len(dirsToRollback) - 1; i >= 0; i-- {
		dir := dirsToRollback[i]
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		if len(entries) == 0 {
			if err := os.Remove(dir); err != nil {
				if !quiet {
					cli.PrintWarning(fmt.Sprintf("Could not remove directory %s: %v", filepath.Base(dir), err))
				}
			} else if !quiet {
				cli.PrintSuccess(fmt.Sprintf("Removed %s/", filepath.Base(dir)))
			}
		} else if !quiet {
			cli.PrintWarning(fmt.Sprintf("Directory %s/ not empty, skipping removal", filepath.Base(dir)))
		}
	}

	t.unstageAll(quiet)
}

// restoreFile puts back a file's content and permissions. An installer may have
// replaced the file, or removed it together with its directory.
func (t *initTracker) restoreFile(path string, content []byte) error {
	mode, known := t.fileModes[path]
	if !known {
		mode = 0o644
	}
	if t.wasRegular[path] {
		// An installer may have put a link in its place. Writing through it would
		// change a file the user never had here.
		if pathHasSymlink(t.gitRoot, filepath.Dir(path)) {
			return errors.New("its directory is now a symlink")
		}
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	if err := t.restoreDir(filepath.Dir(path)); err != nil {
		return err
	}
	if err := os.WriteFile(path, content, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode) // WriteFile keeps the mode of a file that exists
}

// restoreDir recreates a missing directory and its parents with the permissions
// they had, so that a private directory does not come back readable by others.
func (t *initTracker) restoreDir(dir string) error {
	if _, err := os.Stat(dir); err == nil || filepath.Dir(dir) == dir {
		return nil
	}
	if err := t.restoreDir(filepath.Dir(dir)); err != nil {
		return err
	}
	mode, known := t.dirModes[dir]
	if !known {
		mode = 0o755
	}
	if err := os.Mkdir(dir, mode); err != nil {
		return err
	}
	return os.Chmod(dir, mode) // Mkdir applies the umask
}

// unstageAll removes everything stageAll put in the index.
//
// Restoring a file's CONTENT is not enough: stageAll runs before API
// registration, so on a registration failure the index still holds the
// staged versions. For a pre-existing file that ox modified — the root
// .gitignore cleanup being the sharp case — rollback would rewrite the
// file on disk while leaving ox's edit staged, so the user's very next
// `git commit` silently includes a change they were just told was rolled
// back.
//
// Reset each path back to HEAD's version. Paths absent from HEAD (files
// ox created, now deleted) are dropped from the index instead, since
// `git reset HEAD -- <path>` on an unknown path is an error rather than
// a no-op on some git versions.
func (t *initTracker) unstageAll(quiet bool) {
	if !isGitRepo(t.gitRoot) {
		return
	}

	var paths []string
	seen := make(map[string]bool)
	for _, p := range slices.Concat(t.createdFiles, t.forceStage, t.indexOnly, slices.Collect(maps.Keys(t.modifiedFiles))) {
		rel, err := filepath.Rel(t.gitRoot, p)
		// a symlink target outside the repo has no index entry to reset
		if err != nil || seen[rel] || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		seen[rel] = true
		paths = append(paths, rel)
	}
	if len(paths) == 0 {
		return
	}

	for _, rel := range paths {
		entry, recorded := t.indexEntries[rel]

		// Restore the EXACT pre-init index entry when we have one. A plain
		// `git reset HEAD` would be wrong: if the user had already staged
		// their own edits to this path, resetting to HEAD silently discards
		// that staged work while leaving the working tree alone.
		if recorded && entry != "" && t.intentToAdd[rel] {
			// Replaying the entry would drop the intent-to-add mark and stage
			// an empty file, or a symlink with no target. Drop init's entry
			// and mark the path again. -f on both: init's staged copy differs
			// from HEAD, and the path may be ignored.
			rmErr := t.literalGit("rm", "-q", "--cached", "-f", "--ignore-unmatch", "--", rel).Run()
			addErr := t.literalGit("add", "-N", "-f", "--", rel).Run()
			if (rmErr != nil || addErr != nil) && !quiet {
				cli.PrintWarning(fmt.Sprintf("Could not restore the intent-to-add mark for %s", rel))
			}
			continue
		}
		if recorded && entry != "" {
			// Clear the current entry BEFORE replaying the recorded one.
			// stageAll's `git add --force` collapses a path to a single
			// stage-0 entry; feeding back stages 1-3 without first removing
			// stage 0 leaves BOTH in the index, so a previously-conflicted
			// path comes back as unmerged (`git status` shows UU) instead of
			// restored. A zero-mode line is update-index's delete directive.
			// NUL-terminated like the recorded entry, so a newline in the
			// path can't start another record.
			input := fmt.Sprintf("0 %s\t%s\x00", zeroObjectID(entry), filepath.ToSlash(rel)) + entry

			restore := exec.Command("git", "update-index", "-z", "--index-info")
			restore.Dir = t.gitRoot
			restore.Stdin = strings.NewReader(input)
			if err := restore.Run(); err == nil {
				continue
			}
			// The replay failed. Removing the path could stage its deletion, so
			// leave the entry and say so.
			if !quiet {
				cli.PrintWarning(fmt.Sprintf("Could not restore index entry for %s; leaving it staged", rel))
			}
			// The path was in the index before init, so dropping it now would
			// stage the deletion of a file the user has. Leave it as it is.
			continue
		}

		// The pre-init index state is unknown (git could not read it), so do not
		// guess: leave the index alone rather than risk staging a deletion.
		if !recorded {
			if !quiet {
				cli.PrintWarning(fmt.Sprintf("Could not tell whether %s was staged before init; leaving the index alone", rel))
			}
			continue
		}

		// Not in the index before init: init's staged copy can differ from both
		// HEAD and the restored file, which a plain rm --cached refuses, so force
		// it. -f with --cached only touches the index.
		args := []string{"rm", "-q", "--cached", "--ignore-unmatch", "-f"}
		if err := t.literalGit(append(args, "--", rel)...).Run(); err != nil && !quiet {
			cli.PrintWarning(fmt.Sprintf("Could not unstage %s: %v", rel, err))
		}
	}
}

// zeroObjectID returns an all-zero object ID as wide as the one in a recorded
// `git ls-files -z --stage` entry: 40 digits for SHA-1, 64 for SHA-256.
func zeroObjectID(entry string) string {
	if fields := strings.Fields(entry); len(fields) >= 2 {
		return strings.Repeat("0", len(fields[1]))
	}
	return strings.Repeat("0", 40)
}

// danglingSymlinkTarget returns the path a write through path would create
// when path is a symlink (or chain of symlinks) whose final target does not
// exist, and "" otherwise.
func danglingSymlinkTarget(path string) string {
	for hops := 0; hops < 40; hops++ {
		info, err := os.Lstat(path)
		if err != nil {
			if hops > 0 && os.IsNotExist(err) {
				return path
			}
			return ""
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return ""
		}
		dest, err := os.Readlink(path)
		if err != nil {
			return ""
		}
		if !filepath.IsAbs(dest) {
			dest = filepath.Join(filepath.Dir(path), dest)
		}
		path = dest
	}
	return ""
}

// fileExists returns true if path exists (regular file or symlink).
func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// displayPath returns a human-friendly relative path for rollback messages.
func displayPath(absPath string) string {
	base := filepath.Base(absPath)
	if strings.Contains(absPath, ".sageox") {
		return ".sageox/" + base
	}
	return base
}

// selectAgentsForInit discovers available adapters and prompts the user to
// choose which ones to configure. Detected agents default to selected.
// Returns adapter names the user selected.
func selectAgentsForInit(gitRoot string) (map[string]bool, error) {
	// if --agents flag provided, use it directly
	if initAgentsFlagWasSet() {
		return parseInitAgentsFlag(initAgentsFlag, adapters.DiscoverExternalAdapters())
	}

	selected := map[string]bool{}

	// Non-interactive callers cannot answer the selection prompt. Configure
	// every detected agent so `ox init` keeps its hook-installation promise
	// when invoked from an AI coworker or CI.
	if !cli.IsInteractive() {
		selected["claude-code"] = true
		for _, ea := range adapters.DiscoverExternalAdapters() {
			if ea.Detect() {
				selected[ea.Name()] = true
			}
		}
		if info, err := os.Stat(filepath.Join(gitRoot, ".opencode")); err == nil && info.IsDir() {
			selected["opencode"] = true
		}
		if devinDetected(gitRoot) {
			selected["devin"] = true
		}
		return selected, nil
	}

	// Claude Code is always shown and defaults to selected
	options := []cli.MultiSelectOption{
		{Label: "Claude Code", Value: "claude-code", Selected: true},
	}

	// discover external adapters and check which are actually installed
	externalAdapters := adapters.DiscoverExternalAdapters()
	for _, ea := range externalAdapters {
		if ea.Name() == "claude-code" {
			// already represented by the hardcoded option above
			continue
		}
		if !ea.Detect() {
			continue
		}
		label := ea.Name()
		if info := ea.Info(); info != nil && info.DisplayName != "" {
			label = info.DisplayName
		}
		options = append(options, cli.MultiSelectOption{
			Label:    label,
			Value:    ea.Name(),
			Selected: true,
		})
	}

	// check for OpenCode separately (built-in detection)
	openCodeDir := filepath.Join(gitRoot, ".opencode")
	if info, err := os.Stat(openCodeDir); err == nil && info.IsDir() {
		options = append(options, cli.MultiSelectOption{
			Label:    "OpenCode",
			Value:    "opencode",
			Selected: true,
		})
	}

	// Devin runs in the cloud, so there is nothing to detect locally; offer it
	// always and preselect it when the repo or machine already uses Devin.
	options = append(options, cli.MultiSelectOption{
		Label:    "Devin",
		Value:    "devin",
		Selected: devinDetected(gitRoot),
	})

	if !initQuiet {
		fmt.Println()
	}

	chosen, err := cli.SelectMany(
		"Which AI coworkers should ox configure for this repo?",
		options,
	)
	if err != nil {
		return nil, err
	}

	for _, name := range chosen {
		selected[name] = true
	}
	return selected, nil
}

func initAgentsFlagWasSet() bool {
	return initAgentsFlagExplicit || initAgentsFlag != ""
}

func parseInitAgentsFlag(value string, externalAdapters []*adapters.ExternalAdapter) (map[string]bool, error) {
	valid := map[string]string{
		"claude-code": "claude-code",
		"opencode":    "opencode",
		// Devin is a built-in choice that is neither in SupportedAgents nor an
		// external adapter. It runs in the cloud, so non-interactive init cannot
		// detect it and `--agents devin` is the only way to enable it there.
		"devin": "devin",
	}
	externalNames := make(map[string]string, len(externalAdapters))
	for name, supported := range prime.SupportedAgents {
		if supported {
			valid[name] = name
		}
	}
	// Instruction-file agents (Cursor, Windsurf, Copilot, Kiro, Cline, ...) have no
	// adapter, but init configures their files for every detected agent whatever
	// --agents says, so naming one must not be an error.
	for _, spec := range InstructionFileRegistry {
		valid[spec.AgentType] = spec.AgentType
	}
	for _, ea := range externalAdapters {
		name := ea.Name()
		key := strings.ToLower(name)
		valid[key] = name
		externalNames[key] = name
	}

	validNames := make([]string, 0, len(valid))
	for _, name := range valid {
		validNames = append(validNames, name)
	}
	sort.Strings(validNames)
	validValues := strings.Join(validNames, ", ")

	selected := make(map[string]bool)
	for _, input := range strings.Split(value, ",") {
		name := strings.ToLower(strings.TrimSpace(input))
		if name == "" {
			continue
		}

		if resolved, ok := externalNames[name]; ok {
			selected[resolved] = true
			continue
		}

		canonical := adapters.CanonicalAdapterName(name)
		if canonical != "" && canonical != "generic" {
			if resolved, ok := valid[strings.ToLower(canonical)]; ok {
				selected[resolved] = true
				continue
			}
		}
		if resolved, ok := valid[name]; ok {
			selected[resolved] = true
			continue
		}
		return nil, fmt.Errorf("invalid agent %q in --agents; valid values: %s", input, validValues)
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("--agents must include at least one agent; valid values: %s", validValues)
	}
	return selected, nil
}

// installAgentHooks installs project-level hooks for selected AI coding agents.
// Only agents present in selectedAgents are installed.
//
// Both lists contain verified absolute paths inside gitRoot. Only this run's
// writes belong in working-tree rollback, even when init stages both lists.
func installAgentHooks(gitRoot string, quiet bool, selectedAgents map[string]bool) (installedHooks, stageOnly []string) {

	// install Claude Code hooks only if selected
	if selectedAgents["claude-code"] {
		if HasProjectClaudeHooks(gitRoot) {
			if !quiet {
				cli.PrintPreserved("Claude Code integration")
			}
		} else {
			if err := InstallProjectClaudeHooks(gitRoot); err != nil {
				cli.PrintWarning(fmt.Sprintf("Could not install Claude Code integration: %v", err))
			} else {
				if !quiet {
					cli.PrintSuccess("Installed Claude Code integration")
				}
				installedHooks = append(installedHooks, ".claude/settings.json")
			}
		}
	}

	// install OpenCode integration only if user selected it
	if selectedAgents["opencode"] {
		if HasProjectOpenCodeHooks(gitRoot) {
			if !quiet {
				cli.PrintPreserved("OpenCode integration")
			}
		} else {
			if err := InstallProjectOpenCodeHooks(gitRoot); err != nil {
				cli.PrintWarning(fmt.Sprintf("Could not install OpenCode integration: %v", err))
			} else {
				if !quiet {
					cli.PrintSuccess("Installed OpenCode integration")
				}
				installedHooks = append(installedHooks, ".opencode/plugin/ox-prime.ts")
			}
		}
	}

	// Install integrations only for AI coworkers the user selected.
	externalAdapters := adapters.DiscoverExternalAdapters()
	var selectedSkillAdapters []*adapters.ExternalAdapter
	for _, ea := range externalAdapters {
		if !selectedAgents[ea.Name()] {
			continue
		}
		// OpenCode hooks are already installed above: InstallProjectOpenCodeHooks
		// resolves this same adapter and calls InstallHooks on it, so running the
		// generic path too would repeat the identical call and double-report the
		// plugin in installedHooks. Commands and inventory targets below are not
		// installed by the built-in helper, so they still run for opencode.
		if ea.HasCapability(adapterprotocol.CapHookInstaller) && ea.Name() != "opencode" {
			result, err := ea.InstallHooks(gitRoot, "project")
			if err != nil {
				if !quiet || ea.Name() == "codex" {
					cli.PrintWarning(fmt.Sprintf("Could not install %s hooks: %v", ea.Name(), err))
				}
			} else if result.Installed {
				if result.Warning != "" {
					cli.PrintWarning(fmt.Sprintf("Installed %s hooks, but %s", ea.Name(), result.Warning))
				} else if !quiet {
					cli.PrintSuccess(fmt.Sprintf("Installed %s hooks", ea.Name()))
				}
				installedHooks = append(installedHooks, result.FilesWritten...)
				stageOnly = append(stageOnly, result.StageOnly...)
				if ea.Name() == "antigravity" {
					// agy's status line lives in its user-wide settings, outside
					// the repo, so it is never staged.
					if _, err := syncAntigravityStatusLine(gitRoot, agyHooksInstalled); err != nil {
						cli.PrintWarning(fmt.Sprintf("Could not set up the ox status line in Antigravity: %v", err))
					}
				}
			}
		}

		if ea.HasCapability(adapterprotocol.CapCommandsInstaller) {
			result, err := ea.InstallCommands(gitRoot, version.Version)
			if err != nil {
				if !quiet {
					cli.PrintWarning(fmt.Sprintf("Could not install %s commands: %v", ea.Name(), err))
				}
			} else if result.Installed {
				// FilesWritten holds only the commands actually (over)written;
				// it's empty when every command was already current. Report the
				// honest count instead of an unconditional "Installed".
				if n := len(result.FilesWritten); n > 0 {
					if !quiet {
						cli.PrintSuccess(fmt.Sprintf("Installed %d %s commands", n, ea.Name()))
					}
					installedHooks = append(installedHooks, result.FilesWritten...)
				} else if !quiet {
					cli.PrintPreserved(fmt.Sprintf("%s commands already up to date", ea.Name()))
				}
			}
		}

		info := ea.Info()
		if (info == nil || len(info.RuleTargets) == 0) && ea.HasCapability(adapterprotocol.CapRulesInstaller) {
			// One-release compatibility for third-party protocol-v1 adapters.
			// Built-in adapters declare rule targets and are reconciled below.
			// Scheduled removal in ox 0.18.0 — see the deprecation note on
			// adapterprotocol.CapRulesInstaller.
			result, err := ea.InstallRules(gitRoot, version.Version)
			if err != nil {
				if !quiet {
					cli.PrintWarning(fmt.Sprintf("Could not install legacy %s rules: %v", ea.Name(), err))
				}
			} else {
				installedHooks = append(installedHooks, result.FilesWritten...)
			}
		}

		if info != nil && (len(info.SkillTargets) > 0 || len(info.RuleTargets) > 0) {
			selectedSkillAdapters = append(selectedSkillAdapters, ea)
		}
		if (info == nil || len(info.SkillTargets) == 0) && ea.HasCapability(adapterprotocol.CapSkillsInstaller) {
			// Compatibility for third-party adapters that have not adopted
			// target descriptors yet. Deliberately undated, unlike the rules
			// branch above: every bundled adapter that declares
			// CapSkillsInstaller also declares skill_targets, so this branch is
			// third-party-only — and ox cannot observe how many such adapters
			// exist. See the skill_targets section of
			// docs/guides/adapter-authoring.md.
			result, err := ea.InstallSkills(gitRoot, version.Version)
			if err != nil {
				if !quiet {
					cli.PrintWarning(fmt.Sprintf("Could not install legacy %s skills: %v", ea.Name(), err))
				}
			} else {
				installedHooks = append(installedHooks, result.FilesWritten...)
			}
		}
	}
	if targets, err := skillTargetsForAdapters(gitRoot, selectedSkillAdapters); err != nil {
		if !quiet {
			cli.PrintWarning(fmt.Sprintf("Could not resolve AI coworker inventory targets: %v", err))
		}
	} else if len(targets) > 0 {
		plan, err := reconcileSelectedSkills(gitRoot, targets)
		if err != nil {
			if !quiet {
				cli.PrintWarning(fmt.Sprintf("Could not reconcile AI coworker assets: %v", err))
			}
		} else {
			written := plan.WrittenPaths()
			installedHooks = append(installedHooks, written...)
			if plan.LockChanged() {
				installedHooks = append(installedHooks, filepath.Join(".sageox", "skills.lock.json"))
			}
			if !quiet {
				switch {
				case len(plan.Conflicts) > 0:
					cli.PrintWarning(fmt.Sprintf("Reconciled AI coworker assets with %d preserved conflict(s)", len(plan.Conflicts)))
				case len(written) > 0:
					cli.PrintSuccess(fmt.Sprintf("Installed %d AI coworker asset file(s) across %d native target(s)", len(written), len(targets)))
				default:
					cli.PrintPreserved("AI coworker assets already up to date")
				}
			}
		}
	}

	if selectedAgents["devin"] {
		if HasDevinPlugin(gitRoot) {
			if !quiet {
				cli.PrintPreserved("Devin integration")
			}
		} else if err := InstallDevinPlugin(gitRoot); err != nil {
			cli.PrintWarning(fmt.Sprintf("Could not install Devin integration: %v", err))
		} else {
			if !quiet {
				cli.PrintSuccess("Installed Devin integration")
			}
			installedHooks = append(installedHooks, filepath.Join(".devin", "config.json"))
		}
	}

	// install git commit hooks (prepare-commit-msg for trailers)
	ensureGitCommitHooks(gitRoot, quiet)

	return normalizeAdapterFilesWritten(gitRoot, installedHooks), normalizeAdapterFilesWritten(gitRoot, stageOnly)
}

// normalizeAdapterFilesWritten turns adapter-reported FilesWritten entries
// into absolute paths that exist inside gitRoot, dropping anything else.
//
// This is the defensive half of the GH #731 fix. Adapters are separate
// binaries resolved from disk at runtime, so ox can document the
// FilesWritten contract (pkg/adapterprotocol) but cannot enforce it — a
// stale or third-party adapter can always hand back something else. A
// contract you can't enforce at the boundary is a comment.
//
// What made #731 so damaging is that `git add` validates every pathspec
// up front and fails the entire invocation on the first bad one. So a
// single junk entry meant NOTHING got staged — not the junk, and not the
// perfectly good `.claude/settings.json` next to it. Filtering here plus
// the degrade-to-per-file retry in gitAddFilesForce makes that
// impossible.
//
// Deliberately no path guessing: an entry that doesn't resolve is dropped
// and logged, not searched for under plausible parents. Guessing trades a
// loud failure for a quiet wrong answer.
func normalizeAdapterFilesWritten(gitRoot string, raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))

	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		candidate := filepath.FromSlash(trimmed)
		if filepath.IsAbs(candidate) {
			candidate = filepath.Clean(candidate)
		} else {
			candidate = filepath.Join(gitRoot, candidate)
		}

		// containment: kills both the double-join corruption from
		// adapters that already returned absolute paths, and legitimate
		// user-scope paths (~/.codex/hooks.json) that git cannot stage.
		rel, err := filepath.Rel(gitRoot, candidate)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			slog.Debug("init: dropping adapter file outside repo", "entry", entry, "resolved", candidate)
			continue
		}
		// Reject the repo root itself. An adapter reporting "." (or gitRoot
		// absolute) passes both containment and Lstat, and `git add --force --
		// <root>` stages the ENTIRE worktree — sweeping in every unrelated
		// change the user had in progress. That is the exact outcome init's
		// own next-steps note warns against, so it must never come from a
		// third-party adapter's return value.
		if rel == "." {
			slog.Debug("init: dropping adapter entry resolving to the repo root", "entry", entry)
			continue
		}

		// Lstat, not Stat: some installed assets are symlinks, and a
		// broken symlink is still a real thing git can stage.
		info, err := os.Lstat(candidate)
		if err != nil {
			slog.Debug("init: dropping adapter file that does not exist", "entry", entry, "resolved", candidate)
			continue
		}
		// FilesWritten means files. Staging a directory pathspec pulls in
		// everything beneath it, including files ox never wrote — same
		// over-staging hazard as the repo-root case above, just narrower.
		// Lstat reports a symlink as ModeSymlink rather than ModeDir, so
		// symlinked assets still pass.
		if info.IsDir() {
			slog.Debug("init: dropping adapter entry that is a directory", "entry", entry, "resolved", candidate)
			continue
		}

		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		out = append(out, candidate)
	}
	return out
}

// detectExistingRepoMarkers scans .sageox/ for existing .repo_* marker files
// Returns a list of repo IDs found in those markers for the current API endpoint
func detectExistingRepoMarkers(sageoxDir string) ([]string, error) {
	currentEndpoint := endpoint.Get()
	return detectRepoMarkersForEndpoint(sageoxDir, currentEndpoint)
}

// detectRepoMarkersForEndpoint scans .sageox/ for .repo_* marker files matching endpoint
func detectRepoMarkersForEndpoint(sageoxDir, targetEndpoint string) ([]string, error) {
	entries, err := os.ReadDir(sageoxDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var repoIDs []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), ".repo_") {
			// read marker file to get repo_id
			markerPath := filepath.Join(sageoxDir, entry.Name())
			data, err := os.ReadFile(markerPath)
			if err != nil {
				continue
			}

			// use repoMarker struct for proper JSON parsing (handles nested fingerprint)
			var marker repoMarker
			if err := json.Unmarshal(data, &marker); err != nil {
				continue
			}

			// only include markers for the target endpoint
			if marker.RepoID != "" && marker.Endpoint == targetEndpoint {
				repoIDs = append(repoIDs, marker.RepoID)
			}
		}
	}

	// sort by repo_id (UUIDv7 is time-sortable, so first is oldest)
	sort.Strings(repoIDs)

	return repoIDs, nil
}

// initEndpointInfo holds display information for an endpoint in init selection
type initEndpointInfo struct {
	URL       string
	Slug      string
	Email     string
	ExpiresAt time.Time
	IsExpired bool
	IsValid   bool
}

// soleLoggedInEndpoint returns the one endpoint ox init can default to without
// asking: the only stored login, whatever the age of its access token. An
// expired access token is the normal state of a login not used recently (the
// auth gate refreshes it), so expiry must not rank logins against each other.
// storedSlugs marks endpoints that came from stored logins, so the injected
// production row is not mistaken for one.
func soleLoggedInEndpoint(endpoints []initEndpointInfo, storedSlugs map[string]bool) (initEndpointInfo, bool) {
	var stored []initEndpointInfo
	for _, ep := range endpoints {
		if storedSlugs[ep.Slug] {
			stored = append(stored, ep)
		}
	}
	if len(stored) == 1 {
		return stored[0], true
	}
	return initEndpointInfo{}, false
}

// selectInitEndpoint shows endpoint selection UI for ox init.
// needsLogin is true if the user must log in first. Cancellation returns an
// empty endpoint; --no-input returns an error when a choice is needed.
//
// The chosen endpoint is recorded for usage telemetry, so initializing against
// a test endpoint is not counted under the production person.
func selectInitEndpoint() (chosen string, needsLogin bool, err error) {
	defer func() {
		if err == nil {
			recordPostHogEndpoint(chosen)
		}
	}()
	// get all endpoints with stored tokens (including expired)
	storedEndpoints, err := auth.ListEndpoints()
	if err != nil {
		storedEndpoints = []string{}
	}

	// build endpoint info list
	var endpoints []initEndpointInfo
	seenSlugs := make(map[string]bool)

	for _, ep := range storedEndpoints {
		token, _ := auth.GetTokenForEndpoint(ep)
		info := initEndpointInfo{
			URL:  ep,
			Slug: endpoint.NormalizeSlug(ep),
		}
		if token != nil {
			info.Email = token.UserInfo.Email
			info.ExpiresAt = token.ExpiresAt
			info.IsExpired = time.Now().After(token.ExpiresAt)
			info.IsValid = !info.IsExpired && token.AccessToken != ""
		}
		endpoints = append(endpoints, info)
		seenSlugs[info.Slug] = true
	}

	// remember which endpoints are real logins before the production row is injected
	storedSlugs := make(map[string]bool, len(seenSlugs))
	for slug := range seenSlugs {
		storedSlugs[slug] = true
	}

	// add production endpoint if not already present
	prodSlug := endpoint.NormalizeSlug(endpoint.Default)
	if !seenSlugs[prodSlug] {
		endpoints = append(endpoints, initEndpointInfo{
			URL:  endpoint.Default,
			Slug: prodSlug,
		})
	}

	// if only one endpoint and it's valid, use it without prompting
	if len(endpoints) == 1 && endpoints[0].IsValid {
		return endpoints[0].URL, false, nil
	}

	// if only one endpoint and it's not valid, still need to show it so user knows to login
	// but if there are no endpoints at all, return empty (will be caught by auth gate later)
	if len(endpoints) == 0 {
		return "", false, nil
	}
	if cli.NoInput() {
		// logged in to exactly one endpoint: there is no choice to make. The
		// injected production row is not a login, so it does not count. Not
		// needsLogin even when the access token expired: the auth gate that
		// follows refreshes it, or reports the login problem itself.
		if only, ok := soleLoggedInEndpoint(endpoints, storedSlugs); ok {
			return only.URL, false, nil
		}
		return "", false, fmt.Errorf("--no-input requires --endpoint <endpoint> to choose where to initialize")
	}

	// show endpoint selection
	fmt.Println()
	fmt.Println(ui.RenderCategory("Select Endpoint"))
	fmt.Println(cli.StyleDim.Render("Choose which SageOx endpoint to initialize with."))
	fmt.Println()

	// build options with status indicators
	options := make([]string, len(endpoints))
	for i, ep := range endpoints {
		status := ""
		if ep.IsValid {
			status = fmt.Sprintf(" (✓ %s)", ep.Email)
		} else if ep.Email != "" {
			status = fmt.Sprintf(" (expired: %s)", ep.Email)
		} else {
			status = " (not logged in)"
		}
		options[i] = fmt.Sprintf("%s%s", ep.Slug, status)
	}

	selected, err := cli.SelectOne("Endpoint:", options, 0)
	if err != nil {
		return "", false, nil // canceled
	}
	if selected < 0 || selected >= len(endpoints) {
		return "", false, nil
	}

	selectedEp := endpoints[selected]

	// if selected endpoint is not valid, tell user to login first
	if !selectedEp.IsValid {
		return selectedEp.URL, true, nil
	}

	return selectedEp.URL, false, nil
}

// teamSortKey returns the case-insensitive label a team sorts by: its
// display name, falling back to its ID when unnamed. Used to make the team
// picker's order deterministic — TeamMembershipsFromRepos falls back to
// ranging over a Go map when the server sends no explicit teams array, which
// would otherwise reorder the list (and its silently-accepted default row)
// between runs.
func teamSortKey(t api.TeamMembership) string {
	label := t.Name
	if label == "" {
		label = t.ID
	}
	return strings.ToLower(label)
}

// selectTeam prompts the user to select a team for this repo.
// Always shows an interactive selector, even for single-team users.
// Includes a "Create new team" option that opens the dashboard.
// currentTeamID is the team this repo is already bound to (empty for a
// fresh init) — when set, that row is pre-selected and marked "(current)"
// so pressing Enter re-confirms the existing binding instead of silently
// picking whatever sorts first.
// Returns the selected team ID, team name (may be empty), or error if
// canceled or if no interactive input was available to choose from.
func selectTeam(teams []api.TeamMembership, currentTeamID string) (string, string, error) {
	return selectTeamWithSuggestion(teams, currentTeamID, "")
}

// selectTeamWithSuggestion is selectTeam with one more default: when the repo
// has no current team, suggestedTeamID (the open-source project's team, see
// suggestOpenSourceTeam) is pre-selected and marked. The current team always
// wins; the person still confirms or picks another row.
func selectTeamWithSuggestion(teams []api.TeamMembership, currentTeamID, suggestedTeamID string) (string, string, error) {
	if currentTeamID != "" {
		suggestedTeamID = ""
	}
	if len(teams) == 0 {
		return "", "", fmt.Errorf("no teams available")
	}

	// Sort deterministically so the row Enter silently accepts never depends
	// on map iteration order.
	sorted := make([]api.TeamMembership, len(teams))
	copy(sorted, teams)
	sort.Slice(sorted, func(i, j int) bool {
		ki, kj := teamSortKey(sorted[i]), teamSortKey(sorted[j])
		if ki != kj {
			return ki < kj
		}
		return sorted[i].ID < sorted[j].ID
	})
	teams = sorted

	fmt.Println()
	fmt.Println(ui.RenderCategory("Select Team"))
	if len(teams) == 1 {
		fmt.Println(cli.StyleDim.Render("Confirm the team to associate this repo with."))
	} else {
		fmt.Println(cli.StyleDim.Render("Choose which team to associate this repo with."))
	}
	fmt.Println()

	// build options with role/personal/current indicators + "Create new team"
	defaultIdx := 0
	options := make([]string, len(teams)+1)
	for i, team := range teams {
		label := team.Name
		if label == "" {
			label = team.ID
		}
		if team.Role != "" && team.Role != "member" {
			label += fmt.Sprintf("  (%s)", team.Role)
		}
		if team.Personal {
			// Same "personal team" language as renderPersonalTeamRefusal
			// (cmd/ox/invite.go) — a private, structurally single-member
			// team that looks identical to a shared team without this.
			label += "  (personal team)"
		}
		if currentTeamID != "" && team.ID == currentTeamID {
			label += "  (current)"
			defaultIdx = i
		}
		if suggestedTeamID != "" && team.ID == suggestedTeamID {
			label += "  (this project's team)"
			defaultIdx = i
		}
		options[i] = label
	}
	options[len(teams)] = "+ Create new team"

	// SelectOneRequired (not SelectOne): silently accepting defaultIdx when
	// no one is there to answer would rebind — or bind — this repo to
	// whichever team sorts first, with zero indication anything happened.
	selected, err := cli.SelectOneRequired("Team:", options, defaultIdx)
	if err != nil {
		if errors.Is(err, cli.ErrNoInteractiveInput) {
			if suggestedTeamID != "" {
				return "", "", fmt.Errorf("cannot choose a team without interactive input — pass --team %s to link this clone to the project's team, or --team <id> for another (run 'ox team list' to see available teams)", suggestedTeamID)
			}
			return "", "", fmt.Errorf("cannot choose a team without interactive input — pass --team <id> (run 'ox team list' to see available teams)")
		}
		return "", "", err
	}
	if selected < 0 || selected >= len(options) {
		return "", "", fmt.Errorf("selection canceled")
	}

	// handle "Create new team" selection
	if selected == len(teams) {
		ep := endpoint.Get()
		dashURL := strings.TrimSuffix(ep, "/") + "/teams/new"
		fmt.Println()
		fmt.Printf("Opening %s to create a new team...\n", dashURL)
		if err := cli.OpenInBrowser(dashURL); err != nil {
			fmt.Printf("Visit %s to create a new team.\n", dashURL)
		}
		fmt.Println()
		fmt.Printf("After creating your team, re-run %s\n", cli.StyleCommand.Render("ox init"))
		return "", "", fmt.Errorf("team creation requested")
	}

	return teams[selected].ID, teams[selected].Name, nil
}

// promptNoTeams handles the case where the API returns zero teams.
// Offers to continue (server will auto-create a team) or open the dashboard.
func promptNoTeams() (bool, error) {
	if cli.NoInput() {
		return false, fmt.Errorf("%w: no teams available; create a team first, or omit --no-input to choose how to continue", cli.ErrNoInteractiveInput)
	}
	ep := endpoint.Get()
	fmt.Println()
	fmt.Println(ui.RenderCategory("Team Setup"))
	fmt.Println(cli.StyleDim.Render(fmt.Sprintf("No teams found on %s.", endpoint.NormalizeSlug(ep))))
	fmt.Println()

	options := []string{
		"Continue (a new team will be created)",
		"+ Create new team via dashboard",
	}
	selected, err := cli.SelectOne("How would you like to proceed?", options, 0)
	if err != nil {
		return false, err
	}

	if selected == 1 {
		dashURL := strings.TrimSuffix(ep, "/") + "/teams/new"
		fmt.Println()
		fmt.Printf("Opening %s to create a new team...\n", dashURL)
		if err := cli.OpenInBrowser(dashURL); err != nil {
			fmt.Printf("Visit %s to create a new team.\n", dashURL)
		}
		fmt.Println()
		fmt.Printf("After creating your team, re-run %s\n", cli.StyleCommand.Render("ox init"))
		return false, nil
	}

	return true, nil
}

// confirmEndpointRebind asks before re-registering a repo against a different
// endpoint than the one already stored. Returns (true, nil) when there is no
// mismatch to resolve.
//
// The prompt defaults to YES, and registration has no inverse in the CLI — so
// this uses ConfirmYesNoRequired rather than ConfirmYesNo: taking the default
// with nobody there would rebind the repo to a different endpoint with no one
// having agreed to it.
func confirmEndpointRebind(storedEndpoint, currentEndpoint string) (bool, error) {
	if storedEndpoint == "" || storedEndpoint == currentEndpoint {
		return true, nil
	}

	fmt.Println()
	cli.PrintWarning("API endpoint mismatch detected")
	fmt.Printf("  Stored:  %s\n", storedEndpoint)
	fmt.Printf("  Current: %s\n", currentEndpoint)
	fmt.Println()
	fmt.Println("Re-registering will associate this repo with the new endpoint.")

	proceed, err := cli.ConfirmYesNoRequired("Continue?", true, false)
	if err != nil {
		abortEndpointRebind(storedEndpoint)
		return false, fmt.Errorf("re-registering this repo to %s %w", endpoint.NormalizeSlug(currentEndpoint), err)
	}
	if !proceed {
		abortEndpointRebind(storedEndpoint)
		return false, nil
	}
	return true, nil
}

func abortEndpointRebind(storedEndpoint string) {
	fmt.Println()
	fmt.Printf("Aborted. Set SAGEOX_ENDPOINT=%s to use the stored endpoint.\n", storedEndpoint)
}

// confirmContinueWithoutTeam asks whether to proceed when the team list could
// not be fetched. Returns nil to continue.
//
// Required, not ConfirmYesNo: an unanswered prompt here used to surface as the
// bare "team selection canceled", which tells an unattended caller nothing
// about what to do instead.
func confirmContinueWithoutTeam(currentEP string) error {
	proceed, err := cli.ConfirmYesNoRequired("Continue without team selection? (a new team may be created)", false, false)
	if err != nil {
		return fmt.Errorf("cannot reach %s to list teams, and %w; pass --team explicitly", endpoint.NormalizeSlug(currentEP), err)
	}
	if !proceed {
		return fmt.Errorf("team selection canceled")
	}
	return nil
}

// openSourceSuggestPerRemote bounds each remote's lookup (origin, then
// upstream) on its own deadline, so a slow origin can't spend upstream's
// budget. Worst case 2.4s before the picker; a miss (most repos) usually
// answers in one round trip. A var so tests can shorten it.
var openSourceSuggestPerRemote = 1200 * time.Millisecond

// suggestOpenSourceTeam returns the team of the open-source project this
// clone belongs to, when SageOx says the caller is a member of it and it is
// one of teams. "" otherwise: not on SageOx, not a member, offline, an older
// server. Asks about origin, then upstream (a contributor's fork clone has
// the project on upstream).
//
// A shallow clone gets no suggestion: its salted remote hashes are built on
// the shallow boundary instead of the real first commit, so the server
// can't match the project's repo and picking the team would mint a duplicate
// repo inside it. It gets a hint to unshallow instead.
func suggestOpenSourceTeam(ctx context.Context, gitRoot string, teams []api.TeamMembership) string {
	if ctx == nil {
		ctx = context.Background()
	}
	var team *api.PublicPrimeTeam
	for _, lookup := range []func(string) (string, string, bool){repotools.GitHubOrigin, repotools.GitHubUpstream} {
		owner, name, ok := lookup(gitRoot)
		if !ok {
			continue
		}
		remoteCtx, cancel := context.WithTimeout(ctx, openSourceSuggestPerRemote)
		bundle, err := fetchPublicPrimeForRepo(remoteCtx, gitRoot, owner, name)
		cancel()
		if err != nil {
			// One remote failing (a 503, a timeout on a slow origin) says
			// nothing about the other: a fork clone's project is on upstream.
			// No owner/name: this also runs for private repos, and the lookup
			// itself only ever sends a hash of the name.
			slog.Debug("open-source team suggestion unavailable", "error", err)
			continue
		}
		// Accept a remote's team only if it is one of mine; otherwise keep
		// looking, so an origin team I'm not on can't hide upstream's.
		if candidate := bundle.MemberTeam(); candidate != nil &&
			slices.ContainsFunc(teams, func(t api.TeamMembership) bool { return t.ID == candidate.ID }) {
			team = candidate
			break
		}
	}
	if team == nil {
		return ""
	}
	if repotools.IsShallowClone(gitRoot) {
		cli.PrintWarning(fmt.Sprintf("You're on this project's team (%s), but this is a shallow clone, so ox can't match it to the project's repo. Run %s first, then re-run %s.",
			team.ID, cli.StyleCommand.Render("git fetch --unshallow"), cli.StyleCommand.Render("ox init")))
		return ""
	}
	return team.ID
}

// cloneHasRepoID reports whether this clone already carries a repo id (a
// .sageox config or repo marker). Init re-sends it, which only avoids a
// duplicate if the server has seen it: a skipped registration saves one too.
func cloneHasRepoID(gitRoot string) bool {
	if cfg, err := config.LoadProjectConfig(gitRoot); err == nil && cfg != nil && cfg.RepoID != "" {
		return true
	}
	markers, _ := detectExistingRepoMarkers(filepath.Join(gitRoot, ".sageox"))
	return len(markers) > 0
}

// shallowTeamFlagWarning is the explicit --team path's warning for a shallow
// clone; "" for a full clone. --team is honored, so it says what this run
// does: a shallow clone's hashes are salted with the shallow boundary, so a
// repo the team already registered can't be matched and this run registers
// the clone as a separate repo.
func shallowTeamFlagWarning(gitRoot string) string {
	if !repotools.IsShallowClone(gitRoot) {
		return ""
	}
	// A repo id here may or may not be registered (a skipped registration
	// still saves the local one), so it softens the claim, never silences it.
	if cloneHasRepoID(gitRoot) {
		return "This is a shallow clone, so ox can't match it to a repo the team already registered. If this clone's repo id isn't registered yet, this run registers it as a separate repo. To be sure of joining the team's existing repo, run `git fetch --unshallow` before `ox init`."
	}
	return "This is a shallow clone, so ox can't match it to a repo the team already registered: this run registers it as a separate repo. To join the team's existing repo instead, run `git fetch --unshallow` before `ox init`."
}

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/skillmanager"
	"github.com/sageox/ox/internal/ui"
)

// joinableInitializedRepo reports whether gitRoot holds a repository that
// another machine already initialized and committed, so `ox init` should join
// this machine to it rather than initialize it again.
//
// All three must hold: git tracks .sageox/config.json (it arrived by a push and
// a pull, not from a local init that never finished), the file is still on
// disk, and it names both a repo_id and a team_id (without them nothing was
// registered, so there is nothing to join). Anything else keeps the first-run
// path, which still registers the repo.
func joinableInitializedRepo(gitRoot string) bool {
	tracked, err := gitTracksPath(gitRoot, ".sageox/config.json")
	if err != nil || !tracked || !config.IsInitialized(gitRoot) {
		return false
	}
	projectCfg, err := config.LoadProjectConfig(gitRoot)
	return err == nil && projectCfg != nil && projectCfg.RepoID != "" && projectCfg.TeamID != ""
}

// runInitJoin sets up THIS machine for a repository that is already
// initialized. Everything that does not travel with `git pull` is machine
// state, and this restores it: the git hooks (they live in .git/), the
// gitignored skills the committed lockfile selects, and the credentials and
// sync that reach the team context and ledger.
//
// It never registers the repo again, rewrites .sageox/, or stages a file: the
// team already chose the repo's team, and the repo is already committed. It is
// safe to run again.
func runInitJoin(gitRoot string) error {
	projectCfg, err := config.LoadProjectConfig(gitRoot)
	if err != nil {
		return fmt.Errorf("load .sageox/config.json: %w", err)
	}

	// The committed config names the endpoint the team uses; an explicit
	// --endpoint or SAGEOX_ENDPOINT still wins, as it does everywhere else.
	if initEndpointFlag != "" {
		resolved := endpoint.NormalizeEndpoint(initEndpointFlag)
		if resolved == "" {
			return fmt.Errorf("invalid --endpoint value: %q", initEndpointFlag)
		}
		_ = os.Setenv(endpoint.EnvVar, resolved) // Setenv fails only on an invalid name
	} else if os.Getenv(endpoint.EnvVar) == "" && projectCfg.Endpoint != "" {
		_ = os.Setenv(endpoint.EnvVar, endpoint.NormalizeEndpoint(projectCfg.Endpoint))
	}

	if !initQuiet {
		fmt.Println()
		if projectCfg.TeamID != "" {
			cli.PrintSuccess(fmt.Sprintf("This repo is already set up with SageOx (team: %s). Setting up this machine.",
				formatTeamLabel(projectCfg.TeamName, projectCfg.TeamID)))
		} else {
			cli.PrintSuccess("This repo is already set up with SageOx. Setting up this machine.")
		}
	}

	if authenticated, _ := auth.IsAuthenticated(); !authenticated {
		fmt.Println()
		cli.PrintError("Authentication required")
		fmt.Println()
		fmt.Println(cli.StyleDim.Render("This machine has not logged in to SageOx yet."))
		fmt.Println()
		fmt.Printf("Run %s, then run %s again.\n", cli.StyleCommand.Render("ox login"), cli.StyleCommand.Render("ox init"))
		fmt.Println()
		return cli.Silent(errkind.Errorf(errkind.NotLoggedIn, "ox init requires authentication"))
	}

	if !initQuiet {
		fmt.Println()
		fmt.Println(ui.RenderCategory("This Machine"))
	}

	ensureGitCommitHooks(gitRoot, initQuiet)
	restoreCommittedSkills(gitRoot, initQuiet)

	regClient := api.NewRepoClient()
	if token, tokenErr := auth.EnsureValidToken(300); tokenErr == nil && token != nil && token.AccessToken != "" {
		regClient.WithAuthToken(token.AccessToken)
	}
	daemonSynced := syncMachineWithTeam(regClient, filepath.Join(gitRoot, ".sageox"), projectCfg.RepoID)

	if !initQuiet {
		fmt.Println()
		fmt.Println(ui.RenderCategory("Next Steps"))
		fmt.Println()
		step := 1
		if !daemonSynced {
			fmt.Printf("  %d. Run %s to start background sync\n", step, cli.StyleCommand.Render("ox sync"))
			step++
		}
		fmt.Printf("  %d. Run %s to confirm everything is working properly\n", step, cli.StyleCommand.Render("ox doctor"))
		step++
		fmt.Printf("  %d. Start Claude Code in this repo — ox will auto-prime and surface your team context\n", step)
	}
	return nil
}

// ensureGitCommitHooks installs ox's git hooks when any are missing. Git keeps
// hooks in each clone's .git/, so a pull never brings them.
func ensureGitCommitHooks(gitRoot string, quiet bool) {
	if HasGitHooks(gitRoot) {
		if !quiet {
			cli.PrintPreserved("Git commit hooks")
		}
		return
	}
	if err := InstallGitHooks(gitRoot); err != nil {
		cli.PrintWarning(fmt.Sprintf("Could not install git commit hooks: %v", err))
		return
	}
	if !quiet {
		cli.PrintSuccess("Installed git commit hooks")
	}
}

// restoreCommittedSkills writes the skill files the committed lockfile selects
// but this clone lacks (ox's own skills are gitignored), and records ownership
// of the ones already here. It applies exactly the committed selection, so it
// changes no tracked file.
func restoreCommittedSkills(gitRoot string, quiet bool) {
	// A repo whose first machine selected no AI coworker has no assets to
	// restore. That is a state, not a failure: do not warn on every join.
	if desired, _, loadErr := skillmanager.LoadDesired(gitRoot); loadErr == nil && len(desired.Targets) == 0 {
		if !quiet {
			cli.PrintPreserved("No AI coworker assets selected for this repo")
		}
		return
	}
	plan, err := reconcileExactSelectedSkills(gitRoot)
	if err != nil {
		cli.PrintWarning(fmt.Sprintf("Could not restore AI coworker assets: %v. Run `ox doctor --fix` to see why.", err))
		return
	}
	// A conflict is a warning, so it prints even under --quiet.
	if len(plan.Conflicts) > 0 {
		cli.PrintWarning(fmt.Sprintf("Restored AI coworker assets with %d preserved conflict(s); run `ox doctor` for the files", len(plan.Conflicts)))
		return
	}
	if quiet {
		return
	}
	written := plan.WrittenPaths()
	switch {
	case len(written) > 0:
		cli.PrintSuccess(fmt.Sprintf("Installed %d AI coworker asset file(s)", len(written)))
	default:
		cli.PrintPreserved("AI coworker assets already up to date")
	}
}

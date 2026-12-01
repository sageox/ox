package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/skillmanager"
	"github.com/sageox/ox/internal/ui"
	"github.com/sageox/ox/internal/version"
	"github.com/sageox/ox/pkg/adapterprotocol"
)

// joinRepoIDPattern admits the IDs ox mints (repo_<uuid>) and nothing that can
// move a path: no separators, no dots.
var joinRepoIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// joinableInitializedRepo reports whether gitRoot holds a repository that
// another machine already initialized and committed, so `ox init` should join
// this machine to it rather than initialize it again.
//
// All three must hold: .sageox/config.json is committed (it arrived by a push
// and a pull, not from a local init that never finished), the file is still on
// disk, and it names both a repo_id and a team_id (without them nothing was
// registered, so there is nothing to join). The repo_id must also be a plain
// file-name segment: the file is committed, so any teammate or upstream can
// write it, and the ID becomes part of a path under .sageox/. Anything else
// keeps the first-run path, which still registers the repo.
func joinableInitializedRepo(gitRoot string) bool {
	// In HEAD, not merely in the index: an init that staged the config and
	// stopped before registering would otherwise read as a repo to join.
	if !committedInHEAD(gitRoot, ".sageox/config.json") || !config.IsInitialized(gitRoot) {
		return false
	}
	projectCfg, err := config.LoadProjectConfig(gitRoot)
	return err == nil && projectCfg != nil && joinRepoIDPattern.MatchString(projectCfg.RepoID) && projectCfg.TeamID != ""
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

	// An explicit --endpoint is the person's own choice, as everywhere else.
	// The committed config is NOT: it is repository-controlled, so it never
	// selects the endpoint. Exporting it into SAGEOX_ENDPOINT would also rebind
	// SAGEOX_TOKEN to whatever host a cloned repo names (the token follows that
	// variable), so the join compares instead and asks the person to opt in.
	if initEndpointFlag != "" {
		resolved := endpoint.NormalizeEndpoint(initEndpointFlag)
		if resolved == "" {
			return fmt.Errorf("invalid --endpoint value: %q", initEndpointFlag)
		}
		_ = os.Setenv(endpoint.EnvVar, resolved) // Setenv fails only on an invalid name
	}

	if !initQuiet {
		fmt.Println()
		if projectCfg.TeamID != "" {
			cli.PrintSuccess(fmt.Sprintf("This repo is already set up with SageOx (team: %s). Setting up this machine.",
				cli.SanitizeTerminalText(formatTeamLabel(projectCfg.TeamName, projectCfg.TeamID))))
		} else {
			cli.PrintSuccess("This repo is already set up with SageOx. Setting up this machine.")
		}
	}

	// endpoint.Get, not GetForProject: GetForProject would return the repo's
	// own endpoint and make this comparison trivially true. The question is
	// what this machine would use if the repo said nothing.
	if want := endpoint.NormalizeEndpoint(projectCfg.Endpoint); want != "" {
		if have := endpoint.NormalizeEndpoint(endpoint.Get()); have != want {
			printJoinEndpointMismatch(want, have)
			return cli.Silent(errkind.Errorf(errkind.Usage, "repo uses a different SageOx endpoint"))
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

	installJoinGitHooks(gitRoot, initQuiet)
	restoreCommittedSkills(gitRoot, initQuiet)

	regClient := api.NewRepoClient()
	if token, tokenErr := auth.EnsureValidToken(300); tokenErr == nil && token != nil && token.AccessToken != "" {
		regClient.WithAuthToken(token.AccessToken)
	}
	daemonSynced := syncMachineWithTeam(regClient, filepath.Join(gitRoot, ".sageox"), projectCfg.RepoID, false)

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
		cli.PrintWarning(fmt.Sprintf("Could not install git commit hooks: %s", cli.SanitizeTerminalText(err.Error())))
		return
	}
	if !quiet {
		cli.PrintSuccess("Installed git commit hooks")
	}
}

// committedInHEAD reports whether rel exists in the commit HEAD points to.
func committedInHEAD(gitRoot, rel string) bool {
	cmd := exec.Command("git", "-C", gitRoot, "cat-file", "-e", "HEAD:"+filepath.ToSlash(rel))
	return cmd.Run() == nil
}

// errJoinWouldEditCommitted is the gate's veto: restoring the skills would
// change files the repo commits.
type errJoinWouldEditCommitted struct{ paths []string }

func (e *errJoinWouldEditCommitted) Error() string {
	return "restoring AI coworker assets would change committed files: " + strings.Join(e.paths, ", ")
}

// joinSkillGate vetoes a skill plan that would write, update or remove a file
// git tracks (in the index or in HEAD). The automatic apply already refuses a tracked lockfile or ignore
// change; this covers the tracked skill files themselves (the on-ramp, and any
// skill an older ox committed), which a newer ox would otherwise rewrite.
func joinSkillGate(gitRoot string) func(*skillmanager.ReconcilePlan) error {
	return func(plan *skillmanager.ReconcilePlan) error {
		var touched []string
		for _, set := range [][]skillmanager.FileAction{plan.Creates, plan.Updates, plan.Removes} {
			for _, action := range set {
				// Index OR HEAD: a deletion the coworker staged is gone from the
				// index but HEAD still commits the file, and writing it back
				// would undo that deletion.
				tracked, err := gitTracksPath(gitRoot, action.Path)
				if (err == nil && tracked) || committedInHEAD(gitRoot, action.Path) {
					touched = append(touched, filepath.ToSlash(action.Path))
				}
			}
		}
		if len(touched) > 0 {
			return &errJoinWouldEditCommitted{paths: touched}
		}
		return nil
	}
}

// restoreCommittedSkills writes the skill files the committed lockfile selects
// but this clone lacks (ox's own skills are gitignored), and records ownership
// of the ones already here. It uses the automatic reconcile: machine-local
// files only. A change to a tracked file (the selection lockfile, a .gitignore)
// is refused and left to `ox doctor --fix`, so a join never dirties the tree.
func restoreCommittedSkills(gitRoot string, quiet bool) {
	// A repo whose first machine selected no AI coworker has no assets to
	// restore. That is a state, not a failure: do not warn on every join.
	if desired, _, loadErr := skillmanager.LoadDesired(gitRoot); loadErr == nil && len(desired.Targets) == 0 {
		if !quiet {
			cli.PrintPreserved("No AI coworker assets selected for this repo")
		}
		return
	}
	plan, err := skillmanager.ReconcileUpdateNonBlockingGated(gitRoot, version.Version,
		func(desired skillmanager.DesiredSkills, targets []adapterprotocol.SkillTarget) (skillmanager.DesiredSkills, []adapterprotocol.SkillTarget, error) {
			return desired, targets, nil
		}, joinSkillGate(gitRoot))
	var wouldEdit *errJoinWouldEditCommitted
	if errors.As(err, &wouldEdit) {
		cli.PrintWarning(fmt.Sprintf("Did not restore AI coworker assets: it would change committed files (%s). Run `ox doctor --fix` to update them.",
			cli.SanitizeTerminalText(strings.Join(wouldEdit.paths, ", "))))
		return
	}
	if err != nil {
		cli.PrintWarning(fmt.Sprintf("Could not restore AI coworker assets: %s. Run `ox doctor --fix` to see why.", cli.SanitizeTerminalText(err.Error())))
		return
	}
	if len(plan.Warnings) > 0 {
		cli.PrintWarning("Did not restore AI coworker assets: " + cli.SanitizeTerminalText(strings.Join(plan.Warnings, "; ")))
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

// installJoinGitHooks installs ox's git hooks, without leaving a trace in the
// repository. Git keeps hooks under .git/ by default, where nothing can be
// committed. With core.hooksPath pointing into the working tree, two installs
// would leave a mark: appending to a hook the repo commits edits that file, and
// creating a missing hook that git does not ignore makes a new untracked file
// one `git add -A` away from a commit. The join skips both, names them, and
// leaves them to `ox doctor --fix`, which asks for the edit. Everything else
// installs, and a committed hook that already carries ox's section needs nothing.
func installJoinGitHooks(gitRoot string, quiet bool) {
	skipped := joinHooksToSkip(gitRoot)
	if len(skipped) == 0 {
		ensureGitCommitHooks(gitRoot, quiet)
		return
	}
	hooksDir := resolveHooksDir(gitRoot)
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		cli.PrintWarning(fmt.Sprintf("Could not install git commit hooks: %s", cli.SanitizeTerminalText(err.Error())))
		return
	}
	for _, spec := range allHookSpecs() {
		if _, skip := skipped[spec.name]; skip {
			continue
		}
		if err := installHookSection(hooksDir, spec); err != nil {
			cli.PrintWarning(fmt.Sprintf("Could not install the %s hook: %s", spec.name, cli.SanitizeTerminalText(err.Error())))
		}
	}
	names := make([]string, 0, len(skipped))
	for _, rel := range skipped {
		names = append(names, rel)
	}
	sort.Strings(names)
	cli.PrintWarning(fmt.Sprintf("Git runs hooks from inside this repo, so ox did not touch %s: editing a committed hook, or adding a file git does not ignore, would change what you commit. Run `ox doctor --fix` to install them.",
		cli.SanitizeTerminalText(strings.Join(names, ", "))))
}

// joinHooksToSkip maps hook name to its path relative to gitRoot for each
// ox-managed hook the join must not write:
//
//   - a path inside the working tree with a symlink anywhere in it: the write
//     would land wherever the link points (another file in the repo, a
//     submodule, or a file outside the repo), so the join does not guess;
//   - a hook git tracks that lacks ox's section: appending edits a committed
//     file. git is asked from the file's own directory, so a hook committed in a
//     submodule counts;
//   - a missing hook in a working tree directory git does not ignore: creating
//     it adds an untracked file.
//
// The path asked about is filepath.Join(hooksDir, name), the exact path
// installHookSection opens, so the check and the write cannot disagree. Hooks
// under .git/ (the default) and outside the working tree are never in the answer.
func joinHooksToSkip(gitRoot string) map[string]string {
	hooksDir := resolveHooksDir(gitRoot)
	skipped := map[string]string{}
	for _, spec := range allHookSpecs() {
		path := filepath.Join(hooksDir, spec.name)
		rel, inTree := workTreeRel(gitRoot, path)
		if !inTree {
			// Under .git/ or outside the repo: nothing to commit, unless the hook
			// (or its directory) is a symlink back into the working tree, the
			// common `ln -s ../team-hooks .git/hooks` setup. The write follows it.
			if hookAliasesWorkTree(gitRoot, hooksDir, path) {
				skipped[spec.name] = hookDisplayPath(gitRoot, path)
			}
			continue
		}
		slashRel := filepath.ToSlash(rel)
		if hasSymlinkComponent(gitRoot, rel) {
			skipped[spec.name] = slashRel
			continue
		}
		if _, err := os.Lstat(path); err == nil {
			// An error is not "untracked": if git cannot say, treat the hook as
			// committed and leave it alone.
			if tracked, trackErr := gitTracksPath(filepath.Dir(path), filepath.Base(path)); trackErr != nil || tracked {
				if data, readErr := os.ReadFile(path); readErr == nil && hasValidHookSection(string(data), spec) {
					continue // already carries ox's section: nothing to edit
				}
				skipped[spec.name] = slashRel
			}
			continue
		}
		if !gitIgnoresPath(gitRoot, rel) {
			skipped[spec.name] = slashRel
		}
	}
	return skipped
}

// hookAliasesWorkTree reports whether a hook path that lies under .git/ or
// outside the repo is, or sits in, a symlink whose write would land in the
// working tree, or whose destination cannot be resolved (a dangling link).
// Only the hook file and its directory are looked at, so a repo reached through
// a symlinked parent (a path spelled /var/... on macOS) is not mistaken for one.
func hookAliasesWorkTree(gitRoot, hooksDir, hookPath string) bool {
	isLink := func(p string) bool {
		info, err := os.Lstat(p)
		return err == nil && info.Mode()&os.ModeSymlink != 0
	}
	if !isLink(hooksDir) && !isLink(hookPath) {
		return false
	}
	dest := hookPath
	if _, err := os.Lstat(hookPath); err != nil {
		// the hook file is absent: it will be created inside the resolved directory
		realDir, dirErr := filepath.EvalSymlinks(hooksDir)
		if dirErr != nil {
			return true
		}
		dest = filepath.Join(realDir, filepath.Base(hookPath))
	} else if real, evalErr := filepath.EvalSymlinks(hookPath); evalErr == nil {
		dest = real
	} else {
		return true // dangling: the write would create the target, wherever it is
	}
	_, inTree := workTreeRel(gitRoot, dest)
	return inTree
}

// hookDisplayPath renders path relative to gitRoot when it is under it, else as is.
func hookDisplayPath(gitRoot, path string) string {
	if rel, err := filepath.Rel(gitRoot, path); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(path)
}

// workTreeRel returns path relative to the working tree when path is inside it
// and outside the git directory. The root is tried as given and with its
// symlinks resolved, since the same directory can be spelled either way.
func workTreeRel(gitRoot, path string) (string, bool) {
	sep := string(filepath.Separator)
	roots := []string{gitRoot}
	if real, err := filepath.EvalSymlinks(gitRoot); err == nil && real != gitRoot {
		roots = append(roots, real)
	}
	for _, root := range roots {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+sep) {
			continue
		}
		if rel == ".git" || strings.HasPrefix(rel, ".git"+sep) {
			return "", false
		}
		return rel, true
	}
	return "", false
}

// hasSymlinkComponent reports whether any component of rel, walked from root,
// is a symlink. A component that does not exist yet is not.
func hasSymlinkComponent(root, rel string) bool {
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// gitIgnoresPath reports whether git ignores rel. Any failure reads as "not
// ignored": the caller is deciding whether a new file could be committed by
// accident, and the safe answer to "could not tell" is yes.
func gitIgnoresPath(gitRoot, rel string) bool {
	cmd := exec.Command("git", "-C", gitRoot, "check-ignore", "-q", "--", filepath.ToSlash(rel))
	return cmd.Run() == nil
}

// printJoinEndpointMismatch tells the person the repo names an endpoint this
// machine is not using, and gives the two commands that opt in to it. The
// endpoint comes from a committed file, so it is sanitized and shell-quoted
// before it is shown as something to run.
func printJoinEndpointMismatch(want, have string) {
	fmt.Println()
	cli.PrintError("This repo uses a different SageOx endpoint")
	fmt.Println()
	fmt.Printf("Its .sageox/config.json names %s; this machine is using %s.\n",
		cli.StyleBold.Render(cli.SanitizeTerminalText(want)), cli.StyleBold.Render(cli.SanitizeTerminalText(have)))
	fmt.Println(cli.StyleDim.Render("If you trust that endpoint, log in to it and join with it:"))
	fmt.Println()
	fmt.Printf("  %s\n", cli.StyleCommand.Render("ox login --endpoint "+shellQuote(cli.SanitizeTerminalText(want))))
	fmt.Printf("  %s\n", cli.StyleCommand.Render("ox init --endpoint "+shellQuote(cli.SanitizeTerminalText(want))))
	fmt.Println()
}

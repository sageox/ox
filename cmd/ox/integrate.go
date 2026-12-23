package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/internal/claudemod"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/constants"
	"github.com/sageox/ox/internal/pet"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/tips"
	"github.com/sageox/ox/internal/ui"
	"github.com/sageox/ox/internal/version"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/spf13/cobra"
)

const (
	// commands - with fallback for when ox is not installed
	// If ox is in PATH: run ox agent prime with stderr merged to stdout (errors visible)
	// If ox is not in PATH: show install instructions
	//
	// Agent-specific commands include AGENT_ENV prefix because Claude Code runs
	// SessionStart/PreCompact hooks BEFORE setting CLAUDECODE=1 in the subprocess.
	// See pkg/agentx/agents/claudecode.go for details on this timing issue.
	oxPrimeCommand           = constants.OxPrimeCommandClaudeCode           // Claude Code hooks (force mode)
	oxPrimeCommandIdempotent = constants.OxPrimeCommandClaudeCodeIdempotent // Claude Code hooks (idempotent mode)
	oxPrimeCommandGemini     = constants.OxPrimeCommandGemini               // Gemini CLI hooks
	oxPrimeLegacy            = constants.OxPrimeCommand                     // legacy command without AGENT_ENV (for detection)
	hookType                 = "command"

	// claude code hook events
	claudeSessionStart = "SessionStart"
	claudePreCompact   = "PreCompact"

	// claude code hook matchers for SessionStart
	matcherStartup = "startup" // new session
	matcherResume  = "resume"  // --resume/--continue
	matcherClear   = "clear"   // /clear command
	matcherCompact = "compact" // auto/manual compaction

	// claude code paths and files
	claudeDirName      = ".claude"
	claudeSettingsFile = "settings.json"

	// matcher patterns
	emptyMatcher = ""

	// file permissions
	dirPerm            = 0755
	settingsPerm       = 0600
	sharedSettingsPerm = 0644 // git-tracked shared settings
	pluginPerm         = 0644
)

var (
	integrateUserFlag        bool
	integrateOpenCodeFlag    bool
	integrateGeminiFlag      bool
	integrateCodexFlag       bool
	integrateAmpFlag         bool
	integratePiFlag          bool
	integrateOMPFlag         bool
	integrateDroidFlag       bool
	integrateCursorFlag      bool
	integrateAntigravityFlag bool
	integrateAllFlag         bool
	integrateForceFlag       bool
)

var integrateCmd = &cobra.Command{
	Use:   "integrate",
	Short: "Set up SageOx integration with Claude Code",
	Long: `Install or manage SageOx integrations with AI coding agents.

Supported agents:
  Claude Code (default)    JSON hooks in ~/.claude/settings.json

Other agents (Codex, Cursor Agents Window, Antigravity, Gemini, Amp, OpenCode, Pi, OMP) can be installed with
their respective flags. Run 'ox init' to set up the project with appropriate
guidance files.

The integration ensures that 'ox agent prime' runs when an AI coding session starts.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		// show status when run without subcommand
		return runIntegrateList(cmd, args)
	},
}

var integrateInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Install SageOx integration for AI coworkers",
	Long: `Install SageOx hooks for AI coworkers.

Default: Claude Code (adds hooks to ~/.claude/settings.json).
Use --user to add guidance to ~/.claude/CLAUDE.md for ALL projects, including
repositories that have not run ox init.

Other agents can be installed with their respective flags:
  --gemini    Gemini CLI hooks
  --codex     Codex CLI hooks (use with --user for every repository)
  --amp       Amp CLI integration (AGENTS.md marker)
  --opencode  OpenCode plugin
  --pi        Pi coding agent integration (AGENTS.md marker)
  --omp       OMP integration (.omp/AGENTS.md marker)
  --droid        Factory Droid hooks
  --cursor       Cursor Agents Window hooks
  --antigravity  Antigravity (agy) hooks (.agents/hooks.json; --user for ~/.gemini/config/hooks.json)`,
	RunE: runIntegrateInstall,
}

var integrateUninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Uninstall SageOx integration from AI coworkers",
	Long: `Remove SageOx integration from AI coworkers.

Default: Claude Code (removes hooks from ~/.claude/settings.json).
Use agent-specific flags to uninstall from other agents.`,
	RunE: runIntegrateUninstall,
}

var integrateListCmd = &cobra.Command{
	Use:   "list",
	Short: "List integration status for all AI agents",
	Long:  `Show the status of SageOx integrations for all supported AI agents.`,
	RunE:  runIntegrateList,
}

// hasAnyAgentFlag returns true if any agent-specific install flag was set.
func hasAnyAgentFlag() bool {
	return integratePiFlag || integrateOMPFlag || integrateAmpFlag ||
		integrateCodexFlag || integrateGeminiFlag || integrateOpenCodeFlag ||
		integrateDroidFlag || integrateCursorFlag || integrateAntigravityFlag || integrateUserFlag
}

// integrateAgentInfo pairs adapter metadata with its current install status.
type integrateAgentInfo struct {
	name        string // adapter name (e.g. "gemini")
	displayName string
	installed   bool
	installFn   func() error
}

// runIntegrateInteractive shows a multi-select of detected agents and installs
// the ones the user picks. Already-installed agents are shown greyed out.
func runIntegrateInteractive() error {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return fmt.Errorf("not in a git repository — run from a project directory")
	}

	// build the list of agents with their install status
	agents := []integrateAgentInfo{
		{
			name:        "claude-code",
			displayName: "Claude Code",
			installed:   HasProjectClaudeHooks(gitRoot),
			installFn: func() error {
				if err := InstallProjectClaudeHooks(gitRoot); err != nil {
					return err
				}
				if err := installAdapterInventory(gitRoot, "claude-code"); err != nil {
					return err
				}
				return InstallGitHooks(gitRoot)
			},
		},
	}

	// discover external adapters that are detected on this machine
	var codexWarning bool
	for _, ea := range adapters.DiscoverExternalAdapters() {
		if !ea.Detect() {
			continue
		}
		adapterName := ea.Name()
		label := adapterName
		info := ea.Info()
		if info != nil && info.DisplayName != "" {
			label = info.DisplayName
		}
		var installed bool
		if adapterName == "codex" {
			location, warning := codexHookLocation(ea, gitRoot)
			installed = location != ""
			if warning != "" {
				codexWarning = true
				cli.PrintWarning("Codex hooks (" + warning + "). Run ox doctor for details.")
				if !installed {
					continue
				}
			}
			if installed {
				defer cli.PrintInfo(codexHookTrustHint)
			}
			// Hooks can cover many checkouts. Skills belong to this project.
			if installed && info != nil && len(info.SkillTargets) > 0 {
				skills, err := ea.CheckSkills(gitRoot, version.Version)
				agents = append(agents, integrateAgentInfo{
					name:        "codex-skills",
					displayName: label + " project skills",
					installed:   err == nil && skills.Installed,
					installFn:   func() error { return installAdapterInventory(gitRoot, adapterName) },
				})
				continue
			}
		} else {
			installed = checkExternalAdapterHooks(adapterName, false)
		}
		agents = append(agents, integrateAgentInfo{
			name:        adapterName,
			displayName: label,
			installed:   installed,
			installFn: func() error {
				if err := installExternalAdapterHooks(adapterName, false); err != nil {
					return err
				}
				return installAdapterInventory(gitRoot, adapterName)
			},
		})
	}

	// check for OpenCode
	openCodeDir := filepath.Join(gitRoot, ".opencode")
	if _, err := os.Stat(openCodeDir); err == nil {
		agents = append(agents, integrateAgentInfo{
			name:        "opencode",
			displayName: "OpenCode",
			installed:   hasOpenCodeHooks(false),
			installFn: func() error {
				return installOpenCodeHooks(false)
			},
		})
	}

	// build multi-select options
	var options []cli.MultiSelectOption
	for _, a := range agents {
		opt := cli.MultiSelectOption{
			Label:    a.displayName,
			Value:    a.name,
			Selected: a.installed,
			Disabled: a.installed,
		}
		if a.installed {
			opt.Hint = "(installed)"
		}
		options = append(options, opt)
	}

	// if everything is already installed, just report status
	allInstalled := true
	for _, a := range agents {
		if !a.installed {
			allInstalled = false
			break
		}
	}
	if allInstalled {
		if !codexWarning {
			fmt.Println("All detected AI coworkers are already integrated.")
		}
		for _, a := range agents {
			fmt.Printf("  %s %s\n", ui.PassStyle.Render("✓"), a.displayName)
		}
		return nil
	}

	chosen, err := cli.SelectMany(
		"Which AI coworkers should ox integrate with this repo?",
		options,
	)
	if err != nil {
		return fmt.Errorf("selection canceled")
	}

	// install only newly selected agents (skip already-installed)
	chosenSet := map[string]bool{}
	for _, name := range chosen {
		chosenSet[name] = true
	}

	installed := 0
	for _, a := range agents {
		if a.installed || !chosenSet[a.name] {
			continue
		}
		if err := a.installFn(); err != nil {
			cli.PrintWarning(fmt.Sprintf("Could not install %s: %v", a.displayName, err))
		} else {
			cli.PrintSuccess(fmt.Sprintf("Installed %s integration", a.displayName))
			if a.name == "codex" {
				cli.PrintInfo(codexHookTrustHint)
			}
			installed++
		}
	}

	if installed == 0 {
		fmt.Println("No new integrations installed.")
	}

	return nil
}

func runIntegrateInstall(cmd *cobra.Command, args []string) error {
	// if no agent-specific flags, show interactive multi-select
	if !hasAnyAgentFlag() && cli.IsInteractive() {
		return runIntegrateInteractive()
	}

	// Antigravity installation
	if integrateAntigravityFlag {
		if err := installAntigravityHooks(integrateUserFlag); err != nil {
			return fmt.Errorf("installing Antigravity integration: %w", err)
		}
		if !integrateUserFlag {
			if err := installAdapterInventory(findGitRoot(), "antigravity"); err != nil {
				return fmt.Errorf("installing Antigravity assets: %w", err)
			}
		}

		location := "project"
		if integrateUserFlag {
			location = "user"
		}
		cli.PrintSuccess(fmt.Sprintf("Installed Antigravity %s-level integration", location))
		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Cursor Agents Window installation
	if integrateCursorFlag {
		if integrateUserFlag {
			return fmt.Errorf("user-level Cursor Agents Window integration is unsupported")
		}
		if err := installExternalAdapterHooks("cursor", false); err != nil {
			return fmt.Errorf("installing Cursor Agents Window integration: %w", err)
		}
		if err := installAdapterInventory(findGitRoot(), "cursor"); err != nil {
			return fmt.Errorf("installing Cursor Agents Window assets: %w", err)
		}

		cli.PrintSuccess("Installed Cursor Agents Window project-level integration")
		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Pi installation
	if integratePiFlag {
		if integrateUserFlag {
			return fmt.Errorf("pi does not support user-level integration")
		}
		if err := installPiHooks(false); err != nil {
			return fmt.Errorf("installing Pi integration: %w", err)
		}

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// OMP installation
	if integrateOMPFlag {
		if integrateUserFlag {
			return fmt.Errorf("OMP does not support user-level integration")
		}
		if err := installExternalAdapterHooks("omp", false); err != nil {
			return fmt.Errorf("installing OMP integration: %w", err)
		}

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Amp CLI installation
	if integrateAmpFlag {
		if integrateUserFlag {
			return fmt.Errorf("amp CLI does not support user-level integration")
		}
		if err := installAmpHooks(false); err != nil {
			return fmt.Errorf("installing Amp CLI integration: %w", err)
		}

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Factory Droid installation
	if integrateDroidFlag {
		if err := installDroidHooks(integrateUserFlag); err != nil {
			return fmt.Errorf("installing Factory Droid integration: %w", err)
		}
		if !integrateUserFlag {
			if err := installAdapterInventory(findGitRoot(), "droid"); err != nil {
				return fmt.Errorf("installing Factory Droid assets: %w", err)
			}
		}

		location := "project"
		if integrateUserFlag {
			location = "user"
		}
		fmt.Println(ui.PassStyle.Render("✓") + fmt.Sprintf(" Factory Droid %s-level integration installed", location))

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Codex CLI installation
	if integrateCodexFlag {
		if err := installCodexHooks(integrateUserFlag); err != nil {
			return fmt.Errorf("installing Codex CLI integration: %w", err)
		}

		cli.PrintSuccess("Installed Codex hooks")
		cli.PrintInfo(codexHookTrustHint)

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Gemini CLI installation
	if integrateGeminiFlag {
		if err := installGeminiHooks(integrateUserFlag); err != nil {
			return fmt.Errorf("installing Gemini CLI integration: %w", err)
		}

		location := "project"
		if integrateUserFlag {
			location = "user"
		}
		fmt.Println(ui.PassStyle.Render("✓") + fmt.Sprintf(" Gemini CLI %s-level integration installed", location))

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// OpenCode installation
	if integrateOpenCodeFlag {
		if err := installOpenCodeHooks(integrateUserFlag); err != nil {
			return fmt.Errorf("installing OpenCode integration: %w", err)
		}

		location := "project"
		if integrateUserFlag {
			location = "user"
		}
		fmt.Println(ui.PassStyle.Render("✓") + fmt.Sprintf(" OpenCode %s-level integration installed", location))

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Claude Code installation
	if integrateUserFlag {
		// update user-level context file with ox:prime marker (agent-aware)
		if err := updateUserAgentsMD(); err != nil {
			return fmt.Errorf("installing user-level integration: %w", err)
		}

		// show contextual tip
		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// install project-level hooks to .claude/settings.json (shared)
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return fmt.Errorf("not in a git repository — run from a project directory")
	}

	if err := InstallProjectClaudeHooks(gitRoot); err != nil {
		return fmt.Errorf("installing Claude Code integration: %w", err)
	}

	fmt.Println(ui.PassStyle.Render("✓") + " Claude Code project hooks installed")
	fmt.Println()
	fmt.Println("Installed lifecycle hooks to .claude/settings.json:")
	fmt.Println("  - SessionStart, PreCompact, PostToolUse, Stop, SessionEnd, UserPromptSubmit")

	if err := installAdapterInventory(gitRoot, "claude-code"); err != nil {
		return fmt.Errorf("installing Claude Code assets: %w", err)
	}

	// install git commit hooks (prepare-commit-msg for trailers)
	if err := InstallGitHooks(gitRoot); err != nil {
		cli.PrintWarning(fmt.Sprintf("Could not install git commit hooks: %v", err))
	} else {
		fmt.Println(ui.PassStyle.Render("✓") + " Git commit hooks installed")
		fmt.Println("  - prepare-commit-msg (Co-Authored-By, SageOx-Session trailers)")
	}

	// show contextual tip
	userCfg, _ := config.LoadUserConfig()
	tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
	return nil
}

func runIntegrateUninstall(cmd *cobra.Command, args []string) error {
	// Uninstall all integrations
	if integrateAllFlag {
		if err := uninstallAllIntegrations(integrateForceFlag); err != nil {
			return fmt.Errorf("uninstalling integrations: %w", err)
		}
		return nil
	}

	// Antigravity uninstallation
	if integrateAntigravityFlag {
		if err := uninstallAntigravityHooks(integrateUserFlag); err != nil {
			return fmt.Errorf("uninstalling Antigravity integration: %w", err)
		}

		location := "project"
		if integrateUserFlag {
			location = "user"
		}
		fmt.Printf("✓ Antigravity %s-level integration uninstalled\n", location)
		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Cursor Agents Window uninstallation
	if integrateCursorFlag {
		if integrateUserFlag {
			return fmt.Errorf("user-level Cursor Agents Window integration is unsupported")
		}
		if findGitRoot() == "" {
			return fmt.Errorf("uninstalling Cursor Agents Window integration: not in a git repository")
		}
		if err := uninstallExternalAdapterHooks("cursor", false); err != nil {
			return fmt.Errorf("uninstalling Cursor Agents Window integration: %w", err)
		}

		fmt.Println("✓ Cursor Agents Window project-level integration uninstalled")
		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Pi uninstallation
	if integratePiFlag {
		if integrateUserFlag {
			return fmt.Errorf("pi does not support user-level integration")
		}
		if err := uninstallPiHooks(false); err != nil {
			return fmt.Errorf("uninstalling Pi integration: %w", err)
		}

		fmt.Printf("✓ Pi project-level integration uninstalled\n")

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// OMP uninstallation
	if integrateOMPFlag {
		if integrateUserFlag {
			return fmt.Errorf("OMP does not support user-level integration")
		}
		if err := uninstallExternalAdapterHooks("omp", false); err != nil {
			return fmt.Errorf("uninstalling OMP integration: %w", err)
		}

		fmt.Printf("✓ OMP project-level integration uninstalled\n")
		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Amp CLI uninstallation
	if integrateAmpFlag {
		if integrateUserFlag {
			return fmt.Errorf("amp CLI does not support user-level integration")
		}
		if err := uninstallAmpHooks(false); err != nil {
			return fmt.Errorf("uninstalling Amp CLI integration: %w", err)
		}

		fmt.Printf("✓ Amp CLI project-level integration uninstalled\n")
		fmt.Println("  The ox-bridge plugin stays: every repository on this machine shares it.")

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Factory Droid uninstallation
	if integrateDroidFlag {
		if err := uninstallDroidHooks(integrateUserFlag); err != nil {
			return fmt.Errorf("uninstalling Factory Droid integration: %w", err)
		}

		location := "project"
		if integrateUserFlag {
			location = "user"
		}
		fmt.Printf("✓ Factory Droid %s-level integration uninstalled\n", location)

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Codex CLI uninstallation
	if integrateCodexFlag {
		if err := uninstallCodexHooks(integrateUserFlag); err != nil {
			return fmt.Errorf("uninstalling Codex CLI integration: %w", err)
		}

		location := "project"
		if integrateUserFlag {
			location = "user"
		}
		fmt.Printf("✓ Codex CLI %s-level integration uninstalled\n", location)

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Gemini CLI uninstallation
	if integrateGeminiFlag {
		if err := uninstallGeminiHooks(integrateUserFlag); err != nil {
			return fmt.Errorf("uninstalling Gemini CLI integration: %w", err)
		}

		location := "project"
		if integrateUserFlag {
			location = "user"
		}
		fmt.Printf("✓ Gemini CLI %s-level integration uninstalled\n", location)

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// OpenCode uninstallation
	if integrateOpenCodeFlag {
		if err := uninstallOpenCodeHooks(integrateUserFlag); err != nil {
			return fmt.Errorf("uninstalling OpenCode integration: %w", err)
		}

		location := "project"
		if integrateUserFlag {
			location = "user"
		}
		fmt.Printf("✓ OpenCode %s-level integration uninstalled\n", location)

		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
		return nil
	}

	// Claude Code uninstallation
	if err := uninstallClaudeHooks(); err != nil {
		return fmt.Errorf("uninstalling Claude Code integration: %w", err)
	}

	fmt.Println("✓ Claude Code integration uninstalled")

	// uninstall git commit hooks
	gitRoot := findGitRoot()
	if gitRoot != "" {
		if err := UninstallGitHooks(gitRoot); err != nil {
			cli.PrintWarning(fmt.Sprintf("Could not uninstall git commit hooks: %v", err))
		} else {
			fmt.Println("✓ Git commit hooks uninstalled")
		}
	}

	// show contextual tip
	userCfg, _ := config.LoadUserConfig()
	tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
	return nil
}

func runIntegrateList(cmd *cobra.Command, args []string) error {
	gitRoot := findGitRoot()

	fmt.Println(ui.RenderCategory("AI Coworker Integrations"))
	fmt.Println()

	// Claude Code
	printAgentStatus("Claude Code", gitRoot != "" && HasProjectClaudeHooks(gitRoot), gitRoot == "")

	// all discovered external adapters (includes bundled ones)
	for _, ea := range adapters.DiscoverExternalAdapters() {
		label := ea.Name()
		if info := ea.Info(); info != nil && info.DisplayName != "" {
			label = info.DisplayName
		}
		installed := false
		if ea.Name() == "codex" {
			location, warning := codexHookLocation(ea, gitRoot)
			installed = location != ""
			if installed {
				label += " (" + location + ") — installed, check hook trust with ox doctor"
			}
			if warning != "" {
				label += " (" + warning + ")"
			}
		} else if gitRoot != "" {
			installed = checkExternalAdapterHooks(ea.Name(), false)
		}
		printAgentStatus(label, installed, gitRoot == "" && !installed)
	}

	// OpenCode (built-in detection)
	if gitRoot != "" {
		openCodeDir := filepath.Join(gitRoot, ".opencode")
		if _, err := os.Stat(openCodeDir); err == nil {
			printAgentStatus("OpenCode", hasOpenCodeHooks(false), false)
		}
	}

	fmt.Println()

	// git commit hooks
	fmt.Println(ui.RenderCategory("Git Hooks"))
	fmt.Println()
	if gitRoot == "" {
		fmt.Println("  (not in a git repo)")
	} else if HasGitHooks(gitRoot) {
		fmt.Printf("  %s prepare-commit-msg\n", ui.PassStyle.Render("✓"))
	} else {
		fmt.Printf("  %s prepare-commit-msg\n", ui.FailStyle.Render("✗"))
	}

	// show contextual tip
	userCfg, _ := config.LoadUserConfig()
	tips.MaybeShow("hooks", tips.WhenMinimal, false, !userCfg.AreTipsEnabled(), false)
	return nil
}

func printAgentStatus(name string, installed bool, noRepo bool) {
	if noRepo {
		fmt.Printf("  %s %s (not in a git repo)\n", ui.FailStyle.Render("✗"), name)
	} else if installed {
		fmt.Printf("  %s %s\n", ui.PassStyle.Render("✓"), name)
	} else {
		fmt.Printf("  %s %s\n", ui.FailStyle.Render("✗"), name)
	}
}

// uninstallAllIntegrations removes ox prime integrations from all AI agents
func uninstallAllIntegrations(force bool) error {
	// detect installed integrations
	var installed []string

	// check Claude Code
	claudeStatus, err := listClaudeHooks()
	if err == nil {
		if claudeStatus[claudeSessionStart] || claudeStatus[claudePreCompact] {
			installed = append(installed, "Claude Code (SessionStart, PreCompact)")
		}
	}

	// check OpenCode
	if hasExternalAdapterHooksToRemove("opencode", false) {
		installed = append(installed, "OpenCode (project plugin)")
	}
	if hasExternalAdapterHooksToRemove("opencode", true) {
		installed = append(installed, "OpenCode (user plugin)")
	}

	// check Codex CLI
	if hasCodexHooks(false) {
		installed = append(installed, "Codex CLI (project)")
	}
	if hasCodexHooks(true) {
		installed = append(installed, "Codex CLI (user)")
	}

	// check Gemini CLI
	if hasGeminiHooks(false) {
		installed = append(installed, "Gemini CLI (project)")
	}
	if hasGeminiHooks(true) {
		installed = append(installed, "Gemini CLI (user)")
	}

	// check Factory Droid
	droidProjectInstalled := hasDroidHooks(false)
	if droidProjectInstalled {
		installed = append(installed, "Factory Droid (project)")
	}
	droidUserInstalled := hasDroidHooks(true)
	if droidUserInstalled {
		installed = append(installed, "Factory Droid (user)")
	}

	// check Amp CLI
	if hasExternalAdapterHooksToRemove("amp", false) {
		installed = append(installed, "Amp CLI (project)")
	}

	// check Pi
	if hasPiHooks(false) {
		installed = append(installed, "Pi (project)")
	}

	// check OMP
	ompInstalled := checkExternalAdapterHooks("omp", false)
	if ompInstalled {
		installed = append(installed, "OMP (project)")
	}

	// check Cursor Agents Window
	cursorRemovable := hasExternalAdapterHooksToRemove("cursor", false)
	if cursorRemovable {
		installed = append(installed, "Cursor Agents Window (project)")
	}

	// check Antigravity — record inspection errors without aborting discovery
	// so unrelated integrations can still be removed, while still surfacing the
	// failure instead of reporting "No integrations found" or full success.
	var inspectionErrors []string
	antigravityProjectRemovable, err := checkAntigravityRemovable(findGitRoot(), false)
	if err != nil {
		inspectionErrors = append(inspectionErrors, fmt.Sprintf("Antigravity (project): %v", err))
	} else if antigravityProjectRemovable {
		installed = append(installed, "Antigravity (project)")
	}
	antigravityUserRemovable, err := checkAntigravityRemovable("", true)
	if err != nil {
		inspectionErrors = append(inspectionErrors, fmt.Sprintf("Antigravity (user): %v", err))
	} else if antigravityUserRemovable {
		installed = append(installed, "Antigravity (user)")
	}

	// check the Oxy pet (Claude Code, user scope)
	petInstaller := newPetInstaller()
	petEnabled, petErr := petPresent(petInstaller.Dir)
	if petErr != nil {
		return fmt.Errorf("check the Oxy pet: %w", petErr)
	}
	if petEnabled {
		installed = append(installed, "Oxy pet (Claude Code, user)")
	}

	// check the Oxy pet (Codex, user scope)
	codexPetInstaller := newCodexPetInstaller()
	codexPetEnabled := false
	if codexPetInstaller.Home != "" {
		var err error
		codexPetEnabled, err = codexPetPresent(pet.CodexDir(codexPetInstaller.Home))
		if err != nil {
			return fmt.Errorf("check the Oxy pet for Codex: %w", err)
		}
	}
	if codexPetEnabled {
		installed = append(installed, "Oxy pet (Codex, user)")
	}

	// check the /ox-session-report pane (Claude Code, user scope), and the
	// ox-cli-usage-pane plugin it was called before the rename
	paneInstaller := newUsagePaneInstaller()
	paneEnabled, paneErr := usagePanePresent(paneInstaller.Dir)
	if paneErr != nil {
		return fmt.Errorf("check the session report pane: %w", paneErr)
	}
	if paneEnabled {
		installed = append(installed, "Session report pane (Claude Code, user)")
	}
	legacyPaneInstaller := newLegacyUsagePaneInstaller()
	legacyPaneEnabled, legacyPaneErr := usagePanePresent(legacyPaneInstaller.Dir)
	if legacyPaneErr != nil {
		return fmt.Errorf("check the old usage pane: %w", legacyPaneErr)
	}
	legacyPaneEnabled = legacyPaneEnabled || legacyUsagePanePresent(context.Background(), legacyPaneInstaller)
	if legacyPaneEnabled {
		installed = append(installed, "Old usage pane (Claude Code, user)")
	}

	// check git commit hooks
	gitRoot := findGitRoot()
	if gitRoot != "" && HasGitHooks(gitRoot) {
		installed = append(installed, "Git commit hooks (prepare-commit-msg)")
	}

	if len(installed) == 0 {
		if len(inspectionErrors) > 0 {
			return fmt.Errorf("some integrations could not be inspected:\n  - %s", strings.Join(inspectionErrors, "\n  - "))
		}
		fmt.Println("No integrations found")
		return nil
	}

	// show what was found
	fmt.Println("Found integrations:")
	for _, h := range installed {
		fmt.Printf("  - %s\n", h)
	}
	fmt.Println()

	// Prompt unless force. Required, not ConfirmYesNo: this prompt defaults to
	// YES, so a silent default would uninstall every integration unattended.
	if !force {
		confirmed, confirmErr := cli.ConfirmYesNoRequired("Uninstall all?", true, false)
		if confirmErr != nil {
			return confirmErr
		}
		if !confirmed {
			fmt.Println("Canceled.")
			return nil
		}
	}

	// uninstall all
	var errors []string
	errors = append(errors, inspectionErrors...)

	if err := uninstallClaudeHooks(); err != nil {
		errors = append(errors, fmt.Sprintf("Claude Code: %v", err))
	}
	if err := uninstallOpenCodeHooks(false); err != nil {
		errors = append(errors, fmt.Sprintf("OpenCode (project): %v", err))
	}
	if err := uninstallOpenCodeHooks(true); err != nil {
		errors = append(errors, fmt.Sprintf("OpenCode (user): %v", err))
	}
	if err := uninstallCodexHooks(false); err != nil {
		errors = append(errors, fmt.Sprintf("Codex CLI (project): %v", err))
	}
	if err := uninstallCodexHooks(true); err != nil {
		errors = append(errors, fmt.Sprintf("Codex CLI (user): %v", err))
	}
	if err := uninstallGeminiHooks(false); err != nil {
		errors = append(errors, fmt.Sprintf("Gemini CLI (project): %v", err))
	}
	if err := uninstallGeminiHooks(true); err != nil {
		errors = append(errors, fmt.Sprintf("Gemini CLI (user): %v", err))
	}
	// only dispatch droid uninstall when detected — the external droid adapter
	// may be absent, and uninstalling a non-installed external adapter errors
	// with "adapter not found" (unlike the graceful skip that OMP gets below).
	if droidProjectInstalled {
		if err := uninstallDroidHooks(false); err != nil {
			errors = append(errors, fmt.Sprintf("Factory Droid (project): %v", err))
		}
	}
	if droidUserInstalled {
		if err := uninstallDroidHooks(true); err != nil {
			errors = append(errors, fmt.Sprintf("Factory Droid (user): %v", err))
		}
	}
	if err := uninstallAmpHooks(false); err != nil {
		errors = append(errors, fmt.Sprintf("Amp CLI (project): %v", err))
	}
	if err := uninstallPiHooks(false); err != nil {
		errors = append(errors, fmt.Sprintf("Pi (project): %v", err))
	}
	if ompInstalled {
		if err := uninstallExternalAdapterHooks("omp", false); err != nil {
			errors = append(errors, fmt.Sprintf("OMP (project): %v", err))
		}
	}
	if cursorRemovable {
		if err := uninstallExternalAdapterHooks("cursor", false); err != nil {
			errors = append(errors, fmt.Sprintf("Cursor Agents Window (project): %v", err))
		}
	}
	if antigravityProjectRemovable {
		if err := uninstallAntigravityHooks(false); err != nil {
			errors = append(errors, fmt.Sprintf("Antigravity (project): %v", err))
		}
	}
	if antigravityUserRemovable {
		if err := uninstallAntigravityHooks(true); err != nil {
			errors = append(errors, fmt.Sprintf("Antigravity (user): %v", err))
		}
	}
	var petSteps []string
	if petEnabled {
		res, err := petInstaller.Disable(context.Background())
		if err != nil {
			errors = append(errors, fmt.Sprintf("Oxy pet: %v", err))
		} else {
			petSteps = res.ManualSteps
		}
	}
	if codexPetEnabled {
		if _, err := codexPetInstaller.Disable(context.Background()); err != nil {
			errors = append(errors, fmt.Sprintf("Oxy pet (Codex): %v", err))
		}
	}
	var paneSteps []string
	if paneEnabled {
		res, err := paneInstaller.Disable(context.Background())
		if err != nil {
			errors = append(errors, fmt.Sprintf("Session report pane: %v", err))
		} else {
			paneSteps = res.ManualSteps
		}
	}
	if legacyPaneEnabled {
		res, err := legacyPaneInstaller.Disable(context.Background())
		if err != nil {
			errors = append(errors, fmt.Sprintf("Old usage pane: %v", err))
		} else {
			paneSteps = append(paneSteps, res.ManualSteps...)
		}
	}
	if gitRoot != "" {
		if err := UninstallGitHooks(gitRoot); err != nil {
			errors = append(errors, fmt.Sprintf("Git commit hooks: %v", err))
		}
	}

	if len(petSteps) > 0 {
		// Without the claude CLI ox can remove Oxy's files but not
		// Claude Code's record of the plugin; say what is left.
		intro := "Integrations uninstalled. To finish removing Oxy, in Claude Code run:"
		if len(errors) > 0 {
			intro = "To finish removing Oxy, in Claude Code run:"
		}
		printSteps(os.Stdout, intro, petSteps)
	}
	if len(paneSteps) > 0 {
		intro := "To finish removing the session report pane, in Claude Code run:"
		if len(petSteps) == 0 && len(errors) == 0 {
			intro = "Integrations uninstalled. " + intro
		}
		printSteps(os.Stdout, intro, paneSteps)
	}

	if len(errors) > 0 {
		return fmt.Errorf("some uninstalls failed: %s", strings.Join(errors, "; "))
	}

	if len(petSteps) > 0 || len(paneSteps) > 0 {
		return nil
	}
	fmt.Println(ui.PassStyle.Render("✓") + " All integrations uninstalled")
	return nil
}

// checkAntigravityRemovable checks whether Antigravity hooks are installed or
// partially present at the given scope. If the hooks.json file does not exist
// on disk it returns (false, nil) even if the adapter binary is unavailable;
// otherwise adapter lookup or JSON parse errors are returned so uninstall --all
// never misreports an unreadable/uninspectable hooks file as absent.
func checkAntigravityRemovable(gitRoot string, user bool) (bool, error) {
	var hooksPath string
	if user {
		home, err := os.UserHomeDir()
		if err != nil {
			return false, fmt.Errorf("resolve home directory: %w", err)
		}
		hooksPath = filepath.Join(home, ".gemini", "config", "hooks.json")
	} else {
		if gitRoot == "" {
			return false, nil
		}
		hooksPath = filepath.Join(gitRoot, ".agents", "hooks.json")
	}
	if _, err := os.Lstat(hooksPath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	res, err := externalAdapterHookStatusWithErr("antigravity", user)
	if err != nil {
		return false, err
	}
	return res != nil && (res.Installed || res.HasOwnedHooks), nil
}

// installAdapterInventory adds one selected adapter's native skill and rule
// targets to the repository's shared desired state, then reconciles both in one
// atomic Plan/Apply operation.
func installAdapterInventory(gitRoot, adapterName string) error {
	if gitRoot == "" {
		return fmt.Errorf("not in a git repository")
	}
	ea, err := resolveExternalAdapter(adapterName)
	if err != nil {
		return err
	}
	targets, err := skillTargetsForAdapters(gitRoot, []*adapters.ExternalAdapter{ea})
	if err != nil {
		return err
	}
	info := ea.Info()
	if (info == nil || len(info.RuleTargets) == 0) && ea.HasCapability(adapterprotocol.CapRulesInstaller) {
		// One-release compatibility for third-party protocol-v1 adapters,
		// matching the same branch in init.go. Scheduled removal in ox 0.18.0
		// — see the deprecation note on adapterprotocol.CapRulesInstaller.
		result, installErr := ea.InstallRules(gitRoot, version.Version)
		if installErr != nil {
			return installErr
		}
		if result.Installed && len(result.FilesWritten) > 0 {
			fmt.Printf("%s %s rules installed (%s)\n",
				ui.PassStyle.Render("✓"), ea.Name(), strings.Join(result.FilesWritten, ", "))
		}
	}
	if len(targets) == 0 {
		return nil
	}
	plan, err := reconcileSelectedSkills(gitRoot, targets)
	if err != nil {
		return err
	}
	if len(plan.Conflicts) > 0 {
		return fmt.Errorf("reconciled with %d preserved conflict(s)", len(plan.Conflicts))
	}
	if written := plan.WrittenPaths(); len(written) > 0 {
		fmt.Printf("%s %s assets installed (%s)\n",
			ui.PassStyle.Render("✓"), ea.Name(), strings.Join(written, ", "))
	}
	return nil
}

func init() {
	// install flags
	integrateInstallCmd.Flags().BoolVar(&integrateUserFlag, "user", false, "install to user-level config for all projects")

	// MVP: Hide non-Claude-Code integrations - they still work but aren't shown in help
	integrateInstallCmd.Flags().BoolVar(&integrateOpenCodeFlag, "opencode", false, "install OpenCode plugin instead of Claude Code hooks")
	integrateInstallCmd.Flags().BoolVar(&integrateGeminiFlag, "gemini", false, "install Gemini CLI hooks instead of Claude Code hooks")
	integrateInstallCmd.Flags().BoolVar(&integrateCodexFlag, "codex", false, "install Codex CLI hooks instead of Claude Code hooks")
	integrateInstallCmd.Flags().BoolVar(&integrateAmpFlag, "amp", false, "install Amp CLI integration (AGENTS.md marker)")
	_ = integrateInstallCmd.Flags().MarkHidden("opencode")
	_ = integrateInstallCmd.Flags().MarkHidden("gemini")
	_ = integrateInstallCmd.Flags().MarkHidden("codex")
	_ = integrateInstallCmd.Flags().MarkHidden("amp")
	integrateInstallCmd.Flags().BoolVar(&integratePiFlag, "pi", false, "install Pi integration (AGENTS.md marker)")
	_ = integrateInstallCmd.Flags().MarkHidden("pi")
	integrateInstallCmd.Flags().BoolVar(&integrateOMPFlag, "omp", false, "install OMP integration (.omp/AGENTS.md marker)")
	_ = integrateInstallCmd.Flags().MarkHidden("omp")
	integrateInstallCmd.Flags().BoolVar(&integrateDroidFlag, "droid", false, "install Factory Droid hooks instead of Claude Code hooks")
	_ = integrateInstallCmd.Flags().MarkHidden("droid")
	integrateInstallCmd.Flags().BoolVar(&integrateCursorFlag, "cursor", false, "install Cursor Agents Window hooks instead of Claude Code hooks")
	integrateInstallCmd.Flags().BoolVar(&integrateAntigravityFlag, "antigravity", false, "install Antigravity (agy) hooks instead of Claude Code hooks")

	// uninstall flags
	integrateUninstallCmd.Flags().BoolVar(&integrateUserFlag, "user", false, "uninstall from user-level config")
	integrateUninstallCmd.Flags().BoolVar(&integrateOpenCodeFlag, "opencode", false, "uninstall OpenCode plugin instead of Claude Code hooks")
	integrateUninstallCmd.Flags().BoolVar(&integrateGeminiFlag, "gemini", false, "uninstall Gemini CLI hooks instead of Claude Code hooks")
	integrateUninstallCmd.Flags().BoolVar(&integrateCodexFlag, "codex", false, "uninstall Codex CLI hooks instead of Claude Code hooks")
	integrateUninstallCmd.Flags().BoolVar(&integrateAmpFlag, "amp", false, "uninstall Amp CLI integration (AGENTS.md marker)")
	integrateUninstallCmd.Flags().BoolVar(&integrateAllFlag, "all", false, "uninstall from all AI agents")
	integrateUninstallCmd.Flags().BoolVar(&integrateForceFlag, "force", false, "skip confirmation prompts - use with --all")
	_ = integrateUninstallCmd.Flags().MarkHidden("opencode")
	_ = integrateUninstallCmd.Flags().MarkHidden("gemini")
	_ = integrateUninstallCmd.Flags().MarkHidden("codex")
	_ = integrateUninstallCmd.Flags().MarkHidden("amp")
	integrateUninstallCmd.Flags().BoolVar(&integratePiFlag, "pi", false, "uninstall Pi integration (AGENTS.md marker)")
	_ = integrateUninstallCmd.Flags().MarkHidden("pi")
	integrateUninstallCmd.Flags().BoolVar(&integrateOMPFlag, "omp", false, "uninstall OMP integration (.omp/AGENTS.md marker)")
	_ = integrateUninstallCmd.Flags().MarkHidden("omp")
	integrateUninstallCmd.Flags().BoolVar(&integrateDroidFlag, "droid", false, "uninstall Factory Droid hooks instead of Claude Code hooks")
	_ = integrateUninstallCmd.Flags().MarkHidden("droid")
	integrateUninstallCmd.Flags().BoolVar(&integrateCursorFlag, "cursor", false, "uninstall Cursor Agents Window hooks instead of Claude Code hooks")
	integrateUninstallCmd.Flags().BoolVar(&integrateAntigravityFlag, "antigravity", false, "uninstall Antigravity (agy) hooks instead of Claude Code hooks")
	_ = integrateUninstallCmd.Flags().MarkHidden("all")
	_ = integrateUninstallCmd.Flags().MarkHidden("force")

	integrateCmd.AddCommand(integrateInstallCmd)
	integrateCmd.AddCommand(integrateUninstallCmd)
	integrateCmd.AddCommand(integrateListCmd)

	integrateCmd.GroupID = "agent-interface"
	rootCmd.AddCommand(integrateCmd)
}

// petPresent reports whether the Oxy mod folder exists.
func petPresent(dir string) (bool, error) { return modPresent(dir) }

// usagePanePresent reports whether a session report pane mod folder exists.
func usagePanePresent(dir string) (bool, error) { return modPresent(dir) }

// modPresent reports whether a Claude Code mod folder exists. Only "not
// there" means absent: a folder ox cannot inspect is an error, so bulk
// uninstall never reports success over a mod it could not see.
func modPresent(dir string) (bool, error) {
	if err := claudemod.RecoverSwap(dir); err != nil {
		return false, err
	}
	return dirPresent(dir)
}

// codexPetPresent reports whether Oxy's Codex pet folder exists, or a
// complete copy an interrupted refresh left beside it. Like petPresent, only
// "not there" means absent.
func codexPetPresent(dir string) (bool, error) {
	if present, err := dirPresent(dir); present || err != nil {
		return present, err
	}
	if _, err := pet.CodexWrittenVersion(dir + ".old"); err == nil {
		return true, nil
	}
	return false, nil
}

func dirPresent(dir string) (bool, error) {
	_, err := os.Stat(dir)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/prime"
	"github.com/sageox/ox/internal/session/antigravitypaths"
	"github.com/sageox/ox/internal/session/codexpaths"
)

// Agent represents an AI coding agent with hooks capability
type Agent interface {
	// Name returns the agent display name
	Name() string

	// Install installs ox prime hooks. If user is true, installs to user-level config.
	Install(user bool) error

	// Uninstall removes ox prime hooks. If user is true, removes from user-level config.
	Uninstall(user bool) error

	// HasHooks checks if ox prime hooks are installed
	HasHooks(user bool) bool

	// List returns installation status for display
	List() map[string]bool

	// Detect returns true if this agent is installed/configured on the system
	// (either project config exists OR CLI is in PATH)
	Detect() bool

	// DetectProject returns true only if project has this agent's config directory
	// Used to determine if hooks should be required vs suggested
	DetectProject() bool

	// DetectCLI returns true if the agent's CLI is installed (in PATH)
	DetectCLI() bool

	// SupportsHooks returns true if this agent supports native hook installation
	SupportsHooks() bool
}

// ClaudeAgent implements Agent interface for Claude Code
type ClaudeAgent struct{}

func (a *ClaudeAgent) Name() string {
	return "Claude"
}

func (a *ClaudeAgent) Install(user bool) error {
	if user {
		return updateUserAgentsMD()
	}
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return fmt.Errorf("not in a git repository")
	}
	return InstallProjectClaudeHooks(gitRoot)
}

func (a *ClaudeAgent) Uninstall(user bool) error {
	// claude doesn't differentiate user flag for uninstall in current implementation
	return uninstallClaudeHooks()
}

func (a *ClaudeAgent) HasHooks(user bool) bool {
	if user {
		return hasUserLevelOxPrime()
	}
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return false
	}
	return HasProjectClaudeHooks(gitRoot)
}

func (a *ClaudeAgent) List() map[string]bool {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		// fall back to user-level if not in a git repo
		status, err := listClaudeHooks()
		if err != nil {
			return make(map[string]bool)
		}
		return status
	}
	return listProjectClaudeHooks(gitRoot)
}

func (a *ClaudeAgent) Detect() bool {
	return a.DetectProject() || a.DetectCLI()
}

func (a *ClaudeAgent) DetectProject() bool {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return false
	}
	// check for .claude directory in project
	if _, err := os.Stat(filepath.Join(gitRoot, ".claude")); err == nil {
		return true
	}
	// also check for CLAUDE.md at project root
	if _, err := os.Stat(filepath.Join(gitRoot, "CLAUDE.md")); err == nil {
		return true
	}
	return false
}

func (a *ClaudeAgent) DetectCLI() bool {
	// claude is special - also check user-level config since most users have it
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(homeDir, ".claude")); err == nil {
		return true
	}
	return false
}

func (a *ClaudeAgent) SupportsHooks() bool {
	return true
}

// OpenCodeAgent implements Agent interface for OpenCode
type OpenCodeAgent struct{}

func (o *OpenCodeAgent) Name() string {
	return "OpenCode"
}

func (o *OpenCodeAgent) Install(user bool) error {
	return installOpenCodeHooks(user)
}

func (o *OpenCodeAgent) Uninstall(user bool) error {
	return uninstallOpenCodeHooks(user)
}

func (o *OpenCodeAgent) HasHooks(user bool) bool {
	return hasOpenCodeHooks(user)
}

func (o *OpenCodeAgent) List() map[string]bool {
	return listOpenCodeHooks()
}

func (o *OpenCodeAgent) Detect() bool {
	return o.DetectProject() || o.DetectCLI()
}

func (o *OpenCodeAgent) DetectProject() bool {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return false
	}
	projectDir := filepath.Join(gitRoot, ".opencode")
	_, err := os.Stat(projectDir)
	return err == nil
}

func (o *OpenCodeAgent) DetectCLI() bool {
	_, err := exec.LookPath("opencode")
	return err == nil
}

func (o *OpenCodeAgent) SupportsHooks() bool {
	return true
}

// GeminiAgent implements Agent interface for Gemini CLI
type GeminiAgent struct{}

func (g *GeminiAgent) Name() string {
	return "Gemini"
}

func (g *GeminiAgent) Install(user bool) error {
	return installGeminiHooks(user)
}

func (g *GeminiAgent) Uninstall(user bool) error {
	return uninstallGeminiHooks(user)
}

func (g *GeminiAgent) HasHooks(user bool) bool {
	return hasGeminiHooks(user)
}

func (g *GeminiAgent) List() map[string]bool {
	return listGeminiHooks()
}

func (g *GeminiAgent) Detect() bool {
	return g.DetectProject() || g.DetectCLI()
}

func (g *GeminiAgent) DetectProject() bool {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return false
	}
	projectDir := filepath.Join(gitRoot, ".gemini")
	_, err := os.Stat(projectDir)
	return err == nil
}

func (g *GeminiAgent) DetectCLI() bool {
	_, err := exec.LookPath("gemini")
	return err == nil
}

func (g *GeminiAgent) SupportsHooks() bool {
	return true
}

// CodexAgent implements Agent interface for OpenAI Codex CLI
type CodexAgent struct{}

func (c *CodexAgent) Name() string {
	return "Codex"
}

func (c *CodexAgent) Install(user bool) error {
	return installCodexHooks(user)
}

func (c *CodexAgent) Uninstall(user bool) error {
	return uninstallCodexHooks(user)
}

func (c *CodexAgent) HasHooks(user bool) bool {
	return hasCodexHooks(user)
}

func (c *CodexAgent) List() map[string]bool {
	return listCodexHooks()
}

func (c *CodexAgent) Detect() bool {
	return c.DetectProject() || c.DetectCLI()
}

func (c *CodexAgent) DetectProject() bool {
	present, _ := codexpaths.HasProjectLayer(findGitRoot())
	return present
}

func (c *CodexAgent) DetectCLI() bool {
	_, err := exec.LookPath("codex")
	return err == nil
}

func (c *CodexAgent) SupportsHooks() bool {
	return true
}

// AmpAgent implements Agent interface for Amp CLI (Sourcegraph)
type AmpAgent struct{}

func (a *AmpAgent) Name() string {
	return "Amp"
}

func (a *AmpAgent) Install(user bool) error {
	return installAmpHooks(user)
}

func (a *AmpAgent) Uninstall(user bool) error {
	return uninstallAmpHooks(user)
}

func (a *AmpAgent) HasHooks(user bool) bool {
	return hasAmpHooks(user)
}

func (a *AmpAgent) List() map[string]bool {
	return listAmpHooks()
}

func (a *AmpAgent) Detect() bool {
	return a.DetectProject() || a.DetectCLI()
}

func (a *AmpAgent) DetectProject() bool {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return false
	}
	projectDir := filepath.Join(gitRoot, ".amp")
	if _, err := os.Stat(projectDir); err == nil {
		return true
	}
	// also detect if AGENTS.md already has our marker
	return hasAmpHooks(false)
}

func (a *AmpAgent) DetectCLI() bool {
	_, err := exec.LookPath("amp")
	return err == nil
}

func (a *AmpAgent) SupportsHooks() bool {
	return true
}

// PiAgent implements Agent interface for Pi (https://shittycodingagent.ai/)
type PiAgent struct{}

func (p *PiAgent) Name() string {
	return "Pi"
}

func (p *PiAgent) Install(user bool) error {
	return installPiHooks(user)
}

func (p *PiAgent) Uninstall(user bool) error {
	return uninstallPiHooks(user)
}

func (p *PiAgent) HasHooks(user bool) bool {
	return hasPiHooks(user)
}

func (p *PiAgent) List() map[string]bool {
	return listPiHooks()
}

func (p *PiAgent) Detect() bool {
	return p.DetectProject() || p.DetectCLI()
}

func (p *PiAgent) DetectProject() bool {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return false
	}
	projectDir := filepath.Join(gitRoot, ".pi")
	if _, err := os.Stat(projectDir); err == nil {
		return true
	}
	// also detect if AGENTS.md already has our marker
	return hasPiHooks(false)
}

func (p *PiAgent) DetectCLI() bool {
	_, err := exec.LookPath("pi")
	return err == nil
}

func (p *PiAgent) SupportsHooks() bool {
	return false
}

// OMPAgent implements Agent for Oh My Pi. OMP has no lifecycle hooks, so
// session recording tails its native JSONL transcript through ox-adapter-omp.
type OMPAgent struct{}

func (a *OMPAgent) Name() string {
	return "OMP"
}

func (a *OMPAgent) Install(user bool) error {
	return installExternalAdapterHooks("omp", user)
}

func (a *OMPAgent) Uninstall(user bool) error {
	return uninstallExternalAdapterHooks("omp", user)
}

func (a *OMPAgent) HasHooks(user bool) bool {
	return checkExternalAdapterHooks("omp", user)
}

func (a *OMPAgent) List() map[string]bool {
	return map[string]bool{
		"Project": a.HasHooks(false),
		"User":    false,
	}
}

func (a *OMPAgent) Detect() bool {
	return a.DetectProject() || a.DetectCLI()
}

func (a *OMPAgent) DetectProject() bool {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return false
	}
	if info, err := os.Stat(filepath.Join(gitRoot, ".omp")); err == nil && info.IsDir() {
		return true
	}
	return a.HasHooks(false)
}

func (a *OMPAgent) DetectCLI() bool {
	_, err := exec.LookPath("omp")
	return err == nil
}

func (a *OMPAgent) SupportsHooks() bool {
	return false
}

// AntigravityAgent implements Agent interface for Antigravity (agy / Conductor ACP).
type AntigravityAgent struct{}

func (a *AntigravityAgent) Name() string {
	return "Antigravity"
}

func (a *AntigravityAgent) Install(user bool) error {
	return installAntigravityHooks(user)
}

func (a *AntigravityAgent) Uninstall(user bool) error {
	return uninstallAntigravityHooks(user)
}

func (a *AntigravityAgent) HasHooks(user bool) bool {
	return hasAntigravityHooks(user)
}

func (a *AntigravityAgent) List() map[string]bool {
	return listAntigravityHooks()
}

func (a *AntigravityAgent) Detect() bool {
	return a.DetectProject() || a.DetectCLI()
}

func (a *AntigravityAgent) DetectProject() bool {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(gitRoot, ".agents", "hooks.json")); err == nil {
		return true
	}
	return a.HasHooks(false)
}

func (a *AntigravityAgent) DetectCLI() bool {
	if prime.HasAntigravityRuntime(agentx.NewSystemEnvironment()) {
		return true
	}
	for _, bin := range []string{"agy", "antigravity"} {
		if _, err := exec.LookPath(bin); err == nil {
			return true
		}
	}
	home, err := os.UserHomeDir()
	if err != nil && os.Getenv("ANTIGRAVITY_APP_DATA_DIR") == "" {
		return false
	}
	for _, dir := range antigravitypaths.AppDataDirs(home) {
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			return true
		}
	}
	return false
}

func (a *AntigravityAgent) SupportsHooks() bool {
	return true
}

// AgentRegistry holds all registered agents
var AgentRegistry = []Agent{
	&ClaudeAgent{},
	&OpenCodeAgent{},
	&GeminiAgent{},
	&CodexAgent{},
	&AmpAgent{},
	&PiAgent{},
	&OMPAgent{},
	&AntigravityAgent{},
}

// GetAgent returns the agent by name (case-insensitive)
func GetAgent(name string) Agent {
	for _, agent := range AgentRegistry {
		if strings.EqualFold(agent.Name(), name) {
			return agent
		}
	}
	return nil
}

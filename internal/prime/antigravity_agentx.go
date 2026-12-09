package prime

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/sageox/agentx"
)

// AgentTypeAntigravity is the canonical agent type slug for Antigravity (agy).
// Registered into agentx.DefaultRegistry at init time when upstream agentx does
// not yet provide a built-in Antigravity definition.
const AgentTypeAntigravity agentx.AgentType = "antigravity"

func init() {
	if _, exists := agentx.DefaultRegistry.Get(AgentTypeAntigravity); !exists {
		_ = agentx.DefaultRegistry.Register(&antigravityAgent{})
	}
}

// antigravityAgent integrates Antigravity (agy / Conductor ACP) with agentx's
// detection, session-ID, and lifecycle-phase registries.
//
// Deliberately does NOT implement agentx.RuntimeDetector: per agentx's 5-phase
// detector contract, agents without RuntimeDetector run in Phase 3 (after
// explicit AGENT_ENV overrides in Phase 2, and ahead of venue signals and
// filesystem folder hints like .codex/ in Phases 4-5). Detect checks ONLY
// Antigravity's own process markers (ANTIGRAVITY_AGENT,
// ANTIGRAVITY_CONVERSATION_ID) — never folders or PATH.
type antigravityAgent struct{}

var (
	_ agentx.Agent                = (*antigravityAgent)(nil)
	_ agentx.LifecycleEventMapper = (*antigravityAgent)(nil)
)

func (a *antigravityAgent) Type() agentx.AgentType { return AgentTypeAntigravity }
func (a *antigravityAgent) Name() string           { return "Antigravity" }
func (a *antigravityAgent) URL() string            { return "https://antigravity.google" }
func (a *antigravityAgent) Role() agentx.AgentRole { return agentx.RoleAgent }

func (a *antigravityAgent) Detect(_ context.Context, env agentx.Environment) (bool, error) {
	if env == nil {
		return false, nil
	}
	if env.GetEnv("ANTIGRAVITY_AGENT") != "" || env.GetEnv("ANTIGRAVITY_CONVERSATION_ID") != "" {
		return true, nil
	}
	switch strings.ToLower(strings.TrimSpace(env.GetEnv("AGENT_ENV"))) {
	case "antigravity", "agy", "antigravity-cli":
		return true, nil
	}
	return false, nil
}

func (a *antigravityAgent) IsInstalled(_ context.Context, env agentx.Environment) (bool, error) {
	if env == nil {
		return false, nil
	}
	for _, bin := range []string{"agy", "antigravity"} {
		if _, err := env.LookPath(bin); err == nil {
			return true, nil
		}
	}
	if override := strings.TrimSpace(env.GetEnv("ANTIGRAVITY_APP_DATA_DIR")); override != "" && env.IsDir(override) {
		return true, nil
	}
	home, err := env.HomeDir()
	if err != nil || home == "" {
		return false, nil
	}
	for _, rel := range []string{"antigravity-cli", "antigravity", "antigravity-ide"} {
		if env.IsDir(filepath.Join(home, ".gemini", rel)) {
			return true, nil
		}
	}
	return false, nil
}

func (a *antigravityAgent) DetectVersion(_ context.Context, env agentx.Environment) string {
	if env == nil {
		return ""
	}
	return strings.TrimSpace(env.GetEnv("ANTIGRAVITY_LS_VERSION"))
}

func (a *antigravityAgent) UserConfigPath(env agentx.Environment) (string, error) {
	home, err := env.HomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "config"), nil
}

func (a *antigravityAgent) ProjectConfigPath() string { return ".agents" }
func (a *antigravityAgent) ContextFiles() []string    { return []string{"GEMINI.md", "AGENTS.md"} }
func (a *antigravityAgent) SupportsXDGConfig() bool   { return false }

func (a *antigravityAgent) Capabilities() agentx.Capabilities {
	return agentx.Capabilities{
		Hooks:          true,
		MCPServers:     true,
		SystemPrompt:   true,
		ProjectContext: true,
		Rules:          true,
	}
}

func (a *antigravityAgent) HookManager() agentx.HookManager       { return nil }
func (a *antigravityAgent) CommandManager() agentx.CommandManager { return nil }
func (a *antigravityAgent) RulesManager() agentx.RulesManager     { return nil }

func (a *antigravityAgent) SupportsSession() bool { return true }

func (a *antigravityAgent) SessionID(env agentx.Environment) string {
	if env == nil {
		return ""
	}
	return strings.TrimSpace(env.GetEnv("ANTIGRAVITY_CONVERSATION_ID"))
}

func (a *antigravityAgent) EventPhases() agentx.EventPhaseMap {
	return agentx.EventPhaseMap{
		"SessionStart":  agentx.PhaseStart,
		"PreInvocation": agentx.PhasePrompt,
		"PostToolUse":   agentx.PhaseAfterTool,
		"Stop":          agentx.PhaseStop,
	}
}

func (a *antigravityAgent) AgentENVAliases() []string {
	return []string{"antigravity", "agy", "antigravity-cli"}
}

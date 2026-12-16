package prime

import (
	"context"
	"testing"

	"github.com/sageox/agentx"
	_ "github.com/sageox/agentx/setup"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAntigravityRegisteredInAgentx(t *testing.T) {
	a, ok := agentx.DefaultRegistry.Get(AgentTypeAntigravity)
	require.True(t, ok, "antigravity must be registered in agentx.DefaultRegistry")
	assert.Equal(t, "Antigravity", a.Name())
	assert.True(t, a.SupportsSession())
	assert.True(t, IsAgentSupported("antigravity"))
	assert.True(t, IsAgentSupported("agy"))
	assert.Equal(t, "antigravity", CanonicalAgentType("agy"))
	assert.Equal(t, "antigravity", CanonicalAgentType("Antigravity"))
	assert.Equal(t, TierSilver, ClassifyAgentTier("antigravity"))
}

func TestAntigravityDetectionPrecedence(t *testing.T) {
	ctx := context.Background()

	t.Run("beats checked-in .codex directory hint", func(t *testing.T) {
		env := agentx.NewMockEnvironment(map[string]string{
			"ANTIGRAVITY_AGENT":           "1",
			"ANTIGRAVITY_CONVERSATION_ID": "7d6839f2-51fc-40e4-b601-2eeb61a65364",
			"ANTIGRAVITY_LS_VERSION":      "cli-1.5.22",
		})
		env.ExistingDirs = map[string]bool{".codex": true}

		agent, err := agentx.NewDetectorWithEnv(env).Detect(ctx)
		require.NoError(t, err)
		require.NotNil(t, agent)
		assert.Equal(t, AgentTypeAntigravity, agent.Type())
		assert.Equal(t, "7d6839f2-51fc-40e4-b601-2eeb61a65364", agent.SessionID(env))
		assert.Equal(t, "cli-1.5.22", agent.DetectVersion(ctx, env))
	})

	t.Run("explicit AGENT_ENV=codex still overrides", func(t *testing.T) {
		env := agentx.NewMockEnvironment(map[string]string{
			"AGENT_ENV":         "codex",
			"ANTIGRAVITY_AGENT": "1",
		})
		agent, err := agentx.NewDetectorWithEnv(env).Detect(ctx)
		require.NoError(t, err)
		require.NotNil(t, agent)
		assert.Equal(t, agentx.AgentTypeCodex, agent.Type())
	})

	t.Run("explicit AGENT_ENV=agy detects antigravity", func(t *testing.T) {
		env := agentx.NewMockEnvironment(map[string]string{
			"AGENT_ENV": "agy",
		})
		agent, err := agentx.NewDetectorWithEnv(env).Detect(ctx)
		require.NoError(t, err)
		require.NotNil(t, agent)
		assert.Equal(t, AgentTypeAntigravity, agent.Type())
	})

	t.Run("does not false-trigger on folder alone", func(t *testing.T) {
		env := agentx.NewMockEnvironment(map[string]string{})
		env.ExistingDirs = map[string]bool{".agents": true}
		agent, err := agentx.NewDetectorWithEnv(env).Detect(ctx)
		require.NoError(t, err)
		if agent != nil {
			assert.NotEqual(t, AgentTypeAntigravity, agent.Type())
		}
	})
}

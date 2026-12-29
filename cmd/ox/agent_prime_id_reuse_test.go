package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- A. Agent ID reuse from SAGEOX_AGENT_ID env ---

// TestPrimeReusesAgentID_FromEnvWithActiveRecording verifies that when
// SAGEOX_AGENT_ID is set and points to an active recording, prime reuses it
// instead of generating a new ID.
// Failure prevented: /clear orphans the active session by generating a new agent ID.
func TestPrimeReusesAgentID_FromEnvWithActiveRecording(t *testing.T) {
	projectRoot, repoID := setupTestProject(t)

	agentID := "OxReuse1"
	createActiveRecording(t, projectRoot, repoID, agentID)

	states, err := session.LoadAllRecordingStates(projectRoot)
	require.NoError(t, err)

	resolved := resolveAgentIDFromStates(states, agentID)
	assert.Equal(t, agentID, resolved, "prime should reuse agent ID from SAGEOX_AGENT_ID when recording is active")
}

// TestPrimeIgnoresEnv_WhenRecordingDead verifies that a stale SAGEOX_AGENT_ID
// (pointing to a recording with a dead PID) is not reused.
// Failure prevented: reusing a dead agent's ID creates a zombie session.
func TestPrimeIgnoresEnv_WhenRecordingDead(t *testing.T) {
	projectRoot, repoID := setupTestProject(t)

	agentID := "OxDead1"
	createDeadRecording(t, projectRoot, repoID, agentID)

	states, err := session.LoadAllRecordingStates(projectRoot)
	require.NoError(t, err)

	resolved := resolveAgentIDFromStates(states, agentID)
	assert.Empty(t, resolved, "prime should not reuse agent ID when recording's process is dead")
}

// --- B. Sole active recording fallback ---

// TestPrimeNoFallback_SoleActiveRecording verifies that a single alive
// recording is NOT auto-adopted when no env ID and no PID match.
// Failure prevented: a concurrent Claude Code session in a sibling worktree
// silently inheriting another session's agent_id (#528).
func TestPrimeNoFallback_SoleActiveRecording(t *testing.T) {
	projectRoot, repoID := setupTestProject(t)
	createActiveRecording(t, projectRoot, repoID, "OxSole1")

	states, err := session.LoadAllRecordingStates(projectRoot)
	require.NoError(t, err)

	resolved := resolveAgentIDFromStates(states, "")
	assert.Empty(t, resolved, "sole active recording must not be auto-adopted without correlation (#528)")
}

// TestPrimeNoFallback_MultipleActiveRecordings verifies that when multiple
// active recordings exist, prime does not pick one arbitrarily.
// Failure prevented: multi-agent repos would get cross-wired sessions.
func TestPrimeNoFallback_MultipleActiveRecordings(t *testing.T) {
	projectRoot, repoID := setupTestProject(t)

	createActiveRecording(t, projectRoot, repoID, "OxMulti1")
	createActiveRecording(t, projectRoot, repoID, "OxMulti2")

	states, err := session.LoadAllRecordingStates(projectRoot)
	require.NoError(t, err)

	resolved := resolveAgentIDFromStates(states, "")
	assert.Empty(t, resolved, "multiple active recordings should not trigger sole-recording fallback")
}

// TestResolve_EnvMismatch_DoesNotFallThrough verifies that a non-matching
// envID does not silently fall through to a sole alive recording.
// Failure prevented: a stale SAGEOX_AGENT_ID from a different agent process
// silently coercing to whatever sole recording happens to be alive (#528).
func TestResolve_EnvMismatch_DoesNotFallThrough(t *testing.T) {
	projectRoot, repoID := setupTestProject(t)
	createActiveRecording(t, projectRoot, repoID, "OxLive1")

	states, err := session.LoadAllRecordingStates(projectRoot)
	require.NoError(t, err)

	resolved := resolveAgentIDFromStates(states, "OxStaleEnv")
	assert.Empty(t, resolved, "non-matching env ID must not fall through to sole-active (#528)")
}

// TestHasAliveRecordingForID_StaleEnvNotTreatedAsAliveParent guards the
// parent-agent gating at runAgentPrime's SAGEOX_AGENT_ID check: without this
// helper returning false for a stale env, a new top-level session would be
// recorded as a child of a dead agent.
// Failure prevented: stale SAGEOX_AGENT_ID cross-linking an unrelated new
// session to a dead orchestrator (#528 CodeRabbit follow-up).
func TestHasAliveRecordingForID_StaleEnvNotTreatedAsAliveParent(t *testing.T) {
	projectRoot, repoID := setupTestProject(t)
	createActiveRecording(t, projectRoot, repoID, "OxLive1")

	states, err := session.LoadAllRecordingStates(projectRoot)
	require.NoError(t, err)

	assert.True(t, hasAliveRecordingForID(states, "OxLive1"),
		"live recording must be recognized")
	assert.False(t, hasAliveRecordingForID(states, "OxStaleEnv"),
		"stale env value must not be reported as an alive parent")
	assert.False(t, hasAliveRecordingForID(states, ""),
		"empty id must never match")
}

// TestHasAliveRecordingForID_DeadParentRejected verifies that a recording
// whose parent process has exited is not treated as an alive parent.
func TestHasAliveRecordingForID_DeadParentRejected(t *testing.T) {
	projectRoot, repoID := setupTestProject(t)
	createDeadRecording(t, projectRoot, repoID, "OxDead1")

	states, err := session.LoadAllRecordingStates(projectRoot)
	require.NoError(t, err)

	assert.False(t, hasAliveRecordingForID(states, "OxDead1"),
		"recording with dead PID past grace period must not count as alive")
}

// --- C. Session stop on /clear ---

// TestStopSessionForClear_SetsStoppedAtAndClears verifies that stopSessionForClear
// marks the recording as stopped and clears the state so prime can start fresh.
// Failure prevented: /clear continues appending to old session instead of starting new one.
func TestStopSessionForClear_SetsStoppedAtAndClears(t *testing.T) {
	projectRoot, repoID := setupEndHookProject(t)

	agentID := "OxClear1"
	createActiveRecording(t, projectRoot, repoID, agentID)

	// verify recording exists before clear
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, state, "recording should exist before clear")

	ctx := &HookContext{
		Phase:       phaseStart,
		AgentType:   "claude-code",
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}
	stopSessionForClear(ctx, agentID)

	// verify recording is gone
	state, err = session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	assert.Nil(t, state, "recording state should be cleared after stopSessionForClear")
}

// --- D. Hook passes agent ID to prime subprocess ---

// TestRunPrimeForHook_PassesAgentIDInEnv verifies that runPrimeForHook builds
// the subprocess environment with SAGEOX_AGENT_ID when an agent ID is known.
// Failure prevented: prime subprocess generates new ID even though hook knows the correct one.
func TestRunPrimeForHook_PassesAgentIDInEnv(t *testing.T) {
	// test the env construction logic directly since running the full subprocess
	// requires a real ox binary
	agentID := "OxHook1"
	env := buildPrimeEnv(agentID)

	found := false
	for _, e := range env {
		if e == "SAGEOX_AGENT_ID=OxHook1" {
			found = true
			break
		}
	}
	assert.True(t, found, "SAGEOX_AGENT_ID should be in subprocess environment")
}

// TestRunPrimeForHook_NoAgentID_SkipsEnv verifies that when no agent ID is known,
// SAGEOX_AGENT_ID is not added to the subprocess environment.
func TestRunPrimeForHook_NoAgentID_SkipsEnv(t *testing.T) {
	// unset any existing SAGEOX_AGENT_ID
	t.Setenv("SAGEOX_AGENT_ID", "")

	env := buildPrimeEnv("")

	for _, e := range env {
		if e == "SAGEOX_AGENT_ID=" {
			// empty value from Setenv, that's fine
			continue
		}
		assert.NotContains(t, e, "SAGEOX_AGENT_ID=Ox",
			"SAGEOX_AGENT_ID should not be added with an Ox-prefixed value when agentID is empty")
	}
}

// --- helpers ---

func setupTestProject(t *testing.T) (string, string) {
	t.Helper()
	cacheDir := t.TempDir()
	projectRoot := t.TempDir()
	sanitizedName := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, t.Name())
	repoID := "test-repo-" + sanitizedName
	if len(repoID) > 128 {
		repoID = repoID[:128]
	}

	sageoxDir := filepath.Join(projectRoot, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755))
	configContent := `{"config_version":"2","repo_id":"` + repoID + `"}`
	require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, "config.json"), []byte(configContent), 0644))

	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", cacheDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)

	return projectRoot, repoID
}

func createActiveRecording(t *testing.T, projectRoot, repoID, agentID string) {
	t.Helper()
	createActiveRecordingWithPID(t, projectRoot, repoID, agentID, os.Getpid())
}

// createActiveRecordingWithPID creates an alive recording whose ParentPID is
// caller-chosen. Use os.Getpid() to simulate "this process owns the recording"
// or a non-ancestor PID (e.g. 1) to simulate a concurrent, unrelated session.
func createActiveRecordingWithPID(t *testing.T, projectRoot, repoID, agentID string, parentPID int) {
	t.Helper()
	sessionsBase := filepath.Join(session.GetContextPath(repoID), "sessions")
	sessionPath := filepath.Join(sessionsBase, "2026-04-01T10-00-user-"+agentID)

	state := &session.RecordingState{
		AgentID:     agentID,
		StartedAt:   time.Now().Add(-10 * time.Minute),
		AdapterName: "claude-code",
		SessionPath: sessionPath,
		OutputFile:  filepath.Join(sessionPath, "raw.jsonl"),
		ParentPID:   parentPID,
	}
	require.NoError(t, session.SaveRecordingState(projectRoot, state))
}

func createDeadRecording(t *testing.T, projectRoot, repoID, agentID string) {
	t.Helper()
	sessionsBase := filepath.Join(session.GetContextPath(repoID), "sessions")
	sessionPath := filepath.Join(sessionsBase, "2026-04-01T10-00-user-"+agentID)

	state := &session.RecordingState{
		AgentID:     agentID,
		StartedAt:   time.Now().Add(-15 * time.Minute), // past grace period
		AdapterName: "claude-code",
		SessionPath: sessionPath,
		OutputFile:  filepath.Join(sessionPath, "raw.jsonl"),
		ParentPID:   999999999, // dead PID
	}
	require.NoError(t, session.SaveRecordingState(projectRoot, state))
}

func createYoungDeadRecording(t *testing.T, projectRoot, repoID, agentID string) {
	t.Helper()
	sessionsBase := filepath.Join(session.GetContextPath(repoID), "sessions")
	sessionPath := filepath.Join(sessionsBase, "2026-04-01T10-00-user-"+agentID)

	state := &session.RecordingState{
		AgentID:     agentID,
		StartedAt:   time.Now().Add(-30 * time.Second), // within grace period
		AdapterName: "claude-code",
		SessionPath: sessionPath,
		OutputFile:  filepath.Join(sessionPath, "raw.jsonl"),
		ParentPID:   999999999, // dead PID
	}
	require.NoError(t, session.SaveRecordingState(projectRoot, state))
}

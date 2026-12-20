//go:build !short

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/proc"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func findModuleRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller failed")
	dir := filepath.Dir(thisFile)
	for {
		if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil &&
			strings.Contains(string(data), "github.com/sageox/ox") {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "could not find ox module root")
		dir = parent
	}
}

func TestResolvePhase(t *testing.T) {
	tests := []struct {
		name      string
		agentType string
		event     string
		want      string
	}{
		{"claude SessionStart", "claude-code", "SessionStart", phaseStart},
		{"claude SessionEnd", "claude-code", "SessionEnd", phaseEnd},
		{"claude PreToolUse", "claude-code", "PreToolUse", phaseBeforeTool},
		{"claude PostToolUse", "claude-code", "PostToolUse", phaseAfterTool},
		{"claude UserPromptSubmit", "claude-code", "UserPromptSubmit", phasePrompt},
		{"claude Stop", "claude-code", "Stop", phaseStop},
		{"claude PreCompact", "claude-code", "PreCompact", phaseCompact},
		{"claude unknown event", "claude-code", "SubagentStop", ""},
		{"claude alias resolves", "claudecode", "SessionStart", phaseStart},
		{"claude short alias resolves", "claude", "SessionStart", phaseStart},
		// every event cmd/ox-adapter-codex installs has an explicit local mapping
		{"codex SessionStart", "codex", "SessionStart", phaseStart},
		{"codex PreToolUse", "codex", "PreToolUse", phaseBeforeTool},
		{"codex PostToolUse", "codex", "PostToolUse", phaseAfterTool},
		{"codex UserPromptSubmit", "codex", "UserPromptSubmit", phasePrompt},
		{"codex Stop", "codex", "Stop", phaseStop},
		{"codex SessionEnd finalizes", "codex", "SessionEnd", phaseEnd},
		{"codex unknown event", "codex", "FooBar", ""},
		// agentx maps only Amp's tool events; the ox-bridge plugin's
		// SessionEnd comes from the local supplement (sageox/ox#1314)
		{"amp SessionEnd finalizes", "amp", "SessionEnd", phaseEnd},
		{"amp tool event still from agentx", "amp", "tool:post-execute", phaseAfterTool},
		{"amp unmapped event stays unmapped", "amp", "SessionStart", ""},
		{"unregistered agent falls back", "some-new-agent", "SessionStart", phaseStart},
		{"unregistered agent unknown event", "some-new-agent", "FooBar", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolvePhase(tt.agentType, tt.event)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestActivePhaseBehavior(t *testing.T) {
	// phases with behavior. phaseEnd was added when SessionEnd hook
	// auto-finalization was wired up — see cmd/ox/agent_hook.go:handleEnd
	// and the regression test TestPhaseEnd_HasActiveBehavior.
	assert.True(t, activePhaseBehavior[phaseStart])
	assert.True(t, activePhaseBehavior[phaseCompact])
	assert.True(t, activePhaseBehavior[phaseAfterTool])
	assert.True(t, activePhaseBehavior[phaseStop])
	assert.True(t, activePhaseBehavior[phasePrompt])
	assert.True(t, activePhaseBehavior[phaseEnd])

	// noop phases
	assert.False(t, activePhaseBehavior[phaseBeforeTool])
}

func TestDispatchPhase_NoopPhases(t *testing.T) {
	ctx := &HookContext{
		AgentType:   "claude-code",
		ProjectRoot: t.TempDir(),
	}

	// noop phases should return nil
	for _, phase := range []string{phaseBeforeTool} {
		ctx.Phase = phase
		err := dispatchPhase(ctx)
		assert.NoError(t, err, "phase %s should be noop", phase)
	}
}

func TestRunAgentHook_NoArgs(t *testing.T) {
	err := runAgentHook([]string{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "usage")
}

// --- P0 #1: handleAfterTool direct unit tests ---

func buildCodexCaptureAdapter(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short: builds and invokes the real Codex adapter")
	}
	adapterBin := filepath.Join(t.TempDir(), "ox-adapter-codex")
	build := exec.Command("go", "build", "-o", adapterBin, "./cmd/ox-adapter-codex")
	build.Dir = findModuleRoot(t)
	buildOutput, err := build.CombinedOutput()
	require.NoError(t, err, "%s", buildOutput)
	return adapterBin
}

// Hook discovery must capture its own native conversation, including files created before prime.
func TestHandleAfterTool_CodexDiscoveryUsesRecordingIdentity(t *testing.T) {
	adapterBin := buildCodexCaptureAdapter(t)

	for _, sourceState := range []string{"undiscovered", "missing", "truncated"} {
		for _, knownIdentity := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/native_id=%t", sourceState, knownIdentity), func(t *testing.T) {
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
				t.Setenv("OX_XDG_DISABLE", "")
				projectRoot, agentID, previousSource := setupHandleAfterToolTest(t)
				t.Chdir(projectRoot)
				adapter, err := adapters.NewExternalAdapter(adapterBin)
				require.NoError(t, err)
				adapters.Register(adapter)
				t.Cleanup(func() {
					adapters.Unregister("codex")
					_ = adapter.Close()
				})

				state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
				require.NoError(t, err)
				require.NotNil(t, state)
				nativeID := "019d2c0d-ac3c-7b72-bb1d-0f246ad1f0d0"
				now := time.Now()
				dateDir := filepath.Join(os.Getenv("HOME"), ".codex", "sessions", now.Format("2006"), now.Format("01"), now.Format("02"))
				require.NoError(t, os.MkdirAll(dateDir, 0o755))
				sourceFile := filepath.Join(dateDir, "requested.jsonl")
				content := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"cwd\":%q}}\n"+
					"{\"timestamp\":%q,\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"requested conversation\"}]}}\n",
					nativeID, projectRoot, state.StartedAt.Add(time.Second).Format(time.RFC3339Nano))
				require.NoError(t, os.WriteFile(sourceFile, []byte(content), 0o600))
				beforePrime := state.StartedAt.Add(-time.Minute)
				require.NoError(t, os.Chtimes(sourceFile, beforePrime, beforePrime))
				if knownIdentity {
					// A newer sibling makes ignoring the persisted identity capture the wrong source.
					sibling := strings.ReplaceAll(content, nativeID, "sibling-session")
					sibling = strings.ReplaceAll(sibling, "requested conversation", "sibling conversation")
					require.NoError(t, os.WriteFile(filepath.Join(dateDir, "sibling.jsonl"), []byte(sibling), 0o600))
				}
				if sourceState == "truncated" {
					// A stale Codex source still needs its repository-binding header.
					previousSource = filepath.Join(dateDir, "previous.jsonl")
					header := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":\"previous-thread\",\"cwd\":%q}}\n", projectRoot)
					require.NoError(t, os.WriteFile(previousSource, []byte(header), 0o600))
					require.NoError(t, os.Chtimes(previousSource, beforePrime.Add(-time.Minute), beforePrime.Add(-time.Minute)))
				}
				require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, agentID, func(s *session.RecordingState) {
					s.AdapterName = "codex"
					s.WorkspacePath = projectRoot
					if knownIdentity {
						s.AgentSessionID = nativeID
					}
					switch sourceState {
					case "undiscovered":
						s.SessionFile = ""
					case "missing":
						s.SessionFile = filepath.Join(dateDir, "missing.jsonl")
					case "truncated":
						s.SessionFile = previousSource
						s.SourceOffset = 1024
					}
				}))

				require.NoError(t, handleAfterTool(&HookContext{
					Phase: phaseAfterTool, AgentType: "codex", ProjectRoot: projectRoot,
					Marker: &SessionMarker{AgentID: agentID},
				}))
				captured, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
				require.NoError(t, err)
				require.NotNil(t, captured)
				assert.Equal(t, sourceFile, captured.SessionFile)
				assert.Equal(t, int64(len(content)), captured.SourceOffset)
				assert.Equal(t, 1, captured.EntryCount)
				raw, err := os.ReadFile(filepath.Join(captured.SessionPath, "raw.jsonl"))
				require.NoError(t, err)
				assert.Contains(t, string(raw), "requested conversation")
				assert.NotContains(t, string(raw), "sibling conversation")
			})
		}
	}
}

// Current hook input must override an older marker when selecting the native conversation.
func TestHookStart_UsesCurrentNativeSessionIdentity(t *testing.T) {
	adapterBin := buildCodexCaptureAdapter(t)
	const nativeID = "codex-test-session"
	for _, tt := range []struct {
		name     string
		markerID string
		input    *agentx.HookInput
	}{
		{name: "marker only", markerID: nativeID},
		{name: "empty input retains marker", markerID: nativeID, input: &agentx.HookInput{}},
		{name: "input overrides stale marker", markerID: "stale-native-session", input: &agentx.HookInput{SessionID: nativeID}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
			t.Setenv("OX_XDG_DISABLE", "")
			f := newDraftLedgerFixture(t)
			t.Chdir(f.projectRoot)
			defaultLedger, err := ledger.DefaultPath()
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Dir(defaultLedger), 0o755))
			runGit(t, f.projectRoot, "clone", "--quiet", f.barePath, defaultLedger)
			oldCfg := cfg
			cfg = &config.Config{}
			t.Cleanup(func() { cfg = oldCfg })
			oxConfigSetRepo(t, "session_recording", "auto")
			adapter, err := adapters.NewExternalAdapter(adapterBin)
			require.NoError(t, err)
			adapters.Register(adapter)
			t.Cleanup(func() {
				adapters.Unregister("codex")
				_ = adapter.Close()
			})
			source := writeCodexSessionFile(t, os.Getenv("HOME"), f.projectRoot)
			data, err := os.ReadFile(source)
			require.NoError(t, err)
			sibling := filepath.Join(filepath.Dir(source), "stale-session.jsonl")
			require.NoError(t, os.WriteFile(sibling, []byte(strings.ReplaceAll(string(data), nativeID, "stale-native-session")), 0o600))

			const agentID = "OxHookNative"
			startSessionRecordingIfConfigured(&HookContext{
				AgentType: "codex", ProjectRoot: f.projectRoot, Input: tt.input,
				Marker: &SessionMarker{AgentID: agentID, AgentSessionID: tt.markerID, RecordingSessionID: draftTestSessionID},
			})
			state, err := session.LoadRecordingStateForAgent(f.projectRoot, agentID)
			require.NoError(t, err)
			require.NotNil(t, state)
			assert.Equal(t, nativeID, state.AgentSessionID)
			assert.Equal(t, source, state.SessionFile, "hook startup must attach to the current native conversation")
			assert.Equal(t, draftTestSessionID, state.ContinuedFromSessionID)
			assert.FileExists(t, filepath.Join(state.SessionPath, "raw.jsonl"))
		})
	}
}

func TestHandleAfterTool_WritesEntriesToRawJSONL(t *testing.T) {
	projectRoot, agentID, sourceFile := setupHandleAfterToolTest(t)

	// write entries to the source JSONL that are AFTER session start
	now := time.Now().Add(1 * time.Second)
	appendClaudeEntries(t, sourceFile, now,
		`{"type":"user","timestamp":"`+now.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"Fix the bug"}}`,
		`{"type":"assistant","timestamp":"`+now.Add(time.Second).Format(time.RFC3339Nano)+`","message":{"role":"assistant","content":[{"type":"text","text":"Looking at it."}]}}`,
	)

	ctx := &HookContext{
		Phase:       phaseAfterTool,
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}

	err := handleAfterTool(ctx)
	require.NoError(t, err)

	// verify raw.jsonl has entries
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)

	rawPath := filepath.Join(state.SessionPath, "raw.jsonl")
	lines := readJSONLFile(t, rawPath)

	// should have header + 2 entries (user + assistant)
	require.GreaterOrEqual(t, len(lines), 2, "should have header + entries")

	// find non-header entries
	var entries []map[string]any
	for _, line := range lines {
		if line["type"] != "header" {
			entries = append(entries, line)
		}
	}
	require.GreaterOrEqual(t, len(entries), 2, "should have user + assistant entries")
	assert.Equal(t, "user", entries[0]["type"])
	assert.Equal(t, "Fix the bug", entries[0]["content"])
	assert.Equal(t, "assistant", entries[1]["type"])
}

func TestHandleAfterTool_UpdatesOffset(t *testing.T) {
	projectRoot, agentID, sourceFile := setupHandleAfterToolTest(t)

	now := time.Now().Add(1 * time.Second)
	appendClaudeEntries(t, sourceFile, now,
		`{"type":"user","timestamp":"`+now.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"Hello"}}`,
	)

	ctx := &HookContext{
		Phase:       phaseAfterTool,
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}

	require.NoError(t, handleAfterTool(ctx))

	// verify offset advanced
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	assert.Greater(t, state.SourceOffset, int64(0), "offset should advance after reading entries")
	assert.Greater(t, state.EntryCount, 0, "entry count should increase")
}

// P0 #3: all entries filtered by timestamp — offset must still advance
func TestHandleAfterTool_AllEntriesFilteredByTimestamp(t *testing.T) {
	projectRoot, agentID, sourceFile := setupHandleAfterToolTest(t)

	// write entries with timestamps BEFORE session start (they should be filtered)
	pastTime := time.Now().Add(-1 * time.Hour)
	appendClaudeEntries(t, sourceFile, pastTime,
		`{"type":"user","timestamp":"`+pastTime.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"Old message"}}`,
	)

	ctx := &HookContext{
		Phase:       phaseAfterTool,
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}

	require.NoError(t, handleAfterTool(ctx))

	// offset should still advance even though all entries were filtered
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	assert.Greater(t, state.SourceOffset, int64(0), "offset must advance even when all entries are filtered")

	// but no entries should be written to raw.jsonl
	rawPath := filepath.Join(state.SessionPath, "raw.jsonl")
	lines := readJSONLFile(t, rawPath)
	nonHeaderCount := 0
	for _, line := range lines {
		if line["type"] != "header" {
			nonHeaderCount++
		}
	}
	assert.Equal(t, 0, nonHeaderCount, "no entries should be written when all are filtered by timestamp")
}

// timestamp boundary — entry exactly equal to StartedAt should be EXCLUDED
// (strict After filter prevents pre-session content from leaking at the boundary)
func TestHandleAfterTool_TimestampBoundary(t *testing.T) {
	projectRoot, agentID, sourceFile := setupHandleAfterToolTest(t)

	// get the exact start time
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	exactStart := state.StartedAt

	// write entry with timestamp exactly equal to StartedAt
	appendClaudeEntries(t, sourceFile, exactStart,
		`{"type":"user","timestamp":"`+exactStart.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"Boundary message"}}`,
	)

	ctx := &HookContext{
		Phase:       phaseAfterTool,
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}

	require.NoError(t, handleAfterTool(ctx))

	// reload state to get session path
	state, err = session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)

	rawPath := filepath.Join(state.SessionPath, "raw.jsonl")
	lines := readJSONLFile(t, rawPath)

	var entries []map[string]any
	for _, line := range lines {
		if line["type"] != "header" {
			entries = append(entries, line)
		}
	}

	// entry at exact StartedAt should be EXCLUDED (strict After prevents boundary leaks)
	assert.Equal(t, 0, len(entries), "entry at exact StartedAt should be excluded to prevent pre-session content leak")
}

// --- Sub-bug 2a: pre-session content leak ---

// TestHandleAfterTool_PreStartContentLeak_ByOffset verifies that entries
// existing in the source file BEFORE recording started are excluded using
// StartOffset (byte offset at recording start). This is the primary fix
// for pre-session content leaking into raw.jsonl.
//
// Scenario: Claude Code reuses a JSONL file across sessions. The file already
// has entries from a prior conversation when ox starts recording. Without
// StartOffset, those pre-existing entries leak into the new session's raw.jsonl.
func TestHandleAfterTool_PreStartContentLeak_ByOffset(t *testing.T) {
	adapters.Register(&testClaudeCodeAdapter{})
	t.Cleanup(func() { adapters.Unregister("claude-code") })

	cacheDir := t.TempDir()
	projectRoot := t.TempDir()

	sageoxDir := filepath.Join(projectRoot, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755))
	cfg := `{"config_version":"2","repo_id":"test-repo-leak","endpoint":"http://test.sageox.local","session_publishing":"manual"}`
	require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, "config.json"), []byte(cfg), 0644))

	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", cacheDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("XDG_DATA_HOME", cacheDir)

	// create source JSONL with pre-existing content (from a prior session)
	// use a timestamp AFTER what will be StartedAt to ensure offset-based
	// filtering is what catches this, not timestamp-based filtering
	sourceDir := t.TempDir()
	sourceFile := filepath.Join(sourceDir, "session.jsonl")

	// these entries have future timestamps but exist in the file BEFORE recording starts
	futureTs := time.Now().Add(1 * time.Hour)
	preContent := fmt.Sprintf("{\"type\":\"session\",\"sessionId\":\"session\",\"cwd\":%q}\n", projectRoot)
	preContent += fmt.Sprintf(`{"type":"user","sessionId":"session","cwd":%q,"timestamp":"%s","message":{"role":"user","content":"Old session message"}}`+"\n", projectRoot, futureTs.Format(time.RFC3339Nano))
	preContent += fmt.Sprintf(`{"type":"assistant","sessionId":"session","cwd":%q,"timestamp":"%s","message":{"role":"assistant","content":[{"type":"text","text":"Old response"}]}}`+"\n", projectRoot, futureTs.Add(time.Second).Format(time.RFC3339Nano))
	require.NoError(t, os.WriteFile(sourceFile, []byte(preContent), 0644))

	// record file size BEFORE recording starts — this is StartOffset
	preInfo, err := os.Stat(sourceFile)
	require.NoError(t, err)
	startOffset := preInfo.Size()

	agentID := "OxLeak1"
	state, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID:     agentID,
		AdapterName: "claude-code",
		Username:    "testuser",
	})
	require.NoError(t, err)

	// set SessionFile and StartOffset in recording state
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, agentID, func(s *session.RecordingState) {
		s.SessionFile = sourceFile
		s.StartOffset = startOffset
	}))

	require.NoError(t, writeRawHeader(projectRoot, state))

	// now append new session content AFTER start
	newTime := time.Now().Add(1 * time.Second)
	appendClaudeEntries(t, sourceFile, newTime,
		`{"type":"user","timestamp":"`+newTime.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"New session message"}}`,
	)

	ctx := &HookContext{
		Phase:       phaseAfterTool,
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}
	require.NoError(t, handleAfterTool(ctx))

	state, err = session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)

	rawPath := filepath.Join(state.SessionPath, "raw.jsonl")
	lines := readJSONLFile(t, rawPath)

	var entries []map[string]any
	for _, line := range lines {
		if line["type"] != "header" {
			entries = append(entries, line)
		}
	}

	// pre-existing entries must NOT appear
	for _, entry := range entries {
		content, _ := entry["content"].(string)
		assert.NotEqual(t, "Old session message", content,
			"pre-session content must not leak into raw.jsonl")
		assert.NotEqual(t, "Old response", content,
			"pre-session content must not leak into raw.jsonl")
	}

	// new session entry must be present
	require.Len(t, entries, 1, "only the new session entry should be captured")
	assert.Equal(t, "New session message", entries[0]["content"])
}

// TestHandleAfterTool_LegacyTimestampFilter verifies that for legacy recording
// states (StartOffset=0), the timestamp filter uses strict After() to exclude
// entries at exactly the start time.
func TestHandleAfterTool_LegacyTimestampFilter(t *testing.T) {
	projectRoot, agentID, sourceFile := setupHandleAfterToolTest(t)

	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)

	// verify this is a legacy state (StartOffset=0)
	assert.Equal(t, int64(0), state.StartOffset,
		"test setup: recording should have zero StartOffset (legacy)")

	// write entry with timestamp exactly at StartedAt
	exactStart := state.StartedAt
	appendClaudeEntries(t, sourceFile, exactStart,
		`{"type":"user","timestamp":"`+exactStart.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"Exact boundary message"}}`,
	)

	ctx := &HookContext{
		Phase:       phaseAfterTool,
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}
	require.NoError(t, handleAfterTool(ctx))

	state, err = session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)

	rawPath := filepath.Join(state.SessionPath, "raw.jsonl")
	lines := readJSONLFile(t, rawPath)

	var entries []map[string]any
	for _, line := range lines {
		if line["type"] != "header" {
			entries = append(entries, line)
		}
	}

	// with legacy states (StartOffset=0), exact-boundary entries should be EXCLUDED
	// to prevent pre-session content from leaking in
	for _, entry := range entries {
		content, _ := entry["content"].(string)
		assert.NotEqual(t, "Exact boundary message", content,
			"exact-boundary entry must be excluded for legacy states (StartOffset=0)")
	}
}

// --- Sub-bug 2b: truncation at ExitPlanMode ---

// TestFinalizeIncrementalSession_CapturesAllEntries verifies that the final
// drain in finalizeIncrementalSession captures entries appended after the last
// incremental hook drain (simulating post-plan implementation content).
func TestFinalizeIncrementalSession_CapturesAllEntries(t *testing.T) {
	projectRoot, agentID, sourceFile := setupHandleAfterToolTest(t)

	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)

	// phase 1: incremental drain via handleAfterTool
	after1 := state.StartedAt.Add(1 * time.Second)
	appendClaudeEntries(t, sourceFile, after1,
		`{"type":"user","timestamp":"`+after1.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"Plan mode question"}}`,
		`{"type":"assistant","timestamp":"`+after1.Add(time.Second).Format(time.RFC3339Nano)+`","message":{"role":"assistant","content":[{"type":"text","text":"Here is the plan."}]}}`,
	)

	ctx := &HookContext{
		Phase:       phaseAfterTool,
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}
	require.NoError(t, handleAfterTool(ctx))

	// phase 2: more entries appended AFTER the last drain (post-plan implementation)
	after2 := state.StartedAt.Add(5 * time.Second)
	appendClaudeEntries(t, sourceFile, after2,
		`{"type":"user","timestamp":"`+after2.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"Now implement it"}}`,
		`{"type":"assistant","timestamp":"`+after2.Add(time.Second).Format(time.RFC3339Nano)+`","message":{"role":"assistant","content":[{"type":"text","text":"Implementing now."}]}}`,
	)

	// reload state (offset was updated by first drain)
	state, err = session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)

	rawPath := filepath.Join(state.SessionPath, "raw.jsonl")
	adapter, adapterErr := adapters.GetAdapter(state.AdapterName)
	require.NoError(t, adapterErr)

	result := &agentSessionResult{}
	_, err = finalizeIncrementalSession(projectRoot, state, rawPath, adapter, result)
	require.NoError(t, err)

	// read final raw.jsonl and verify ALL entries present
	lines := readJSONLFile(t, rawPath)

	var entries []map[string]any
	for _, line := range lines {
		if line["type"] != "header" {
			entries = append(entries, line)
		}
	}

	// should have 4 entries: plan question + plan answer + implement question + implement answer
	require.GreaterOrEqual(t, len(entries), 4,
		"final drain must capture post-plan entries; got %d entries", len(entries))

	// verify the post-plan entries are present
	contents := make([]string, 0, len(entries))
	for _, e := range entries {
		if c, ok := e["content"].(string); ok {
			contents = append(contents, c)
		}
	}
	assert.Contains(t, contents, "Now implement it",
		"post-plan user message must be captured")
	assert.Contains(t, contents, "Implementing now.",
		"post-plan assistant response must be captured")
}

func TestHandleAfterTool_NonIncrementalAdapterNoops(t *testing.T) {
	cacheDir := t.TempDir()
	projectRoot := t.TempDir()

	sageoxDir := filepath.Join(projectRoot, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, "config.json"),
		[]byte(`{"config_version":"2","repo_id":"test-noninc","endpoint":"http://test.sageox.local","session_publishing":"manual"}`), 0644))

	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", cacheDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("XDG_DATA_HOME", cacheDir)

	agentID := "OxNoInc"
	_, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID:     agentID,
		AdapterName: "generic", // generic adapter doesn't implement IncrementalReader
		Username:    "testuser",
	})
	require.NoError(t, err)

	ctx := &HookContext{
		Phase:       phaseAfterTool,
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}

	// should silently noop — no panic, no error
	err = handleAfterTool(ctx)
	assert.NoError(t, err)
}

func TestHandleAfterTool_EmptySessionFileNoops(t *testing.T) {
	projectRoot, agentID, _ := setupHandleAfterToolTest(t)

	// clear the session file in recording state
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, agentID, func(s *session.RecordingState) {
		s.SessionFile = ""
	}))

	ctx := &HookContext{
		Phase:       phaseAfterTool,
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}

	err := handleAfterTool(ctx)
	assert.NoError(t, err, "should noop when SessionFile is empty")
}

// --- P1 #6: rename misleading fsync test ---

func TestAppendEntries_DataOnDiskAfterReturn(t *testing.T) {
	tmpDir := t.TempDir()
	rawPath := filepath.Join(tmpDir, "raw.jsonl")

	entries := []session.Entry{
		{Type: session.EntryTypeUser, Content: "durable", Timestamp: time.Now()},
	}

	require.NoError(t, appendRedactedEntries(rawPath, entries))

	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), "durable")
}

// --- helpers ---

// A session that began in the repo is captured end to end however often it
// moves: into a git worktree of another repository nested in the workspace,
// out to a folder above the repo, and back. Every turn the hooks read is
// written to raw.jsonl, in order, and the recording is never held back.
// Failure prevented (ox 0.4.1, seen 2026-12-20): the first turn outside the
// repo held the whole recording back, every later hook reported
// "no-new-entries", and a 226 MB conversation was published as 42 entries.
func TestHandleAfterTool_CapturesEveryTurnAfterACdOutOfTheRepo(t *testing.T) {
	projectRoot, agentID, sourceFile := setupHandleAfterToolTest(t)
	usePositionedClaudeAdapter(t)
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	subdir, scratch := filepath.Join(projectRoot, "src"), t.TempDir()
	require.NoError(t, os.MkdirAll(subdir, 0o755))
	cwds := []string{projectRoot, subdir, filepath.Dir(projectRoot), scratch, scratch, projectRoot, filepath.Dir(projectRoot)}

	ctx := &HookContext{Phase: phaseAfterTool, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}}
	at := state.StartedAt.Add(time.Second)
	want := make([]string, 0, len(cwds))
	for i, cwd := range cwds {
		at = at.Add(time.Second)
		content := fmt.Sprintf("turn %d", i)
		line := fmt.Sprintf(`{"type":"user","sessionId":"session","cwd":%q,"timestamp":%q,"message":{"role":"user","content":%q}}`+"\n", cwd, at.Format(time.RFC3339Nano), content)
		f, err := os.OpenFile(sourceFile, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteString(line)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		want = append(want, content)
		require.NoError(t, handleAfterTool(ctx))

		held, err := session.LoadQuarantinedRecordingsForAgent(projectRoot, agentID)
		require.NoError(t, err)
		require.Empty(t, held, "turn %d in %s held the recording back", i, cwd)
	}

	current, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, current, "the recording keeps its agent's active slot")
	source, err := os.Stat(sourceFile)
	require.NoError(t, err)
	assert.Equal(t, source.Size(), current.SourceOffset, "every byte of the transcript was read")
	var got []string
	for _, line := range readJSONLFile(t, filepath.Join(state.SessionPath, "raw.jsonl")) {
		if c, ok := line["content"].(string); ok && strings.HasPrefix(c, "turn ") {
			got = append(got, c)
		}
	}
	assert.Equal(t, want, got, "entries written == turns read, in order")
}

// A session that began in the repo and cds into another project (a git
// worktree of another repository nested in the workspace, another Ox project,
// another checkout) is not held back: those turns are passed over one by one,
// and capture resumes when the session comes back. A folder of no project is
// captured as before. Failure prevented: another project's work landing in
// this repo's team-visible Ledger (sageox/ox#1065), or the boundary stopping
// the whole session as the old guard did.
func TestHandleAfterTool_SkipsAnotherProjectsTurnsAndResumesWhenTheSessionReturns(t *testing.T) {
	projectRoot, agentID, sourceFile := setupHandleAfterToolTest(t)
	usePositionedClaudeAdapter(t)
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	nested := filepath.Join(projectRoot, ".context", "tmp", "other-repo")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nested, ".git"), []byte("gitdir: /elsewhere/.git/worktrees/other-repo\n"), 0o600))
	elsewhere := t.TempDir()
	otherOx, otherGit, plain := filepath.Join(elsewhere, "other-ox"), filepath.Join(elsewhere, "other-git"), filepath.Join(elsewhere, "plain")
	require.NoError(t, os.MkdirAll(filepath.Join(otherOx, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(otherOx, ".sageox", "config.json"), []byte(`{"config_version":"2","repo_id":"repo-other"}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(otherGit, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(plain, 0o755))
	another := map[string]bool{nested: true, otherOx: true, otherGit: true}
	cwds := []string{projectRoot, nested, nested, otherOx, projectRoot, plain, otherGit, projectRoot}

	ctx := &HookContext{Phase: phaseAfterTool, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}}
	at := state.StartedAt.Add(time.Second)
	var want []string
	for i, cwd := range cwds {
		at = at.Add(time.Second)
		content := fmt.Sprintf("turn %d", i)
		line := fmt.Sprintf(`{"type":"user","sessionId":"session","cwd":%q,"timestamp":%q,"message":{"role":"user","content":%q}}`+"\n", cwd, at.Format(time.RFC3339Nano), content)
		f, err := os.OpenFile(sourceFile, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteString(line)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		if !another[cwd] {
			want = append(want, content)
		}
		require.NoError(t, handleAfterTool(ctx))

		held, err := session.LoadQuarantinedRecordingsForAgent(projectRoot, agentID)
		require.NoError(t, err)
		require.Empty(t, held, "turn %d in %s held the recording back", i, cwd)
	}

	current, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotNil(t, current, "the recording keeps its agent's active slot")
	source, err := os.Stat(sourceFile)
	require.NoError(t, err)
	assert.Equal(t, source.Size(), current.SourceOffset, "every byte of the transcript was read")
	var got []string
	for _, line := range readJSONLFile(t, filepath.Join(state.SessionPath, "raw.jsonl")) {
		if c, ok := line["content"].(string); ok && strings.HasPrefix(c, "turn ") {
			got = append(got, c)
		}
	}
	assert.Equal(t, want, got, "every turn but another project's is captured, in order")
}

// usePositionedClaudeAdapter swaps the test adapter for one that places each
// entry at its record, as the real adapter does: the writer passes over
// another project's turns by where their records begin.
func usePositionedClaudeAdapter(t *testing.T) {
	t.Helper()
	adapters.Unregister("claude-code")
	adapters.Register(&positionedClaudeAdapter{})
}

// positionedClaudeAdapter reads as testClaudeCodeAdapter does, and places each
// entry at the transcript record it came from, as the real adapter does.
type positionedClaudeAdapter struct{ testClaudeCodeAdapter }

func (a *positionedClaudeAdapter) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, offset, err
	}
	var entries []adapters.RawEntry
	at := offset
	for at < int64(len(data)) {
		n := bytes.IndexByte(data[at:], '\n')
		if n < 0 {
			break // an unterminated record is left for the next read
		}
		start, end := at, at+int64(n)+1
		for _, e := range a.parseLine(data[start : end-1]) {
			e.Start, e.End = &start, end
			entries = append(entries, e)
		}
		at = end
	}
	return entries, at, nil
}

// A session that began outside the repo is still held back, whatever it does
// later, and nothing from it is captured.
func TestHandleAfterTool_HoldsBackASessionThatBeganOutsideTheRepo(t *testing.T) {
	projectRoot, agentID, sourceFile := setupHandleAfterToolTest(t)
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	before, err := os.ReadFile(filepath.Join(state.SessionPath, "raw.jsonl"))
	require.NoError(t, err)
	outside := filepath.Dir(projectRoot)
	at := state.StartedAt.Add(time.Second)
	body := fmt.Sprintf(`{"type":"session","sessionId":"session","cwd":%q}`+"\n", outside) +
		fmt.Sprintf(`{"type":"user","sessionId":"session","cwd":%q,"timestamp":%q,"message":{"role":"user","content":"begun outside"}}`+"\n", outside, at.Format(time.RFC3339Nano)) +
		fmt.Sprintf(`{"type":"user","sessionId":"session","cwd":%q,"timestamp":%q,"message":{"role":"user","content":"then in the repo"}}`+"\n", projectRoot, at.Add(time.Second).Format(time.RFC3339Nano))
	require.NoError(t, os.WriteFile(sourceFile, []byte(body), 0o600))

	ctx := &HookContext{Phase: phaseAfterTool, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}}
	require.NoError(t, handleAfterTool(ctx))
	held := heldRecording(t, projectRoot, agentID)
	require.True(t, held.SourceRejected)
	require.Equal(t, "source-repo-mismatch", held.LastHookStatus)
	require.NoError(t, handleAfterTool(ctx)) // no repeated scan of the rejected source
	after, err := os.ReadFile(filepath.Join(state.SessionPath, "raw.jsonl"))
	require.NoError(t, err)
	require.Equal(t, before, after)
}

// Failure prevented: on a disposable machine, a hook leaves in place a
// parent_pid that a later process has taken, so the recording keeps reading
// as live; or it adopts the agent's PID without its start time, so the next
// reuse goes undetected.
func TestHandleAfterTool_ReplacesAReusedParentPID(t *testing.T) {
	projectRoot, agentID, sourceFile := setupHandleAfterToolTest(t)
	self, ok := proc.StartTime(os.Getpid())
	if !ok {
		t.Skip("this platform cannot report a process start time")
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("disposable_machine: true\n"), 0o600))
	t.Setenv("OX_USER_CONFIG", cfgPath)
	require.NoError(t, session.UpdateRecordingStateForAgent(projectRoot, agentID, func(s *session.RecordingState) {
		s.ParentPID, s.ParentStartTime = os.Getpid(), self-1 // alive, but not the process that started the recording
	}))
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	now := state.StartedAt.Add(time.Second)
	appendClaudeEntries(t, sourceFile, now,
		`{"type":"user","timestamp":"`+now.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"a turn"}}`)

	require.NoError(t, handleAfterTool(&HookContext{Phase: phaseAfterTool, ProjectRoot: projectRoot, Marker: &SessionMarker{AgentID: agentID}}))

	after, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	agentPID := proc.FindAgentAncestorPID()
	require.Equal(t, agentPID, after.ParentPID, "the hook adopts the live agent process")
	want, _ := proc.StartTime(agentPID)
	require.Equal(t, want, after.ParentStartTime, "with that process's start time")
}

// --- Session recording lifecycle regression tests ---

// TestAfterTool_FindsRecordingFromSessionStart verifies that handleAfterTool
// can find a recording created during the SessionStart flow (via StartRecording).
// This catches path resolution mismatches between StartRecording (which creates the
// session in XDG cache) and LoadRecordingStateForAgent (which searches for it).
func TestAfterTool_FindsRecordingFromSessionStart(t *testing.T) {
	cacheDir := t.TempDir()
	projectRoot := t.TempDir()

	// initialize project
	sageoxDir := filepath.Join(projectRoot, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755))
	cfg := `{"config_version":"2","repo_id":"test-repo-pathcheck","endpoint":"http://test.sageox.local","session_publishing":"manual"}`
	require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, "config.json"), []byte(cfg), 0644))

	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", cacheDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("XDG_DATA_HOME", cacheDir)

	agentID := "OxPath1"

	// simulate SessionStart: create recording via StartRecording (same as prime does)
	state, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID:     agentID,
		AdapterName: "claude-code",
		Username:    "testuser",
		ParentPID:   os.Getpid(),
	})
	require.NoError(t, err)
	require.NotEmpty(t, state.SessionPath)

	// simulate AfterTool: load recording state using the SAME projectRoot
	// this is the exact path handleAfterTool takes (line 216 in agent_hook.go)
	loaded, loadErr := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, loadErr)
	require.NotNil(t, loaded, "AfterTool must find recording created by SessionStart")
	assert.Equal(t, agentID, loaded.AgentID)
	assert.Equal(t, state.SessionPath, loaded.SessionPath)
}

// TestGhostCleanup_DoesNotEatFreshRecordingWithAlivePID is a regression test for the
// pre-fix scenario: if ParentPID is the test process (alive), ghost cleanup must not
// remove the session even if it has no raw.jsonl data yet.
func TestGhostCleanup_DoesNotEatFreshRecordingWithAlivePID(t *testing.T) {
	cacheDir := t.TempDir()
	projectRoot := t.TempDir()

	sageoxDir := filepath.Join(projectRoot, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755))
	cfg := `{"config_version":"2","repo_id":"test-repo-ghost","endpoint":"http://test.sageox.local","session_publishing":"manual"}`
	require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, "config.json"), []byte(cfg), 0644))

	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", cacheDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("XDG_DATA_HOME", cacheDir)

	// create a recording with alive PID but NO raw.jsonl data (fresh session)
	state, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID:     "OxFresh",
		AdapterName: "claude-code",
		Username:    "testuser",
		ParentPID:   os.Getpid(), // alive
	})
	require.NoError(t, err)

	// run ghost cleanup — should NOT remove this session
	result := session.CleanupGhostSessions(projectRoot)
	assert.Equal(t, 0, result.Removed, "ghost cleanup must not remove session with alive PID")

	// verify recording is still findable
	loaded, loadErr := session.LoadRecordingStateForAgent(projectRoot, "OxFresh")
	require.NoError(t, loadErr)
	require.NotNil(t, loaded, "recording should survive ghost cleanup")
	assert.Equal(t, state.SessionPath, loaded.SessionPath)
}

// TestGhostCleanup_ProtectsFreshRecordingWithDeadPID verifies that the ghost
// grace period prevents fresh recordings from being removed even when their PID
// is dead. This is the fix for sessions disappearing when FindAgentAncestorPID()
// returns a transient shell PID.
// Failure prevented: recording removed within seconds of creation due to dead transient PID.
func TestGhostCleanup_ProtectsFreshRecordingWithDeadPID(t *testing.T) {
	cacheDir := t.TempDir()
	projectRoot := t.TempDir()

	sageoxDir := filepath.Join(projectRoot, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755))
	cfg := `{"config_version":"2","repo_id":"test-repo-deadpid","endpoint":"http://test.sageox.local","session_publishing":"manual"}`
	require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, "config.json"), []byte(cfg), 0644))

	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", cacheDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("XDG_DATA_HOME", cacheDir)

	// create a recording with a dead PID (simulates transient shell PID)
	_, err := session.StartRecording(projectRoot, session.StartRecordingOptions{
		AgentID:     "OxDead",
		AdapterName: "claude-code",
		Username:    "testuser",
		ParentPID:   99999999, // dead
	})
	require.NoError(t, err)

	// ghost cleanup should NOT remove it — recording is within grace period
	result := session.CleanupGhostSessions(projectRoot)
	assert.Equal(t, 0, result.Removed, "fresh recording with dead PID should be protected by grace period")

	// recording should still exist
	loaded, loadErr := session.LoadRecordingStateForAgent(projectRoot, "OxDead")
	require.NoError(t, loadErr)
	assert.NotNil(t, loaded, "fresh recording should survive ghost cleanup")
}

// TestStartRecording_IdempotentWhenAlreadyRecording verifies that calling
// StartRecording twice for the same agent returns ErrAlreadyRecording.
// This is the behavior the safety-net call in handleStart depends on.
func TestStartRecording_IdempotentWhenAlreadyRecording(t *testing.T) {
	cacheDir := t.TempDir()
	projectRoot := t.TempDir()

	sageoxDir := filepath.Join(projectRoot, ".sageox")
	require.NoError(t, os.MkdirAll(sageoxDir, 0755))
	cfg := `{"config_version":"2","repo_id":"test-repo-idemp","endpoint":"http://test.sageox.local","session_publishing":"manual"}`
	require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, "config.json"), []byte(cfg), 0644))

	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", cacheDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("XDG_DATA_HOME", cacheDir)

	agentID := "OxIdem"
	opts := session.StartRecordingOptions{
		AgentID:     agentID,
		AdapterName: "claude-code",
		Username:    "testuser",
	}

	// first call succeeds
	_, err := session.StartRecording(projectRoot, opts)
	require.NoError(t, err)

	// second call returns ErrAlreadyRecording
	_, err = session.StartRecording(projectRoot, opts)
	require.Error(t, err)
	assert.ErrorIs(t, err, session.ErrAlreadyRecording)

	// a different agent can still start recording
	opts2 := opts
	opts2.AgentID = "OxOthr"
	_, err = session.StartRecording(projectRoot, opts2)
	require.NoError(t, err, "different agent should be able to start recording concurrently")
}

// TestAfterTool_NilMarkerSkipsGracefully verifies that handleAfterTool
// returns nil (not an error) when ctx.Marker is nil. This happens when
// the hook fires before prime has run (e.g., tool use before session start).
func TestAfterTool_NilMarkerSkipsGracefully(t *testing.T) {
	projectRoot := t.TempDir()

	ctx := &HookContext{
		Phase:       phaseAfterTool,
		ProjectRoot: projectRoot,
		Marker:      nil, // no marker — prime hasn't run yet
	}

	err := handleAfterTool(ctx)
	assert.NoError(t, err, "handleAfterTool should noop gracefully with nil marker")
}

// TestCaptureHookEntries_SkipsOnSessionIDCollisionWithSamePath prevents a
// stop immediately followed by a restart for the same agent within the same
// UTC minute from mixing two recordings' entries. GenerateSessionName is
// minute-granular, so the two generations can land on the IDENTICAL
// SessionPath -- a path-only staleness check (the original fix for this
// hook) cannot distinguish them. SessionID is minted once per StartRecording
// and must be the tiebreaker.
func TestCaptureHookEntries_SkipsOnSessionIDCollisionWithSamePath(t *testing.T) {
	projectRoot, agentID, _ := setupHandleAfterToolTest(t)

	original, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.NotEmpty(t, original.SessionID, "fixture recording must have a SessionID for this test to be meaningful")

	// Simulate the restart: a new generation overwrites .recording.json at
	// the SAME SessionPath (the minute-granular collision) with a fresh
	// SessionID and a reset cursor.
	restarted := *original
	restarted.SessionID = original.SessionID + "-restarted"
	restarted.SourceOffset = 0
	restarted.HookInvocations = 0
	require.NoError(t, session.SaveRecordingState(projectRoot, &restarted))

	ctx := &HookContext{
		Phase:       phaseAfterTool,
		ProjectRoot: projectRoot,
		Marker:      &SessionMarker{AgentID: agentID},
	}

	// Call with the ORIGINAL generation's path+SessionID, as if handleAfterTool
	// had loaded it just before the restart raced in.
	err = captureHookEntries(ctx, agentID, original.SessionPath, original.SessionID)
	require.NoError(t, err, "a stale generation must be skipped silently, not errored")

	current, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)
	require.Equal(t, restarted.SessionID, current.SessionID, "current generation must be untouched")
	assert.Equal(t, 0, current.HookInvocations, "a skipped stale-generation call must not record a hook invocation against the new generation")
}

// readJSONLFile reads a JSONL file and returns parsed lines.
func readJSONLFile(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)

	var lines []map[string]any
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m), "invalid JSON: %s", line[:min(len(line), 100)])
		lines = append(lines, m)
	}
	return lines
}

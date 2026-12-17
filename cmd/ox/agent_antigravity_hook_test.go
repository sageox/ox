package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/oxactivity"
	"github.com/sageox/ox/internal/session/antigravitypaths"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeAntigravityHookInput(t *testing.T) {
	appDir := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDir)
	convID := "7d6839f2-51fc-40e4-b601-2eeb61a65364"
	tPath, err := antigravitypaths.TranscriptPath(appDir, convID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(tPath), 0o755))
	require.NoError(t, os.WriteFile(tPath, []byte("{}\n"), 0o600))

	raw, err := json.Marshal(map[string]any{
		"conversationId": convID,
		"workspacePaths": []string{"/tmp/work/repo"},
		"transcriptPath": tPath,
		"modelName":      "gemini-4-neon-xhigh",
		"lastUserInput":  "Fix the bug",
		"hookEventName":  "PostToolUse",
		"cwd":            "/tmp/work/repo",
		"toolCall": map[string]any{
			"id":   "call_1",
			"name": "run_command",
			"args": map[string]any{"CommandLine": "go test ./..."},
		},
	})
	require.NoError(t, err)

	payload, norm := normalizeAntigravityHookInput(&agentx.HookInput{RawBytes: raw}, "PostToolUse")
	assert.Equal(t, convID, payload.ConversationID)
	assert.Equal(t, convID, norm.SessionID)
	assert.Equal(t, "PostToolUse", norm.HookEventName)
	assert.Equal(t, "run_command", norm.ToolName)
	assert.Contains(t, string(norm.ToolInput), "go test ./...")

	// hookTranscript reads validated transcript_path from normalized RawBytes.
	wantPath, err := filepath.EvalSymlinks(tPath)
	require.NoError(t, err)
	ht := hookTranscript(norm)
	assert.Equal(t, wantPath, ht.Path)
	assert.Equal(t, payload.ConversationID, ht.SessionID)

	// extractPromptText reads prompt from normalized RawBytes.
	assert.Equal(t, "Fix the bug", extractPromptText(norm.RawBytes))
}

func TestNormalizeAntigravityHookInput_RejectsUntrustedTranscriptPath(t *testing.T) {
	appDir := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDir)
	convID := "7d6839f2-51fc-40e4-b601-2eeb61a65364"
	otherID := "11111111-1111-4111-8111-111111111111"
	otherPath, err := antigravitypaths.TranscriptPath(appDir, otherID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(otherPath), 0o755))
	require.NoError(t, os.WriteFile(otherPath, []byte("{}\n"), 0o600))

	cases := []struct {
		name string
		path string
	}{
		{"outside brain root", "/etc/passwd"},
		{"mismatched conversation id", otherPath},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{
				"conversationId":  convID,
				"transcriptPath":  tc.path,
				"transcript_path": tc.path,
				"Transcript_Path": tc.path,
			})
			require.NoError(t, err)
			_, norm := normalizeAntigravityHookInput(&agentx.HookInput{RawBytes: raw}, "PostToolUse")
			assert.Empty(t, hookTranscript(norm).Path, "untrusted transcript path must be dropped")
		})
	}
}

func TestResolveAntigravityProjectRoot_FromPayloadCWD(t *testing.T) {
	repo := t.TempDir()
	sub := filepath.Join(repo, "pkg", "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	require.NoError(t, config.SaveProjectConfig(repo, &config.ProjectConfig{
		ConfigVersion: config.CurrentConfigVersion,
		RepoID:        "repo_test",
	}))

	// Simulates user-level hook running with process cwd in ~/.gemini/config
	// while payload.cwd points inside the repo.
	origWD, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	require.NoError(t, os.Chdir(t.TempDir()))

	got := resolveAntigravityProjectRoot(antigravityHookPayload{CWD: sub})
	want, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestRunAntigravityAgentHook_UninitializedEmitsEmptyJSON(t *testing.T) {
	uninit := t.TempDir()
	origWD, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	require.NoError(t, os.Chdir(uninit))

	raw := []byte(`{"conversationId":"7d6839f2-51fc-40e4-b601-2eeb61a65364","cwd":"` + uninit + `"}`)
	var out bytes.Buffer
	err = runAntigravityAgentHook("SessionStart", &agentx.HookInput{RawBytes: raw}, &out)
	require.NoError(t, err)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &resp))
	assert.Empty(t, resp)
}

func TestRunAntigravityAgentHook_SessionStartWrapsPrimeInInjectSteps(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, config.SaveProjectConfig(repo, &config.ProjectConfig{
		ConfigVersion: config.CurrentConfigVersion,
		RepoID:        "repo_test",
	}))

	origPrime := primeForHook
	t.Cleanup(func() { primeForHook = origPrime })
	primeForHook = func(_ string, _ *HookContext, stdout io.Writer) error {
		_, err := stdout.Write([]byte("<ox-prime>team context</ox-prime>\n"))
		return err
	}

	raw := []byte(`{"conversationId":"aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa","cwd":"` + repo + `"}`)
	var out bytes.Buffer
	err := runAntigravityAgentHook("SessionStart", &agentx.HookInput{RawBytes: raw}, &out)
	require.NoError(t, err)

	var resp antigravityHookOutput
	require.NoError(t, json.Unmarshal(out.Bytes(), &resp))
	require.Len(t, resp.InjectSteps, 1)
	require.NotNil(t, resp.InjectSteps[0].SystemMessage)
	assert.Contains(t, resp.InjectSteps[0].SystemMessage.SystemMessage, "<ox-prime>team context</ox-prime>")
}

func TestResolveAntigravityProjectRoot_RefusesMultiRepoWorkspace(t *testing.T) {
	repoA := t.TempDir()
	repoB := t.TempDir()
	require.NoError(t, config.SaveProjectConfig(repoA, &config.ProjectConfig{
		ConfigVersion: config.CurrentConfigVersion,
		RepoID:        "repo_a",
	}))

	// Multi-root workspace spanning another repo must fail closed.
	got := resolveAntigravityProjectRoot(antigravityHookPayload{
		CWD:            repoA,
		WorkspacePaths: []string{repoA, repoB},
	})
	assert.Empty(t, got)

	// Uninitialized payload cwd must not fall back to process cwd.
	origWD, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	require.NoError(t, os.Chdir(repoA))
	assert.Empty(t, resolveAntigravityProjectRoot(antigravityHookPayload{CWD: repoB}))

	// Nested uninitialized Git repository under initialized repoA must NOT inherit repoA's Ledger.
	nestedRepo := filepath.Join(repoA, "vendor", "private-sub")
	require.NoError(t, os.MkdirAll(filepath.Join(nestedRepo, ".git"), 0o755))
	nestedPkg := filepath.Join(nestedRepo, "pkg")
	require.NoError(t, os.MkdirAll(nestedPkg, 0o755))
	assert.Empty(t, resolveAntigravityProjectRoot(antigravityHookPayload{CWD: nestedPkg}))
	assert.Empty(t, resolveAntigravityProjectRoot(antigravityHookPayload{
		CWD:            repoA,
		WorkspacePaths: []string{repoA, nestedRepo},
	}))

	// Workspace-less conversation (empty cwd & workspacePaths) must NOT inherit ambient OX_PROJECT_ROOT.
	t.Setenv("OX_PROJECT_ROOT", repoA)
	assert.Empty(t, resolveAntigravityProjectRoot(antigravityHookPayload{}))

	// Symlink inside initialized repoA pointing to a subdirectory of an
	// unrelated uninitialized Git repository must resolve symlinks BEFORE
	// checking Git boundaries, so it stops at privateRepo/.git instead of
	// walking lexically into repoA.
	privateRepo := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(privateRepo, ".git"), 0o755))
	privatePkg := filepath.Join(privateRepo, "sub", "pkg")
	require.NoError(t, os.MkdirAll(privatePkg, 0o755))
	linkInsideA := filepath.Join(repoA, "link-to-private")
	require.NoError(t, os.Symlink(filepath.Join(privateRepo, "sub"), linkInsideA))
	assert.Empty(t, resolveAntigravityProjectRoot(antigravityHookPayload{CWD: filepath.Join(linkInsideA, "pkg")}))

	// Dangling symlink inside initialized repoA must be refused rather than
	// walking lexically into repoA.
	danglingLink := filepath.Join(repoA, "dangling-link")
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "missing-target"), danglingLink))
	assert.Empty(t, resolveAntigravityProjectRoot(antigravityHookPayload{CWD: filepath.Join(danglingLink, "pkg")}))

	// Ordinary non-existent descendant beneath initialized repoA still resolves to repoA.
	wantRepoA, evalErr := filepath.EvalSymlinks(repoA)
	require.NoError(t, evalErr)
	assert.Equal(t, wantRepoA, resolveAntigravityProjectRoot(antigravityHookPayload{CWD: filepath.Join(repoA, "not-yet-created", "pkg")}))
}

func TestReplaceEnvVar_OverridesAmbientProjectRoot(t *testing.T) {
	env := replaceEnvVar([]string{"PATH=/usr/bin", "OX_PROJECT_ROOT=/other/repo"}, "OX_PROJECT_ROOT", "/validated/repo")
	assert.Contains(t, env, "OX_PROJECT_ROOT=/validated/repo")
	assert.NotContains(t, env, "OX_PROJECT_ROOT=/other/repo")
}

func TestRunAntigravityAgentHook_PhaseErrorEmitsSingleEmptyJSON(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, config.SaveProjectConfig(repo, &config.ProjectConfig{
		ConfigVersion: config.CurrentConfigVersion,
		RepoID:        "repo_test",
	}))

	origPrime := primeForHook
	t.Cleanup(func() { primeForHook = origPrime })
	primeForHook = func(_ string, _ *HookContext, _ io.Writer) error {
		return errors.New("prime boom")
	}

	raw := []byte(`{"conversationId":"bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb","cwd":"` + repo + `"}`)
	var out bytes.Buffer
	err := runAntigravityAgentHook("SessionStart", &agentx.HookInput{RawBytes: raw}, &out)
	require.NoError(t, err, "must exit 0 so the hook wrapper does not emit a second {}")
	assert.Equal(t, "{}\n", out.String())
}

// --- Status line counts from Antigravity tool calls ---

// TestRunAntigravityAgentHook_PostToolUseCountsOxReadsOnStatusline is the
// customer promise: an AI coworker in the Antigravity CLI that reads
// discussions or plans through run_command sees them counted on the ox status
// line. Failure prevented: agy names the shell field CommandLine (not
// command), so every agy ox read was dropped and the line stayed "● ox"; and
// a line that runs anything before ox, or loops over several ids, counted
// nothing in any harness.
func TestRunAntigravityAgentHook_PostToolUseCountsOxReadsOnStatusline(t *testing.T) {
	const (
		convID = "5b1e0c3a-0000-4000-8000-00000000a9e1" // made-up agy conversationId
		cnvA   = "cnv_01a20000-0000-7000-8000-000000000001"
		cnvB   = "cnv_01a20000-0000-7000-8000-000000000002"
		cnvC   = "cnv_01a20000-0000-7000-8000-000000000003"
	)
	tests := []struct {
		name        string
		commandLine string
		discussions int
		plans       int
		wantLine    string
	}{
		{"one discussion", "ox conversation show " + cnvA + " --json",
			1, 0, "● ox  1 discussion\n"},
		{"for loop over several discussions",
			"for id in \\\n  " + cnvA + " \\\n  " + cnvB + " \\\n  " + cnvC + "; do\n  echo \"=== $id ===\"\n  ox conversation show \"$id\" --json 2>&1\ndone",
			3, 0, "● ox  3 discussions\n"},
		{"leading non-ox command and a fallback",
			"date; ox conversation show " + cnvA + " --json 2>&1 || ox conversation --help",
			1, 0, "● ox  1 discussion\n"},
		{"one plan", "ox plan view auth-rollout-plan",
			0, 1, "● ox  1 plan\n"},
		{"transcript-style JSON string literal", `"ox conversation show ` + cnvB + `"`,
			1, 0, "● ox  1 discussion\n"},
		{"if/else reads one plan per arm: only the then arm counts",
			"if test -f local.flag; then ox plan view local-plan; else ox plan view default-plan; fi",
			0, 1, "● ox  1 plan\n"},
		{"here-document example is written, not run",
			"cat >README.md <<'EOF'\nox plan view auth-plan\nEOF\nox conversation show " + cnvA,
			1, 0, "● ox  1 discussion\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ANTIGRAVITY_APP_DATA_DIR", t.TempDir())
			f := newStatuslineFixture(t)
			// The fixture primed a Claude Code session; this one is agy's.
			require.NoError(t, DeleteSessionMarker(f.sessionID))
			f.sessionID = convID
			require.NoError(t, WriteSessionMarker(&SessionMarker{
				AgentID: f.agentID, AgentSessionID: convID, PrimedAt: time.Now(),
			}))

			// agy's documented PostToolUse stdin: no tool result, extra args.
			raw, err := json.Marshal(map[string]any{
				"conversationId": convID,
				"hookEventName":  "PostToolUse",
				"cwd":            f.root,
				"workspacePaths": []string{f.root},
				"toolCall": map[string]any{
					"id":   "toolu_01",
					"name": "run_command",
					"args": map[string]any{
						"CommandLine":       tt.commandLine,
						"WaitMsBeforeAsync": 500,
						"toolSummary":       "read team context",
					},
				},
				"stepIdx": 5,
			})
			require.NoError(t, err)
			var out bytes.Buffer
			require.NoError(t, runAntigravityAgentHook("PostToolUse", &agentx.HookInput{RawBytes: raw}, &out))
			assert.Equal(t, "{}\n", out.String(), "PostToolUse must print one empty JSON object")

			state := oxactivity.LoadState(f.root, oxactivity.StateKey(f.agentID, convID))
			assert.Equal(t, tt.discussions, state.Discussions, "discussions counted")
			assert.Equal(t, tt.plans, state.Plans, "plans counted")

			line := renderStatusline(f.stdin(), testStatuslineOptions())
			assert.Equal(t, tt.wantLine, line)
		})
	}
}

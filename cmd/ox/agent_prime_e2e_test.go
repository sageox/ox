//go:build !short

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/skillmanager"
	"github.com/sageox/ox/internal/teamdocs"
	"github.com/sageox/ox/internal/teamrules"
	"github.com/sageox/ox/internal/teamskills"
	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/sageox/ox/pkg/adapterprotocol"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// initializedE2E gives a fully initialized project — the real user journey, so
// prime runs against state ox itself produced rather than a hand-built fixture.
func initializedE2E(t *testing.T) *oxE2E {
	t.Helper()
	env := newOxE2E(t)
	withInitFlags(t, env.TeamID)
	require.NoError(t, runInit(), "harness setup: ox init must succeed")
	return env
}

// TestRunAgentPrime_RunsEndToEndAndRecordsSkillTiming drives runAgentPrime end
// to end for the first time — every prior prime test asserted on helpers and
// explicitly "simulated the check in runAgentPrime"; nothing ran the function.
//
// Scope note, learned from a red-first run: this test does NOT prove the skill
// reconcile happened. The skills_reconcile timing key is written
// unconditionally, outside the branch, so it survives even when the reconcile
// call is deleted — a neutered call site still passed this test. That gate
// lives in TestRunAgentPrime_ReconcilesWhenTheRecordedRevisionIsStale, which
// does go red. What this one prevents is a prime that cannot complete at all
// against a freshly initialized repo.
func TestRunAgentPrime_RunsEndToEndAndRecordsSkillTiming(t *testing.T) {
	initializedE2E(t)

	var buf bytes.Buffer
	cmd := agentPrimeCmd
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	require.NoError(t, cmd.Flags().Set("agent", "claude-code"))
	require.NoError(t, cmd.Flags().Set("format", "json"))
	t.Cleanup(func() {
		_ = cmd.Flags().Set("agent", "")
		_ = cmd.Flags().Set("format", "")
		cmd.SetOut(nil)
		cmd.SetErr(nil)
	})

	require.NoError(t, runAgentPrime(cmd, nil), "prime must succeed in an initialized repo")

	out := buf.String()
	require.NotEmpty(t, out, "prime must produce output")

	// The reconcile is on the hot path, so it always reports its cost — that
	// timing key is the observable proof the call site ran.
	assert.Contains(t, out, "skills_reconcile",
		"prime must record skill-inventory timing on every run")
	assert.Contains(t, out, "\"agent_id\"",
		"prime must issue an agent identity — without it every downstream ox command fails")
}

func TestRunAgentPrime_OmitsAnExistingNativeTeamRule(t *testing.T) {
	env := initializedE2E(t)
	teamDir := t.TempDir()
	rulePath := filepath.Join(teamDir, "agents", "rules", "security.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(rulePath), 0o755))
	require.NoError(t, os.WriteFile(rulePath, []byte("---\nname: security\ndescription: Security policy\nvisibility: always\n---\n\nNEVER_LOG_E2E_SECRET_MARKER\n"), 0o644))
	localCfg := fmt.Sprintf("\n[[team_contexts]]\nteam_id = %q\nteam_name = %q\nslug = %q\npath = %q\nlast_sync = 0001-01-01T00:00:00Z\n",
		env.TeamID, "E2E Team", "e2e-team", teamDir)
	require.NoError(t, os.WriteFile(filepath.Join(env.Root, ".sageox", "config.local.toml"), []byte(localCfg), 0o600))

	require.NoError(t, os.MkdirAll(filepath.Join(env.Root, ".claude", "rules"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(env.Root, ".claude", ".gitignore"),
		[]byte("rules/*-team.md\n"), 0o644))
	rules, err := teamdocs.DiscoverRules(teamDir, "")
	require.NoError(t, err)
	result, err := teamrules.Reconcile(context.Background(), env.Root, rules)
	require.NoError(t, err)
	require.Contains(t, result.NativeAgents["security"], "claude")

	var buf bytes.Buffer
	cmd := agentPrimeCmd
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	require.NoError(t, cmd.Flags().Set("agent", "claude-code"))
	require.NoError(t, cmd.Flags().Set("format", "xml"))
	t.Cleanup(func() {
		_ = cmd.Flags().Set("agent", "")
		_ = cmd.Flags().Set("format", "")
		cmd.SetOut(nil)
		cmd.SetErr(nil)
	})

	require.NoError(t, runAgentPrime(cmd, nil))
	require.NotContains(t, buf.String(), "NEVER_LOG_E2E_SECRET_MARKER",
		"the native Team Rule was duplicated through prime")
}

// TestRunAgentPrime_ReconcilesWhenTheRecordedRevisionIsStale covers the branch
// prime takes after an ox upgrade: the binary's catalog no longer matches what
// this checkout materialized, so prime rebuilds the inventory and reports how
// many files it wrote.
//
// Deliberately NOT tested here: repairing a file someone deleted while the
// recorded revision still matches. Prime's compare is a revision check, not a
// filesystem scan, so it cannot see that — the daemon's skills-inventory-drift
// tick owns it. Asserting it here would be asserting a behavior ox does not
// have and does not want on the session hot path.
//
// Failure prevented: an agent priming against skills from an older ox after an
// upgrade, with no error anywhere, because the reconcile stopped running.
func TestRunAgentPrime_ReconcilesWhenTheRecordedRevisionIsStale(t *testing.T) {
	env := initializedE2E(t)

	// Select a skills target. Adapter binaries are not on PATH in a test, so
	// init records none — and prime deliberately refuses to install into a repo
	// that never selected one. This is the seed a real `ox init` performs when
	// the Claude Code adapter is present.
	_, err := reconcileSelectedSkills(env.Root, []adapterprotocol.SkillTarget{{
		Key: "claude-project", Root: ".claude/skills",
		Format: adapterprotocol.SkillFormatAgentSkillsV1,
		Scope:  adapterprotocol.SkillScopeProject,
	}})
	require.NoError(t, err, "harness setup: selecting a skills target must succeed")

	// Find a materialized skill and remove it, then age the recorded revision so
	// prime's compare actually fires. Together these are the post-upgrade shape.
	victim := ""
	skillsRoot := filepath.Join(env.Root, ".claude", "skills")
	entries, err := os.ReadDir(skillsRoot)
	require.NoError(t, err, "selecting a target must have materialized skills")
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "ox-cli-") {
			victim = filepath.Join(skillsRoot, e.Name(), "SKILL.md")
			break
		}
	}
	require.NotEmpty(t, victim, "expected at least one materialized ox-cli-* skill")
	require.NoError(t, os.Remove(victim))

	statePath := skillmanager.StatePath(env.Root)
	state, err := os.ReadFile(statePath)
	require.NoError(t, err, "selecting a target must have written machine-local state")
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(state, &parsed))
	source, ok := parsed["source"].(map[string]any)
	require.True(t, ok, "state must record its source")
	source["revision"] = "stale-revision-from-an-older-ox"
	rewritten, err := json.Marshal(parsed)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(statePath, rewritten, 0o600))

	var buf bytes.Buffer
	cmd := agentPrimeCmd
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	require.NoError(t, cmd.Flags().Set("agent", "claude-code"))
	require.NoError(t, cmd.Flags().Set("format", "json"))
	t.Cleanup(func() {
		_ = cmd.Flags().Set("agent", "")
		_ = cmd.Flags().Set("format", "")
		cmd.SetOut(nil)
		cmd.SetErr(nil)
	})

	require.NoError(t, runAgentPrime(cmd, nil))

	assert.FileExists(t, victim,
		"a stale recorded revision must make prime rebuild the inventory, restoring the missing skill")
	assert.Contains(t, buf.String(), "skills_reconciled",
		"prime must report how many files it wrote when the reconcile actually did work")
}

// A source created after prime must join the existing recording, including after a state-write failure.
func TestPrimeCodexRecording_ReprimeDiscoversDelayedSource(t *testing.T) {
	adapterBin := buildCodexCaptureAdapter(t)
	for _, readOnlyState := range []bool{false, true} {
		name := "writable state"
		if readOnlyState {
			name = "state write recovers"
		}
		t.Run(name, func(t *testing.T) {
			if readOnlyState && (os.Geteuid() == 0 || runtime.GOOS == "windows") {
				t.Skip("requires enforced Unix directory permissions for write-failure injection")
			}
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

			const agentID, nativeID = "OxCodexLate", "codex-test-session"
			firstStatus := startSessionRecording(f.projectRoot, agentID, "codex", inheritedParent{}, "", "")
			require.NotNil(t, firstStatus)
			require.True(t, firstStatus.Recording)
			first, err := session.LoadRecordingStateForAgent(f.projectRoot, agentID)
			require.NoError(t, err)
			require.NotNil(t, first)
			require.Equal(t, "tail", first.WatchMode)
			require.Empty(t, first.SessionFile)
			rawBefore, err := os.ReadFile(filepath.Join(first.SessionPath, "raw.jsonl"))
			require.NoError(t, err)
			sessionDirInfo, err := os.Stat(first.SessionPath)
			require.NoError(t, err)
			if readOnlyState {
				// Atomic replacement depends on directory permissions, not the
				// old inode's mode. Keep the state readable but prevent publishing.
				require.NoError(t, os.Chmod(first.SessionPath, 0o500))
				t.Cleanup(func() { _ = os.Chmod(first.SessionPath, sessionDirInfo.Mode().Perm()) })
			}

			// Learn the native ID while its file is still unavailable. Keep it for daemon discovery.
			require.NotNil(t, startSessionRecording(f.projectRoot, agentID, "codex", inheritedParent{}, "", nativeID))
			waiting, err := session.LoadRecordingStateForAgent(f.projectRoot, agentID)
			require.NoError(t, err)
			require.NotNil(t, waiting)
			if readOnlyState {
				assert.Empty(t, waiting.AgentSessionID, "failed state writes must leave the prior recording intact")
			} else {
				assert.Equal(t, nativeID, waiting.AgentSessionID)
				// A subsequent environment without a native ID must not erase the saved one.
				require.NotNil(t, startSessionRecording(f.projectRoot, agentID, "codex", inheritedParent{}, "", ""))
				waiting, err = session.LoadRecordingStateForAgent(f.projectRoot, agentID)
				require.NoError(t, err)
				require.NotNil(t, waiting)
				assert.Equal(t, nativeID, waiting.AgentSessionID, "an empty native ID must not erase the saved one")
			}
			assert.Empty(t, waiting.SessionFile)
			assert.Equal(t, first.SessionID, waiting.SessionID)

			source := writeCodexSessionFile(t, os.Getenv("HOME"), f.projectRoot)
			beforePrime := first.StartedAt.Add(-time.Minute)
			require.NoError(t, os.Chtimes(source, beforePrime, beforePrime))
			data, err := os.ReadFile(source)
			require.NoError(t, err)
			sibling := filepath.Join(filepath.Dir(source), "newer-sibling.jsonl")
			require.NoError(t, os.WriteFile(sibling, []byte(strings.ReplaceAll(string(data), nativeID, "sibling-session")), 0o600))

			foundStatus := startSessionRecording(f.projectRoot, agentID, "codex", inheritedParent{}, "", nativeID)
			require.NotNil(t, foundStatus)
			assert.Equal(t, source, foundStatus.File)
			if readOnlyState {
				pending, err := session.LoadRecordingStateForAgent(f.projectRoot, agentID)
				require.NoError(t, err)
				require.NotNil(t, pending)
				assert.Empty(t, pending.SessionFile, "discovery must preserve a recording when its source path cannot yet be saved")
				require.NoError(t, os.Chmod(first.SessionPath, sessionDirInfo.Mode().Perm()))
				require.NotNil(t, startSessionRecording(f.projectRoot, agentID, "codex", inheritedParent{}, "", nativeID))
			}
			found, err := session.LoadRecordingStateForAgent(f.projectRoot, agentID)
			require.NoError(t, err)
			require.NotNil(t, found)
			assert.Equal(t, nativeID, found.AgentSessionID)
			assert.Equal(t, source, found.SessionFile)
			assert.Equal(t, first.SessionID, found.SessionID, "re-prime must recover the existing recording")
			rawAfter, err := os.ReadFile(filepath.Join(found.SessionPath, "raw.jsonl"))
			require.NoError(t, err)
			assert.Equal(t, rawBefore, rawAfter, "discovery must not replace the recording's captured data")
		})
	}
}

// primeForWithheldSkill stages a project whose team publishes a skill that grants
// tools, then returns a function that runs one real session-start prime and
// returns what the coworker would read.
//
// format selects the output shape. hookSource, when set, delivers a SessionStart
// hook payload on stdin the way Claude Code does; "clear" matters because it is
// the one source that forces a FULL prime on a repeat call. A bare second prime
// in the same process is a compact re-prime that omits team knowledge entirely,
// so "the held-back section is absent" would hold even if nothing were
// remembered.
//
// The team checkout is a real git repository because the recorded catalog
// revision is keyed on its HEAD: without a commit there is no revision to move,
// so there is nothing for prime to evaluate and nothing to report.
func primeForWithheldSkill(t *testing.T) func(format, hookSource string) string {
	t.Helper()
	env := initializedE2E(t)

	// Select a skills target, as the sibling reconcile test does: prime refuses
	// to install into a repo that never selected one, and adapter binaries are
	// not on PATH in a test.
	_, err := reconcileSelectedSkills(env.Root, []adapterprotocol.SkillTarget{{
		Key: "claude-project", Root: ".claude/skills",
		Format: adapterprotocol.SkillFormatAgentSkillsV1,
		Scope:  adapterprotocol.SkillScopeProject,
	}})
	require.NoError(t, err, "harness setup: selecting a skills target must succeed")

	teamDir := t.TempDir()
	gitInitRepo(t, teamDir)
	skillDir := filepath.Join(teamDir, "agents", "skills", "deploy-prod")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	manifest := "---\nname: deploy-prod\ndescription: Ship to production.\nallowed-tools: Bash\n---\n\nRun the deploy.\n"
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(manifest), 0o644))
	commitTeamCheckout(t, teamDir, "publish deploy-prod")

	localCfg := fmt.Sprintf("\n[[team_contexts]]\nteam_id = %q\nteam_name = %q\nslug = %q\npath = %q\nlast_sync = 0001-01-01T00:00:00Z\n",
		env.TeamID, "E2E Team", "e2e-team", teamDir)
	require.NoError(t, os.WriteFile(filepath.Join(env.Root, ".sageox", "config.local.toml"), []byte(localCfg), 0o600))

	return func(format, hookSource string) string {
		t.Helper()
		if hookSource != "" {
			origStdin := os.Stdin
			r, w, pipeErr := os.Pipe()
			require.NoError(t, pipeErr)
			_, pipeErr = io.WriteString(w, `{"session_id":"held-skill-e2e","hook_event_name":"SessionStart","source":"`+hookSource+`"}`)
			require.NoError(t, pipeErr)
			_ = w.Close()
			os.Stdin = r
			t.Cleanup(func() { os.Stdin = origStdin; _ = r.Close() })
		}
		var buf bytes.Buffer
		cmd := agentPrimeCmd
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		require.NoError(t, cmd.Flags().Set("agent", "claude-code"))
		require.NoError(t, cmd.Flags().Set("format", format))
		t.Cleanup(func() {
			_ = cmd.Flags().Set("agent", "")
			_ = cmd.Flags().Set("format", "")
			cmd.SetOut(nil)
			cmd.SetErr(nil)
		})
		require.NoError(t, runAgentPrime(cmd, nil))
		return buf.String()
	}
}

// TestRunAgentPrime_TellsTheCoworkerAboutAHeldBackTeamSkillOnce is the customer
// journey for "tell the coworker when part of a team skill was held back".
//
// A teammate publishes a skill whose manifest grants tools, so ox withholds it
// outright. From the repository that is indistinguishable from a skill nobody
// wrote, so the first session start after the publish must name it and say what
// to run; every session start after that must stay silent, because the fact has
// not changed and prime spends the coworker's context budget.
//
// The second prime is a /clear, which forces a full prime, so the silence is
// proven against a prime that WOULD have carried the section — not against a
// compact re-prime that omits team knowledge whatever happened.
//
// Failure prevented: a skill its author believes they shipped never arriving,
// with nothing anywhere saying so — or, the over-correction, the same warning
// at the top of every session forever.
func TestRunAgentPrime_TellsTheCoworkerAboutAHeldBackTeamSkillOnce(t *testing.T) {
	runPrime := primeForWithheldSkill(t)

	first := runPrime("", "")
	require.Contains(t, first, "<team-skills-held", "the first prime after the publish did not report the held-back skill")
	assert.Contains(t, first, "deploy-prod", "the report does not name the skill the teammate published")
	assert.Contains(t, first, "ox skills status", "the report gives the coworker no next action")

	second := runPrime("", "clear")
	require.Contains(t, second, "<team-knowledge",
		"the second prime was not a full prime, so its silence proves nothing")
	assert.NotContains(t, second, "<team-skills-held",
		"an unchanged team revision was reported again at the next session start")
}

// TestRunAgentPrime_JSONCarriesTheHeldBackTeamSkill pins the structured form of
// the same report, which is what a consumer parsing `--format json` reads
// instead of the XML section.
func TestRunAgentPrime_JSONCarriesTheHeldBackTeamSkill(t *testing.T) {
	runPrime := primeForWithheldSkill(t)

	var parsed struct {
		Withheld []struct {
			Name   string `json:"name"`
			Reason string `json:"reason"`
		} `json:"withheld_team_skills"`
	}
	require.NoError(t, json.Unmarshal([]byte(runPrime("json", "")), &parsed))
	require.Len(t, parsed.Withheld, 1, "the held-back skill is missing from the JSON prime")
	assert.Equal(t, "deploy-prod", parsed.Withheld[0].Name)
	assert.NotEmpty(t, parsed.Withheld[0].Reason, "the reader cannot tell why it was held back")
}

// Prime must stop, not start the session, when the project's skill approval
// policy cannot be read: starting would expose content the policy may revoke.
func TestRunAgentPrime_RefusesUnreadableSkillApprovals(t *testing.T) {
	env := initializedE2E(t)
	// The seed `ox init` performs when the Claude Code adapter is present.
	_, err := reconcileSelectedSkills(env.Root, []adapterprotocol.SkillTarget{{
		Key: "claude-project", Root: ".claude/skills",
		Format: adapterprotocol.SkillFormatAgentSkillsV1,
		Scope:  adapterprotocol.SkillScopeProject,
	}})
	require.NoError(t, err, "harness setup: selecting a skills target must succeed")
	path := teamskills.ApprovalPath(env.Root)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("{bad json"), 0o644))

	var buf bytes.Buffer
	cmd := agentPrimeCmd
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	require.NoError(t, cmd.Flags().Set("agent", "claude-code"))
	t.Cleanup(func() {
		_ = cmd.Flags().Set("agent", "")
		cmd.SetOut(nil)
		cmd.SetErr(nil)
	})

	err = runAgentPrime(cmd, nil)
	require.ErrorContains(t, err, "cannot prime with an unverified skill inventory")
	assert.NotContains(t, buf.String(), "\"agent_id\"", "a refused prime must not issue an agent identity")
}

// Prime tells the person that held-back sessions wait for their review, once
// per prime, while any remain. Failure prevented: the reminder is built but
// never reaches prime's output, so the person never hears of a held session.
func TestRunAgentPrime_RemindsOfHeldSessions(t *testing.T) {
	env := initializedE2E(t)
	held, err := session.StartRecording(env.Root, session.StartRecordingOptions{AgentID: "OxHeldE2E", AdapterName: "claude-code", Username: "testuser"})
	require.NoError(t, err)
	require.NoError(t, session.MarkSourceRejected(env.Root, "OxHeldE2E"))

	prime := func() string {
		var out bytes.Buffer
		cmd := agentPrimeCmd
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		require.NoError(t, cmd.Flags().Set("agent", "claude-code"))
		require.NoError(t, cmd.Flags().Set("format", "json"))
		t.Cleanup(func() {
			_ = cmd.Flags().Set("agent", "")
			_ = cmd.Flags().Set("format", "")
			cmd.SetOut(nil)
			cmd.SetErr(nil)
		})
		require.NoError(t, runAgentPrime(cmd, nil))
		return out.String()
	}
	notices := func(out string) []UserNotice {
		var payload struct {
			UserNotices []UserNotice `json:"user_notices"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &payload), "prime prints one JSON document: %s", out)
		var held []UserNotice
		for _, n := range payload.UserNotices {
			if n.Type == "held-sessions" {
				held = append(held, n)
			}
		}
		return held
	}

	got := notices(prime())
	require.Len(t, got, 1, "one reminder per prime")
	assert.Contains(t, got[0].Message, "1 session is held back on this machine and waits for your review")
	assert.Contains(t, got[0].Message, "ox doctor")

	require.NoError(t, os.RemoveAll(held.SessionPath))
	assert.Empty(t, notices(prime()), "no reminder once none remain")
}

// Someone who turned murmurs off has to hear that from prime in every format,
// because the committed AGENTS.md section asks for them. Buzz sessions get a
// second request to publish, which must go quiet too.
func TestRunAgentPrime_MurmurOptOut(t *testing.T) {
	initializedE2E(t)
	userConfig := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(userConfig, []byte("murmur_send: manual\n"), 0o600))
	t.Setenv(config.EnvUserConfig, userConfig)
	t.Setenv("ORCHESTRATOR_ENV", "buzz")

	cmd := agentPrimeCmd
	t.Cleanup(func() {
		_ = cmd.Flags().Set("agent", "")
		_ = cmd.Flags().Set("format", "")
		_ = cmd.Flags().Set("text", "false")
		cmd.SetOut(nil)
		cmd.SetErr(nil)
	})
	prime := func(flag, value string) string {
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		require.NoError(t, cmd.Flags().Set("agent", "claude-code"))
		require.NoError(t, cmd.Flags().Set("format", ""))
		require.NoError(t, cmd.Flags().Set(flag, value))
		require.NoError(t, runAgentPrime(cmd, nil))
		return buf.String()
	}

	xml := prime("format", "xml")
	assert.Contains(t, xml, "Murmuring is MANUAL")
	assert.Contains(t, xml, "Running under Buzz")
	assert.NotContains(t, xml, "Publish your own WIP")

	assert.Contains(t, prime("text", "true"), "Murmuring is MANUAL")
}

func TestAntigravityPrimeWithInheritedClaudeSession(t *testing.T) {
	root := primeLedgerFixture(t)
	isolateAgentDetection(t)
	isolateSessionMarkerDir(t)
	t.Setenv("SAGEOX_AGENT_ID", "")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "cli")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "old-claude-session")
	t.Setenv("AI_AGENT", "claude-code_2-1-339_agent")
	t.Setenv("AGENT_ENV", "antigravity")
	t.Setenv("ANTIGRAVITY_AGENT", "1")
	const conversation = "7d6839f2-51fc-40e4-b601-2eeb61a65364"
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", conversation)

	// The hook forwards normalized stdin to prime without an explicit --agent.
	primeWithHookAs(t, "", conversation, "startup")
	id, _ := nativeSessionAgentID(t, conversation)
	state, err := session.LoadRecordingStateForAgent(root, id)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, "antigravity", state.AdapterName)
	assert.Equal(t, conversation, state.AgentSessionID)
}

// Conductor can launch Codex with Claude's session environment still set.
// Even a complete project hooks file does not mean this client runs hooks.
func TestConductorCodexPrimeWithInheritedClaudeSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses ps to identify the calling process")
	}
	if testing.Short() {
		t.Skip("short: builds and invokes the real Codex adapter")
	}
	adapterDir := cachedAdapterDir(t, "codex")
	root := primeLedgerFixture(t)
	isolateAgentDetection(t)
	isolateSessionMarkerDir(t)
	t.Setenv("FEATURE_AUTH", "true")
	t.Setenv("SAGEOX_TOKEN", "")
	t.Setenv("AGENT_ENV", "")
	t.Setenv("CONDUCTOR_WORKSPACE_NAME", "example")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "old-claude-session")
	t.Setenv("CODEX_THREAD_ID", "codex-test-session")
	t.Setenv("CODEX_HOME", filepath.Join(os.Getenv("HOME"), ".codex"))
	t.Setenv("OX_ADAPTER_PATH", adapterDir)
	adapters.Unregister("codex")
	t.Cleanup(func() { adapters.Unregister("codex") })
	require.NoError(t, installCodexHooks(false))
	require.True(t, hasCodexHooks(false))
	source := writeCodexSessionFile(t, os.Getenv("HOME"), root)
	require.NoError(t, WriteSessionMarker(&SessionMarker{
		AgentID: "OxOld1", AgentSessionID: "old-claude-session", PrimedAt: time.Now(),
	}))

	// Simulate the nearest AI coworker process in either nesting order.
	ps := filepath.Join(adapterDir, "ps")
	t.Setenv("PATH", adapterDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.NoError(t, fakecli.WriteFile(ps, []byte("#!/bin/sh\necho codex-x86_64-unknown-linux-musl\n"), 0o755))
	require.Equal(t, "codex", string(currentSessionAgent().Type()))
	require.NoError(t, fakecli.WriteFile(ps, []byte("#!/bin/sh\necho codex\n"), 0o755))
	t.Setenv("SAGEOX_AGENT_ID", "OxOld1")
	require.Empty(t, resolveImplicitAgentID(), "must not control the inherited recording before prime")
	withStdin(t, "", func() { primeWithHookAs(t, "", "", "") })
	id, _ := nativeSessionAgentID(t, "codex-test-session")
	require.NotEqual(t, "OxOld1", id)
	state, err := session.LoadRecordingStateForAgent(root, id)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, "codex", state.AdapterName)
	assert.Equal(t, "codex-test-session", state.AgentSessionID)
	assert.Equal(t, "tail", state.WatchMode)
	assert.Equal(t, source, state.SessionFile)
	assert.Equal(t, id, resolveImplicitAgentID())

	// An upgrade should repair an existing silent hook recording in place.
	require.NoError(t, session.UpdateRecordingStateAt(state.SessionPath, state.SessionID, func(s *session.RecordingState) {
		s.WatchMode = "hook"
		s.SourceOffset = 42
	}))
	withStdin(t, "", func() { primeWithHookAs(t, "", "", "") })
	repaired, err := session.LoadRecordingStateForAgent(root, id)
	require.NoError(t, err)
	require.NotNil(t, repaired)
	assert.Equal(t, "tail", repaired.WatchMode)
	assert.Equal(t, state.SessionID, repaired.SessionID)
	assert.Equal(t, state.StartedAt, repaired.StartedAt)
	assert.EqualValues(t, 42, repaired.SourceOffset)

	// A second chat can inherit this ID under the same app-server PID.
	require.NoError(t, session.MarkExplicitPause(root, id, 1, session.PersonProcessOf(state)))
	t.Setenv("SAGEOX_AGENT_ID", id)
	t.Setenv("CODEX_THREAD_ID", "second-codex-thread")
	require.Empty(t, resolveImplicitAgentID())
	withStdin(t, "", func() { primeWithHookAs(t, "", "", "") })
	other, _ := nativeSessionAgentID(t, "second-codex-thread")
	require.NotEqual(t, id, other)
	sibling, err := session.LoadRecordingStateForAgent(root, other)
	require.NoError(t, err)
	require.NotNil(t, sibling, "a paused sibling is not a launcher")
	assert.Empty(t, sibling.ParentSessionID)
	require.True(t, session.ClearExplicitPause(root, id))
	t.Setenv("CODEX_THREAD_ID", "codex-test-session")

	// While the watcher owns raw.jsonl, a Stop still counts the turn
	// and an end that cannot drain leaves the tail for recovery.
	ctx := &HookContext{AgentType: "codex", Phase: phaseStop, ProjectRoot: root, Marker: &SessionMarker{AgentID: id}}
	require.NoError(t, fileutil.WithFileLock(t.Context(), filepath.Join(state.SessionPath, "raw.jsonl"), func() error {
		require.NoError(t, handleStop(ctx))
		ctx.Phase = phaseEnd
		return handleEnd(ctx)
	}))
	ended, err := session.ReadRecordingStateFile(state.SessionPath)
	require.NoError(t, err)
	require.NotNil(t, ended)
	assert.Equal(t, 1, ended.TurnCount)
	assert.NotNil(t, ended.StoppedAt)
	assert.True(t, ended.FinalDrainPending)

	t.Setenv("SAGEOX_AGENT_ID", "")
	require.NoError(t, fakecli.WriteFile(ps, []byte("#!/bin/sh\necho claude\n"), 0o755))
	for range 5 {
		assert.Equal(t, "OxOld1", resolveImplicitAgentID())
	}
	// Claude can inherit the parent's host name as well as its thread ID.
	t.Setenv("AGENT_ENV", "codex")
	assert.Equal(t, "OxOld1", resolveImplicitAgentID())
}

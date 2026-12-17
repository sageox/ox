package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/agentx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/oxactivity"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/session"
)

// Made-up identities: nothing here names a real repo, team or recording.
const (
	fileReadRepoID      = "repo_01900000-0000-7000-8000-00000000f11e"
	fileReadOtherRepoID = "repo_01900000-0000-7000-8000-00000000a7e2"
	fileReadTeamID      = "team_fileread"
	fileReadOtherTeamID = "team_fileread_other"
	fileReadAgentID     = "OxFr01"
	fileReadUUID        = "01900000-0000-7000-8000-0000000000d1"
	fileReadOtherUUID   = "01900000-0000-7000-8000-0000000000d2"
)

// fileReadFixture is an initialized project whose Ledger and Team Context
// checkouts sit where the canonical path helpers put them, inside a per-test
// data directory, with a second repo's Ledger and a second team's Team
// Context beside them.
type fileReadFixture struct {
	root, ledger, otherLedger, team, otherTeam string
}

func newFileReadFixture(t *testing.T) *fileReadFixture {
	t.Helper()
	isolateSessionMarkerDir(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv(config.EnvUserConfig, filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv(endpoint.EnvVar, "https://fileread.example.test")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(envStatuslineChained, "")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", t.TempDir())

	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, config.SaveProjectConfig(root, &config.ProjectConfig{
		ConfigVersion: config.CurrentConfigVersion,
		RepoID:        fileReadRepoID,
		TeamID:        fileReadTeamID,
	}))
	ep := endpoint.GetForProject(root)
	f := &fileReadFixture{
		root:        root,
		ledger:      paths.LedgersDataDir(fileReadRepoID, ep),
		otherLedger: paths.LedgersDataDir(fileReadOtherRepoID, ep),
		team:        paths.TeamContextDir(fileReadTeamID, ep),
		otherTeam:   paths.TeamContextDir(fileReadOtherTeamID, ep),
	}
	for _, d := range []string{f.ledger, f.otherLedger, f.team, f.otherTeam} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	return f
}

// writePlan lays out a plan folder as `ox plan save` does.
func writePlan(t *testing.T, ledger, dir, slug string) string {
	t.Helper()
	p := filepath.Join(paths.LedgerPlansDir(ledger), dir)
	require.NoError(t, os.MkdirAll(filepath.Join(p, "feedback"), 0o755))
	meta, err := json.Marshal(map[string]any{"slug": slug, "plan_id": "pln_" + slug, "title": "Made-up plan", "revision": 1})
	require.NoError(t, err)
	for name, body := range map[string]string{
		"meta.json":         string(meta),
		"plan.md":           "# Made-up plan\n",
		"plan.html":         "<!DOCTYPE html><title>Made-up plan</title>",
		"annotations.json":  "[]",
		"feedback/devon.md": "looks fine",
		"../INDEX.md":       "plans index", // directly in data/plans/: no plan's
	} {
		require.NoError(t, os.WriteFile(filepath.Join(p, filepath.FromSlash(name)), []byte(body), 0o644))
	}
	return p
}

// writeDiscussion lays out a discussion folder as the Team Context sync does.
func writeDiscussion(t *testing.T, team, dir, recordingID string) string {
	t.Helper()
	d := filepath.Join(team, "discussions", dir)
	for _, sub := range []string{"distillation", "layers", "derived"} {
		require.NoError(t, os.MkdirAll(filepath.Join(d, sub), 0o755))
	}
	meta, err := json.Marshal(map[string]any{
		"recording_id": recordingID, "context_id": fileReadTeamID, "context_type": "team",
		"created_at": "2026-11-02T10:00:00Z", "recorded_at": "2026-11-02T10:00:00Z",
		"title": "Made-up sync", "user_id": "usr_madeup", "a_field_from_a_newer_writer": true,
	})
	require.NoError(t, err)
	for name, body := range map[string]string{
		"metadata.json":            string(meta),
		"transcript.vtt":           "WEBVTT\n",
		"layers.json":              "{}",
		"distillation/summary.md":  "made-up summary",
		"../INDEX.json":            "{}",
		"../AGENTS.md":             "discussions guide",
		"derived/topics/topic.txt": "",
	} {
		full := filepath.Join(d, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}
	return d
}

func claudeReadInput(t *testing.T, sessionID, path string) *agentx.HookInput {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"file_path": path})
	require.NoError(t, err)
	return &agentx.HookInput{SessionID: sessionID, ToolName: "Read", ToolInput: raw}
}

func agyReadInput(t *testing.T, sessionID, path string) *agentx.HookInput {
	t.Helper()
	// Antigravity CLI's transcript form: each argument a JSON string literal.
	literal, err := json.Marshal(path)
	require.NoError(t, err)
	raw, err := json.Marshal(map[string]string{"Path": string(literal), "StartLine": "1", "EndLine": "200"})
	require.NoError(t, err)
	return &agentx.HookInput{SessionID: sessionID, ToolName: "read_file", ToolInput: raw}
}

func afterTool(t *testing.T, root string, in *agentx.HookInput) {
	t.Helper()
	require.NoError(t, handleAfterTool(&HookContext{
		Phase: phaseAfterTool, AgentType: "claude-code", ProjectRoot: root,
		Marker: &SessionMarker{AgentID: fileReadAgentID}, Input: in,
	}))
}

// TestTeamFileRead_CountsPlansAndDiscussionsOpenedAsFiles drives the real
// PostToolUse handler with file reads (and ox commands for the same items).
// Failure prevented: a plan or discussion the AI coworker opened straight
// from a Ledger or Team Context checkout never shows on the status line, or
// the same item reached as a file and through ox counts twice.
func TestTeamFileRead_CountsPlansAndDiscussionsOpenedAsFiles(t *testing.T) {
	const sid = "claude-session-file-reads"
	tests := []struct {
		name  string
		steps func(t *testing.T, f *fileReadFixture) []*agentx.HookInput
		want  oxactivity.Counts
	}{
		{"plan.md read counts one plan", func(t *testing.T, f *fileReadFixture) []*agentx.HookInput {
			p := writePlan(t, f.ledger, "2026-11-02-auth-rollout", "auth-rollout")
			return []*agentx.HookInput{claudeReadInput(t, sid, filepath.Join(p, "plan.md"))}
		}, oxactivity.Counts{Plans: 1}},
		{"plan read as a file and through ox plan view counts once", func(t *testing.T, f *fileReadFixture) []*agentx.HookInput {
			p := writePlan(t, f.ledger, "2026-11-02-auth-rollout", "auth-rollout")
			b := bashInput(t, "ox plan view auth-rollout")
			b.SessionID = sid
			return []*agentx.HookInput{
				claudeReadInput(t, sid, filepath.Join(p, "plan.md")),
				b,
				claudeReadInput(t, sid, filepath.Join(p, "plan.html")),
			}
		}, oxactivity.Counts{Plans: 1}},
		{"discussion read as a file and through ox conversation show counts once", func(t *testing.T, f *fileReadFixture) []*agentx.HookInput {
			d := writeDiscussion(t, f.team, "2026-11-02-pricing-sync", "rec_"+fileReadUUID)
			b := bashInput(t, "ox conversation show cnv_"+fileReadUUID)
			b.SessionID = sid
			return []*agentx.HookInput{
				claudeReadInput(t, sid, filepath.Join(d, "transcript.vtt")),
				b,
				claudeReadInput(t, sid, filepath.Join(d, "distillation", "summary.md")),
			}
		}, oxactivity.Counts{Discussions: 1}},
		{"plan in another repo's Ledger counts", func(t *testing.T, f *fileReadFixture) []*agentx.HookInput {
			p := writePlan(t, f.otherLedger, "2026-10-30-billing", "billing")
			return []*agentx.HookInput{claudeReadInput(t, sid, filepath.Join(p, "plan.md"))}
		}, oxactivity.Counts{Plans: 1}},
		{"discussion in another team's Team Context counts", func(t *testing.T, f *fileReadFixture) []*agentx.HookInput {
			d := writeDiscussion(t, f.otherTeam, "2026-10-30-standup", "rec_"+fileReadOtherUUID)
			return []*agentx.HookInput{claudeReadInput(t, sid, filepath.Join(d, "layers.json"))}
		}, oxactivity.Counts{Discussions: 1}},
		{"two different plans count two", func(t *testing.T, f *fileReadFixture) []*agentx.HookInput {
			a := writePlan(t, f.ledger, "2026-11-01-alpha", "alpha")
			b := writePlan(t, f.ledger, "2026-11-02-beta", "beta")
			return []*agentx.HookInput{
				claudeReadInput(t, sid, filepath.Join(a, "plan.md")),
				claudeReadInput(t, sid, filepath.Join(b, "plan.md")),
			}
		}, oxactivity.Counts{Plans: 2}},
		{"plan path with a dot segment counts", func(t *testing.T, f *fileReadFixture) []*agentx.HookInput {
			writePlan(t, f.ledger, "2026-11-02-auth-rollout", "auth-rollout")
			path := f.ledger + "/data/./plans/2026-11-02-auth-rollout/plan.md"
			return []*agentx.HookInput{claudeReadInput(t, sid, path)}
		}, oxactivity.Counts{Plans: 1}},
		{"plan path with a repeated separator counts", func(t *testing.T, f *fileReadFixture) []*agentx.HookInput {
			writePlan(t, f.ledger, "2026-11-02-auth-rollout", "auth-rollout")
			path := f.ledger + "/data//plans/2026-11-02-auth-rollout/plan.md"
			return []*agentx.HookInput{claudeReadInput(t, sid, path)}
		}, oxactivity.Counts{Plans: 1}},
		{"agy read_file counts the same as Claude Code's Read", func(t *testing.T, f *fileReadFixture) []*agentx.HookInput {
			p := writePlan(t, f.ledger, "2026-11-02-auth-rollout", "auth-rollout")
			d := writeDiscussion(t, f.team, "2026-11-02-pricing-sync", "rec_"+fileReadUUID)
			return []*agentx.HookInput{
				agyReadInput(t, sid, filepath.Join(p, "plan.md")),
				agyReadInput(t, sid, filepath.Join(d, "transcript.vtt")),
			}
		}, oxactivity.Counts{Plans: 1, Discussions: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFileReadFixture(t)
			for _, in := range tt.steps(t, f) {
				afterTool(t, f.root, in)
			}
			key := oxactivity.StateKey(fileReadAgentID, sid)
			assert.Equal(t, tt.want, oxactivity.LoadState(f.root, key).Counts())
		})
	}
}

// TestTeamFileRead_NonItemFilesCountNothing checks every read that names no
// plan or discussion. Failure prevented: the bar counts metadata, indexes,
// feedback, or a look-alike path outside every checkout as team context the
// AI coworker read, or a setting of "off" still writes state.
func TestTeamFileRead_NonItemFilesCountNothing(t *testing.T) {
	const sid = "claude-session-non-items"
	tests := []struct {
		name       string
		statusline string
		path       func(t *testing.T, f *fileReadFixture) string
	}{
		{name: "plan meta.json alone", path: func(t *testing.T, f *fileReadFixture) string {
			return filepath.Join(writePlan(t, f.ledger, "2026-11-02-p", "p"), "meta.json")
		}},
		{name: "plan annotations.json", path: func(t *testing.T, f *fileReadFixture) string {
			return filepath.Join(writePlan(t, f.ledger, "2026-11-02-p", "p"), "annotations.json")
		}},
		{name: "plan feedback file", path: func(t *testing.T, f *fileReadFixture) string {
			return filepath.Join(writePlan(t, f.ledger, "2026-11-02-p", "p"), "feedback", "devon.md")
		}},
		{name: "file directly in data/plans", path: func(t *testing.T, f *fileReadFixture) string {
			writePlan(t, f.ledger, "2026-11-02-p", "p")
			return filepath.Join(paths.LedgerPlansDir(f.ledger), "INDEX.md")
		}},
		{name: "discussion metadata.json alone", path: func(t *testing.T, f *fileReadFixture) string {
			return filepath.Join(writeDiscussion(t, f.team, "2026-11-02-d", "rec_"+fileReadUUID), "metadata.json")
		}},
		{name: "discussions/INDEX.json", path: func(t *testing.T, f *fileReadFixture) string {
			writeDiscussion(t, f.team, "2026-11-02-d", "rec_"+fileReadUUID)
			return filepath.Join(f.team, "discussions", "INDEX.json")
		}},
		{name: "discussions/AGENTS.md", path: func(t *testing.T, f *fileReadFixture) string {
			writeDiscussion(t, f.team, "2026-11-02-d", "rec_"+fileReadUUID)
			return filepath.Join(f.team, "discussions", "AGENTS.md")
		}},
		{name: "look-alike plan outside every checkout", path: func(t *testing.T, f *fileReadFixture) string {
			fake := filepath.Join(t.TempDir(), "ledger")
			return filepath.Join(writePlan(t, fake, "2026-11-02-p", "p"), "plan.md")
		}},
		{name: "look-alike discussion in the project itself", path: func(t *testing.T, f *fileReadFixture) string {
			return filepath.Join(writeDiscussion(t, f.root, "2026-11-02-d", "rec_"+fileReadUUID), "transcript.vtt")
		}},
		{name: "project source file", path: func(t *testing.T, f *fileReadFixture) string {
			p := filepath.Join(f.root, "main.go")
			require.NoError(t, os.WriteFile(p, []byte("package main\n"), 0o644))
			return p
		}},
		{name: "session file in the Ledger", path: func(t *testing.T, f *fileReadFixture) string {
			p := filepath.Join(f.ledger, "sessions", "2026-11-02-made-up", "summary.md")
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte("made-up summary"), 0o644))
			return p
		}},
		{name: "statusline off", statusline: "off", path: func(t *testing.T, f *fileReadFixture) string {
			return filepath.Join(writePlan(t, f.ledger, "2026-11-02-p", "p"), "plan.md")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFileReadFixture(t)
			if tt.statusline != "" {
				require.NoError(t, SetConfigValue("statusline", tt.statusline, ConfigLevelUser, ""))
			}
			afterTool(t, f.root, claudeReadInput(t, sid, tt.path(t, f)))
			assert.NoFileExists(t, oxactivity.StatePath(f.root, oxactivity.StateKey(fileReadAgentID, sid)))
		})
	}
}

// TestTeamFileRead_BrokenMetadataCountsNothing covers metadata that cannot
// name the item. Failure prevented: an unreadable or hostile metadata file
// fails the hook, or an error is counted as if it named an item.
func TestTeamFileRead_BrokenMetadataCountsNothing(t *testing.T) {
	const sid = "claude-session-broken-meta"
	tests := []struct {
		name  string
		setup func(t *testing.T, f *fileReadFixture) string // returns the path read
	}{
		{"plan meta.json is a directory", func(t *testing.T, f *fileReadFixture) string {
			p := writePlan(t, f.ledger, "2026-11-02-p", "p")
			require.NoError(t, os.Remove(filepath.Join(p, "meta.json")))
			require.NoError(t, os.Mkdir(filepath.Join(p, "meta.json"), 0o755))
			return filepath.Join(p, "plan.md")
		}},
		{"plan meta.json is corrupt", func(t *testing.T, f *fileReadFixture) string {
			p := writePlan(t, f.ledger, "2026-11-02-p", "p")
			require.NoError(t, os.WriteFile(filepath.Join(p, "meta.json"), []byte("{\"slug\": \"p\"\x00garbage"), 0o644))
			return filepath.Join(p, "plan.md")
		}},
		{"plan meta.json is missing", func(t *testing.T, f *fileReadFixture) string {
			p := writePlan(t, f.ledger, "2026-11-02-p", "p")
			require.NoError(t, os.Remove(filepath.Join(p, "meta.json")))
			return filepath.Join(p, "plan.md")
		}},
		{"plan meta.json is over 64 KiB", func(t *testing.T, f *fileReadFixture) string {
			p := writePlan(t, f.ledger, "2026-11-02-p", "p")
			big := `{"slug":"p","pad":"` + strings.Repeat("x", teamItemMetaMaxBytes) + `"}`
			require.NoError(t, os.WriteFile(filepath.Join(p, "meta.json"), []byte(big), 0o644))
			return filepath.Join(p, "plan.md")
		}},
		{"plan slug is a path, not a slug", func(t *testing.T, f *fileReadFixture) string {
			return filepath.Join(writePlan(t, f.ledger, "2026-11-02-p", "../../etc/passwd"), "plan.md")
		}},
		{"plan meta.json has no slug", func(t *testing.T, f *fileReadFixture) string {
			p := writePlan(t, f.ledger, "2026-11-02-p", "p")
			require.NoError(t, os.WriteFile(filepath.Join(p, "meta.json"), []byte(`{"plan_id":"pln_p","title":"Made-up plan"}`), 0o644))
			return filepath.Join(p, "plan.md")
		}},
		{"plan slug is not a string", func(t *testing.T, f *fileReadFixture) string {
			p := writePlan(t, f.ledger, "2026-11-02-p", "p")
			require.NoError(t, os.WriteFile(filepath.Join(p, "meta.json"), []byte(`{"slug":42}`), 0o644))
			return filepath.Join(p, "plan.md")
		}},
		{"discussion metadata.json is a directory", func(t *testing.T, f *fileReadFixture) string {
			d := writeDiscussion(t, f.team, "2026-11-02-d", "rec_"+fileReadUUID)
			require.NoError(t, os.Remove(filepath.Join(d, "metadata.json")))
			require.NoError(t, os.Mkdir(filepath.Join(d, "metadata.json"), 0o755))
			return filepath.Join(d, "transcript.vtt")
		}},
		{"discussion recording_id is not a conversation id", func(t *testing.T, f *fileReadFixture) string {
			return filepath.Join(writeDiscussion(t, f.team, "2026-11-02-d", "Made-up sync title"), "transcript.vtt")
		}},
		{"discussion recording_id has text around the id", func(t *testing.T, f *fileReadFixture) string {
			return filepath.Join(writeDiscussion(t, f.team, "2026-11-02-d", "see rec_"+fileReadUUID), "transcript.vtt")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFileReadFixture(t)
			afterTool(t, f.root, claudeReadInput(t, sid, tt.setup(t, f)))
			assert.NoFileExists(t, oxactivity.StatePath(f.root, oxactivity.StateKey(fileReadAgentID, sid)))
		})
	}
}

// fileReadStatusline renders the status line Claude Code would show for the
// harness session sid in root.
func fileReadStatusline(t *testing.T, root, sid string) string {
	t.Helper()
	stdin, err := json.Marshal(map[string]any{
		"session_id": sid, "cwd": root,
		"workspace": map[string]string{"current_dir": root, "project_dir": root},
	})
	require.NoError(t, err)
	return renderStatusline(stdin, testStatuslineOptions())
}

// TestTeamFileRead_ClaudeCodeHookShowsOnStatusline runs `ox agent hook
// PostToolUse` as Claude Code does, then renders the status line. Failure
// prevented: the counting exists but is never wired into the hook, so the
// bar a coworker looks at stays blank after the AI coworker read a plan.
func TestTeamFileRead_ClaudeCodeHookShowsOnStatusline(t *testing.T) {
	f := newFileReadFixture(t)
	const sid = "claude-session-e2e-file-read"
	require.NoError(t, WriteSessionMarker(&SessionMarker{AgentID: fileReadAgentID, AgentSessionID: sid, PrimedAt: time.Now()}))
	p := writePlan(t, f.ledger, "2026-11-02-auth-rollout", "auth-rollout")
	d := writeDiscussion(t, f.team, "2026-11-02-pricing-sync", "rec_"+fileReadUUID)

	t.Setenv("AGENT_ENV", "claude-code")
	t.Chdir(f.root)
	prior := ReadHookInput
	t.Cleanup(func() { ReadHookInput = prior })
	for _, path := range []string{filepath.Join(p, "plan.md"), filepath.Join(d, "transcript.vtt")} {
		in := claudeReadInput(t, sid, path)
		in.HookEventName = "PostToolUse"
		ReadHookInput = func() *agentx.HookInput { return in }
		require.NoError(t, runAgentHook([]string{"PostToolUse"}))
	}

	assert.Equal(t, "● ox  1 discussion · 1 plan\n", fileReadStatusline(t, f.root, sid))
}

// TestTeamFileRead_AntigravityHookShowsOnStatusline runs Antigravity CLI's
// PostToolUse payload for a read_file call through the real hook entry.
// Failure prevented: agy's read_file (args under toolCall, path key "Path",
// value a JSON string literal) is never counted, so agy sessions show no
// team context however much the AI coworker read.
func TestTeamFileRead_AntigravityHookShowsOnStatusline(t *testing.T) {
	f := newFileReadFixture(t)
	const sid = "7d6839f2-51fc-40e4-b601-0000f11e0001"
	require.NoError(t, WriteSessionMarker(&SessionMarker{AgentID: fileReadAgentID, AgentSessionID: sid, PrimedAt: time.Now()}))
	p := writePlan(t, f.ledger, "2026-11-02-auth-rollout", "auth-rollout")
	d := writeDiscussion(t, f.team, "2026-11-02-pricing-sync", "rec_"+fileReadUUID)

	for i, path := range []string{filepath.Join(p, "plan.html"), filepath.Join(d, "transcript.vtt")} {
		literal, err := json.Marshal(path)
		require.NoError(t, err)
		raw, err := json.Marshal(map[string]any{
			"conversationId": sid,
			"cwd":            f.root,
			"hookEventName":  "PostToolUse",
			"toolCall": map[string]any{
				"id": "call_" + string(rune('a'+i)), "name": "read_file",
				"args": map[string]any{"Path": string(literal), "StartLine": "1", "EndLine": "200"},
			},
		})
		require.NoError(t, err)
		var out bytes.Buffer
		require.NoError(t, runAntigravityAgentHook("PostToolUse", &agentx.HookInput{RawBytes: raw}, &out))
	}

	assert.Equal(t, "● ox  1 discussion · 1 plan\n", fileReadStatusline(t, f.root, sid))
}

// TestTeamFileRead_FailedReadCountsNothing runs a read the harness reports as
// failed through the real hook entries. Failure prevented: the status line
// credits a plan or discussion the AI coworker never received, because its
// metadata was readable even though the read itself errored.
func TestTeamFileRead_FailedReadCountsNothing(t *testing.T) {
	const sid = "7d6839f2-51fc-40e4-b601-0000f11e0002"
	tests := []struct {
		name string
		run  func(t *testing.T, f *fileReadFixture, path string)
	}{
		{"antigravity read_file with an error", func(t *testing.T, f *fileReadFixture, path string) {
			literal, err := json.Marshal(path)
			require.NoError(t, err)
			raw, err := json.Marshal(map[string]any{
				"conversationId": sid,
				"cwd":            f.root,
				"hookEventName":  "PostToolUse",
				"toolCall": map[string]any{
					"id": "call_failed", "name": "read_file",
					"args": map[string]any{"Path": string(literal)},
				},
				"error": "made-up read failure",
			})
			require.NoError(t, err)
			var out bytes.Buffer
			require.NoError(t, runAntigravityAgentHook("PostToolUse", &agentx.HookInput{RawBytes: raw}, &out))
		}},
		{"claude code Read with a tool error", func(t *testing.T, f *fileReadFixture, path string) {
			in := claudeReadInput(t, sid, path)
			in.ToolError = "made-up read failure"
			afterTool(t, f.root, in)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFileReadFixture(t)
			require.NoError(t, WriteSessionMarker(&SessionMarker{AgentID: fileReadAgentID, AgentSessionID: sid, PrimedAt: time.Now()}))
			p := writePlan(t, f.ledger, "2026-11-02-auth-rollout", "auth-rollout")
			tt.run(t, f, filepath.Join(p, "plan.md"))
			assert.NoFileExists(t, oxactivity.StatePath(f.root, oxactivity.StateKey(fileReadAgentID, sid)))
		})
	}
}

// TestTeamFileRead_RejectedNameStaysOutOfTheError checks the error a rejected
// slug or recording_id produces, which the hook writes to the debug log.
// Failure prevented: a credential pasted into a plan's slug or a discussion's
// recording_id is copied into ox's log when the value fails validation.
func TestTeamFileRead_RejectedNameStaysOutOfTheError(t *testing.T) {
	const sid = "claude-session-rejected-name"
	const planted = "made-up-token-ZXhhbXBsZQ"
	tests := []struct {
		name string
		path func(t *testing.T, f *fileReadFixture) string
	}{
		{"plan slug", func(t *testing.T, f *fileReadFixture) string {
			return filepath.Join(writePlan(t, f.ledger, "2026-11-02-p", "not a slug "+planted), "plan.md")
		}},
		{"discussion recording_id", func(t *testing.T, f *fileReadFixture) string {
			return filepath.Join(writeDiscussion(t, f.team, "2026-11-02-d", "not an id "+planted), "transcript.vtt")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFileReadFixture(t)
			refType, ref, err := teamFileReadItem(f.root, claudeReadInput(t, sid, tt.path(t, f)))
			require.Error(t, err, "a rejected name must be an error, not an empty ref")
			assert.Empty(t, refType+ref)
			assert.NotContains(t, err.Error(), planted)
		})
	}
}

// TestTeamFileRead_BindsToTheLiveRecording reads a plan during a live ox
// recording. Failure prevented: a file read counts under no recording, so the
// next recording adopts it and the bar shows a plan `ox session report` does
// not count for that recording.
func TestTeamFileRead_BindsToTheLiveRecording(t *testing.T) {
	f := newFileReadFixture(t)
	const sid = "claude-session-file-read-recording"
	rec, err := session.StartRecording(f.root, session.StartRecordingOptions{
		AgentID: fileReadAgentID, AdapterName: "claude-code", AgentSessionID: sid,
	})
	require.NoError(t, err)
	p := writePlan(t, f.ledger, "2026-11-02-auth-rollout", "auth-rollout")

	afterTool(t, f.root, claudeReadInput(t, sid, filepath.Join(p, "plan.md")))

	got := oxactivity.LoadState(f.root, oxactivity.StateKey(fileReadAgentID, sid))
	assert.Equal(t, oxactivity.Counts{Plans: 1}, got.Counts())
	assert.Equal(t, rec.SessionID, got.Recording)
}

// TestTeamFileRead_UnwritableStateCountsNothing makes the status-line state
// unwritable (a file where its folder belongs). Failure prevented: a failed
// state write fails the tool-call hook, interrupting the AI coworker's turn,
// instead of counting nothing.
func TestTeamFileRead_UnwritableStateCountsNothing(t *testing.T) {
	f := newFileReadFixture(t)
	const sid = "claude-session-unwritable-state"
	cache := filepath.Join(f.root, ".sageox", "cache")
	require.NoError(t, os.MkdirAll(cache, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cache, "statusline"), []byte("not a folder"), 0o644))
	p := writePlan(t, f.ledger, "2026-11-02-auth-rollout", "auth-rollout")

	afterTool(t, f.root, claudeReadInput(t, sid, filepath.Join(p, "plan.md"))) // requires no error

	assert.Equal(t, oxactivity.Counts{}, oxactivity.LoadState(f.root, oxactivity.StateKey(fileReadAgentID, sid)).Counts())
}

// TestTeamFileRead_BlankEndpointDoesNotPanic sets the endpoint to blanks,
// which normalizes to "". Failure prevented: the Ledger and Team Context
// data-dir helpers panic on an empty endpoint, so the hook crashes on every
// read of a plan; with no endpoint another repo's Ledger cannot be located,
// so its plan counts nothing.
func TestTeamFileRead_BlankEndpointDoesNotPanic(t *testing.T) {
	f := newFileReadFixture(t)
	const sid = "claude-session-blank-endpoint"
	other := writePlan(t, f.otherLedger, "2026-10-30-billing", "billing")
	t.Setenv(endpoint.EnvVar, "   ")
	require.Empty(t, endpoint.GetForProject(f.root), "the fixture must reach the empty-endpoint branch")

	in := claudeReadInput(t, sid, filepath.Join(other, "plan.md"))
	assert.NotPanics(t, func() { recordTeamFileRead(f.root, fileReadAgentID, in) })
	assert.NoFileExists(t, oxactivity.StatePath(f.root, oxactivity.StateKey(fileReadAgentID, sid)))
}

// TestTeamFileRead_UnreadableMetadataCountsNothing makes the plan's meta.json
// unreadable. Failure prevented: a metadata file the hook can see but not
// open fails the hook or is counted. Unix only: os.Chmod does not deny reads
// on Windows, and root reads any file.
func TestTeamFileRead_UnreadableMetadataCountsNothing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Chmod(0) does not make a file unreadable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-0 file")
	}
	f := newFileReadFixture(t)
	const sid = "claude-session-unreadable-meta"
	p := writePlan(t, f.ledger, "2026-11-02-p", "p")
	meta := filepath.Join(p, "meta.json")
	require.NoError(t, os.Chmod(meta, 0))
	t.Cleanup(func() { _ = os.Chmod(meta, 0o644) })
	_, err := os.ReadFile(meta)
	require.Error(t, err, "the fixture must make meta.json unreadable")

	afterTool(t, f.root, claudeReadInput(t, sid, filepath.Join(p, "plan.md")))
	assert.NoFileExists(t, oxactivity.StatePath(f.root, oxactivity.StateKey(fileReadAgentID, sid)))
}

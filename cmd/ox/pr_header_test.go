package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/flags"
	"github.com/sageox/ox/internal/session"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// --- Command-level proofs: drive the real runPRHeader against a real project ---
//
// These exercise the JOIN the unit tests above cannot: a coworker standing in
// their repo runs `ox pr header`, and the command resolves config + endpoint,
// links the work, and either emits the credit line or honestly no-ops. The
// resolver/render unit tests prove the pieces; these prove the whole flow.

// prHeaderProject builds a real git+.sageox project (team optional) and isolates
// user config so the host's real ~/.sageox cannot bleed into the resolved value.
// cwd is set to the project so findGitRoot resolves it the way it does for a
// coworker in their repo.
func prHeaderProject(t *testing.T, withTeam bool) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short: real git + config file writes")
	}
	root := t.TempDir()
	runGit(t, root, "init")
	sageox := filepath.Join(root, ".sageox")
	require.NoError(t, os.MkdirAll(sageox, 0o755))
	cfgJSON := `{"config_version":"2","repo_id":"repo_prheader","endpoint":"https://sageox.ai"}`
	if withTeam {
		cfgJSON = `{"config_version":"2","repo_id":"repo_prheader","endpoint":"https://sageox.ai","team":"acme","team_name":"Acme Rockets"}`
	}
	require.NoError(t, os.WriteFile(filepath.Join(sageox, "config.json"), []byte(cfgJSON), 0o644))

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("OX_USER_CONFIG", filepath.Join(home, "user-config.yaml"))
	t.Setenv("SAGEOX_ENDPOINT", "")
	// The test process inherits the ambient session's SAGEOX_AGENT_ID; clear it so
	// session discovery falls back to the workspace lookup our fixtures seed,
	// rather than an agent lookup that never matches the temp project.
	t.Setenv("SAGEOX_AGENT_ID", "")
	t.Chdir(root)
	return root
}

// buildPRHeaderCmd carries exactly the flags runPRHeader reads, so the test can
// drive the real command function without the persistent-flag merge of the full
// root tree. Output is captured on the returned buffers.
func buildPRHeaderCmd() (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	c := &cobra.Command{Use: "header"}
	f := c.Flags()
	f.StringArray("session", nil, "")
	f.StringArray("plan", nil, "")
	f.StringArray("discussion", nil, "")
	f.Bool("allow-unconfirmed", false, "")
	f.Bool("json", false, "")
	var out, errb bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&errb)
	return c, &out, &errb
}

// TestPRHeaderCommand_JSONContract proves the --json shape an agent consumes:
// the paste-ready markdown, the resolved links, and the behavioral guidance. The
// guidance ships in the payload — not only in a SKILL body — because skills are
// Claude-only and Codex/Droid install no commands, so a rule that lives only in a
// skill never reaches them.
// Failure prevented: an agent pastes markup that does not link the work it
// claims, or a non-Claude coworker never learns the paste-verbatim rule.
func TestPRHeaderCommand_JSONContract(t *testing.T) {
	prHeaderProject(t, true)

	c, out, _ := buildPRHeaderCmd()
	require.NoError(t, c.Flags().Set("json", "true"))
	require.NoError(t, c.Flags().Set("plan", "pln_4d8e2f"))
	require.NoError(t, c.Flags().Set("discussion", "cnv_019ff2f5"))
	require.NoError(t, runPRHeader(c, nil))

	var resp prHeaderResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &resp))

	require.NotEmpty(t, resp.Markdown, "markdown must be present")
	require.Contains(t, resp.Markdown, "<!-- sageox:pr-header v2 -->", "carries the bumped idempotency marker")
	require.Contains(t, resp.Markdown, "Acme&nbsp;Rockets", "names the team (non-breaking)")
	require.Contains(t, resp.Markdown, "https://sageox.ai/plan/pln_4d8e2f", "links the plan")
	require.Contains(t, resp.Markdown, "https://sageox.ai/c/cnv_019ff2f5", "links the discussion")
	require.Equal(t, []string{"https://sageox.ai/plan/pln_4d8e2f"}, resp.Plans)
	require.Equal(t, []string{"https://sageox.ai/c/cnv_019ff2f5"}, resp.Discussions)
	require.NotEmpty(t, resp.Guidance, "guidance must reach non-Claude coworkers via the payload")
	require.Contains(t, resp.Guidance, "VERBATIM", "carries the paste-verbatim rule")
}

// TestPRHeaderCommand_LogoFollowsNewLogoRollout drives the real command with the
// brand rollout resolved the way startup resolves it, and reads the logo off the
// line a coworker would paste.
// Failure prevented: the rollout flips the terminal mark but PR credit lines keep
// the old wordmark forever, or the v5 logo shows up in PR bodies before the
// rollout is on.
func TestPRHeaderCommand_LogoFollowsNewLogoRollout(t *testing.T) {
	tests := []struct {
		name   string
		env    string
		want   string
		absent string
	}{
		{name: "rollout off", env: "", want: "sageox.ai/sageox-wordmark-light.png", absent: "sageox-wordmark-v5"},
		{name: "rollout on", env: "1", want: "sageox-wordmark-v5-inline-green-on-light-", absent: "sageox.ai/sageox-wordmark"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prHeaderProject(t, true)
			t.Setenv("FEATURE_NEW_LOGO", tt.env)
			prev := flagsSnapshot{flags.Get()}
			flags.Init(context.Background(), flags.EnvProvider{})
			t.Cleanup(func() { flags.Init(context.Background(), prev) })

			c, out, _ := buildPRHeaderCmd()
			require.NoError(t, c.Flags().Set("plan", "pln_4d8e2f"))
			require.NoError(t, c.Flags().Set("allow-unconfirmed", "true"))
			require.NoError(t, runPRHeader(c, nil))

			require.Contains(t, out.String(), tt.want)
			require.NotContains(t, out.String(), tt.absent)
		})
	}
}

// TestPRHeaderCommand_OptOutNoOp proves the team/user opt-out: with
// pr_visuals.header off, the real command emits nothing and tells the coworker
// how to turn it back on — it does not stamp an empty block into a PR body.
// Failure prevented: a team that disabled the header still gets it. Red-first:
// make runPRHeader ignore config.PRVisualsHeader and this stdout stays non-empty.
func TestPRHeaderCommand_OptOutNoOp(t *testing.T) {
	prHeaderProject(t, true)
	oxConfigSetRepo(t, "pr_visuals.header", "off")

	c, out, errb := buildPRHeaderCmd()
	require.NoError(t, runPRHeader(c, nil))

	require.Empty(t, strings.TrimSpace(out.String()), "off => no line on stdout")
	require.Contains(t, errb.String(), "pr_visuals.header is off", "explains it is off")
	require.Contains(t, errb.String(), "ox config set pr_visuals.header on", "tells how to re-enable")
}

// TestPRHeaderCommand_TeamAloneEmitsNothing proves the gate: a configured team
// with no session, plan, or discussion to link produces NOTHING. The team name is
// not a credit — the wordmark's /t/ link is chrome, and a mark with nothing behind
// it is a logo stamp on someone else's pull request.
// Failure prevented: SageOx brands a PR it has nothing to show for. Red-first:
// change prheader.Render's guard back to "team name is enough" and the empty-stdout
// assertion fails with a rendered wordmark.
func TestPRHeaderCommand_TeamAloneEmitsNothing(t *testing.T) {
	prHeaderProject(t, true) // team configured, but nothing to link

	c, out, errb := buildPRHeaderCmd()
	require.NoError(t, runPRHeader(c, nil))

	require.Empty(t, strings.TrimSpace(out.String()), "no artifact to link => no line on stdout")
	require.Contains(t, errb.String(), "no session, plan, or discussion to link", "names what was missing")
	require.Contains(t, errb.String(), "a team name alone is not a credit", "explains why")
}

// TestPRHeaderCommand_DiscussionAloneRenders proves the gate keys on ARTIFACTS,
// not on the session specifically: a recorded discussion is enough on its own.
// Failure prevented: the gate is written as a session check and a
// discussion-credited PR silently loses its header.
func TestPRHeaderCommand_DiscussionAloneRenders(t *testing.T) {
	prHeaderProject(t, true)

	c, out, _ := buildPRHeaderCmd()
	require.NoError(t, c.Flags().Set("discussion", "cnv_019ff2f5"))
	require.NoError(t, runPRHeader(c, nil))

	require.Contains(t, out.String(), "https://sageox.ai/c/cnv_019ff2f5", "links the discussion")
	require.Contains(t, out.String(), ">Discussion</a>", "labels it for a reviewer")
}

// TestPRHeaderCommand_WithholdsUnconfirmedSession proves the "reviewer never gets
// a link that cannot open" promise: a live session the server has not confirmed
// yet is NOT linked, the team still renders, and ox explains the link will appear
// once it uploads (and how to force it). Then --allow-unconfirmed opts in and the
// same session IS linked.
// Failure prevented: a PR body ships a /c/ link that 404s until upload catches
// up. Red-first: drop the pending check in autoSessionURL and the withheld
// assertion (no /c/ link, guidance on stderr) fails.
func TestPRHeaderCommand_WithholdsUnconfirmedSession(t *testing.T) {
	root := prHeaderProject(t, true)
	// A real local recording with a valid ses_ id the resolver has NOT confirmed.
	// SessionPath under root/sessions is the legacy search path, discoverable by
	// LoadRecordingStateForWorkspace via the WorkspacePath startFakeRecording sets.
	const pendingID = "ses_01920000-0000-7000-8000-0000000000ab"
	startFakeRecording(t, root, session.RecordingState{
		SessionPath:                filepath.Join(root, "sessions", "2026-08-20T10-00-devon-Oxpend1"),
		SessionID:                  pendingID,
		LifecycleRegistrationState: "pending",
	})

	// Default: unconfirmed session is withheld and explained. With nothing else to
	// link, the gate then suppresses the header entirely — no orphan wordmark.
	c, out, errb := buildPRHeaderCmd()
	require.NoError(t, runPRHeader(c, nil))
	require.NotContains(t, out.String(), "/c/ses_", "an unconfirmed session must not be linked")
	require.Empty(t, strings.TrimSpace(out.String()), "withheld session + nothing else => no header at all")
	require.Contains(t, errb.String(), "not yet server-visible", "explains the link is withheld")
	require.Contains(t, errb.String(), "--allow-unconfirmed", "tells the coworker how to link it anyway")

	// A withheld session but a real plan: the header still renders, proving the
	// gate keys on "any openable artifact", not on the session.
	cp, outp, _ := buildPRHeaderCmd()
	require.NoError(t, cp.Flags().Set("plan", "pln_4d8e2f"))
	require.NoError(t, runPRHeader(cp, nil))
	require.Contains(t, outp.String(), "https://sageox.ai/plan/pln_4d8e2f", "a plan alone carries the header")
	require.NotContains(t, outp.String(), "/c/ses_", "the withheld session is still not linked")

	// --allow-unconfirmed: the coworker opts into a possible 404 and the session
	// IS linked.
	c2, out2, _ := buildPRHeaderCmd()
	require.NoError(t, c2.Flags().Set("allow-unconfirmed", "true"))
	require.NoError(t, runPRHeader(c2, nil))
	require.Contains(t, out2.String(), "https://sageox.ai/c/"+pendingID, "opt-in links the unconfirmed session")
}

// TestPRHeaderCommand_ExplicitRefsWarnUnlessAllowed proves the honest-but-not-
// silent contract for explicit refs: ox cannot verify an arbitrary --session/--plan
// id, so it includes it AS GIVEN and prints a stderr note; --allow-unconfirmed
// accepts the risk and silences the note. The link is emitted either way — an
// unverifiable ref is never silently dropped, nor silently trusted.
// Failure prevented: a typo'd/unuploaded explicit ref lands in a PR with no signal
// to the author that a reviewer may hit a 404.
func TestPRHeaderCommand_ExplicitRefsWarnUnlessAllowed(t *testing.T) {
	prHeaderProject(t, true)

	// Without --allow-unconfirmed: link included, note on stderr.
	c, out, errb := buildPRHeaderCmd()
	require.NoError(t, c.Flags().Set("plan", "pln_unuploaded"))
	require.NoError(t, runPRHeader(c, nil))
	require.Contains(t, out.String(), "https://sageox.ai/plan/pln_unuploaded", "explicit ref is included as given")
	require.Contains(t, errb.String(), "not verified against the server", "explicit ref triggers a stderr note")
	require.Contains(t, errb.String(), "--allow-unconfirmed", "note points to the escape hatch")

	// With --allow-unconfirmed: same link, no note.
	c2, out2, errb2 := buildPRHeaderCmd()
	require.NoError(t, c2.Flags().Set("plan", "pln_unuploaded"))
	require.NoError(t, c2.Flags().Set("allow-unconfirmed", "true"))
	require.NoError(t, runPRHeader(c2, nil))
	require.Contains(t, out2.String(), "https://sageox.ai/plan/pln_unuploaded", "link still included")
	require.NotContains(t, errb2.String(), "not verified against the server", "--allow-unconfirmed silences the note")
}

// TestPRHeaderCommand_LoneWordmarkEmitsNothing covers the fully-degenerate state
// — no team AND nothing to link — as a companion to the team-configured gate test
// above. Both must emit nothing; this one proves the no-team path does not take a
// different branch.
// Failure prevented: a payload-free credit line puts a lone SageOx logo at the
// top of someone's PR.
func TestPRHeaderCommand_LoneWordmarkEmitsNothing(t *testing.T) {
	prHeaderProject(t, false) // no team configured

	c, out, errb := buildPRHeaderCmd()
	require.NoError(t, runPRHeader(c, nil))

	require.Empty(t, strings.TrimSpace(out.String()), "nothing to credit => no line on stdout")
	require.Contains(t, errb.String(), "nothing to paste", "explains there was nothing to credit")
}

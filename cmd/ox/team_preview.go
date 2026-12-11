package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/errkind"
)

// attestPreviewKey is the server's Feature Preview key for Attest.
const attestPreviewKey = "attest"

// teamPreviewClient is the seam between this command's logic and the network;
// *api.RepoClient satisfies it.
type teamPreviewClient interface {
	GetTeamPreview(ctx context.Context, teamRef, key string) (*api.TeamPreviewState, error)
	SetTeamPreview(ctx context.Context, teamRef, key string, enrolled bool) (*api.TeamPreviewState, error)
}

var teamPreviewCmd = &cobra.Command{
	Use:   "preview",
	Short: "Turn team Feature Previews on or off",
	Long: `Turn team Feature Previews on or off.

A Feature Preview is a capability a team opts into. Owners and admins choose
for the whole team; every member can read the setting.

Commands:
  attest     Show or set Attest for a team`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
}

var teamPreviewAttestCmd = &cobra.Command{
	Use:   "attest [on|off]",
	Short: "Show or set Attest for a team",
	Long: `Show or set whether Attest is on for a team.

Attest publishes frozen BDD results with private report evidence. With no
argument, shows the team's current setting. With 'on' or 'off', sets it for
the whole team; only a team owner or admin may.

Name the team with --team; without it, uses this repo's team. Setting it on is
safe to repeat.

With --json, prints a stable object: team, enabled (what is in force now),
setting (on, off, or default when the team never chose), and default_enabled
(what 'default' resolves to).`,
	Example: `  ox team preview attest
  ox team preview attest on
  ox team preview attest off --team acme
  ox team preview attest on --json`,
	Args:      cobra.MaximumNArgs(1),
	ValidArgs: []string{"on", "off"},
	RunE:      runTeamPreviewAttest,
}

func init() {
	teamPreviewAttestCmd.Flags().String("team", "", "Team ID or slug (defaults to this repo's team)")
	teamPreviewAttestCmd.Flags().Bool("json", false, "Output as JSON")

	teamPreviewCmd.AddCommand(teamPreviewAttestCmd)
	teamCmd.AddCommand(teamPreviewCmd)
}

// parseOnOff maps the optional positional argument: "" reads, on/off writes.
func parseOnOff(args []string) (set, enabled bool, err error) {
	if len(args) == 0 {
		return false, false, nil
	}
	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "on":
		return true, true, nil
	case "off":
		return true, false, nil
	}
	return false, false, fmt.Errorf("expected 'on' or 'off', got %q", args[0])
}

func runTeamPreviewAttest(cmd *cobra.Command, args []string) error {
	set, enabled, err := parseOnOff(args)
	if err != nil {
		return err
	}
	jsonMode, _ := cmd.Flags().GetBool("json")
	teamFlag, _ := cmd.Flags().GetString("team")

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	projectRoot, _ := findProjectRoot()
	ep := endpoint.Get()
	if projectRoot != "" {
		ep = endpoint.GetForProject(projectRoot)
	}

	teamRef, label, err := resolveAttestTeam(cmd, projectRoot, teamFlag)
	if err != nil {
		return err
	}
	if !validTeamRef(teamRef) {
		return fmt.Errorf("invalid team reference %q", teamRef)
	}

	token, err := auth.EnsureValidTokenForEndpoint(ep, 300)
	if err != nil {
		return fmt.Errorf("load credentials: %w", err)
	}
	if token == nil || token.AccessToken == "" {
		return errkind.Errorf(errkind.NotLoggedIn, "not authenticated — run 'ox login' first")
	}
	client := api.NewRepoClientWithEndpoint(ep).WithAuthToken(token.AccessToken)

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	return applyAttestPreview(ctx, cmd.OutOrStdout(), client, teamRef, label, set, enabled, jsonMode)
}

// resolveAttestTeam picks the team: --team, else this repo's team. Outside a
// repo --team is required.
func resolveAttestTeam(cmd *cobra.Command, projectRoot, teamFlag string) (ref, label string, err error) {
	if projectRoot != "" {
		return resolveTeamRef(cmd, projectRoot)
	}
	if teamFlag == "" {
		return "", "", fmt.Errorf("no team configured; run 'ox init' in a repo or pass --team")
	}
	return teamFlag, teamFlag, nil
}

type attestPreviewJSON struct {
	Team           string `json:"team"`
	TeamName       string `json:"team_name,omitempty"`
	Preview        string `json:"preview"`
	Enabled        bool   `json:"enabled"`
	Setting        string `json:"setting"`
	DefaultEnabled bool   `json:"default_enabled"`
}

// applyAttestPreview is the testable core: read or set, then render.
func applyAttestPreview(ctx context.Context, w io.Writer, client teamPreviewClient, teamRef, label string, set, enabled, jsonMode bool) error {
	var (
		state *api.TeamPreviewState
		err   error
	)
	if set {
		state, err = client.SetTeamPreview(ctx, teamRef, attestPreviewKey, enabled)
	} else {
		state, err = client.GetTeamPreview(ctx, teamRef, attestPreviewKey)
	}
	if err != nil {
		return describeTeamPreviewError(err, label, set, enabled)
	}

	// the server saved the setting but something else (a global switch) keeps
	// it from taking effect; saying "on" here would be a lie
	if set && state.EffectiveEnabled != enabled {
		return fmt.Errorf("saved Attest %s for %s, but it is still %s there; SageOx has it unavailable for this team right now",
			onOff(enabled), cli.SanitizeTerminalText(label), onOff(state.EffectiveEnabled))
	}

	setting := state.Enrollment
	switch setting {
	case "on", "off":
	default:
		setting = "default"
	}

	if jsonMode {
		name := ""
		if label != teamRef {
			name = label
		}
		return cli.PrintJSONTo(w, attestPreviewJSON{
			Team:           teamRef,
			TeamName:       name,
			Preview:        attestPreviewKey,
			Enabled:        state.EffectiveEnabled,
			Setting:        setting,
			DefaultEnabled: state.DefaultEnabled,
		})
	}

	_, _ = fmt.Fprintf(w, "Attest is %s for %s\n", onOff(state.EffectiveEnabled), cli.SanitizeTerminalText(label))
	if !set {
		detail := setting
		if setting == "default" {
			detail = "default (" + onOff(state.DefaultEnabled) + ")"
		}
		_, _ = fmt.Fprintf(w, "  Setting  %s\n", detail)
		if !state.EffectiveEnabled {
			_, _ = fmt.Fprintf(w, "  Turn on  ox team preview attest on --team %s\n", cli.SanitizeTerminalText(teamRef))
		}
	}
	return nil
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// describeTeamPreviewError turns the API sentinels into actionable messages.
// The server's own reason is shown for a refusal rather than a hardcoded policy
// claim, since who may change a Preview is the server's call.
func describeTeamPreviewError(err error, label string, set, enabled bool) error {
	team := cli.SanitizeTerminalText(label)
	verb := "read"
	if set {
		verb = "turn " + onOff(enabled)
	}
	reason := cli.SanitizeTerminalText(api.TeamPreviewReason(err))

	switch {
	case errors.Is(err, api.ErrTeamPreviewForbidden):
		if reason == "" {
			reason = "not permitted"
		}
		return errkind.Errorf(errkind.Auth, "can't %s Attest for %s: %s ('ox team members' shows who can)", verb, team, reason)
	case errors.Is(err, api.ErrTeamPreviewNotFound):
		return fmt.Errorf("can't %s Attest for %s: no such team or you are not a member of it, or Attest is not available to it (%s); 'ox team list' shows your teams", verb, team, reason)
	case errors.Is(err, api.ErrTeamPreviewUnsupported):
		return fmt.Errorf("can't %s Attest for %s: %w; upgrade ox or ask your SageOx admin", verb, team, err)
	}
	return err
}

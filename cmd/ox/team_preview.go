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
	"github.com/sageox/ox/internal/config"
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

	// resolved before any credential or network work, so a bad --team never
	// reaches the server
	target, err := resolveAttestTarget(initializedProjectRoot(), teamFlag, cmd.Flags().Changed("team"))
	if err != nil {
		return err
	}

	token, err := auth.EnsureValidTokenForEndpoint(target.endpoint, 300)
	if err != nil {
		return fmt.Errorf("load credentials: %w", err)
	}
	if token == nil || token.AccessToken == "" {
		return errkind.Errorf(errkind.NotLoggedIn, "not authenticated — run 'ox login' first")
	}
	client := api.NewRepoClientWithEndpoint(target.endpoint).WithAuthToken(token.AccessToken)

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	return applyAttestPreview(ctx, cmd.OutOrStdout(), client, target.teamRef, target.label, set, enabled, jsonMode)
}

// attestTarget is the server and team one invocation acts on.
type attestTarget struct {
	endpoint string
	teamRef  string // sent to the server as is; it resolves an id or a slug
	label    string // what the user sees
}

var errNoAttestTeam = errors.New("no team configured; run 'ox init' or pass --team")

// initializedProjectRoot returns this checkout's root, or "" outside an
// initialized project. A bare .sageox directory does not count: it has no
// endpoint or team to honor.
func initializedProjectRoot() string {
	root := config.FindProjectRoot()
	if root == "" || !config.IsInitialized(root) {
		return ""
	}
	return root
}

// resolveAttestTarget picks the server and the team. projectRoot is an
// initialized project's root, or "" outside one.
func resolveAttestTarget(projectRoot, teamFlag string, teamFlagSet bool) (attestTarget, error) {
	ref, label, err := resolveAttestTeam(projectRoot, teamFlag, teamFlagSet)
	if err != nil {
		return attestTarget{}, err
	}
	if !validTeamRef(ref) {
		return attestTarget{}, fmt.Errorf("invalid team reference %q", ref)
	}

	var ep string
	if projectRoot != "" {
		ep = endpoint.GetForProject(projectRoot)
	} else {
		// GetForProject cannot be used here: outside a project there is no
		// project endpoint, and it would fall back to production. Get() still
		// honors SAGEOX_ENDPOINT and the sole signed-in login, so someone
		// signed in only to a self-hosted server reaches it.
		ep = endpoint.Get()
	}
	return attestTarget{endpoint: ep, teamRef: ref, label: label}, nil
}

// resolveAttestTeam picks the team: --team as typed, else the team saved in
// this checkout's project config.
//
// An explicit --team is never matched against locally discovered teams. A
// cached slug or display name can belong to a different team than the one the
// server resolves, and an owner of both would switch Attest for the wrong one.
// The project config is read directly rather than through the Team Context
// registry, so a fresh clone with a saved team_id works before any sync.
func resolveAttestTeam(projectRoot, teamFlag string, teamFlagSet bool) (ref, label string, err error) {
	if teamFlagSet {
		ref = strings.TrimSpace(teamFlag)
		if ref == "" {
			// treating it as omitted would change a team the caller did not name
			return "", "", errors.New("--team requires a team ID or slug")
		}
		return ref, ref, nil
	}
	if projectRoot == "" {
		return "", "", errNoAttestTeam
	}
	cfg, err := config.LoadProjectConfig(projectRoot)
	if err != nil {
		return "", "", fmt.Errorf("load project config: %w", err)
	}
	teamID := strings.TrimSpace(cfg.TeamID)
	if teamID == "" {
		return "", "", errNoAttestTeam
	}
	label = strings.TrimSpace(cfg.TeamName)
	if label == "" {
		label = teamID
	}
	return teamID, label, nil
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
	case errors.Is(err, api.ErrTeamPreviewIncomplete):
		// after a write the server may well have saved it; only its reply is unusable
		if set {
			return fmt.Errorf("can't confirm Attest is %s for %s: %w; read it back before relying on it", onOff(enabled), team, err)
		}
		return fmt.Errorf("can't read Attest for %s: %w", team, err)
	}
	return err
}

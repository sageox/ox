package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/internal/attestpublication"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/repotools"
	"github.com/spf13/cobra"
)

var attestCmd = &cobra.Command{
	Use:   "attest",
	Short: "Work with frozen Attest runs",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return cmd.Help()
	},
}

var attestPublishCmd = &cobra.Command{
	Use:   "publish --from <frozen-export> --out <directory> [--repo repo_<uuid>]",
	Short: "Publish a frozen Attest run",
	Long: `Package and publish a frozen Attest run directly to SageOx.

The export must have been produced when the run completed. ox reads that export
only; it never reconstructs a report from the current checkout. --out receives
the deterministic ZIP and durable resume journal.

The run is published to the SageOx repo of the current checkout. Pass
--repo repo_<uuid> to name another repo, or to publish from outside any
checkout. An interrupted publication resumes only against the repo it started
with.`,
	RunE: runAttestPublish,
}

func init() {
	attestPublishCmd.Flags().String("from", "", "frozen producer export directory (required)")
	attestPublishCmd.Flags().String("out", "", "directory for ZIP and resume journal (required)")
	attestPublishCmd.Flags().String("repo", "", "publish to this SageOx repo by canonical repo_<uuid> instead of the current project's")
	attestPublishCmd.Flags().Bool("open", false, "open the published report when processing finishes")
	attestPublishCmd.Flags().Bool("json", false, "output the credential-free publication result as JSON")
	attestCmd.GroupID = "dev"
	attestCmd.AddCommand(attestPublishCmd)
	rootCmd.AddCommand(attestCmd)
}

func runAttestPublish(cmd *cobra.Command, _ []string) error {
	from, _ := cmd.Flags().GetString("from")
	out, _ := cmd.Flags().GetString("out")
	if from == "" || out == "" {
		return errors.New("--from <frozen-export> and --out <directory> are required")
	}
	absFrom, err := filepath.Abs(from)
	if err != nil {
		return err
	}
	absOut, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(absFrom, absOut); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("--out must be outside the frozen export so publication state cannot become package evidence")
	}
	repoID, ep, err := attestPublishDestination(cmd)
	if err != nil {
		return err
	}
	token, err := auth.EnsureValidTokenForEndpoint(ep, 300)
	if err != nil {
		return fmt.Errorf("authenticate publication request: %w", err)
	}
	if token == nil || token.AccessToken == "" {
		return errors.New("sign in with ox login before publishing an Attest run")
	}
	publisher := attestpublication.Publisher{Control: &attestpublication.ControlClient{BaseURL: ep, Token: token.AccessToken}}
	result, err := publisher.PublishExport(cmd.Context(), repoID, absFrom, absOut)
	if err != nil {
		return renderAttestPublishError(err)
	}
	jsonOut, _ := cmd.Flags().GetBool("json")
	if jsonOut {
		raw, err := json.Marshal(struct {
			RunID         string  `json:"run_id"`
			Status        string  `json:"status"`
			URL           *string `json:"url,omitempty"`
			ArchiveSHA256 string  `json:"archive_sha256"`
			Journal       string  `json:"journal"`
		}{result.Run.RunID, result.Run.Status, result.Run.URL, result.Package.ArchiveSHA256, result.JournalPath})
		if err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), string(raw))
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "Attest publication %s is %s\n", result.Run.RunID, result.Run.Status)
		if result.Run.URL != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "Report: %s\n", *result.Run.URL)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Resume journal: %s\n", result.JournalPath)
	}
	open, _ := cmd.Flags().GetBool("open")
	if open && result.Run.URL != nil {
		if err := cli.OpenInBrowser(*result.Run.URL); err != nil && !errors.Is(err, cli.ErrHeadless) {
			return err
		}
	}
	return nil
}

// attestPublishDestination resolves the repo and endpoint a publication goes
// to. --repo names the repo outright, so it needs neither a checkout nor an
// initialized project; the checkout then contributes only its endpoint.
func attestPublishDestination(cmd *cobra.Command) (repoID, ep string, err error) {
	// Lookup, not GetString: callers that build the command without this flag
	// get the project-config path unchanged.
	if flag := cmd.Flags().Lookup("repo"); flag != nil && flag.Changed {
		repoID = flag.Value.String()
		// An empty or malformed value must not fall through to the current
		// project: that would publish to a repo the caller did not name.
		// Only the canonical spelling is accepted, not every form uuid.Parse
		// reads: the journal compares destinations as strings, so a second
		// spelling of one repo would be refused on resume.
		parsed, parseErr := repotools.ParseRepoID(repoID)
		if parseErr != nil || repoID != "repo_"+parsed.String() {
			return "", "", fmt.Errorf("--repo must be a canonical repo_<uuid> (lowercase, hyphenated), got %q", repoID)
		}
		projectRoot, rootErr := repotools.FindRepoRoot(repotools.VCSGit)
		if rootErr != nil {
			// A checkout git cannot read is not "no checkout": falling back
			// here would move the publish to another endpoint without saying so.
			if insideGitCheckout() {
				return "", "", fmt.Errorf("find repository: %w", rootErr)
			}
			// No checkout to read an endpoint from: SAGEOX_ENDPOINT, else the
			// default, as the hosted --repo readers resolve it.
			return repoID, auth.EnvTokenEndpoint(), nil
		}
		return repoID, endpoint.GetForProject(projectRoot), nil
	}
	projectRoot, err := repotools.FindRepoRoot(repotools.VCSGit)
	if err != nil {
		return "", "", fmt.Errorf("find repository: %w", err)
	}
	repoID = config.GetRepoID(projectRoot)
	if repoID == "" {
		return "", "", errors.New("this repository has no SageOx repo_id; run ox init first")
	}
	return repoID, endpoint.GetForProject(projectRoot), nil
}

// insideGitCheckout reports whether the working directory or an ancestor holds
// a .git entry. It separates "git found no repository" from "git failed inside
// one" without depending on git's localized error text. Anything it cannot
// inspect counts as a checkout: only a clean "nothing here" all the way up may
// send the publish to the fallback endpoint.
func insideGitCheckout() bool {
	dir, err := os.Getwd()
	if err != nil {
		return true
	}
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); !errors.Is(err, os.ErrNotExist) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

func renderAttestPublishError(err error) error {
	// A local refusal, not a transfer failure: say so without the S3 framing.
	if errors.Is(err, attestpublication.ErrDestinationMismatch) {
		return err
	}
	var apiErr *attestpublication.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case 409:
			return fmt.Errorf("attest publication conflicts with immutable frozen package: %w", err)
		case 410:
			return fmt.Errorf("attest publication identity was deleted: %w", err)
		case 503:
			return fmt.Errorf("attest service is temporarily unavailable; preserve the resume journal and retry: %w", err)
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("local packaging or resume state is unavailable: %w", err)
	}
	return fmt.Errorf("attest S3 transfer or processing failed: %w", err)
}

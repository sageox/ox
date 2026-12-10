package main

import (
	"context"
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
	"github.com/sageox/ox/internal/errkind"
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
with.

--timeout bounds the whole publish (default 0: no limit). A publish that runs
out of time keeps its resume journal, so rerunning with the same --out resumes it.

A terminal result (text, or the --json object) is printed before its exit code.
Transport, sign-in and --timeout failures print only an error.

Exit codes:
  0  the run was published
  1  the run was not published: a transport, authentication, conflict or
     --timeout failure (rerun with the same --out to resume), or a run that
     ended deleted (a rerun with the same --out returns the same deleted run)
  3  SageOx rejected the run; the same bytes get the same answer, so do not retry`,
	RunE: runAttestPublish,
}

func init() {
	attestPublishCmd.Flags().String("from", "", "frozen producer export directory (required)")
	attestPublishCmd.Flags().String("out", "", "directory for ZIP and resume journal (required)")
	attestPublishCmd.Flags().String("repo", "", "publish to this SageOx repo by canonical repo_<uuid> instead of the current project's")
	attestPublishCmd.Flags().Bool("open", false, "open the published report when processing finishes")
	attestPublishCmd.Flags().Bool("json", false, "output the credential-free publication result as JSON")
	attestPublishCmd.Flags().Duration("timeout", 0, "bound the whole publish, e.g. 10m (0 means no limit)")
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
	// Compare resolved paths too: the output root later resolves aliases such as
	// macOS /var -> /private/var, so a spelling-only check would miss an --out
	// that lands inside the export.
	if pathWithin(absFrom, absOut) || pathWithin(resolveExistingPrefix(absFrom), resolveExistingPrefix(absOut)) {
		return errors.New("--out must be outside the frozen export so publication state cannot become package evidence")
	}
	timeout, _ := cmd.Flags().GetDuration("timeout")
	if timeout < 0 {
		return errors.New("--timeout must be zero (no limit) or a positive duration such as 10m")
	}
	ctx := cmd.Context()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	repoID, ep, err := attestPublishDestination(cmd)
	if err != nil {
		return err
	}
	token, err := auth.EnsureValidTokenForEndpointContext(ctx, ep, 300)
	if err != nil {
		return fmt.Errorf("authenticate publication request: %w", err)
	}
	if token == nil || token.AccessToken == "" {
		return errors.New("sign in with ox login before publishing an Attest run")
	}
	publisher := attestpublication.Publisher{Control: &attestpublication.ControlClient{BaseURL: ep, Token: token.AccessToken}}
	result, err := publisher.PublishExport(ctx, repoID, absFrom, absOut)
	if err != nil {
		if timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("attest publication did not finish within --timeout %s; its resume journal is in %s, so rerunning with the same --out resumes it: %w", timeout, absOut, err)
		}
		return renderAttestPublishError(err)
	}
	diagnostics := attestPublishDiagnostics(result.Run.Diagnostics, token.AccessToken)
	jsonOut, _ := cmd.Flags().GetBool("json")
	if jsonOut {
		raw, err := json.Marshal(struct {
			RunID         string                    `json:"run_id"`
			Status        string                    `json:"status"`
			URL           *string                   `json:"url,omitempty"`
			ArchiveSHA256 string                    `json:"archive_sha256"`
			Journal       string                    `json:"journal"`
			Diagnostics   []attestPublishDiagnostic `json:"diagnostics,omitempty"`
			Guidance      string                    `json:"guidance,omitempty"`
		}{result.Run.RunID, result.Run.Status, result.Run.URL, result.Package.ArchiveSHA256, result.JournalPath, diagnostics, attestPublishGuidance(result.Run.Status)})
		if err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), string(raw))
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "Attest publication %s is %s\n", result.Run.RunID, result.Run.Status)
		for _, diagnostic := range diagnostics {
			fmt.Fprintf(cmd.OutOrStdout(), "Diagnostic %s: %s\n", cli.SanitizeTerminalText(diagnostic.Code), cli.SanitizeTerminalText(diagnostic.Message))
		}
		if result.Run.URL != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "Report: %s\n", *result.Run.URL)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Resume journal: %s\n", result.JournalPath)
	}
	statusErr := attestPublishStatusError(result.Run.Status)
	open, _ := cmd.Flags().GetBool("open")
	if open && result.Run.URL != nil {
		if err := cli.OpenInBrowser(*result.Run.URL); err != nil && !errors.Is(err, cli.ErrHeadless) {
			// A browser failure must not mask a rejection: callers branch on its exit code.
			if statusErr != nil {
				return statusErr
			}
			return err
		}
	}
	return statusErr
}

// attestPublishExitRejected is distinct from 1 because callers act on the
// difference: 1 may succeed on a rerun, while a rejection is SageOx's final
// answer for these exact bytes.
const attestPublishExitRejected = 3

// attestPublishStatusError maps a terminal run status to the command's exit.
// The result is already printed, so main reports only the code; the kind and
// detail are for usage telemetry.
func attestPublishStatusError(status string) error {
	switch status {
	case "published":
		return nil
	case "rejected":
		return errkind.WithDetail(errkind.Other, "attest_rejected", &commandExitError{ExitCode: attestPublishExitRejected, Message: "attest publication was rejected"})
	default:
		return errkind.WithDetail(errkind.Other, "attest_not_published", &commandExitError{ExitCode: 1, Message: "attest publication ended " + status})
	}
}

func pathWithin(parent, path string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveExistingPrefix resolves symlinks in the longest existing prefix of
// path and keeps the rest, so an --out that does not exist yet still compares
// by its real location.
func resolveExistingPrefix(path string) string {
	existing, rest := path, ""
	for {
		if resolved, err := filepath.EvalSymlinks(existing); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return path
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
}

// attestPublishGuidance tells an agent what to do with a result that was not
// published. It ships in the --json output rather than the ox-cli-attest skill
// so every agent, with or without the skill, reads the same instruction.
func attestPublishGuidance(status string) string {
	switch status {
	case "published":
		return ""
	case "rejected":
		return "SageOx rejected this run and the same bytes get the same answer: do not retry. Report the diagnostics."
	case "deleted":
		// The completed journal in --out names this run, so a same-directory
		// rerun only reads it back. Whether a new --out may publish the export
		// again is the service's call, so this does not suggest one.
		return "This run was deleted on SageOx. Rerunning with the same --out returns the same deleted run, so do not retry; report it."
	default:
		return "Not published. Rerun with the same --out to resume, and report any diagnostics."
	}
}

// attestPublishDiagnostic is the --json diagnostic contract. It is declared
// here, not reused from the wire type, so a field the service adds later
// cannot silently become CLI output.
type attestPublishDiagnostic struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// attestPublishDiagnostics copies the service's diagnostics for output. The
// control schema already bounds them (two at most, 4096-character messages);
// the token is redacted in case a service message ever echoes the request.
func attestPublishDiagnostics(diagnostics []attestpublication.Diagnostic, token string) []attestPublishDiagnostic {
	out := make([]attestPublishDiagnostic, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		code, message := diagnostic.Code, diagnostic.Message
		if token != "" {
			code = strings.ReplaceAll(code, token, "[redacted]")
			message = strings.ReplaceAll(message, token, "[redacted]")
		}
		out = append(out, attestPublishDiagnostic{Code: code, Message: message})
	}
	return out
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
		// GetForProject reads a config it cannot parse as "no endpoint set"
		// and answers with the default. Without --repo that config also
		// supplies the repo, so a broken one stops the publish; keep it
		// stopping here rather than send a private deployment's run elsewhere.
		// An absent config is not an error: the checkout is just not set up.
		if _, cfgErr := config.LoadProjectConfig(projectRoot); cfgErr != nil {
			return "", "", fmt.Errorf("read this checkout's SageOx config for its endpoint: %w", cfgErr)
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

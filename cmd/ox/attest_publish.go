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
	Use:   "publish --from <frozen-export> --out <directory>",
	Short: "Publish a frozen Attest run",
	Long: `Package and publish a frozen Attest run directly to SageOx.

The export must have been produced when the run completed. ox reads that export
only; it never reconstructs a report from the current checkout. --out receives
the deterministic ZIP and durable resume journal.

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
	projectRoot, err := repotools.FindRepoRoot(repotools.VCSGit)
	if err != nil {
		return fmt.Errorf("find repository: %w", err)
	}
	repoID := config.GetRepoID(projectRoot)
	if repoID == "" {
		return errors.New("this repository has no SageOx repo_id; run ox init first")
	}
	ep := endpoint.GetForProject(projectRoot)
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

func renderAttestPublishError(err error) error {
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

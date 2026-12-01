package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/facts"
	"github.com/sageox/ox/internal/secretguard"
	"github.com/spf13/cobra"
)

var memoryDistillCmd = &cobra.Command{
	Use:   "distill",
	Short: "Distill accumulated observations into team memory summaries",
	Long: `Distill accumulated observations into team memory summaries.

This command is designed for AI coworkers. It reads pending observations
from the team context, sends them to the SageOx API for LLM-powered
distillation, and updates the distill state.

When run by a human, it explains the distillation process.
When run by an AI coworker, it delegates to 'ox agent <id> distill'.

The server builds a daily digest from the observations. To send your own
summary instead, pass --summary.`,
	RunE: runMemoryDistill,
}

func init() {
	memoryDistillCmd.Flags().String("summary", "", "send this summary instead of the server-built digest")
}

// runMemoryDistill is the RunE handler for `ox memory distill`. It prints a
// short explainer when invoked by a human (no agent context detected) and
// otherwise delegates to runAgentDistill to perform the real work.
func runMemoryDistill(cmd *cobra.Command, _ []string) error {
	if errMsg := agentx.RequireAgent("ox memory distill"); errMsg != "" {
		if !distillQuiet() {
			fmt.Fprintln(cmd.OutOrStdout(), "Memory distillation is an automated process run by AI coworkers.")
			fmt.Fprintln(cmd.OutOrStdout(), "")
			fmt.Fprintln(cmd.OutOrStdout(), "How it works:")
			fmt.Fprintln(cmd.OutOrStdout(), "  1. AI coworkers record observations via 'ox memory put'")
			fmt.Fprintln(cmd.OutOrStdout(), "  2. Observations accumulate in the team context")
			fmt.Fprintln(cmd.OutOrStdout(), "  3. Periodically, an AI coworker runs 'ox agent <id> distill'")
			fmt.Fprintln(cmd.OutOrStdout(), "     to aggregate observations into team memory summaries")
			fmt.Fprintln(cmd.OutOrStdout(), "")
			fmt.Fprintln(cmd.OutOrStdout(), "This happens automatically — no human action needed.")
		}
		return nil
	}

	// running in agent context — delegate to the agent distill flow
	return runAgentDistill(nil, cmd)
}

// distillQuiet reports whether --quiet is in effect for this invocation.
// Under --quiet, distill emits no stdout — only error conditions reach stderr
// via the RunE return path handled in main.printError.
func distillQuiet() bool {
	return cfg != nil && cfg.Quiet
}

// distillState tracks what has been distilled to avoid reprocessing.
type distillState struct {
	SchemaVersion    string `json:"schema_version"`
	LastDistilled    string `json:"last_distilled"` // RFC3339
	ObservationCount int    `json:"observation_count"`
	TeamID           string `json:"team_id"`
}

// distillObservation is a parsed observation ready for distillation.
type distillObservation struct {
	Content    string    `json:"content"`
	RecordedAt time.Time `json:"recorded_at"`
	SourceFile string    `json:"-"`
}

// runAgentDistill is called via `ox agent <id> distill`.
// It reads accumulated observations and sends them to the SageOx API for distillation.
func runAgentDistill(inst *agentinstance.Instance, cmd *cobra.Command) error {
	_ = inst // agent instance available for future use (e.g., tracking)

	projectRoot, err := findProjectRoot()
	if err != nil {
		return fmt.Errorf("not in a SageOx project: %w", err)
	}

	tc := config.FindRepoTeamContext(projectRoot)
	if tc == nil {
		return fmt.Errorf("no team context configured — run 'ox init' first")
	}

	// load since timestamp from distill state
	var since time.Time
	state, _ := loadDistillState(projectRoot)
	if state != nil && state.LastDistilled != "" {
		since, _ = time.Parse(time.RFC3339, state.LastDistilled)
	}

	// scan for pending observations
	obsDir := filepath.Join(tc.Path, "memory", ".observations")
	observations, _, err := scanPendingObservations(obsDir, since)
	if err != nil {
		return fmt.Errorf("scan observations: %w", err)
	}

	if len(observations) == 0 {
		if !distillQuiet() {
			fmt.Fprintln(cmd.OutOrStdout(), "Nothing to distill — no pending observations")
		}
		return nil
	}

	// compute date range
	earliest := observations[0].RecordedAt
	latest := observations[0].RecordedAt
	for _, obs := range observations[1:] {
		if obs.RecordedAt.Before(earliest) {
			earliest = obs.RecordedAt
		}
		if obs.RecordedAt.After(latest) {
			latest = obs.RecordedAt
		}
	}

	// get auth token
	ep := endpoint.GetForProject(projectRoot)
	token, err := auth.GetTokenForEndpoint(ep)
	if err != nil {
		return fmt.Errorf("authentication required: %w", err)
	}
	if token == nil || token.AccessToken == "" {
		return errkind.Errorf(errkind.NotLoggedIn, "not authenticated — run 'ox login' first")
	}

	// build API request
	apiObs := make([]api.DistillObservation, len(observations))
	for i, obs := range observations {
		apiObs[i] = api.DistillObservation{
			Content:    obs.Content,
			RecordedAt: obs.RecordedAt.Format(time.RFC3339),
		}
	}

	req := &api.DistillRequest{
		Observations: apiObs,
		DateRange:    [2]string{earliest.Format(time.RFC3339), latest.Format(time.RFC3339)},
		Summary:      distillSummaryFlag(cmd),
	}

	// the summary is text the caller wrote, and it leaves this machine. Refuse
	// a possible credential before any request, so the since marker stays put.
	if req.Summary != "" {
		if err := secretguard.ValidateContent("distill-summary.md", []byte(req.Summary)); err != nil {
			return errors.New("the summary contains a possible secret; remove credentials and retry")
		}
	}

	// call distill API. Any error returns before the state save below, so a
	// failed or refused distill never moves the since marker.
	client := api.NewRepoClientForProject(projectRoot).WithAuthToken(token.AccessToken)
	resp, err := client.DistillMemory(tc.TeamID, req)
	if err != nil {
		return distillAPIError(err, req.Summary != "")
	}

	// save distill state
	newState := &distillState{
		SchemaVersion:    "1",
		LastDistilled:    time.Now().UTC().Format(time.RFC3339),
		ObservationCount: len(observations),
		TeamID:           tc.TeamID,
	}
	if err := saveDistillState(projectRoot, newState); err != nil {
		slog.Warn("failed to save distill state", "error", err)
	}

	if !distillQuiet() {
		fmt.Fprintf(cmd.OutOrStdout(), "Distilled %d observations\n", len(observations))
		if resp.SummarySource != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "Summary source: %s\n", strings.ReplaceAll(resp.SummarySource, "_", " "))
		}
		if resp.Summary != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "Summary: %s\n", resp.Summary)
		}
	}
	return nil
}

// distillSummaryFlag returns the --summary the caller passed, or "". Both
// `ox memory distill` and the dispatched `ox agent <id> distill` register it.
func distillSummaryFlag(cmd *cobra.Command) string {
	if cmd == nil {
		return ""
	}
	val, err := cmd.Flags().GetString("summary")
	if err != nil {
		return ""
	}
	// keep the text as given: leading indentation can be Markdown. Only a
	// summary of nothing but whitespace counts as "no summary".
	if strings.TrimSpace(val) == "" {
		return ""
	}
	return val
}

// distillAPIError turns a refused distill into the server's words plus what the
// person can do next. The server text stays first and unmodified.
func distillAPIError(err error, sentSummary bool) error {
	var statusErr *api.HTTPStatusError
	if !errors.As(err, &statusErr) {
		return fmt.Errorf("distill API: %w", err)
	}

	switch {
	case statusErr.StatusCode == http.StatusConflict:
		// another distill is running; nothing was recorded, so the next run
		// sends the same observations again
		return fmt.Errorf("distill API: %w\nNothing was marked as distilled. Run this again shortly", err)
	case statusErr.StatusCode == http.StatusBadRequest && !sentSummary:
		// a server from before the daily digest answers 400 until the request
		// carries a summary. The hint is conditional because the status is all
		// the CLI can rely on: the server's wording is shown, never matched.
		return fmt.Errorf("distill API: %w\nIf the server needs a summary, write one from the observations "+
			"and pass it with --summary \"<text>\"", err)
	default:
		return fmt.Errorf("distill API: %w", err)
	}
}

// scanPendingObservations walks observation directories and parses JSONL files.
func scanPendingObservations(obsDir string, since time.Time) ([]distillObservation, map[string]int, error) {
	dayCounts := make(map[string]int)

	dayDirs, err := os.ReadDir(obsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, dayCounts, nil
		}
		return nil, nil, err
	}

	var observations []distillObservation
	for _, dayEntry := range dayDirs {
		if !dayEntry.IsDir() {
			continue
		}
		dayName := dayEntry.Name()
		if _, err := time.Parse("2006-01-02", dayName); err != nil {
			continue
		}

		dayPath := filepath.Join(obsDir, dayName)
		files, err := os.ReadDir(dayPath)
		if err != nil {
			continue
		}

		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}

			filePath := filepath.Join(dayPath, f.Name())
			fileObs, err := parseObservationFile(filePath, since)
			if err != nil {
				slog.Debug("skip observation file", "path", filePath, "error", err)
				continue
			}

			observations = append(observations, fileObs...)
			dayCounts[dayName] += len(fileObs)
		}
	}

	sort.Slice(observations, func(i, j int) bool {
		return observations[i].RecordedAt.Before(observations[j].RecordedAt)
	})

	return observations, dayCounts, nil
}

// parseObservationFile reads a single JSONL observation file using the unified
// facts reader. Handles both v1 (content) and v2 (headline) formats.
func parseObservationFile(filePath string, since time.Time) ([]distillObservation, error) {
	header, factLines, err := facts.ReadFacts(filePath)
	if err != nil {
		return nil, err
	}

	recordedAt, _ := time.Parse(time.RFC3339, header.Meta.RecordedAt)
	if !since.IsZero() && !recordedAt.IsZero() && recordedAt.Before(since) {
		return nil, nil
	}

	observations := make([]distillObservation, 0, len(factLines))
	for _, f := range factLines {
		observations = append(observations, distillObservation{
			Content:    f.Headline,
			RecordedAt: recordedAt,
			SourceFile: filePath,
		})
	}

	return observations, nil
}

func loadDistillState(projectRoot string) (*distillState, error) {
	path := filepath.Join(projectRoot, ".sageox", "distill-state.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var state distillState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

func saveDistillState(projectRoot string, state *distillState) error {
	path := filepath.Join(projectRoot, ".sageox", "distill-state.json")
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

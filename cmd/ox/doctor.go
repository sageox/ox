package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	lipgloss "charm.land/lipgloss/v2"

	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/doctor"
	"github.com/sageox/ox/internal/doctor/checks"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/perf"
	"github.com/sageox/ox/internal/tips"
	"github.com/sageox/ox/internal/ui"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel/trace"
)

// checkResult represents a single diagnostic check
type checkResult struct {
	name          string
	passed        bool
	warning       bool
	skipped       bool
	priority      string // "critical", "info", or "" (default warning)
	message       string
	detail        string        // action hint shown on next line with └─
	err           error         // preserves interruption through diagnostic checks
	detailRaw     bool          // if true, detail is pre-styled; skip MutedStyle wrapping
	children      []checkResult // nested child checks shown with ⎿
	fixLevel      FixLevel      // how fix should behave (from DoctorCheck metadata)
	slug          string        // unique identifier for programmatic reference
	requiresAgent bool          // indicates this issue requires `ox agent doctor` to resolve
	manualOnly    bool          // the check's repair cannot resolve this result; it is not offered
}

// PassedCheck creates a passed check result
func PassedCheck(name, message string) checkResult {
	return checkResult{name: name, passed: true, message: message}
}

// FailedCheck creates a failed check result with detail
func FailedCheck(name, message, detail string) checkResult {
	return checkResult{name: name, passed: false, message: message, detail: detail}
}

// WarningCheck creates a passed check with warning flag
func WarningCheck(name, message, detail string) checkResult {
	return checkResult{name: name, passed: true, warning: true, message: message, detail: detail}
}

// SkippedCheck creates a skipped check result
func SkippedCheck(name, message, detail string) checkResult {
	return checkResult{name: name, skipped: true, message: message, detail: detail}
}

// CriticalCheck creates a failed check with critical priority
func CriticalCheck(name, message, detail string) checkResult {
	return checkResult{name: name, passed: false, priority: "critical", message: message, detail: detail}
}

// InfoCheck creates a warning check with info priority (optional/informational)
func InfoCheck(name, message, detail string) checkResult {
	return checkResult{name: name, passed: true, warning: true, priority: "info", message: message, detail: detail}
}

// AgentRequiredCheck creates a warning check that requires `ox agent doctor` to resolve.
// These checks report issues that cannot be fixed by `ox doctor --fix` but need agent intervention.
func AgentRequiredCheck(name, message, detail string) checkResult {
	return checkResult{
		name:          name,
		passed:        true,
		warning:       true,
		message:       message,
		detail:        detail,
		requiresAgent: true,
	}
}

// WithFixInfo attaches fix metadata to a check result
func (c checkResult) WithFixInfo(slug string, level FixLevel) checkResult {
	c.slug = slug
	c.fixLevel = level
	return c
}

// WithRequiresAgent marks a check as requiring agent intervention
func (c checkResult) WithRequiresAgent() checkResult {
	c.requiresAgent = true
	return c
}

// checkCategory groups related checks under a header
type checkCategory struct {
	name   string
	checks []checkResult
}

// doctorOptions holds options for doctor command
type doctorOptions struct {
	fix      bool
	fixSlugs []string // specific check slugs to fix (empty = fix all when fix=true)
	forceYes bool
	verbose  bool

	// sessionRepairs carries the session repair results of one run; see runSessionRepairs.
	sessionRepairs *sessionRepairState
}

// shouldFix returns true if the check identified by slug should attempt a fix.
// Auto-fix checks (FixLevelAuto) always return true - they fix automatically.
// For other checks: when fixSlugs is empty, returns opts.fix (--fix applies to all).
// When fixSlugs has entries, returns true only if slug is in the list.
//
// --fix-slug means "fix exactly this": once any slug is named, ONLY those slugs
// fix, auto-fix checks included. Otherwise a repair of one Ledger issue also
// rewrote .claude/settings.json and AGENTS.md in the project (GH #1209).
func (opts doctorOptions) shouldFix(slug string) bool {
	if len(opts.fixSlugs) > 0 {
		return slices.Contains(opts.fixSlugs, slug)
	}
	// auto-fix checks always apply their fix (they're non-destructive and always safe)
	check := GetDoctorCheck(slug)
	if check != nil && check.IsAutoFixable() {
		return true
	}
	// no slug is named here, so a check that fixes only when named stays read-only
	if check != nil && check.NamedFixOnly {
		return false
	}
	return opts.fix
}

// fixAll reports whether this run applies fixes broadly (--fix), as opposed to
// only the named --fix-slug checks. Code that fixes without a slug of its own
// must gate on this, not on opts.fix, which --fix-slug also sets.
func (opts doctorOptions) fixAll() bool {
	return opts.fix && len(opts.fixSlugs) == 0
}

// doctorState holds detected environment state for conditional check suppression
type doctorState struct {
	isAuthenticated    bool
	isDaemonRunning    bool
	isBootstrapping    bool // daemon running but first sync not completed
	projectInitialized bool // .sageox/ exists
}

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Args:  cobra.NoArgs,
	Short: "Run diagnostics on ox installation and configuration",
	Long: `Run comprehensive diagnostics on your ox installation, project configuration,
git health, agent environment, and connected services. Use --fix to auto-repair
common issues, or --fix-slug to target specific checks.

Exits 1 if any check fails or required setup is missing, including with --json.
Warnings and skipped checks alone exit 0. JSON output remains a single report;
read summary.has_failed for the result and the process exit code for scripting.`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		// --force-session-uploads: force detection and upload of incomplete sessions
		forceSessionUploads, _ := cmd.Flags().GetBool("force-session-uploads")
		if forceSessionUploads {
			return runForceSessionUploads(cmd)
		}

		// --gc: trigger blue/green GC in daemon (standalone, early return)
		gc, _ := cmd.Flags().GetBool("gc")
		if gc {
			return runGC(cmd)
		}

		// machine-level repairs (the PATH fix) need no repository, login or
		// initialized project
		if named, _ := cmd.Flags().GetStringSlice("fix-slug"); machineLevelFixOnly(named) {
			return runMachineLevelDoctor(cmd, named)
		}

		gitRoot := findGitRoot()

		// ensure daemon is running so anti-entropy detection can execute.
		// like ox sync, we rely on the daemon for background health checks.
		_ = autoStartDaemon()

		// trigger daemon health checks (anti-entropy, etc.) in a background
		// goroutine to not block CLI. on a fresh auto-start the IPC socket
		// comes up asynchronously, so poll briefly for readiness instead of
		// silently skipping the pass.
		go func() {
			for range 20 {
				if daemon.IsRunning() {
					client := daemon.NewClientForCurrentRepo()
					_, _ = client.Doctor()
					return
				}
				time.Sleep(150 * time.Millisecond)
			}
		}()

		// determine endpoint for this context
		projectEndpoint := endpoint.GetForProject(gitRoot)
		if projectEndpoint == "" {
			projectEndpoint = endpoint.Get()
		}
		endpointSlug := endpoint.NormalizeSlug(projectEndpoint)

		// check authentication status (only gate on auth when auth is required)
		authenticated := true
		if auth.IsAuthRequired() {
			authenticated, _ = auth.IsAuthenticatedForEndpoint(projectEndpoint)
		}

		// check if project is initialized (only relevant if in a git repo)
		projectInitialized := gitRoot != "" && config.IsInitialized(gitRoot)

		// "init was reverted from git" recovery: if config.json is missing but
		// surviving local state encodes a repo_id (config.local.toml ledger
		// path or .repo_<uuid> marker), backfill BEFORE the setup-gate so the
		// real doctor checks get a chance to run. Without this, the gate
		// short-circuits to "Step 2: Run ox init" and the user is told to
		// re-init — which would mint a fresh repo_id and orphan the existing
		// ledger checkout + running daemon. --fix gates the write; without
		// --fix we still surface the situation through CheckSlugInitReverted.
		if !projectInitialized && gitRoot != "" {
			fixRequested, _ := cmd.Flags().GetBool("fix")
			fixSlugs, _ := cmd.Flags().GetStringSlice("fix-slug")
			if fixRequested || len(fixSlugs) > 0 {
				if backfilled, err := config.BackfillProjectConfigFromLocalState(gitRoot); err != nil {
					slog.Debug("init-reverted backfill failed", "error", err, "git_root", gitRoot)
				} else if backfilled {
					projectInitialized = config.IsInitialized(gitRoot)
				}
			}
		}

		// short-circuit: not in a git repo
		if gitRoot == "" {
			if cfg != nil && cfg.JSON {
				if err := cli.PrintJSONTo(cmd.OutOrStdout(), JSONDoctorOutput{
					Summary: JSONSummary{Failed: 1, HasFailed: true},
					Categories: []JSONCategory{{
						Name: "Setup",
						Checks: []JSONCheckResult{{
							Name: "git repository", Status: "failed",
							Message: "not inside a git repository",
						}},
					}},
				}); err != nil {
					return err
				}
				return doctorExitError(true, "Setup")
			}
			w := cmd.OutOrStdout()
			renderDoctorHeader(w, false)

			var steps []string
			steps = append(steps,
				fmt.Sprintf("%s  Not inside a git repository",
					ui.FailStyle.Render(ui.TimelineDot)),
				fmt.Sprintf("%s  Run %s from a git repo to diagnose project issues",
					ui.MutedStyle.Render(ui.TimelineBar),
					cli.StyleCommand.Render("ox doctor")),
			)
			content := strings.Join(steps, "\n")
			fmt.Fprintln(w, ui.RenderBox("No Git Repository", content, ui.BoxWarning))
			fmt.Fprintln(w)
			return doctorExitError(true, "Setup")
		}

		// short-circuit with setup guidance if not ready
		if !authenticated || !projectInitialized {
			if cfg != nil && cfg.JSON {
				checks := []JSONCheckResult{}
				if !authenticated {
					checks = append(checks, JSONCheckResult{
						Name: "authentication", Status: "failed",
						Message: fmt.Sprintf("not authenticated to %s — %s", endpointSlug, auth.ReauthenticationRemedy(projectEndpoint)),
					})
				}
				if !projectInitialized {
					checks = append(checks, JSONCheckResult{
						Name: "project initialized", Status: "failed",
						Message: "not initialized — run 'ox init' to set up this project",
					})
				}
				if err := cli.PrintJSONTo(cmd.OutOrStdout(), JSONDoctorOutput{
					Summary:    JSONSummary{Failed: len(checks), HasFailed: true},
					Categories: []JSONCategory{{Name: "Setup", Checks: checks}},
				}); err != nil {
					return err
				}
				return doctorExitError(true, "Setup")
			}
			w := cmd.OutOrStdout()
			renderDoctorHeader(w, false)

			// build mini-timeline inside a box
			var steps []string

			if !authenticated {
				steps = append(steps,
					fmt.Sprintf("%s  Step 1: %s",
						ui.AccentStyle.Render(ui.TimelineDot),
						cli.StyleCommand.Render(auth.ReauthenticationRemedy(projectEndpoint))),
					fmt.Sprintf("%s  Authenticate with %s",
						ui.MutedStyle.Render(ui.TimelineBar), endpointSlug),
				)
			} else {
				steps = append(steps,
					fmt.Sprintf("%s  %s Logged in to %s",
						ui.PassStyle.Render(ui.TimelineDot),
						ui.RenderPassIcon(), endpointSlug),
				)
			}

			if !projectInitialized {
				steps = append(steps,
					fmt.Sprintf("%s  Step 2: Run %s to initialize this project",
						ui.MutedStyle.Render(ui.TimelineCircle),
						cli.StyleCommand.Render("ox init")),
				)
			}

			content := strings.Join(steps, "\n")
			fmt.Fprintln(w, ui.RenderBox("Setup Required", content, ui.BoxWarning))
			fmt.Fprintln(w)
			return doctorExitError(true, "Setup")
		}

		fix, _ := cmd.Flags().GetBool("fix")
		fixSlugs, _ := cmd.Flags().GetStringSlice("fix-slug")
		forceYes, _ := cmd.Flags().GetBool("yes")
		verbose, _ := cmd.Flags().GetBool("verbose")

		// validate fix-slug values against registered checks
		if len(fixSlugs) > 0 {
			var invalidSlugs []string
			for _, slug := range fixSlugs {
				if GetDoctorCheck(slug) == nil && !isAdapterSlug(slug) {
					invalidSlugs = append(invalidSlugs, slug)
				}
			}
			if len(invalidSlugs) > 0 {
				// collect available slugs for helpful error message
				availableSlugs := getAvailableSlugs()
				return fmt.Errorf("unknown check slug(s): %s\n\nAvailable slugs:\n  %s",
					strings.Join(invalidSlugs, ", "),
					strings.Join(availableSlugs, "\n  "))
			}
		}

		opts := doctorOptions{
			fix:      fix || len(fixSlugs) > 0, // --fix-slug implies fix mode
			fixSlugs: canonicalFixSlugs(fixSlugs),
			forceYes: forceYes,
			verbose:  verbose,
		}

		// render branded header before checks run (so it appears before spinners)
		if cfg == nil || !cfg.JSON {
			renderDoctorHeader(cmd.OutOrStdout(), opts.fix)
		}

		categories, err := runDoctorChecks(cmd.Context(), opts)
		if err != nil {
			return err
		}
		hasFailed := displayDoctorResults(cmd, categories, opts)

		// record doctor run timestamp for staleness tracking
		recordDoctorRun(opts.fix)

		// clear .needs-doctor marker if --fix ran successfully without failures
		if opts.fix && !hasFailed && gitRoot != "" {
			_ = doctor.ClearNeedsDoctorHuman(gitRoot)
		}

		// Clear a stale agent chore only after session inspection succeeds.
		// Recovery/upload work and failed or skipped scans must keep their
		// existing marker even when they cannot request a summary yet.
		if gitRoot != "" {
			if hasRequiresAgentIssues(categories) {
				_ = doctor.SetNeedsDoctorAgent(gitRoot)
			} else {
				for _, category := range categories {
					for _, check := range category.checks {
						if check.slug == CheckSlugSessionIncomplete && check.passed && !check.warning && !check.skipped {
							_ = doctor.ClearNeedsDoctorAgent(gitRoot)
						}
					}
				}
			}
		}

		// show contextual tip before returning
		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("doctor", tips.RandomChance, cfg.Quiet, !userCfg.AreTipsEnabled(), cfg.JSON)

		// trailing PAT expiry warning — single-line stderr, suppressed in
		// ephemeral mode and when stderr isn't a TTY. Doctor is the right
		// surface: users run it when something feels off, and a near-expired
		// PAT is exactly the class of thing they'd want surfaced.
		_ = auth.CheckAndWarnExpiry(cmd.Context(), projectEndpoint, os.Stderr)

		return doctorExitError(hasFailed, strings.Join(failedCheckCategories(categories), ","))
	},
}

// The report decides success in every output mode. JSON already contains the
// failure details, so return its exit code without a second error message.
func doctorExitError(hasFailed bool, detail string) error {
	if !hasFailed {
		return nil
	}
	err := errors.New("some checks failed")
	if cfg != nil && cfg.JSON {
		err = &commandExitError{ExitCode: 1, Message: err.Error()}
	}
	return errkind.WithDetail(errkind.ChecksFailed, detail, err)
}

// failedCheckCategories names the categories holding a failed check, in
// report order. Usage telemetry sends them, and they are fixed names; a
// check's own name can carry a repository name or a path.
func failedCheckCategories(categories []checkCategory) []string {
	var names []string
	for _, cat := range categories {
		if slices.ContainsFunc(cat.checks, checkFailed) && !slices.Contains(names, cat.name) {
			names = append(names, cat.name)
		}
	}
	return names
}

// checkFailed is the failure the report counts: a check or a child check
// that neither passed nor was skipped.
func checkFailed(c checkResult) bool {
	return (!c.passed && !c.skipped) || slices.ContainsFunc(c.children, checkFailed)
}

var gcCmd = &cobra.Command{
	Use:          "gc",
	Short:        "Reclone eligible managed repositories safely",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runGC(cmd)
	},
}

// canonicalFixSlugs resolves retired public slugs to the check that replaced
// them, so every membership test downstream compares canonical names only.
// Users keep typing the retired spelling and nothing past this point has to
// know that — without it, each call site has to hand-OR both spellings, which
// means the NEXT alias silently fixes nothing. Unknown and adapter slugs pass
// through untouched so validation still reports what the user actually typed.
func canonicalFixSlugs(slugs []string) []string {
	if len(slugs) == 0 {
		return slugs
	}
	canonical := make([]string, 0, len(slugs))
	for _, slug := range slugs {
		if replacement, ok := DoctorCheckAliases[slug]; ok {
			slug = replacement
		}
		canonical = append(canonical, slug)
	}
	return canonical
}

// getAvailableSlugs returns a sorted list of all registered check slugs.
func getAvailableSlugs() []string {
	slugs := make([]string, 0, len(DoctorCheckRegistry)+len(DoctorCheckAliases))
	for slug := range DoctorCheckRegistry {
		slugs = append(slugs, slug)
	}
	for alias := range DoctorCheckAliases {
		slugs = append(slugs, alias)
	}
	sort.Strings(slugs)
	return slugs
}

func init() {
	doctorCmd.Flags().Bool("force-session-uploads", false, "Force detection and upload of incomplete sessions")
	doctorCmd.Flags().Bool("gc", false, "force garbage collection (reclone) of team contexts")
	doctorCmd.Flags().Bool("fix", false, "automatically fix issues where possible")
	doctorCmd.Flags().StringSlice("fix-slug", nil, "fix specific issue(s) by slug (repeatable, e.g., --fix-slug=ledger-path --fix-slug=team-symlink)")
	doctorCmd.Flags().BoolP("yes", "y", false, "answer yes to all prompts (for non-interactive use)")
	doctorCmd.Flags().BoolP("verbose", "v", false, "show all checks including passed and skipped")
}

// runForceSessionUploads triggers the daemon to detect and upload incomplete sessions.
//
// As of 0.7.2 the daemon's Doctor() RPC is asynchronous: it kicks off
// anti-entropy + autofix + ForceDetect + session-watcher cleanup in a
// background goroutine and returns within milliseconds. This function
// reports the kick-off and routes the user to where the actual results
// land (`ox daemon status` for autofix issues + queued counts,
// `ox daemon logs -f` for per-session detail). The 5s/30s retry
// scaffolding remains so a busy daemon (initial sync, GC) still gets
// a fair chance to respond.
func runForceSessionUploads(cmd *cobra.Command) error {
	if err := daemon.EnsureDaemon(); err != nil {
		return fmt.Errorf("daemon required for session finalization: %w", err)
	}
	resp, err := cli.WithSpinner("Triggering doctor pass...", func() (*daemon.DoctorResponse, error) {
		client := daemon.NewClientForCurrentRepoWithTimeout(5 * time.Second)
		r, err := client.Doctor()
		if err != nil && isTimeoutErr(err) {
			client = daemon.NewClientForCurrentRepoWithTimeout(30 * time.Second)
			r, err = client.Doctor()
		}
		return r, err
	})
	if err != nil {
		if isTimeoutErr(err) {
			return fmt.Errorf("daemon is busy, try again in a moment")
		}
		return fmt.Errorf("doctor trigger failed: %w", err)
	}

	w := cmd.OutOrStdout()
	switch {
	case resp.AlreadyRunning:
		fmt.Fprintf(w, "%s  Doctor pass already in progress; this call was a no-op\n",
			ui.PassStyle.Render(ui.TimelineDot))
	case resp.BackgroundStarted:
		fmt.Fprintf(w, "%s  Doctor pass started in the background\n",
			ui.PassStyle.Render(ui.TimelineDot))
	default:
		// Older daemon ran the work inline; surface what we got.
		for _, summary := range resp.AutofixSummaries {
			fmt.Fprintf(w, "%s  %s\n",
				ui.PassStyle.Render(ui.TimelineDot), summary)
		}
		if resp.SessionFinalizeQueued > 0 {
			fmt.Fprintf(w, "%s  Queued %d session(s) for finalization\n",
				ui.PassStyle.Render(ui.TimelineDot), resp.SessionFinalizeQueued)
		} else if len(resp.AutofixSummaries) == 0 {
			fmt.Fprintf(w, "%s  No incomplete sessions found\n",
				ui.PassStyle.Render(ui.TimelineDot))
		}
	}

	// Route the user to where the async results land.
	if resp.BackgroundStarted || resp.AlreadyRunning {
		fmt.Fprintf(w, "%s  Anti-entropy, autofix (meta.title recovery), ForceDetect, watcher cleanup\n",
			ui.MutedStyle.Render(ui.TimelineBar))
		fmt.Fprintf(w, "%s  Run %s to see autofix issues + queue\n",
			ui.MutedStyle.Render(ui.TimelineBar),
			ui.MutedStyle.Render("`ox daemon status`"))
		fmt.Fprintf(w, "%s  Run %s for per-session detail\n",
			ui.MutedStyle.Render(ui.TimelineBar),
			ui.MutedStyle.Render("`ox daemon logs -f`"))
	}
	for _, e := range resp.Errors {
		fmt.Fprintf(w, "%s  %s\n",
			ui.WarnStyle.Render(ui.TimelineDot), e)
	}
	return nil
}

// runGC triggers blue/green GC in the daemon, starting it if needed.
//
// TriggerGCAsync is asynchronous: the daemon kicks off the (potentially
// multi-minute) blue-green reclone in a background goroutine and returns
// within milliseconds. This mirrors runForceSessionUploads's 5s/30s
// retry shape rather than blocking on the full reclone. A daemon binary
// older than this change won't recognize the async message type; that
// case falls back to the untouched synchronous TriggerGC with a much
// longer timeout (it's genuinely going to block for the whole reclone).
func runGC(cmd *cobra.Command) error {
	w := cmd.OutOrStdout()

	if err := daemon.EnsureDaemon(); err != nil {
		return fmt.Errorf("failed to start daemon: %w", err)
	}

	var usedSyncFallback bool
	resp, err := cli.WithSpinner("Running garbage collection...", func() (*daemon.TriggerGCResponse, error) {
		client := daemon.NewClientForCurrentRepoWithTimeout(5 * time.Second)
		r, err := client.TriggerGCAsync()
		if err != nil && isTimeoutErr(err) {
			client = daemon.NewClientForCurrentRepoWithTimeout(30 * time.Second)
			r, err = client.TriggerGCAsync()
		}
		if err != nil && isUnknownMessageTypeErr(err) {
			usedSyncFallback = true
			fallbackClient := daemon.NewClientForCurrentRepoWithTimeout(3 * time.Minute)
			return fallbackClient.TriggerGC()
		}
		return r, err
	})
	if err != nil {
		return gcErrorMessage(err)
	}

	renderGCResponse(w, resp, usedSyncFallback)
	return nil
}

// gcErrorMessage maps a runGC failure to a user-facing error, giving a
// friendly message for the "daemon didn't respond in time" case instead of
// a raw i/o timeout.
func gcErrorMessage(err error) error {
	if isTimeoutErr(err) {
		return fmt.Errorf("daemon is busy, try again in a moment")
	}
	return fmt.Errorf("gc failed: %w", err)
}

// renderGCResponse writes runGC's user-facing summary for a TriggerGCResponse.
// Extracted from runGC so the response-branch rendering can be table-tested
// without a live daemon connection.
func renderGCResponse(w io.Writer, resp *daemon.TriggerGCResponse, usedSyncFallback bool) {
	switch {
	case resp.AlreadyRunning:
		fmt.Fprintf(w, "%s  GC already in progress; this call was a no-op\n",
			ui.PassStyle.Render(ui.TimelineDot))
	case resp.BackgroundStarted:
		fmt.Fprintf(w, "%s  GC started in background\n",
			ui.PassStyle.Render(ui.TimelineDot))
		fmt.Fprintf(w, "%s  Run %s to see results\n",
			ui.MutedStyle.Render(ui.TimelineBar),
			ui.MutedStyle.Render("`ox daemon status`"))
	default:
		// Legacy synchronous fields: either the version-skew fallback ran
		// (old daemon, synchronous TriggerGC), or an old daemon answered
		// trigger_gc_async inline.
		if resp.Triggered == 0 && !resp.LedgerTriggered && resp.Skipped == 0 && len(resp.Errors) == 0 {
			fmt.Fprintln(w, "No workspaces eligible for GC")
			break
		}
		if resp.Triggered > 0 {
			fmt.Fprintf(w, "%s  Recloned %d team context(s)\n",
				ui.PassStyle.Render(ui.RenderPassIcon()), resp.Triggered)
		}
		if resp.LedgerTriggered {
			fmt.Fprintf(w, "%s  Recloned ledger\n",
				ui.PassStyle.Render(ui.RenderPassIcon()))
		}
		if resp.Skipped > 0 {
			fmt.Fprintf(w, "%s  Skipped %d (GC already in progress)\n",
				ui.MutedStyle.Render("○"), resp.Skipped)
		}
		for _, e := range resp.Errors {
			fmt.Fprintf(w, "%s  %s\n", ui.FailStyle.Render("✗"), e)
		}
	}

	if usedSyncFallback {
		fmt.Fprintf(w, "%s  Daemon predates async GC; restart it (%s) for faster background runs\n",
			ui.MutedStyle.Render(ui.TimelineBar),
			ui.MutedStyle.Render("`ox daemon restart`"))
	}
}

// detectDoctorState detects environment state for conditional check suppression
func detectDoctorState() doctorState {
	// use project-specific endpoint if available, otherwise default
	gitRoot := findGitRoot()
	projectEndpoint := endpoint.GetForProject(gitRoot)

	var authenticated bool
	if projectEndpoint != "" {
		authenticated, _ = auth.IsAuthenticatedForEndpoint(projectEndpoint)
	} else {
		authenticated, _ = auth.IsAuthenticated()
	}

	daemonRunning := daemon.IsRunning()

	var isBootstrapping bool
	if daemonRunning {
		client := daemon.NewClientForCurrentRepo()
		if status, err := client.Status(); err == nil {
			isBootstrapping = status.TotalSyncs == 0 &&
				status.Uptime < 3*time.Minute
		}
	}

	projectInitialized := gitRoot != "" && config.IsInitialized(gitRoot)

	return doctorState{
		isAuthenticated:    authenticated,
		isDaemonRunning:    daemonRunning,
		isBootstrapping:    isBootstrapping,
		projectInitialized: projectInitialized,
	}
}

// doctorProgress shows per-category progress during doctor checks.
// Displays timing for each category so users can see what's slow.
//
// Each show() call also opens a perf span scoped to the category. The
// span is closed automatically when the next category begins (or when
// clear() runs in defer). This means `OX_TRACE=1 ox doctor` renders a
// tree showing exactly which category dominated the run.
type doctorProgress struct {
	interactive bool
	verbose     bool
	lastStart   time.Time
	lastName    string

	ctx         context.Context
	currentSpan trace.Span
}

func newDoctorProgress(verbose bool) *doctorProgress {
	return &doctorProgress{
		interactive: cli.IsInteractive(),
		verbose:     verbose,
		ctx:         context.Background(),
	}
}

// show prints the current category being checked.
// In verbose mode: prints timing for previous category on its own line.
// In non-verbose mode: overwrites the progress line in-place.
func (p *doctorProgress) show(category string) {
	// close the previous category's span (perf tree); always runs even
	// when the user is non-interactive so the span tree is still built
	// for OX_TRACE=1 in CI / pipes.
	if p.currentSpan != nil {
		p.currentSpan.End()
		p.currentSpan = nil
	}
	_, p.currentSpan = perf.Start(p.ctx, "doctor:"+category)

	if !p.interactive {
		return
	}

	// show timing for previous category in verbose mode
	if p.verbose && p.lastName != "" {
		elapsed := time.Since(p.lastStart)
		fmt.Fprintf(os.Stderr, "\r\033[K  %s (%dms)\n", p.lastName, elapsed.Milliseconds())
	}

	p.lastName = category
	p.lastStart = time.Now()

	// show current category
	fmt.Fprintf(os.Stderr, "\r\033[K  Checking %s...", category)
}

// clear removes the ephemeral status line and logs final timing
func (p *doctorProgress) clear() {
	if p.currentSpan != nil {
		p.currentSpan.End()
		p.currentSpan = nil
	}

	if !p.interactive {
		return
	}

	// show timing for last category in verbose mode
	if p.verbose && p.lastName != "" {
		elapsed := time.Since(p.lastStart)
		fmt.Fprintf(os.Stderr, "\r\033[K  %s (%dms)\n", p.lastName, elapsed.Milliseconds())
	}

	// clear the progress line
	fmt.Fprint(os.Stderr, "\r\033[K")
}

func runDoctorChecks(parent context.Context, opts doctorOptions) ([]checkCategory, error) {
	return runDoctorChecksWithState(parent, opts, detectDoctorState())
}

func runDoctorChecksWithState(parent context.Context, opts doctorOptions, state doctorState) ([]checkCategory, error) {
	var categories []checkCategory
	opts.sessionRepairs = &sessionRepairState{}
	if parent == nil {
		parent = context.Background()
	}

	// Open a parent span so per-category spans nest under "doctor".
	// We inherit from the command's context so this span attaches to
	// the existing CLI root span — the tree renders once at command
	// end rather than fragmenting mid-output.
	ctx, rootSpan := perf.Start(parent, "doctor")
	defer rootSpan.End()

	progress := newDoctorProgress(opts.verbose)
	progress.ctx = ctx
	defer progress.clear()

	// Category 0: Authentication (FIRST - most important)
	// SageOx requires authentication to function
	progress.show("Authentication")
	authCheck := checkAuthentication()
	authChecks := []checkResult{authCheck}
	// only check git credentials if authenticated (otherwise it will fail anyway)
	if authCheck.passed {
		authChecks = append(authChecks, checkGitCredentials())
	}
	categories = append(categories, checkCategory{
		name:   "Authentication",
		checks: authChecks,
	})

	// Category 1: Project Structure
	progress.show("Project Structure")
	git := gitutil.DefaultRunner()
	sageoxDirCheck := checks.NewSageoxDirectoryCheck(git)
	projectChecks := []checkResult{
		convertDoctorResult(sageoxDirCheck.Run(ctx, false)),
		checkSageoxGitignore(opts.shouldFix(CheckSlugSageoxGitignore)),
	}
	// only show legacy check if legacy files actually exist
	legacyCheck := checkLegacySageoxMd()
	if legacyCheck.warning {
		projectChecks = append(projectChecks, legacyCheck)
	}
	configCheck := checkConfigFile(opts.shouldFix(CheckSlugConfigJSON))
	if configCheck.passed && !configCheck.skipped {
		configCheck.children = []checkResult{checkConfigFields(opts.shouldFix(CheckSlugConfigJSON))}
	}
	projectChecks = append(projectChecks, configCheck)
	// README.md is part of project structure
	projectChecks = append(projectChecks, checkReadmeFile(opts.shouldFix(CheckSlugReadme)))
	// repo marker file
	projectChecks = append(projectChecks, checkRepoMarker())
	// legacy team_urls in markers (only show when found or just removed)
	teamURLsCheck := checkMarkerTeamURLs(opts.shouldFix(CheckSlugMarkerTeamURLs))
	if !teamURLsCheck.skipped && teamURLsCheck.message != "ok" {
		projectChecks = append(projectChecks, teamURLsCheck)
	}
	// multiple endpoints check (only show if multiple endpoints detected)
	multiEndpointCheck := checkMultipleEndpoints()
	if multiEndpointCheck.warning {
		projectChecks = append(projectChecks, multiEndpointCheck)
	}
	// sibling directory without init (only show if inconsistency detected)
	siblingCheck := checkSiblingWithoutInit()
	if siblingCheck.warning {
		projectChecks = append(projectChecks, siblingCheck)
	}
	categories = append(categories, checkCategory{
		name:   "Project Structure",
		checks: projectChecks,
	})

	// Category 2: Integration
	// only show checks for tools that are actually detected
	progress.show("Integration")
	integrationChecks := []checkResult{
		checkAgentFileExists(),
		checkAgentsIntegrationWithFix(os.Stdout, opts.shouldFix(CheckSlugClaudeCodeHooks)),
		checkInstructionFileMarkers(),
	}
	if detectClaudeCode() {
		integrationChecks = append(integrationChecks, checkClaudeCodeHooks(opts.shouldFix(CheckSlugClaudeCodeHooks)))
		// validate hook commands after checking hooks exist
		hookCmdCheck := checkHookCommands()
		if !hookCmdCheck.skipped {
			integrationChecks = append(integrationChecks, hookCmdCheck)
		}
		// check project-level hook completeness (all required events present)
		completenessCheck := checkProjectHookCompleteness(opts.shouldFix(CheckSlugHookCompleteness))
		if !completenessCheck.skipped {
			integrationChecks = append(integrationChecks, completenessCheck)
		}
		// also check project-level hooks if present
		projectHookCheck := checkProjectHookCommands()
		if !projectHookCheck.skipped {
			integrationChecks = append(integrationChecks, projectHookCheck)
		}
		// validate shared hook command values are current
		sharedValuesCheck := checkSharedHookValues(opts.shouldFix(CheckSlugSharedHookValues))
		if !sharedValuesCheck.skipped {
			integrationChecks = append(integrationChecks, sharedValuesCheck)
		}
		// ox status line in the shared settings (a custom one is left alone)
		statusLineCheck := checkClaudeStatusLine(opts.shouldFix(CheckSlugClaudeStatusLine))
		if !statusLineCheck.skipped {
			integrationChecks = append(integrationChecks, statusLineCheck)
		}
		// detect stale ox hooks in settings.local.json
		staleLocalCheck := checkStaleLocalHooks(opts.shouldFix(CheckSlugStaleLocalHooks))
		if !staleLocalCheck.skipped {
			integrationChecks = append(integrationChecks, staleLocalCheck)
		}
		// verify ox-* slash commands are installed in .claude/commands/
		integrationChecks = append(integrationChecks, checkClaudeCommands(opts.shouldFix(CheckSlugClaudeCommands)))
	}
	if detectOpenCode() {
		integrationChecks = append(integrationChecks, checkOpenCodeHooks(opts.shouldFix(CheckSlugOpenCodeHooks)))
	}
	if detectGemini() {
		integrationChecks = append(integrationChecks, checkGeminiHooks(opts.shouldFix(CheckSlugGeminiHooks)))
	}
	if detectCodex() {
		integrationChecks = append(integrationChecks, checkCodexHooks(opts.shouldFix(CheckSlugCodexHooks)))
	}
	// Conductor has no status bar: ox's line lives in its Run pane.
	if conductorCheck := checkConductorRunScript(opts.shouldFix(CheckSlugConductorStatusLine)); !conductorCheck.skipped {
		integrationChecks = append(integrationChecks, conductorCheck)
	}
	// Skill target selection is project state, not a consequence of which AI
	// coworker happens to be detected during this Doctor run.
	// Capture migration cleanliness BEFORE reconciliation can update the tracked
	// lockfile or scoped ignore files. Those Doctor-authored changes belong in the
	// migration commit; treating them as pre-existing user work defers forever.
	legacyRoot := findGitRoot()
	legacyFix := opts.shouldFix(CheckSlugLegacyOxFiles)
	legacyPreflight := ""
	if legacyFix && legacyRoot != "" {
		legacyPreflight = migrationBlocker(legacyRoot)
	}
	if check := GetDoctorCheck(CheckSlugSessionTrace); check != nil {
		integrationChecks = append(integrationChecks, check.Run(opts.shouldFix(CheckSlugSessionTrace)))
	}
	// Oxy, the opt-in Claude Code pet: refreshed after an ox upgrade, silent
	// on machines that never enabled it.
	if check := GetDoctorCheck(CheckSlugPetOxy); check != nil {
		if res := check.Run(opts.shouldFix(CheckSlugPetOxy)); !res.skipped {
			integrationChecks = append(integrationChecks, res)
		}
	}
	// The /ox-session-report pane follows the session_report_pane setting (default on); silent
	// on machines without the claude CLI.
	if check := GetDoctorCheck(CheckSlugUsagePane); check != nil {
		if res := check.Run(opts.shouldFix(CheckSlugUsagePane)); !res.skipped {
			integrationChecks = append(integrationChecks, res)
		}
	}
	integrationChecks = append(integrationChecks, checkClaudeSkills(opts.shouldFix(CheckSlugClaudeSkills)))
	legacyCheck, legacyPending := checkLegacyOxFilesWithPreflight(legacyRoot, legacyFix, legacyPreflight)
	// The ox-managed inventory: keep ox's own files ignored, report any that are
	// still tracked, and run the one-time untrack migration. Registering a check
	// is not enough — doctor executes an explicit list, so a check that is only
	// registered is indistinguishable from one that always passes.
	ignoreFix := opts.shouldFix(CheckSlugOxIgnoreRules) && !legacyPending
	integrationChecks = append(integrationChecks,
		legacyCheck,
		checkOxIgnoreRules(ignoreFix),
		checkOxFilesNotTracked(opts.shouldFix(CheckSlugOxFilesUntracked)),
		// The other side of those ignore rules: a hand-authored skill whose name
		// ends in "-team" matches the Team Context glob and silently stops reaching
		// git. Nothing above can see it — it is not ox-managed, so no plan mentions
		// it — and it keeps working locally, so the author only finds out when a
		// teammate asks where their skill went.
		checkTeamSuffixShadow(opts.shouldFix(CheckSlugTeamSuffixShadow)),
	)
	if detectAmp() {
		integrationChecks = append(integrationChecks, checkAmpHooks(opts.shouldFix(CheckSlugAmpHooks)))
	}
	// git commit hooks (prepare-commit-msg for trailers)
	integrationChecks = append(integrationChecks, checkGitCommitHooks(opts.shouldFix(CheckSlugGitCommitHooks)))
	// #527 repair: detect adapter-specific prime blocks that can mis-route
	// Claude Code sessions through the wrong adapter.
	integrationChecks = append(integrationChecks, checkAdapterPrimeBlocks(opts.shouldFix(CheckSlugAdapterPrimeBlocks)))
	categories = append(categories, checkCategory{
		name:   "Integration",
		checks: integrationChecks,
	})

	// Category 3: User Configuration (optional)
	categories = append(categories, checkCategory{
		name:   "User Config",
		checks: []checkResult{checkUserLevelIntegration()},
	})

	// Category 4: Git Status (SageOx-specific git tracking)
	progress.show("Git Status")
	gitignoreCheck := checks.NewGitignoreCheck(git, nil)
	gitStatusChecks := []checkResult{
		checkGitStatus(),
		checkSageoxFilesTracked(opts.shouldFix(CheckSlugSageoxFilesTracked)),
		convertDoctorResult(gitignoreCheck.Run(ctx, opts.shouldFix(CheckSlugGitignore))),
		checkRootKBGitignoreLine(opts.shouldFix(CheckSlugRootKBGitignore)),
		checkGitattributes(opts.shouldFix(CheckSlugGitattributes)),
	}
	// only show sageox remote check if .sageox is its own git repo
	if isSageoxGitRepo() {
		gitStatusChecks = append(gitStatusChecks, checkSageoxRemote(opts.shouldFix(CheckSlugGitRemotes)))
	}
	categories = append(categories, checkCategory{
		name:   "Git Status",
		checks: gitStatusChecks,
	})

	// Category 5: Git Repository Health (general git health)
	progress.show("Git Repository Health")
	gitRepoChecks := []checkResult{
		checkGitConfig(opts.shouldFix(CheckSlugGitConfig)),
		checkGitRemotes(),
		checkGitRepoState(),
		checkMergeConflicts(),
		checkGitLockFiles(), // check for stale lock files
		checkLedgerGitLockFiles(),
	}
	// slow checks only run with --fix
	if opts.fix {
		gitRepoChecks = append(gitRepoChecks, checkGitFsck())         // git fsck ~600ms+
		gitRepoChecks = append(gitRepoChecks, checkGitConnectivity()) // git ls-remote ~200ms-5s
	} else {
		gitRepoChecks = append(gitRepoChecks, SkippedCheck("git integrity", "use --fix for deep checks", ""))
		gitRepoChecks = append(gitRepoChecks, SkippedCheck("Git connectivity", "use --fix for network checks", ""))
	}
	gitRepoChecks = append(gitRepoChecks, checkGitAuth())
	gitRepoChecks = append(gitRepoChecks, checkGitHooks())
	gitRepoChecks = append(gitRepoChecks, checkStashedChanges())

	// git repo paths check - suppress individual warnings when not logged in
	if state.isAuthenticated {
		check := gitRepoPathsCheck(ctx, opts.shouldFix(CheckSlugGitRepoPaths))
		if errors.Is(check.err, tea.ErrInterrupted) {
			return categories, check.err
		}
		if err := ctx.Err(); err != nil {
			return categories, err
		}
		gitRepoChecks = append(gitRepoChecks, check)
	} else {
		gitRepoChecks = append(gitRepoChecks, SkippedCheck("git repo paths", "requires login", ""))
	}

	// add remote URL checks for team contexts (SageOx is multiplayer).
	// Ledger remote URL is no longer compared against an in-URL PAT — per
	// ox-eeqi the PAT lives in the git credential helper, not the URL. The
	// `ledger-embedded-creds` check (doctor_ledger_secrets.go) covers the
	// only legitimate question: is there an embedded PAT to strip?
	gitRoot := findGitRoot()
	if gitRoot != "" {
		localCfg, err := config.LoadLocalConfig(gitRoot)
		if err == nil && localCfg != nil {
			teamContextRemoteChecks := checkTeamContextRemoteURLs(localCfg)
			for _, check := range teamContextRemoteChecks {
				if !check.skipped {
					gitRepoChecks = append(gitRepoChecks, check)
				}
			}
		}
	}
	// add ledger structure migration check
	ledgerStructureCheck := checkLedgerStructureMigration()
	if !ledgerStructureCheck.skipped {
		gitRepoChecks = append(gitRepoChecks, ledgerStructureCheck)
	}
	// add team context symlink validation
	teamSymlinkCheck := checkTeamContextSymlinks()
	if !teamSymlinkCheck.skipped {
		gitRepoChecks = append(gitRepoChecks, teamSymlinkCheck)
	}
	// check team context clone strategy (partial vs full)
	for _, strategyCheck := range checkTeamContextCloneStrategy() {
		if !strategyCheck.skipped {
			gitRepoChecks = append(gitRepoChecks, strategyCheck)
		}
	}
	// ensure .sageox/ledger and .sageox/teams/primary symlinks exist
	projectSymlinkCheck := checkProjectSymlinks(opts.shouldFix(CheckSlugProjectSymlinks))
	if !projectSymlinkCheck.skipped {
		gitRepoChecks = append(gitRepoChecks, projectSymlinkCheck)
	}
	categories = append(categories, checkCategory{
		name:   "Git Repository Health",
		checks: gitRepoChecks,
	})

	// Category 5b: Ledger Git Health (SageOx is multiplayer - always check)
	// Skip during bootstrap — ledger is still being cloned/initialized
	progress.show("Ledger Git Health")
	if state.isBootstrapping {
		categories = append(categories, checkCategory{
			name: "Ledger Git Health",
			checks: []checkResult{
				InfoCheck("Ledger git", "initial sync in progress", "Run `ox doctor` again in a minute"),
			},
		})
	} else {
		ledgerGitChecks := checkLedgerGitHealth(ctx, opts)
		if err := ctx.Err(); err != nil {
			return categories, err
		}
		if len(ledgerGitChecks) > 0 {
			categories = append(categories, checkCategory{
				name:   "Ledger Git Health",
				checks: ledgerGitChecks,
			})
		}
	}

	// Category 5c: Ledger Fleet Health. The current project check above is not
	// enough: canonical Ledgers outlive workspaces and can remain wedged for
	// months when their source repo is never opened again.
	progress.show("Ledger Fleet Health")
	fleetCheck := checkLedgerFleetHealth(opts.shouldFix(CheckSlugLedgerFleetHealth))
	if !fleetCheck.skipped {
		categories = append(categories, checkCategory{
			name:   "Ledger Fleet Health",
			checks: []checkResult{fleetCheck},
		})
	}

	// Category 5d: Local State (ephemeral caches)
	progress.show("Local State")
	localStateChecks := []checkResult{
		checkWhisperDBIntegrity(opts.shouldFix(CheckSlugWhisperDB)),
	}
	categories = append(categories, checkCategory{
		name:   "Local State",
		checks: localStateChecks,
	})

	// Category 6: Auth Security
	authSecurityChecks := []checkResult{checkAuthFilePermissions(opts.shouldFix(CheckSlugAuthPermissions))}
	categories = append(categories, checkCategory{
		name:   "Auth Security",
		checks: authSecurityChecks,
	})

	// Category 7: Ecosystem Tools
	// SageOx is multiplayer - no offline mode checks needed
	progress.show("Ecosystem")
	ecosystemChecks := []checkResult{
		runOxInPathCheck(opts),
		// runs unconditionally: the pre-existing adapter guard only fires
		// during an active recording, i.e. after a symlinked or partially
		// copied install has already silently skipped every hook
		checkAdapterSiblings(),
	}
	categories = append(categories, checkCategory{
		name:   "Ecosystem",
		checks: ecosystemChecks,
	})

	// Category 8: Agent Environment
	progress.show("Agent Environment")
	agentEnvChecks := []checkResult{
		checkAgentEnvironment(),
		checkAgentEnvValidity(),
		checkConflictingAgentEnvVars(),
	}
	// add stale instance check (always runs, does not require login)
	agentEnvChecks = append(agentEnvChecks, checkInstanceStale(opts.shouldFix(CheckSlugInstanceStale)))
	// add daemon agent instance stale check (queries daemon for stale heartbeats)
	agentEnvChecks = append(agentEnvChecks, checkDaemonInstanceStale(opts.shouldFix(CheckSlugDaemonInstanceStale)))
	// add agent task queue check (reclaims stale leases, surfaces poison tasks)
	agentEnvChecks = append(agentEnvChecks, checkAgentTasksStuck(opts.shouldFix(CheckSlugAgentTasksStuck)))
	categories = append(categories, checkCategory{
		name:   "Agent Environment",
		checks: agentEnvChecks,
	})

	// Category 9: Sessions
	// Skip during bootstrap — session infrastructure depends on ledger being ready
	progress.show("Sessions")
	if state.isBootstrapping {
		categories = append(categories, checkCategory{
			name: "Sessions",
			checks: []checkResult{
				InfoCheck("Sessions", "waiting for initial sync", ""),
			},
		})
	} else {
		sessionChecks := checkSessionHealth(opts)
		if len(sessionChecks) > 0 {
			categories = append(categories, checkCategory{
				name:   "Sessions",
				checks: sessionChecks,
			})
		}
	}

	// Category 9b: Ephemeral Mode (own category, NOT merged into Daemon).
	// Surfacing this as a sibling category — rather than appending it to
	// Daemon — keeps the Daemon category's "single grouped skip" invariant
	// intact (see TestDoctorSuppression_DaemonNotRunning) while still
	// making the predicate visible. Ephemeral mode is the most common
	// explanation for an absent daemon, but it deserves its own grouping.
	// See docs/adr/adr-ephemeral-mode.md.
	progress.show("Ephemeral Mode")
	categories = append(categories, checkCategory{
		name:   "Ephemeral Mode",
		checks: []checkResult{checkEphemeralMode()},
	})

	// Category 10: Daemon
	progress.show("Daemon")
	if state.isDaemonRunning {
		daemonChecks := checkDaemonHealth(opts)
		if state.isBootstrapping && len(daemonChecks) > 0 {
			bootstrapBanner := InfoCheck("daemon bootstrap",
				"initial sync in progress",
				"Run `ox doctor` again in a minute")
			daemonChecks = append([]checkResult{bootstrapBanner}, daemonChecks...)
		}
		if len(daemonChecks) > 0 {
			categories = append(categories, checkCategory{
				name:   "Daemon",
				checks: daemonChecks,
			})
		}
	} else if state.projectInitialized {
		// project initialized but daemon not started - softer message
		categories = append(categories, checkCategory{
			name: "Daemon",
			checks: []checkResult{
				SkippedCheck("daemon status", "not started",
					"Daemon will auto-start on next agentic coding session"),
			},
		})
	} else {
		// show single "daemon not running" skip instead of individual warnings
		categories = append(categories, checkCategory{
			name: "Daemon",
			checks: []checkResult{
				SkippedCheck("daemon status", "DAEMON NOT RUNNING",
					"Run `ox daemon start` to enable background sync and heartbeats"),
			},
		})
	}

	// Category 10b: Team Context (only if team contexts configured or legacy found)
	progress.show("Team Context")
	teamContextChecks := checkTeamContextHealth(opts)
	if len(teamContextChecks) > 0 {
		categories = append(categories, checkCategory{
			name:   "Team Context",
			checks: teamContextChecks,
		})
	}

	// Category 10c: Knowledge Bubbles
	// Three checks: orphan kb dirs, failed-provision rows, stale sync.
	// Each check no-ops cleanly when its prerequisites are missing
	// (no kb root, kb API unavailable, etc.) so we always run them and
	// let the individual checks decide what to surface.
	progress.show("Knowledge Bubbles")
	kbChecks := runKBChecks(opts)
	if len(kbChecks) > 0 {
		categories = append(categories, checkCategory{
			name:   "Knowledge Bubbles",
			checks: kbChecks,
		})
	}

	// Category 11: Agent Worker
	progress.show("Agent Worker")
	categories = append(categories, checkCategory{
		name:   "Agent Worker",
		checks: []checkResult{checkAgentWorkerBinary()},
	})

	// Category 11b: External Adapters
	// Discover external adapters and run their diagnose subcommands.
	// Independent of daemon -- works as one-shot subprocess per adapter.
	progress.show("External Adapters")
	adapterChecks := checkExternalAdapters(opts)
	// Also verify that every active recording's adapter is discoverable —
	// catches the #519 failure mode where the adapter binary is missing
	// from PATH and every hook silently no-ops.
	if projectRoot := findGitRoot(); projectRoot != "" {
		adapterChecks = append(adapterChecks, checkRecordingAdapters(projectRoot)...)
	}
	if len(adapterChecks) > 0 {
		categories = append(categories, checkCategory{
			name:   "External Adapters",
			checks: adapterChecks,
		})
	}

	// Category 12: Updates
	progress.show("Updates")
	categories = append(categories, checkCategory{
		name:   "Updates",
		checks: []checkResult{checkForUpdates()},
	})

	// Category 13: SageOx Configuration
	// Endpoint consistency check - always run (doesn't require authentication)
	progress.show("SageOx Configuration")
	sageoxConfigChecks := []checkResult{
		checkEndpointConsistency(opts.shouldFix(CheckSlugEndpointConsistency)),
		checkTimezoneScrub(opts.shouldFix(CheckSlugTimezoneScrub)),
	}
	categories = append(categories, checkCategory{
		name:   "SageOx Configuration",
		checks: sageoxConfigChecks,
	})

	// Category 14: SageOx Service
	// suppress login-dependent SageOx service checks when not logged in
	progress.show("SageOx Service")
	if state.isAuthenticated {
		categories = append(categories, checkCategory{
			name: "SageOx Service",
			checks: []checkResult{
				checkAPIConnectivity(),
				checkAPIEndpoint(opts.fixAll()),
				checkTeamRegistrationWithOpts(opts),
				checkTeamVisibility(),
			},
		})

		// Category 15: Cloud Diagnostics (optional - only shows if cloud returns issues)
		// Cloud doctor detects things the local CLI cannot:
		// - Pending merge conflicts (same repo registered twice)
		// - Team invites pending acceptance
		// - Guidance updates available
		// - Billing/quota warnings (enterprise)
		// - Team-wide health issues
		if cloudChecks := checkCloudDoctor(); len(cloudChecks) > 0 {
			categories = append(categories, checkCategory{
				name:   "Cloud Diagnostics",
				checks: cloudChecks,
			})
		}
	} else {
		// when not logged in, show grouped skip for all login-dependent checks
		categories = append(categories, checkCategory{
			name: "SageOx Service",
			checks: []checkResult{
				SkippedCheck("service checks", "NOT LOGGED IN",
					auth.ReauthenticationRemedy(endpoint.GetForProject(findGitRoot()))+" Authentication enables SageOx API, team registration, and cloud diagnostics."),
			},
		})
	}

	// enrich check results with fix metadata from registry
	categories = enrichWithFixMetadata(categories)

	return categories, nil
}

// enrichWithFixMetadata adds fixLevel and slug to check results from the DoctorCheckRegistry.
// Matches checks by name to their registered metadata.
func enrichWithFixMetadata(categories []checkCategory) []checkCategory {
	for catIdx := range categories {
		for checkIdx := range categories[catIdx].checks {
			check := &categories[catIdx].checks[checkIdx]
			enrichCheckResult(check)
			// also enrich children
			for childIdx := range check.children {
				enrichCheckResult(&check.children[childIdx])
			}
		}
	}
	return categories
}

// enrichCheckResult adds fix metadata to a single check result
func enrichCheckResult(check *checkResult) {
	// skip if already enriched
	if check.slug != "" {
		return
	}
	// find matching DoctorCheck by name (case-insensitive)
	for slug, dc := range DoctorCheckRegistry {
		if strings.EqualFold(dc.Name, check.name) {
			check.slug = slug
			check.fixLevel = dc.FixLevel
			// the check said its repair cannot resolve this result: keep the slug
			// that names the check, but do not offer the repair in the badge,
			// the hint, or available_fixes
			if check.manualOnly {
				check.fixLevel = FixLevelCheckOnly
			}
			return
		}
	}
}

// ledgerGitHealthOrder is the execution order for the "Ledger Git Health"
// category. Order is load-bearing (see the ox-8zd3 / ox-j3cl notes below), so it
// stays explicit here rather than falling out of map iteration.
//
// ox-3vl6: this list governs ORDER ONLY. Coverage is enforced against the
// registry by TestLedgerGitHealthOrderCoversRegistry — a check registered in this
// category and missing from this list fails the build instead of silently never
// running. Before that test existed, checkLedgerGitHealth carried a hand-written
// call list plus one positional bool per check, and four registered checks
// (ledger-cache-tracked, ledger-rej-tracked, ledger-sparse-checkout,
// session-ids-backfilled) had drifted out of it: they looked covered while being
// dead on the default `ox doctor` path.
var ledgerGitHealthOrder = []string{
	// network check (git ls-remote); runs only under --fix to avoid slow I/O.
	CheckSlugLedgerRemoteReachable,
	// ox-baz5.6: MUST run before every other check below. An unresolvable
	// HEAD (a syntactically invalid ref left by an interrupted clone) makes
	// stranded-commits, unmerged-paths, stuck-operation, clean-workdir, and
	// branch-status all assume something false about HEAD — before this
	// check existed they silently skipped or failed on a cryptic git error
	// instead of naming the real problem. Repair here first; everything
	// downstream then runs against a resolvable HEAD.
	CheckSlugLedgerInvalidHead,
	// ox-akab: MUST be the first mutating check. Commits reachable only from
	// HEAD have to be given a branch BEFORE anything downstream can move HEAD —
	// the unmerged-paths and stuck-operation fixes both abort in-progress
	// operations, and branch-status reconciles. Any of those running first turns
	// stranded commits into unreferenced ones, which is precisely how ~6 weeks
	// of sessions were lost track of. Rescue first, then clear.
	CheckSlugLedgerStrandedCommits,
	// ox-8zd3: unmerged paths must surface BEFORE clean-workdir. A stuck
	// merge/rebase/cherry-pick silently blocks every future commit on the
	// ledger; the previous order let the wedge hide inside the dirty-workdir
	// counter ("3 modified") instead of producing an actionable P0.
	CheckSlugLedgerUnmergedPaths,
	// ox-j3cl: the no-conflict twin of the wedge above. A stuck operation with
	// NO U-state files (worst case: a corrupt rebase dir git rebase --abort
	// cannot clear) is invisible to unmerged-paths yet blocks every pull. Runs
	// before branch-status so the reconcile below acts on a cleared repo
	// instead of pulling on top of the wedge.
	CheckSlugLedgerStuckOperation,
	CheckSlugLedgerStrandedAutostash,
	CheckSlugLedgerCleanWorkdir,
	// before branch-status: a plan page pointer the store lost makes that push
	// fail, so the repair (which rewrites only unpushed commits) runs first
	CheckSlugPlanPointersMissing,
	CheckSlugLedgerBranchStatus,
	// plan-stranded-saves before plan-unsaved-edits and plan-pending-writes: a
	// save it queues is not also listed as an unsaved edit, and lands in this
	// run's retry.
	CheckSlugPlanStrandedSaves,
	CheckSlugPlanUnsavedEdits,
	// after branch-status, whose push can land review records still waiting
	// in the retry queue, so their entries are cleared instead of reported.
	CheckSlugPlanPendingWrites,
	// ox-eeqi: post-migration the PAT lives in the credential helper, not the
	// origin URL. Flags + strips any leftover oauth2:TOKEN@ that survived from a
	// pre-eeqi clone, and catches the silent-success trap of a bare origin URL
	// with no helper installed (auth fails at the first push).
	CheckSlugLedgerEmbeddedCreds,
	// catches a ledger whose origin still points at a stale/incorrect URL —
	// authenticates fine but writes to the wrong repository.
	CheckSlugLedgerURLAPIMatch,
	// local-only artifacts that should never have been committed.
	CheckSlugLedgerCacheTracked,
	CheckSlugLedgerRejTracked,
	CheckSlugLedgerSparseCheckout,
	// checkout .gitignore (protects checkout.json from being committed). The
	// registered Run covers both the ledger and team-context checkouts.
	CheckSlugGitignoreMissing,
	CheckSlugSessionIDsBackfilled,
	CheckSlugGitHubDataMigration,
	// read-only report on the daemon's GitHub mirror relay; order-independent.
	CheckSlugGitHubMirror,
}

// checkLedgerGitHealth runs every check registered in the "Ledger Git Health"
// category, in ledgerGitHealthOrder, resolving each check's fix flag through
// opts.shouldFix(slug). Returns nil when there is no ledger to check, and
// starts no further check once ctx is canceled.
func checkLedgerGitHealth(ctx context.Context, opts doctorOptions) []checkResult {
	ledgerPath := getLedgerPath()
	if ledgerPath == "" {
		return nil // no ledger found, skip entire category
	}

	if !isGitRepo(ledgerPath) {
		return nil // ledger not a git repo, skip entire category
	}

	checks := make([]checkResult, 0, len(ledgerGitHealthOrder))
	for _, slug := range ledgerGitHealthOrder {
		if ctx.Err() != nil {
			break
		}
		check := DoctorCheckRegistry[slug]
		if check == nil {
			continue // registration removed; the coverage test catches the reverse
		}

		// network checks only run with --fix to avoid slow network I/O
		if slug == CheckSlugLedgerRemoteReachable && !opts.fix {
			checks = append(checks, SkippedCheck("Ledger remote connectivity", "use --fix for network checks", ""))
			continue
		}

		// branch-status and plan-pointers both rewrite unpushed commits; the
		// session repairs must have run first
		if slug == CheckSlugLedgerBranchStatus || slug == CheckSlugPlanPointersMissing {
			_ = opts.runSessionRepairs()
		}

		var result checkResult
		if slug == CheckSlugLedgerInvalidHead {
			// its repair re-clones the Ledger, which Ctrl-C must be able to stop
			result = invalidHeadCheck(ctx, ledgerPath, opts.shouldFix(slug))
		} else {
			result = check.Run(opts.shouldFix(slug))
		}
		// the checkout .gitignore check reports "skipped" when no checkout
		// exists; that is not a finding worth a row. The GitHub mirror check
		// reports "skipped" when the mirror never ran on this machine, which
		// is the common case and likewise not worth a row.
		if result.skipped && (slug == CheckSlugGitignoreMissing || slug == CheckSlugGitHubMirror) {
			continue
		}
		checks = append(checks, result)
	}

	return checks
}

// displayDoctorResults renders check results
// Default: priority-first summary showing only issues
// With --verbose: full category view with all checks
// With --json: structured JSON output
// Returns true if any checks failed (not warnings)
func displayDoctorResults(cmd *cobra.Command, categories []checkCategory, opts doctorOptions) bool {
	if cfg != nil && cfg.JSON {
		return displayJSONResults(cmd, categories)
	}
	if opts.verbose {
		return displayVerboseResults(cmd, categories)
	}
	return displayPrioritySummary(cmd, categories)
}

// JSONCheckResult is the JSON-serializable representation of a check result
type JSONCheckResult struct {
	Name          string            `json:"name"`
	Slug          string            `json:"slug,omitempty"`
	Status        string            `json:"status"` // "passed", "warning", "failed", "skipped"
	Priority      string            `json:"priority,omitempty"`
	FixLevel      string            `json:"fix_level,omitempty"`
	RequiresAgent bool              `json:"requires_agent,omitempty"`
	Message       string            `json:"message,omitempty"`
	Detail        string            `json:"detail,omitempty"`
	Children      []JSONCheckResult `json:"children,omitempty"`
}

// JSONCategory is the JSON-serializable representation of a category
type JSONCategory struct {
	Name   string            `json:"name"`
	Checks []JSONCheckResult `json:"checks"`
}

// JSONDoctorOutput is the top-level JSON output structure
type JSONDoctorOutput struct {
	Categories     []JSONCategory `json:"categories"`
	Summary        JSONSummary    `json:"summary"`
	AvailableFixes []JSONFixInfo  `json:"available_fixes,omitempty"`
}

// JSONSummary contains the summary counts
type JSONSummary struct {
	Passed    int  `json:"passed"`
	Warnings  int  `json:"warnings"`
	Failed    int  `json:"failed"`
	Skipped   int  `json:"skipped"`
	HasFailed bool `json:"has_failed"`
}

// JSONFixInfo represents a fixable check in JSON output
type JSONFixInfo struct {
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	FixLevel string `json:"fix_level"`
}

// displayJSONResults outputs check results as JSON
func displayJSONResults(cmd *cobra.Command, categories []checkCategory) bool {
	var passCount, warnCount, failCount, skipCount int
	hasFailed := false
	var fixableSlugs []fixSlugInfo

	// convert categories to JSON format
	jsonCategories := make([]JSONCategory, 0, len(categories))
	for _, cat := range categories {
		jsonCat := JSONCategory{
			Name:   cat.name,
			Checks: make([]JSONCheckResult, 0, len(cat.checks)),
		}
		for _, check := range cat.checks {
			jsonCheck := checkResultToJSON(check)
			jsonCat.Checks = append(jsonCat.Checks, jsonCheck)

			// count stats
			countCheck(check, &passCount, &warnCount, &failCount, &skipCount)
			if !check.passed && !check.skipped {
				hasFailed = true
			}
			collectFixableSlugs(check, &fixableSlugs)

			for _, child := range check.children {
				countCheck(child, &passCount, &warnCount, &failCount, &skipCount)
				if !child.passed && !child.skipped {
					hasFailed = true
				}
				collectFixableSlugs(child, &fixableSlugs)
			}
		}
		jsonCategories = append(jsonCategories, jsonCat)
	}

	// build available fixes list
	var jsonFixes []JSONFixInfo
	for _, f := range fixableSlugs {
		jsonFixes = append(jsonFixes, JSONFixInfo{
			Slug:     f.slug,
			Name:     f.name,
			FixLevel: string(f.fixLevel),
		})
	}

	output := JSONDoctorOutput{
		Categories: jsonCategories,
		Summary: JSONSummary{
			Passed:    passCount,
			Warnings:  warnCount,
			Failed:    failCount,
			Skipped:   skipCount,
			HasFailed: hasFailed,
		},
		AvailableFixes: jsonFixes,
	}

	_ = cli.PrintJSONTo(cmd.OutOrStdout(), output)

	return hasFailed
}

// checkResultToJSON converts a checkResult to its JSON representation
func checkResultToJSON(check checkResult) JSONCheckResult {
	status := "passed"
	if check.skipped {
		status = "skipped"
	} else if !check.passed {
		status = "failed"
	} else if check.warning {
		status = "warning"
	}

	jsonCheck := JSONCheckResult{
		Name:          check.name,
		Slug:          check.slug,
		Status:        status,
		Priority:      check.priority,
		FixLevel:      string(check.fixLevel),
		RequiresAgent: check.requiresAgent,
		Message:       check.message,
		Detail:        check.detail,
	}

	// convert children
	if len(check.children) > 0 {
		jsonCheck.Children = make([]JSONCheckResult, 0, len(check.children))
		for _, child := range check.children {
			jsonCheck.Children = append(jsonCheck.Children, checkResultToJSON(child))
		}
	}

	return jsonCheck
}

// fixSlugInfo tracks a fixable check's slug and level
type fixSlugInfo struct {
	slug     string
	fixLevel FixLevel
	name     string
}

// collectFixableSlugs gathers slugs from failed/warning checks that have fixes
func collectFixableSlugs(check checkResult, slugs *[]fixSlugInfo) {
	// only collect for non-passed checks that have fix info
	if check.passed && !check.warning {
		return
	}
	if check.skipped {
		return
	}
	if check.slug == "" || check.fixLevel == "" || check.fixLevel == FixLevelCheckOnly {
		return
	}
	*slugs = append(*slugs, fixSlugInfo{
		slug:     check.slug,
		fixLevel: check.fixLevel,
		name:     check.name,
	})
}

// renderFixLevelBadge returns a styled badge for the fix level
func renderFixLevelBadge(level FixLevel) string {
	switch level {
	case FixLevelAuto:
		return ui.PassStyle.Render("[auto-fix]")
	case FixLevelSuggested:
		return ui.AccentStyle.Render("[--fix]")
	case FixLevelConfirm:
		return ui.WarnStyle.Render("[confirm]")
	case FixLevelCheckOnly:
		return ui.MutedStyle.Render("[manual]")
	default:
		return ""
	}
}

// renderAgentRequiredBadge returns a styled badge for agent-required checks
func renderAgentRequiredBadge() string {
	return ui.WarnStyle.Render("[agent]")
}

// displayPrioritySummary shows issues grouped by priority (default view)
func displayPrioritySummary(cmd *cobra.Command, categories []checkCategory) bool {
	w := cmd.OutOrStdout()

	var passCount, warnCount, failCount, skipCount int
	var critical, attention, optional, agentRequired []checkResult
	hasFailed := false
	var fixableSlugs []fixSlugInfo

	// collect and categorize all checks
	for _, cat := range categories {
		for _, check := range cat.checks {
			countCheck(check, &passCount, &warnCount, &failCount, &skipCount)
			categorizeCheck(check, &critical, &attention, &optional, &agentRequired, &hasFailed)
			collectFixableSlugs(check, &fixableSlugs)

			for _, child := range check.children {
				countCheck(child, &passCount, &warnCount, &failCount, &skipCount)
				categorizeCheck(child, &critical, &attention, &optional, &agentRequired, &hasFailed)
				collectFixableSlugs(child, &fixableSlugs)
			}
		}
	}

	// build timeline nodes from priority buckets
	var nodes []ui.TimelineNode

	if len(critical) > 0 {
		nodes = append(nodes, priorityBucketToNode("Critical", ui.FailStyle, critical))
	}
	if len(attention) > 0 {
		nodes = append(nodes, priorityBucketToNode("Needs Attention", ui.WarnStyle, attention))
	}
	if len(agentRequired) > 0 {
		nodes = append(nodes, ui.TimelineNode{
			Title: "Requires AI Coworker",
			Style: ui.WarnStyle,
			Box:   renderAgentRequiredBoxContent(agentRequired),
		})
	}
	if len(optional) > 0 {
		nodes = append(nodes, priorityBucketToNode("Optional", ui.MutedStyle, optional))
	}

	// if everything passed, show a single "all clear" node
	if len(nodes) == 0 {
		nodes = append(nodes, ui.TimelineNode{
			Title:   "All checks passed",
			Style:   ui.PassStyle,
			Summary: fmt.Sprintf("%d checks", passCount),
		})
	}

	// render timeline
	fmt.Fprint(w, ui.RenderTimeline(nodes, "Done"))

	// summary box
	hint := fixableSlugsHint(fixableSlugs)
	if hint == "" && failCount == 0 && warnCount == 0 {
		hint = "Setup is healthy"
	} else if hint == "" && passCount > 0 {
		hint = "Run ox doctor -v for full details"
	}
	fmt.Fprintln(w, ui.RenderSummaryBox(passCount, warnCount, failCount, skipCount, hint))

	return hasFailed
}

// countCheck updates pass/warn/fail/skip counts for a check
func countCheck(check checkResult, passCount, warnCount, failCount, skipCount *int) {
	if check.skipped {
		*skipCount++
		return
	}
	if check.passed {
		if check.warning {
			*warnCount++
		} else {
			*passCount++
		}
	} else {
		*failCount++
	}
}

// categorizeCheck places a check into the appropriate priority bucket
func categorizeCheck(check checkResult, critical, attention, optional, agentRequired *[]checkResult, hasFailed *bool) {
	if check.skipped {
		return // skip neutral items
	}

	// agent-required checks go to their own bucket
	if check.requiresAgent && (check.warning || !check.passed) {
		*agentRequired = append(*agentRequired, check)
		if !check.passed {
			*hasFailed = true
		}
		return
	}

	if !check.passed {
		*hasFailed = true
		if check.priority == "critical" {
			*critical = append(*critical, check)
		} else {
			*attention = append(*attention, check)
		}
	} else if check.warning {
		if check.priority == "info" {
			*optional = append(*optional, check)
		} else {
			*attention = append(*attention, check)
		}
	}
	// passed checks without warning are not shown in priority view
}

// checkToTimelineItems converts a checkResult (and its children) into TimelineItems,
// updating counters and collecting fixable slugs as a side effect.
func checkToTimelineItems(check checkResult, passCount, warnCount, failCount, skipCount *int, hasFailed *bool, fixableSlugs *[]fixSlugInfo) []ui.TimelineItem {
	var items []ui.TimelineItem

	countCheck(check, passCount, warnCount, failCount, skipCount)
	collectFixableSlugs(check, fixableSlugs)
	if !check.passed && !check.skipped {
		*hasFailed = true
	}

	items = append(items, singleCheckToItem(check))

	for _, child := range check.children {
		countCheck(child, passCount, warnCount, failCount, skipCount)
		collectFixableSlugs(child, fixableSlugs)
		if !child.passed && !child.skipped {
			*hasFailed = true
		}
		items = append(items, singleCheckToItem(child))
	}

	return items
}

// singleCheckToItem converts one checkResult to a TimelineItem.
func singleCheckToItem(check checkResult) ui.TimelineItem {
	icon, style := checkIconAndStyle(check)

	var badge string
	if (!check.passed || check.warning) && !check.skipped {
		if check.requiresAgent {
			badge = renderAgentRequiredBadge()
		} else if b := renderFixLevelBadge(check.fixLevel); b != "" {
			badge = b
		}
	}

	detail := check.detail
	if detail != "" && !check.detailRaw {
		detail = cli.FormatTipText(detail)
	}

	return ui.TimelineItem{
		Icon:      icon,
		Style:     style,
		Text:      check.name + messageAnnotation(check.message),
		Detail:    detail,
		DetailRaw: check.detailRaw,
		Badge:     badge,
	}
}

// checkIconAndStyle returns the appropriate icon and lipgloss style for a check.
func checkIconAndStyle(check checkResult) (string, lipgloss.Style) {
	if check.skipped {
		return ui.IconSkip, ui.MutedStyle
	}
	if check.passed {
		if check.warning {
			if check.requiresAgent {
				return ui.IconAgent, ui.WarnStyle
			}
			return ui.IconWarn, ui.WarnStyle
		}
		return ui.IconPass, ui.PassStyle
	}
	if check.requiresAgent {
		return ui.IconAgent, ui.WarnStyle
	}
	return ui.IconFail, ui.FailStyle
}

// messageAnnotation returns a dimmed parenthesized message, or empty string.
func messageAnnotation(msg string) string {
	if msg == "" {
		return ""
	}
	return " " + ui.MutedStyle.Render("("+msg+")")
}

// priorityBucketToNode converts a priority bucket of checks into a TimelineNode.
func priorityBucketToNode(title string, style lipgloss.Style, checks []checkResult) ui.TimelineNode {
	node := ui.TimelineNode{
		Title: title,
		Style: style,
	}
	for _, check := range checks {
		item := singleCheckToItem(check)
		node.Items = append(node.Items, item)
	}
	return node
}

// renderAgentRequiredBoxContent returns a bordered box body for checks that require
// running `ox agent doctor` inside an AI coding session. Used as TimelineNode.Box content.
func renderAgentRequiredBoxContent(checks []checkResult) string {
	var lines []string
	for _, check := range checks {
		icon, style := checkIconAndStyle(check)
		lines = append(lines, style.Render(icon)+" "+check.name+messageAnnotation(check.message))
		if check.detail != "" {
			lines = append(lines, "  "+ui.MutedStyle.Render(cli.FormatTipText(check.detail)))
		}
	}

	body := strings.Join(lines, "\n")
	body += "\n\n" + ui.AccentStyle.Render("→") + " " +
		ui.AccentStyle.Bold(true).Render("ox agent doctor") +
		ui.MutedStyle.Render("  run inside your AI coding session")

	return ui.RenderBox("", body, ui.BoxInfo)
}

// fixableSlugsHint builds a hint string from fixable slugs for the summary box.
func fixableSlugsHint(slugs []fixSlugInfo) string {
	if len(slugs) == 0 {
		return ""
	}
	// plain --fix skips a NamedFixOnly check (it edits files outside the repo),
	// so those must be named
	var named []string
	for _, s := range slugs {
		if check := GetDoctorCheck(s.slug); check != nil && check.NamedFixOnly {
			named = append(named, "`ox doctor --fix-slug "+s.slug+"`")
		}
	}
	switch {
	case len(named) == 0:
		return "Run `ox doctor --fix` to repair"
	case len(named) == len(slugs):
		return "Run " + strings.Join(named, " and ") + " to repair"
	default:
		return "Run `ox doctor --fix` to repair, and " + strings.Join(named, " and ") + " for the rest"
	}
}

// displayVerboseResults shows full category-based output (ox doctor -v)
func displayVerboseResults(cmd *cobra.Command, categories []checkCategory) bool {
	w := cmd.OutOrStdout()

	var passCount, warnCount, failCount, skipCount int
	hasFailed := false
	var fixableSlugs []fixSlugInfo

	// build timeline nodes from categories
	var nodes []ui.TimelineNode

	for _, cat := range categories {
		node := ui.TimelineNode{
			Title: cat.name,
			Style: ui.AccentStyle,
		}

		for _, check := range cat.checks {
			items := checkToTimelineItems(check, &passCount, &warnCount, &failCount, &skipCount, &hasFailed, &fixableSlugs)
			node.Items = append(node.Items, items...)
		}

		nodes = append(nodes, node)
	}

	// render full timeline
	fmt.Fprint(w, ui.RenderTimeline(nodes, "Done"))

	// summary box
	hint := fixableSlugsHint(fixableSlugs)
	fmt.Fprintln(w, ui.RenderSummaryBox(passCount, warnCount, failCount, skipCount, hint))

	return hasFailed
}

func renderCheck(cmd *cobra.Command, check checkResult, depth int, passCount, warnCount, failCount, skipCount *int) {
	indent := strings.Repeat(ui.TreeIndent, depth)

	// determine status icon and style
	var statusIcon string
	if check.skipped {
		statusIcon = ui.MutedStyle.Render(ui.IconSkip)
		*skipCount++
	} else if check.passed {
		if check.warning {
			// use agent icon for agent-required warnings
			if check.requiresAgent {
				statusIcon = ui.WarnStyle.Render(ui.IconAgent)
			} else {
				statusIcon = ui.WarnStyle.Render(ui.IconWarn)
			}
			*warnCount++
		} else {
			statusIcon = ui.PassStyle.Render(ui.IconPass)
			*passCount++
		}
	} else {
		// use agent icon for agent-required failures
		if check.requiresAgent {
			statusIcon = ui.WarnStyle.Render(ui.IconAgent)
		} else {
			statusIcon = ui.FailStyle.Render(ui.IconFail)
		}
		*failCount++
	}

	// build the check line
	line := fmt.Sprintf("%s%s %s", indent, statusIcon, check.name)
	// add badge for non-passed checks
	if (!check.passed || check.warning) && !check.skipped {
		if check.requiresAgent {
			line += " " + renderAgentRequiredBadge()
		} else if badge := renderFixLevelBadge(check.fixLevel); badge != "" {
			line += " " + badge
		}
	}
	if check.message != "" {
		line += ui.MutedStyle.Render(" (" + check.message + ")")
	}
	fmt.Fprintln(cmd.OutOrStdout(), line)

	// render detail line if present (with command highlighting)
	if check.detail != "" {
		detailIndent := strings.Repeat(ui.TreeIndent, depth+1)
		// format backtick-wrapped commands with highlighting, then apply muted style to the rest
		formattedDetail := cli.FormatTipText(check.detail)
		fmt.Fprintln(cmd.OutOrStdout(), ui.MutedStyle.Render(detailIndent+ui.TreeLast)+formattedDetail)
	}

	// render children with tree indicators
	for _, child := range check.children {
		childIndent := strings.Repeat(ui.TreeIndent, depth)

		// determine child status icon
		var childIcon string
		if child.skipped {
			childIcon = ui.MutedStyle.Render(ui.IconSkip)
			*skipCount++
		} else if child.passed {
			if child.warning {
				// use agent icon for agent-required warnings
				if child.requiresAgent {
					childIcon = ui.WarnStyle.Render(ui.IconAgent)
				} else {
					childIcon = ui.WarnStyle.Render(ui.IconWarn)
				}
				*warnCount++
			} else {
				childIcon = ui.PassStyle.Render(ui.IconPass)
				*passCount++
			}
		} else {
			// use agent icon for agent-required failures
			if child.requiresAgent {
				childIcon = ui.WarnStyle.Render(ui.IconAgent)
			} else {
				childIcon = ui.FailStyle.Render(ui.IconFail)
			}
			*failCount++
		}

		childLine := fmt.Sprintf("%s%s%s %s", childIndent, ui.MutedStyle.Render(ui.TreeChild), childIcon, child.name)
		// add badge for non-passed children
		if (!child.passed || child.warning) && !child.skipped {
			if child.requiresAgent {
				childLine += " " + renderAgentRequiredBadge()
			} else if badge := renderFixLevelBadge(child.fixLevel); badge != "" {
				childLine += " " + badge
			}
		}
		if child.message != "" {
			childLine += ui.MutedStyle.Render(" (" + child.message + ")")
		}
		fmt.Fprintln(cmd.OutOrStdout(), childLine)

		// render child detail (with command highlighting)
		if child.detail != "" {
			detailIndent := childIndent + ui.TreeIndent
			formattedDetail := cli.FormatTipText(child.detail)
			fmt.Fprintln(cmd.OutOrStdout(), ui.MutedStyle.Render(detailIndent+ui.TreeLast)+formattedDetail)
		}
	}
}

// recordDoctorRun saves the doctor run timestamp to .sageox/health.json.
// Runs silently - errors are ignored since this is non-critical telemetry.
func recordDoctorRun(fix bool) {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return
	}

	health, err := config.LoadHealth(gitRoot)
	if err != nil {
		return
	}

	health.RecordDoctorRun()
	if fix {
		health.RecordDoctorFixRun()
	}

	_ = config.SaveHealth(gitRoot, health)
}

// hasRequiresAgentIssues scans doctor results for any non-passing checks
// that require agent intervention (e.g., incomplete sessions needing LLM summarization).
func hasRequiresAgentIssues(categories []checkCategory) bool {
	for _, cat := range categories {
		for _, check := range cat.checks {
			if check.requiresAgent && !check.skipped && (!check.passed || check.warning) {
				return true
			}
			for _, child := range check.children {
				if child.requiresAgent && !child.skipped && (!child.passed || child.warning) {
					return true
				}
			}
		}
	}
	return false
}

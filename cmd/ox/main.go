package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi/parser"
	"github.com/mattn/go-isatty"
	"github.com/sageox/agentx"
	friction "github.com/sageox/frictionax"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/observability"
	"github.com/sageox/ox/internal/telemetry"
	"github.com/spf13/cobra"

	// registers all supported agents for detection
	_ "github.com/sageox/agentx/setup"
)

// maxFrictionRetries limits auto-execute attempts to prevent infinite loops.
// If the corrected command also fails, we stop and show the error.
const maxFrictionRetries = 1

// ansiStripper wraps a writer and strips ANSI escape codes on Write.
//
// Writes arrive in arbitrary chunks (io.Copy hands over 32 KiB at a time), so a
// multi-byte UTF-8 character or an escape sequence (a color, an OSC hyperlink,
// a DCS string, ESC ( charset selection) can straddle two Writes. ansi.Strip
// starts every call from the parser's ground state, which turned a split
// character into U+FFFD and leaked an escape's tail as text. So this runs the
// same state machine as ansi.Strip (charmbracelet/x/ansi width.go) but keeps
// its state between Writes. Text bytes pass straight through and escape
// payloads are dropped as they arrive, so nothing is buffered across Writes.
type ansiStripper struct {
	w      io.Writer
	pstate parser.State // parser state carried into the next Write
	ri, rw int          // bytes seen / expected of the UTF-8 rune in progress
	out    bytes.Buffer // reused per Write
}

func (s *ansiStripper) Write(p []byte) (int, error) {
	s.out.Reset()
	for _, c := range p {
		if s.pstate == parser.Utf8State {
			s.out.WriteByte(c)
			s.ri++
			if s.ri < s.rw {
				continue
			}
			s.pstate, s.ri, s.rw = parser.GroundState, 0, 0
			continue
		}
		state, action := parser.Table.Transition(s.pstate, c)
		switch action {
		case parser.CollectAction:
			if state == parser.Utf8State {
				s.rw = utf8ByteLen(c)
				s.out.WriteByte(c)
				s.ri++
			}
		case parser.PrintAction, parser.ExecuteAction:
			s.out.WriteByte(c)
		}
		s.pstate = state
	}
	if s.out.Len() == 0 {
		return len(p), nil
	}
	_, err := s.w.Write(s.out.Bytes())
	return len(p), err // report original length to caller
}

// utf8ByteLen is the sequence length a UTF-8 lead byte announces (-1 when b
// cannot start one), matching the unexported helper ansi.Strip uses.
func utf8ByteLen(b byte) int {
	switch {
	case b <= 0x7f:
		return 1
	case b >= 0xc0 && b <= 0xdf:
		return 2
	case b >= 0xe0 && b <= 0xef:
		return 3
	case b >= 0xf0 && b <= 0xf7:
		return 4
	}
	return -1
}

// copyDroppingFailedWrites copies src to dst until src ends, dropping each chunk
// dst fails to take. A daemon's stderr is its log file: stopping at the first
// failed write, as io.Copy does, closes the pipe, and every line the daemon logs
// after one full-disk moment then fails with EPIPE.
func copyDroppingFailedWrites(dst io.Writer, src io.Reader) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			_, _ = dst.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// binaryStdout is the process's real stdout, never the ANSI-stripping pipe
// below. Binary output (ox fetch --stdout) must go here: the stripper parses
// its input as terminal text, so a stray ESC or C1 byte in a file would be
// read as the start of an escape sequence and the bytes after it dropped.
var binaryStdout io.Writer = os.Stdout

// stdoutDone reports the copy result so main can fail if output was lost.
var stdoutDone chan error

// stderrWg waits for diagnostics after stdout's result has been reported.
var stderrWg sync.WaitGroup

func init() {
	// Agent UX Decision: Auto-disable terminal colors in agent context.
	//
	// Why: ANSI color codes consume ~100 extra tokens per response and create
	// noise in agent logs. Since agents are the primary consumers of ox output,
	// we optimize for their context windows by default.
	//
	// The NO_COLOR standard (https://no-color.org/) is respected by all color-aware
	// libraries we use: glamour, lipgloss, fatih/color, chroma.
	//
	// Override: Set NO_COLOR=0 to force colors even in agent context.
	if agentx.IsAgentContext() && os.Getenv("NO_COLOR") == "" {
		_ = os.Setenv("NO_COLOR", "1") // Setenv fails only on an invalid name
	}

	// Escape hatch: CLICOLOR_FORCE=1 disables the global ANSI stripper below
	// so styled output flows verbatim through pipes. Used by `make
	// catalog-build` to pipe `ox dev catalog --component=…` into
	// charmbracelet/freeze, which needs the ANSI to produce themed SVGs.
	// See .claude/rules/design.md and docs/design/theming.md.
	forceColor, _ := strconv.ParseBool(os.Getenv("CLICOLOR_FORCE"))

	// When stdout/stderr are not a TTY (piped, captured by agent, etc.),
	// intercept with ANSI-stripping pipes. Lipgloss v2 beta always emits ANSI
	// via Style.Render() regardless of NO_COLOR — the colorprofile.Writer is
	// the intended stripping layer, but ~300 call sites use
	// fmt.Print(style.Render(...)) which bypasses it. These pipes catch
	// everything globally for both streams.
	if !forceColor && !isatty.IsTerminal(os.Stdout.Fd()) && !isatty.IsCygwinTerminal(os.Stdout.Fd()) {
		_ = os.Setenv("NO_COLOR", "1") // keep for libraries that do check it; Setenv fails only on an invalid name

		pr, pw, err := os.Pipe()
		if err == nil {
			realStdout := os.Stdout
			binaryStdout = realStdout
			os.Stdout = pw

			stdoutDone = make(chan error, 1)
			go func() {
				// Keep Go's default SIGPIPE behavior for early-closing consumers
				// such as head; other write errors are reported by main.
				_, err := io.Copy(&ansiStripper{w: realStdout}, pr)
				// Unblock a producer still writing after the destination failed.
				_ = pr.Close()
				stdoutDone <- err
			}()
		}
	}
	if !forceColor && !isatty.IsTerminal(os.Stderr.Fd()) && !isatty.IsCygwinTerminal(os.Stderr.Fd()) {
		pr, pw, err := os.Pipe()
		if err == nil {
			realStderr := os.Stderr
			os.Stderr = pw

			stderrWg.Add(1)
			go func() {
				defer stderrWg.Done()
				defer pr.Close()
				copyDroppingFailedWrites(&ansiStripper{w: realStderr}, pr)
			}()
		}
	}

	// initialize friction handling for "did you mean?" suggestions
	// must happen after all commands are registered via init() in other files
	initFriction(rootCmd)
}

func main() {
	// A detached sender started by telemetry.CapturePostHog: post the event on
	// stdin and exit before any command setup.
	if len(os.Args) == 2 && os.Args[1] == telemetry.PostHogSenderArg {
		telemetry.RunPostHogSender(os.Stdin)
		return
	}

	// Read before setting: this process was started by another ox only if
	// the marker was already there.
	startedByOx = os.Getenv(envStartedByOx) != ""
	_ = os.Setenv(envStartedByOx, "1") // Setenv fails only on an invalid name

	// Do not load dotenv files from the working directory. A checkout must not
	// choose where inherited credentials are sent or replace the user's telemetry
	// preferences. Environment overrides must come from the invoking process.

	// The Claude Code status line runs on every refresh and must stay local
	// and fast, so it skips cobra's pre-run (daemon ping, feature flags).
	if isStatuslineFastPath(os.Args[1:]) {
		runStatuslineFastPath(os.Args[1:])
		return
	}

	exitCode := executeWithSignalContext(os.Args[1:])
	// Flush the result before deciding success, while stderr can still report
	// a failed destination. Preserve an existing command failure's exit code.
	os.Stdout.Close()
	if stdoutDone != nil {
		if err := <-stdoutDone; err != nil {
			err = fmt.Errorf("write stdout: %w", err)
			printError(err)
			if exitCode == 0 {
				exitCode = 1
				if cliCtx != nil {
					cliCtx.Err = err
				}
			}
		}
	}
	// Before the trace flush below, which can take seconds and must not count
	// toward the command's reported duration.
	capturePostHogCommand(exitCode, os.Stderr)

	// Right after the command's own output, before the trace flush below, so
	// the one-line ask is not delayed by it.
	showStarHint(exitCode, os.Stderr)

	// Record cli.exit_code on the root OTel span and flush. This runs on
	// both success and error paths so failed commands appear in traces
	// with the right exit code — PersistentPostRunE only fires on success
	// in cobra, so it cannot be relied on for error reporting.
	observability.SetExitCode(exitCode)
	observability.Shutdown(context.Background())

	// Flush diagnostics after reporting any stdout failure.
	os.Stderr.Close()
	stderrWg.Wait()

	os.Exit(exitCode)
}

// executeWithSignalContext runs the CLI under a context that cancels on
// SIGINT/SIGTERM. Subprocesses run in their own process group (see
// internal/gitutil), so a terminal Ctrl-C no longer reaches them directly;
// they die only when this context is canceled.
func executeWithSignalContext(args []string) int {
	ctx, cancel := context.WithCancel(context.Background())
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt, syscall.SIGTERM)
	stop := func() {
		signal.Stop(interrupts)
		cancel()
	}
	defer stop()
	go func() {
		select {
		case <-interrupts:
			// Restore default handling before cleanup can start, so a second
			// Ctrl-C terminates even when cleanup ignores cancellation.
			stop()
		case <-ctx.Done():
		}
	}()
	return executeWithFrictionRecovery(ctx, args, 0)
}

// commandExitError carries the exit status for a command that has already
// handled its output, bypassing friction recovery and duplicate error output.
type commandExitError struct {
	ExitCode int
	Message  string
}

func (e *commandExitError) Error() string {
	return e.Message
}

// executeWithFrictionRecovery runs the command with friction recovery support.
// If the command fails and we can auto-correct with high confidence, we retry
// with the corrected args. Returns the exit code.
func executeWithFrictionRecovery(ctx context.Context, args []string, attempt int) int {
	// CRITICAL: Reset Cobra state before re-execution to prevent flag pollution
	// from the previous attempt. Without this, flags may carry over incorrectly.
	rootCmd.ResetFlags()
	// Re-register persistent flags after ResetFlags() clears them
	registerPersistentFlags()
	localMCP := localMCPRequested(args)
	// Resolve cached/env feature flags before Cobra parses the command. This is
	// required for default-off commands: help and command lookup both happen
	// before PersistentPreRunE.
	if !headlessLedgerReadRequested(args) && !localMCP {
		initFeatureFlags(rootCmd)
		syncFeatureGatedCommands(rootCmd)
	}
	// the first attempt gets the pre-cobra rewrites: a one-word command line or
	// a subcommand typed as a flag is fixed before flag aliases look at the
	// argv. Both run after the feature-gate sync so an enabled gated command
	// resolves like any other.
	if attempt == 0 && !localMCP {
		args = applyCatalogTokenRewrites(normalizeInvocation(args), loadFlagAliases(defaultCatalogJSON))
	}
	rootCmd.SetArgs(args)
	preRunReached = false
	start := time.Now()

	// mark retry attempts to avoid telemetry double-counting
	if attempt > 0 {
		_ = os.Setenv("OX_FRICTION_RETRY", "1") // Setenv fails only on an invalid name
	}

	// Cobra shows help for non-runnable groups before validating arguments.
	// Validate those groups explicitly, using Cobra's flag parser so values
	// and arguments after -- retain their normal meaning. Leave explicit help
	// and runnable commands to Cobra, including the custom agent dispatcher.
	cmd, groupArgs, findErr := rootCmd.Find(args)
	var err error
	if findErr == nil && cmd.HasParent() && !cmd.Runnable() {
		cmd.InitDefaultHelpFlag()
		if flagErr := cmd.ParseFlags(groupArgs); flagErr == nil {
			help, _ := cmd.Flags().GetBool("help")
			if !help {
				err = cobra.NoArgs(cmd, cmd.Flags().Args())
			}
		}
	}
	if err == nil {
		cmd, err = rootCmd.ExecuteContextC(ctx)
	}
	unknownCommand := err != nil && strings.HasPrefix(err.Error(), `unknown command "`)
	if unknownCommand {
		err = fmt.Errorf("%w\n\nRun '%s --help' for usage", err, cmd.CommandPath())
	}
	if err != nil && !headlessLedgerReadRequested(args) && !localMCP {
		switch {
		case !preRunReached:
			// Cobra rejected the invocation before ox built its context. Give
			// usage telemetry one, so the mistake is counted like any failure.
			err = errkind.WithDetail(errkind.Usage, cobraRejection(err), err)
			if !isFeedbackCommand(cmd) {
				cliCtx = rejectedInvocationContext(cmd, start)
			}
		case cobraFlagValidation(err):
			// Required flags and flag groups are checked after
			// PersistentPreRunE, so the context exists; only the kind is missing.
			err = errkind.WithDetail(errkind.Usage, cobraRejection(err), err)
		}
	}
	if cliCtx != nil {
		cliCtx.Err = err
	}
	if err == nil {
		return 0
	}

	// Commands that have already rendered an error envelope may return a
	// typed exit-code error (conversation and ledger read commands use this path to
	// surface usage_error as exit 2 without going through the default
	// error printer or friction recovery). RunE writes the envelope to
	// stdout before returning; here we only need to honor the code.
	var commandExit *commandExitError
	if errors.As(err, &commandExit) {
		return commandExit.ExitCode
	}
	if errors.Is(err, tea.ErrInterrupted) || ctx.Err() != nil {
		fmt.Fprintln(os.Stderr, "Interrupted.")
		return 130
	}
	if isFeedbackCommand(cmd) || localMCP {
		// Local helpers and feedback failures must not trigger analytics or retries.
		printError(err)
		return 1
	}
	if headlessLedgerReadRequested(args) {
		// Cobra flag parsing can fail before RunE. Keep even that path out
		// of friction recovery, which sends daemon events and can retry.
		if cmd, _, _ := rootCmd.Find(args); cmd == gitCredentialHelperCmd {
			return 2 // Git helpers must keep their protocol output silent.
		}
		return writeReadSyncUsageError(rootCmd, args)
	}

	// try friction recovery
	if frictionEngine == nil {
		printError(err)
		return 1
	}

	// plan the correction without running anything: catalog match on the whole
	// input, then on its leading words, then a plausibility-guarded fuzzy guess.
	// Auto-execution is already downgraded to a suggestion here when the
	// corrected argv would not parse.
	plan := planCorrection(args, err)
	result := plan.Result
	if result == nil {
		printError(err)
		return 1
	}

	// record what we offered next to what was typed, so the catalog can learn
	// which corrections agents actually needed
	attachSuggestion(result)

	// send friction event to daemon for analytics (fire-and-forget)
	sendFrictionEvent(result.Event)

	// Friction's fuzzy candidates are full command paths, so a nested typo
	// such as "session lsit" can suggest an unrelated root command. Use the
	// group's own subcommands for guesses, retaining curated catalog remaps.
	if unknownCommand && cmd.HasParent() && (!cmd.Runnable() || cmd.HasSubCommands()) &&
		(result.Suggestion == nil || result.Suggestion.Type == friction.SuggestionLevenshtein) {
		printError(err)
		if cmd.SuggestionsMinimumDistance <= 0 {
			cmd.SuggestionsMinimumDistance = 2 // Cobra's default edit distance
		}
		for _, suggestion := range cmd.SuggestionsFor(cmd.Flags().Arg(0)) {
			fmt.Fprintf(os.Stderr, "Did you mean '%s %s'?\n", cmd.CommandPath(), suggestion)
		}
		return 1
	}

	// determine output mode
	// cfg is nil when cobra rejected the invocation before the command's setup
	// ran, so a --json typed on the failing command line is read from args
	jsonMode := (cfg != nil && cfg.JSON) || argsRequestJSON(args)

	// emit correction/suggestion for learning
	emitCorrection(plan, jsonMode || agentx.IsAgentContext())

	// auto-execute if high confidence and within retry limit
	if result.AutoExecute && attempt < maxFrictionRetries {
		return executeWithFrictionRecovery(ctx, result.CorrectedArgs, attempt+1)
	}

	// no auto-execute - show the original error
	printError(err)
	return 1
}

// printError prints an error message with styling if appropriate.
func printError(err error) {
	if !cli.IsSilent(err) {
		fmt.Fprintf(os.Stderr, "%s %s\n", cli.Styles.Error.Render("Error:"), err)
	}
}

// rejectedInvocationContext builds the context usage telemetry needs for an
// invocation Cobra rejected before PersistentPreRunE. ProjectRoot is found the
// way cli.NewContext finds it, so a mistake typed in a repository set up for a
// staging endpoint is classified by that project, not by the production
// default endpoint.Get returns when more than one endpoint is signed in.
func rejectedInvocationContext(cmd *cobra.Command, start time.Time) *cli.Context {
	return &cli.Context{Cmd: cmd, CommandStartTime: start, Ctx: context.Background(), ProjectRoot: config.FindProjectRoot()}
}

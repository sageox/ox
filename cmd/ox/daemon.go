package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/logger"
	"github.com/sageox/ox/internal/proc"
	"github.com/sageox/ox/internal/repotools"
	"github.com/sageox/ox/internal/selfexec"
	"github.com/sageox/ox/internal/useragent"
	"github.com/sageox/ox/internal/version"
	"github.com/spf13/cobra"
)

var daemonCmd = &cobra.Command{
	Use:   "daemon",
	Short: "Manage the background sync daemon",
	Long: `The SageOx daemon runs in the background to sync your ledger repository.

It handles:
  - Automatic git push when ledger changes are detected
  - Periodic git pull to fetch remote changes
  - Debouncing rapid changes to avoid excessive commits`,
}

// How long to wait for a stopped daemon to actually release the workspace.
// Stop() is an IPC request, not a kill: the incumbent first drains in-flight
// work (CodeDB indexing, ledger pushes) before it unlinks its socket and exits,
// which takes up to daemon.MaxGracefulShutdown. The budget is derived from that
// so the CLI never gives up on a daemon that is correctly draining; the extra
// margin covers process teardown. Bounded so a wedged incumbent is force-stopped
// instead of hanging a container start forever.
const (
	daemonStopWaitBudget     = daemon.MaxGracefulShutdown + 5*time.Second
	daemonStopWaitInterval   = 100 * time.Millisecond
	daemonStopProgressAfter  = 2 * time.Second // quiet for a normal stop, one line when it drags
	daemonStopRequestTimeout = 2 * time.Second // busy daemons answer slowly; 50ms would misread that as dead
)

// daemonStartAction is what `ox daemon start` should do, given whether a daemon
// already holds this workspace and whether this invocation is meant to BE the
// daemon (--foreground) rather than spawn one.
type daemonStartAction int

const (
	daemonStartSpawn      daemonStartAction = iota // nothing holds it: spawn a background child
	daemonStartNoop                                // something holds it and we were only asked to spawn
	daemonStartForeground                          // nothing holds it: become the daemon
	daemonStartTakeover                            // something holds it, but the caller wants to BE the daemon
)

// decideDaemonStart is split out of RunE so the takeover case is unit-testable
// without a live daemon and a socket.
//
// The takeover case is the entire reason this is a function. `--foreground` is
// how a SUPERVISED service is started — a container execs it as PID 1 and
// expects it to run until killed. A supervised process that returns 0 is read
// by its supervisor as "the service finished", so it gets restarted, finds the
// same incumbent, and returns 0 again. Nothing in that loop looks like an
// error: it ran 624 times in one pod over two days, reporting exitCode=0 every
// time, and the only visible symptom was a sidecar that was never up
// (sageox-monorepo#2608). So "already running" may be a no-op for a background
// spawn, and must NEVER be one for --foreground.
func decideDaemonStart(alreadyRunning, foreground bool) daemonStartAction {
	switch {
	case alreadyRunning && foreground:
		return daemonStartTakeover
	case alreadyRunning:
		return daemonStartNoop
	case foreground:
		return daemonStartForeground
	default:
		return daemonStartSpawn
	}
}

// daemonStopOps are the side effects of stopping a daemon, injected so the
// request -> wait -> escalate decision is unit-testable without a live daemon,
// a socket, or a process to signal.
type daemonStopOps struct {
	requestStop func() error // IPC stop: asks the daemon to drain and exit
	isRunning   func() bool  // whether the daemon still holds the workspace
	forceStop   func() error // SIGTERM/SIGKILL plus socket/PID/registry cleanup
	progress    func(msg string)
	warn        func(msg string)
}

// daemonStopOutcome distinguishes a daemon that exited on request from one that
// had to be killed, so callers can describe what actually happened.
type daemonStopOutcome int

const (
	daemonStopGraceful daemonStopOutcome = iota // exited on its own after the IPC stop
	daemonStopForced                            // had to be force-stopped
)

// stopDaemonAndWait asks the daemon to stop, waits up to budget for it to
// release the workspace, and force-stops it when it cannot or will not.
//
// A daemon is force-stopped when the IPC request itself fails or when the wait
// runs out. The failed-request case is not an error but a symptom: a daemon
// already draining from an earlier stop has closed its listener, so a second
// `ox daemon restart` dials a socket file with no listener and gets
// ECONNREFUSED even though the process is very much alive.
func stopDaemonAndWait(ops daemonStopOps, budget, interval, progressAfter time.Duration) (daemonStopOutcome, error) {
	if err := ops.requestStop(); err != nil {
		ops.warn(fmt.Sprintf("Daemon did not accept the stop request (%v); force-stopping it", err))
		return forceStopDaemon(ops)
	}

	start := time.Now()
	progressShown := false
	for time.Since(start) < budget {
		if !ops.isRunning() {
			return daemonStopGraceful, nil
		}
		if !progressShown && time.Since(start) >= progressAfter {
			ops.progress("Waiting for daemon to finish in-flight work…")
			progressShown = true
		}
		time.Sleep(interval)
	}

	ops.warn(fmt.Sprintf("Daemon did not exit within %s; force-stopping it", budget))
	return forceStopDaemon(ops)
}

// forceStopDaemon escalates to the shared stale-daemon kill path and verifies
// the daemon is really gone, so a restart never proceeds against a survivor.
func forceStopDaemon(ops daemonStopOps) (daemonStopOutcome, error) {
	if err := ops.forceStop(); err != nil {
		return daemonStopForced, fmt.Errorf("failed to force-stop daemon: %w", err)
	}
	if ops.isRunning() {
		return daemonStopForced, errors.New("daemon is still running after force-stop")
	}
	return daemonStopForced, nil
}

// liveDaemonStopOps wires daemonStopOps to the real daemon and terminal.
func liveDaemonStopOps() daemonStopOps {
	return daemonStopOps{
		requestStop: func() error {
			return daemon.NewClientForCurrentRepoWithTimeout(daemonStopRequestTimeout).Stop()
		},
		isRunning: daemon.IsRunning,
		// stop-only: start and restart run the replacement preflight before
		// asking anything to stop (replaceRunningDaemon), and `ox daemon stop`
		// must work from a process that could not host a daemon itself
		forceStop: daemon.StopDaemonForCurrentWorkspace,
		progress:  cli.PrintInfo,
		warn:      cli.PrintWarning,
	}
}

// stopRunningDaemonAndWait stops the daemon holding this workspace and blocks
// until it has actually released it. Shared by `stop`, `restart` and `start
// --foreground`'s takeover — all would otherwise race a half-dead incumbent
// for the socket.
func stopRunningDaemonAndWait() (daemonStopOutcome, error) {
	return stopDaemonAndWait(liveDaemonStopOps(), daemonStopWaitBudget, daemonStopWaitInterval, daemonStopProgressAfter)
}

// replaceRunningDaemon stops the running daemon so this process can start its
// replacement, but only after preflight shows the replacement could serve
// (sageox/ox#2081). Without it, a sandboxed caller with IPC access stopped a
// healthy daemon, then its replacement failed the Ledger write and exited,
// leaving the workspace with no daemon.
func replaceRunningDaemon(preflight func() error, stop func() (daemonStopOutcome, error)) error {
	if err := preflight(); err != nil {
		return fmt.Errorf("leaving the running daemon in place, this process cannot replace it: %w", err)
	}
	_, err := stop()
	return err
}

var daemonStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the background daemon",
	Long:  "Starts the SageOx daemon in the background for automatic ledger sync.",
	// With --foreground this invocation IS the daemon: it blocks until the
	// daemon exits, which can be days later. Without it, the command spawns a
	// child and returns in milliseconds. Only the former is a service, and
	// only the former must be kept out of command-latency instrumentation.
	Annotations: map[string]string{
		cli.AnnotationLongRunning: "flag:foreground",
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		foreground, _ := cmd.Flags().GetBool("foreground")

		switch decideDaemonStart(daemon.IsRunning(), foreground) {
		case daemonStartNoop:
			cli.PrintInfo("Daemon is already running")
			cli.PrintHint("  Run 'ox daemon status' to see details")
			return nil
		case daemonStartTakeover:
			cli.PrintInfo("Daemon already running — stopping it to take over in the foreground")
			if err := replaceRunningDaemon(daemon.PreflightReplacementForCurrentWorkspace, stopRunningDaemonAndWait); err != nil {
				return err
			}
		}

		// kill any stale daemon for this workspace before starting a new one
		if err := daemon.KillStaleDaemonForCurrentWorkspace(); err != nil {
			return fmt.Errorf("failed to stop stale daemon: %w", err)
		}

		// the same resolution the preflight probed
		ledgerPath, err := daemon.ReplacementLedgerPath()
		if err != nil {
			return fmt.Errorf("resolve daemon Ledger: %w", err)
		}

		if foreground {
			// run in foreground (for debugging)
			return runDaemonForeground(ledgerPath)
		}

		// start in background
		return startDaemonBackground(ledgerPath)
	},
}

var daemonStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the background daemon",
	RunE: func(cmd *cobra.Command, args []string) error {
		if !daemon.IsRunning() {
			fmt.Println("Daemon is not running")
			return nil
		}

		outcome, err := stopRunningDaemonAndWait()
		if err != nil {
			return err
		}

		if outcome == daemonStopForced {
			fmt.Println("Daemon force-stopped")
		} else {
			fmt.Println("Daemon stopped")
		}
		return nil
	},
}

var daemonRestartCmd = &cobra.Command{
	Use:   "restart",
	Short: "Restart the background daemon",
	Long:  "Stops the running daemon and starts a new one.",
	RunE: func(cmd *cobra.Command, args []string) error {
		// stop if running
		if daemon.IsRunning() {
			if err := replaceRunningDaemon(daemon.PreflightReplacementForCurrentWorkspace, stopRunningDaemonAndWait); err != nil {
				return err
			}
		}

		// the same resolution the preflight probed
		ledgerPath, err := daemon.ReplacementLedgerPath()
		if err != nil {
			return fmt.Errorf("resolve daemon Ledger: %w", err)
		}

		// start in background
		return startDaemonBackground(ledgerPath)
	},
}

var daemonStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show daemon status",
	RunE: func(cmd *cobra.Command, args []string) error {
		jsonOutput, _ := cmd.Flags().GetBool("json")
		verbose, _ := cmd.Flags().GetBool("verbose")

		if !daemon.IsRunning() {
			switch daemon.GetState() {
			case daemon.DaemonStateStarting:
				if jsonOutput {
					fmt.Println(`{"running": false, "starting": true}`)
				} else {
					fmt.Print(daemon.FormatStarting())
				}
			case daemon.DaemonStateStuck:
				if jsonOutput {
					fmt.Println(`{"running": false, "stuck": true}`)
				} else {
					fmt.Print(daemon.FormatStuck())
				}
			default:
				if jsonOutput {
					fmt.Println(`{"running": false}`)
				} else {
					fmt.Print(daemon.FormatNotRunning(config.IsInitializedInCwd()))
				}
			}
			return nil
		}

		// status is human-initiated, use longer timeout than default 50ms IPC;
		// retry once with even longer timeout if daemon is busy (initial sync, GC)
		client := daemon.NewClientForCurrentRepoWithTimeout(500 * time.Millisecond)
		status, err := client.Status()
		if err != nil && isTimeoutErr(err) {
			client = daemon.NewClientForCurrentRepoWithTimeout(2 * time.Second)
			status, err = client.Status()
		}
		if err != nil {
			if isTimeoutErr(err) {
				return fmt.Errorf("daemon is busy (likely syncing), try again in a moment")
			}
			return fmt.Errorf("failed to get status: %w", err)
		}

		if jsonOutput {
			cliVer := version.Version
			jsonStatus := daemon.BuildStatusJSON(status, cliVer)
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			if err := enc.Encode(jsonStatus); err != nil {
				return fmt.Errorf("failed to marshal status: %w", err)
			}
			return cli.WriteJSONBytes(os.Stdout, buf.Bytes())
		}

		// always fetch history for sparkline; verbose adds sync history table
		history, _ := client.SyncHistory()
		cliVer := version.Version
		if verbose {
			fmt.Print(daemon.FormatStatusVerbose(status, history, cliVer))
		} else {
			fmt.Print(daemon.FormatStatusWithSparkline(status, history, cliVer))
		}

		return nil
	},
}

var daemonLogsCmd = &cobra.Command{
	Use:   "logs",
	Short: "Show daemon logs",
	RunE: func(cmd *cobra.Command, args []string) error {
		lines, _ := cmd.Flags().GetInt("lines")
		follow, _ := cmd.Flags().GetBool("follow")
		showPath, _ := cmd.Flags().GetBool("path")
		all, _ := cmd.Flags().GetBool("all")

		logPath := daemon.LogPath()

		if showPath {
			fmt.Println(logPath)
			return nil
		}

		if _, err := os.Stat(logPath); os.IsNotExist(err) {
			fmt.Println("No daemon logs found")
			return nil
		}

		tailCmd := exec.Command("tail", daemonLogTailArgs(lines, all, follow, logPath)...)
		tailCmd.Stderr = os.Stderr

		// colorize when output is a terminal
		colorize := isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd())
		if !colorize {
			tailCmd.Stdout = os.Stdout
			return tailCmd.Run()
		}

		stdout, err := tailCmd.StdoutPipe()
		if err != nil {
			return fmt.Errorf("failed to create pipe: %w", err)
		}

		if err := tailCmd.Start(); err != nil {
			return fmt.Errorf("failed to start tail: %w", err)
		}

		cli.StreamFormattedLogs(stdout, os.Stdout)
		return tailCmd.Wait()
	},
}

// daemonLogTailArgs returns the tail arguments `ox daemon logs` runs with.
func daemonLogTailArgs(lines int, all, follow bool, path string) []string {
	args := []string{"-n", fmt.Sprintf("%d", lines)}
	if all {
		args = []string{"-n", "+1"} // entire file from line 1
	}
	if follow {
		// -F, not -f: the next daemon start renames a log over 10 MB and
		// opens a new one at this path, and -f would keep reading the old file
		args = append(args, "-F")
	}
	return append(args, path)
}

var daemonListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all running ox daemons",
	Long:  "Shows all ox daemons running on this host across all workspaces.",
	RunE: func(cmd *cobra.Command, args []string) error {
		daemons, err := daemon.ListRunningDaemons()
		if err != nil {
			return fmt.Errorf("failed to list daemons: %w", err)
		}

		fmt.Print(daemon.FormatDaemonList(daemons))
		return nil
	},
}

var daemonKillCmd = &cobra.Command{
	Use:   "kill",
	Short: "Kill daemon(s)",
	Long:  "Kill one or more ox daemons. Use --all to kill all running daemons.",
	RunE: func(cmd *cobra.Command, args []string) error {
		all, _ := cmd.Flags().GetBool("all")

		if !all {
			// kill current workspace daemon
			if !daemon.IsRunning() {
				fmt.Println("No daemon running for current workspace")
				return nil
			}

			client := daemon.NewClientForCurrentRepo()
			if err := client.Stop(); err != nil {
				return fmt.Errorf("failed to stop daemon: %w", err)
			}

			fmt.Println("Daemon stopped")
			return nil
		}

		// kill all daemons
		killed, err := daemon.KillAllDaemons()
		if err != nil {
			return fmt.Errorf("failed to kill daemons: %w", err)
		}

		if len(killed) == 0 {
			fmt.Println("No daemons were running")
			return nil
		}

		for _, d := range killed {
			fmt.Printf("Stopped daemon for %s (PID %d)\n",
				d.WorkspacePath, d.PID)
		}
		fmt.Printf("\n%d daemon(s) stopped\n", len(killed))
		return nil
	},
}

func init() {
	daemonStartCmd.Flags().Bool("foreground", false, "run in foreground (for debugging)")
	daemonStartCmd.Flags().String("repo", "", "repo name (for ps identification)")
	daemonStartCmd.Flags().MarkHidden("repo")
	daemonStatusCmd.Flags().BoolP("verbose", "v", false, "show detailed sync history")
	daemonLogsCmd.Flags().IntP("lines", "n", 50, "number of lines to show")
	daemonLogsCmd.Flags().BoolP("follow", "f", false, "follow log output")
	daemonLogsCmd.Flags().Bool("path", false, "print log file path and exit")
	daemonLogsCmd.Flags().Bool("all", false, "show all log lines")
	daemonKillCmd.Flags().Bool("all", false, "kill all running ox daemons")

	daemonCmd.AddCommand(daemonStartCmd)
	daemonCmd.AddCommand(daemonStopCmd)
	daemonCmd.AddCommand(daemonRestartCmd)
	daemonCmd.AddCommand(daemonStatusCmd)
	daemonCmd.AddCommand(daemonLogsCmd)
	daemonCmd.AddCommand(daemonListCmd)
	daemonCmd.AddCommand(daemonKillCmd)

	// hidden alias: 'ox daemon log' → 'ox daemon logs'
	daemonLogCmd := &cobra.Command{
		Use:    "log",
		Hidden: true,
		RunE:   daemonLogsCmd.RunE,
	}
	daemonLogCmd.Flags().IntP("lines", "n", 50, "number of lines to show")
	daemonLogCmd.Flags().BoolP("follow", "f", false, "follow log output")
	daemonLogCmd.Flags().Bool("path", false, "print log file path and exit")
	daemonLogCmd.Flags().Bool("all", false, "show all log lines")
	daemonCmd.AddCommand(daemonLogCmd)
}

// runDaemonForeground runs the daemon in the foreground.
func runDaemonForeground(ledgerPath string) error {
	// This process IS the daemon from here on. Mark it before anything can
	// issue a request, so every outbound call — whatever client builds it —
	// identifies as background traffic. The server keys its "exclude daemon
	// polling from human CLI activity" rule off this User-Agent, so a request
	// that escapes with the interactive UA is silently counted as a human.
	useragent.SetDaemonMode()

	cfg := daemonConfig(ledgerPath)

	// default to INFO; OX_LOG_LEVEL=debug enables verbose output
	logLevel := slog.LevelInfo
	if os.Getenv("OX_LOG_LEVEL") == "debug" {
		logLevel = slog.LevelDebug
	}
	logger := newDaemonLogger(os.Stderr, logLevel)

	d := daemon.New(cfg, logger)
	if err := d.Start(); err != nil {
		return err
	}

	if !d.RestartRequested() {
		return nil
	}
	return reexecDaemon(cfg, logger)
}

// newDaemonLogger builds the logger for the daemon log. That log survives
// reboots and lands in home-directory backups, so its lines get the secret
// redaction internal/logger's handlers apply. It includes the PID so
// multi-daemon scenarios and auto-restarts can be distinguished.
func newDaemonLogger(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{
		Level:       level,
		ReplaceAttr: logger.RedactAttr,
	})).With("pid", os.Getpid())
}

// daemonConfig is the configuration `ox daemon start` runs the daemon with.
func daemonConfig(ledgerPath string) *daemon.Config {
	cfg := daemon.DefaultConfig()
	cfg.LedgerPath = ledgerPath
	cfg.ProjectRoot = findGitRoot() // required for team context syncing
	cfg.DisposableMachine = config.DisposableMachineEnabled()
	return cfg
}

// execProcess replaces this process; tests stub it.
var execProcess = syscall.Exec

// reexecDaemon re-executes this daemon in place (same PID, same FDs), running
// the binary now installed. The daemon moved to $HOME at start (StabilizeCWD),
// and `daemon start` finds its project, Ledger, and workspace from the working
// directory. Return to the original project before re-exec so version upgrades
// and restarts after the Ledger's first clone retain its workspace and Ledger.
func reexecDaemon(cfg *daemon.Config, logger *slog.Logger) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("self-restart: resolve executable: %w", err)
	}
	if cfg.ProjectRoot != "" {
		if err := os.Chdir(cfg.ProjectRoot); err != nil {
			return fmt.Errorf("self-restart: return to the project: %w", err)
		}
	}
	logger.Info("re-executing daemon", "exe", exe)
	return execProcess(exe, os.Args, os.Environ())
}

// startDaemonBackground starts the daemon as a background process.
func startDaemonBackground(ledgerPath string) error {
	// get the path to the current executable
	exe, err := selfexec.Path()
	if err != nil {
		return fmt.Errorf("failed to get executable path: %w", err)
	}

	logFile, err := daemon.OpenLog()
	if err != nil {
		return err
	}
	logPath := logFile.Name()

	// build args with repo name for ps visibility
	args := []string{"daemon", "start", "--foreground"}
	if gitRoot := findGitRoot(); gitRoot != "" {
		if name := repotools.GetRepoName(gitRoot); name != "" {
			args = append(args, "--repo="+name)
		}
	}

	// start daemon process
	cmd := exec.Command(exe, args...)
	proc.Detach(cmd)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	// set CWD to git root so daemon computes correct repo-based workspace ID
	// from .sageox/config.json (without this, subdirectory CWDs cause fallback
	// to path-based hashing, creating duplicate daemons per clone/worktree)
	if gitRoot := findGitRoot(); gitRoot != "" {
		cmd.Dir = gitRoot
	}

	if err := cmd.Start(); err != nil {
		logFile.Close()
		return fmt.Errorf("failed to start daemon: %w", err)
	}

	// don't wait for the process
	logFile.Close()

	cli.PrintSuccess(fmt.Sprintf("Daemon started (pid %d)", cmd.Process.Pid))

	// brief readiness poll (up to 2s) to confirm daemon is accepting IPC
	ready := false
	for i := 0; i < 20; i++ {
		time.Sleep(100 * time.Millisecond)
		if daemon.IsRunning() {
			ready = true
			break
		}
	}
	if !ready {
		cli.PrintHint("  May be delayed due to recent restarts")
	}

	cli.PrintHint(fmt.Sprintf("  Logs: %s", logPath))
	cli.PrintHint("  Run 'ox daemon status' to see details")
	return nil
}

// isTimeoutErr returns true if the error is a socket I/O timeout.
func isTimeoutErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "i/o timeout")
}

// isUnknownMessageTypeErr returns true if the daemon rejected an IPC
// message type it doesn't recognize — the signature of an old daemon
// binary (predating a newly added message type) still running when a
// newer CLI talks to it.
func isUnknownMessageTypeErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unknown message type")
}

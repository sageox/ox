package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/sageox/ox/pkg/sessionsummary"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var sessionImportCmd = &cobra.Command{
	Use:   "import",
	Short: "Upload past Claude Code, Codex, and Antigravity sessions from this repo to the Ledger",
	Long: `Upload the Claude Code, Codex, and Antigravity sessions you ran in this repo before SageOx,
or with recording off, to the team's Ledger.

The import shows a preview first: which sessions are ready, and which are
skipped and why. At a terminal, browse opening requests, human prompts and
the last AI reply, then choose sessions with Space. Press b for a local browser,
or start with --browse. The browser returns your selection to the terminal;
nothing is uploaded until you confirm there. Previewing calls no summarizer.
Use --preview --session <id> to read one session without importing it.
Each imported session is
summarized on this computer by your own claude or codex CLI, in an isolated
mode with no tools, and then uploaded once. A session the summarizer judges
not worth sharing stays on this computer, as it would had ox recorded it.
Up to 3 sessions are summarized at once; --parallel 1 runs one at a time.
Running the import again uploads nothing twice: sessions already imported,
and sessions ox recorded live, are recognized and skipped.

The import lists sessions with evidence of an abort or Ledger removal as
aborted and skips them by default. Removal records are stored in the local
Ledger cache. Removals made before ox saved these records, or removals made
from a clone that does not share this cache, may still be offered for import.
To upload an aborted session, name it with --session and add --include-aborted.

A recording you removed on this machine is held back differently: it is listed
as ready but left unselected, and --session or the picker uploads it. 'ox agent
<id> session delete' and removing a local recording with 'ox session remove'
hold it for good. 'ox session prune', and recordings ox drops itself, hold it
for 30 days or until the session continues.

With --json, each session's state is one of ready, in_progress,
already_imported, recorded_live, aborted, not_shared, needs_summarizer or
ineligible, and counts has a key for each state present. Only ready sessions
are uploaded; treat any other value, including one added later, as skipped.

This is not 'ox agent <id> session import', which adds a planning
conversation to the current recording.`,
	Example: `  ox session import                    # preview, then confirm
  ox session import --browse          # review in a local browser
  ox session import --preview --session 3f9a1c2b
  ox session import --dry-run --json   # preview only, machine-readable
  ox session import --agent codex --since 30d
  ox session import --session 3f9a1c2b --yes
  ox session import --session 3f9a1c2b --include-aborted`,
	Args: cobra.NoArgs,
	RunE: runSessionImport,
}

func init() {
	sessionCmd.AddCommand(sessionImportCmd)
	addSessionImportFlags(sessionImportCmd.Flags())
}

// addSessionImportFlags registers selection and publication limits shared by all import commands.
func addSessionImportFlags(f *pflag.FlagSet) {
	f.String("agent", "", "only sessions from this tool: claude, codex, or antigravity")
	f.String("since", "", "only sessions active within this window (7d, 48h) or since a date (2026-09-01)")
	f.StringSlice("session", nil, "import exactly these sessions, by native session ID or a unique prefix of 8+ characters")
	f.String("summarizer", "", "summarize with this CLI instead of each session's own: claude or codex")
	f.Int("parallel", importDefaultParallel, "maximum sessions summarized at once (at least 1)")
	f.Bool("dry-run", false, "preview only; never upload")
	f.Bool("browse", false, "review session content in a local browser; return to the terminal to confirm")
	f.Bool("preview", false, "read one session's content without importing; requires --session")
	f.Bool("include-aborted", false, "also upload the sessions named with --session whose ox recording you aborted")
	// Test-only: <dir>/claude stands in for ~/.claude and <dir>/codex for ~/.codex.
	f.String("from-test-data", "", "read sessions from this test-data directory instead of this machine's Claude Code and Codex stores")
	_ = f.MarkHidden("from-test-data")
}

// importCandidate is one native session, its classification and, after a
// run, what happened to it.
type importCandidate struct {
	Session    nativeimport.Session
	State      importState
	Reason     string
	Covered    string
	Name       string
	SessionID  string
	Summarizer nativeimport.Agent
	Selected   bool
	// IncludedAborted marks a session the coworker aborted, uploaded only
	// because --include-aborted named it.
	IncludedAborted bool
	// Removed marks a session whose recording was removed on purpose, uploaded
	// only when --session or the picker names it.
	Removed bool
	Outcome string
	Detail  string
	Retry   string
	URL     string
	meta    *lfs.SessionMeta
	// Filled only by an actual content preview, then carried across the final
	// replan. The immutable pointer is safe for concurrent visible-row reads.
	reviewedSnapshot atomic.Pointer[importSourceSnapshot]
}

// importIgnored counts native sessions that are not this repo's history.
type importIgnored struct {
	OtherFolders    int `json:"other_folders"`
	OxRuns          int `json:"ox_runs"`
	SubagentThreads int `json:"subagent_threads"`
	InternalThreads int `json:"codex_internal_threads"`
	Unreadable      int `json:"unreadable"`
}

type importOptions struct {
	agent nativeimport.Agent
	since time.Time
	// modifiedSince skips files last written before it, unread.
	modifiedSince time.Time
	// skipElsewhere skips a file that starts in another project, unread.
	skipElsewhere bool
	sessions      []string
	summarizer    nativeimport.Agent
	parallel      int
	dryRun        bool
	yes           bool
	jsonOut       bool
	agentCtx      bool
	testData      string // absolute; stands in for this machine's native stores when set
	browse        bool
	preview       bool
	// includeAborted lets the sessions named with --session through although
	// the coworker aborted their recording. Never set by default or by --yes.
	includeAborted bool
	reviewed       map[string]importSourceSnapshot // pins the content reviewed before confirmation
}

type importDestination struct {
	Team       string `json:"team,omitempty"`
	RepoID     string `json:"repo_id"`
	Visibility string `json:"visibility"`
	Ledger     string `json:"ledger"`
	readOnly   bool
	verified   bool
}

// Preflight refusal codes. Each stops the run before any LLM call or write.
const (
	importErrNotInitialized    = "not_initialized"
	importErrNotLoggedIn       = "not_logged_in"
	importErrNoLedger          = "no_ledger"
	importErrRecordingDisabled = "recording_disabled"
	importErrReadOnly          = "read_only"
	importErrRedactionRules    = "redaction_rules_invalid"
	importErrUnverified        = "destination_unverified"
	importErrInProgress        = "import_in_progress"
	importErrLedgerWedged      = "ledger_wedged"
	importErrLedgerUnreadable  = "ledger_unreadable"
	// the record of aborted sessions exists but cannot be read; ox doctor repairs it
	importErrAbortRecordUnreadable = "abort_record_unreadable"
	importErrNativeUnreadable      = "native_store_unreadable"
	importErrBadFlag               = "invalid_flag"
)

type importFailure struct {
	Code     string
	Message  string
	Guidance string
}

func (f importFailure) Error() string { return f.Code + ": " + f.Message }

// kind files a refusal for usage telemetry.
func (f importFailure) kind() errkind.Kind {
	switch f.Code {
	case importErrNotInitialized, importErrNoLedger:
		return errkind.NotInitialized
	case importErrNotLoggedIn:
		return errkind.NotLoggedIn
	case importErrReadOnly:
		return errkind.Auth
	case importErrBadFlag, importErrRecordingDisabled, importErrRedactionRules, importErrInProgress:
		return errkind.Usage
	default: // destination unverified, Ledger wedged or unreadable, abort record or native store unreadable
		return errkind.Other
	}
}

const (
	importAgentGuidance = "This is a preview; nothing was uploaded. Show the coworker the destination, " +
		"its visibility, and the sessions listed as ready, and ask whether to upload them. " +
		"Rerun with --yes only after they confirm. Never add --yes on your own."
	importNothingGuidance = "Nothing to upload. Tell the coworker why each session was skipped; " +
		"a session in progress can be imported once it finishes."
	// importAbortedGuidance is added only when the preview lists an aborted session.
	importAbortedGuidance = " A session listed as aborted is one the coworker discarded by aborting its recording or removing it from the Ledger: " +
		"never offer it for upload, and never add --include-aborted on your own."
	// importRemovedGuidance is added only when the preview holds back a removed session.
	importRemovedGuidance = " A ready session whose recording was removed is left out on purpose: " +
		"never offer it for upload, and name it with --session only when the coworker asks for that session."
)

// runSessionImport validates the Cobra invocation and delegates the import flow.
func runSessionImport(cmd *cobra.Command, _ []string) error {
	opts, failure := parseImportOptions(cmd)
	out := cmd.OutOrStdout()
	if failure != nil {
		return renderImportFailure(out, opts.jsonOut, *failure)
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	env, dest, failure := importPreflight(ctx, opts)
	if failure != nil {
		return renderImportFailure(out, opts.jsonOut, *failure)
	}
	env.deps = productionImportDeps(ctx, env)
	env.progress = cmd.ErrOrStderr()
	if opts.testData != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "Reading sessions from test data in "+opts.testData)
	}
	return runSessionImportFlow(ctx, out, opts, env, dest)
}

// importInvocationEnvironment excludes installed project integrations from runtime
// detection: a coworker's terminal can contain .codex/ without running Codex.
// The agentx registry still recognizes runtime markers and explicit AGENT_ENV.
type importInvocationEnvironment struct {
	agentx.Environment
}

func (importInvocationEnvironment) IsDir(string) bool { return false }

// importAgentContext detects an AI coworker from runtime evidence. Installed
// project integration directories do not imply an AI invocation.
func importAgentContext(ctx context.Context, env agentx.Environment) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	agent, _ := agentx.NewDetectorWithEnv(importInvocationEnvironment{env}).Detect(ctx)
	return agent != nil
}

// parseImportOptions validates limits before discovery or any summarizer can run.
func parseImportOptions(cmd *cobra.Command) (importOptions, *importFailure) {
	var o importOptions
	o.jsonOut, _ = cmd.Root().PersistentFlags().GetBool("json")
	jsonSet := cmd.Root().PersistentFlags().Changed("json")
	o.agentCtx = importAgentContext(cmd.Context(), agentx.NewSystemEnvironment())
	if o.agentCtx && !jsonSet {
		o.jsonOut = true
	}
	o.yes = cli.AssumeYes()
	o.dryRun, _ = cmd.Flags().GetBool("dry-run")
	o.browse, _ = cmd.Flags().GetBool("browse")
	o.preview, _ = cmd.Flags().GetBool("preview")
	o.includeAborted, _ = cmd.Flags().GetBool("include-aborted")
	o.sessions, _ = cmd.Flags().GetStringSlice("session")
	o.parallel, _ = cmd.Flags().GetInt("parallel")
	bad := func(msg string) (importOptions, *importFailure) {
		return o, &importFailure{Code: importErrBadFlag, Message: msg}
	}
	if o.browse && (o.jsonOut || o.yes || o.preview || o.agentCtx) {
		return bad("--browse requires human text review; do not combine it with --json, --yes or --preview")
	}
	if o.preview && (len(o.sessions) != 1 || o.yes) {
		return bad("--preview requires exactly one --session and cannot be combined with --yes")
	}
	if o.parallel < 1 {
		return bad("--parallel must be at least 1")
	}
	if o.includeAborted && len(o.sessions) == 0 {
		return bad("--include-aborted requires --session naming each aborted session to upload")
	}
	if dir, _ := cmd.Flags().GetString("from-test-data"); dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return bad(fmt.Sprintf("--from-test-data %q: %v", dir, err))
		}
		o.testData = abs
	}
	agent, _ := cmd.Flags().GetString("agent")
	var ok bool
	if o.agent, ok = parseImportAgent(agent); !ok {
		return bad("--agent must be claude, codex, or antigravity")
	}
	summarizer, _ := cmd.Flags().GetString("summarizer")
	if o.summarizer, ok = parseImportSummarizer(summarizer); !ok {
		return bad("--summarizer must be claude or codex")
	}
	if since, _ := cmd.Flags().GetString("since"); since != "" {
		t, err := parseImportSince(since, time.Now())
		if err != nil {
			return bad(err.Error())
		}
		o.since = t
	}
	for _, id := range o.sessions {
		if len(id) < 8 {
			return bad(fmt.Sprintf("--session %q: use at least 8 characters of the session ID", id))
		}
	}
	return o, nil
}

func parseImportAgent(value string) (nativeimport.Agent, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return "", true
	case "claude", "claude-code":
		return nativeimport.AgentClaude, true
	case "codex":
		return nativeimport.AgentCodex, true
	case "antigravity", "agy", "antigravity-cli":
		return nativeimport.AgentAntigravity, true
	}
	return "", false
}

func parseImportSummarizer(value string) (nativeimport.Agent, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return "", true
	case "claude", "claude-code":
		return nativeimport.AgentClaude, true
	case "codex":
		return nativeimport.AgentCodex, true
	}
	return "", false
}

// parseImportSince accepts a window (7d, 48h, 90m) or a date (2006-01-02).
func parseImportSince(value string, now time.Time) (time.Time, error) {
	if t, err := time.ParseInLocation("2006-01-02", value, time.Local); err == nil {
		return t, nil
	}
	if strings.HasSuffix(value, "d") {
		if days, err := strconv.Atoi(strings.TrimSuffix(value, "d")); err == nil && days > 0 {
			return now.Add(-time.Duration(days) * 24 * time.Hour), nil
		}
	}
	if d, err := time.ParseDuration(value); err == nil && d > 0 {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("--since %q: use a window like 7d or 48h, or a date like 2026-09-01", value)
}

// importPreflight refuses, with a named code, anything that would make the run
// unsafe or pointless, before any session is read or summarized.
func importPreflight(ctx context.Context, opts importOptions) (*importEnv, importDestination, *importFailure) {
	var dest importDestination
	fail := func(code, msg, guidance string) (*importEnv, importDestination, *importFailure) {
		return nil, dest, &importFailure{Code: code, Message: msg, Guidance: guidance}
	}
	root, err := requireProjectRoot()
	if err != nil || !config.IsInitialized(root) {
		return fail(importErrNotInitialized, "this directory is not in a SageOx project", "Run ox init in the repo first.")
	}
	pctx, err := config.LoadProjectContext(root)
	if err != nil || pctx == nil || pctx.RepoID() == "" {
		return fail(importErrNoLedger, "this repo has no SageOx repo ID", "Run ox init, then ox sync.")
	}
	repoID, ep := pctx.RepoID(), pctx.Endpoint()
	ledgerPath := importLedgerPath(root)
	if ledgerPath == "" {
		return fail(importErrNoLedger, "the Ledger is not cloned on this machine", "Run ox sync, then retry.")
	}
	dest = importDestination{RepoID: repoID, Ledger: ledgerPath, Visibility: "unknown"}
	if cfg, err := config.LoadProjectConfig(root); err == nil && cfg != nil {
		dest.Team = cfg.TeamName
	}
	if ok, _ := auth.IsAuthCredentialValidForEndpoint(ep); !ok {
		return fail(importErrNotLoggedIn, "you are not logged in to SageOx", "Run ox login, then retry.")
	}
	if !config.ResolveSessionRecording(root).ShouldRecord() {
		return fail(importErrRecordingDisabled, "session recording is disabled for this repo",
			"Importing would upload sessions you chose not to record. Enable recording with ox config set session_recording auto.")
	}
	if err := session.ValidateRedactPolicy(root); err != nil {
		return fail(importErrRedactionRules, err.Error(), "Fix the listed REDACT.md problems (see ox session redaction policy), then retry.")
	}
	fetchImportDestination(ep, repoID, &dest)
	if !opts.dryRun && !opts.preview {
		if !dest.verified {
			return fail(importErrUnverified, "could not confirm the destination Ledger with SageOx",
				"Check your connection and ox status, then retry. A preview still works with --dry-run.")
		}
		if dest.readOnly {
			return fail(importErrReadOnly, "you have read-only access to this repo's Ledger", "Ask a team admin for member access.")
		}
	}
	env := &importEnv{
		projectRoot: root,
		ledgerPath:  ledgerPath,
		repoID:      repoID,
		endpoint:    ep,
		username:    identity.AttributionDisplayName(ep, config.GetDisplayName()),
		stagingRoot: importStagingRoot(ledgerPath),
		summarizer:  opts.summarizer,
		logger:      slog.Default(),
	}
	return env, dest, nil
}

// importStagingRoot is where sessions are assembled before the commit: the
// Ledger's gitignored cache, never sessions/, so a failed session leaves
// nothing a later git add could pick up.
func importStagingRoot(ledgerPath string) string {
	return filepath.Join(ledgerPath, ".sageox", "cache", "session-import", "staging")
}

// importLedgerPath is this project's configured Ledger, and only if it is a
// git repository: never a path derived from the working directory.
func importLedgerPath(root string) string {
	path := configuredLedgerPath(root)
	if path == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		return ""
	}
	return path
}

func fetchImportDestination(ep, repoID string, dest *importDestination) {
	token, err := auth.GetTokenForEndpoint(ep)
	if err != nil || token == nil {
		return
	}
	detail, err := api.NewRepoClientWithEndpoint(ep).WithAuthToken(token.AccessToken).GetRepoDetail(repoID)
	if err != nil || detail == nil {
		return
	}
	dest.verified = true
	dest.readOnly = detail.IsReadOnly()
	if detail.Visibility != "" {
		dest.Visibility = detail.Visibility
	}
}

// productionImportDeps wires real services and shares one runner per vendor
// across preparation workers. The mutex protects lazy runner initialization.
func productionImportDeps(ctx context.Context, env *importEnv) importDeps {
	runners := map[nativeimport.Agent]agentwork.Runner{}
	var runnersMu sync.Mutex
	projectCfg, _ := config.LoadProjectConfig(env.projectRoot)
	return importDeps{
		readNative: readNativeWithAdapter,
		runner: func(agent nativeimport.Agent) agentwork.Runner {
			runnersMu.Lock()
			defer runnersMu.Unlock()
			if runners[agent] == nil {
				runners[agent] = agentwork.NewRunner(string(agent), env.logger)
			}
			return runners[agent]
		},
		lfsClient: func() (*lfs.Client, error) {
			return lfs.NewClientFromLedgerContext(ctx, env.ledgerPath, env.endpoint)
		},
		push: pushLedger,
		notify: func(meta *lfs.SessionMeta, name string) {
			_, _ = notifySessionUploaded(env.projectRoot, meta, name)
		},
		now: time.Now,
		urlFor: func(sessionID string) string {
			if projectCfg == nil {
				return ""
			}
			return buildConversationURL(projectCfg, sessionID)
		},
		usable: func(agent nativeimport.Agent) bool {
			u := agentwork.CheckAgentUsability(string(agent))
			return u.Installed && u.Authenticated
		},
		syncLedger:  requestLedgerSync,
		interactive: cli.IsInteractive,
		confirm: func(prompt string) (bool, error) {
			return cli.ConfirmYesNoRequired(prompt, false, false)
		},
		review: func(ctx context.Context, dest importDestination, cands []*importCandidate, load importPreviewLoader, browse bool) (importReviewResult, error) {
			if browse {
				return runImportBrowser(ctx, dest, cands, load)
			}
			return runImportTerminal(ctx, dest, cands, load)
		},
	}
}

// runSessionImportFlow is everything after preflight: discovery, classification, the
// preview and, once confirmed, the uploads.
func runSessionImportFlow(ctx context.Context, out io.Writer, opts importOptions, env *importEnv, dest importDestination) error {
	if opts.preview || opts.browse || (importMayUpload(opts, env.deps.interactive()) && !opts.yes && env.deps.review != nil) {
		cands, ignored, failure := planImport(ctx, opts, env)
		if failure != nil {
			return renderImportFailure(out, opts.jsonOut, *failure)
		}
		load := newImportPreviewLoader(env, cands)
		if opts.preview {
			for _, c := range cands {
				if strings.HasPrefix(strings.ToLower(c.Session.NativeID), strings.ToLower(opts.sessions[0])) {
					p, err := load(ctx, c.Session.NativeID)
					if err != nil {
						return renderImportFailure(out, opts.jsonOut, importFailure{Code: importErrNativeUnreadable, Message: err.Error()})
					}
					return renderImportContent(out, opts, dest, c, p)
				}
			}
			return renderImportFailure(out, opts.jsonOut, importFailure{Code: importErrBadFlag, Message: "session not found"})
		}
		if len(cands) == 0 || env.deps.review == nil || (opts.browse && !env.deps.interactive()) {
			return renderImportPreview(out, opts, dest, cands, ignored, true)
		}
		result, err := env.deps.review(ctx, dest, cands, load, opts.browse)
		if err != nil {
			return err
		}
		if result.Canceled || len(result.IDs) == 0 {
			fmt.Fprintln(out, "Nothing was uploaded.")
			return nil
		}
		opts.reviewed, err = validateImportReview(ctx, cands, result)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return renderImportFailure(out, opts.jsonOut, importFailure{Code: importErrNativeUnreadable, Message: err.Error(), Guidance: "Rerun the review before importing."})
		}
		opts.sessions = result.IDs // full IDs, including an explicitly narrowed selection
		for _, c := range cands {
			_, c.Selected = opts.reviewed[c.Session.NativeID]
		}
		if !importMayUpload(opts, env.deps.interactive()) {
			return renderImportPreview(out, opts, dest, cands, ignored, true)
		}
		if err := renderImportPreview(out, opts, dest, cands, ignored, false); err != nil {
			return err
		}
		prompt := importUploadPrompt(selectedCandidates(cands), dest)
		confirmed, err := env.deps.confirm(prompt)
		if err != nil {
			return err
		}
		if !confirmed {
			fmt.Fprintln(out, "Nothing was uploaded.")
			return nil
		}
		opts.yes = true // the final terminal confirmation authorized these exact IDs
	}
	if !importMayUpload(opts, env.deps.interactive()) {
		cands, ignored, failure := planImport(ctx, opts, env)
		if failure != nil {
			return renderImportFailure(out, opts.jsonOut, *failure)
		}
		return renderImportPreview(out, opts, dest, cands, ignored, true)
	}
	var runErr error
	ran := false
	lockTarget := filepath.Join(env.ledgerPath, ".sageox", "cache", "session-import")
	if err := os.MkdirAll(lockTarget, 0o700); err != nil {
		return err
	}
	lockErr := fileutil.WithFileLockTimeout(ctx, lockTarget, time.Second, func() error {
		ran = true
		runErr = runLockedImport(ctx, out, opts, env, dest)
		return nil
	})
	if !ran {
		msg := "another import is running against this Ledger"
		if lockErr != nil && !errors.Is(lockErr, context.DeadlineExceeded) && !strings.Contains(lockErr.Error(), "timeout") {
			msg = "could not take the import lock: " + lockErr.Error()
		}
		return renderImportFailure(out, opts.jsonOut, importFailure{
			Code: importErrInProgress, Message: msg, Guidance: "Wait for it to finish, then rerun.",
		})
	}
	return runErr
}

// importMayUpload decides whether a run goes past the preview. --yes is the
// confirmation; without it only a coworker at a terminal, reading text, is
// asked. An AI coworker or a JSON reader gets the preview and must rerun.
func importMayUpload(opts importOptions, interactive bool) bool {
	if opts.dryRun || opts.preview {
		return false
	}
	return opts.yes || (interactive && !opts.agentCtx && !opts.jsonOut)
}

// runLockedImport prepares sessions concurrently while one committer owns the
// Ledger, progress output and pushes. Cancellation drains staging and pushes
// already committed sessions using a bounded context that remains live.
func runLockedImport(ctx context.Context, out io.Writer, opts importOptions, env *importEnv, dest importDestination) error {
	if failure := checkImportLedgerHealth(ctx, env); failure != nil {
		return renderImportFailure(out, opts.jsonOut, *failure)
	}
	if err := os.RemoveAll(env.stagingRoot); err != nil {
		return err
	}
	if err := os.MkdirAll(env.stagingRoot, 0o700); err != nil {
		return err
	}
	cands, ignored, failure := planImport(ctx, opts, env)
	if failure != nil {
		return renderImportFailure(out, opts.jsonOut, *failure)
	}
	selected := selectedCandidates(cands)
	for _, c := range selected {
		if snapshot, reviewed := opts.reviewed[c.Session.NativeID]; reviewed {
			if !snapshotMatches(ctx, c.Session.Path, snapshot) {
				if err := ctx.Err(); err != nil {
					return err
				}
				return renderImportFailure(out, opts.jsonOut, importFailure{Code: importErrNativeUnreadable, Message: errImportSourceChanged.Error(), Guidance: "Rerun the review before importing."})
			}
			c.reviewedSnapshot.Store(&snapshot)
		}
	}
	if len(selected) == 0 {
		if opts.jsonOut {
			return renderImportResult(out, opts, dest, cands, ignored)
		}
		return renderImportPreview(out, opts, dest, cands, ignored, true)
	}
	if !opts.yes {
		if err := renderImportPreview(out, opts, dest, cands, ignored, false); err != nil {
			return err
		}
		prompt := importUploadPrompt(selected, dest)
		confirmed, err := env.deps.confirm(prompt)
		if err != nil || !confirmed {
			fmt.Fprintln(out, "Nothing was uploaded.")
			return nil
		}
	}
	client, err := env.deps.lfsClient()
	if err != nil {
		return renderImportFailure(out, opts.jsonOut, importFailure{
			Code: importErrNotLoggedIn, Message: "no Ledger credentials on this machine: " + err.Error(), Guidance: "Run ox login, then retry.",
		})
	}
	env.lfs = client

	batch := env.pushBatch
	if batch <= 0 {
		batch = importPushBatch
	}
	// From here an interrupt finishes cleanly: the session being summarized
	// stops in every worker, no new one starts, and committed work is pushed.
	progress := io.Discard
	if !opts.jsonOut {
		progress = out
	} else if env.progress != nil {
		progress = env.progress
	}
	var pending []*importCandidate // committed, not yet pushed
	var pushErr error
	sinceFlush := 0
	// sessionFailure is the first session that failed, filed for usage telemetry
	// under its stage and its cause's kind.
	var sessionFailure error
	fail := func(stage string, err error) {
		if sessionFailure == nil {
			sessionFailure = stageError(stage, err)
		}
	}
	flush := func() {
		sinceFlush = 0
		if len(pending) == 0 {
			return
		}
		pushCtx := ctx
		if ctx.Err() != nil {
			var cancel context.CancelFunc
			pushCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), importInterruptedPushTimeout)
			defer cancel()
		}
		if pushErr = env.deps.push(pushCtx, env.ledgerPath); pushErr != nil {
			return // they stay pending: the next push carries their commits too
		}
		for _, c := range pending {
			c.Outcome, c.URL = "uploaded", env.deps.urlFor(c.SessionID)
			env.deps.notify(c.meta, c.Name)
		}
		pending = nil
	}
	interrupted := false
	noteInterrupt := func() {
		if ctx.Err() != nil && !interrupted {
			interrupted = true
			fmt.Fprintln(progress, "Interrupted: publishing the sessions already done. Press Ctrl-C again to quit now.")
			fail("import interrupted", ctx.Err())
		}
	}
	// This goroutine alone owns progress, outcomes, Ledger writes and pushes.
	// Workers only prepare artifacts, and wait for their publication before
	// taking another job, bounding staging and preserving --parallel 1.
	for result := range prepareImportPool(ctx, env, selected, opts.parallel) {
		noteInterrupt()
		c := selected[result.index]
		if result.started {
			fmt.Fprintf(progress, "[%d/%d] summarizing %s %s…\n", result.index+1, len(selected), c.Session.Agent, nativeShortID(c.Session.NativeID))
			continue
		}
		skip, err := result.skip, result.err
		if result.prepared != nil {
			skip, err = publishPreparedImport(ctx, env, c, result.prepared)
			result.prepared.cleanup()
		}
		switch {
		case err != nil:
			c.Outcome, c.Detail = "failed", strings.TrimPrefix(err.Error(), errImportHeld.Error()+": ")
			if ctx.Err() != nil {
				c.Detail = "interrupted"
				err = ctx.Err() // heldf flattens the cause; the interrupt is the reason
			}
			fail("session publish failed", err)
			c.Retry = importRetryCommand(opts, c)
		case skip != "":
			c.Outcome, c.Detail = "skipped", skip
		default:
			c.Outcome = "committed"
			pending = append(pending, c)
			sinceFlush++
		}
		fmt.Fprintf(progress, "[%d/%d] %s %s ", result.index+1, len(selected), c.Session.Agent, nativeShortID(c.Session.NativeID))
		printImportLine(progress, c)
		if sinceFlush >= batch {
			flush()
		}
		close(result.done)
	}
	noteInterrupt()
	for _, c := range selected {
		if c.Outcome == "" {
			c.Outcome, c.Detail, c.Retry = "failed", "not started: the import was interrupted", importRetryCommand(opts, c)
		}
	}
	if sinceFlush > 0 || (ctx.Err() != nil && len(pending) > 0) {
		flush()
	}
	for _, c := range pending { // the last push failed
		fail("session push failed", pushErr)
		c.Outcome, c.Detail = "committed", "committed locally but not pushed ("+pushErr.Error()+"); rerun the same `ox session import` command with `--yes` to push it"
	}
	if err := renderImportResult(out, opts, dest, cands, ignored); err != nil {
		return err
	}
	if sessionFailure != nil {
		return cli.Silent(sessionFailure)
	}
	return nil
}

// checkImportLedgerHealth refuses a clone in any state #1105 describes, and
// pushes commits an earlier run left behind before adding new ones.
func checkImportLedgerHealth(ctx context.Context, env *importEnv) *importFailure {
	wedged := func(msg string) *importFailure {
		return &importFailure{Code: importErrLedgerWedged, Message: msg, Guidance: "Run ox doctor to repair the Ledger, then retry."}
	}
	if gitutil.IsRebaseInProgress(env.ledgerPath) {
		return wedged("the Ledger has a rebase in progress")
	}
	if err := gitutil.IsSafeForGitOps(env.ledgerPath); err != nil {
		return wedged("the Ledger is not safe to write: " + err.Error())
	}
	if unmerged, err := gitutil.HasUnmergedEntries(ctx, env.ledgerPath); err != nil || unmerged {
		return wedged("the Ledger has unmerged paths")
	}
	if out, err := gitutil.RunGit(ctx, env.ledgerPath, "rev-list", "--count", "@{upstream}..HEAD"); err == nil {
		if n, _ := strconv.Atoi(strings.TrimSpace(out)); n > 0 {
			if err := env.deps.push(ctx, env.ledgerPath); err != nil {
				return wedged(fmt.Sprintf("%d earlier Ledger commit%s could not be pushed: %v", n, plural(n), err))
			}
		}
	}
	return nil
}

// ledgerReadFailure formats a failure reading the Ledger during import
// planning. A partial clone whose remote cannot be reached needs connectivity
// or sign-in, not ox doctor.
func ledgerReadFailure(err error) *importFailure {
	if errors.Is(err, errLedgerHistoryFetch) {
		return &importFailure{
			Code:     importErrLedgerUnreadable,
			Message:  "could not fetch Ledger history from the remote",
			Guidance: "Check your connection and sign-in, then retry.",
		}
	}
	return &importFailure{
		Code:     importErrLedgerUnreadable,
		Message:  err.Error(),
		Guidance: "Run ox doctor, then retry.",
	}
}

// planImport discovers native sessions, keeps this repo's, and classifies
// each one against the Ledger index and this machine's verdicts.
func planImport(ctx context.Context, opts importOptions, env *importEnv) ([]*importCandidate, importIgnored, *importFailure) {
	var ignored importIgnored
	scope, err := nativeimport.NewScope(env.projectRoot)
	if err != nil {
		return nil, ignored, &importFailure{Code: importErrNotInitialized, Message: "cannot resolve this repository: " + err.Error()}
	}
	env.deps.syncLedger()
	idx, err := buildImportIndex(ctx, env.projectRoot, env.ledgerPath, env.repoID)
	if err != nil {
		return nil, ignored, ledgerReadFailure(err)
	}
	if idx.aborted, err = loadAbortRecords(env.ledgerPath, getRepoIDOrDefault(env.projectRoot)); err != nil {
		return nil, ignored, &importFailure{Code: importErrAbortRecordUnreadable, Message: err.Error(),
			Guidance: "It lists sessions a coworker aborted on this machine. Run ox doctor to repair it; the repair keeps every session it names. " +
				"Never delete the file to proceed: that offers those sessions for upload again."}
	}
	discards, err := ledgerDiscards(ctx, env.ledgerPath)
	if err != nil {
		return nil, ignored, ledgerReadFailure(err)
	}
	idx.aborted.merge(discards)
	sessions, err := discoverImportSessions(ctx, opts, scope, idx.workspaces, &ignored)
	if err != nil {
		return nil, ignored, &importFailure{Code: importErrNativeUnreadable, Message: err.Error()}
	}
	env.verdicts = loadImportVerdicts(env.ledgerPath)
	removed := removedSessions(env.ledgerPath, getRepoIDOrDefault(env.projectRoot))
	now := env.deps.now()
	usable := map[nativeimport.Agent]bool{}
	isUsable := func(a nativeimport.Agent) bool {
		if _, seen := usable[a]; !seen {
			usable[a] = env.deps.usable(a)
		}
		return usable[a]
	}
	summarizerFor := func(s nativeimport.Session) nativeimport.Agent {
		if env.summarizer != "" {
			return env.summarizer
		}
		if s.Agent == nativeimport.AgentAntigravity {
			for _, candidate := range []nativeimport.Agent{nativeimport.AgentClaude, nativeimport.AgentCodex} {
				if isUsable(candidate) {
					return candidate
				}
			}
			return nativeimport.AgentClaude
		}
		return s.Agent
	}
	var cands []*importCandidate
	for _, group := range sessions {
		s := group.session
		c := &importCandidate{Session: s, Summarizer: summarizerFor(s)}
		c.Name = nativeimport.Name(s.Agent, s.NativeID, s.StartedAt)
		c.SessionID = nativeimport.SessionID(env.repoID, c.Name)
		switch {
		case group.problem != "":
			c.State, c.Reason = stateIneligible, group.problem
		default:
			c.State, c.Covered = idx.classify(s, now)
			if a, ok := idx.abortedMatch(s); ok && a.Deleted && c.State == stateAborted {
				// the coworker's own delete holds it back without refusing it
				c.State, c.Covered, c.Removed = stateReady, "", true
			}
			if c.State == stateAborted && opts.includeAborted && importNamesSession(opts.sessions, s.NativeID) {
				c.State, c.Reason, c.Covered, c.IncludedAborted = stateReady, c.Covered+"; included by --include-aborted", "", true
			}
			switch c.State {
			case stateInProgress, stateAborted:
				c.Reason, c.Covered = c.Covered, ""
			case stateAlreadyImported, stateRecordedLive:
				c.Reason = idx.coverageNote(s, c.State)
			case stateReady:
				if v, ok := env.verdicts.lookup(s); ok {
					c.State, c.Reason = stateNotShared, v.Verdict
					if v.Reason != "" {
						c.Reason += ": " + v.Reason
					}
				} else if c.Removed || removedSince(removed, s) {
					c.Removed, c.Reason = true, "its recording was removed; --session uploads it"
				}
			}
		}
		if c.State == stateReady {
			if !isUsable(c.Summarizer) {
				c.State = stateNeedsSummarizer
				c.Reason = fmt.Sprintf("the %s CLI is not installed or not logged in; use --summarizer", c.Summarizer)
			}
		}
		cands = append(cands, c)
	}
	if err := applyImportSelection(cands, opts); err != nil {
		return nil, ignored, &importFailure{Code: importErrBadFlag, Message: err.Error()}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].Session.StartedAt.Before(cands[j].Session.StartedAt) })
	return cands, ignored, nil
}

// requestLedgerSync asks the daemon for a fresh pull, bounded and best effort:
// a stale view can only cause a duplicate attempt, which the push converges.
func requestLedgerSync() {
	if !daemon.IsRunning() {
		return
	}
	_ = daemon.NewClientForCurrentRepoWithTimeout(10 * time.Second).RequestSync()
}

type discoveredSession struct {
	session nativeimport.Session
	problem string
}

// importStoreRoots returns where to find the Claude Code projects, Codex home,
// and Antigravity app data directories: this machine's stores, or a test-data
// directory standing in for them. A test-data directory holding none is
// refused, never read as empty.
func importStoreRoots(opts importOptions) (claude, codex func() (string, error), antigravity func() ([]string, error), err error) {
	if opts.testData == "" {
		return nativeimport.ClaudeProjectsDir, nativeimport.CodexHome, nativeimport.AntigravityAppDataDirs, nil
	}
	claudeDir := filepath.Join(opts.testData, "claude", "projects")
	codexDir := filepath.Join(opts.testData, "codex")
	agyDir := filepath.Join(opts.testData, "antigravity")
	if !isImportDir(claudeDir) && !isImportDir(codexDir) && !isImportDir(agyDir) {
		return nil, nil, nil, fmt.Errorf("no test data in %s: expected claude/projects, codex, or antigravity inside it", opts.testData)
	}
	fixed := func(dir string) func() (string, error) {
		return func() (string, error) { return dir, nil }
	}
	fixedSlice := func(dir string) func() ([]string, error) {
		return func() ([]string, error) {
			if !isImportDir(dir) {
				return nil, nil
			}
			return []string{dir}, nil
		}
	}
	return fixed(claudeDir), fixed(codexDir), fixedSlice(agyDir), nil
}

func isImportDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// discoverImportSessions reads every native store and keeps this repo's
// sessions, one per native session: the longest of any duplicate copies.
func discoverImportSessions(ctx context.Context, opts importOptions, scope *nativeimport.Scope, workspaces map[string][]string, ignored *importIgnored) ([]discoveredSession, error) {
	type nativeFile struct {
		agent nativeimport.Agent
		path  string
	}
	var files []nativeFile
	claudeDir, codexDir, agyDirs, err := importStoreRoots(opts)
	if err != nil {
		return nil, err
	}
	if opts.agent == "" || opts.agent == nativeimport.AgentClaude {
		dir, err := claudeDir()
		if err != nil {
			return nil, err
		}
		found, err := nativeimport.DiscoverClaude(dir)
		if err != nil {
			return nil, err
		}
		ignored.SubagentThreads += found.Subagents
		for _, p := range found.Paths {
			files = append(files, nativeFile{nativeimport.AgentClaude, p})
		}
	}
	if opts.agent == "" || opts.agent == nativeimport.AgentCodex {
		home, err := codexDir()
		if err != nil {
			return nil, err
		}
		found, err := nativeimport.DiscoverCodex(home)
		if err != nil {
			return nil, err
		}
		for _, p := range found {
			files = append(files, nativeFile{nativeimport.AgentCodex, p})
		}
	}
	if opts.agent == "" || opts.agent == nativeimport.AgentAntigravity {
		dirs, err := agyDirs()
		if err != nil {
			return nil, err
		}
		found, err := nativeimport.DiscoverAntigravity(dirs)
		if err != nil {
			return nil, err
		}
		ignored.SubagentThreads += found.Subagents
		for _, p := range found.Paths {
			files = append(files, nativeFile{nativeimport.AgentAntigravity, p})
		}
	}
	oxData := paths.DataDir()
	byKey := map[nativeKey]*discoveredSession{}
	var order []nativeKey
	for _, p := range files {
		// Reading a store of recent sessions can take a while; stop when asked to.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var s nativeimport.Session
		var err error
		if !opts.modifiedSince.IsZero() {
			if info, statErr := os.Stat(p.path); statErr != nil || info.ModTime().Before(opts.modifiedSince) {
				continue
			}
		}
		if opts.skipElsewhere {
			// A session ox recorded in a worktree since removed looks elsewhere
			// from its head alone: only its full inspection places it.
			if cwd := nativeimport.FirstCWD(p.path); cwd != "" && scope.Elsewhere(cwd) && len(workspaces[nativeimport.NativeIDFromPath(p.path)]) == 0 {
				continue
			}
		}
		switch p.agent {
		case nativeimport.AgentClaude:
			s, err = nativeimport.InspectClaude(p.path)
		case nativeimport.AgentAntigravity:
			s, err = nativeimport.InspectAntigravity(p.path)
		default:
			s, err = nativeimport.InspectCodex(p.path)
		}
		if err != nil {
			ignored.Unreadable++
			continue
		}
		if s.Internal {
			ignored.InternalThreads++
			continue
		}
		problem := ""
		var membership nativeimport.Membership
		if s.Agent == nativeimport.AgentAntigravity {
			membership = scope.ClassifyStrict(s.CWDs, workspaces[s.NativeID]...)
		} else {
			membership = scope.Classify(s.CWDs, workspaces[s.NativeID]...)
		}
		switch membership {
		case nativeimport.OtherRepo:
			if underDir(s.CWDs, oxData) {
				ignored.OxRuns++
			} else {
				ignored.OtherFolders++
			}
			continue
		case nativeimport.MixedRepos:
			problem = "it also worked in other repositories"
		}
		if problem == "" && !s.HasConversation() {
			problem = "no conversation"
		}
		if problem == "" && !opts.since.IsZero() && s.LastActivity.Before(opts.since) {
			continue // outside --since; not counted as skipped
		}
		key := keyFor(s.Agent, s.NativeID)
		if existing := byKey[key]; existing != nil {
			if s.Size > existing.session.Size {
				existing.session, existing.problem = s, problem
			}
			continue
		}
		byKey[key] = &discoveredSession{session: s, problem: problem}
		order = append(order, key)
	}
	out := make([]discoveredSession, 0, len(order))
	for _, key := range order {
		out = append(out, *byKey[key])
	}
	return out, nil
}

func underDir(dirs []string, root string) bool {
	if root == "" {
		return false
	}
	for _, d := range dirs {
		if d == root || strings.HasPrefix(d, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// applyImportSelection selects every ready session, or exactly the ones named
// with --session. A named session that is not ready keeps its reason and is
// never uploaded.
func applyImportSelection(cands []*importCandidate, opts importOptions) error {
	if len(opts.sessions) == 0 {
		for _, c := range cands {
			c.Selected = c.State == stateReady && !c.Removed
		}
		return nil
	}
	for _, prefix := range opts.sessions {
		prefix = strings.ToLower(prefix)
		var matches []*importCandidate
		for _, c := range cands {
			if strings.HasPrefix(c.Session.NativeID, prefix) {
				matches = append(matches, c)
			}
		}
		switch len(matches) {
		case 0:
			return fmt.Errorf("--session %s matches no session of this repo", prefix)
		case 1:
			matches[0].Selected = matches[0].State == stateReady
		default:
			return fmt.Errorf("--session %s matches %d sessions; use more characters", prefix, len(matches))
		}
	}
	return nil
}

func selectedCandidates(cands []*importCandidate) []*importCandidate {
	var out []*importCandidate
	for _, c := range cands {
		if c.Selected {
			out = append(out, c)
		}
	}
	return out
}

// importUploadCommand uploads exactly the sessions a preview showed as ready:
// their full IDs are pinned, so neither a filter left off the command nor a
// session that became ready since can widen what is uploaded.
func importUploadCommand(opts importOptions, selected []*importCandidate) string {
	ids := make([]string, 0, len(selected))
	for _, c := range selected {
		ids = append(ids, c.Session.NativeID)
	}
	sumFlag := summarizerFlag(opts)
	if sumFlag == "" && len(selected) > 0 {
		// Pin --summarizer into NextCommand only when a cross-provider
		// summarizer is selected AND every selected session uses that same
		// provider. Mixed batches (e.g. Antigravity->claude + Codex->codex)
		// must not receive a batch-wide override that reroutes other sessions.
		hasCross := false
		common := selected[0].Summarizer
		allSame := common != ""
		for _, c := range selected {
			if c.Summarizer != "" && c.Summarizer != c.Session.Agent {
				hasCross = true
			}
			if c.Summarizer != common {
				allSame = false
			}
		}
		if hasCross && allSame {
			sumFlag = " --summarizer " + string(common)
		}
	}
	return "ox session import --yes" + sumFlag + parallelFlag(opts) + testDataFlag(opts) + includeAbortedFlag(selected) + " --session " + strings.Join(ids, ",")
}

// importRetryCommand retries one session by its full ID: two Codex sessions
// started within a minute share their first eight characters.
func importRetryCommand(opts importOptions, c *importCandidate) string {
	return "ox session import --session " + c.Session.NativeID + summarizerFlag(opts) + parallelFlag(opts) + testDataFlag(opts) + includeAbortedFlag([]*importCandidate{c})
}

// includeAbortedFlag carries --include-aborted only into commands that upload
// a session the coworker aborted, so it never widens another command.
func includeAbortedFlag(cands []*importCandidate) string {
	for _, c := range cands {
		if c.IncludedAborted {
			return " --include-aborted"
		}
	}
	return ""
}

// importUploadPrompt asks to upload exactly these sessions, and says how many
// of them the coworker aborted.
func importUploadPrompt(selected []*importCandidate, dest importDestination) string {
	aborted := 0
	for _, c := range selected {
		if c.IncludedAborted {
			aborted++
		}
	}
	what := fmt.Sprintf("%d session%s", len(selected), plural(len(selected)))
	if aborted > 0 {
		what += fmt.Sprintf(", including %d whose recording you aborted,", aborted)
	}
	return fmt.Sprintf("Upload %s to %s (%s)?", what, ledgerLabel(dest), dest.Visibility)
}

// importNamesSession reports whether a --session prefix names this session.
func importNamesSession(prefixes []string, nativeID string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(nativeID, strings.ToLower(prefix)) {
			return true
		}
	}
	return false
}

// parallelFlag preserves the configured worker limit in preview and retry commands.
func parallelFlag(opts importOptions) string {
	if opts.parallel <= 0 {
		return ""
	}
	return fmt.Sprintf(" --parallel %d", opts.parallel)
}

// testDataFlag keeps a printed command reading the same test data; without it
// the command would read this machine's stores and find none of the sessions.
func testDataFlag(opts importOptions) string {
	if opts.testData == "" {
		return ""
	}
	return " --from-test-data " + shellQuote(opts.testData)
}

func summarizerFlag(opts importOptions) string {
	if opts.summarizer == "" {
		return ""
	}
	return " --summarizer " + string(opts.summarizer)
}

func nativeShortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func ledgerLabel(dest importDestination) string {
	if dest.Team != "" {
		return dest.Team + "'s Ledger"
	}
	return "the team's Ledger"
}

func renderImportFailure(w io.Writer, jsonOut bool, f importFailure) error {
	if jsonOut {
		_ = cli.PrintJSONTo(w, map[string]any{"status": "refused", "error": f.Code, "message": f.Message, "guidance": f.Guidance})
		return silentFailure(f.kind(), f.Code, f)
	}
	cli.PrintErrorTo(os.Stderr, f.Message)
	if f.Guidance != "" {
		cli.PrintHintTo(os.Stderr, f.Guidance)
	}
	return silentFailure(f.kind(), f.Code, f)
}

// Session model shown in the preview for each summarizer.
func summarizerModelLabel(agent nativeimport.Agent) string {
	if agent == nativeimport.AgentClaude {
		if m := sessionsummary.DefaultSummaryModel(); m != "" {
			return m
		}
	}
	return "default model"
}

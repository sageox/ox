package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	lipgloss "charm.land/lipgloss/v2"
	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/spf13/cobra"
)

// lipgloss styles for session list
var (
	sessionHeaderStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(cli.ColorPrimary)

	sessionDateStyle = lipgloss.NewStyle().
				Foreground(cli.ColorInfo)

	sessionDurationStyle = lipgloss.NewStyle().
				Foreground(cli.ColorDim)

	sessionTypeStyle = lipgloss.NewStyle().
				Foreground(cli.ColorAccent)

	sessionSummaryStyle = lipgloss.NewStyle().
				Foreground(cli.ColorDim)

	sessionEmptyStyle = lipgloss.NewStyle().
				Foreground(cli.ColorDim).
				Italic(true)

	sessionHydrationStyle = lipgloss.NewStyle().
				Foreground(cli.ColorWarning)
)

var sessionListCmd = &cobra.Command{
	Use:   "list",
	Short: "List sessions",
	Long: `List sessions in the ledger.

Shows date, time, user, and hydration status for each session.
Sessions are sorted by date with newest first.

By default, only shows sessions from the last 7 days for performance.
Use --all to show all sessions regardless of age, or --since/--until to pick
your own window (an explicit window replaces the 7-day default).

Use --repo to list another repo's sessions by filesystem path instead of
the current directory. The path must be the repo root (.sageox/config.json
must exist directly there — subdirectories are not walked up). Local
session data reflects the --repo target, but ledger-merged sessions still
come from the CURRENT directory's configured ledger — this only matters
if the two repos use different team ledgers.

Pass a canonical ` + "`repo_<uuid>`" + ` to --repo instead to read a hosted ledger kept
by 'ox sync --read-only'. That form needs no checkout and no project: it
selects the ledger with SAGEOX_ENDPOINT and XDG_DATA_HOME, and reads it
while holding the same lock the refresh takes, so a concurrent refresh
cannot show a half-written checkout. See docs/specs/ledger-read-sync.md.

Examples:
  ox session list              # show last 10 from past 7 days
  ox session list --limit 20   # show last 20 from past 7 days
  ox session list --since 2d   # sessions from the last 2 days
  ox session list --since 14d --until 7d  # sessions from 14 days ago to 7 days ago
  ox session list --all        # show all sessions (may be slow)
  ox session list --repo /path/to/other/repo  # list a different repo's sessions
  ox session list --repo repo_019ff2f5-2079-7be1-b05e-8caad2772e61 --json  # hosted ledger`,
	Annotations: map[string]string{annotationTimeOrdered: "true"},
	RunE:        runSessionList,
}

func init() {
	sessionCmd.AddCommand(sessionListCmd)
	registerSessionListFlags(sessionListCmd)
}

// registerSessionListFlags binds the list flags in one place so the command
// and its tests share the exact production surface.
func registerSessionListFlags(cmd *cobra.Command) {
	cmd.Flags().Int("limit", 10, "maximum sessions to show (0 for no limit)")
	cmd.Flags().Bool("all", false, "show all sessions regardless of age (may be slow)")
	cmd.Flags().String("since", "", "only sessions started at or after this time: a duration (30m, 2h, 7d, 1w), RFC3339, or YYYY-MM-DD (replaces the 7-day default window)")
	cmd.Flags().String("until", "", "only sessions started before this time (same forms as --since; a bare date includes that whole day)")
	// --window is the spelling agents reach for after seeing a "window" field in
	// other list output; it is --since by another name, hidden so help teaches one.
	cmd.Flags().String("window", "", "alias of --since")
	_ = cmd.Flags().MarkHidden("window")
	cmd.Flags().String("repo", "", "another repo's sessions: a filesystem path (must be the repo root), or a canonical repo_<uuid> to read a hosted ledger (default: current repo)")
}

// sessionListOutput is the JSON output format for session list.
type sessionListOutput struct {
	Sessions        []sessionListEntry `json:"sessions"`
	Total           int                `json:"total"`
	Window          string             `json:"window,omitempty"`
	RepoName        string             `json:"repo_name"`
	RepoID          string             `json:"repo_id"`
	LedgerAvailable bool               `json:"ledger_available"`
	Guidance        string             `json:"guidance,omitempty"`
}

// sessionListEntry is a single session in JSON output.
type sessionListEntry struct {
	Name            string `json:"name"`
	Date            string `json:"date"`
	Time            string `json:"time"`
	User            string `json:"user,omitempty"`
	Status          string `json:"status"`
	Recording       bool   `json:"recording,omitempty"`
	Title           string `json:"title,omitempty"`
	Summary         string `json:"summary,omitempty"`
	EntryCount      int    `json:"entry_count,omitempty"`
	IsSubagent      bool   `json:"is_subagent,omitempty"`
	Origin          string `json:"origin,omitempty"`
	HydrationStatus string `json:"hydration_status,omitempty"`
	StopReason      string `json:"stop_reason,omitempty"`
	HasRawData      bool   `json:"has_raw_data,omitempty"`
	// LocalReason is why the session stays on this machine, when it is held back.
	LocalReason string `json:"local_reason,omitempty"`
}

// sessionListAgentGuidance is the hint returned in JSON output when the caller
// is an agent. Keep terse — it ships to every agent invocation.
const sessionListAgentGuidance = "Pick sessions by title/summary; run 'ox session view <name>' to dig in. If hydration_status='dehydrated', run 'ox session download <name>' first."

// sessionWindow is the --since/--until selection of a session list. An
// explicit window replaces the 7-day default: asking for "until 3 weeks ago"
// must not be silently answered from the last week only.
type sessionWindow struct {
	since, until       time.Time
	sinceRaw, untilRaw string
}

// parseSessionWindow reads --since (or its hidden --window alias, with --since
// winning when both are set) and --until.
func parseSessionWindow(cmd *cobra.Command) (sessionWindow, error) {
	sinceRaw, _ := cmd.Flags().GetString("since")
	if sinceRaw == "" {
		sinceRaw, _ = cmd.Flags().GetString("window")
	}
	untilRaw, _ := cmd.Flags().GetString("until")
	since, until, err := resolveTimeWindow(sinceRaw, untilRaw)
	if err != nil {
		return sessionWindow{}, err
	}
	return sessionWindow{since: since, until: until, sinceRaw: sinceRaw, untilRaw: untilRaw}, nil
}

func (w sessionWindow) explicit() bool {
	return !w.since.IsZero() || !w.until.IsZero()
}

// list reads one store with the narrowest scan that covers the window. The
// store's directory-name filter makes a bounded --since cheap; only a window
// open at the old end (--all, or --until alone) pays for a full scan.
func (w sessionWindow) list(store *session.Store, showAll bool) ([]session.SessionInfo, error) {
	switch {
	case !w.since.IsZero():
		return store.ListSessionsSince(w.since)
	case showAll || !w.until.IsZero():
		return store.ListAllSessions()
	}
	return store.ListSessions()
}

// filter keeps the sessions started inside the window, preserving order.
func (w sessionWindow) filter(sessions []session.SessionInfo) []session.SessionInfo {
	if !w.explicit() {
		return sessions
	}
	kept := make([]session.SessionInfo, 0, len(sessions))
	for _, s := range sessions {
		if inTimeWindow(s.CreatedAt, w.since, w.until) {
			kept = append(kept, s)
		}
	}
	return kept
}

// label is the JSON "window" value: the default 7d, all, or the bounds asked for.
func (w sessionWindow) label(showAll bool) string {
	switch {
	case w.explicit():
		parts := make([]string, 0, 2)
		if w.sinceRaw != "" {
			parts = append(parts, "since="+w.sinceRaw)
		}
		if w.untilRaw != "" {
			parts = append(parts, "until="+w.untilRaw)
		}
		return strings.Join(parts, " ")
	case showAll:
		return "all"
	}
	return "7d"
}

func runSessionList(cmd *cobra.Command, args []string) error {
	// A canonical repo_<uuid> selects a hosted ledger that the caller has no
	// checkout of; a path selects another local project. Nothing a caller would
	// pass as a path can spell a repo ID, so the two never collide.
	if repoID, _ := cmd.Flags().GetString("repo"); hostedLedgerSelected(repoID) {
		return runHostedSessionList(cmd, repoID)
	}
	limit, _ := cmd.Flags().GetInt("limit")
	showAll, _ := cmd.Flags().GetBool("all")
	window, windowErr := parseSessionWindow(cmd)
	if windowErr != nil {
		return windowErr
	}
	repoPath, _ := cmd.Flags().GetString("repo")
	jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json")

	// Agents (AGENT_ENV=claude-code / codex / etc.) consume this output as
	// context. Default to JSON since it carries title, summary, entry_count,
	// hydration_status, and stop_reason — everything needed to decide which
	// session to dig into. Users can still force text with --json=false.
	jsonFlagSet := cmd.Root().PersistentFlags().Changed("json")
	inAgent := agentx.IsAgentContext()
	if inAgent && !jsonFlagSet {
		jsonOutput = true
	}

	if showAll {
		limit = 0
	}

	var store *session.Store
	var projectRoot string
	var err error
	if repoPath != "" {
		// --repo names a specific repo explicitly, so a resolution failure
		// hard-errors here instead of falling into the soft "not in a
		// project" branch below. That branch's output describes the
		// CURRENT directory as empty of sessions, which would misdescribe
		// a failure that is actually about the --repo path.
		store, projectRoot, err = newSessionStoreForRepoPath(repoPath)
		if err != nil {
			return err
		}
	} else {
		store, projectRoot, err = newSessionStore()
		if err != nil {
			if jsonOutput {
				cwd, _ := os.Getwd()
				out := sessionListOutput{
					Sessions:        []sessionListEntry{},
					RepoName:        filepath.Base(cwd),
					RepoID:          "",
					LedgerAvailable: false,
				}
				if inAgent {
					out.Guidance = sessionListAgentGuidance
				}
				return outputJSON(cmd.OutOrStdout(), out)
			}
			cwd, _ := os.Getwd()
			fmt.Println()
			fmt.Println(sessionEmptyStyle.Render(fmt.Sprintf("  Not in a SageOx project (cwd: %s).", cwd)))
			fmt.Println()
			cli.PrintHint("Run from a git directory where SageOx has been initialized, or run 'ox init' to set up.")
			return nil
		}
	}

	repoName := filepath.Base(projectRoot)
	repoID := config.GetRepoID(projectRoot)

	var sessions []session.SessionInfo

	// --all: scan all sessions (may be slow with many sessions)
	// --since/--until: scan only what the window needs
	// default: only scan sessions from last 7 days for performance
	sessions, err = window.list(store, showAll)
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}

	// track which sessions are in the ledger (uploaded)
	uploadedSessions := make(map[string]bool)

	// also scan ledger sessions from team members
	//
	// SCOPE (v1): resolveLedgerPath() resolves via the CALLING process's
	// cwd/git root, not --repo's path. When --repo is set, the local-cache
	// sessions above correctly reflect the --repo target, but these
	// ledger-merged rows still reflect the CURRENT directory's configured
	// ledger. Invisible when both repos share one team ledger (the common
	// case); wrong if they use different ledgers. Resolving the ledger
	// relative to --repo too is a larger change, deferred for now.
	ledgerPath, ledgerErr := resolveLedgerPath()
	// The path exists before the daemon's first clone lands, because recordings
	// cache under it, so those are still listed. Only a checkout is reported as
	// an available Ledger, and only a checkout's sessions count as uploaded.
	ledgerFound := ledgerErr == nil
	ledgerAvailable := ledgerFound && isGitRepo(ledgerPath)
	if ledgerFound {
		ledgerStore, storeErr := session.NewStore(ledgerPath)
		if storeErr == nil {
			ledgerSessions, _ := window.list(ledgerStore, showAll)

			// mark ledger sessions as uploaded using merge key.
			// Drafts are excluded: a meta.json-only placeholder means the
			// session is still recording, not that its turn data landed.
			for _, ls := range ledgerSessions {
				if ls.Draft || !ledgerAvailable {
					continue
				}
				uploadedSessions[sessionMergeKey(ls)] = true
			}

			// merge local sessions with ledger sessions (local wins on duplicates)
			sessions = mergeSessionSources(sessions, ledgerSessions)

			// scan every cache location for in-progress or unuploaded sessions:
			// recordings are written to {ledger}/.sageox/cache/sessions/ before
			// upload, and a held session may sit in any XDG cache (GH #1095)
			for _, cacheSessionsDir := range session.HeldSessionDirs(ledgerPath) {
				cacheStore, cacheErr := session.NewStore(filepath.Dir(cacheSessionsDir))
				if cacheErr != nil {
					continue
				}
				cacheSessions, _ := window.list(cacheStore, showAll)

				// merge cache sessions (lowest priority)
				sessions = mergeSessionSources(sessions, cacheSessions)
			}
		} else {
			slog.Debug("skipping ledger sessions", "err", storeErr)
			ledgerAvailable = false
		}
	} else {
		slog.Debug("ledger not available for session list", "err", ledgerErr)
	}

	// the store scans are coarse (directory-name time); the window is exact
	sessions = window.filter(sessions)

	// handle empty case
	if len(sessions) == 0 {
		if jsonOutput {
			out := sessionListOutput{
				Sessions:        []sessionListEntry{},
				RepoName:        repoName,
				RepoID:          repoID,
				LedgerAvailable: ledgerAvailable,
				Window:          window.label(showAll),
			}
			if inAgent {
				out.Guidance = sessionListAgentGuidance
			}
			return outputJSON(cmd.OutOrStdout(), out)
		}
		fmt.Println()
		repoLabel := fmt.Sprintf("%q", repoName)
		if repoID != "" {
			repoLabel += fmt.Sprintf(" (%s)", repoID)
		}
		fmt.Println(sessionEmptyStyle.Render(fmt.Sprintf("  No sessions found for %s.", repoLabel)))
		fmt.Println()
		if !ledgerAvailable {
			cli.PrintHint("Ledger not available — only local sessions were checked. Run 'ox doctor --fix' to set up ledger sync.")
		} else {
			cli.PrintHint("Start a recording with 'ox session start' to capture your development session.")
		}
		return nil
	}

	// apply limit
	if limit > 0 && len(sessions) > limit {
		sessions = sessions[:limit]
	}

	// Use the same display name as finalized sessions while meta.json is absent.
	listEndpoint := endpoint.GetForProject(projectRoot)
	localUser := identity.AttributionDisplayName(listEndpoint, config.GetDisplayName())

	// JSON output
	if jsonOutput {
		entries := sessionListEntries(sessions, uploadedSessions, localUser)
		out := sessionListOutput{
			Sessions:        entries,
			Total:           len(entries),
			Window:          window.label(showAll),
			RepoName:        repoName,
			RepoID:          repoID,
			LedgerAvailable: ledgerAvailable,
		}
		if inAgent {
			out.Guidance = sessionListAgentGuidance
		}
		return outputJSON(cmd.OutOrStdout(), out)
	}

	// agents consume this output as context — drop decorative chrome that wastes tokens
	terse := agentx.IsAgentContext()

	// print header
	fmt.Println()
	printSessionTableHeader(terse)

	// print each session
	for _, t := range sessions {
		uploaded := uploadedSessions[sessionMergeKey(t)]
		printSessionRow(t, uploaded, localUser)
	}

	fmt.Println()

	if terse {
		return nil
	}

	// summary
	fmt.Printf("%s %d session(s) shown",
		cli.StyleDim.Render("Total:"),
		len(sessions))

	if !showAll && !window.explicit() {
		fmt.Printf(" %s", cli.StyleDim.Render("(last 7 days; use --all for older)"))
	} else if limit > 0 && len(sessions) >= limit {
		fmt.Printf(" %s", cli.StyleDim.Render("(use --limit 0 to show all)"))
	}
	fmt.Println()

	return nil
}

func printSessionTableHeader(terse bool) {
	// column headers
	dateCol := fmt.Sprintf("%-12s", "DATE")
	timeCol := fmt.Sprintf("%-8s", "TIME")
	userCol := fmt.Sprintf("%-16s", "USER")
	turnsCol := fmt.Sprintf("%-8s", "TURNS")
	statusCol := fmt.Sprintf("%-14s", "STATUS")
	nameCol := "SESSION"

	header := sessionHeaderStyle.Render(dateCol + timeCol + userCol + turnsCol + statusCol + nameCol)
	fmt.Println("  " + header)

	if terse {
		return
	}

	// underline
	underline := strings.Repeat("-", 128)
	fmt.Println("  " + cli.StyleDim.Render(underline))
}

func printSessionRow(t session.SessionInfo, uploaded bool, localUser string) {
	// format date
	dateStr := t.CreatedAt.Format("2006-01-02")
	timeStr := t.CreatedAt.Format("15:04")

	// display name: session name if available, else filename
	name := t.SessionName
	if name == "" {
		name = t.Filename
	}

	// subagent indicator
	if t.IsSubagent {
		name = "↳ " + name
	}

	// status via canonical classifier
	sessionStatus := session.ClassifySession(t, uploaded)
	var statusStr string
	var statusStyle string
	switch sessionStatus {
	case session.StatusRecording:
		statusStr = "● recording"
		statusStyle = "recording"
	case session.StatusPaused:
		statusStr = "⏸ paused"
		statusStyle = "local"
	case session.StatusGhost:
		statusStr = "⊘ ghost"
		statusStyle = "ghost"
	case session.StatusOrphan:
		statusStr = "⊘ orphan"
		statusStyle = "orphan"
	case session.StatusUploaded:
		statusStr = "✓ uploaded"
		statusStyle = "uploaded"
	case session.StatusDraft:
		// A placeholder is published, but no turn data has landed. Rendered
		// distinctly from "uploaded" so a live session is never mistaken for
		// a finished one.
		statusStr = "◌ draft"
		statusStyle = "local"
	case session.StatusCanceled:
		statusStr = "✗ canceled"
		statusStyle = "ghost" // dim — discarded
	case session.StatusHeld:
		// Kept on this machine by choice (session_publishing: manual), not
		// stranded: distinct from "local only", which reads as a failure.
		statusStr = "◆ held · local"
		statusStyle = "local"
	default:
		statusStr = "✗ local only"
		statusStyle = "local"
	}

	// turns column
	turnsStr := "-"
	if t.EntryCount > 0 {
		turnsStr = fmt.Sprintf("%d", t.EntryCount)
	}

	// user display: prefer meta.json username, fallback to local user
	userStr := t.Username
	if userStr == "" {
		userStr = localUser
	} else if idx := strings.IndexByte(userStr, '@'); idx > 0 && !strings.ContainsAny(userStr, " \t") {
		// Older metadata can contain an email. The fallback is a display name.
		userStr = userStr[:idx]
	}
	if userStr == "" {
		userStr = "-"
	}
	userStr = truncateCell(userStr, 14)

	// build row
	dateCol := fmt.Sprintf("%-12s", dateStr)
	timeCol := fmt.Sprintf("%-8s", timeStr)
	userCol := fmt.Sprintf("%-16s", userStr)
	turnsCol := fmt.Sprintf("%-8s", turnsStr)
	statusCol := fmt.Sprintf("%-14s", statusStr)

	row := sessionDateStyle.Render(dateCol) +
		sessionDurationStyle.Render(timeCol) +
		sessionSummaryStyle.Render(userCol)

	// dim turns when zero
	if t.EntryCount == 0 {
		row += sessionEmptyStyle.Render(turnsCol)
	} else {
		row += sessionDurationStyle.Render(turnsCol)
	}

	switch statusStyle {
	case "recording":
		row += sessionTypeStyle.Render(statusCol)
	case "ghost":
		row += sessionEmptyStyle.Render(statusCol) // dim italic — useless, auto-cleanable
	case "orphan":
		row += sessionHydrationStyle.Render(statusCol) // warning color — has data, needs recovery
	case "uploaded":
		row += sessionDurationStyle.Render(statusCol)
	default:
		row += sessionHydrationStyle.Render(statusCol)
	}

	row += sessionSummaryStyle.Render(name)

	// adapter-detected terminal stop reasons (rate limit, quota, generic
	// terminal_error) surface here as a trailing annotation so a session
	// list reader can tell at a glance why the agent paused. User-initiated
	// stops (stopped/canceled/recovered) return "" from FormatStopReason
	// and do not add the suffix.
	if !t.Recording {
		if stopLabel := session.FormatStopReason(t); stopLabel != "" {
			row += "  " + sessionHydrationStyle.Render("["+stopLabel+"]")
		}
	}

	fmt.Println("  " + row)

	// a session left on this machine says why, under its row
	if t.LocalReason != "" {
		// the reason can come from a marker a Ledger writer also controls
		fmt.Println("    " + sessionHydrationStyle.Render("stays local: "+oneLine(t.LocalReason)))
	}

	// emit a second line with the session's title (or summary snippet) so agents
	// and humans can tell sessions apart without having to open each one.
	if blurb := sessionBlurb(t); blurb != "" {
		fmt.Println("    " + sessionEmptyStyle.Render(blurb))
	}
}

// sessionBlurb returns a short, single-line description of the session for display
// under the row. Prefers meta.Title, falls back to the first real sentence of
// meta.Summary. Returns empty when neither is useful.
func sessionBlurb(s session.SessionInfo) string {
	const maxLen = 100
	// Title/Summary come verbatim from meta.json written by other coworkers —
	// strip ANSI and control bytes before rendering so a shared ledger can't
	// spoof the terminal.
	//
	// Belt-and-suspenders against the ox-qqka leak: producer-side fixes
	// (session_finalize.go) and the writer guard (lfs.ValidateUserVisible)
	// prevent new leaks, but EXISTING ledgers may still carry validator-
	// error stubs in either meta.title OR meta.summary until ox-l4mj
	// runs. Render nothing rather than the diagnostic in either case.
	if t := sanitizeSessionText(strings.TrimSpace(s.Title)); t != "" && !lfs.IsLeakySummaryString(t) {
		return truncateSingleLine(t, maxLen)
	}
	sum := sanitizeSessionText(strings.TrimSpace(s.Summary))
	if sum == "" || lfs.IsLeakySummaryString(sum) {
		return ""
	}
	// skip markdown structure (headings, bullets, tables, metadata lines) and
	// find the first real prose sentence so the blurb is actually informative.
	for line := range strings.SplitSeq(sum, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || isMarkdownStructure(line) {
			continue
		}
		if i := strings.Index(line, ". "); i > 0 {
			line = line[:i+1]
		}
		return truncateSingleLine(line, maxLen)
	}
	return ""
}

// sanitizedNonLeakySessionText returns the sanitized text unless it
// matches a known leak shape (validator-error sentinel string), in
// which case it returns "". Use this anywhere a value from meta.title
// or meta.summary is going to be displayed or returned to a consumer
// that doesn't already filter — JSON output, agent prompts, blurbs.
//
// This is the renderer-side belt-and-suspenders against the ox-qqka
// leak: producer-side fixes prevent NEW leaks; this prevents existing
// pre-fix ledgers from surfacing the diagnostic until ox-l4mj has run.
func sanitizedNonLeakySessionText(s string) string {
	clean := sanitizeSessionText(strings.TrimSpace(s))
	if clean == "" || lfs.IsLeakySummaryString(clean) {
		return ""
	}
	return clean
}

// sanitizeSessionText strips ANSI CSI/OSC escape sequences and other C0/C1
// control bytes from text originating in a shared ledger's meta.json. Preserves
// tabs and newlines (callers flatten newlines separately when rendering
// single-line).
func sanitizeSessionText(s string) string {
	if s == "" {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == 0x1b && i+1 < len(runes) {
			// consume the introducer byte first so its value is not treated as
			// a sequence terminator (e.g. '[' is itself in the CSI final-byte
			// range @-~, which would otherwise end the CSI on byte one).
			i++
			switch runes[i] {
			case '[': // CSI — params then final byte in 0x40..0x7e
				for i+1 < len(runes) {
					nr := runes[i+1]
					i++
					if nr >= '@' && nr <= '~' {
						break
					}
				}
			case ']': // OSC — payload then BEL or ST (ESC \)
				for i+1 < len(runes) {
					i++
					if runes[i] == 0x07 {
						break
					}
					if runes[i] == 0x1b && i+1 < len(runes) && runes[i+1] == '\\' {
						i++
						break
					}
				}
			default:
				// two-byte escape (e.g. ESC =, ESC 7) — introducer already consumed
			}
			continue
		}
		// drop C0 controls except \t and \n; drop DEL and C1 (0x80-0x9f).
		if r < 0x20 && r != '\t' && r != '\n' {
			continue
		}
		if r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// isMarkdownStructure reports whether a line is markdown syntax rather than
// narrative prose (headings, bullets, tables, blockquotes, code fences, or
// bold metadata like "**Key:** value").
func isMarkdownStructure(line string) bool {
	if line == "" {
		return true
	}
	switch line[0] {
	case '#', '-', '*', '|', '>', '`':
		return true
	}
	return strings.HasPrefix(line, "**")
}

func truncateSingleLine(s string, max int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= max {
		return s
	}
	return s[:max-1] + "…"
}

func formatSessionDuration(d time.Duration) string {
	if d < time.Minute {
		secs := int(d.Seconds())
		if secs <= 0 {
			return "-"
		}
		return fmt.Sprintf("%ds", secs)
	}
	if d < time.Hour {
		mins := int(d.Minutes())
		return fmt.Sprintf("%dm", mins)
	}

	hours := int(d.Hours())
	mins := int(d.Minutes()) % 60
	if mins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh%dm", hours, mins)
}

// sessionMergeKey returns the dedup key for a session.
// Uses SessionName when available, falls back to FilePath or Filename
// to avoid collapsing distinct legacy sessions with empty SessionName.
func sessionMergeKey(s session.SessionInfo) string {
	if s.SessionName != "" {
		return s.SessionName
	}
	if s.FilePath != "" {
		return s.FilePath
	}
	return s.Filename
}

// mergedLocalReason is the reason the merged row of a and b carries. A hold
// names why the session is held, so the held copy's reason wins; otherwise the
// first one there is.
func mergedLocalReason(a, b session.SessionInfo) string {
	if b.Held && b.LocalReason != "" {
		return b.LocalReason
	}
	return firstNonEmpty(a.LocalReason, b.LocalReason)
}

// mergeSessionSources deduplicates sessions by merge key.
// Primary sessions take precedence over additional sessions, except that a
// hold on any copy holds the session by name: the kept row carries it, or a
// published Ledger row would hide a held cache copy as uploaded.
// Returns merged sessions sorted newest-first by CreatedAt.
//
// One exception to primary-wins: a DRAFT placeholder loses to any non-draft
// row for the same session. The ledger's git-tracked sessions/ is merged as
// primary, ahead of the ledger cache where live recordings actually live — so
// without this, a draft published at turn 2 shadows its own live recording and
// every active session renders as finished, with no title and no turn count.
// A draft carries strictly less information than the row it would displace.
func mergeSessionSources(primary, additional []session.SessionInfo) []session.SessionInfo {
	index := make(map[string]int, len(primary))
	result := make([]session.SessionInfo, 0, len(primary)+len(additional))
	for _, s := range primary {
		k := sessionMergeKey(s)
		if at, dup := index[k]; dup {
			result[at].Held = result[at].Held || s.Held
			result[at].LocalReason = mergedLocalReason(result[at], s)
			continue
		}
		index[k] = len(result)
		result = append(result, s)
	}
	for _, s := range additional {
		k := sessionMergeKey(s)
		at, seen := index[k]
		if !seen {
			index[k] = len(result)
			result = append(result, s)
			continue
		}
		held := result[at].Held || s.Held
		reason := mergedLocalReason(result[at], s)
		if result[at].Draft && !s.Draft {
			result[at] = s
		}
		result[at].Held = held
		result[at].LocalReason = reason
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].CreatedAt.After(result[j].CreatedAt)
	})
	return result
}

// sessionListEntries renders the JSON rows for sessions. uploaded reports which
// of them are known to have reached the ledger, and localUser names the author
// for legacy sessions recorded before meta.json carried one.
func sessionListEntries(sessions []session.SessionInfo, uploaded map[string]bool, localUser string) []sessionListEntry {
	entries := make([]sessionListEntry, 0, len(sessions))
	for _, t := range sessions {
		status := string(session.ClassifySession(t, uploaded[sessionMergeKey(t)]))
		user := t.Username
		if user == "" {
			user = localUser
		}
		// legacy sessions leave SessionName empty — fall back to the filename so
		// agents always have a usable identifier for the 'ox session view <name>'
		// follow-up step described in the guidance hint.
		name := t.SessionName
		if name == "" {
			name = t.Filename
		}
		entries = append(entries, sessionListEntry{
			Name:      name,
			Date:      t.CreatedAt.Format("2006-01-02"),
			Time:      t.CreatedAt.Format("15:04"),
			User:      user,
			Status:    status,
			Recording: t.Recording,
			// Filter leaky strings out of JSON output too — agents
			// (claude-code, codex, etc.) consume this as context and
			// would otherwise see "Summary failed content validation:..."
			// as if it were the session's real title. Same invariant the
			// human-readable sessionBlurb enforces.
			Title:           sanitizedNonLeakySessionText(t.Title),
			Summary:         sanitizedNonLeakySessionText(t.Summary),
			EntryCount:      t.EntryCount,
			IsSubagent:      t.IsSubagent,
			Origin:          t.Origin,
			HydrationStatus: string(t.HydrationStatus),
			StopReason:      t.StopReason,
			HasRawData:      t.HasRawData,
			LocalReason:     oneLine(t.LocalReason),
		})
	}
	return entries
}

// runHostedSessionList lists a hosted ledger's sessions under the shared
// checkout lock, for a caller that has no source checkout and selects the
// ledger by its canonical identity instead. See docs/specs/ledger-read-sync.md.
//
// Only the ledger is read. There is no local recording cache to merge, and no
// local identity to attribute an author-less session to — guessing one would
// name whichever account happens to own the hosted process.
func runHostedSessionList(cmd *cobra.Command, repoID string) error {
	limit, _ := cmd.Flags().GetInt("limit")
	showAll, _ := cmd.Flags().GetBool("all")
	if showAll {
		limit = 0
	}
	window, windowErr := parseSessionWindow(cmd)
	if windowErr != nil {
		return windowErr
	}
	jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json")
	inAgent := agentx.IsAgentContext()
	if inAgent && !cmd.Root().PersistentFlags().Changed("json") {
		jsonOutput = true
	}

	var sessions []session.SessionInfo
	if err := withHostedLedger(cmd, repoID, func(path string) error {
		store, err := session.NewStore(path)
		if err == nil {
			sessions, err = window.list(store, showAll)
		}
		if err != nil {
			slog.Debug("hosted session list", "repo_id", repoID, "err", err)
			return hostedReadFailed(cmd, "unavailable", 1)
		}
		return nil
	}); err != nil {
		return err
	}

	sessions = window.filter(sessions)
	if limit > 0 && len(sessions) > limit {
		sessions = sessions[:limit]
	}
	// Everything here came out of the ledger, so every finalized session is by
	// definition uploaded. Drafts are not: a meta.json-only placeholder means
	// the session is still recording, not that its turn data landed.
	uploaded := make(map[string]bool, len(sessions))
	for _, t := range sessions {
		if !t.Draft {
			uploaded[sessionMergeKey(t)] = true
		}
	}

	if jsonOutput {
		entries := sessionListEntries(sessions, uploaded, "")
		out := sessionListOutput{
			Sessions:        entries,
			Total:           len(entries),
			Window:          window.label(showAll),
			RepoName:        repoID,
			RepoID:          repoID,
			LedgerAvailable: true,
		}
		if inAgent {
			out.Guidance = sessionListAgentGuidance
		}
		return outputJSON(cmd.OutOrStdout(), out)
	}

	fmt.Println()
	if len(sessions) == 0 {
		fmt.Println(sessionEmptyStyle.Render(fmt.Sprintf("  No sessions found for %s.", repoID)))
		fmt.Println()
		return nil
	}
	printSessionTableHeader(inAgent)
	for _, t := range sessions {
		printSessionRow(t, uploaded[sessionMergeKey(t)], "")
	}
	fmt.Println()
	return nil
}

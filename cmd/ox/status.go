package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	lipgloss "charm.land/lipgloss/v2"
	"github.com/sageox/ox/internal/agenttask"
	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon"
	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/status"
	"github.com/sageox/ox/internal/tips"
	"github.com/sageox/ox/internal/tui"
	"github.com/sageox/ox/internal/updatenotice"
	"github.com/sageox/ox/internal/version"
	"github.com/spf13/cobra"
)

// type aliases for status JSON types (defined in internal/status)
type statusJSONOutput = status.JSONOutput
type statusAICoworkerJSON = status.AICoworkerJSON
type statusVersionJSON = status.VersionJSON
type statusAuthJSON = status.AuthJSON
type statusConfigJSON = status.ConfigJSON
type statusProjectJSON = status.ProjectJSON
type statusCodeIndexJSON = status.CodeIndexJSON
type statusLedgerJSON = status.LedgerJSON
type statusTeamContextJSON = status.TeamContextJSON
type statusDaemonJSON = status.DaemonJSON

var statusJSONFlag bool
var statusVerboseFlag bool

func init() {
	statusCmd.Flags().BoolVar(&statusJSONFlag, "json", false, "output in JSON format")
	statusCmd.Flags().BoolVarP(&statusVerboseFlag, "verbose", "v", false, "show opaque IDs and full on-disk paths")
}

// status command styles - Tufte-inspired minimal design with brand colors
var (
	// section headers - title case, sage green, bold
	statusHeaderStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(cli.ColorPrimary)

	// content labels - left column, subtle gray, fixed width
	statusLabelStyle = lipgloss.NewStyle().
				Foreground(cli.ColorDim).
				Width(20)

	// default values - clean white
	statusValueStyle = lipgloss.NewStyle()

	// success values - sage green (logged in, yes, initialized)
	statusSuccessStyle = lipgloss.NewStyle().
				Foreground(cli.ColorSuccess)

	// error/negative values - muted red (not logged in, no, not initialized)
	statusErrorStyle = lipgloss.NewStyle().
				Foreground(cli.ColorError)

	// muted values - subtle gray (IDs, paths, technical details)
	statusMutedStyle = lipgloss.NewStyle().
				Foreground(cli.ColorDim)

	// highlighted values - warm gold (user identity, tier, important data)
	statusHighlightStyle = lipgloss.NewStyle().
				Foreground(cli.ColorSecondary)

	// warning values - yellow/amber
	statusWarningStyle = lipgloss.NewStyle().
				Foreground(cli.ColorWarning)

	// visibility values - semantic colors from sageox-mono design tokens
	statusPublicStyle = lipgloss.NewStyle().
				Foreground(cli.ColorPublic)

	statusPrivateStyle = lipgloss.NewStyle().
				Foreground(cli.ColorPrivate)
)

// formatValue applies semantic styling to a value
func formatValue(value string, semantic string) string {
	switch semantic {
	case "success":
		return statusSuccessStyle.Render("✓ " + value)
	case "error":
		return statusErrorStyle.Render("✗ " + value)
	case "warning":
		return statusWarningStyle.Render("⚠ " + value)
	case "highlight":
		return statusHighlightStyle.Render(value)
	case "muted":
		return statusMutedStyle.Render(value)
	default:
		return statusValueStyle.Render(value)
	}
}

// renderVisibility applies semantic color to a visibility value
func renderVisibility(visibility string) string {
	switch strings.ToLower(visibility) {
	case "public":
		return statusPublicStyle.Render(visibility)
	case "private":
		return statusPrivateStyle.Render(visibility)
	default:
		return statusValueStyle.Render(visibility)
	}
}

// renderVisibilityWithAccess renders "private (✓ member)" or "public (read-only)" on one line.
func renderVisibilityWithAccess(visibility, accessLevel string) string {
	s := renderVisibility(visibility)
	if accessLevel == "viewer" {
		s += statusMutedStyle.Render(" (read-only)")
	} else if accessLevel != "" {
		s += statusMutedStyle.Render(fmt.Sprintf(" (✓ %s)", accessLevel))
	}
	return s
}

// teamContextRow reduces one team context to the four cells of the compact
// table: name, visibility, membership, sync state.
//
// It reads the same sources the card renderers do — the API's visibility and
// access level, and the checkout on disk — rather than reformatting their
// output, so the two views can disagree only if the underlying facts do.
func teamContextRow(name, visibility, accessLevel, checkoutPath string, daemonStatus *daemon.StatusData) [4]string {
	if visibility == "" {
		visibility = "private"
	}

	// Membership is split out of the visibility cell so the common case is a
	// single glyph. "private (✓ member)" repeated down a column is the same
	// claim made twice.
	member := "—"
	switch {
	case accessLevel == "viewer":
		member = "read-only"
	case accessLevel != "":
		member = "✓ " + accessLevel
	}

	return [4]string{name, visibility, member, teamContextSyncCell(checkoutPath, daemonStatus)}
}

// cloudTeamContextRow builds a table row for a cloud-listed team. Visibility
// and access level live on the team DETAIL response, not on RepoInfo, and
// default to private/member exactly as the card renderer does — a team the
// detail call did not cover must not render as though it had no membership.
func cloudTeamContextRow(info api.RepoInfo, teamDetail map[string]api.RepoDetailTeamContext, projectEndpoint string, daemonStatus *daemon.StatusData) [4]string {
	visibility, accessLevel := "private", "member"
	if detail, ok := teamDetail[info.StableID()]; ok {
		if detail.Visibility != "" {
			visibility = detail.Visibility
		}
		if detail.AccessLevel != "" {
			accessLevel = detail.AccessLevel
		}
	}
	return teamContextRow(info.Name, visibility, accessLevel,
		paths.TeamContextDir(info.StableID(), projectEndpoint), daemonStatus)
}

// teamContextSyncCell answers "is this team's checkout current?" in one cell.
//
// Staleness outranks a clean tree: a checkout with nothing uncommitted that
// has not synced in days is the failure this column exists to surface, and
// reporting it as "✓ synced" is how a stalled sync stays invisible.
func teamContextSyncCell(checkoutPath string, daemonStatus *daemon.StatusData) string {
	if _, err := os.Stat(filepath.Join(checkoutPath, ".git")); err != nil {
		if daemonStatus.IsBootstrapping() {
			return "⟳ cloning"
		}
		return "⚠ not cloned"
	}
	syncState := daemon.LoadSyncState(checkoutPath)
	repoStatus := getGitRepoStatus(checkoutPath, time.Time{}, false)
	if syncState.IsStale(daemon.DefaultStalenessThreshold) && !syncState.LastSync.IsZero() {
		// Work the remote has not seen outranks the age: the age is on the
		// detail card, and the table cell is the only place a reader sees that
		// commits may stay local. Unpushed commits lead; edits come next.
		switch {
		case repoStatus.AheadCount > 0:
			return fmt.Sprintf("⚠ stale, %d ahead", repoStatus.AheadCount)
		case repoStatus.UncommittedCount > 0:
			return fmt.Sprintf("⚠ stale, %d dirty", repoStatus.UncommittedCount)
		}
		return "⚠ stale " + status.FormatTimeAgo(syncState.LastSync)
	}
	switch {
	case repoStatus.Error != "":
		return "⚠ unreadable"
	case repoStatus.UncommittedCount > 0 && repoStatus.AheadCount > 0:
		// edits must not hide commits the remote has not seen
		return pendingWorkCell(repoStatus.UncommittedCount, repoStatus.AheadCount)
	case repoStatus.UncommittedCount > 0:
		return fmt.Sprintf("%d uncommitted", repoStatus.UncommittedCount)
	case repoStatus.AheadCount >= status.UnpushedWarnThreshold:
		return fmt.Sprintf("⚠ %d unpushed", repoStatus.AheadCount)
	case repoStatus.AheadCount > 0:
		return fmt.Sprintf("%d unpushed", repoStatus.AheadCount)
	}
	return "✓ synced"
}

// pendingWorkCell is the table cell for a checkout that has both edits and
// commits the remote has not seen.
//
// The unpushed count is the one that must survive, so when both counts do not
// fit tcSyncColumn the edit count gives way: "⚠ 10 ahead, dirty" keeps every
// digit of the commits and still says there are edits.
func pendingWorkCell(dirty, ahead int) string {
	prefix := ""
	if ahead >= status.UnpushedWarnThreshold {
		prefix = "⚠ "
	}
	if cell := fmt.Sprintf("%s%d dirty, %d ahead", prefix, dirty, ahead); len([]rune(cell)) <= tcSyncColumn {
		return cell
	}
	return fmt.Sprintf("%s%d ahead, dirty", prefix, ahead)
}

// renderRepoStatusValue renders the Status value of a repo detail row from the
// same summary the table cell and `ox status --json` use, so unpushed commits
// show here too.
func renderRepoStatusValue(repoStatus gitRepoStatus) string {
	text, semantic := status.FormatGitRepoStatus(repoStatus)
	return formatValue(text, semantic)
}

// teamContextTableColumns bounds each cell so the table fits 80 columns
// (design rule 12). NAME takes the remainder and is the only cell allowed to
// be long, because it is the only one a reader scans by.
const (
	// Wide enough for the HEADER, not just the values: "VISIBILITY" is longer
	// than "private", and a header that overflows its own column shifts every
	// column right of it out of alignment with its data.
	tcVisibilityColumn = 10
	tcMemberColumn     = 9
	tcSyncColumn       = 18
	tcNameColumn       = 80 - tcVisibilityColumn - tcMemberColumn - tcSyncColumn - 3
)

// renderTeamContextTable renders the compact one-row-per-team view.
func renderTeamContextTable(rows [][4]string) string {
	var b strings.Builder
	b.WriteString(statusMutedStyle.Render(fmt.Sprintf("%-*s %-*s %-*s %s",
		tcNameColumn, "TEAM", tcVisibilityColumn, "VISIBILITY", tcMemberColumn, "MEMBER", "SYNCED")))
	b.WriteString("\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "%-*s %-*s %-*s %s",
			tcNameColumn, truncateCell(sanitizeCell(r[0]), tcNameColumn),
			tcVisibilityColumn, truncateCell(r[1], tcVisibilityColumn),
			tcMemberColumn, truncateCell(r[2], tcMemberColumn),
			truncateCell(r[3], tcSyncColumn))
		b.WriteString("\n")
	}
	return b.String()
}

// renderTable renders a section with a header and key-value rows
// Tufte-inspired: minimal ink, let data speak, subtle hierarchy
func renderTable(header string, rows [][]string) string {
	var b strings.Builder

	b.WriteString("\n")

	// title case header with subtle underline (matches help style)
	b.WriteString(statusHeaderStyle.Render(header))
	b.WriteString("\n")
	underline := strings.Repeat("─", len(header))
	b.WriteString(statusMutedStyle.Render(underline))
	b.WriteString("\n")

	for _, row := range rows {
		label := row[0]
		value := row[1]

		// determine semantic type (optional third element or auto-detect)
		var semantic string
		if len(row) > 2 {
			semantic = row[2]
		} else {
			semantic = status.InferSemantic(label, value)
		}

		b.WriteString(statusLabelStyle.Render(label))
		b.WriteString(formatValue(value, semantic))
		b.WriteString("\n")
	}

	return b.String()
}

// type alias for git repo status (defined in internal/status)
type gitRepoStatus = status.GitRepoStatus

// getGitRepoStatus checks the status of a git repository at the given path.
// Returns status info including branch, uncommitted changes, and sync state.
func getGitRepoStatus(repoPath string, lastSync time.Time, hasLastSync bool) gitRepoStatus {
	status := gitRepoStatus{
		Path:        repoPath,
		LastSync:    lastSync,
		HasLastSync: hasLastSync,
	}

	// check if path exists
	if _, err := os.Stat(repoPath); os.IsNotExist(err) {
		status.Exists = false
		status.Error = "not found"
		return status
	}
	status.Exists = true

	// check if it's a git repo
	if !gitutil.IsGitRepo(repoPath) {
		status.Error = "not a git repo"
		return status
	}

	// get current branch (rev-parse fails on empty repos with no commits)
	branchCmd := exec.Command("git", "-C", repoPath, "rev-parse", "--abbrev-ref", "HEAD")
	branchOutput, err := branchCmd.Output()
	if err != nil {
		// empty repo (cloned but no commits yet) — not an error
		status.Branch = "(empty)"
		return status
	}
	status.Branch = strings.TrimSpace(string(branchOutput))

	// get uncommitted changes count (ignore untracked files like .sageox/, .observations/)
	statusCmd := exec.Command("git", "-C", repoPath, "status", "--porcelain", "-uno")
	statusOutput, err := statusCmd.Output()
	if err == nil && len(statusOutput) > 0 {
		lines := strings.Split(strings.TrimSpace(string(statusOutput)), "\n")
		for _, line := range lines {
			if line != "" {
				status.UncommittedCount++
			}
		}
	}

	// rebase-in-progress detection (ox-un4u): the most direct signal of
	// a wedge. gitutil.IsRebaseInProgress checks .git/rebase-merge and
	// .git/rebase-apply. Cheap (two stat calls); always run.
	status.RebaseInProgress = gitutil.IsRebaseInProgress(repoPath)

	// Shallow detection. rev-list --left-right needs the commit graph;
	// when truncated by `--depth N`, divergence counts are wrong (they
	// silently truncate at the shallow boundary). Partial clones
	// (--filter=blob:none) keep the commit graph intact — divergence
	// still works there, so we don't suppress for Partial here.
	//
	// If InspectRepo itself fails (e.g. transient rev-parse error on a
	// half-initialized repo), skip the divergence query rather than
	// risk computing counts against an unknown clone state.
	repoState, inspectErr := gitutil.InspectRepo(repoPath)
	switch {
	case inspectErr != nil:
		status.IncompleteHistory = true
		status.IncompleteReason = "history detection failed"
	case repoState.Shallow:
		status.IncompleteHistory = true
		status.IncompleteReason = repoState.Reason
	default:
		// ahead/behind count vs upstream. Silent if no upstream is
		// configured (offline-only repo) — that's not a wedge, just a fact
		// of the workspace. Failures here are non-fatal; status UI would
		// rather under-report than refuse to render.
		if ahead, behind, ok := gitAheadBehind(repoPath); ok {
			status.AheadCount = ahead
			status.BehindCount = behind
		}
	}

	// check if synced with remote (only if uncommitted count is 0
	// AND no rebase in progress AND no real divergence AND nothing left
	// unpushed). A wedged repo, or one holding commits the remote has not
	// seen, must NOT show as synced.
	if status.UncommittedCount == 0 && status.AheadCount == 0 && !status.IsWedged() {
		status.IsSynced = true
	}

	return status
}

// gitAheadBehind returns the number of commits the local branch is
// ahead/behind its upstream. Returns (0, 0, false) when no upstream is
// configured or when the rev-list query fails — UI rendering treats
// missing data as "don't show counts" rather than erroring out.
func gitAheadBehind(repoPath string) (ahead, behind int, ok bool) {
	cmd := exec.Command("git", "-C", repoPath, "rev-list", "--left-right", "--count", "@{u}...HEAD")
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, false // no upstream tracking, or transient error
	}
	parts := strings.Fields(strings.TrimSpace(string(out)))
	if len(parts) != 2 {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(parts[0], "%d", &behind); err != nil {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &ahead); err != nil {
		return 0, 0, false
	}
	return ahead, behind, true
}

// getGitRemoteURL returns the origin remote URL for a git repo.
// Returns empty string on error or if remote doesn't exist.
// offline-safe: returns "" for local-only repos
func getGitRemoteURL(repoPath string) string {
	if repoPath == "" {
		return ""
	}
	cmd := exec.Command("git", "-C", repoPath, "remote", "get-url", "origin")
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

// getLedgerRemoteURL fetches the ledger git URL from the cloud API.
// Returns empty string if not available or on error.
// Designed to be fast - silently returns empty on any failure.
//
// Note: RepoClient uses http.Client internally which manages connection
// pooling automatically. No explicit Close() is needed - connections are
// reused across requests and cleaned up when idle.
func getLedgerRemoteURL(ep string) string {
	token, err := auth.GetTokenForEndpoint(ep)
	if err != nil || token == nil || token.AccessToken == "" {
		return ""
	}

	client := api.NewRepoClientWithEndpoint(ep).WithAuthToken(token.AccessToken)
	repos, err := client.GetRepos()
	if err != nil || repos == nil {
		return ""
	}

	// find the ledger repo
	for _, repo := range repos.Repos {
		if repo.Type == "ledger" {
			return repo.URL
		}
	}
	return ""
}

// getTeamContextRemoteURL fetches the team context git URL from the cloud API.
// Returns empty string if not available or on error.
// Designed to be fast - silently returns empty on any failure.
func getTeamContextRemoteURL(teamID, ep string) string {
	if teamID == "" {
		return ""
	}

	token, err := auth.GetTokenForEndpoint(ep)
	if err != nil || token == nil || token.AccessToken == "" {
		return ""
	}

	client := api.NewRepoClientWithEndpoint(ep).WithAuthToken(token.AccessToken)
	teamInfo, err := client.GetTeamInfo(teamID)
	if err != nil || teamInfo == nil {
		return ""
	}

	return teamInfo.RepoURL
}

// shortenPathViaSymlink returns a short relative path (e.g. ".sageox/ledger")
// if a .sageox/ symlink in projectRoot resolves to fullPath.
// Checks candidates in order and returns the first match, or fullPath unchanged.
func shortenPathViaSymlink(projectRoot, fullPath string, candidates ...string) string {
	if projectRoot == "" || fullPath == "" {
		return fullPath
	}
	for _, rel := range candidates {
		abs := filepath.Join(projectRoot, rel)
		target, err := os.Readlink(abs)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(abs), target)
		}
		if filepath.Clean(target) == filepath.Clean(fullPath) {
			return rel
		}
	}
	return fullPath
}

// Shows ledger and team contexts grouped by endpoint
// Always renders both sections, showing "(none)" if not configured
// renderFilesRow reports whether SageOx Files carries a team on this machine.
//
// Shown whether or not the session reads the drive, because "it is mounted and
// ox is not using it" is the state someone deciding whether to opt in needs to
// see first — and shown on every team card, cloud-listed or detail-only, since
// which list a team arrives in says nothing about whether it is on the drive.
//
// The wording says "second source" rather than "in use" on purpose: turning the
// flag on adds a source, it does not move anything off the git checkout.
func renderFilesRow(b *strings.Builder, mounts *filesMountScan, teamID string, showPath bool) {
	mounted, ok := mounts.teamRoot(teamID)
	if !ok {
		return
	}

	b.WriteString(statusLabelStyle.Render("  Files"))
	if filesMountEnabled() {
		b.WriteString(statusValueStyle.Render("mounted, read as a second source"))
	} else {
		b.WriteString(statusValueStyle.Render(
			"mounted, not in use (set " + filesMountEnv + "=1 to also read it)"))
	}
	b.WriteString("\n")

	if showPath {
		b.WriteString(statusLabelStyle.Render("  Files path"))
		b.WriteString(statusMutedStyle.Render(mounted))
		b.WriteString("\n")
	}
}

func renderGitReposSection(localCfg *config.LocalConfig, projectRoot string, daemonStatus *daemon.StatusData, bubblesSummary statusBubblesSummary, verbose bool) string {
	var b strings.Builder

	hasLedger := localCfg != nil && localCfg.Ledger != nil && localCfg.Ledger.Path != ""

	// load project config for endpoint and repo_id (needed for path computation and API calls)
	var projectEndpoint string
	var projectCfg *config.ProjectConfig
	if projectRoot != "" {
		if loadedCfg, err := config.LoadProjectConfig(projectRoot); err == nil && loadedCfg != nil {
			projectCfg = loadedCfg
			projectEndpoint = projectCfg.GetEndpoint()
		}
	}
	// fall back to global endpoint if no project config
	if projectEndpoint == "" {
		projectEndpoint = endpoint.Get()
	}

	// fetch ALL repos from cloud API (not just configured ones)
	// this shows user what repos they SHOULD have access to
	var cloudRepos *api.ReposResponse
	var cloudLedgerURL string
	var cloudTeamContexts []api.RepoInfo
	var cloudReposErr error

	// use project endpoint for auth check and API calls (not global default)
	// this ensures we query the correct endpoint when logged into multiple
	authenticated, _ := auth.IsAuthenticatedForEndpoint(projectEndpoint)

	// track ledger status from dedicated endpoint
	var ledgerStatus *api.LedgerStatusResponse
	var ledgerStatusErr error
	var userEmail string

	// repo detail for visibility/access info (works for both members and non-members).
	// repoDetailErr is kept (not discarded) because a failed call must render
	// as "we couldn't check" below, never as "the team isn't visible" -- those
	// are different facts with different fixes.
	var repoDetail *api.RepoDetailResponse
	var repoDetailErr error

	if authenticated {
		token, err := auth.GetTokenForEndpoint(projectEndpoint)
		if err == nil && token != nil {
			userEmail = token.UserInfo.Email
			client := api.NewRepoClientWithEndpoint(projectEndpoint).WithAuthToken(token.AccessToken)

			// fetch repo detail for visibility/access info
			if projectCfg != nil && projectCfg.RepoID != "" {
				repoDetail, repoDetailErr = client.GetRepoDetail(projectCfg.RepoID)
			}

			// fetch repos for team contexts
			cloudRepos, cloudReposErr = client.GetRepos()
			if cloudReposErr == nil && cloudRepos != nil {
				// categorize cloud repos
				for _, repo := range cloudRepos.Repos {
					switch repo.Type {
					case "ledger":
						cloudLedgerURL = repo.URL
					case "team-context":
						cloudTeamContexts = append(cloudTeamContexts, repo)
					}
				}
			}

			// fetch ledger status from dedicated endpoint (source of truth for provisioning)
			if projectCfg != nil && projectCfg.RepoID != "" {
				ledgerStatus, ledgerStatusErr = client.GetLedgerStatus(projectCfg.RepoID)
				// if ledger is ready and we don't have URL from repos, use the one from status
				if ledgerStatus != nil && ledgerStatus.Status == "ready" && cloudLedgerURL == "" {
					cloudLedgerURL = ledgerStatus.RepoURL
				}
			}
		}
	}

	// Ledger - no sub-header, rendered under Project Status
	b.WriteString("\n")
	if projectRoot == "" {
		// not in a git repo — ledgers are per-project
		b.WriteString(statusLabelStyle.Render("Status"))
		b.WriteString(statusMutedStyle.Render("n/a (not in a git repo)"))
		b.WriteString("\n")
	} else if hasLedger {
		// layered sync time: prefer daemon (freshest), fall back to config file (persistent)
		ledgerLastSync := localCfg.Ledger.LastSync
		ledgerHasSync := localCfg.Ledger.HasLastSync()
		if daemonSync, ok := daemonStatus.LastSyncForPath(localCfg.Ledger.Path); ok {
			ledgerLastSync = daemonSync
			ledgerHasSync = true
		}
		repoStatus := getGitRepoStatus(localCfg.Ledger.Path, ledgerLastSync, ledgerHasSync)

		repoID := ""
		if projectCfg != nil {
			repoID = projectCfg.RepoID
		}
		if repoID == "" {
			repoID = "(not registered)"
		}
		b.WriteString(statusLabelStyle.Render("Ledger"))
		b.WriteString(statusMutedStyle.Render(repoID))
		b.WriteString("\n")

		// show visibility and access level if available
		visibility := ""
		accessLevel := ""
		if repoDetail != nil {
			visibility = repoDetail.Visibility
			accessLevel = repoDetail.AccessLevel
		} else if ledgerStatus != nil {
			visibility = ledgerStatus.Visibility
			accessLevel = ledgerStatus.AccessLevel
		}
		if visibility != "" {
			b.WriteString(statusLabelStyle.Render("  Visibility"))
			b.WriteString(renderVisibilityWithAccess(visibility, accessLevel))
			b.WriteString("\n")
		} else if !authenticated {
			b.WriteString(statusLabelStyle.Render("  Visibility"))
			b.WriteString(formatValue("not authenticated", "warning"))
			b.WriteString("\n")
		}

		b.WriteString(statusLabelStyle.Render("  Path"))
		b.WriteString(statusMutedStyle.Render(shortenPathViaSymlink(projectRoot, localCfg.Ledger.Path, ".sageox/ledger")))
		b.WriteString("\n")

		// check if ledger doesn't exist locally and user doesn't have access (ErrLedgerNotFound)
		ledgerNotAccessible := !repoStatus.Exists && errors.Is(ledgerStatusErr, api.ErrLedgerNotFound)

		// status line (indented)
		if ledgerNotAccessible {
			// user is logged in with a different account that doesn't have access
			b.WriteString(statusLabelStyle.Render("  Status"))
			b.WriteString(statusMutedStyle.Render("not accessible"))
			b.WriteString("\n")
			b.WriteString(statusLabelStyle.Render(""))
			if userEmail != "" {
				b.WriteString(statusMutedStyle.Render(fmt.Sprintf("Logged in as %s (no access to this ledger)", userEmail)))
			} else {
				b.WriteString(statusMutedStyle.Render("Current account has no access to this ledger"))
			}
			b.WriteString("\n")
		} else {
			statusText, semantic := status.FormatGitRepoStatus(repoStatus)
			if accessLevel == "viewer" {
				statusText += " (read-only)"
			}
			b.WriteString(statusLabelStyle.Render("  Status"))
			b.WriteString(formatValue(statusText, semantic))
			b.WriteString("\n")

			// hint for missing repo
			if !repoStatus.Exists {
				b.WriteString(statusLabelStyle.Render(""))
				b.WriteString(statusMutedStyle.Render("Run 'ox doctor --fix' to restore"))
				b.WriteString("\n")
			}

			// ox-un4u: surface wedged-ledger state. The user must see
			// this BEFORE they hit a failed `ox agent session stop`
			// trying to push a stuck rebase or a divergent branch.
			if repoStatus.IsWedged() {
				var summary string
				switch {
				case repoStatus.RebaseInProgress:
					summary = "⚠ rebase in progress (wedged)"
				default: // divergence
					summary = fmt.Sprintf("⚠ diverged from remote (ahead %d, behind %d)",
						repoStatus.AheadCount, repoStatus.BehindCount)
				}
				b.WriteString(statusLabelStyle.Render(""))
				b.WriteString(formatValue(summary, "warning"))
				b.WriteString("\n")
				b.WriteString(statusLabelStyle.Render(""))
				b.WriteString(statusMutedStyle.Render("Run 'ox doctor --fix' to repair (or it will auto-repair on next session stop)"))
				b.WriteString("\n")
			}

			// sessions kept on this machine (GH #1095); read-only here
			if held := listUnpublishedCacheSessions(localCfg.Ledger.Path).Held; len(held) > 0 {
				b.WriteString(statusLabelStyle.Render("  Held"))
				b.WriteString(formatValue(fmt.Sprintf("%d session(s) on this machine", len(held)), "highlight"))
				b.WriteString(statusMutedStyle.Render(" — publish with 'ox session upload <name>'"))
				b.WriteString("\n")
			}
		}
	} else if cloudLedgerURL != "" {
		// cloud has ledger but local doesn't - show as "not cloned" with expected path
		expectedPath, _ := ledger.DefaultPath()
		if expectedPath == "" {
			expectedPath = "(default location)"
		}
		b.WriteString(statusLabelStyle.Render("Status"))
		if daemonStatus.IsBootstrapping() {
			b.WriteString(statusMutedStyle.Render("⟳ setting up..."))
		} else {
			b.WriteString(formatValue("not cloned", "warning"))
		}
		b.WriteString("\n")
		b.WriteString(statusLabelStyle.Render("  Path"))
		b.WriteString(statusMutedStyle.Render(shortenPathViaSymlink(projectRoot, expectedPath, ".sageox/ledger")))
		b.WriteString("\n")
		b.WriteString(statusLabelStyle.Render("  Remote"))
		b.WriteString(statusMutedStyle.Render(cloudLedgerURL))
		b.WriteString("\n")
		b.WriteString(statusLabelStyle.Render(""))
		if daemonStatus.IsBootstrapping() {
			b.WriteString(statusMutedStyle.Render("Initial clone in progress"))
		} else {
			b.WriteString(statusMutedStyle.Render("Run 'ox doctor --fix' to clone"))
		}
		b.WriteString("\n")
	} else if authenticated {
		// authenticated but cloud has no ledger URL yet - show status from dedicated endpoint
		var statusMsg, detailMsg string
		semantic := "warning"

		// check if access was denied (user not a member of this team/repo)
		isAccessDenied := ledgerStatusErr != nil && (errors.Is(ledgerStatusErr, api.ErrForbidden) ||
			strings.Contains(ledgerStatusErr.Error(), "access denied") ||
			strings.Contains(ledgerStatusErr.Error(), "not a member"))

		if isAccessDenied {
			// user doesn't have access to this ledger
			statusMsg = "not accessible"
			semantic = "warning"
			if userEmail != "" {
				detailMsg = fmt.Sprintf("Logged in as %s — you don't have access to this ledger", userEmail)
			} else {
				detailMsg = "Your account doesn't have access to this ledger"
			}
		} else if ledgerStatus != nil {
			switch ledgerStatus.Status {
			case "ready":
				statusMsg = "ready (not cloned locally)"
				detailMsg = "Ledger is provisioned but not cloned locally"
			case "pending":
				statusMsg = "provisioning..."
				detailMsg = "Ledger is being provisioned by the cloud"
				if ledgerStatus.Message != "" {
					detailMsg = ledgerStatus.Message
				}
			case "error":
				statusMsg = "provisioning failed"
				detailMsg = "Error: " + ledgerStatus.Message
				semantic = "error"
			default:
				statusMsg = ledgerStatus.Status
				detailMsg = ledgerStatus.Message
			}
		} else {
			statusMsg = "not configured"
			detailMsg = "No ledger provisioned for this project"
		}

		b.WriteString(statusLabelStyle.Render("Status"))
		b.WriteString(formatValue(statusMsg, semantic))
		b.WriteString("\n")
		if detailMsg != "" {
			b.WriteString(statusLabelStyle.Render(""))
			b.WriteString(statusMutedStyle.Render(detailMsg))
			b.WriteString("\n")
		}

		// show where ledger will be once provisioned
		if projectRoot != "" && ledgerStatus != nil && ledgerStatus.Status != "ready" {
			repoName := filepath.Base(projectRoot)
			siblingDir := config.DefaultSageoxSiblingDir(repoName, projectRoot)
			endpointSlug := endpoint.NormalizeSlug(projectEndpoint)
			if siblingDir != "" {
				b.WriteString(statusLabelStyle.Render(""))
				b.WriteString(statusMutedStyle.Render("Will be at:"))
				b.WriteString("\n")
				b.WriteString(statusLabelStyle.Render(""))
				b.WriteString(statusMutedStyle.Render("../" + filepath.Base(siblingDir) + "/"))
				b.WriteString("\n")
				b.WriteString(statusLabelStyle.Render(""))
				b.WriteString(statusMutedStyle.Render("└── " + endpointSlug + "/"))
				b.WriteString("\n")
				b.WriteString(statusLabelStyle.Render(""))
				b.WriteString(statusMutedStyle.Render("    └── ledger/"))
				b.WriteString("\n")
			}
		}
	} else {
		// not authenticated
		b.WriteString(statusLabelStyle.Render("Status"))
		b.WriteString(formatValue("none", "error"))
		b.WriteString("\n")
	}

	// build lookup for visibility/access from repo detail API
	teamDetail := make(map[string]api.RepoDetailTeamContext)
	if repoDetail != nil {
		for _, tc := range repoDetail.TeamContexts {
			teamDetail[tc.StableID()] = tc
		}
	}

	// partition team contexts into repo TC vs other TCs
	repoTeamID := ""
	if projectCfg != nil {
		repoTeamID = projectCfg.TeamID
	}

	type cloudTCEntry struct {
		info api.RepoInfo
	}
	type detailTCEntry struct {
		info api.RepoDetailTeamContext
	}

	var repoCloudTC *cloudTCEntry
	var otherCloudTCs []cloudTCEntry
	for _, cloudTC := range cloudTeamContexts {
		if repoTeamID != "" && cloudTC.StableID() == repoTeamID {
			repoCloudTC = &cloudTCEntry{info: cloudTC}
		} else {
			otherCloudTCs = append(otherCloudTCs, cloudTCEntry{info: cloudTC})
		}
	}

	var repoDetailTC *detailTCEntry
	var otherDetailTCs []detailTCEntry
	if repoDetail != nil {
		for _, dtc := range repoDetail.TeamContexts {
			if repoTeamID != "" && dtc.StableID() == repoTeamID {
				if repoCloudTC == nil {
					repoDetailTC = &detailTCEntry{info: dtc}
				}
			} else {
				otherDetailTCs = append(otherDetailTCs, detailTCEntry{info: dtc})
			}
		}
	}

	// One discovery pass for every card below. Both renderers resolve their
	// team from it, so a signed-out drive costs the budget once for the command
	// rather than once per team context rendered.
	filesMounts := scanFilesMounts()
	defer filesMounts.close()

	// helper: render a single cloud team context entry. showPath gates the
	// Path row: always shown for this repo's primary team, gated behind
	// --verbose for the Other Team Contexts cards (restored under ox
	// ADR-028) so the section stays dense by default.
	renderedTeams := make(map[string]bool)
	// renderCloudTC renders one team-context card. isRepoTeam marks the
	// repo's OWN bound team (config.json's team_id) — the same "(this
	// repo)" distinction `ox team list` renders — with a "(this repo)"
	// suffix and a direct dashboard URL, so it never looks like just another
	// entry in "Other Team Contexts" below it.
	renderCloudTC := func(cloudTC api.RepoInfo, showPath bool, isRepoTeam bool) {
		expectedPath := paths.TeamContextDir(cloudTC.StableID(), projectEndpoint)
		if renderedTeams[expectedPath] {
			return
		}
		renderedTeams[expectedPath] = true

		b.WriteString(statusLabelStyle.Render("Team"))
		b.WriteString(statusValueStyle.Render(cloudTC.Name))
		if isRepoTeam {
			b.WriteString(" " + statusMutedStyle.Render("(this repo)"))
		}
		b.WriteString("\n")
		if isRepoTeam {
			b.WriteString(statusLabelStyle.Render("  URL"))
			b.WriteString(statusMutedStyle.Render(teamDashboardURL(projectEndpoint, cloudTC.StableID())))
			b.WriteString("\n")
		}

		visibility := "private"
		accessLevel := "member"
		if detail, ok := teamDetail[cloudTC.StableID()]; ok {
			if detail.Visibility != "" {
				visibility = detail.Visibility
			}
			if detail.AccessLevel != "" {
				accessLevel = detail.AccessLevel
			}
		}
		b.WriteString(statusLabelStyle.Render("  Visibility"))
		b.WriteString(renderVisibilityWithAccess(visibility, accessLevel))
		b.WriteString("\n")

		if showPath {
			b.WriteString(statusLabelStyle.Render("  Path"))
			b.WriteString(statusMutedStyle.Render(shortenPathViaSymlink(projectRoot, expectedPath, ".sageox/teams/primary", ".sageox/teams/"+cloudTC.StableID())))
			b.WriteString("\n")
		}

		renderFilesRow(&b, filesMounts, cloudTC.StableID(), showPath)

		gitDir := filepath.Join(expectedPath, ".git")
		if _, err := os.Stat(gitDir); err == nil {
			// layered sync time: prefer daemon (freshest), fall back to config file (persistent)
			var tcLastSync time.Time
			tcHasSync := false
			if daemonSync, ok := daemonStatus.LastSyncForPath(expectedPath); ok {
				tcLastSync = daemonSync
				tcHasSync = true
			} else if localCfg != nil {
				if tc := localCfg.GetTeamContext(cloudTC.StableID()); tc != nil && tc.HasLastSync() {
					tcLastSync = tc.LastSync
					tcHasSync = true
				}
			}
			repoStatus := getGitRepoStatus(expectedPath, tcLastSync, tcHasSync)
			if repoStatus.Error != "" {
				b.WriteString(statusLabelStyle.Render("  Status"))
				b.WriteString(formatValue(repoStatus.Error, "error"))
			} else {
				statusText, semantic := status.FormatGitRepoStatus(repoStatus)
				b.WriteString(statusLabelStyle.Render("  Status"))
				b.WriteString(formatValue(statusText, semantic))
			}
			b.WriteString("\n")

			// staleness warning
			syncState := daemon.LoadSyncState(expectedPath)
			if syncState.IsStale(daemon.DefaultStalenessThreshold) && !syncState.LastSync.IsZero() {
				b.WriteString(statusLabelStyle.Render(""))
				b.WriteString(statusWarningStyle.Render(fmt.Sprintf("⚠ stale (last sync %s)", status.FormatTimeAgo(syncState.LastSync))))
				b.WriteString("\n")
			}
		} else {
			b.WriteString(statusLabelStyle.Render("  Status"))
			if daemonStatus.IsBootstrapping() {
				b.WriteString(statusMutedStyle.Render("⟳ setting up..."))
			} else {
				b.WriteString(formatValue("not cloned", "warning"))
			}
			b.WriteString("\n")
			b.WriteString(statusLabelStyle.Render("  Remote"))
			b.WriteString(statusMutedStyle.Render(cloudTC.URL))
			b.WriteString("\n")
			b.WriteString(statusLabelStyle.Render(""))
			if daemonStatus.IsBootstrapping() {
				b.WriteString(statusMutedStyle.Render("Initial clone in progress"))
			} else {
				b.WriteString(statusMutedStyle.Render("Run 'ox doctor --fix' to clone"))
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	// helper: render a single detail-only team context entry (showPath and
	// isRepoTeam as in renderCloudTC).
	renderDetailTC := func(detailTC api.RepoDetailTeamContext, showPath bool, isRepoTeam bool) {
		expectedPath := paths.TeamContextDir(detailTC.StableID(), projectEndpoint)
		if renderedTeams[expectedPath] {
			return
		}
		renderedTeams[expectedPath] = true

		b.WriteString(statusLabelStyle.Render("Team"))
		b.WriteString(statusValueStyle.Render(detailTC.Name))
		if isRepoTeam {
			b.WriteString(" " + statusMutedStyle.Render("(this repo)"))
		}
		b.WriteString("\n")
		if isRepoTeam {
			b.WriteString(statusLabelStyle.Render("  URL"))
			b.WriteString(statusMutedStyle.Render(teamDashboardURL(projectEndpoint, detailTC.StableID())))
			b.WriteString("\n")
		}

		detailVisibility := "private"
		if detailTC.Visibility != "" {
			detailVisibility = detailTC.Visibility
		}
		b.WriteString(statusLabelStyle.Render("  Visibility"))
		b.WriteString(renderVisibilityWithAccess(detailVisibility, detailTC.AccessLevel))
		b.WriteString("\n")
		if showPath {
			b.WriteString(statusLabelStyle.Render("  Path"))
			b.WriteString(statusMutedStyle.Render(shortenPathViaSymlink(projectRoot, expectedPath, ".sageox/teams/primary", ".sageox/teams/"+detailTC.StableID())))
			b.WriteString("\n")
		}

		renderFilesRow(&b, filesMounts, detailTC.StableID(), showPath)

		gitDir := filepath.Join(expectedPath, ".git")
		if _, err := os.Stat(gitDir); err == nil {
			repoStatus := getGitRepoStatus(expectedPath, time.Time{}, false)
			b.WriteString(statusLabelStyle.Render("  Status"))
			b.WriteString(renderRepoStatusValue(repoStatus))
			b.WriteString("\n")

			// staleness warning
			syncState := daemon.LoadSyncState(expectedPath)
			if syncState.IsStale(daemon.DefaultStalenessThreshold) && !syncState.LastSync.IsZero() {
				b.WriteString(statusLabelStyle.Render(""))
				b.WriteString(statusWarningStyle.Render(fmt.Sprintf("⚠ stale (last sync %s)", status.FormatTimeAgo(syncState.LastSync))))
				b.WriteString("\n")
			}
		} else {
			b.WriteString(statusLabelStyle.Render("  Status"))
			if daemonStatus.IsBootstrapping() {
				b.WriteString(statusMutedStyle.Render("⟳ setting up..."))
			} else {
				b.WriteString(formatValue("not cloned", "warning"))
			}
			b.WriteString("\n")
			b.WriteString(statusLabelStyle.Render("  Remote"))
			b.WriteString(statusMutedStyle.Render(detailTC.RepoURL))
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	hasAnyTeams := false

	// Repo team context - rendered inline under Project Status
	b.WriteString("\n")
	switch {
	case repoCloudTC != nil:
		hasAnyTeams = true
		renderCloudTC(repoCloudTC.info, true, true)
	case repoDetailTC != nil:
		hasAnyTeams = true
		renderDetailTC(repoDetailTC.info, true, true)
	case repoTeamID != "":
		// The repo IS bound to a team (config.json's team_id is set), but
		// that team is absent from every source this account can see. This
		// must render distinguishably from "never initialized" below —
		// rendering both as "not configured" is exactly what let a user's
		// successfully-recorded sessions look, from the CLI's own status
		// output, indistinguishable from a repo nobody had touched.
		b.WriteString(statusLabelStyle.Render("Team"))
		b.WriteString(statusMutedStyle.Render(repoTeamID))
		b.WriteString("\n")
		renderFilesRow(&b, filesMounts, repoTeamID, true)
		b.WriteString(statusLabelStyle.Render("Status"))
		switch {
		case repoDetailErr != nil || cloudReposErr != nil:
			// The absence above is unproven, not confirmed: GetRepoDetail
			// and/or GetRepos failed outright (network, transient 5xx),
			// so we never actually got an answer from the source that
			// would tell us whether this account can see the team.
			// Rendering that identically to "not visible to this
			// account" -- a real permission denial -- trains a coworker
			// to distrust (or ignore) this warning the next time it's
			// real.
			b.WriteString(statusWarningStyle.Render("⚠ visibility unavailable"))
			b.WriteString("\n")
			b.WriteString(statusLabelStyle.Render(""))
			b.WriteString(statusMutedStyle.Render("Could not reach the API to check this team's visibility. Try again shortly."))
		case authenticated:
			b.WriteString(statusWarningStyle.Render("⚠ not visible to this account"))
			b.WriteString("\n")
			b.WriteString(statusLabelStyle.Render(""))
			b.WriteString(statusMutedStyle.Render("This repo is bound to a team your current account can't see."))
		default:
			b.WriteString(statusWarningStyle.Render("⚠ not visible to this account"))
			b.WriteString("\n")
			b.WriteString(statusLabelStyle.Render(""))
			b.WriteString(statusMutedStyle.Render("Log in to check whether your account has access to this team."))
		}
		b.WriteString("\n")
	default:
		// no repo team context found, and none configured either — this
		// repo has genuinely never been bound to a team.
		b.WriteString(statusLabelStyle.Render("Status"))
		b.WriteString(statusMutedStyle.Render("not configured"))
		b.WriteString("\n")
	}

	// Knowledge bubbles — summary line plus one card per KB-API row with
	// its mount path and sync status. Team contexts are conversation
	// stores, not bubbles (ox ADR-028), and render in their own section
	// below.
	b.WriteString(renderBubblesSection(bubblesSummary, daemonStatus))

	// Other team contexts — restored under ox ADR-028 (epic ox-gmkd) after
	// the bubble-listing detour. Cards reuse renderCloudTC/renderDetailTC
	// with Path rows gated behind --verbose; entries that need attention
	// (not cloned yet) sort first. Full git-status attention is computed
	// inside the card renderers — re-deriving it here for ordering would
	// double the git work, so "not cloned" is the cheap proxy.
	hasOtherTCs := len(otherCloudTCs) > 0 || len(otherDetailTCs) > 0
	if hasOtherTCs {
		notCloned := func(teamID string) bool {
			_, err := os.Stat(filepath.Join(paths.TeamContextDir(teamID, projectEndpoint), ".git"))
			return err != nil
		}
		// merge cloud + detail-only entries into ONE ordered list so the
		// needs-attention-first ordering holds across sources — sorting the
		// two collections independently would rank a healthy cloud team
		// above a not-cloned detail-only team.
		type otherTCEntry struct {
			render    func()
			notCloned bool
			name      string
			// path is the checkout directory, and the identity a team is
			// deduped by: the same team can arrive from both the cloud list
			// and the repo-detail response.
			path string
			// row is the compact-table form of the same team: name,
			// visibility, membership, sync. Built here rather than parsed back
			// out of the card text, which would make the table a screen-scrape
			// of a renderer that is free to change.
			row [4]string
		}
		merged := make([]otherTCEntry, 0, len(otherCloudTCs)+len(otherDetailTCs))
		// Dedupe on the checkout path. The card renderers guard this
		// internally (renderedTeams), so the duplicate was invisible until the
		// table rendered rows directly and printed the same team twice.
		// Deduping here fixes both views from one place.
		mergedSeen := make(map[string]bool, cap(merged))
		add := func(e otherTCEntry) {
			if mergedSeen[e.path] {
				return
			}
			mergedSeen[e.path] = true
			merged = append(merged, e)
		}
		for _, entry := range otherCloudTCs {
			info := entry.info
			add(otherTCEntry{
				render:    func() { renderCloudTC(info, verbose, false) },
				notCloned: notCloned(info.StableID()),
				name:      info.Name,
				path:      paths.TeamContextDir(info.StableID(), projectEndpoint),
				row:       cloudTeamContextRow(info, teamDetail, projectEndpoint, daemonStatus),
			})
		}
		for _, entry := range otherDetailTCs {
			info := entry.info
			add(otherTCEntry{
				render:    func() { renderDetailTC(info, verbose, false) },
				notCloned: notCloned(info.StableID()),
				name:      info.Name,
				path:      paths.TeamContextDir(info.StableID(), projectEndpoint),
				row: teamContextRow(info.Name, info.Visibility, info.AccessLevel,
					paths.TeamContextDir(info.StableID(), projectEndpoint), daemonStatus),
			})
		}
		sort.SliceStable(merged, func(i, j int) bool {
			if merged[i].notCloned != merged[j].notCloned {
				return merged[i].notCloned
			}
			return merged[i].name < merged[j].name
		})

		b.WriteString("\n")
		b.WriteString(statusHeaderStyle.Render("Other Team Contexts"))
		b.WriteString("\n")
		b.WriteString(statusMutedStyle.Render("───────────────────"))
		b.WriteString("\n")

		// Compact table by default, cards under --verbose.
		//
		// A card is the right shape for ONE team (the repo's), where every
		// field earns its line. For the list it was four lines each, and a
		// typical account has nine teams: 36 lines saying "private, member,
		// synced" nine times, which buries the one row that is not. The table
		// puts those nine rows on nine lines, so an anomaly is the thing that
		// looks different rather than the thing you scroll for.
		//
		// --verbose keeps the cards, and with them the Path, Remote, and
		// remediation-hint rows that have no column here.
		hasAnyTeams = true
		if verbose {
			for _, entry := range merged {
				entry.render()
			}
		} else {
			rows := make([][4]string, 0, len(merged))
			for _, entry := range merged {
				rows = append(rows, entry.row)
			}
			b.WriteString(renderTeamContextTable(rows))
		}
	}

	if !hasAnyTeams && repoTeamID == "" {
		// no repo TC and no other TCs at all
		if authenticated && len(cloudTeamContexts) == 0 {
			b.WriteString(statusLabelStyle.Render(""))
			if userEmail != "" {
				b.WriteString(statusWarningStyle.Render(fmt.Sprintf("You have no teams assigned to your account yet (%s)", userEmail)))
			} else {
				b.WriteString(statusWarningStyle.Render("You have no teams assigned to your account yet"))
			}
			b.WriteString("\n")
		}
	}

	return b.String()
}

// daemonSyncWarningThreshold is the uptime duration after which we expect syncs to have occurred
const daemonSyncWarningThreshold = time.Minute

// daemonGetState indirects daemon.GetState so tests can drive the branches
// below. The real function probes a live socket, so without this seam the
// stopped-daemon wording is only reachable on a machine that happens to have
// no daemon running — which is not the usual developer state.
var daemonGetState = daemon.GetState

// renderDaemonSyncSection renders daemon sync statistics
func renderDaemonSyncSection(ds *daemon.StatusData, syncHistory []daemon.SyncEvent, localCfg *config.LocalConfig, noProject bool, projectInitialized bool) string {
	var b strings.Builder

	b.WriteString("\n")
	b.WriteString(statusHeaderStyle.Render("Daemon Sync"))
	b.WriteString("\n")
	b.WriteString(statusMutedStyle.Render("───────────"))
	b.WriteString("\n")

	// check if not in a project
	if noProject {
		b.WriteString(statusLabelStyle.Render("Status"))
		b.WriteString(formatValue("n/a (not in a git repo)", "muted"))
		b.WriteString("\n")
		return b.String()
	}

	// handle nil status (daemon not connected)
	if ds == nil {
		b.WriteString(statusLabelStyle.Render("Status"))
		switch daemonGetState() {
		case daemon.DaemonStateStarting:
			b.WriteString(statusMutedStyle.Render("◐ starting — process is running but not yet accepting connections"))
		case daemon.DaemonStateStuck:
			b.WriteString(statusMutedStyle.Render("⚠ stuck — process is running but not accepting connections (restart with 'ox daemon restart')"))
		case daemon.DaemonStateRunning:
			// a live process whose status request got no answer in the time
			// allowed: `ox doctor` says the daemon is running, so "not started"
			// here would contradict it. One missed call is not proof the daemon
			// is stuck (it may be mid-sync), so do not order a restart; `ox
			// doctor` runs the longer health check that can say so.
			b.WriteString(formatValue("running, no answer in time", "warning"))
			b.WriteString("\n")
			b.WriteString(statusLabelStyle.Render(""))
			b.WriteString(statusMutedStyle.Render("daemon busy or slow; 'ox doctor' checks it"))
		default:
			if projectInitialized {
				b.WriteString(statusMutedStyle.Render("⟳ not started — run 'ox daemon start' or will auto-start on next agentic coding session"))
			} else {
				b.WriteString(statusMutedStyle.Render("not running (expected until 'ox init' completed)"))
			}
		}
		b.WriteString("\n")

		// show last-known sync times from config file when daemon is not running
		if localCfg != nil {
			hasAny := false
			if localCfg.Ledger != nil && localCfg.Ledger.HasLastSync() {
				b.WriteString(statusLabelStyle.Render("  Last ledger sync"))
				b.WriteString(statusMutedStyle.Render(status.FormatTimeAgo(localCfg.Ledger.LastSync)))
				b.WriteString("\n")
				hasAny = true
			}
			for _, tc := range localCfg.TeamContexts {
				if tc.HasLastSync() {
					name := tc.TeamName
					if name == "" {
						name = tc.TeamID
					}
					b.WriteString(statusLabelStyle.Render(fmt.Sprintf("  Last %s sync", name)))
					b.WriteString(statusMutedStyle.Render(status.FormatTimeAgo(tc.LastSync)))
					b.WriteString("\n")
					hasAny = true
				}
			}
			if !hasAny {
				b.WriteString(statusLabelStyle.Render("  Last sync"))
				b.WriteString(statusMutedStyle.Render("never"))
				b.WriteString("\n")
			}
		}

		return b.String()
	}

	// check for bootstrap vs warning condition
	bootstrapping := ds.IsBootstrapping()
	isNotSyncing := ds.Running &&
		ds.Uptime > daemonSyncWarningThreshold &&
		ds.TotalSyncs == 0 &&
		ds.LatestSync().IsZero() &&
		ds.HasConfiguredRepos() &&
		!bootstrapping // don't warn during bootstrap

	// daemon status
	if ds.Running {
		b.WriteString(statusLabelStyle.Render("Status"))
		uptime := status.FormatDurationShort(ds.Uptime)
		if bootstrapping {
			b.WriteString(statusMutedStyle.Render(fmt.Sprintf("⟳ running %s — initial sync in progress (pid %d)", uptime, ds.Pid)))
		} else if isNotSyncing {
			b.WriteString(formatValue(fmt.Sprintf("running %s, not syncing (pid %d)", uptime, ds.Pid), "warning"))
		} else {
			b.WriteString(formatValue(fmt.Sprintf("running %s (pid %d)", uptime, ds.Pid), "success"))
		}
		b.WriteString("\n")
	} else {
		b.WriteString(statusLabelStyle.Render("Status"))
		if !projectInitialized {
			b.WriteString(statusMutedStyle.Render("not running (expected until 'ox init' completed)"))
		} else {
			b.WriteString(formatValue("not running", "error"))
		}
		b.WriteString("\n")
		return b.String()
	}

	if reason, remedy, ok := daemonTokenMismatch(ds); ok && reason != "" {
		b.WriteString(statusLabelStyle.Render("Token"))
		b.WriteString(formatValue(reason, "warning"))
		b.WriteString("\n")
		b.WriteString(statusLabelStyle.Render(""))
		b.WriteString(statusMutedStyle.Render(remedy))
		b.WriteString("\n")
	}

	// agent worker status
	b.WriteString(renderAgentWorkerLine())

	// sync stats - show warning indicator when zero syncs but repos are configured
	b.WriteString(statusLabelStyle.Render("Total syncs"))
	if bootstrapping {
		b.WriteString(statusMutedStyle.Render(fmt.Sprintf("%d (initial sync pending)", ds.TotalSyncs)))
	} else if isNotSyncing {
		b.WriteString(statusWarningStyle.Render(fmt.Sprintf("%d ", ds.TotalSyncs)))
		b.WriteString(formatValue("expected syncs with configured repos", "warning"))
	} else {
		b.WriteString(statusValueStyle.Render(fmt.Sprintf("%d", ds.TotalSyncs)))
		lastSyncStr := ""
		if latest := ds.LatestSync(); !latest.IsZero() {
			lastSyncStr = fmt.Sprintf("; last @ %s", latest.Format("2006-01-02 15:04:05"))
		}
		b.WriteString(statusMutedStyle.Render(fmt.Sprintf(" (%d last hour%s)", ds.SyncsLastHour, lastSyncStr)))
	}
	b.WriteString("\n")

	if ds.AvgSyncTime > 0 {
		b.WriteString(statusLabelStyle.Render("Avg sync time"))
		b.WriteString(statusMutedStyle.Render(status.FormatDurationShort(ds.AvgSyncTime)))
		b.WriteString("\n")
	}

	// sparkline for last 4 hours (48 buckets = 5 min each)
	if len(syncHistory) > 0 {
		timestamps := make([]time.Time, len(syncHistory))
		for i, e := range syncHistory {
			timestamps[i] = e.Time
		}
		b.WriteString(statusLabelStyle.Render("Activity (4h)"))
		b.WriteString(cli.StyleDim.Render(tui.RenderSparkline(timestamps, tui.SparklineBuckets, tui.SparklineWindow)))
		b.WriteString("\n")
		// time markers below sparkline
		b.WriteString(statusLabelStyle.Render(""))
		b.WriteString(cli.StyleDim.Render(tui.RenderSparklineTimeMarkers()))
		b.WriteString("\n")
	}

	// error info
	if ds.LastError != "" {
		b.WriteString(statusLabelStyle.Render("Last error"))
		b.WriteString(formatValue(ds.LastError, "error"))
		b.WriteString("\n")
	}

	// show workspaces being synced (new unified view)
	// count total workspaces across all types
	totalWorkspaces := 0
	for _, wsList := range ds.Workspaces {
		totalWorkspaces += len(wsList)
	}

	if totalWorkspaces > 0 {
		// extract common git host from any workspace for the header
		syncHost := ""
		for _, wsList := range ds.Workspaces {
			for _, ws := range wsList {
				if h := status.ExtractGitHost(ws.CloneURL); h != "" {
					syncHost = h
					break
				}
			}
			if syncHost != "" {
				break
			}
		}

		b.WriteString("\n")
		b.WriteString(statusLabelStyle.Render("Syncing"))
		if syncHost != "" {
			b.WriteString(statusValueStyle.Render("→ " + syncHost))
		}
		b.WriteString("\n")

		// display in consistent order: ledger first, then team-contexts
		// compute label width: longest label + 2 (indent) + 2 (padding), min 20
		syncLabelWidth := 20
		for _, wsList := range ds.Workspaces {
			for _, ws := range wsList {
				name := ws.Type
				if ws.TeamName != "" {
					name = ws.TeamName
				} else if ws.TeamID != "" {
					name = ws.TeamID
				}
				if w := len(name) + 4; w > syncLabelWidth { // 2 indent + 2 padding
					syncLabelWidth = w
				}
			}
		}
		syncLabel := statusLabelStyle.Width(syncLabelWidth)

		wsOrder := []string{"ledger", "team-context"}
		for _, wsType := range wsOrder {
			workspaces, ok := ds.Workspaces[wsType]
			if !ok || len(workspaces) == 0 {
				continue
			}

			for _, ws := range workspaces {
				label := ws.Type
				if ws.TeamName != "" {
					label = ws.TeamName
				} else if ws.TeamID != "" {
					label = ws.TeamID
				}

				// This block lives under the "Syncing" heading, so the mark
				// reports SYNC state, not merely that the directory exists.
				// A bare ✓ meaning "is a git repo" hid a five-hour
				// team-context sync outage behind a green checkmark while
				// `ox daemon status` correctly showed "not synced".
				b.WriteString(syncLabel.Render("  " + label))
				switch {
				case !ws.Exists:
					b.WriteString(statusWarningStyle.Render("⚠ "))
					if ws.CloneURL != "" {
						b.WriteString(statusMutedStyle.Render(ws.CloneURL))
					} else {
						b.WriteString(statusMutedStyle.Render("not cloned"))
					}
				case ws.LastSync.IsZero():
					b.WriteString(statusWarningStyle.Render("◐ "))
					b.WriteString(statusMutedStyle.Render("not synced"))
				default:
					b.WriteString(statusSuccessStyle.Render("✓ "))
					b.WriteString(statusMutedStyle.Render(status.FormatTimeAgo(ws.LastSync)))
				}
				b.WriteString("\n")

				if ws.LastErr != "" {
					b.WriteString(syncLabel.Render("      Error"))
					b.WriteString(formatValue(ws.LastErr, "error"))
					b.WriteString("\n")
				}
			}
		}
	} else {
		// fall back to legacy display if Workspaces not populated
		// ledger path
		if ds.LedgerPath != "" {
			b.WriteString("\n")
			b.WriteString(statusLabelStyle.Render("Ledger path"))
			b.WriteString(statusMutedStyle.Render(ds.LedgerPath))
			b.WriteString("\n")
		}

		// team contexts from daemon
		if len(ds.TeamContexts) > 0 {
			b.WriteString("\n")
			for _, tc := range ds.TeamContexts {
				label := tc.TeamName
				if label == "" {
					label = tc.TeamID
				}
				b.WriteString(statusLabelStyle.Render(label))
				b.WriteString(statusMutedStyle.Render(tc.Path))
				b.WriteString("\n")

				// sync status with git host
				if !tc.LastSync.IsZero() {
					b.WriteString(statusLabelStyle.Render("  Last sync"))
					b.WriteString(statusMutedStyle.Render(status.FormatTimeAgo(tc.LastSync)))
					b.WriteString("\n")
				}
				if tc.LastErr != "" {
					b.WriteString(statusLabelStyle.Render("  Error"))
					b.WriteString(formatValue(tc.LastErr, "error"))
					b.WriteString("\n")
				}
			}
		}
	}

	return b.String()
}

// renderAgentWorkerLine renders the agent worker status as a single labeled line.
func renderAgentWorkerLine() string {
	var b strings.Builder

	userCfg, _ := config.LoadUserConfig()
	raw := ""
	if userCfg != nil {
		raw = userCfg.GetAgentWorkerAgent()
	}

	if raw == "none" {
		b.WriteString(statusLabelStyle.Render("Summarizer"))
		b.WriteString(statusMutedStyle.Render("disabled"))
		b.WriteString("\n")
		return b.String()
	}

	resolved := agentwork.ResolveAgent(raw)
	if resolved == "none" {
		b.WriteString(statusLabelStyle.Render("Summarizer"))
		b.WriteString(statusMutedStyle.Render("none (no agent CLI found)"))
		b.WriteString("\n")
		return b.String()
	}

	u := agentwork.CheckAgentUsability(resolved)

	b.WriteString(statusLabelStyle.Render("Summarizer"))
	if !u.Authenticated {
		b.WriteString(formatValue(fmt.Sprintf("%s (not authenticated)", resolved), "warning"))
	} else {
		source := "auto"
		if raw != "" {
			source = "configured"
		}
		b.WriteString(statusValueStyle.Render(resolved))
		b.WriteString(statusMutedStyle.Render(fmt.Sprintf(" (%s)", source)))
	}
	b.WriteString("\n")
	return b.String()
}

// buildAgentWorkerJSON creates the agent worker JSON for ox status --json.
func buildAgentWorkerJSON() *status.AgentWorkerJSON {
	userCfg, _ := config.LoadUserConfig()
	raw := ""
	if userCfg != nil {
		raw = userCfg.GetAgentWorkerAgent()
	}

	if raw == "none" {
		return &status.AgentWorkerJSON{Agent: "none", Source: "disabled"}
	}

	resolved := agentwork.ResolveAgent(raw)
	source := "auto"
	if raw != "" {
		source = "configured"
	}

	if resolved == "none" {
		return &status.AgentWorkerJSON{Agent: "none", Source: source}
	}

	u := agentwork.CheckAgentUsability(resolved)
	return &status.AgentWorkerJSON{
		Agent:         resolved,
		Source:        source,
		Authenticated: u.Authenticated,
		AuthDetail:    u.AuthDetail,
	}
}

// renderAICoworkersSection renders a one-line summary of active AI coworkers.
// Detail belongs in `ox agent list`.
func renderAICoworkersSection(client *daemon.Client) string {
	if client == nil {
		return ""
	}
	instances, err := client.Instances()
	if err != nil || len(instances) == 0 {
		return ""
	}

	active := 0
	for _, inst := range instances {
		if inst.Status == daemon.StatusActive {
			active++
		}
	}

	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(statusLabelStyle.Render("AI Coworkers"))

	total := len(instances)
	if active == total {
		b.WriteString(formatValue(fmt.Sprintf("%d active", total), "success"))
	} else if active > 0 {
		b.WriteString(formatValue(fmt.Sprintf("%d active, %d idle", active, total-active), "success"))
	} else {
		b.WriteString(formatValue(fmt.Sprintf("%d idle", total), "muted"))
	}
	b.WriteString(statusMutedStyle.Render("  (ox agent list)"))
	b.WriteString("\n")

	return b.String()
}

// renderAgentTasksSection renders a one-line summary of scheduled agent tasks.
// Emits nothing when the queue is empty so it never clutters a clean status.
// Detail belongs in `ox agent <id> tasks list`.
func renderAgentTasksSection(gitRoot string) string {
	ready, inProgress := countAgentTasks(gitRoot)
	if ready == 0 && inProgress == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(statusLabelStyle.Render("Agent Tasks"))
	// pending work is informational, not a "success" state — use a neutral
	// highlight (no ✓ glyph) so "N ready" doesn't read as "N completed".
	switch {
	case ready > 0 && inProgress > 0:
		b.WriteString(formatValue(fmt.Sprintf("%d ready, %d in progress", ready, inProgress), "highlight"))
	case ready > 0:
		b.WriteString(formatValue(fmt.Sprintf("%d ready", ready), "highlight"))
	default:
		b.WriteString(formatValue(fmt.Sprintf("%d in progress", inProgress), "muted"))
	}
	b.WriteString(statusMutedStyle.Render("  (ox agent <id> tasks list)"))
	b.WriteString("\n")
	return b.String()
}

// countAgentTasks returns the ready and in-progress task counts for the repo,
// reconciling stale leases as a side effect of the read. Returns (0, 0) when
// there is no queue or it cannot be read.
func countAgentTasks(gitRoot string) (ready, inProgress int) {
	if gitRoot == "" {
		return 0, 0
	}
	// avoid creating the queue dir as a side effect of a status read
	if !agenttask.QueueExists(gitRoot) {
		return 0, 0
	}
	store, err := agenttask.NewStore(gitRoot)
	if err != nil {
		return 0, 0
	}
	defer store.Close()
	tasks, err := store.ListView(false)
	if err != nil {
		return 0, 0
	}
	for _, t := range tasks {
		switch t.Status {
		case agenttask.StatusReady:
			ready++
		case agenttask.StatusInProgress:
			inProgress++
		}
	}
	return ready, inProgress
}

// countReadyAgentTasks returns the number of ready tasks the given agent type
// may claim. Used by prime to surface scheduled work at session start — the
// universal delivery channel (every adapter runs prime). Best-effort and gated
// on the queue existing so the read never materializes the directory.
func countReadyAgentTasks(gitRoot, agentType string) int {
	if gitRoot == "" || !agenttask.QueueExists(gitRoot) {
		return 0
	}
	store, err := agenttask.NewStore(gitRoot)
	if err != nil {
		return 0
	}
	defer store.Close()
	ready, err := store.ReadyView(agentType)
	if err != nil {
		return 0
	}
	return len(ready)
}

// resolveStatusProject returns the directory whose .sageox/ describes the
// repository status is reporting on, and whether that project is initialized.
//
// The project root is the git root, not the working directory. gitRoot is
// already resolved by walking up, so it is correct from any subdirectory,
// while statting cwd/.sageox reports an initialized project as uninitialized
// from every subdirectory and then recommends `ox init` on a healthy repo.
//
// Outside a git repo there is nothing to walk up to, so status describes the
// directory the user is standing in, as it always has.
func resolveStatusProject(cwd, gitRoot string) (root string, initialized bool) {
	root = gitRoot
	if root == "" {
		root = cwd
	}
	return root, config.IsInitialized(root)
}

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Display SageOx status and directory locations",
	Long: `Display current authentication status, configuration, and data locations.

Shows authentication state, project initialization, ledger/team context sync status,
daemon health, and a tree view of all SageOx directory locations.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		gitRoot := findGitRoot()

		// Get current endpoint - use project config if available
		currentEndpoint := endpoint.GetForProject(gitRoot)
		endpointSlug := endpoint.NormalizeSlug(currentEndpoint)

		var authErr error
		authenticated, err := auth.IsAuthenticatedForEndpoint(currentEndpoint)
		if err != nil {
			// don't bail — show what we can without auth
			authErr = err
			authenticated = false
		}

		// A SAGEOX_TOKEN that fails the local format check is a REFUSAL, not an
		// absence, and the two want different follow-up copy. The `--json`
		// shape needs no new field: the credential resolver reports this as an
		// error, so it lands in auth.error rather than as a bare
		// {"authenticated": false} that reads as "nobody ever logged in".
		_, envTokenState := auth.EnvTokenFor(currentEndpoint)
		envTokenMalformed := envTokenState == auth.EnvTokenMalformed

		// get auth token if authenticated
		var token *auth.StoredToken
		if authenticated {
			token, err = auth.GetTokenForEndpoint(currentEndpoint)
			if err != nil {
				authErr = err
				authenticated = false
			}

			// ensure git credentials are valid (auto-refresh if needed)
			// this is fast (local check) unless credentials need refresh
			_, _ = auth.RefreshGitCredentialsForEndpoint(cmd.Context(), currentEndpoint, false)
		}

		// get config paths
		authFile, err := auth.GetAuthFilePath()
		if err != nil {
			return fmt.Errorf("failed to get auth file path: %w", err)
		}
		userConfigDir := config.GetUserConfigDir()
		authFileExists := false
		if _, err := os.Stat(authFile); err == nil {
			authFileExists = true
		}

		// get working directory
		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("failed to get working directory: %w", err)
		}

		projectRoot, projectInitialized := resolveStatusProject(cwd, gitRoot)

		sageoxDir := filepath.Join(projectRoot, ".sageox")
		var localCfg *config.LocalConfig

		if projectInitialized {
			if gitRoot != "" {
				// load local config for git repos section
				localCfg, err = config.LoadLocalConfig(gitRoot)
				if err != nil {
					return fmt.Errorf("load local config: %w", err)
				}

				// if no ledger path in config, try to get info from cloud API or default path
				if localCfg.Ledger == nil || localCfg.Ledger.Path == "" {
					ledgerPath, _ := ledger.DefaultPath()

					// first check if ledger exists locally at default path
					if ledgerPath != "" && ledger.Exists(ledgerPath) {
						localCfg.Ledger = &config.LedgerConfig{
							Path: ledgerPath,
						}
					} else if authenticated {
						// ledger not cloned yet - get expected info from cloud API
						// so we can show what SHOULD exist even if not cloned
						if ledgerURL := getLedgerRemoteURL(currentEndpoint); ledgerURL != "" {
							if ledgerPath == "" {
								ledgerPath = "(pending clone)"
							}
							localCfg.Ledger = &config.LedgerConfig{
								Path: ledgerPath,
							}
						}
					}
				}
			}
		}

		// fetch repo detail once for both human-readable and JSON output paths
		var repoDetail *api.RepoDetailResponse
		if authenticated && token != nil {
			var projectCfg *config.ProjectConfig
			if gitRoot != "" {
				projectCfg, _ = config.LoadProjectConfig(gitRoot)
			}
			if projectCfg != nil && projectCfg.RepoID != "" {
				client := api.NewRepoClientWithEndpoint(currentEndpoint).WithAuthToken(token.AccessToken)
				repoDetail, _ = client.GetRepoDetail(projectCfg.RepoID)
			}
		}

		// connect to daemon early — needed for project status (code index) and later sections
		var daemonStatus *daemon.StatusData
		var syncHistory []daemon.SyncEvent
		var codeStats *daemon.CodeDBStats
		var client *daemon.Client
		if gitRoot != "" {
			// use longer timeout for status queries — the status handler collects data
			// from multiple subsystems and can exceed 50ms under sync load
			client = daemon.NewClientForCurrentRepoWithTimeout(500 * time.Millisecond)
			if client.Ping() == nil {
				if ds, err := client.Status(); err == nil {
					daemonStatus = ds
					syncHistory, _ = client.SyncHistory()
				}
				if cs, err := client.CodeStatus(); err == nil {
					codeStats = cs
				}
			} else {
				client = nil
			}
		}

		// collect bubbles summary once — used by both JSON and human output.
		// failure of the KB fetch is not allowed to block the rest of status,
		// so collectBubblesSummary swallows errors into Unavailable=true.
		var bubblesSummary statusBubblesSummary
		if gitRoot != "" || projectInitialized {
			bubblesSummary = collectBubblesSummary(statusBubblesFetchForRoot(gitRoot))
		} else {
			// outside a project the KB fetch has nothing useful to say;
			// surface zero rather than "(unavailable)" which would imply
			// a transient error.
			bubblesSummary = statusBubblesSummary{}
		}

		// JSON output mode
		if statusJSONFlag {
			output := buildStatusJSON(authenticated, authErr, token, endpointSlug, authFile, authFileExists,
				userConfigDir, projectRoot, sageoxDir, projectInitialized, localCfg, gitRoot, repoDetail, codeStats,
				daemonStatus, client, bubblesSummary)
			if projectInitialized {
				output.UnrecordedSessions = unrecordedSessions(cmd.Context(), projectRoot, repoDetail != nil && repoDetail.IsReadOnly())
			}
			return cli.PrintJSONTo(os.Stdout, output)
		}

		// Human-readable output mode. --quiet suppresses this whole
		// informational block (nothing here is an error) so
		// `ox status --quiet; echo $?` is scriptable without --json.
		isQuiet := cfg != nil && cfg.Quiet
		if !isQuiet {
			renderStatusHumanOutput(cwd, gitRoot, projectInitialized, localCfg, daemonStatus,
				syncHistory, bubblesSummary, codeStats, client, authFile, userConfigDir, envTokenMalformed, authErr)
			if projectInitialized {
				fmt.Print(renderUnrecordedSessions(unrecordedSessions(cmd.Context(), projectRoot, repoDetail != nil && repoDetail.IsReadOnly())))
			}
		}

		// tips.MaybeShow already takes cfg.Quiet and no-ops accordingly.
		userCfg, _ := config.LoadUserConfig()
		tips.MaybeShow("status", tips.AlwaysShow, cfg.Quiet, !userCfg.AreTipsEnabled(), cfg.JSON)

		// trailing PAT expiry warning — internally suppressed in ephemeral
		// mode, when stderr isn't a TTY, and for never-expires tokens.
		_ = auth.CheckAndWarnExpiry(cmd.Context(), currentEndpoint, os.Stderr)

		// surface daemon health issues (e.g. a wedged session conflict)
		// beyond just `ox agent <id>` — same warnings, same severity
		// thresholds, now visible from a plain `ox status` too.
		emitDaemonIssueWarnings()

		// Exit non-zero when the environment isn't fully set up, so a
		// script can branch on `ox status` alone instead of parsing
		// --json. JSON stays exit-0 (mirrors `ox doctor`): a JSON
		// consumer branches on the auth/project fields in the payload,
		// not the process exit code.
		if cfg == nil || !cfg.JSON {
			return statusExitError(authenticated, projectInitialized, authErr)
		}
		return nil
	},
}

// statusExitError reports why `ox status` (non-JSON) should exit non-zero:
// unauthenticated and/or an uninitialized project. Returns nil once both are
// satisfied — the only state a script should treat as "everything is fine".
//
// authErr distinguishes "the endpoint never answered" from "no credential" —
// same split authFollowUpHint makes for the human-readable hint just above,
// and for the same reason: telling a script to `ox login` when the real
// problem is a VPN/proxy/DNS fault is wrong advice, not just wrong tone.
func statusExitError(authenticated, projectInitialized bool, authErr error) error {
	unreachable := !authenticated && errors.Is(authErr, auth.ErrEndpointUnreachable)
	ep := endpoint.GetForProject(findGitRoot())
	switch {
	case unreachable && !projectInitialized:
		return errkind.Errorf(errkind.NotInitialized, "could not verify authentication (endpoint unreachable) and project not initialized — check connectivity and run `ox init`")
	case unreachable:
		return errkind.Errorf(errkind.Network, "could not verify authentication — endpoint unreachable, check connectivity")
	case !authenticated && auth.EnvTokenIsTeamFamily(ep):
		message := "not authenticated — " + auth.ReauthenticationRemedy(ep)
		if !projectInitialized {
			message += " Then run `ox init`."
		}
		return errkind.Errorf(errkind.NotLoggedIn, "%s", message)
	case !authenticated && !projectInitialized:
		return errkind.Errorf(errkind.NotLoggedIn, "not authenticated and project not initialized — run `ox login` and `ox init`")
	case !authenticated:
		return errkind.Errorf(errkind.NotLoggedIn, "not authenticated — run `ox login`")
	case !projectInitialized:
		return errkind.Errorf(errkind.NotInitialized, "project not initialized — run `ox init`")
	default:
		return nil
	}
}

// renderStatusHumanOutput prints the full human-readable `ox status` body.
// Split out of statusCmd.RunE so --quiet can skip it in one place.
func renderStatusHumanOutput(cwd, gitRoot string, projectInitialized bool,
	localCfg *config.LocalConfig, daemonStatus *daemon.StatusData, syncHistory []daemon.SyncEvent,
	bubblesSummary statusBubblesSummary, codeStats *daemon.CodeDBStats, client *daemon.Client,
	authFile, userConfigDir string, envTokenMalformed bool, authErr error) {
	// Authentication Status - always show, includes endpoint
	fmt.Print(renderAuthStatus(authFile))
	switch authFollowUpHint(envTokenMalformed, authErr, len(auth.GetLoggedInEndpoints())) {
	case authHintUnreachable:
		fmt.Printf("  %s %s\n", statusWarningStyle.Render("⚠ could not reach the endpoint:"), statusMutedStyle.Render("auth state is unverified, not invalid"))
	case authHintRefreshFailed:
		fmt.Printf("  %s %s\n", statusWarningStyle.Render("⚠ token refresh failed:"), statusMutedStyle.Render(auth.ReauthenticationRemedy(endpoint.GetForProject(gitRoot))))
	case authHintLogin:
		// use contextual action hint matching help's visual style
		if ep := endpoint.GetForProject(gitRoot); auth.EnvTokenIsTeamFamily(ep) {
			fmt.Printf("  %s\n", statusMutedStyle.Render(auth.ReauthenticationRemedy(ep)))
		} else {
			cli.PrintActionHint("ox login", "Authenticate with "+cli.Wordmark(), 1)
		}
	}

	configDirSemantic := "error"
	if pathExistsStatus(userConfigDir) {
		configDirSemantic = "success"
	}

	configRows := [][]string{
		{"User config dir", userConfigDir, configDirSemantic},
	}
	fmt.Print(renderTable("Configuration", configRows))

	fmt.Print(renderProjectStatus(cwd, gitRoot, projectInitialized, codeStats))
	if gitRoot != "" && !projectInitialized {
		cli.PrintActionHint("ox init", "Initialize project for AI agent context", 2)
	}
	if gitRoot != "" && projectInitialized && codeStats == nil {
		// no daemon connected — suggest manual indexing
		cli.PrintActionHint("ox code index", "Index repo for local code search", 0)
	}

	// skip ledger/daemon sections when not in a git repo — nothing to show
	if gitRoot != "" {
		// Ledger + Team Context sections — repos from cloud API.
		// Knowledge-bubbles summary is rendered inside renderGitReposSection
		// (just above "Other Team Contexts") so the kb line is the
		// last line of the project-state block, not sandwiched mid-header.
		fmt.Print(renderGitReposSection(localCfg, gitRoot, daemonStatus, bubblesSummary, statusVerboseFlag))

		// show daemon sync section
		fmt.Print(renderDaemonSyncSection(daemonStatus, syncHistory, localCfg, false, projectInitialized))

		// show active AI coworkers with context stats
		fmt.Print(renderAICoworkersSection(client))

		// show pending scheduled agent tasks, if any
		fmt.Print(renderAgentTasksSection(gitRoot))
	}

	// Calm update notice. refreshVersionCacheIfStale does a bounded live
	// check so the notice reaches coworkers who never run the daemon (the
	// daemon is otherwise the only cache writer).
	//
	// One dim line, at most once per release line per day, and only with a
	// human watching. The old block printed a bold "Update available"
	// banner, a hint line, AND an inline "Upgrade ox now?" prompt on every
	// single `ox status` — three interruptions repeating forever for one
	// fact. Dim rather than warning-colored on purpose: an available
	// upgrade is news, not an alarm.
	if vResult := refreshVersionCacheIfStale(6 * time.Hour); vResult != nil {
		now := time.Now()
		if line, due := calmUpdateNoticeDue(now); due {
			fmt.Printf("\n%s\n", cli.StyleDim.Render(
				formatCalmUpdateNotice(vResult.LatestVersion, vResult.CurrentVersion)))
			updatenotice.RecordNotified(line, now)
		}
	}
}

// buildStatusJSON constructs the JSON output structure for ox status --json.
// daemonStatus and daemonClient are pre-fetched from the daemon to avoid a second ping
// that could race with the first (one succeeds, the other times out = contradictory output).
//
// bubblesSummary is the KB-API fetch result. The team_contexts/ledger
// fields are permanent, first-class output — conversation stores are not
// bubbles (ox ADR-028) and never fold into the bubbles field.
func buildStatusJSON(authenticated bool, authErr error, token *auth.StoredToken, endpointSlug, authFile string, authFileExists bool,
	userConfigDir, projectRoot, sageoxDir string, projectInitialized bool, localCfg *config.LocalConfig, gitRoot string,
	repoDetail *api.RepoDetailResponse, codeStats *daemon.CodeDBStats,
	daemonStatus *daemon.StatusData, daemonClient *daemon.Client,
	bubblesSummary statusBubblesSummary) statusJSONOutput {

	output := statusJSONOutput{}

	// repo/team identity from .sageox/config.json — read once and reused
	// below for both ProjectJSON and marking the matching TeamContextJSON
	// entry, so a JSON consumer can detect "bound to a team that isn't in
	// team_contexts" (the account can't see it) without a second lookup.
	var projectCfg *config.ProjectConfig
	if gitRoot != "" {
		projectCfg, _ = config.LoadProjectConfig(gitRoot)
	}

	// bubbles section — real KB-API rows only; team_contexts/ledger below
	// are permanent first-class fields (ox ADR-028), not mirrors of this.
	output.Bubbles = buildBubblesJSON(bubblesSummary)

	// agent-task queue summary — mirror the human one-liner; omit when empty so
	// JSON consumers see the same "silent when empty" behavior.
	if ready, inProgress := countAgentTasks(gitRoot); ready > 0 || inProgress > 0 {
		output.AgentTasks = &status.AgentTasksJSON{Ready: ready, InProgress: inProgress}
	}

	// auth section
	output.Auth = &statusAuthJSON{
		Authenticated: authenticated,
		Endpoint:      endpointSlug,
	}
	if authErr != nil {
		output.Auth.Error = authErr.Error()
	}
	if authenticated && token != nil {
		output.Auth.User = token.UserInfo.Name
		output.Auth.Email = token.UserInfo.Email
		output.Auth.ExpiresAt = &token.ExpiresAt

		// PAT liveness for JSON output
		projectEndpoint := endpoint.GetForProject(gitRoot)
		creds, credErr := gitserver.LoadCredentialsForEndpoint(projectEndpoint)
		if credErr == nil && creds != nil && creds.BearerTokenHash != gitserver.BearerTokenFingerprint(token.AccessToken) {
			valid := false
			output.Auth.GitPATValid = &valid
			output.Auth.GitPATReason = "Git credentials are unverified for the current token; refresh required"
		} else if credErr == nil && creds != nil && creds.Token != "" && !creds.IsExpired() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			liveness := gitserver.ValidatePATLiveness(ctx, creds)
			cancel()
			if !liveness.Valid && !liveness.Skipped {
				if refreshed, refreshErr := auth.RefreshGitCredentialsForEndpoint(context.Background(), projectEndpoint, true); refreshErr == nil {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					liveness = gitserver.ValidatePATLiveness(ctx, refreshed)
					cancel()
				}
			}
			if !liveness.Skipped {
				output.Auth.GitPATValid = &liveness.Valid
				if !liveness.Valid {
					output.Auth.GitPATReason = liveness.Reason + " — " + auth.ReauthenticationRemedy(projectEndpoint)
				}
			}
		}
	}

	// config section
	output.Config = &statusConfigJSON{
		UserConfigDir:  userConfigDir,
		AuthFile:       authFile,
		AuthFileExists: authFileExists,
	}

	// project section
	output.Project = &statusProjectJSON{
		Initialized: projectInitialized,
		Directory:   projectRoot,
	}
	if projectCfg != nil {
		output.Project.RepoID = projectCfg.RepoID
		output.Project.TeamID = projectCfg.TeamID
		output.Project.TeamName = projectCfg.TeamName
	}
	if projectInitialized {
		output.Project.ConfigPath = sageoxDir
		if codeStats != nil {
			ci := &statusCodeIndexJSON{
				Indexed:     codeStats.IndexExists,
				IndexingNow: codeStats.IndexingNow,
				Commits:     codeStats.Commits,
				Blobs:       codeStats.Blobs,
				Symbols:     codeStats.Symbols,
				Error:       codeStats.LastError,
			}
			if !codeStats.LastIndexed.IsZero() {
				ci.LastIndexed = &codeStats.LastIndexed
			}
			output.Project.CodeIndex = ci
		}
	}

	// ledger section
	if localCfg != nil && localCfg.Ledger != nil && localCfg.Ledger.Path != "" {
		repoStatus := getGitRepoStatus(localCfg.Ledger.Path, localCfg.Ledger.LastSync, localCfg.Ledger.HasLastSync())
		output.Ledger = &statusLedgerJSON{
			Configured: true,
			Path:       localCfg.Ledger.Path,
			Exists:     repoStatus.Exists,
			Branch:     repoStatus.Branch,
		}
		if repoStatus.Error != "" {
			output.Ledger.Error = repoStatus.Error
		} else {
			output.Ledger.Status = status.RepoSyncSummary(repoStatus)
			output.Ledger.UnpushedCommits = repoStatus.AheadCount
		}
		// populate visibility/access from repoDetail
		if repoDetail != nil {
			output.Ledger.Visibility = repoDetail.Visibility
			output.Ledger.AccessLevel = repoDetail.AccessLevel
		}
	} else {
		// ledger not configured locally — report provisioning status from API
		output.Ledger = &statusLedgerJSON{Configured: false}
		if repoDetail != nil && repoDetail.Ledger != nil {
			output.Ledger.Status = repoDetail.Ledger.Status
			if repoDetail.Ledger.Message != "" {
				output.Ledger.Error = repoDetail.Ledger.Message
			}
		}
	}

	// team contexts section
	if localCfg != nil && len(localCfg.TeamContexts) > 0 {
		for _, tc := range localCfg.TeamContexts {
			if tc.Path == "" {
				continue
			}
			repoStatus := getGitRepoStatus(tc.Path, tc.LastSync, tc.HasLastSync())
			tcJSON := statusTeamContextJSON{
				TeamID:     tc.TeamID,
				TeamName:   tc.TeamName,
				Path:       tc.Path,
				Exists:     repoStatus.Exists,
				Branch:     repoStatus.Branch,
				IsRepoTeam: projectCfg != nil && tc.TeamID != "" && tc.TeamID == projectCfg.TeamID,
			}
			if repoStatus.Error != "" {
				tcJSON.Error = repoStatus.Error
			} else {
				tcJSON.Status = status.RepoSyncSummary(repoStatus)
				tcJSON.UnpushedCommits = repoStatus.AheadCount
			}
			// sync state staleness
			syncState := daemon.LoadSyncState(tc.Path)
			if !syncState.LastSync.IsZero() {
				ls := syncState.LastSync
				tcJSON.LastSync = &ls
				tcJSON.Stale = syncState.IsStale(daemon.DefaultStalenessThreshold)
			}
			output.TeamContexts = append(output.TeamContexts, tcJSON)
		}
	}

	// daemon section + AI coworkers — use pre-fetched data to avoid a second
	// ping that could race with the first and produce contradictory output
	if gitRoot != "" {
		output.Daemon = &statusDaemonJSON{}
		if daemonStatus != nil {
			output.Daemon.Running = daemonStatus.Running
			output.Daemon.Pid = daemonStatus.Pid
			output.Daemon.UptimeSeconds = int64(daemonStatus.Uptime.Seconds())
			output.Daemon.TotalSyncs = daemonStatus.TotalSyncs
			output.Daemon.SyncsLastHour = daemonStatus.SyncsLastHour
			output.Daemon.LastError = daemonStatus.LastError
		} else {
			// No status reply. A process that is alive but did not answer is
			// still running; reporting running=false sent callers to start a
			// second daemon. Unresponsive says the answer is missing, not why.
			switch daemonGetState() {
			case daemon.DaemonStateRunning, daemon.DaemonStateStuck:
				output.Daemon.Running = true
				output.Daemon.Unresponsive = true
			}
		}
		// agent worker status
		output.Daemon.AgentWorker = buildAgentWorkerJSON()

		if daemonClient != nil {
			// AI coworkers with context stats (per-source split included)
			if instances, err := daemonClient.Instances(); err == nil && len(instances) > 0 {
				for _, inst := range instances {
					output.AICoworkers = append(output.AICoworkers, statusAICoworkerJSON{
						AgentID:               inst.AgentID,
						ContextTokens:         inst.CumulativeContextTokens,
						ContextTokensBySource: inst.CumulativeContextTokensBySource,
						CommandCount:          inst.CommandCount,
						Status:                inst.Status,
						Age:                   status.FormatTimeAgo(inst.LastHeartbeat),
					})
				}
			}
		}
	}

	// Version section — refresh the cache lazily (bounded live check) so
	// daemon-less coworkers still see update availability in JSON output.
	//
	// Deliberately NOT gated by the notice ledger: this is a field a caller
	// explicitly asked for, not an interruption. Nor does it stamp the ledger —
	// a machine reading JSON has not told the human anything.
	currentVersion := strings.TrimPrefix(version.Version, "v")
	vJSON := &statusVersionJSON{Current: currentVersion}
	if vResult := refreshVersionCacheIfStale(6 * time.Hour); vResult != nil {
		vJSON.Latest = vResult.LatestVersion
		vJSON.UpdateAvailable = true
	}
	output.Version = vJSON

	return output
}

// renderAuthStatus renders the authentication status section
// Shows all logged-in endpoints, not just the current one
func renderAuthStatus(authFile string) string {
	var b strings.Builder

	b.WriteString("\n")
	b.WriteString(statusHeaderStyle.Render("Authentication Status"))
	b.WriteString("\n")
	b.WriteString(statusMutedStyle.Render("─────────────────────"))
	b.WriteString("\n")

	// get all logged-in endpoints
	loggedInEndpoints := auth.GetLoggedInEndpoints()

	// SAGEOX_TOKEN's state has to be asked for DIRECTLY rather than inferred
	// from the list above. That list means "endpoints holding a usable
	// credential", so a value that fails the local format check contributes
	// nothing to it — and with no disk login behind it, the endpoint disappears
	// from the list entirely. The operator who exported the token would then
	// read a bare "not logged in": the one diagnosis that never mentions the
	// credential they actually supplied, and the one that sends a CI operator
	// to `ox login`, which cannot help them.
	envEP := auth.EnvTokenEndpoint()
	_, envState := auth.EnvTokenFor(envEP)
	envMalformed := envState == auth.EnvTokenMalformed

	if envMalformed {
		// A disk login for the SAME endpoint is the dangerous shape: the
		// operator believes CI is acting as the credential they named, while
		// every API call, ledger write, and murmur would be attributed to
		// whoever last ran `ox login` on this machine. Report the env value
		// and render nothing that could be mistaken for an active identity.
		shadowsDiskLogin := false
		remaining := loggedInEndpoints[:0:0]
		for _, ep := range loggedInEndpoints {
			if endpoint.NormalizeEndpoint(ep) == endpoint.NormalizeEndpoint(envEP) {
				shadowsDiskLogin = true
				continue
			}
			remaining = append(remaining, ep)
		}
		loggedInEndpoints = remaining
		b.WriteString(renderMalformedEnvToken(envEP, shadowsDiskLogin, authFile))
	}

	if len(loggedInEndpoints) == 0 {
		if !envMalformed {
			b.WriteString(statusLabelStyle.Render("Status"))
			b.WriteString(statusErrorStyle.Render("✗ not logged in"))
			b.WriteString("\n")
		}
		return b.String()
	}

	// show each logged-in endpoint with its details
	for i, ep := range loggedInEndpoints {
		epToken, _ := auth.GetTokenForEndpoint(ep)
		epSlug := endpoint.NormalizeSlug(ep)

		if i > 0 || envMalformed {
			b.WriteString("\n")
		}

		// A SAGEOX_TOKEN credential (a PAT in CI, a cloud agent, a container)
		// never went through a login, so it carries no UserInfo. Printing the
		// usual "User <name> <email>" line for one renders an empty name and
		// an empty <> next to a green check — worse than saying nothing.
		// Name the credential source instead; that IS the useful fact here.
		envSourced := auth.IsEnvTokenEndpoint(ep)

		// AN ENV TOKEN'S PRESENCE IS NOT EVIDENCE THAT IT WORKS. A disk token
		// was written by a completed login, so "it exists" carries real weight;
		// SAGEOX_TOKEN is just a string someone exported, and a typo'd or
		// revoked one is indistinguishable from a good one without asking the
		// server. Reporting "logged in" for any non-empty value would replace
		// the old lie (a working PAT reported as not-logged-in) with the more
		// dangerous opposite — CI that reports healthy auth right up until the
		// first real call 401s. So: validate this one, once, before claiming
		// anything. Introspect calls the single family-agnostic endpoint
		// (session/JWT, personal oxp_, team oxt_ all validate the same way)
		// and caps itself at 5s; its parsed result also tells us WHO the
		// token authenticates as, which the identity rendering below needs.
		envValid := true
		envUnreachable := false
		var envValidErr error
		var introspectResult *auth.IntrospectResult
		if envSourced && epToken != nil {
			introspectResult, envValidErr = auth.Introspect(ep, epToken.AccessToken)
			envValid = envValidErr == nil
			// "The server said no" and "we never got to ask" are different
			// facts with different remedies, and only one of them costs the
			// user a credential rotation.
			envUnreachable = errors.Is(envValidErr, auth.ErrEndpointUnreachable)
		}

		b.WriteString(statusLabelStyle.Render("Endpoint"))
		b.WriteString(statusHighlightStyle.Render(epSlug))
		switch {
		case envSourced && envUnreachable:
			// Deliberately NEITHER verdict. This is the line a human (and the
			// BDD status parser) reads to decide whether the CLI is usable, so
			// it must not carry a ✓ we have not earned — but a ✗ would be an
			// outright false claim about a credential the server never judged.
			b.WriteString(statusWarningStyle.Render(" (? could not verify)"))
		case envSourced && !envValid:
			// Must read as a NEGATIVE auth verdict.
			b.WriteString(statusErrorStyle.Render(" (✗ not authenticated)"))
		default:
			b.WriteString(statusSuccessStyle.Render(" (✓ logged in)"))
		}
		b.WriteString("\n")

		// epToken != nil is part of the condition rather than an implicit
		// invariant carried over from the Introspect block above: the hint
		// below dereferences it, and a nil deref inside `ox status` would take
		// out the command users run precisely when something is already wrong.
		if envSourced && epToken != nil && envUnreachable {
			b.WriteString(statusLabelStyle.Render("Credential"))
			b.WriteString(statusWarningStyle.Render("SAGEOX_TOKEN (env) — could not verify"))
			b.WriteString("\n")
			// Deliberately avoids the word a support ticket would grep for
			// ("rejected"): the server never judged this credential, and the
			// copy must not read as if it had.
			b.WriteString(statusMutedStyle.Render("  the endpoint did not answer, so this token has not been verified"))
			b.WriteString("\n")
			b.WriteString(statusMutedStyle.Render("  either way — check connectivity (VPN, proxy, DNS) and re-run `ox status`"))
			b.WriteString("\n")
			// The transport error goes last and on its own line: it is the only
			// part of this block whose length we do not control (a dial error
			// carries a full URL), and putting it in a labeled row would push
			// every scannable line past the terminal width.
			b.WriteString(statusMutedStyle.Render("  " + envValidErr.Error()))
			b.WriteString("\n")
			continue
		}

		if envSourced && epToken != nil && !envValid {
			b.WriteString(statusLabelStyle.Render("Credential"))
			b.WriteString(statusErrorStyle.Render("SAGEOX_TOKEN (env) rejected"))
			b.WriteString(statusMutedStyle.Render(" — " + envValidErr.Error()))
			b.WriteString("\n")
			// A refused team token (oxt_) isn't a "your PAT expired" situation:
			// `ox login` only ever mints a personal oxp_ token, and the PAT
			// settings page cannot issue a team credential either, so both
			// personal-token defaults send this user down a path that ends
			// nowhere. Point at the CI secret store instead, which is where a
			// team token is actually rotated.
			if strings.HasPrefix(epToken.AccessToken, auth.TeamTokenPrefix) {
				b.WriteString(statusMutedStyle.Render("  this looks like a team token — it may have been revoked or rotated"))
				b.WriteString("\n")
				b.WriteString(statusMutedStyle.Render("  " + auth.ReauthenticationRemedy(ep)))
			} else {
				b.WriteString(statusMutedStyle.Render("  the value in SAGEOX_TOKEN is not a credential this endpoint accepts;"))
				b.WriteString("\n")
				b.WriteString(statusMutedStyle.Render("  mint a fresh PAT at /settings/tokens, or unset it to use ox login"))
			}
			b.WriteString("\n")
			continue
		}

		if epToken != nil {
			b.WriteString(renderIdentity(envSourced, epToken, introspectResult))

			// Auth status. The OAuth access token expires every ~hour and
			// is rotated silently via the refresh token (or Better-Auth
			// session token) — the user does NOT need to re-login when
			// it rotates. Displaying the short access-token expiry here
			// historically confused users into thinking they had to ox
			// login on a near-daily basis. Show the user-meaningful state
			// instead: "auto-refresh enabled" when refresh is available,
			// and only surface a timestamp when re-login is genuinely
			// needed (no refresh token at all).
			hasRefresh := epToken.EffectiveRefreshToken() != ""
			if envSourced {
				// An env token deliberately has no refresh credential — the
				// server returning 401 is what invalidates it (env_token.go).
				// The generic no-refresh branch below would tell the user to
				// "ox login" before a synthetic 24h expiry that means nothing,
				// which is advice that would break their CI.
				b.WriteString(statusLabelStyle.Render("Session"))
				b.WriteString(statusSuccessStyle.Render("✓ env-supplied; no refresh needed"))
				b.WriteString(statusMutedStyle.Render(" (unset SAGEOX_TOKEN to fall back to " + authFile + ")"))
			} else if hasRefresh {
				b.WriteString(statusLabelStyle.Render("Session"))
				b.WriteString(statusSuccessStyle.Render("✓ auto-refresh enabled"))
				if i == 0 {
					b.WriteString(statusMutedStyle.Render(" (" + authFile + ")"))
				}
			} else {
				b.WriteString(statusLabelStyle.Render("Re-login by"))
				b.WriteString(statusErrorStyle.Render(epToken.ExpiresAt.Format("2006-01-02 15:04:05 MST")))
				b.WriteString(statusMutedStyle.Render(" (no refresh token; ox login required when this expires)"))
				if i == 0 {
					b.WriteString(statusMutedStyle.Render(" " + authFile))
				}
			}
			b.WriteString("\n")

			// PAT liveness — probe git server to verify token is accepted
			b.WriteString(statusLabelStyle.Render("Git PAT"))
			creds, credErr := gitserver.LoadCredentialsForEndpoint(ep)
			if credErr != nil || creds == nil || creds.Token == "" {
				b.WriteString(statusMutedStyle.Render("no git credentials"))
			} else if creds.BearerTokenHash != gitserver.BearerTokenFingerprint(epToken.AccessToken) {
				b.WriteString(statusWarningStyle.Render("? refresh required: credentials are unverified for the current token"))
			} else if creds.IsExpired() {
				b.WriteString(statusErrorStyle.Render("✗ expired"))
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				liveness := gitserver.ValidatePATLiveness(ctx, creds)
				cancel()
				if !liveness.Valid && !liveness.Skipped {
					if refreshed, refreshErr := auth.RefreshGitCredentialsForEndpoint(context.Background(), ep, true); refreshErr == nil {
						ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
						liveness = gitserver.ValidatePATLiveness(ctx, refreshed)
						cancel()
					}
				}
				switch {
				case liveness.Valid:
					b.WriteString(statusSuccessStyle.Render("✓ valid"))
				case liveness.Skipped:
					b.WriteString(statusMutedStyle.Render("? " + liveness.Reason))
				default:
					b.WriteString(statusErrorStyle.Render("✗ " + liveness.Reason))
					b.WriteString(statusMutedStyle.Render(" — " + auth.ReauthenticationRemedy(ep)))
				}
			}
			b.WriteString("\n")
		}
	}

	return b.String()
}

// authHint selects the one-line follow-up printed under the auth section.
type authHint int

const (
	// authHintNone: renderAuthStatus already said everything useful.
	authHintNone authHint = iota
	// authHintUnreachable: we could not ask the server anything.
	authHintUnreachable
	// authHintRefreshFailed: the server answered, and the answer was no.
	authHintRefreshFailed
	// authHintLogin: no credential at all.
	authHintLogin
)

// authFollowUpHint decides which follow-up hint (if any) belongs under the auth
// section. Split out because every arm is a wrong-advice bug waiting to happen
// and the surrounding command body is untestable:
//
//   - A malformed SAGEOX_TOKEN gets NO hint: renderAuthStatus already named the
//     variable and gave family-aware guidance, and both `ox login` hints send
//     the operator to a command that cannot mint the credential they supplied —
//     which, in the CI environment SAGEOX_TOKEN exists for, they cannot run at
//     all.
//   - An unreachable endpoint gets a connectivity hint, never "re-authenticate":
//     the server never answered, so prescribing a credential rotation for what
//     is almost always a VPN, proxy, or DNS fault replaces a working credential
//     to fix a network.
func authFollowUpHint(envTokenMalformed bool, authErr error, loggedInEndpoints int) authHint {
	switch {
	case envTokenMalformed:
		return authHintNone
	case errors.Is(authErr, auth.ErrEndpointUnreachable):
		return authHintUnreachable
	case authErr != nil:
		return authHintRefreshFailed
	case loggedInEndpoints == 0:
		return authHintLogin
	default:
		return authHintNone
	}
}

// renderIdentity renders the "who is this credential" line for one endpoint.
//
// Pure and I/O-free on purpose: the identity matrix is (env-sourced or not) ×
// (introspection succeeded, failed, or was never attempted) × (principal kind)
// × (team present or not) × (UserInfo populated or blank), and every cell of it
// used to require a live HTTP server, three environment variables and a
// temporary config dir to reach. Keeping the decision here lets that matrix be
// covered by a table test while the surrounding integration-shaped tests keep
// proving the wiring is real.
//
// tok must be non-nil. ir is nil whenever introspection was not attempted or
// did not return a body.
func renderIdentity(envSourced bool, tok *auth.StoredToken, ir *auth.IntrospectResult) string {
	var b strings.Builder

	switch {
	case envSourced && ir != nil && (ir.PrincipalKind == auth.PrincipalKindTeamService ||
		(ir.Team != nil && ir.Team.TeamID != "")):
		// A team token acts AS THE TEAM, not as a person, and introspection is
		// the only source for "which team" — there was no login step to learn
		// it from. The second clause covers a principal kind we do not
		// recognize: if the server named a team, dropping it would make status
		// tell the operator strictly less than the server did, and the generic
		// branch below reads as "no identity available" rather than "we did not
		// understand the answer".
		teamID := "(unknown team)"
		if ir.Team != nil && ir.Team.TeamID != "" {
			teamID = ir.Team.TeamID
		}
		b.WriteString(statusLabelStyle.Render("Acting as"))
		b.WriteString(statusHighlightStyle.Render("team " + teamID))
		if ir.Token != nil && ir.Token.Name != "" {
			// Which credential this is, by the name it was minted with — the
			// only handle an operator has for finding it in a secret store.
			b.WriteString(statusMutedStyle.Render(" (" + ir.Token.Name + ")"))
		}
		b.WriteString("\n")

	case envSourced && ir != nil && ir.PrincipalKind == auth.PrincipalKindUser && ir.User != nil &&
		(ir.User.Name != "" || ir.User.Email != ""):
		// An env-sourced token carries no UserInfo (there was no login), so
		// without this branch a response that names a real person still
		// rendered the generic "identity resolved server-side per request".
		// Telling WHO a credential authenticates as is the whole reason status
		// asks the introspection endpoint rather than a bare liveness check.
		name := ir.User.Name
		if name == "" {
			name = ir.User.Email
		}
		b.WriteString(statusLabelStyle.Render("User"))
		b.WriteString(statusHighlightStyle.Render(name))
		if ir.User.Email != "" && ir.User.Email != name {
			b.WriteString(statusMutedStyle.Render(" <" + ir.User.Email + ">"))
		}
		b.WriteString("\n")

	case envSourced && tok.UserInfo.Name == "" && tok.UserInfo.Email == "":
		// Nothing to name: printing "User  <>" next to a green check is worse
		// than saying nothing. Name the credential source, which IS the useful
		// fact here.
		b.WriteString(statusLabelStyle.Render("Credential"))
		b.WriteString(statusHighlightStyle.Render("SAGEOX_TOKEN (env)"))
		b.WriteString(statusMutedStyle.Render(" — identity resolved server-side per request"))
		b.WriteString("\n")

	default:
		b.WriteString(statusLabelStyle.Render("User"))
		b.WriteString(statusHighlightStyle.Render(tok.UserInfo.Name))
		b.WriteString(statusMutedStyle.Render(" <" + tok.UserInfo.Email + ">"))
		b.WriteString("\n")
	}

	return b.String()
}

// renderMalformedEnvToken renders the endpoint block for a SAGEOX_TOKEN that is
// set for this endpoint but failed the local format check.
//
// No identity is rendered here, and that is the point. Falling back to the disk
// login would silently re-attribute every API call, ledger write, and murmur to
// whoever last ran `ox login` on this machine, while status showed a green check
// — so the credential is refused, and the refusal is what gets printed.
func renderMalformedEnvToken(envEP string, shadowsDiskLogin bool, authFile string) string {
	var b strings.Builder

	b.WriteString(statusLabelStyle.Render("Endpoint"))
	b.WriteString(statusHighlightStyle.Render(endpoint.NormalizeSlug(envEP)))
	b.WriteString(statusErrorStyle.Render(" (✗ not authenticated)"))
	b.WriteString("\n")

	b.WriteString(statusLabelStyle.Render("Credential"))
	b.WriteString(statusErrorStyle.Render("SAGEOX_TOKEN (env) failed a local format check"))
	b.WriteString("\n")
	b.WriteString(statusMutedStyle.Render("  the value is a SageOx-family token whose checksum does not match —"))
	b.WriteString("\n")
	b.WriteString(statusMutedStyle.Render("  a truncated paste is the usual cause"))
	b.WriteString("\n")

	if auth.EnvTokenIsTeamFamily(envEP) {
		b.WriteString(statusMutedStyle.Render("  this looks like a team token — re-copy it from your CI secret store;"))
		b.WriteString("\n")
		b.WriteString(statusMutedStyle.Render("  " + auth.ReauthenticationRemedy(envEP)))
	} else {
		b.WriteString(statusMutedStyle.Render("  re-copy the value into SAGEOX_TOKEN, or unset it to fall back to"))
		b.WriteString("\n")
		b.WriteString(statusMutedStyle.Render("  `ox login`"))
	}
	b.WriteString("\n")

	if shadowsDiskLogin {
		// Never name the stored identity here. The operator believes CI is
		// acting as the credential they exported; printing the human it would
		// otherwise fall back to is one glance away from being read as the
		// active principal — which is the substitution this block exists to
		// refuse. The path is enough to find it.
		b.WriteString(statusLabelStyle.Render("Disk login"))
		b.WriteString(statusMutedStyle.Render("present but NOT being used — ox will not authenticate"))
		b.WriteString("\n")
		b.WriteString(statusMutedStyle.Render("  as a principal other than the one you named"))
		b.WriteString("\n")
		b.WriteString(statusMutedStyle.Render("  (" + authFile + ")"))
		b.WriteString("\n")
	}

	return b.String()
}

// renderProjectStatus renders the project status section with tree-like structure.
// gitRoot is empty when not inside a git repository.
func renderProjectStatus(cwd, gitRoot string, initialized bool, codeStats *daemon.CodeDBStats) string {
	var b strings.Builder

	b.WriteString("\n")
	b.WriteString(statusHeaderStyle.Render("Project Status"))
	b.WriteString("\n")
	b.WriteString(statusMutedStyle.Render("──────────────"))
	b.WriteString("\n")

	if gitRoot == "" {
		b.WriteString(statusLabelStyle.Render("Directory"))
		b.WriteString(statusMutedStyle.Render(cwd))
		b.WriteString("\n")
		b.WriteString(statusLabelStyle.Render("Status"))
		b.WriteString(statusErrorStyle.Render("✗ not a git repo"))
		b.WriteString("\n")
		return b.String()
	}

	b.WriteString(statusLabelStyle.Render("Repo directory"))
	b.WriteString(statusMutedStyle.Render(gitRoot))
	b.WriteString("\n")

	b.WriteString(statusLabelStyle.Render("  " + cli.Wordmark() + " state"))
	if initialized {
		b.WriteString(statusMutedStyle.Render("├── .sageox/ dir "))
		b.WriteString(statusSuccessStyle.Render("✓"))
	} else {
		b.WriteString(statusMutedStyle.Render("└── .sageox/ dir "))
		b.WriteString(statusWarningStyle.Render("(not initialized)"))
	}
	b.WriteString("\n")

	// code index status — only show when project is initialized
	if initialized {
		b.WriteString(statusLabelStyle.Render("  Code indexed"))
		switch {
		case codeStats == nil:
			b.WriteString(statusMutedStyle.Render("└── unknown (no daemon)"))
		case codeStats.IndexingNow:
			b.WriteString(statusMutedStyle.Render("└── "))
			b.WriteString(statusWarningStyle.Render("indexing…"))
		case !codeStats.IndexExists:
			// no index yet — daemon auto-indexes on start
			b.WriteString(statusMutedStyle.Render("└── "))
			b.WriteString(statusWarningStyle.Render("pending"))
		case codeStats.LastError != "" && codeStats.Commits == 0:
			// index dir exists but empty — initial index failed, will retry
			b.WriteString(statusMutedStyle.Render("└── "))
			b.WriteString(statusWarningStyle.Render("pending"))
		case codeStats.LastError != "":
			b.WriteString(statusMutedStyle.Render("└── "))
			b.WriteString(statusErrorStyle.Render("error: " + codeStats.LastError))
		default:
			b.WriteString(statusMutedStyle.Render("└── "))
			if !codeStats.LastIndexed.IsZero() {
				b.WriteString(statusSuccessStyle.Render(status.FormatTimeAgo(codeStats.LastIndexed)))
			} else {
				b.WriteString(statusSuccessStyle.Render("✓"))
			}
			// show what sources have been indexed
			var sources []string
			if codeStats.Commits > 0 {
				sources = append(sources, "git history")
			}
			if codeStats.Symbols > 0 {
				sources = append(sources, "symbols")
			}
			if codeStats.PRs > 0 || codeStats.Issues > 0 {
				sources = append(sources, "github")
			}
			if len(sources) > 0 {
				b.WriteString(statusMutedStyle.Render("  (" + strings.Join(sources, ", ") + ")"))
			}
		}
		b.WriteString("\n")
	}

	return b.String()
}

// pathExistsStatus checks if a path exists (for status command)
func pathExistsStatus(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

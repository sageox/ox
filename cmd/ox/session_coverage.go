package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/ephemeral"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/proc"
	"github.com/sageox/ox/internal/selfexec"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/codexpaths"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/sageox/ox/internal/telemetry"
	"github.com/sageox/ox/internal/version"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/sessionsummary"
)

// Session coverage counts the Claude Code and Codex sessions of the last week
// in this repo that ox did not record, and why. A hook that cannot find ox
// sends nothing itself, so the count comes from the session files those tools
// keep, read by whichever ox command does run. Only counts leave the machine.

// sessionCoverageArg, as os.Args[1], makes ox count and exit instead of running
// a command: reading session files takes seconds, and no command waits for it.
const sessionCoverageArg = "__session-coverage"

const (
	sessionCoverageEvent  = "session.coverage"
	sessionCoverageWindow = 7 * 24 * time.Hour
	sessionCoverageEvery  = 24 * time.Hour // between reports of one repo
	sessionCoverageRetry  = time.Hour      // after a count that found nothing
)

// Why a session was not recorded. The first three are the hook's own report.
var sessionCoverageCauses = []string{
	"ox_off_path", "ox_not_installed", "ox_not_found",
	"ox_ran", "hooks_not_installed", "hooks_untrusted", "hooks_blocked", "unknown",
}

// sessionCoverageExecutable is the binary started as the counter. Tests replace
// it, because selfexec.Path refuses to run under go test.
var sessionCoverageExecutable = selfexec.Path

// sessionCoverageStamp is one file per repository, so its worktrees share it.
// Its modification time says when the last count was claimed.
func sessionCoverageStamp(projectRoot string) string {
	return filepath.Join(paths.CacheDir(), "session-coverage", fmt.Sprintf("%x", sha256.Sum256([]byte(getRepoIDOrDefault(projectRoot)))))
}

// startSessionCoverage starts the detached counter when a report is due.
// The caller has checked that usage telemetry is on.
func startSessionCoverage(projectRoot string) {
	if projectRoot == "" || !config.IsInitialized(projectRoot) || ephemeral.IsEphemeral() {
		return
	}
	stamp := sessionCoverageStamp(projectRoot)
	if info, err := os.Stat(stamp); err == nil && time.Since(info.ModTime()) < sessionCoverageEvery {
		return
	}
	exe, err := sessionCoverageExecutable()
	if err != nil {
		return
	}
	// Claimed before starting, so commands running together start one counter.
	if os.MkdirAll(filepath.Dir(stamp), 0o700) != nil || os.WriteFile(stamp, nil, 0o600) != nil {
		return
	}
	now := time.Now()
	if os.Chtimes(stamp, now, now) != nil {
		return
	}
	cmd := exec.Command(exe, sessionCoverageArg)
	cmd.Dir = projectRoot
	proc.Detach(cmd)
	if err := cmd.Start(); err == nil {
		_ = cmd.Process.Release()
	}
}

// runSessionCoverage is the detached counter. It reports nothing to anyone
// watching, because nobody is.
func runSessionCoverage() {
	defer recoverUsageTelemetry()
	root, err := findProjectRoot()
	if err != nil || !config.IsInitialized(root) || !telemetry.Enabled() {
		return
	}
	// With recording off or manual, an unrecorded session is a choice.
	if !config.ResolveSessionRecording(root).IsAuto() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	now := time.Now()
	props, err := countSessionCoverage(ctx, root, now)
	if err != nil || props["sessions"] == 0 {
		retry := now.Add(sessionCoverageRetry - sessionCoverageEvery)
		_ = os.Chtimes(sessionCoverageStamp(root), retry, retry)
		return
	}
	// the count takes a while, and an opt-out made meanwhile holds
	if !telemetry.Enabled() {
		return
	}
	key := "coverage:" + getRepoIDOrDefault(root) + ":" + now.UTC().Format(time.DateOnly)
	captureUsage(root, sessionCoverageEvent, key, now, props)
}

// coverageSession is one session of this repository from the last week.
type coverageSession struct {
	native     nativeimport.Session
	agent      nativeimport.Agent
	started    time.Time
	entrypoint string
	recorded   bool
	imported   bool   // uploaded later by ox session import
	cause      string // why ox did not record it
	short      bool   // not recorded, and too short for ox to keep
}

// scanSessionCoverage lists this repository's sessions of the last week,
// recorded or not, and whether its Ledger is on this machine. Sessions aborted
// by the coworker, shared with another repository, or not kept on purpose are
// left out. settle also leaves out sessions written in the last half hour,
// which may still be running.
func scanSessionCoverage(ctx context.Context, root string, now time.Time, settle bool) ([]coverageSession, bool, error) {
	scope, err := nativeimport.NewScope(root)
	if err != nil {
		return nil, false, err
	}
	since := now.Add(-sessionCoverageWindow)
	start := since
	if initialized := repoInitializedAt(ctx, root); initialized.After(start) {
		start = initialized
	}
	ledgerPath := importLedgerPath(root)
	repoID := getRepoIDOrDefault(root)
	aborted, err := loadAbortRecords(ledgerPath, repoID)
	if err != nil {
		return nil, false, err
	}
	// A large Ledger takes a while to read, and a recording of a recent session
	// is nearly always named recently. This index holds only those; the whole
	// Ledger is read afterwards, and only to check a miss.
	idx, err := buildImportIndexSince(ctx, root, ledgerPath, repoID, since.Add(-sessionCoverageWindow).Format(time.DateOnly))
	if err != nil {
		return nil, false, err
	}
	idx.aborted = aborted

	var found []nativeimport.Session
	for _, agent := range []nativeimport.Agent{nativeimport.AgentClaude, nativeimport.AgentCodex} {
		discovered, err := discoverImportSessions(ctx, importOptions{agent: agent, modifiedSince: since, skipElsewhere: true}, scope, idx.workspaces, &importIgnored{})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr // out of time: report nothing rather than part
		}
		if err != nil {
			continue // one tool's unreadable store must not hide the other's
		}
		for _, d := range discovered {
			if d.problem == "" && !d.session.StartedAt.Before(start) {
				found = append(found, d.session)
			}
		}
	}
	if len(found) == 0 {
		return nil, ledgerPath != "", nil
	}
	asOf := now
	if !settle {
		// Past every quiet period and open turn, so classify reports a session in
		// progress only when an ox recording of it is still running.
		asOf = now.Add(sessionCoverageWindow)
	}
	stateOf := hooksStateNow(root)
	classify := func(idx *importIndex) ([]coverageSession, bool) {
		var sessions []coverageSession
		missed := false
		for _, s := range found {
			c := coverageSession{native: s, agent: s.Agent, started: s.StartedAt, entrypoint: s.Entrypoint}
			switch state, _ := idx.classify(s, asOf); state {
			case stateAborted:
				continue
			case stateInProgress:
				if settle {
					continue
				}
				c.recorded = true // only a recording still running gets here
			case stateRecordedLive:
				c.recorded = true
			case stateAlreadyImported:
				// Imported later is still not recorded when it happened.
				c.recorded = idx.recorded[keyFor(s.Agent, s.NativeID)] != "" || idx.markerMatch(s) != ""
				c.imported = !c.recorded
			}
			if !c.recorded {
				missed = true
				c.cause = unrecordedCause(s, stateOf)
			}
			sessions = append(sessions, c)
		}
		return sessions, missed
	}
	sessions, missed := classify(idx)
	if missed {
		full, err := buildImportIndexSince(ctx, root, ledgerPath, repoID, "")
		if err != nil {
			return nil, false, err
		}
		full.aborted = aborted
		// what the Ledger's history says was discarded, as ox session import reads
		// it; if that cannot be read, say what is known
		if discards, err := ledgerDiscards(ctx, ledgerPath); err == nil {
			full.aborted.merge(discards)
		}
		sessions, _ = classify(full)
	}
	dropped, verdicts := session.DroppedSessions(ledgerPath), loadImportVerdicts(ledgerPath)
	sessions = slices.DeleteFunc(sessions, func(c coverageSession) bool {
		if c.recorded {
			return false
		}
		// ox discarded or deleted its recording, and it has not continued since
		if at, ok := dropped[c.native.NativeID]; ok && !c.native.LastActivity.After(at.Add(time.Minute)) {
			return true
		}
		// ox session import judged it not to be shared
		_, judged := verdicts.lookup(c.native)
		return judged
	})
	markShort(ctx, root, sessions)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, false, ctxErr // out of time: a short check that did not run reads as "keep"
	}
	// ox ran, so it had these and, being this short, threw them away
	sessions = slices.DeleteFunc(sessions, func(c coverageSession) bool { return c.short && c.cause == "ox_ran" })
	return sessions, ledgerPath != "", nil
}

// coverageReadNative reads a native session through its adapter. Tests replace
// it, because they run without the adapter binaries.
var coverageReadNative = readNativeWithAdapter

// markShort notes which unrecorded sessions ox would not have kept. Each read
// starts an adapter, so several run at once.
func markShort(ctx context.Context, root string, sessions []coverageSession) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i := range sessions {
		c := &sessions[i]
		if c.recorded {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			c.short = oxWouldDrop(ctx, root, c.native)
		})
	}
	wg.Wait()
}

// oxWouldDrop applies ox's own rule for a session too short to keep to a native
// session, as ox session import does before uploading one. False when it cannot
// tell.
func oxWouldDrop(ctx context.Context, root string, s nativeimport.Session) bool {
	// Past the trivial length ox keeps a session however little was typed.
	if s.Replies > 0 && s.Messages() > sessionsummary.RichnessMinEntries {
		return false
	}
	defer func() {
		if r := recover(); r != nil { // a reader bug must not take ox status down
			slog.Debug("short session check failed", "panic", r)
		}
	}()
	raw, err := coverageReadNative(ctx, s)
	if err != nil {
		return false
	}
	kept, err := nativeimport.PreviewEntries(root, raw)
	if err != nil {
		return false
	}
	entries := make([]sessionsummary.Entry, len(kept))
	for i, e := range kept {
		entries[i] = sessionsummary.Entry{Type: string(e.Type), Content: e.Content}
	}
	_, brief := sessionsummary.MaybeBuildSkipSummary(entries)
	return brief
}

// countSessionCoverage returns the event's properties: counts, and the
// repository's SageOx IDs.
func countSessionCoverage(ctx context.Context, root string, now time.Time) (map[string]any, error) {
	sessions, ledgerPresent, err := scanSessionCoverage(ctx, root, now, true)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{
		"sessions": 0, "recorded": 0, "unrecorded": 0, "imported": 0,
		"claude_sessions": 0, "claude_unrecorded": 0, "codex_sessions": 0, "codex_unrecorded": 0,
	}
	for _, cause := range sessionCoverageCauses {
		counts["unrecorded_"+cause] = 0
	}
	for _, s := range sessions {
		counts["sessions"]++
		counts[string(s.agent)+"_sessions"]++
		if s.recorded {
			counts["recorded"]++
			continue
		}
		counts["unrecorded"]++
		counts[string(s.agent)+"_unrecorded"]++
		counts["unrecorded_"+s.cause]++
		if s.imported {
			counts["imported"]++
		}
	}

	props := map[string]any{"window_days": int(sessionCoverageWindow.Hours() / 24), "ledger_present": ledgerPresent}
	for name, n := range counts {
		props[name] = n
	}
	if cfg, err := config.LoadProjectConfig(root); err == nil && cfg != nil {
		if cfg.RepoID != "" {
			props["repo_id"] = cfg.RepoID
		}
		if cfg.TeamID != "" {
			props["team_id"] = cfg.TeamID
		}
	}
	return props, nil
}

// unrecordedCause prefers what the session itself shows over the hooks as they
// are now, which the coworker may have changed since.
func unrecordedCause(s nativeimport.Session, stateOf func(nativeimport.Agent) string) string {
	switch {
	case s.NoOx != "":
		return "ox_" + s.NoOx
	case s.OxRan || len(s.Markers) > 0:
		return "ox_ran"
	default:
		return stateOf(s.Agent)
	}
}

// hooksStateNow says, once per tool, why its hooks might leave no trace.
func hooksStateNow(root string) func(nativeimport.Agent) string {
	seen := map[nativeimport.Agent]string{}
	return func(agent nativeimport.Agent) string {
		if state, ok := seen[agent]; ok {
			return state
		}
		state := "unknown"
		switch agent {
		case nativeimport.AgentClaude:
			user, _ := listClaudeHooks()
			if !listProjectClaudeHooks(root)[claudeSessionStart] && !user[claudeSessionStart] {
				state = "hooks_not_installed"
			}
		case nativeimport.AgentCodex:
			state = codexHooksState(root)
		}
		seen[agent] = state
		return state
	}
}

// codexHooksState asks the Codex adapter, which owns where Codex keeps hooks
// and which of them it was told to trust. Blocked hooks are ones trusting
// would not start: turned off, unreadable, or not loaded in this worktree.
func codexHooksState(root string) string {
	adapter, err := resolveExternalAdapter("codex")
	if err != nil {
		return "unknown"
	}
	// Codex reads a linked worktree's project hooks from the main checkout
	hookRoot := codexpaths.ProjectHookRoot(root)
	project, projectErr := adapter.CheckHooks(hookRoot, "project")
	user, userErr := adapter.CheckHooks("", "user")
	if projectErr != nil || userErr != nil {
		return "unknown"
	}
	if !user.Installed {
		if !project.Installed {
			return "hooks_not_installed"
		}
		if hookRoot != root {
			// and only where the worktree has a .codex of its own
			if layer, err := codexpaths.HasProjectLayer(root); err == nil && !layer {
				return "hooks_blocked"
			}
		}
	}
	diagnosis, err := adapter.Diagnose(root, "project", version.Version)
	if err != nil {
		return "unknown"
	}
	return codexReadiness(diagnosis.Issues)
}

// codexReadiness reads the adapter's findings about hooks that are installed.
func codexReadiness(issues []adapterprotocol.DiagnoseIssue) string {
	for _, issue := range issues {
		if !strings.HasPrefix(issue.Slug, "codex:hook-readiness") {
			continue
		}
		_, findings, _ := strings.Cut(issue.Detail, "\n") // the first line is a path
		for _, sign := range []string{"disabled", "Cannot ", ".codex directory"} {
			if strings.Contains(findings, sign) {
				return "hooks_blocked"
			}
		}
		return "hooks_untrusted"
	}
	return "unknown"
}

// projectConfigFiles mark a repository as set up: config.IsInitialized takes
// either.
var projectConfigFiles = []string{".sageox/config.json", ".sageox/config.yaml"}

// repoInitializedAt is when the repository was set up for SageOx. Sessions
// before it were never ox's to record. It is the earlier of the commit that
// added the config, and the config's time when ox first looked: a later write
// to the file, such as ox doctor's, is not when the repository was set up.
func repoInitializedAt(ctx context.Context, root string) time.Time {
	var at time.Time
	args := append([]string{"-C", root, "log", "--diff-filter=A", "--format=%ct", "--"}, projectConfigFiles...)
	out, err := exec.CommandContext(ctx, "git", args...).Output()
	if times := strings.Fields(string(out)); err == nil && len(times) > 0 {
		if seconds, err := strconv.ParseInt(times[len(times)-1], 10, 64); err == nil {
			at = time.Unix(seconds, 0)
		}
	}
	if seen := configFirstSeen(root); !seen.IsZero() && (at.IsZero() || seen.Before(at)) {
		at = seen
	}
	return at
}

// configFirstSeen is the config file's time the first time ox looked, kept on
// this machine. It stays put when the file is rewritten.
func configFirstSeen(root string) time.Time {
	path := sessionCoverageStamp(root) + ".init"
	if data, err := os.ReadFile(path); err == nil {
		if at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data))); err == nil {
			return at
		}
	}
	var at time.Time
	for _, name := range projectConfigFiles {
		if info, err := os.Stat(filepath.Join(root, name)); err == nil && (at.IsZero() || info.ModTime().Before(at)) {
			at = info.ModTime()
		}
	}
	if !at.IsZero() && os.MkdirAll(filepath.Dir(path), 0o700) == nil {
		_ = os.WriteFile(path, []byte(at.UTC().Format(time.RFC3339)), 0o600)
	}
	return at
}

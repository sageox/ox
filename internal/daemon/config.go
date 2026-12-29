// Package daemon provides background sync operations for the ledger.
package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/ephemeral"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/runtime"
)

// cachedWorkspaceID stores the workspace ID computed from CWD on first call.
// This ensures a stable ID even if the daemon's CWD becomes invalid later
// (e.g. tmpdir cleanup on macOS while the daemon is running).
var (
	cachedWorkspaceID     string
	cachedWorkspaceIDOnce sync.Once

	cachedLegacyWorkspaceID     string
	cachedLegacyWorkspaceIDOnce sync.Once
)

// IsDaemonDisabled returns true if the daemon has been explicitly disabled
// via SAGEOX_DAEMON=false, or implicitly disabled because the runtime
// capability probe says the daemon isn't viable here (sandbox with no
// persistent disk, short-lived runner, OX_NO_DAEMON override). The function
// name is kept for caller compatibility — the answer is now derived from
// runtime.Caps().DaemonViable rather than a separate ephemeral check.
//
// SAGEOX_DAEMON=false stays as a deliberate operator off-switch with its
// own name (the daemon can run on a workstation; this lets the operator
// force it off without claiming the env is sandbox-shaped).
func IsDaemonDisabled() bool {
	if strings.ToLower(os.Getenv("SAGEOX_DAEMON")) == "false" {
		return true
	}
	if !runtime.Caps().DaemonViable {
		// keep ephemeral.Reason() in the log line because operators are used
		// to grepping for it; the underlying signal still flows through.
		slog.Debug("daemon disabled by runtime capability", "ephemeral_reason", ephemeral.Reason())
		return true
	}
	return false
}

// Config holds daemon configuration settings.
type Config struct {
	// SyncIntervalRead is how often to pull changes from remote.
	SyncIntervalRead time.Duration

	// TeamContextSyncInterval is how often to sync team context repos.
	TeamContextSyncInterval time.Duration

	// DebounceWindow batches rapid changes before committing.
	DebounceWindow time.Duration

	// InactivityTimeout is how long the daemon waits without activity before exiting.
	// Zero means never exit due to inactivity.
	InactivityTimeout time.Duration

	// VersionCheckInterval is how often to check GitHub for new releases.
	VersionCheckInterval time.Duration

	// GCCheckInterval is how often to check if any workspace needs a reclone GC.
	// The actual GC cadence is per-workspace from gc_interval_days in the manifest.
	GCCheckInterval time.Duration

	// CodeDBCheckInterval is how often to run CheckFreshness to detect new commits
	// (branch switches, manual commits, pulled history). Decoupled from git pull
	// cadence because the dirty overlay (via fsnotify) handles uncommitted file
	// search with ~5s latency — full reindex only needs to catch new commits.
	// Zero disables automatic codedb freshness checks.
	CodeDBCheckInterval time.Duration

	// LedgerCheckInterval is how often to check if the codedb ledger index
	// needs rebuilding (ledger HEAD changed). Independent of ledger pull cadence
	// so ledger index rebuilds don't scale with sync frequency.
	// Zero disables automatic ledger index checks.
	LedgerCheckInterval time.Duration

	// LedgerIndexMinInterval is the minimum idle gap between the end of one full
	// ledger index rebuild and the start of the next. The ledger HEAD moves every
	// few minutes (session drafts, PR syncs) and a rebuild walks every commit, so
	// without a floor the daemon rebuilds back to back. Zero disables the floor.
	LedgerIndexMinInterval time.Duration

	// LedgerIndexRetryDelay is how long to wait before retrying a ledger index
	// build that failed because a pull/repack changed the repository under it.
	// LedgerIndexMaxRetriesPerHour caps those retries; past the cap the build is
	// treated like any failure and the LedgerIndexMinInterval cooldown applies.
	LedgerIndexRetryDelay        time.Duration
	LedgerIndexMaxRetriesPerHour int

	// GitHubSyncInterval is how often to sync PRs/issues from GitHub.
	// Zero disables automatic GitHub sync.
	GitHubSyncInterval time.Duration

	// MurmurNudgeInterval is how often to nudge agents to self-report
	// what they're working on via ox murmur. Minimum 10 minutes.
	// Zero disables nudging (used when murmuring config is "manual").
	MurmurNudgeInterval time.Duration

	// RecordingReminderInterval is how often to remind agents that their
	// session is being recorded. Default 1 hour. Not user-visible in
	// ox config but settable via daemon config for testing (e.g., 1 minute).
	// Zero disables reminders.
	RecordingReminderInterval time.Duration

	// RecordingReminderTick is how often the reminder source checks for
	// agents that need reminding. Default 1 minute. Set lower for testing.
	// Zero uses the source default (1 minute).
	RecordingReminderTick time.Duration

	// SocketCheckInterval is how often the daemon checks the registry to see if
	// its PID is still registered. If a different PID is registered, the daemon
	// assumes it has been superseded and exits gracefully.
	// Zero disables the check.
	SocketCheckInterval time.Duration

	// PendingWorkGracePeriod is the maximum time the daemon stays alive
	// solely for pending work after inactivity timeout is reached.
	// Prevents stuck daemons when finalization hangs.
	PendingWorkGracePeriod time.Duration

	// AutoStart starts daemon on first ox command if true.
	AutoStart bool

	// LedgerPath is the path to the ledger repository.
	LedgerPath string

	// DisposableMachine is the user's disposable_machine setting, read when
	// the daemon starts: this machine runs one job and goes away, keeping only
	// the home directory.
	DisposableMachine bool

	// ProjectRoot is the path to the project root (for loading team contexts).
	ProjectRoot string
}

// DefaultConfig returns the default daemon configuration.
func DefaultConfig() *Config {
	return &Config{
		SyncIntervalRead:             60 * time.Second, // git pull from remote (ledger, team contexts)
		CodeDBCheckInterval:          15 * time.Minute, // full reindex for new commits; dirty overlay handles file edits via fsnotify
		TeamContextSyncInterval:      15 * time.Second,
		DebounceWindow:               500 * time.Millisecond,
		VersionCheckInterval:         30 * time.Minute, // ETag conditional requests make this cheap
		GCCheckInterval:              1 * time.Hour,    // check hourly, actual GC cadence is per-workspace
		LedgerCheckInterval:          15 * time.Minute, // check if ledger index needs rebuild every 15 minutes
		LedgerIndexMinInterval:       30 * time.Minute, // never rebuild more often than this after the previous build ends
		LedgerIndexRetryDelay:        2 * time.Minute,  // retry soon after a pull/repack raced the build
		LedgerIndexMaxRetriesPerHour: 3,                // then fall back to the full cooldown
		GitHubSyncInterval:           15 * time.Minute, // sync PRs/issues every 15 minutes
		MurmurNudgeInterval:          15 * time.Minute, // nudge agents to self-report every 15 minutes
		RecordingReminderInterval:    1 * time.Hour,    // remind agents recording is active
		InactivityTimeout:            1 * time.Hour,    // exit after 1 hour of inactivity
		SocketCheckInterval:          30 * time.Second, // detect socket takeover by new daemon
		PendingWorkGracePeriod:       10 * time.Minute, // max time to stay alive for pending finalization
		AutoStart:                    true,
		LedgerPath:                   "", // resolved at runtime
		ProjectRoot:                  "", // resolved at runtime
	}
}

// WorkspaceID generates a stable identifier for a workspace path.
// Uses SHA256 of the real (symlink-resolved) absolute path, truncated to 8 chars.
// This is the legacy path-based ID, still used for non-initialized repos.
func WorkspaceID(workspacePath string) string {
	absPath, err := filepath.Abs(workspacePath)
	if err != nil {
		absPath = workspacePath
	}
	// resolve symlinks to ensure consistent IDs regardless of how the path was accessed
	realPath, err := filepath.EvalSymlinks(absPath)
	if err == nil {
		absPath = realPath
	}
	hash := sha256.Sum256([]byte(absPath))
	return hex.EncodeToString(hash[:])[:8]
}

// RepoBasedWorkspaceID returns a workspace ID derived from repo_id in .sageox/config.json.
// Multiple clones or worktrees of the same repo produce the same ID, so they
// share a single daemon. Falls back to path-based WorkspaceID if repo_id is unavailable.
func RepoBasedWorkspaceID(projectRoot string) string {
	repoID := config.GetRepoID(projectRoot)
	if repoID == "" {
		return WorkspaceID(projectRoot)
	}
	hash := sha256.Sum256([]byte(repoID))
	return hex.EncodeToString(hash[:])[:8]
}

// CurrentWorkspaceID returns the ID for the current working directory.
// Prefers repo_id-based identity so multiple clones/worktrees of the same repo
// share one daemon. Falls back to path-based ID for non-initialized repos.
// The result is cached on first call so the daemon continues to use the
// correct workspace ID even if its CWD is later deleted (e.g. macOS
// tmpdir cleanup while the daemon is running long-term).
//
// Note: This uses raw os.Getwd() for the direct socket path. Subdirectory
// normalization happens in resolveSocketPath() (registry fallback) and
// findProjectRootForDaemon() (daemon startup CWD), not here, because the
// sync.Once caching makes it unsafe to depend on walk-up discovery in tests.
func CurrentWorkspaceID() string {
	cachedWorkspaceIDOnce.Do(func() {
		cwd, err := os.Getwd()
		if err != nil {
			cachedWorkspaceID = "default"
			return
		}
		cachedWorkspaceID = RepoBasedWorkspaceID(cwd)
		slog.Debug("resolved workspace ID", "workspace_id", cachedWorkspaceID, "cwd", cwd)
	})
	return cachedWorkspaceID
}

// LegacyWorkspaceID returns the old path-based workspace ID for the current working directory.
// Needed for migration: stopping daemons that were started under the old path-hash scheme.
// Cached separately from CurrentWorkspaceID to avoid interference.
func LegacyWorkspaceID() string {
	cachedLegacyWorkspaceIDOnce.Do(func() {
		cwd, err := os.Getwd()
		if err != nil {
			cachedLegacyWorkspaceID = "default"
			return
		}
		cachedLegacyWorkspaceID = WorkspaceID(cwd)
	})
	return cachedLegacyWorkspaceID
}

// SocketPath returns the path to the daemon Unix socket for the current workspace.
func SocketPath() string {
	return SocketPathForWorkspace(CurrentWorkspaceID())
}

// SocketPathForWorkspace returns the socket path for a specific workspace.
func SocketPathForWorkspace(workspaceID string) string {
	return paths.DaemonSocketFile(workspaceID)
}

// StabilizeCWD moves the daemon's working directory to $HOME so that git
// commands don't fail if the original CWD is deleted (e.g. tmpdir cleanup).
// Must be called AFTER CurrentWorkspaceID() has cached the workspace ID.
func StabilizeCWD() {
	// ensure workspace ID is cached before changing CWD
	_ = CurrentWorkspaceID()
	// also cache legacy ID while CWD is still valid
	_ = LegacyWorkspaceID()

	if home, err := os.UserHomeDir(); err == nil {
		_ = os.Chdir(home)
	}
}

// LogPath returns the log the current workspace's daemon writes: of the
// workspace's logs in the persistent and /tmp directories, current and
// rotated, the one written last. When there are none, it returns the
// persistent path, or the /tmp one without a home directory.
// A daemon writes the file it was spawned with, which is not always the
// persistent current log: one that cannot open it falls back to /tmp
// (OpenLog), one spawned by an older ox keeps its /tmp log after re-executing
// a newer binary, and one that sleeps out a restart-loop throttle while
// another start rotates its log writes the rotated generation.
func LogPath() string {
	persistent, temp := logPaths()
	name := filepath.Base(temp)
	latest, dirs := persistent, []string{filepath.Dir(persistent), filepath.Dir(temp)}
	if !filepath.IsAbs(persistent) {
		// no home directory: OpenLog refuses the relative path and uses /tmp
		latest, dirs = temp, dirs[1:]
	}
	var latestMod time.Time
	for _, dir := range dirs {
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			// pruneDaemonLogs' rule, so a lookalike name from another
			// workspace's repo_id cannot count as this workspace's log
			if !strings.HasPrefix(entry.Name(), name) || currentLogName(entry.Name()) != name {
				continue
			}
			// ties keep the earlier candidate: persistent before /tmp, and the
			// current log, which sorts first, before its generations. Stat,
			// not entry.Info: on Windows that is the directory listing's
			// copy, which lags for a file a daemon holds open.
			path := filepath.Join(dir, entry.Name())
			if info, err := os.Stat(path); err == nil && info.ModTime().After(latestMod) {
				latest, latestMod = path, info.ModTime()
			}
		}
	}
	return latest
}

// logPaths returns the current workspace's persistent daemon log and its /tmp
// fallback, both named after config.FindProjectRoot, so a start from a
// subdirectory logs where `ox daemon logs` at the root looks.
func logPaths() (persistent, temp string) {
	return logPathsForRepo(config.FindProjectRoot())
}

func logPathsForRepo(root string) (persistent, temp string) {
	if root == "" {
		root, _ = os.Getwd()
	}
	repoID := config.GetRepoID(root)
	workspaceID := RepoBasedWorkspaceID(root)
	return paths.DaemonLogFile(repoID, workspaceID), paths.TempDaemonLogFile(repoID, workspaceID)
}

// PidPath returns the path to the daemon PID file for the current workspace.
// Note: PID files are NOT used for liveness detection - use file locks instead.
func PidPath() string {
	return PidPathForWorkspace(CurrentWorkspaceID())
}

// PidPathForWorkspace returns the PID path for a specific workspace.
func PidPathForWorkspace(workspaceID string) string {
	return paths.DaemonPidFile(workspaceID)
}

// RegistryPath returns the path to the daemon registry file.
func RegistryPath() string {
	return paths.DaemonRegistryFile()
}

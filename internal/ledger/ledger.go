// Package ledger provides functionality for managing project ledgers.
// A ledger is a sidecar git repository that maintains the team audit trail,
// sessions, and configuration for a given project.
//
// The ledger serves as the single source of truth for:
//   - Agent sessions
//   - Change history
//   - Configuration snapshots
//   - Audit trail for compliance
//
// IMPORTANT: Ledger repositories are provisioned by the cloud server, not created locally.
// The client (ox) only clones and uses ledgers provisioned by the cloud.
//
// SageOx-guided: use 'ox' CLI when planning changes
package ledger

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/kb"
	"github.com/sageox/ox/internal/manifest"
	"github.com/sageox/ox/internal/repotools"
)

// DefaultResolveRules is the canonical set of resolve rules for the ledger:
// the manifest defaults (data/, covering the idempotent import paths) plus
// sessions/.
//
// Why sessions/ auto-resolves: sessions/<id>/meta.json is written by BOTH the
// cloud summarizer and the local CLI, so it conflicts whenever both sides
// touched the same session. With no rule the rebase halts, nothing can resolve
// it, the abort restores the pre-rebase state, and the next attempt fails
// identically — a deterministic wedge that never escalates and never self-heals.
// One ledger sat 341 ahead / 1055 behind for 13 days with 281 such conflicts.
//
// Auto-resolving is acceptable because session artifacts are best-effort or
// regenerable: title/summary/score are AI-generated and rebuildable via
// `ox session regenerate`; entry_count is recomputed on every finalize; and
// produced_commits / linked_prs / linked_issues / produced_plans are documented
// in internal/lfs/meta.go as CACHES whose canonical source lives elsewhere (the
// SageOx-Session commit trailer, the server-side PR reconciler, and each plan's
// provenance.session_id). An imperfect summary beats a ledger that can never
// sync again.
//
// SAFETY: this is only sound because gitutil.ResolveRebaseAcceptTheirs applies
// pointer-wins before its positional rule. Session artifacts frequently conflict
// as hydrated-bytes vs LFS-pointer, and committing the hydrated side breaks every
// future push (.claude/rules/cache-only-design.md). Do not weaken that guard.
//
// NOTE: deliberately scoped to the LEDGER rather than added to
// manifest.DefaultResolveRules, which also backs FallbackConfig() for team
// contexts and project repos — neither has a sessions/ directory.
var DefaultResolveRules = append(
	append([]manifest.ResolveRule{}, manifest.DefaultResolveRules...),
	manifest.ResolveRule{Mode: manifest.ResolveModeAuto, Path: "sessions/"},
)

// AutoResolvePrefixes extracts auto-resolve paths from the default rules.
// Convenience for callers that need a flat []string (e.g., PushOpts).
var AutoResolvePrefixes = manifest.AutoResolvePaths(DefaultResolveRules)

// ErrNotProvisioned indicates the ledger has not been provisioned by cloud and cloned.
var ErrNotProvisioned = errors.New("ledger not provisioned")

// ErrNoRemoteURL indicates Init was called without a remote URL.
// The CLI should not create ledgers locally - only clone from server-provided URLs.
var ErrNoRemoteURL = errors.New("remote URL required: ledgers must be cloned from cloud")

// Ledger represents a project ledger repository.
type Ledger struct {
	// Path is the absolute path to the ledger repository
	Path string

	// RepoID is the unique identifier for the associated project repository
	RepoID string

	// LastSync is the timestamp of the last successful sync with remote
	LastSync time.Time
}

// DefaultPath returns the default ledger path for the current project.
// Uses sibling directory pattern: {project}_sageox/{endpoint}/ledger
// Falls back to legacy path (~/.cache/sageox/context) if not in a git repo.
func DefaultPath() (string, error) {
	return DefaultPathForEndpoint("")
}

// DefaultPathForEndpoint returns the default ledger path for a specific endpoint.
// Uses the user directory with repo ID:
//
//	~/.local/share/sageox/<endpoint_slug>/ledgers/<repo_id>/
//
// If endpointURL is empty, uses the current endpoint from environment or project config.
// Falls back to legacy path (~/.cache/sageox/context) if not in a git repo.
func DefaultPathForEndpoint(endpointURL string) (string, error) {
	// find main project root (resolves through worktrees to ensure shared ledger)
	projectRoot, err := repotools.FindMainRepoRoot(repotools.VCSGit)
	if err == nil && projectRoot != "" {
		// git works — use the git-resolved root (may be the main repo for worktrees)
		return resolveFromProjectRoot(projectRoot, endpointURL)
	}

	// git unavailable (sandbox, broken worktree) — fall back to .sageox/ in CWD
	if cwd, cwdErr := os.Getwd(); cwdErr == nil && config.IsInitialized(cwd) {
		return resolveFromProjectRoot(cwd, endpointURL)
	}

	// not in a SageOx project at all — legacy path
	home, homeErr := os.UserHomeDir()
	if homeErr != nil {
		return "", fmt.Errorf("get home directory: %w", homeErr)
	}

	return filepath.Join(home, ".cache", "sageox", "context"), nil
}

// resolveFromProjectRoot loads project config and computes the ledger path.
func resolveFromProjectRoot(projectRoot, endpointURL string) (string, error) {
	projectCfg, err := config.LoadProjectConfig(projectRoot)
	if err != nil {
		return "", fmt.Errorf("load project config: %w", err)
	}

	repoID := projectCfg.RepoID
	if repoID == "" {
		return "", fmt.Errorf("project config missing repo_id (run 'ox init')")
	}

	ep := endpointURL
	if ep == "" {
		ep = endpoint.GetForProject(projectRoot)
	}

	return config.DefaultLedgerPath(repoID, ep), nil
}

// ConfiguredPath returns the Ledger for an explicit project checkout, using
// its local path when set and otherwise the project's default location.
func ConfiguredPath(projectRoot string) (string, error) {
	local, err := config.LoadLocalConfig(projectRoot)
	if err != nil {
		return "", err
	}
	return local.GetLedgerPath(config.GetRepoID(projectRoot), endpoint.GetForProject(projectRoot)), nil
}

// LegacyPath returns the legacy ledger path for the current project.
// This is used for migration detection when upgrading from the old structure.
// Format: <project_parent>/<repo_name>_sageox_ledger
func LegacyPath() (string, error) {
	projectRoot, err := repotools.FindMainRepoRoot(repotools.VCSGit)
	if err == nil && projectRoot != "" {
		repoName := filepath.Base(projectRoot)
		return config.LegacyLedgerPath(repoName, projectRoot), nil
	}

	// no legacy path available if not in a git repo
	return "", nil
}

// Open opens an existing ledger at the given path.
// Returns ErrNotProvisioned if no ledger exists at the path.
func Open(path string) (*Ledger, error) {
	if path == "" {
		var err error
		path, err = DefaultPath()
		if err != nil {
			return nil, err
		}
	}

	if !Exists(path) {
		return nil, ErrNotProvisioned
	}

	return &Ledger{
		Path: path,
	}, nil
}

// OpenForEndpoint opens an existing ledger for a specific endpoint.
// Returns ErrNotProvisioned if no ledger exists at the resolved path.
func OpenForEndpoint(endpointURL string) (*Ledger, error) {
	path, err := DefaultPathForEndpoint(endpointURL)
	if err != nil {
		return nil, err
	}

	if !Exists(path) {
		return nil, ErrNotProvisioned
	}

	return &Ledger{
		Path: path,
	}, nil
}

// Exists checks if a ledger exists at the given path.
// A ledger exists if the path contains a .git directory.
func Exists(path string) bool {
	if path == "" {
		var err error
		path, err = DefaultPath()
		if err != nil {
			return false
		}
	}

	gitDir := filepath.Join(path, ".git")
	info, err := os.Stat(gitDir)
	if err != nil {
		return false
	}

	return info.IsDir()
}

// ExistsForEndpoint checks if a ledger exists for a specific endpoint.
func ExistsForEndpoint(endpointURL string) bool {
	path, err := DefaultPathForEndpoint(endpointURL)
	if err != nil {
		return false
	}
	return Exists(path)
}

// ExistsAtLegacyPath checks if a ledger exists at the legacy path.
// This is used for migration detection.
func ExistsAtLegacyPath() bool {
	path, err := LegacyPath()
	if err != nil || path == "" {
		return false
	}
	return Exists(path)
}

// GetPath returns the ledger path.
func (l *Ledger) GetPath() string {
	if l == nil {
		return ""
	}
	return l.Path
}

// Status returns the current status of the ledger.
type Status struct {
	// Exists indicates if the ledger is cloned
	Exists bool

	// Path is the ledger path
	Path string

	// HasRemote indicates if a remote is configured
	HasRemote bool

	// SyncedWithRemote indicates if local is up to date with remote
	SyncedWithRemote bool

	// SyncStatus describes the sync state (e.g., "ahead by 3", "behind by 1")
	SyncStatus string

	// PendingChanges is the count of uncommitted changes
	PendingChanges int

	// Error contains any error encountered during status check
	Error string
}

// GetStatus returns the current status of the ledger.
func GetStatus(path string) *Status {
	status := &Status{
		Path: path,
	}

	if path == "" {
		var err error
		path, err = DefaultPath()
		if err != nil {
			status.Error = fmt.Sprintf("get default path: %v", err)
			return status
		}
		status.Path = path
	}

	status.Exists = Exists(path)
	if !status.Exists {
		status.Error = "ledger not provisioned"
		return status
	}

	// check for remote
	cmd := exec.Command("git", "-C", path, "remote")
	output, err := cmd.Output()
	if err != nil {
		status.Error = fmt.Sprintf("check remote: %v", err)
		return status
	}
	status.HasRemote = strings.TrimSpace(string(output)) != ""

	// check sync status if remote exists
	if status.HasRemote {
		checkSyncStatus(path, status)
	}

	// count pending changes
	countPendingChanges(path, status)

	return status
}

// GetStatusForEndpoint returns the current status of the ledger for a specific endpoint.
func GetStatusForEndpoint(endpointURL string) *Status {
	path, err := DefaultPathForEndpoint(endpointURL)
	if err != nil {
		return &Status{
			Error: fmt.Sprintf("get ledger path: %v", err),
		}
	}
	return GetStatus(path)
}

// checkSyncStatus checks the ahead/behind status with remote.
func checkSyncStatus(path string, status *Status) {
	// skip fetch if daemon already fetched recently (prevents redundant network calls)
	if age, ok := gitutil.FetchHeadAge(path); ok && age < gitutil.MinFetchHeadAge {
		// use cached state — daemon keeps ledger current via its sync loop
	} else {
		// fetch with timeout to avoid hanging on network issues. Locked
		// (ADR-030 D1): this is the CLI side of the FETCH_HEAD race — `ox
		// status` fetching concurrently with the daemon's own pull cycle
		// corrupted FETCH_HEAD in the 2026-09-02 incident. The existing
		// 10s ctx already bounds the wait if the daemon holds the lock for
		// a longer pull; on timeout we just fall through to cached state,
		// same as a fetch failure always did.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = gitutil.WithRepoLock(ctx, path, func() error {
			_, err := gitutil.RunGit(ctx, path, "fetch", "--quiet")
			return err
		})
		cancel()
	}

	// check ahead/behind. --no-optional-locks: a plain status takes index.lock to
	// save its refresh, and a daemon pull that meets that lock loses the local
	// changes it was about to re-apply to the stash
	outputStr, err := gitutil.RunGit(context.Background(), path, "--no-optional-locks", "status", "--porcelain", "-b")
	if err != nil {
		status.SyncStatus = "unknown"
		return
	}

	// parse branch line for ahead/behind: ## branch...origin/branch [ahead N, behind M]
	if strings.Contains(outputStr, "[") {
		start := strings.Index(outputStr, "[")
		end := strings.Index(outputStr, "]")
		if start >= 0 && end > start {
			status.SyncStatus = outputStr[start+1 : end]
			status.SyncedWithRemote = false
			return
		}
	}

	status.SyncedWithRemote = true
	status.SyncStatus = "up to date"
}

// countPendingChanges counts uncommitted changes in the ledger.
func countPendingChanges(path string, status *Status) {
	output, err := gitutil.RunGit(context.Background(), path, "status", "--porcelain")
	if err != nil {
		return
	}

	lines := strings.Split(output, "\n")
	for _, line := range lines {
		if line != "" {
			status.PendingChanges++
		}
	}
}

// Init clones a ledger repository from the given remote URL.
// The remoteURL is required - ledgers must be cloned from cloud-provisioned URLs.
// The CLI should never create ledgers locally; only the cloud provisions them.
func Init(path string, remoteURL string) (*Ledger, error) {
	if remoteURL == "" {
		return nil, ErrNoRemoteURL
	}

	if path == "" {
		var err error
		path, err = DefaultPath()
		if err != nil {
			return nil, err
		}
	}

	// create parent directory
	if err := os.MkdirAll(path, 0755); err != nil {
		return nil, fmt.Errorf("create directory: %w", err)
	}

	// clone with sparse checkout from cloud-provisioned URL
	if err := CloneWithSparseCheckout(path, remoteURL); err != nil {
		return nil, fmt.Errorf("clone: %w", err)
	}

	// declare merge=union for KB root metadata files so concurrent
	// writes from server seed, CLI seed, and coworkers don't wedge the
	// ledger on first push. Stored in per-clone .git/info/attributes so
	// nothing enters the working tree. Best-effort: failure here is a
	// degraded mode (rebases may wedge), not a clone failure.
	if _, err := kb.EnsureMergeAttributes(path); err != nil {
		// log via fmt.Fprintln to stderr — slog is not wired into this package
		fmt.Fprintf(os.Stderr, "warning: ledger init: ensure merge attributes: %v\n", err)
	}

	return &Ledger{Path: path}, nil
}

// InitForEndpoint clones a ledger repository for a specific endpoint.
// The remoteURL is required - ledgers must be cloned from cloud-provisioned URLs.
func InitForEndpoint(endpointURL string, remoteURL string) (*Ledger, error) {
	path, err := DefaultPathForEndpoint(endpointURL)
	if err != nil {
		return nil, err
	}
	return Init(path, remoteURL)
}

// CloneWithSparseCheckout clones a remote repo with sparse checkout enabled.
// Only .sync/, sessions/, audit/, recent data/github/, and recent data/murmurs/
// directories are checked out. The assets/ directory and older data are excluded
// to save space. Exported for use by the daemon's GC reclone (fresh clone with
// sparse checkout).
func CloneWithSparseCheckout(path, remoteURL string) error {
	if remoteURL == "" {
		return fmt.Errorf("git clone: remote URL is empty")
	}

	// Validate the URL before it reaches git. remoteURL is sourced from the
	// workspace registry / credentials file, which is attacker-influenceable;
	// without this, an `ext::sh -c '...'` URL would make git fork a shell as the
	// daemon user (RCE). Host allowlist is intentionally empty: ledgers legitimately
	// live on github.com / gitlab.com / self-hosted forges, so we rely on scheme
	// validation here plus HardenedCloneArgs below (two independent defenses).
	// See ADR-022 / security/SECURITY.md (#hunter-cli-input).
	if err := gitutil.ValidateCloneURL(remoteURL, nil, gitserver.TestAllowFileTransport); err != nil {
		return fmt.Errorf("git clone: unsafe remote URL: %w", err)
	}

	// remove existing directory if empty
	entries, _ := os.ReadDir(path)
	if len(entries) == 0 {
		_ = os.Remove(path) // best-effort: git clone needs target to not exist
	}

	// Clone with the ox credential helper installed for this single
	// invocation, then persist the helper into the fresh clone's
	// .git/config (via MigrateLedgerCredentials). Per ox-eeqi this
	// replaces the previous "pre-embed PAT into URL" approach so the
	// cloned origin URL stays bare and credentials live in the OS
	// keychain or 0600 file store.
	helperCmd := gitserver.DefaultHelperCommand()
	gitArgs := []string{
		"-c", "credential.helper=",
		"-c", "credential.helper=" + helperCmd,
	}
	// Disable git's ext:: / file:: transports so a hostile URL can't reach a
	// shell or the local filesystem even if it passed validation.
	gitArgs = append(gitArgs, gitutil.HardenedCloneArgs(gitserver.TestAllowFileTransport)...)
	// "--" guarantees remoteURL is treated as a positional, never a flag.
	gitArgs = append(gitArgs,
		"clone",
		"--config", gitutil.NoAutoMaintenance,
		"--filter=blob:none",
		"--sparse",
		"--",
		remoteURL,
		path,
	)
	cloneCmd := exec.Command("git", gitArgs...)
	if output, err := cloneCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git clone: %w: %s", err, output)
	}

	// Persist the helper into the cloned repo's .git/config so future
	// fetch/push operations use it too. Best-effort: failure here doesn't
	// fail the clone (the daemon startup sweep re-runs the migration).
	if _, err := gitserver.MigrateLedgerCredentials(path, helperCmd); err != nil {
		_ = err
	}

	// configure sparse checkout
	if err := ConfigureSparseCheckout(path); err != nil {
		return fmt.Errorf("configure sparse checkout: %w", err)
	}

	return nil
}

// baseSparseDirs are the ledger directories checked out in full, always —
// as opposed to the data/github and data/murmurs siblings, which are added as
// rolling windows.
//
// data/plans is deliberately unwindowed. Plans are durable artifacts every
// local read path needs (`ox plan list/view/render/backfill-titles`), and they
// are tiny: plan.md + annotations.json + events.jsonl, with the only large
// member (plan.html) LFS-gated above 1 MiB. Omitting it made plans
// effectively WRITE-ONLY — `ox plan save` wrote and pushed a plan directory,
// then the sync scheduler's ~60s ConfigureSparseCheckout refresh deleted it
// from the working tree again, leaving ledgers with dozens of plans on
// origin/main and none on disk. Only dirtyDirsOutsideCone kept a save alive
// long enough to commit at all.
var baseSparseDirs = []string{
	".sageox",
	".sync",
	"sessions",
	"audit",
	"data/plans",
}

// sparseCheckoutDirs is the canonical ledger coverage, including activity windows.
func sparseCheckoutDirs() []string {
	dirs := append([]string{}, baseSparseDirs...)
	dirs = append(dirs, ComputeGitHubDataPaths(DefaultGitHubDataWindowDays)...)
	return append(dirs, ComputeMurmurDataPaths(DefaultMurmurWindowHours)...)
}

// ConfigureSparseCheckout sets up sparse checkout for the ledger.
// Includes: baseSparseDirs, a sliding window of recent GitHub data,
// and a rolling window of recent murmur data (hourly granularity).
// Excludes: assets/ (large files), older data outside the windows.
//
// Called during initial clone (CloneWithSparseCheckout) and by EnableSparseCheckout.
// The daemon and doctor run it on a live clone through RefreshSparseCheckout.
// Future: daemon GC reclone will also call this to reconfigure the sliding window
// on fresh clones, pruning old data/github/ directories outside the 30-day window.
//
// It also turns off symlink checkout first (DisableSymlinks), so every path it
// materializes, and every later pull, arrives as a plain file.
//
// TODO: consolidate with team context sparse checkout (gitserver). Both use similar
// clone/sparse/pull plumbing but different implementations. See team context's
// ComputeSparseSet() and manifest-driven approach vs this static list + sliding window.
func ConfigureSparseCheckout(path string) error {
	return configureSparseCheckout(context.Background(), path)
}

// configureSparseCheckout is ConfigureSparseCheckout with ctx bounding the
// git commands that can fetch.
func configureSparseCheckout(ctx context.Context, path string) error {
	if err := DisableSymlinksContext(ctx, path); err != nil {
		return err
	}

	// Only run sparse-checkout init on repos that don't have it yet.
	// Re-running "init --cone" is destructive: it reapplies the cone rules,
	// which deletes untracked files in directories outside the cone (e.g.
	// .sageox/cache/codedb/) before "sparse-checkout set" can protect them.
	// This function is called every ~60s by the sync scheduler to refresh
	// the rolling murmur/github data window — "sparse-checkout set" alone
	// is sufficient for that.
	checkCmd := exec.Command("git", "-C", path, "config", "--type=bool", "--get", "core.sparseCheckout")
	if out, err := checkCmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "true" {
		if output, err := gitutil.RunGit(ctx, path, append(gitutil.GitHTTPTimeoutFlags(), "sparse-checkout", "init", "--cone")...); err != nil {
			return fmt.Errorf("sparse-checkout init: %w: %s", err, output)
		}
	}

	// base directories always included
	dirs := sparseCheckoutDirs()

	// protect staged/dirty files: "sparse-checkout set" removes tracked files
	// outside the cone from the working tree. If the CLI has staged files in a
	// directory not in our computed set (e.g. data/linear/, data/custom/), those
	// files would be deleted from disk before the CLI commits+pushes.
	// Detect such directories and include them in the cone.
	dirs = append(dirs, dirtyDirsOutsideCone(path, dirs)...)

	// runtime guard: .sageox MUST be in the sparse-checkout set.
	// without it, git sparse-checkout set deletes .sageox/cache/ (codedb, etc.)
	if err := validateSparseCheckoutDirs(dirs); err != nil {
		return err
	}

	// set directories to include (excludes everything else like assets/).
	// In a blobless clone, checking out the paths a cone adds fetches their
	// blobs, and RefreshSparseCheckout holds the repo lock for this, so a
	// stalled fetch must fail (GitHTTPTimeoutFlags) rather than hold it.
	args := append(gitutil.GitHTTPTimeoutFlags(), "sparse-checkout", "set")
	if output, err := gitutil.RunGit(ctx, path, append(args, dirs...)...); err != nil {
		return fmt.Errorf("sparse-checkout set: %w: %s", err, output)
	}

	// configure pull strategy to use rebase (avoids merge commits, cleaner history)
	configCmd := exec.Command("git", "-C", path, "config", "pull.rebase", "true")
	if output, err := configCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("config pull.rebase: %w: %s", err, output)
	}

	return nil
}

// RefreshSparseCheckout runs ConfigureSparseCheckout under gitutil.WithRepoLock,
// which CommitLedgerSnapshot callers hold from their first git add through the
// commit. `git sparse-checkout` rewrites the index, so a refresh outside the
// lock can fail such a commit on index.lock and leave its files uncommitted.
func RefreshSparseCheckout(ctx context.Context, path string) error {
	return gitutil.WithRepoLock(ctx, path, func() error {
		// its own bound, not ctx's: the daemon gives a pull cycle 60s, which
		// would end a first fetch of a large cone on every cycle
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sparseRefreshTimeout)
		defer cancel()
		return configureSparseCheckout(ctx, path)
	})
}

// sparseRefreshTimeout ends a refresh whose fetch never finishes but never
// stalls either, which GitHTTPTimeoutFlags cannot catch: every Ledger write
// waits on the repo lock the refresh holds. A variable so a test can shorten
// it.
var sparseRefreshTimeout = 10 * time.Minute

// DisableSymlinks saves core.symlinks=false so git checks Ledger symlinks out
// as plain files holding the link text. Teammates write this repo, and ox's
// writes into it (plan saves, review records, AGENTS.md) follow a symlink at
// the path they write, so a committed link could aim them outside the Ledger.
// ox never writes a symlink here itself.
//
// Links an older clone already checked out become files holding their
// current link text, so an unchanged one reads as clean and a local retarget
// stays an uncommitted change. The setting is saved last: a failed run
// repeats on the next call.
func DisableSymlinks(path string) error {
	return DisableSymlinksContext(context.Background(), path)
}

// DisableSymlinksContext is DisableSymlinks with ctx bounding its git calls,
// for callers that must not wait on a hung git in the Ledger (daemon setup).
func DisableSymlinksContext(ctx context.Context, path string) error {
	// --local: a global or system core.symlinks=false says nothing about links
	// this clone already checked out, and can be removed later.
	if out, _ := exec.CommandContext(ctx, "git", "-C", path, "config", "--local", "--type=bool", "--get", "core.symlinks").Output(); strings.TrimSpace(string(out)) == "false" {
		return nil
	}
	tracked, err := exec.CommandContext(ctx, "git", "-C", path, "ls-files", "-s", "-z").Output()
	if err != nil {
		return fmt.Errorf("list tracked files: %w", err)
	}
	for _, rec := range strings.Split(string(tracked), "\x00") {
		meta, rel, ok := strings.Cut(rec, "\t") // "<mode> <object> <stage>\t<path>"
		if !ok || !strings.HasPrefix(meta, "120000 ") {
			continue
		}
		full := filepath.Join(path, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if errors.Is(err, os.ErrNotExist) || err == nil && info.Mode()&os.ModeSymlink == 0 {
			continue // outside the sparse cone, deleted, or already a plain file
		}
		// A path Lstat could not inspect still goes to Readlink, which either
		// converts it or fails the run. Skipping it could save the setting with
		// a live link that no later call would look at again.
		target, err := os.Readlink(full)
		if err != nil {
			return fmt.Errorf("read symlink %s: %w", rel, err)
		}
		if err := replaceLinkWithFile(full, target); err != nil {
			return fmt.Errorf("convert symlink %s: %w", rel, err)
		}
	}
	if output, err := exec.CommandContext(ctx, "git", "-C", path, "config", "core.symlinks", "false").CombinedOutput(); err != nil {
		return fmt.Errorf("config core.symlinks: %w: %s", err, output)
	}
	return nil
}

// replaceLinkWithFile swaps the symlink at full for a file holding text.
// rename(2) replaces the link itself; it never writes through it.
func replaceLinkWithFile(full, text string) error {
	tmp, err := os.CreateTemp(filepath.Dir(full), ".ox-symlink-*")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(text)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), full)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// validateSparseCheckoutDirs returns an error if required directories are missing
// from the sparse-checkout set. Defense-in-depth: if .sageox is ever dropped from
// dirs, git sparse-checkout set would silently delete .sageox/cache/ (codedb, etc.).
func validateSparseCheckoutDirs(dirs []string) error {
	for _, d := range dirs {
		if d == ".sageox" {
			return nil
		}
	}
	return fmt.Errorf("BUG: .sageox missing from sparse-checkout dirs; refusing to run git sparse-checkout set")
}

// dirtyDirsOutsideCone returns top-level directories that contain staged or
// modified tracked files but are not already in the cone dirs list.
// This prevents "sparse-checkout set" from deleting files the CLI has staged
// but not yet committed+pushed.
func dirtyDirsOutsideCone(repoPath string, coneDirs []string) []string {
	cmd := exec.Command("git", "-C", repoPath, "status", "--porcelain", "-z")
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return nil
	}
	return parseDirtyDirsFromPorcelain(out, coneDirs)
}

// parseDirtyDirsFromPorcelain extracts top-level directories from NUL-delimited
// "git status --porcelain -z" output that are not already in coneDirs.
//
// Porcelain -z format:
//   - Normal entries:  "XY path\0"
//   - Rename/copy:     "XY new_path\0orig_path\0" (orig_path is a bare token)
func parseDirtyDirsFromPorcelain(porcelainOutput []byte, coneDirs []string) []string {
	// normalize cone dirs by stripping trailing slashes so prefix matching
	// works against path components (e.g. "data/github/2026/03/30/" → "data/github/2026/03/30")
	coneSet := make(map[string]bool, len(coneDirs))
	for _, d := range coneDirs {
		coneSet[strings.TrimRight(d, "/")] = true
	}

	seen := make(map[string]bool)
	var extra []string

	addIfUncovered := func(filePath string) {
		if filePath == "" {
			return
		}
		// check if any path prefix is already covered by a cone entry
		// e.g. for "data/github/2026/03/30/prs.json", check:
		//   "data", "data/github", "data/github/2026", ... "data/github/2026/03/30"
		for i := 0; i < len(filePath); i++ {
			if filePath[i] == '/' {
				if coneSet[filePath[:i]] {
					return
				}
			}
		}
		// check the full path for root-level files or exact matches
		if coneSet[filePath] {
			return
		}
		// not covered — add the first path segment (top-level dir)
		topDir := filePath
		if idx := strings.IndexByte(filePath, '/'); idx > 0 {
			topDir = filePath[:idx]
		}
		if !seen[topDir] {
			seen[topDir] = true
			extra = append(extra, topDir)
		}
	}

	entries := strings.Split(string(porcelainOutput), "\x00")
	expectBarePath := false
	for _, entry := range entries {
		if expectBarePath {
			expectBarePath = false
			addIfUncovered(entry)
			continue
		}
		if len(entry) < 4 {
			continue
		}
		statusX := entry[0]
		filePath := entry[3:] // skip "XY " status prefix
		addIfUncovered(filePath)
		// rename (R) and copy (C) entries emit a second bare path
		if statusX == 'R' || statusX == 'C' {
			expectBarePath = true
		}
	}
	return extra
}

// EnableSparseCheckout enables sparse checkout on an existing ledger.
// This is useful for converting an existing full checkout to sparse.
func (l *Ledger) EnableSparseCheckout() error {
	if l == nil || l.Path == "" {
		return ErrNotProvisioned
	}

	return ConfigureSparseCheckout(l.Path)
}

// DisableSparseCheckout disables sparse checkout, fetching all content.
func (l *Ledger) DisableSparseCheckout() error {
	if l == nil || l.Path == "" {
		return ErrNotProvisioned
	}

	cmd := exec.Command("git", "-C", l.Path, "sparse-checkout", "disable")
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("disable sparse checkout: %w: %s", err, output)
	}

	return nil
}

// AddToSparseCheckout adds additional directories to sparse checkout.
func (l *Ledger) AddToSparseCheckout(dirs ...string) error {
	if l == nil || l.Path == "" {
		return ErrNotProvisioned
	}

	args := append([]string{"-C", l.Path, "sparse-checkout", "add"}, dirs...)
	cmd := exec.Command("git", args...)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("sparse-checkout add: %w: %s", err, output)
	}

	return nil
}

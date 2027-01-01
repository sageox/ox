// session_upload.go handles uploading session artifacts to the ledger.
//
// AUTH MODEL: Upload uses Git PAT only (no OAuth required).
//   - LFS upload: PAT via HTTP Basic auth (getLFSClient)
//   - git push: PAT embedded in remote URL (RefreshRemoteCredentials)
//   - checkUploadAccess: OAuth-based, fail-open, kept for viewer detection only
//
// See docs/specs/session-auth-model.md for the full auth model.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sageox/ox/internal/errkind"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/kb"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/ledger/automerge"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/perf"
	"github.com/sageox/ox/internal/session"
)

// gcSwapWaitBound is how long the CLI will wait for a daemon-side blue-green
// GC rename-swap to clear before proceeding anyway. The swap itself
// (internal/daemon/sync_gc.go) is a couple of os.Rename calls plus removing
// the old clone — near-instant even for a large ledger — so this bounds a
// genuine wait to something that shouldn't be user-visible, without risking
// an indefinite hang if the marker is ever left behind by a daemon crash
// mid-swap (acquireGCLock's own 5-minute stale-lock reclaim is the backstop
// for that; this constant is unrelated and much shorter on purpose).
const (
	gcSwapWaitBound    = 10 * time.Second
	gcSwapPollInterval = 100 * time.Millisecond
)

// waitForGCSwap gives a daemon-side blue-green GC rename-swap a bounded
// chance to finish before the CLI writes directly to ledgerPath.
//
// ledgerMu (internal/daemon/sync_gc.go) serializes the daemon's own pull
// cycle against its GC swap, but it's an in-process sync.Mutex — it cannot
// serialize against the CLI, which runs as a separate OS process
// (.claude/rules/daemon-git.md's daemon-reads/CLI-writes split). Without
// this check, a commitAndPushLedger racing the exact rename-swap window can
// have its writes silently land in what becomes the old clone, which the
// daemon then deletes — a lost commit with no error surfaced anywhere.
//
// ".gc-swap-lock" is written by the daemon immediately before the rename
// and removed immediately after the old clone is cleaned up — a much
// narrower, cross-process-safe signal than the coarse ".gc-lock" that spans
// the daemon's entire (potentially multi-minute) reclone, so this wait
// should resolve in well under a second in the common case. Best-effort:
// if the marker is still present after gcSwapWaitBound, log and proceed
// anyway rather than risk an indefinite hang — this narrows the race window
// close to zero without giving the CLI a new way to hang forever.
func waitForGCSwap(ledgerPath string) {
	waitForGCSwapWithBound(ledgerPath, gcSwapWaitBound, gcSwapPollInterval)
}

// waitForGCSwapWithBound is waitForGCSwap with an injectable bound/poll
// interval so tests can exercise the full wait/timeout behavior without
// blocking for the production 10s bound.
func waitForGCSwapWithBound(ledgerPath string, bound, pollInterval time.Duration) {
	lockPath := ledgerPath + ".gc-swap-lock"
	if _, err := os.Stat(lockPath); err != nil {
		return // common case: no swap in flight
	}

	deadline := time.Now().Add(bound)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(lockPath); err != nil {
			return
		}
		time.Sleep(pollInterval)
	}
	slog.Warn("proceeding with ledger write despite an in-progress GC swap marker",
		"ledger", ledgerPath, "waited", bound)
}

// checkUploadAccess checks if the user has write access to upload sessions.
// Returns api.ErrReadOnly if the user is a viewer on a public repo.
// Returns nil if the user has write access or if access cannot be determined (fail-open).
func checkUploadAccess(projectRoot string) error {
	repoID := config.GetRepoID(projectRoot)
	if repoID == "" {
		return nil
	}

	ep := endpoint.GetForProject(projectRoot)
	token, err := auth.GetTokenForEndpoint(ep)
	if err != nil || token == nil || token.AccessToken == "" {
		return nil // fail-open: can't determine access without auth
	}

	client := api.NewRepoClientWithEndpoint(ep).WithAuthToken(token.AccessToken)

	// try the detailed repo endpoint first
	detail, err := client.GetRepoDetail(repoID)
	if err == nil && detail != nil {
		if detail.IsReadOnly() {
			return api.ErrReadOnly
		}
		return nil
	}

	// fall back to ledger status if GetRepoDetail returned 404 (nil, nil) or errored
	if detail == nil && err == nil {
		status, statusErr := client.GetLedgerStatus(repoID)
		if statusErr == nil && status != nil && status.IsReadOnly() {
			return api.ErrReadOnly
		}
	}

	return nil // fail-open on any error
}

// uploadSessionLFS uploads session content files to LFS blob storage
// and returns the file->FileRef manifest for inclusion in meta.json.
//
// No OAuth needed — LFS upload uses the Git PAT (HTTP Basic auth).
// Access control is enforced at push time by the PAT, not by a pre-check.
func uploadSessionLFS(projectRoot, sessionPath string) (map[string]lfs.FileRef, error) {
	return uploadSessionLFSContext(context.Background(), projectRoot, sessionPath)
}

// A nonempty filenames selection limits upload to those artifacts.
func uploadSessionLFSContext(ctx context.Context, projectRoot, sessionPath string, filenames ...string) (map[string]lfs.FileRef, error) {
	// Every automatic caller (regenerate, migrate, recover, retry) ends here, so
	// this is the one place that keeps a held session's content out of the
	// Ledger (GH #1093). The explicit publish goes through publishSessionLFS.
	if sessionHeldByName(sessionPath) {
		name := filepath.Base(sessionPath)
		return nil, fmt.Errorf("session %s is held on this machine (session_publishing: manual) and was not uploaded; publish it with 'ox session upload %s'", name, name)
	}
	return publishSessionLFSContext(ctx, projectRoot, sessionPath, filenames...)
}

// publishSessionLFS uploads session content for an explicit publish. It honors
// the quarantine but not the hold: 'ox session upload' is how a coworker
// releases a hold.
func publishSessionLFS(projectRoot, sessionPath string) (map[string]lfs.FileRef, error) {
	return publishSessionLFSContext(context.Background(), projectRoot, sessionPath)
}

func publishSessionLFSContext(ctx context.Context, projectRoot, sessionPath string, filenames ...string) (map[string]lfs.FileRef, error) {
	// Every caller ends here, so this is the one place that keeps a
	// quarantined recording's content out of the Ledger.
	if recording, readErr := session.ReadRecordingStateFile(sessionPath); readErr == nil && recording != nil && recording.SourceRejected {
		return nil, fmt.Errorf("session %s is held back for ownership review and was not uploaded; run 'ox agent %s session recover --release-quarantine %s' to re-check it", filepath.Base(sessionPath), recording.AgentID, filepath.Base(sessionPath))
	}
	client, err := getLFSClientContext(ctx, projectRoot)
	if err != nil {
		return nil, fmt.Errorf("create LFS client: %w", err)
	}

	return lfs.UploadSessionFilesContext(ctx, client, sessionPath, slog.Default(), filenames...)
}

// getLFSClient creates an LFS client using project credentials.
// Uses the ledger's Git remote and refreshes credentials when the bearer
// rotates or the server rejects the PAT.
func getLFSClient(projectRoot string) (*lfs.Client, error) {
	return getLFSClientContext(context.Background(), projectRoot)
}

func getLFSClientContext(ctx context.Context, projectRoot string) (*lfs.Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ep := endpoint.GetForProject(projectRoot)
	creds, err := auth.RefreshGitCredentialsForEndpoint(ctx, ep, false)
	if err != nil {
		return nil, fmt.Errorf("load credentials: %w", err)
	}
	if creds == nil {
		return nil, errkind.Errorf(errkind.NotLoggedIn, "no git credentials found. %s", auth.ReauthenticationRemedy(ep))
	}
	if creds.Token == "" {
		return nil, errkind.Errorf(errkind.NotLoggedIn, "git credentials have empty token")
	}

	// derive LFS repo URL from the ledger's local git remote (no API call needed)
	ledgerPath, err := resolveLedgerPath()
	if err != nil {
		return nil, fmt.Errorf("resolve ledger: %w", err)
	}

	repoURL, err := gitserver.GetBareRemoteURL(ledgerPath)
	if err != nil {
		return nil, fmt.Errorf("get ledger remote URL: %w", err)
	}
	if repoURL == "" {
		return nil, fmt.Errorf("ledger has no remote URL configured")
	}

	return lfs.NewClientForEndpoint(ctx, repoURL, ep)
}

// ensureSessionsGitignore delegates to lfs.EnsureSessionsGitignore.
func ensureSessionsGitignore(sessionsDir string) error {
	return lfs.EnsureSessionsGitignore(sessionsDir)
}

// commitAndPushLedger commits meta.json and .gitignore, then pushes to remote.
// Uses pull --rebase with retry to handle concurrent pushes from other team members.
// NEVER uses --force push. Conflicts are resolved via pull --rebase.
//
// # File staging strategy (manifest-driven, with glob fallback)
//
// The set of session-artifact files to stage is derived from meta.Files
// (the canonical manifest in meta.json). Each entry — LFS pointer file or
// git-stored artifact like summary.json — is staged uniformly. This makes
// meta.Files the single source of truth: adding a new session artifact is
// one entry in the manifest, no code drift across upload, commit, redact,
// and doctor paths.
//
// When meta.json is unreadable or its Files map is empty (very legacy
// sessions, or a torn write), we fall back to the historical glob
// (*.jsonl/*.html/*.md). The fallback is the original behavior; it
// preserves backwards compatibility with sessions that predate the
// Storage-tagged manifest. summary.json is also opportunistically staged
// in the fallback path so the redact flow always carries forward.
//
// Uses exec.Command("git") rather than go-git for the same reasons as the daemon
// (see daemon/sync.go doPull): rebase support, process isolation, and lock safety.
// This is a low-volume path (once per session stop), so subprocess overhead is negligible.
// firstUnstageableFileInIndex scans the ledger for anything that must not
// be committed, immediately before a `git commit` with no pathspec — which
// commits the WHOLE staged index, not just the files this call explicitly
// staged. Three things a content-only, caller's-own-files-only check misses:
//
//  1. A conflict shaped as UD/DU (one side deleted the path) carries no
//     "<<<<<<<" text at all — there is no content to scan. Only `git
//     status` reveals it.
//  2. Content already staged by something ELSE before this call ran — e.g.
//     leftover from an interrupted prior operation, or (harmlessly) the
//     root .gitignore / *.rej / *.needs-summary stage-and-untrack side
//     effects EnsureGitignoreBeforeCommit performs outside this call's own
//     file list. Scoping the commit itself to a narrow pathspec instead
//     would silently drop those legitimate side effects rather than catch
//     a real problem, so the check runs against the actual staged diff
//     instead of restricting what gets committed.
//  3. A staged blob whose content has since diverged from the working-tree
//     file at the same path — `git commit` persists the INDEX content, not
//     whatever currently happens to be on disk. Reading the working-tree
//     file here (as an earlier version of this guard did) would miss
//     markers that are still staged if the working-tree copy was cleaned
//     or overwritten afterward. Each staged path is therefore read via
//     `git show :<path>`, the actual blob about to be committed.
//
// Returns the first offending path, or "" if the index is clean. Inspection
// failures on a staged blob are returned as errors (fail closed) rather
// than treated as clean — an unreadable blob is not proof it's safe.
func firstUnstageableFileInIndex(ledgerPath string) (string, error) {
	return firstUnstageableFileInIndexExcluding(ledgerPath, nil)
}

// firstUnstageableFileInIndexExcluding is firstUnstageableFileInIndex with an
// optional predicate for staged paths that will be held out of the commit tree
// (e.g. withheld sessions). Live unmerged entries are never skipped.
func firstUnstageableFileInIndexExcluding(ledgerPath string, skip func(rel string) bool) (string, error) {
	statusOut, err := exec.Command("git", "-C", ledgerPath, "status", "--porcelain=v1").Output()
	if err != nil {
		return "", fmt.Errorf("git status: %w", err)
	}
	if unmerged := parseUnmergedPaths(string(statusOut)); len(unmerged) > 0 {
		return unmerged[0].Path, nil
	}

	// -z (NUL-delimited) is required, not cosmetic: a tab-delimited rename or
	// copy record is status\tsource\tdest — three fields, not two — so a
	// naive line/tab split leaves "source\tdest" glued together as one bogus
	// path and every staged rename/copy makes this function error out on an
	// otherwise-clean commit. -z instead emits a flat NUL-separated token
	// stream per git-diff(1): one status token, then one path token for an
	// ordinary entry or two (source, dest) for R*/C*, with no ambiguity.
	diffOut, err := exec.Command("git", "-C", ledgerPath, "diff", "--cached", "--name-status", "-z").Output()
	if err != nil {
		return "", fmt.Errorf("git diff --cached: %w", err)
	}
	tokens := strings.Split(strings.Trim(string(diffOut), "\x00"), "\x00")
	if len(tokens) == 1 && tokens[0] == "" {
		tokens = nil // nothing staged
	}
	for i := 0; i < len(tokens); {
		status := tokens[i]
		i++
		if i >= len(tokens) {
			break // truncated record; nothing more to read
		}
		rel := tokens[i]
		i++
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			// rename/copy: the token just consumed was the SOURCE path;
			// the destination — what will actually exist post-commit — is
			// the next one.
			if i >= len(tokens) {
				break
			}
			rel = tokens[i]
			i++
		}
		if strings.HasPrefix(status, "D") {
			continue // deleted from the index — no blob left to inspect
		}
		if skip != nil && skip(rel) {
			continue
		}
		// ":./" + path (not a bare ":" + path) is required: git's `:path`
		// colon-syntax is ambiguous with the `:<n>:path` stage-lookup form,
		// so a literal path starting with digits-then-colon (e.g. "1:foo")
		// gets misparsed as "stage 1 of foo" instead of the real path.
		// ":./" pins it as a pathname relative to cwd, never a stage number.
		blob, err := exec.Command("git", "-C", ledgerPath, "show", ":./"+rel).Output()
		if err != nil {
			return "", fmt.Errorf("inspect staged blob %s: %w", rel, err)
		}
		if gitutil.HasConflictMarkersBytes(blob) {
			return rel, nil
		}
	}
	return "", nil
}

// errSessionFilesMoved: between writing a session into the Ledger and taking
// the repo lock to commit it, a concurrent pull's rebase removed its files or
// put its draft back. Nothing was staged; write the files again and retry.
var errSessionFilesMoved = errors.New("the Ledger copy of this session changed while it was being committed")

// commitAndPushLedger commits and pushes a finished session's Ledger files. It
// returns errSessionFilesMoved, with nothing staged, if they are not all there.
func commitAndPushLedger(ledgerPath, sessionName string) error {
	waitForGCSwap(ledgerPath)

	// stage meta.json and .gitignore
	sessionsDir := filepath.Join(ledgerPath, "sessions")
	sessionDir := filepath.Join(sessionsDir, sessionName)

	metaPath := filepath.Join(sessionDir, "meta.json")
	gitignorePath := filepath.Join(sessionsDir, ".gitignore")

	// Hold the repo lock from the first index write through commit, as
	// commitLedgerSnapshot requires: a daemon sync rebase then cannot run under
	// this commit, and this commit cannot move main under the rebase
	// (sageox/ox#1541). pushLedger takes the same non-reentrant lock itself, so
	// it stays outside.
	err := gitutil.WithRepoLock(context.Background(), ledgerPath, func() error {
		// under the lock a rebase in progress is a wedge, and staging into it
		// would mark its conflicts resolved
		if gitutil.IsRebaseInProgress(ledgerPath) {
			return errors.New("committing ledger: repo in broken rebase state (run 'ox doctor --fix')")
		}

		// Read what to stage under the lock too: before it, a pull can have the
		// draft checked out, which would commit the metadata without its pointers.
		filesToAdd, err := finishedSessionFiles(sessionDir, metaPath, gitignorePath)
		if err != nil {
			return err
		}

		clearAbandonedLedgerLocks(ledgerPath)

		// ensure .gitignore is in place before any commit to prevent cache file leakage
		gitserver.EnsureGitignoreBeforeCommit(ledgerPath)

		// --sparse: ledger repos use sparse-checkout (cone mode); this flag
		// prevents git from blocking adds if sparse rules change or edge cases arise
		priorIndex, err := ledgerIndexEntries(ledgerPath, filesToAdd)
		if err != nil {
			return err
		}
		addArgs := append([]string{"-C", ledgerPath, "add", "--sparse"}, filesToAdd...)
		addCmd := exec.Command("git", addArgs...)
		if output, err := addCmd.CombinedOutput(); err != nil {
			restoreLedgerIndex(ledgerPath, filesToAdd, priorIndex)
			return fmt.Errorf("git add failed: %s: %w", string(output), err)
		}

		// Commit the index as an immutable, pre-validated tree snapshot. The old
		// shape (validate the index, then a no-pathspec `git commit` that re-reads the
		// WHOLE index at commit time) left a window where a concurrent daemon
		// `pull --rebase --autostash` could stage an unchecked conflict blob between
		// the check and the commit. commitLedgerSnapshot writes the index to an
		// immutable tree, scans that snapshot, and commits exactly it — so a blob
		// staged after the snapshot is neither vetted-away nor swept in. See #749 and
		// the PR #811 review (validation↔commit TOCTOU).
		if _, err := commitSessionSnapshot(context.Background(), ledgerPath, sessionName, fmt.Sprintf("session: %s", sessionName)); err != nil {
			restoreLedgerIndex(ledgerPath, filesToAdd, priorIndex)
			return fmt.Errorf("committing ledger: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// An identical retry may have no new commit but still owe the remote the
	// pointer commit from a failed push. Always retry publication.
	return pushLedger(context.Background(), ledgerPath)
}

// finishedSessionFiles lists what a finished session stages, or
// errSessionFilesMoved when its metadata is gone or a draft's, or a listed file
// is missing. `git add` of a missing tracked file would stage its deletion.
func finishedSessionFiles(sessionDir, metaPath, gitignorePath string) ([]string, error) {
	if meta, err := lfs.ReadSessionMeta(sessionDir); errors.Is(err, fs.ErrNotExist) || (err == nil && meta.IsDraft()) {
		return nil, fmt.Errorf("%w: no finished meta.json", errSessionFilesMoved)
	}
	files := append([]string{metaPath, gitignorePath}, sessionArtifactsToStage(sessionDir)...)
	for _, path := range files {
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: no %s", errSessionFilesMoved, filepath.Base(path))
		}
	}
	return files, nil
}

// commitUploadedSession runs commit, and when a concurrent pull took the
// session's Ledger files away first, writes them again and retries. meta is the
// metadata the files were written from; its content is already uploaded.
// cacheDir is the recording's own folder. withSummary also rewrites its
// summary.json, which is stored in git and so has no pointer.
func commitUploadedSession(sessionDir, cacheDir string, withSummary bool, meta *lfs.SessionMeta, commit func() error) error {
	const attempts = 3 // each loss needs another pull inside a short window
	for attempt := 1; ; attempt++ {
		err := commit()
		if !errors.Is(err, errSessionFilesMoved) || attempt == attempts {
			return err
		}
		slog.Warn("session files changed before the Ledger commit; writing them again",
			"session", filepath.Base(sessionDir), "attempt", attempt, "error", err)
		// Missing files are also what a delete by the owner looks like.
		if err := refuseDeletedOnServer(cacheDir); err != nil {
			return err
		}
		summaryFrom := ""
		if withSummary {
			summaryFrom = cacheDir
		}
		if err := rewriteUploadedSession(sessionDir, summaryFrom, meta); err != nil {
			return fmt.Errorf("restore session files: %w", err)
		}
	}
}

// nameTakenDuringPush reports that a teammate's clone had already published a
// different session under this name. The push then moved this one to a folder
// named with its ID. The upload stays owed so the retry renames the recording
// too; until then a summary written for it would land on the other session.
func nameTakenDuringPush(sessionDir, sessionID string) error {
	if !session.TakenByAnotherID(sessionDir, sessionID) {
		return nil
	}
	return fmt.Errorf("%w: %s; this session was published under its own ID and the next retry finishes it", errSessionNameTaken, filepath.Base(sessionDir))
}

var errSessionNameTaken = errors.New("session name belongs to another session")

// dropSummaryPromptIfNameTaken withdraws the prompt built before the upload: it
// tells the AI coworker to write this session's summary into a folder that is
// another session's. The retry asks for the summary again.
func dropSummaryPromptIfNameTaken(result *agentSessionResult, uploadErr error) {
	if errors.Is(uploadErr, errSessionNameTaken) || errors.Is(uploadErr, session.ErrLedgerSessionOverwrite) {
		result.SummaryPrompt = ""
	}
}

func rewriteUploadedSession(sessionDir, cacheDir string, meta *lfs.SessionMeta) error {
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return err
	}
	files := meta.Files
	if err := lfs.MutateSessionMeta(context.Background(), sessionDir, func(current *lfs.SessionMeta) (*lfs.SessionMeta, error) {
		if current != nil && !current.IsDraft() {
			files = current.Files // the pointers must match the metadata that stays
			return nil, nil       // still the finished metadata; keep later additions
		}
		return meta, nil
	}); err != nil {
		return err
	}
	if err := ensureSessionsGitignore(filepath.Dir(sessionDir)); err != nil {
		return err
	}
	if summary := filepath.Join(sessionDir, "summary.json"); cacheDir != "" && !fileExists(summary) {
		if err := copyFile(filepath.Join(cacheDir, "summary.json"), summary); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	_, err := lfs.WritePointerFiles(sessionDir, lfs.AssertUploadedManifest(files))
	return err
}

// ledgerIndexEntries records the index entries at paths, in the -z form
// `git update-index --index-info` reads back.
func ledgerIndexEntries(ledgerPath string, paths []string) ([]byte, error) {
	args := append([]string{"-C", ledgerPath, "ls-files", "--stage", "-z", "--"}, paths...)
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return nil, fmt.Errorf("read Ledger index: %w", err)
	}
	return out, nil
}

// restoreLedgerIndex puts the index entries at paths back to prior, as
// recorded by ledgerIndexEntries, so a refused commit neither leaves what it
// staged for the next Ledger commit nor drops changes staged before it. The
// worktree is untouched. Best-effort: the caller is already failing.
func restoreLedgerIndex(ledgerPath string, paths []string, prior []byte) {
	args := append([]string{"-C", ledgerPath, "reset", "-q", "--"}, paths...)
	if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		slog.Warn("unstage refused Ledger commit", "error", err, "output", strings.TrimSpace(string(output)))
		return
	}
	if len(prior) == 0 {
		return
	}
	cmd := exec.Command("git", "-C", ledgerPath, "update-index", "-z", "--index-info")
	cmd.Stdin = bytes.NewReader(prior)
	if output, err := cmd.CombinedOutput(); err != nil {
		slog.Warn("restore Ledger index after refused commit", "error", err, "output", strings.TrimSpace(string(output)))
	}
}

// commitAndPushLedgerWithExtras is a thin compatibility shim around
// commitAndPushLedger, retained for the doctor retry path. Pre-manifest,
// commitAndPushLedger only globbed *.jsonl/*.html/*.md and missed
// summary.json; this helper existed to opt summary.json in. With the
// manifest-driven staging in commitAndPushLedger, summary.json is now
// staged automatically whenever meta.Files records it (which push-summary
// always does). The includeSummary flag is therefore a no-op for new
// sessions; it remains accepted for old call sites and to belt-and-
// suspender any session whose meta.json hasn't been updated yet.
func commitAndPushLedgerWithExtras(ledgerPath, sessionName string, includeSummary bool) error {
	if includeSummary {
		// best-effort: ensure summary.json is registered in the manifest
		// so commitAndPushLedger picks it up even on legacy meta.json.
		sessionDir := filepath.Join(ledgerPath, "sessions", sessionName)
		summaryPath := filepath.Join(sessionDir, "summary.json")
		if info, err := os.Stat(summaryPath); err == nil {
			_ = backfillGitArtifactInMeta(sessionDir, "summary.json", info.Size())
		}
	}
	return commitAndPushLedger(ledgerPath, sessionName)
}

// sessionArtifactsToStage returns the set of session-artifact files (LFS
// pointer files + git-stored artifacts like summary.json) that should be
// staged for commit, derived from meta.Files. Falls back to the historical
// glob (*.jsonl/*.html/*.md) plus opportunistic summary.json when
// meta.json is missing, unreadable, or its Files map is empty — this
// preserves backwards compat with very-legacy sessions and any torn-write
// recovery scenario.
//
// All returned paths are absolute (joined with sessionDir).
func sessionArtifactsToStage(sessionDir string) []string {
	meta, err := lfs.ReadSessionMeta(sessionDir)
	// A draft placeholder contains ONLY meta.json, which every caller stages
	// explicitly. Returning early matters because a draft's Files map is
	// legitimately empty, which would otherwise fall through to the glob
	// fallback below and stage any *.jsonl / *.md in the directory — including
	// a server-authored summary.md, or real raw.jsonl bytes committed as a git
	// blob, which breaks LFS linkage for every future push
	// (.claude/rules/cache-only-design.md).
	if err == nil && meta.IsDraft() {
		return nil
	}
	if err == nil && len(meta.Files) > 0 {
		paths := make([]string, 0, len(meta.Files))
		for name := range meta.Files {
			paths = append(paths, filepath.Join(sessionDir, name))
		}
		return paths
	}

	// fallback: glob the historical artifact extensions and opportunistically
	// pick up summary.json if it exists. Used when meta.json is unreadable
	// or the manifest is empty.
	var paths []string
	for _, pattern := range []string{"*.jsonl", "*.html", "*.md"} {
		matches, _ := filepath.Glob(filepath.Join(sessionDir, pattern))
		paths = append(paths, matches...)
	}
	if summaryPath := filepath.Join(sessionDir, "summary.json"); fileExists(summaryPath) {
		paths = append(paths, summaryPath)
	}
	return paths
}

// backfillGitArtifactInMeta records a git-stored artifact in meta.Files
// for legacy sessions whose manifest predates the Storage tag. Idempotent
// and best-effort; failures are logged at debug only.
//
// Runs the entire read-modify-write under MutateSessionMeta's flock so
// the daemon's concurrent summary write doesn't clobber this artifact
// entry (and vice versa). See ox-e1ot for the failure mode this
// prevents.
func backfillGitArtifactInMeta(sessionDir, filename string, size int64) bool {
	changed := false
	err := lfs.MutateSessionMeta(context.Background(), sessionDir, func(meta *lfs.SessionMeta) (*lfs.SessionMeta, error) {
		if meta == nil {
			return nil, nil // no meta.json yet — skip silently (legacy callers expect best-effort)
		}
		if meta.Files == nil {
			meta.Files = make(map[string]lfs.FileRef)
		}
		if existing, ok := meta.Files[filename]; ok && existing.IsGit() && existing.Size == size {
			return nil, nil // already canonical
		}
		meta.Files[filename] = lfs.NewGitFileRef(size)
		changed = true
		return meta, nil
	})
	if err != nil {
		slog.Debug("backfillGitArtifactInMeta: write meta.json failed", "session", sessionDir, "error", err)
		return false
	}
	return changed
}

// resolveLedgerPath returns the ledger git repo path for the project.
// Uses the existing getLedgerPath() helper, wrapping its result for error handling.
func resolveLedgerPath() (string, error) {
	path := getLedgerPath()
	if path == "" {
		return "", errkind.Errorf(errkind.NotInitialized, "no ledger path found (run 'ox doctor --fix' or wait for daemon to clone)")
	}

	// verify ledger exists on disk
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return "", errkind.Errorf(errkind.NotInitialized, "ledger not found at %s (run 'ox doctor --fix')", path)
	}

	return path, nil
}

// ledgerAutoResolvePrefixes aliases the canonical list from internal/ledger
// for use by the CLI push path.
var ledgerAutoResolvePrefixes = ledger.AutoResolvePrefixes

// pushLedger pushes ledger changes to remote with conflict retry.
// Delegates to gitutil.PushWithRetry with ledger-appropriate options:
// LFS reconciliation, rebase on conflict, auto-resolve for data/github/.
//
// Per-phase timing is captured as nested spans so OX_TRACE=1 / -v shows
// which segment of the push dominates — the secret scan, credential
// refresh, the push itself, or LFS reconcile.
//
// The push ignores its caller's cancellation (a Ctrl-C, a closed review
// page): PushWithRetry's pull rebases the Ledger, and a cancel mid-rebase
// kills git and skips the abort, leaving the clone mid-rebase. Its own
// per-step timeouts still bound it.
// errLedgerLockBusy: the push never started its secret scan because another
// ox process (usually the daemon syncing) held the Ledger lock throughout.
var errLedgerLockBusy = errors.New("another ox process (usually the daemon) held the Ledger lock, so the push did not start; retry, or stop the daemon with 'ox daemon stop' and retry")

// pushRetryBackoff overrides gitutil.PushOpts.RetryBackoff in tests so retry
// loops exercise all attempts without multi-second wall-clock sleeps. Zero
// keeps gitutil's 1s production default.
var pushRetryBackoff time.Duration

// pushLedgerGateTimeout bounds waiting for the repo lock and running the
// pre-push secret gate. Overridden in tests to avoid waiting 2 minutes.
var pushLedgerGateTimeout = lockedCommitTimeout

func pushLedger(ctx context.Context, ledgerPath string) error {
	ctx = context.WithoutCancel(ctx)
	ctx, span := perf.Start(ctx, "pre-push total")
	defer span.End()

	// resolve endpoint once, before entering the push loop.
	// only refresh credentials when we have a real project root —
	// GetForProject("") falls back to Default, which would inject
	// production credentials into a local file:// remote URL.
	// findGitRoot() is CWD-dependent — if the caller isn't in a git repo
	// (e.g., doctor retry from a different dir), this silently returns "".
	_, settingsSpan := perf.Start(ctx, "resolve_push_settings")
	var ep string
	if root := findGitRoot(); root != "" {
		ep = endpoint.GetForProject(root)
	} else {
		slog.Warn("pushLedger: no git root found, credential refresh will be skipped")
	}

	// pre-flight: heal ledger merge=union rules in .git/info/attributes so
	// multi-writer merges work even on ledgers initialized with older CLI
	// versions that lacked this. Per-clone, never enters the working tree.
	// Best-effort: failure here is a degraded mode, not a push failure.
	if changed, err := kb.EnsureMergeAttributes(ledgerPath); err != nil {
		slog.Warn("pushLedger: ensure kb merge attributes failed", "error", err)
	} else if changed {
		slog.Info("healed kb merge attributes", "ledger", ledgerPath)
	}
	settingsSpan.End()

	// Pre-push secret gate (ox-1uss). Scans the commit range that we're about
	// to push for known credential patterns; refuses the push if any are found
	// unless the user has set OX_ALLOW_SECRETS=1. Runs AFTER credential
	// refresh / merge-attribute healing so failures from those don't get
	// confused with a secret-gate refusal; runs BEFORE PushWithRetry so we
	// never send bytes containing detected credentials.
	// The gate can amend the commit it redacts, which moves the branch, so it
	// runs under the repo lock (sageox/ox#1541). PushWithRetry takes the same
	// non-reentrant lock itself, so it stays outside.
	gateCtx, gateSpan := perf.Start(ctx, "secret_gate")
	gateCtx, cancelGate := context.WithTimeout(gateCtx, pushLedgerGateTimeout)
	defer cancelGate()
	gateStarted := false
	if err := gitutil.WithRepoLock(gateCtx, ledgerPath, func() error {
		gateStarted = true
		return runPrePushSecretGate(gateCtx, ledgerPath)
	}); err != nil {
		if !gateStarted && gitutil.IsRepoLockBusy(err) {
			// Without this, a lock held by the daemon reads as a slow secret
			// scan ("context deadline exceeded") and points at the wrong fix.
			err = fmt.Errorf("%w: %w", errLedgerLockBusy, err)
		}
		perf.RecordError(gateSpan, err)
		gateSpan.End()
		perf.RecordError(span, err)
		return err
	}
	gateSpan.End()

	pushCtx, pushSpan := perf.Start(ctx, "git_push")
	err := gitutil.PushWithRetry(pushCtx, ledgerPath, gitutil.PushOpts{
		ImmutablePaths:      true, // the Ledger never renames paths
		AutoResolvePrefixes: ledgerAutoResolvePrefixes,
		RetryBackoff:        pushRetryBackoff,
		PrePush: func(repoPath string) error {
			if ep != "" {
				if err := gitserver.RefreshRemoteCredentials(repoPath, ep); err != nil {
					return fmt.Errorf("credential refresh: %w", err)
				}
			}
			return nil
		},
		ReconcileLFS:          makeLFSReconciler(ep),
		OnUnresolvedConflicts: ledgerLLMResolveHook(),
	})
	if err != nil {
		perf.RecordError(pushSpan, err)
		perf.RecordError(span, err)
	}
	pushSpan.End()
	return err
}

// ledgerLLMResolveHook returns the OnUnresolvedConflicts callback used by
// pushLedger when accept-theirs auto-resolution does not cover every
// conflicted path. Tries the automerge resolver's tiered strategy:
// in-code union, then LLM merge if a model binary is configured.
//
// LLM tier is opt-in via the OX_LLM_MERGE_BIN env var (path to a `claude` /
// `codex` / `gemini` binary). When unset, the hook still runs the in-code
// union tier and reports back; LLM is skipped silently.
func ledgerLLMResolveHook() func(ctx context.Context, repoPath string, paths []string) (bool, error) {
	return func(ctx context.Context, repoPath string, paths []string) (bool, error) {
		llmBin := os.Getenv("OX_LLM_MERGE_BIN")
		r := automerge.New(automerge.Options{
			LLMBinary:    llmBin,
			SafePrefixes: ledgerAutoResolvePrefixes,
			Logger:       slog.Default(),
		})
		resolved, err := r.Resolve(ctx, repoPath)
		switch {
		case err == nil:
			return resolved, nil
		case errors.Is(err, automerge.ErrNoConflicts):
			// nothing to do == nothing to fail. PushWithRetry's caller
			// already saw the conflict; if automerge can't see one anymore
			// it means another tier (or git itself) handled it.
			return true, nil
		case errors.Is(err, automerge.ErrLLMUnavailable):
			// expected when no LLM binary is configured. Lower-tier
			// resolution already ran inside Resolve; we just couldn't
			// escalate further. Surface as info, not warn.
			slog.Info("automerge: llm tier skipped", "reason", "binary not configured", "paths", paths)
			return resolved, nil
		default:
			slog.Warn("automerge: resolve failed", "paths", paths, "error", err)
			return resolved, err
		}
	}
}

// makeLFSReconciler returns a ReconcileLFS callback that strips orphaned LFS
// pointer stubs and squashes unpushed history so the push can succeed.
// Returns nil (no reconciliation) if no endpoint is available.
func makeLFSReconciler(ep string) func(string) (bool, error) {
	if ep == "" {
		return nil
	}
	return func(repoPath string) (bool, error) {
		result, err := lfs.ReconcileUnpushedPointers(
			context.Background(), repoPath, ep, slog.Default())
		if err != nil {
			return false, err
		}
		return result.Changed(), nil
	}
}

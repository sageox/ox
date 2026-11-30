package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/plan"
	"github.com/sageox/ox/internal/proc"
	"github.com/sageox/ox/internal/selfexec"
	"github.com/spf13/cobra"
)

// plan_push_pending.go makes a failed plan commit/push durable instead of a
// log line. Nothing else retries it: the daemon deliberately refuses to push
// while any unpushed commit is not one of its own (daemon-git.md — its pushes
// skip pushLedger's secret gate and LFS reconcile), so a stranded `plan:`
// commit would otherwise wait until some unrelated CLI command happened to
// call pushLedger.
//
// A failure writes a marker under the Ledger clone's .git/ dir: per-clone,
// local-only, and untrackable by construction — unlike .sageox/cache/, whose
// protection depends on .sageox/.gitignore already existing in that clone
// (the same reason the repo lock keys on .git/ox-sync). It is exactly as
// durable as the unpushed commit it describes. `ox agent prime` notices markers and
// spawns a detached `ox plan flush-pending`, which re-runs the commit and
// pushLedger — the full CLI gate stack — and clears each marker on success.

// planPushPendingDir is the marker directory, relative to the Ledger root.
const planPushPendingDir = ledger.PlanPushPendingDir

// planPushFlushTimeout bounds one detached flush. pushLedger retries with
// backoff and may pull-rebase; a few minutes covers a slow remote while
// making sure a wedged network never leaves a stray process behind for long.
const planPushFlushTimeout = 5 * time.Minute

// planReviewPendingDir holds one entry per review operation (a round or a
// resolution) whose record is not yet known to be on the remote, under .git/
// for the same reasons. The plan-dir markers retry an author's whole plan dir;
// these retry exactly one record each and are cleared only by verifying that
// record (see landReviewRecord), never by another operation's success.
const planReviewPendingDir = ledger.PlanReviewPendingDir

// reviewPending is one review operation's recovery entry, removed once its
// record is verified. It holds the exact record bytes, which never change, so
// a retry can publish the record again even when the worktree copy is gone,
// and publishes nothing else. Only PlanDir is rewritten: when a resend finds
// the plan's dir renamed.
type reviewPending struct {
	PlanDir string `json:"plan_dir"` // slash path relative to the Ledger root
	Plan    string `json:"plan"`     // the plan's pln_ id, else its dir name
	Kind    string `json:"kind"`     // round | resolution
	ID      string `json:"id"`       // the operation id
	Path    string `json:"path"`     // the record, relative to the plan dir
	SHA256  string `json:"sha256"`   // of Data
	Data    []byte `json:"data"`
}

// reviewPendingPath is the entry for one operation, keyed by (plan, kind, id).
func reviewPendingPath(ledgerPath, plan, kind, id string) string {
	sum := sha256.Sum256([]byte(plan + "\x00" + kind + "\x00" + id))
	return filepath.Join(ledgerPath, filepath.FromSlash(planReviewPendingDir), hex.EncodeToString(sum[:8])+".json")
}

func (e reviewPending) path(ledgerPath string) string {
	return reviewPendingPath(ledgerPath, e.Plan, e.Kind, e.ID)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// readReviewPending reads one entry. An entry whose bytes no longer hash to
// its recorded SHA-256 is refused: a retry never publishes changed bytes under
// the original operation.
func readReviewPending(path string) (reviewPending, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return reviewPending{}, err
	}
	var e reviewPending
	if err := json.Unmarshal(b, &e); err != nil {
		return reviewPending{}, fmt.Errorf("parse review pending entry %s: %w", path, err)
	}
	switch {
	case e.PlanDir == "" || !filepath.IsLocal(filepath.FromSlash(e.PlanDir)) || e.Path == "" || !filepath.IsLocal(filepath.FromSlash(e.Path)):
		return reviewPending{}, fmt.Errorf("review pending entry %s names no record inside the Ledger", path)
	case sha256Hex(e.Data) != e.SHA256:
		return reviewPending{}, fmt.Errorf("review pending entry %s: its bytes do not hash to its recorded sha256", path)
	}
	return e, nil
}

// writeReviewPending writes an entry atomically and durably: fsync'd temp,
// rename, and an fsync'd directory, whose failure is returned (AtomicWriteBytes
// tolerates it), and .git/ is fsync'd when the directory is new.
func writeReviewPending(path string, e reviewPending) error {
	dir := filepath.Dir(path)
	_, statErr := os.Stat(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create review pending dir: %w", err)
	}
	if errors.Is(statErr, os.ErrNotExist) {
		if err := syncDir(filepath.Dir(dir)); err != nil {
			return fmt.Errorf("sync review pending dir's parent: %w", err)
		}
	}
	b, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return fmt.Errorf("encode review pending entry: %w", err)
	}
	if err := fileutil.AtomicWriteBytes(path, b, 0o644); err != nil {
		return fmt.Errorf("write review pending entry: %w", err)
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("sync review pending dir: %w", err)
	}
	return nil
}

// syncDir makes a directory's entries durable. Windows cannot fsync a
// directory; there NTFS commits a rename with its journal.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// listReviewPending returns the readable review entries in a Ledger. An
// unreadable entry is logged and skipped.
func listReviewPending(ledgerPath string) ([]reviewPending, error) {
	dir := filepath.Join(ledgerPath, filepath.FromSlash(planReviewPendingDir))
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read plan review pending entries: %w", err)
	}
	var out []reviewPending
	for _, de := range entries {
		if !isPendingEntry(de) {
			continue
		}
		e, err := readReviewPending(filepath.Join(dir, de.Name()))
		if err != nil {
			slog.Warn("plan review pending entry unreadable, skipped", "entry", de.Name(), "error", err)
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// flushPendingReviewRecords lands every pending review record: each is
// restored create-only when the worktree lost it, committed alone, pushed, and
// cleared only once the remote tip holds its exact bytes.
func flushPendingReviewRecords(ctx context.Context, ledgerPath string) (succeeded, failed int, err error) {
	pending, err := listReviewPending(ledgerPath)
	if err != nil {
		return 0, 0, err
	}
	for i, e := range pending {
		planDir := filepath.Join(ledgerPath, filepath.FromSlash(e.PlanDir))
		if _, statErr := os.Stat(planDir); statErr != nil {
			// `ox plan backfill` renames plan dirs, records included, so the
			// entry is done once the remote tip holds its bytes anywhere among
			// the plans. Until then it is kept: it still holds a review the
			// reviewer was told is saved.
			if !remoteHoldsBlob(ctx, ledgerPath, path.Dir(e.PlanDir), e.Data) {
				failed++
				slog.WarnContext(ctx, "plan review record kept pending: its plan dir is gone", "plan_dir", e.PlanDir, "record", e.Path)
				continue
			}
			clearReviewPending(ctx, ledgerPath, e)
			succeeded++
			continue
		}
		// the commit carries the entry's bytes, not the worktree's, and
		// restores a record the worktree lost (commitReviewRecord)
		if st := landReviewRecord(ctx, ledgerPath, e); !st.Pushed {
			if st.Committed {
				// the push is the branch's, so every later entry's would fail
				// the same way: one rejected push per flush, not one per entry
				failed += len(pending) - i
				break
			}
			failed++
			continue
		}
		succeeded++
	}
	return succeeded, failed, nil
}

// isPendingEntry reports whether de is a plan push marker or a review entry:
// a .json file, never a dotfile such as the ".tmp-*" a crash can leave behind
// fileutil.AtomicWriteBytes.
func isPendingEntry(de os.DirEntry) bool {
	return !de.IsDir() && strings.HasSuffix(de.Name(), ".json") && !strings.HasPrefix(de.Name(), ".")
}

func clearReviewPending(ctx context.Context, ledgerPath string, e reviewPending) {
	if err := os.Remove(e.path(ledgerPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.WarnContext(ctx, "plan review pending entry could not be cleared", "plan_dir", e.PlanDir, "record", e.Path, "error", err)
	}
}

// planPushPending is one marker: a plan dir whose latest state is not known to
// be on the remote.
type planPushPending struct {
	PlanDir string `json:"plan_dir"` // slash path relative to the Ledger root
	// Files are the plan dir's files to commit before pushing, as a lifecycle
	// event writes them; none (all an older ox writes) means the whole dir.
	Files          []string  `json:"files,omitempty"`
	FirstFailedAt  time.Time `json:"first_failed_at"`
	LastFailedAt   time.Time `json:"last_failed_at"`
	LastError      string    `json:"last_error"`
	FailedAttempts int       `json:"failed_attempts"`
}

func planPushMarkerPath(ledgerPath, rel string) string {
	name := strings.ReplaceAll(rel, "/", "__") + ".json"
	return filepath.Join(ledgerPath, filepath.FromSlash(planPushPendingDir), name)
}

// recordPlanPushOutcome writes (or clears) the pending marker for planDir
// after a commit+push attempt of the whole dir or, given files, of those
// alone. started is when the attempt began: a success clears only a failure
// recorded before it, since the attempt's commit staged those files as they
// were on disk. Marker I/O failures are logged, never returned: the caller
// already has the real outcome to report.
func recordPlanPushOutcome(ctx context.Context, ledgerPath, planDir string, started time.Time, pushErr error, files ...string) {
	rel, err := ledgerRelPath(ledgerPath, planDir)
	if err != nil {
		return // not a Ledger plan dir — nothing a retry could push
	}
	path := planPushMarkerPath(ledgerPath, rel)
	// read, merge and write as one step: two processes failing on one plan
	// dir (an author's save, a reviewer's approval) must not drop what the
	// other's marker owes. The lock waits out a canceled ctx (a reviewer who
	// closed the page): the marker is the retry for work already written. Its
	// own acquire timeout still bounds the wait.
	if lerr := fileutil.WithFileLock(context.WithoutCancel(ctx), path, func() error {
		updatePlanPushMarker(ctx, path, rel, started, pushErr, files)
		return nil
	}); lerr != nil {
		slog.WarnContext(ctx, "plan push marker not updated: lock unavailable", "plan_dir", rel, "error", lerr)
	}
}

// updatePlanPushMarker is recordPlanPushOutcome's read-merge-write; the caller
// holds the marker's lock.
func updatePlanPushMarker(ctx context.Context, path, rel string, started time.Time, pushErr error, files []string) {
	var prev planPushPending
	b, rerr := os.ReadFile(path)
	hasPrev := rerr == nil && json.Unmarshal(b, &prev) == nil

	if pushErr == nil {
		// pushing some files does not settle a marker owed for the whole dir,
		// and an attempt does not settle a failure recorded after it began
		if hasPrev && (len(prev.Files) == 0 && len(files) > 0 || !prev.LastFailedAt.Before(started)) {
			return
		}
		if rmErr := os.Remove(path); rmErr == nil {
			slog.InfoContext(ctx, "plan push pending cleared", "plan_dir", rel)
		} else if !errors.Is(rmErr, os.ErrNotExist) {
			slog.WarnContext(ctx, "plan push marker could not be cleared", "plan_dir", rel, "error", rmErr)
		}
		return
	}

	now := time.Now().UTC()
	m := planPushPending{PlanDir: rel, Files: files, FirstFailedAt: now}
	if hasPrev && !prev.FirstFailedAt.IsZero() {
		m.FirstFailedAt = prev.FirstFailedAt
		m.FailedAttempts = prev.FailedAttempts
	}
	// the whole dir, once owed, stays owed; file sets need no merging, since
	// every caller that passes files passes planEventFiles
	if hasPrev && len(prev.Files) == 0 {
		m.Files = nil
	}
	m.LastFailedAt = now
	m.LastError = gitutil.SanitizeOutput(pushErr.Error())
	m.FailedAttempts++
	if werr := writePlanPushMarker(path, m); werr != nil {
		slog.WarnContext(ctx, "plan push marker could not be written; retry will rely on the next push",
			"plan_dir", rel, "error", werr)
		return
	}
	slog.WarnContext(ctx, "plan push pending: will retry on next `ox agent prime`",
		"plan_dir", rel, "failed_attempts", m.FailedAttempts, "error", m.LastError)
}

// writePlanPushMarker writes atomically (fsync'd temp + rename) so a
// concurrent flush never reads a torn marker. The temp file is dot-prefixed,
// which listPlanPushPending skips.
func writePlanPushMarker(path string, m planPushPending) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create marker dir: %w", err)
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode marker: %w", err)
	}
	if err := fileutil.AtomicWriteBytes(path, b, 0o644); err != nil {
		return fmt.Errorf("write marker: %w", err)
	}
	return nil
}

// listPlanPushPending returns the readable pending markers in a Ledger. A
// missing marker dir means nothing is pending.
func listPlanPushPending(ledgerPath string) ([]planPushPending, error) {
	entries, err := os.ReadDir(filepath.Join(ledgerPath, filepath.FromSlash(planPushPendingDir)))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read plan push markers: %w", err)
	}
	var out []planPushPending
	for _, e := range entries {
		if !isPendingEntry(e) {
			continue
		}
		m, err := readPlanPushMarker(filepath.Join(ledgerPath, filepath.FromSlash(planPushPendingDir), e.Name()))
		if err != nil {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// readPlanPushMarker reads one marker, refusing one that names no plan dir
// inside the Ledger.
func readPlanPushMarker(path string) (planPushPending, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return planPushPending{}, err
	}
	var m planPushPending
	if err := json.Unmarshal(b, &m); err != nil {
		return planPushPending{}, fmt.Errorf("parse plan push marker %s: %w", path, err)
	}
	if m.PlanDir == "" || !filepath.IsLocal(filepath.FromSlash(m.PlanDir)) {
		return planPushPending{}, fmt.Errorf("plan push marker %s names no plan dir inside the Ledger", path)
	}
	return m, nil
}

// flushPendingPlanPushes retries every pending plan through commitAndPushPlanDir
// (stage + snapshot commit + pushLedger) and clears each marker that lands.
// Returns how many succeeded and failed.
func flushPendingPlanPushes(ctx context.Context, ledgerPath string) (succeeded, failed int, err error) {
	return flushPendingPlanPushesFor(ctx, "", ledgerPath)
}

// notifyPlanActivityFn is the activity ping, a var so tests can observe it.
var notifyPlanActivityFn = postPlanActivityBestEffort

// flushPendingPlanPushesFor is flushPendingPlanPushes plus the activity ping:
// a plan whose first push failed was never indexed by the server (the ping
// from the original save found nothing to index), so each retry that lands
// re-sends it. An empty projectRoot skips the ping.
func flushPendingPlanPushesFor(ctx context.Context, projectRoot, ledgerPath string) (succeeded, failed int, err error) {
	pending, err := listPlanPushPending(ledgerPath)
	if err != nil {
		return 0, 0, err
	}
	start := time.Now()
	for _, m := range pending {
		planDir := filepath.Join(ledgerPath, filepath.FromSlash(m.PlanDir))
		if _, statErr := os.Stat(planDir); errors.Is(statErr, os.ErrNotExist) {
			// The plan dir is gone (renamed by a backfill, or a re-clone that
			// already carries it): there is nothing left to push for it.
			_ = os.Remove(planPushMarkerPath(ledgerPath, m.PlanDir))
			slog.WarnContext(ctx, "plan push retry dropped: plan dir no longer exists", "plan_dir", m.PlanDir)
			continue
		}
		attempt := time.Now()
		pushErr := commitAndPushPlanDir(ctx, ledgerPath, planDir, m.Files...)
		recordPlanPushOutcome(ctx, ledgerPath, planDir, attempt, pushErr, m.Files...)
		if pushErr != nil {
			failed++
			slog.WarnContext(ctx, "plan push retry failed", "plan_dir", m.PlanDir, "error", pushErr)
			continue
		}
		succeeded++
		slog.InfoContext(ctx, "plan push retry succeeded", "plan_dir", m.PlanDir,
			"pending_since", m.FirstFailedAt)
		pingPlanAfterRetry(ctx, projectRoot, planDir)
	}
	slog.InfoContext(ctx, "plan push retry pass",
		"operation", "plan_push_retry", "total", len(pending),
		"succeeded", succeeded, "failed", failed,
		"elapsed_ms", time.Since(start).Milliseconds())
	return succeeded, failed, nil
}

// pingPlanAfterRetry sends the best-effort activity ping for a plan whose
// retry push just landed, using the kind of its latest event.
func pingPlanAfterRetry(ctx context.Context, projectRoot, planDir string) {
	if projectRoot == "" {
		slog.DebugContext(ctx, "plan activity ping skipped after retry: no project root", "plan_dir", planDir)
		return
	}
	events, err := plan.LoadEvents(planDir)
	if err != nil || len(events) == 0 {
		slog.DebugContext(ctx, "plan activity ping skipped after retry: no events", "plan_dir", planDir, "error", err)
		return
	}
	notifyPlanActivityFn(projectRoot, planDir, events[len(events)-1].Kind)
}

// kickPendingPlanPushes is the retry trigger, called from `ox agent prime`.
//
// Why prime: it runs automatically at every AI coworker session start and
// after every compaction, so a stranded plan push is retried within the next
// session with no human action — unlike `ox doctor --fix`, which someone must
// remember to run. The daemon cannot do it (its pushes bypass the gate stack
// by design). The retry itself runs in a DETACHED child so prime's latency and
// its stdout contract (the coworker's context) are untouched; the check here is
// one ReadDir, so prime pays nothing when nothing is pending.
func kickPendingPlanPushes(projectRoot string) {
	ledgerPath, err := planLedgerPathFor(projectRoot)
	if err != nil {
		return
	}
	pending := planRetriesPending(ledgerPath)
	if pending == 0 {
		return
	}
	exe, err := selfexec.Path()
	if err != nil {
		slog.Debug("plan push retry not started: no ox executable", "error", err)
		return
	}
	cmd := exec.Command(exe, "plan", "flush-pending")
	cmd.Dir = projectRoot
	cmd.Env = os.Environ()
	proc.Detach(cmd)
	if err := cmd.Start(); err != nil {
		slog.Warn("plan push retry could not start", "pending", pending, "error", err)
		return
	}
	// Reap in the background so the child never lingers as a zombie while
	// this (short-lived) prime process is still running.
	go func() { _ = cmd.Wait() }()
	slog.Info("plan push retry started", "pending", pending, "pid", cmd.Process.Pid)
}

// planFlushPendingCmd is the hidden worker `ox agent prime` spawns.
var planFlushPendingCmd = &cobra.Command{
	Use:    "flush-pending",
	Short:  "Retry plan commits/pushes that failed earlier (run automatically by ox agent prime)",
	Hidden: true,
	Args:   cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		gitRoot := findGitRoot()
		if gitRoot == "" {
			return fmt.Errorf("flush-pending: not inside a git repository")
		}
		ledgerPath, err := planLedgerPathFor(gitRoot)
		if err != nil {
			return fmt.Errorf("flush-pending: %w", err)
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), planPushFlushTimeout)
		defer cancel()

		ok, failed, err := flushPlanRetriesFor(ctx, gitRoot, ledgerPath)
		if errors.Is(err, errPlanFlushBusy) {
			slog.InfoContext(ctx, "plan push retry skipped: another flush is running")
			return nil
		}
		if err != nil {
			return fmt.Errorf("flush-pending: %w", err)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "plan push retry: %d pushed, %d still pending\n", ok, failed)
		return nil
	},
}

// planRetriesPending counts a Ledger's readable plan retry markers and its
// review recovery entries; an entry is counted, not parsed, since it carries
// a whole record.
func planRetriesPending(ledgerPath string) int {
	markers, _ := listPlanPushPending(ledgerPath)
	entries, _ := os.ReadDir(filepath.Join(ledgerPath, filepath.FromSlash(planReviewPendingDir)))
	n := len(markers)
	for _, de := range entries {
		if isPendingEntry(de) {
			n++
		}
	}
	return n
}

// errPlanFlushBusy: another flush holds the clone's flush lock, so this one
// retried nothing.
var errPlanFlushBusy = errors.New("another plan retry is already running")

// flushPlanRetriesFor runs one pass over a Ledger's retry queues, review records
// first, and reports how many landed and how many are still pending. It is
// single-flight across processes: two primes in quick succession, or a prime
// and `ox doctor --fix`, must not run two flushes against one clone. Each plan
// whose retry push lands re-sends the activity ping; an empty projectRoot skips
// the ping.
func flushPlanRetriesFor(ctx context.Context, projectRoot, ledgerPath string) (ok, failed int, err error) {
	lockTarget := filepath.Join(ledgerPath, filepath.FromSlash(planPushPendingDir), ".flush")
	err = fileutil.WithFileLockTimeout(ctx, lockTarget, time.Second, func() error {
		rok, rfailed, rerr := flushPendingReviewRecords(ctx, ledgerPath)
		pok, pfailed, perr := flushPendingPlanPushesFor(ctx, projectRoot, ledgerPath)
		ok, failed = rok+pok, rfailed+pfailed
		return errors.Join(rerr, perr)
	})
	var busy *fileutil.ErrLockTimeout
	if errors.As(err, &busy) {
		return 0, 0, errPlanFlushBusy
	}
	return ok, failed, err
}

func init() {
	planCmd.AddCommand(planFlushPendingCmd)
}

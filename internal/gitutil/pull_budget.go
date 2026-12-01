package gitutil

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Pull time budget. `git pull --rebase --autostash` replays every unpushed
// commit, so its runtime grows with how far ahead of upstream the clone is: a
// ledger 550 commits ahead takes 1 to 10 minutes, far past the 60s cycle
// timeout. The cycle timeout still bounds the fetch (a hung network fails
// inside 60s); only the local rebase replay gets the scaled budget.
const (
	pullBaseTimeout = 60 * time.Second
	pullPerCommit   = time.Second
	pullMaxTimeout  = 15 * time.Minute

	// Push retries honor their per-operation timeout for short backlogs.
	// Longer replays need the scaled budget.
	longBacklogAhead = 30
)

// PullBudget returns how long a pull may run when the clone is `ahead`
// commits ahead of upstream: base + perCommit*ahead, capped.
func PullBudget(ahead int) time.Duration {
	if ahead < 0 {
		ahead = 0
	}
	budget := pullBaseTimeout + time.Duration(ahead)*pullPerCommit
	return min(budget, pullMaxTimeout)
}

// CommitsAhead returns the number of local commits not on upstream. Cheap
// (`rev-list --count`); any failure (no upstream, unborn branch) reads as 0 so
// the pull keeps the default budget.
func CommitsAhead(ctx context.Context, repoPath string) int {
	out, err := RunGit(ctx, repoPath, "rev-list", "--count", "@{u}..HEAD")
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// PullContext gives replay its own PullBudget(ahead) when the cycle's remaining
// deadline cannot cover it. Explicit cancellation still stops the pull.
//
// shutdown is an optional long-lived context (the daemon's) that cancels the
// pull even after the cycle context has already expired, which parent alone
// cannot report. Pass nil when there is none.
func PullContext(parent context.Context, ahead int, shutdown context.Context) (context.Context, context.CancelFunc) {
	return PullContextWithBudget(parent, PullBudget(ahead), shutdown)
}

// PullContextWithBudget is PullContext for a caller that chose the budget, such
// as one scaled up by PullTimeoutBackoff.
func PullContextWithBudget(parent context.Context, budget time.Duration, shutdown context.Context) (context.Context, context.CancelFunc) {
	if parent.Err() != nil {
		return parent, func() {}
	}
	if dl, ok := parent.Deadline(); ok && time.Until(dl) >= budget {
		return parent, func() {}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), budget)
	// honor daemon shutdown / caller cancel, but not the cycle deadline
	stop := context.AfterFunc(parent, func() {
		if errors.Is(parent.Err(), context.Canceled) {
			cancel()
		}
	})
	stopShutdown := func() bool { return true }
	if shutdown != nil {
		stopShutdown = context.AfterFunc(shutdown, cancel)
	}
	return ctx, func() {
		stop()
		stopShutdown()
		cancel()
	}
}

// PullTimeoutBackoff grows a clone's pull budget while its pulls keep timing
// out. PullBudget scales with commits ahead, but the replay cost of a very
// large partial clone (index refresh over hundreds of thousands of entries,
// lazy blob fetches, hundreds of packs) is mostly fixed per run, so 2 commits
// can outrun 60s. A pull killed at its budget also learns nothing: without
// growth the daemon kills, aborts, and retries the same budget forever, and
// every kill can strand an autostash and leave tmp packs. Doubling per
// consecutive timeout, capped at pullMaxTimeout, converges when the real cost
// fits under the cap; a success resets it so a healthy clone is unaffected.
// Safe for concurrent use.
type PullTimeoutBackoff struct {
	mu       sync.Mutex
	timeouts map[string]int
}

func NewPullTimeoutBackoff() *PullTimeoutBackoff {
	return &PullTimeoutBackoff{timeouts: map[string]int{}}
}

// Budget is PullBudget(ahead) doubled once per consecutive timeout of key.
func (b *PullTimeoutBackoff) Budget(key string, ahead int) time.Duration {
	b.mu.Lock()
	n := b.timeouts[key]
	b.mu.Unlock()
	budget := PullBudget(ahead)
	for range n {
		budget *= 2
		if budget >= pullMaxTimeout {
			return pullMaxTimeout
		}
	}
	return budget
}

// RecordTimeout notes a timed-out pull and returns the consecutive count.
func (b *PullTimeoutBackoff) RecordTimeout(key string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.timeouts[key]++
	return b.timeouts[key]
}

// RecordSuccess clears key's backoff.
func (b *PullTimeoutBackoff) RecordSuccess(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.timeouts, key)
}

// RecoverPullTimeoutInRebase runs when the pull context expired. The pull's
// process group was killed, which leaves .git/rebase-merge (or rebase-apply)
// behind. Left alone, the next cycle sees a "wedged" rebase and every session
// commit fails until it ages out; abort it now, in the same cycle, rescuing
// any commits that exist only on a detached HEAD first.
//
// Returns whether a rebase was found and whether it was cleared.
func RecoverPullTimeoutInRebase(parent context.Context, path, repoName string, ahead int, logger *slog.Logger) (found bool, abortErr error) {
	if !IsRebaseInProgress(path) {
		return false, nil
	}
	// the pull context is expired; the rescue ladder detaches from it
	rescueRef, abortErr := RescueIfNeededThenAbort(parent, path, "pull timed out during rebase", logger)
	if abortErr != nil {
		logger.Error("pull timed out during rebase; abort failed",
			"op", "pull_timeout_abort_failed", "repo", repoName, "ahead", ahead,
			"rescue_ref", rescueRef, "error", abortErr)
		return true, fmt.Errorf("abort rebase after pull timeout: %w", abortErr)
	}
	logger.Warn("pull timed out during rebase; aborted",
		"op", "pull_timeout_rebase_aborted", "repo", repoName, "ahead", ahead, "rescue_ref", rescueRef)
	return true, nil
}

// PullTimedOut reports whether a failed pull failed because its context
// deadline expired (as opposed to a git error or a caller cancel).
func PullTimedOut(pullCtx context.Context, pullErr error) bool {
	return pullErr != nil && pullCtx.Err() != nil && errors.Is(context.Cause(pullCtx), context.DeadlineExceeded)
}

package gitutil

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestPullTimeoutBackoff_Budget: a pull killed at its budget learns nothing, so
// retrying the same budget loops forever on a clone whose rebase costs more
// than base+1s/commit (a 15 GiB partial clone replaying 2 commits). Each
// consecutive timeout doubles the next budget, capped; a success resets it.
func TestPullTimeoutBackoff_Budget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		timeouts int
		ahead    int
		want     time.Duration
	}{
		{"no timeouts keeps the base budget", 0, 2, PullBudget(2)},
		{"one timeout doubles", 1, 2, 2 * PullBudget(2)},
		{"two timeouts quadruple", 2, 2, 4 * PullBudget(2)},
		{"capped at the max", 10, 2, pullMaxTimeout},
		{"never above the cap even for big backlogs", 3, 600, pullMaxTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b := NewPullTimeoutBackoff()
			for range tt.timeouts {
				b.RecordTimeout("repo")
			}
			assert.Equal(t, tt.want, b.Budget("repo", tt.ahead))
		})
	}
}

func TestPullTimeoutBackoff_PerRepoAndResets(t *testing.T) {
	t.Parallel()
	b := NewPullTimeoutBackoff()
	assert.Equal(t, 1, b.RecordTimeout("a"))
	assert.Equal(t, 2, b.RecordTimeout("a"))
	assert.Equal(t, PullBudget(0), b.Budget("b", 0), "another repo is unaffected")
	b.RecordSuccess("a")
	assert.Equal(t, PullBudget(0), b.Budget("a", 0), "a finished pull resets the backoff")
}

func TestPullContextWithBudget_OutlivesShortCycleDeadline(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	ctx, done := PullContextWithBudget(parent, time.Minute, nil)
	defer done()
	time.Sleep(100 * time.Millisecond)
	assert.NoError(t, ctx.Err(), "the escalated budget must outlive the cycle deadline")
}

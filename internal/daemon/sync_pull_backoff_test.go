package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/manifest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPullManagedRepo_ResolvedPullClearsTimeoutBackoff: a pull that finishes
// through a conflict resolver is a finished pull. Only an exit-0 pull used to
// clear the escalated budget, so a clone whose pulls always conflict kept the
// 15-minute budget (and a lock held that long) forever.
func TestPullManagedRepo_ResolvedPullClearsTimeoutBackoff(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: real git pull against a bare remote")
	}
	llmResolve := func(ctx context.Context, repo string, _ []string) (bool, error) {
		meta := filepath.Join(repo, "sessions", "2026-07-19T00-00-test-Ox0001", "meta.json")
		if err := os.WriteFile(meta, []byte(`{"stop_reason":"llm"}`), 0o644); err != nil {
			return false, err
		}
		for _, args := range [][]string{{"add", "-A"}, {"-c", "core.editor=true", "rebase", "--continue"}} {
			if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
				t.Logf("git %v: %s", args, out)
				return false, err
			}
		}
		return true, nil
	}
	tests := []struct {
		name  string
		rules []manifest.ResolveRule
		llm   func(context.Context, string, []string) (bool, error)
	}{
		{"accept-theirs", ledger.DefaultResolveRules, nil},
		// data/ only: sessions/ is not auto-resolvable, so the LLM tier runs
		{"llm", manifest.DefaultResolveRules, llmResolve},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			local := makeSessionMetaConflictClone(t)
			pullBackoff.RecordTimeout(local)
			pullBackoff.RecordTimeout(local)
			require.Greater(t, pullBackoff.Budget(local, 0), gitutil.PullBudget(0))

			s := newTestScheduler(t.TempDir())
			result := s.pullManagedRepo(context.Background(), ManagedRepoPullOpts{
				RepoPath: local, RepoName: "ledger", ResolveRules: tt.rules, LLMResolver: tt.llm, Logger: discardLogger(),
			})

			require.NoError(t, result.Err)
			require.True(t, result.AutoResolved, "the conflict must have been resolved by the tier under test")
			assert.Equal(t, gitutil.PullBudget(0), pullBackoff.Budget(local, 0), "a finished pull resets the backoff")
		})
	}
}

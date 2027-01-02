package gitutil

import (
	"context"
	"fmt"
	"strings"
)

// RepackLocal combines redundant packs without expiring unreachable objects.
// The caller owns the repo lock, path checks, size budget and deadline.
// Use a foreground child so commandContext cancels the whole process group.
// Disable transport even on Git versions predating GIT_NO_LAZY_FETCH.
func RepackLocal(ctx context.Context, repo string) error {
	cmd := localGitCommand(ctx, repo, "--git-dir=.git", "-c", "maintenance.auto=false",
		"-c", "gc.auto=0", "repack", "-a", "-d", "-l", "-n", "--keep-unreachable",
		"--no-write-bitmap-index", "--threads=1", "--window-memory=32m")
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git repack: %s: %w", SanitizeOutput(strings.TrimSpace(string(out))), err)
	}
	return nil
}

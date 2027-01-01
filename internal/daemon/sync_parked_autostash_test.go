package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/testutil/fakecli"
)

// Another git process holds index.lock at the moment a pull re-applies local
// changes. git then parks them in the stash list, exits 0, and leaves a clone
// that looks clean. Failure prevented: staged murmurs and session files vanish
// from the clone with no error anywhere, and never reach the team.
func TestPull_ChangesGitParkedInTheStashComeBack(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: real git clones")
	}
	const murmur = "data/murmurs/2026-12-07/10/m.json"
	for _, via := range []string{"daemon pull", "push retry"} {
		t.Run(via, func(t *testing.T) {
			t.Parallel()
			f := newWedgeClone(t)
			f.write(f.local, murmur, "STAGED-MURMUR\n")
			f.git("add", "--sparse", murmur)
			f.write(f.writer, "data/news.txt", "news\n")
			f.push("teammate")
			if via == "push retry" {
				// a local commit makes the push lose the race and rebase
				f.write(f.local, "data/mine.txt", "mine\n")
				f.git("add", "data/mine.txt")
				f.git("commit", "-qm", "local", "--", "data/mine.txt")
			}

			hook := filepath.Join(f.local, ".git", "hooks", "reference-transaction")
			require.NoError(t, os.MkdirAll(filepath.Dir(hook), 0o755))
			require.NoError(t, fakecli.WriteFile(hook, []byte(`#!/bin/sh
[ "$1" = committed ] && grep -q refs/heads/main || exit 0
: > "$(git rev-parse --git-dir)/index.lock"
`), 0o755))
			sync := func() error {
				if via == "push retry" {
					return gitutil.PushWithRetry(t.Context(), f.local, gitutil.PushOpts{MaxRetries: 2})
				}
				s := newTestScheduler(t.TempDir())
				return s.pullManagedRepo(t.Context(), ManagedRepoPullOpts{RepoPath: f.local, RepoName: "ledger",
					ResolveRules: ledger.DefaultResolveRules, Logger: discardLogger()}).Err
			}
			_ = sync() // busy is a fine answer while the other process holds the lock
			require.NoFileExists(t, filepath.Join(f.local, murmur), "fixture: git must have parked the file")
			require.NoError(t, os.Remove(hook))
			require.NoError(t, os.Remove(filepath.Join(f.local, ".git", "index.lock")))

			require.NoError(t, sync())
			assert.FileExists(t, filepath.Join(f.local, murmur))
			staged, err := runGitOut(t, f.local, "diff", "--cached", "--name-only")
			require.NoError(t, err)
			assert.Equal(t, murmur, strings.TrimSpace(staged), "it must be staged again, as it was")
			stash, err := runGitOut(t, f.local, "stash", "list")
			require.NoError(t, err)
			assert.Empty(t, strings.TrimSpace(stash), "a restored entry must not pile up")
		})
	}
}

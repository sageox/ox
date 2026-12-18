package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/paths"
	"github.com/stretchr/testify/require"
)

func TestManagedRepackPartialShallow(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	bare, writer := initBareRepo(t, "ledger")
	repo := paths.LedgersDataDir("repo_test", "test.sageox.ai")
	require.NoError(t, os.MkdirAll(filepath.Dir(repo), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(writer, "missing"), []byte("promised"), 0600))
	gitInDir(t, writer, "add", "missing")
	gitInDir(t, writer, "commit", "-m", "base")
	gitInDir(t, writer, "push", "origin", "HEAD:main")
	gitInDir(t, filepath.Dir(repo), "clone", "--no-local", "--filter=blob:none", "--depth=1", "--no-checkout", bare, repo)
	gitInDir(t, repo, "config", "maintenance.auto", "false")
	for _, msg := range []string{"second", "third", "fourth"} {
		gitInDir(t, writer, "commit", "--allow-empty", "-m", msg)
		gitInDir(t, writer, "push", "origin", "HEAD:main")
		gitInDir(t, repo, "-c", "fetch.unpackLimit=1", "fetch", "origin")
	}
	require.True(t, enoughPacks(repo, 4))
	require.Equal(t, "true", gitCmd(t, repo, "config", "remote.origin.promisor"))
	require.Equal(t, "true", gitCmd(t, repo, "rev-parse", "--is-shallow-repository"))
	require.True(t, managedRepackPath(repo))
	if repackFreeBytes(repo) < (513 << 20) {
		t.Skip("insufficient or unknown disk headroom")
	}

	// Keep a dangling object and leave a promised blob absent. The complete
	// set of local objects, refs and shallow boundary must survive unchanged.
	dangling := filepath.Join(t.TempDir(), "dangling")
	require.NoError(t, os.WriteFile(dangling, []byte("unreachable"), 0600))
	oid := gitCmd(t, repo, "hash-object", "-w", dangling)
	blob := gitCmd(t, writer, "rev-parse", "HEAD:missing")
	t.Setenv("GIT_ALLOW_PROTOCOL", "")
	objects := func() []string {
		out, err := gitutil.RunGitStdout(t.Context(), repo, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
		require.NoError(t, err)
		ids := strings.Fields(string(out))
		slices.Sort(ids)
		return ids
	}
	before := objects()
	require.Contains(t, before, oid)
	require.NotContains(t, before, blob)
	refs := gitCmd(t, repo, "show-ref")
	shallow, err := os.ReadFile(filepath.Join(repo, ".git", "shallow"))
	require.NoError(t, err)

	// Two daemons can see the same threshold. Only one should run.
	var group sync.WaitGroup
	var ran [2]bool
	var errs [2]error
	for i := range ran {
		group.Go(func() { ran[i], errs[i] = repackManaged(t.Context(), repo, 2) })
	}
	group.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.NotEqual(t, ran[0], ran[1])
	require.False(t, enoughPacks(repo, 4))
	require.Equal(t, before, objects())
	require.Equal(t, refs, gitCmd(t, repo, "show-ref"))
	after, err := os.ReadFile(filepath.Join(repo, ".git", "shallow"))
	require.NoError(t, err)
	require.Equal(t, shallow, after)
	promised, err := filepath.Glob(filepath.Join(repo, ".git", "objects", "pack", "*.promisor"))
	require.NoError(t, err)
	require.NotEmpty(t, promised)
	again, err := repackManaged(t.Context(), repo, 1)
	require.NoError(t, err)
	require.False(t, again, "cooldown must outlive the scheduler")
}

func TestManagedRepackGuards(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	repo := paths.TeamContextDir("team_test", "test.sageox.ai")
	require.NoError(t, os.MkdirAll(repo, 0755))
	initGitRepo(t, repo)
	gitInDir(t, repo, "commit", "--allow-empty", "-m", "base")
	gitInDir(t, repo, "repack", "-a")
	require.True(t, enoughPacks(repo, 1))
	require.False(t, enoughPacks(repo, managedPackThreshold))
	marker := filepath.Join(repo, ".git", repackMarker)
	checkSkip := func(t *testing.T, ctx context.Context) {
		t.Helper()
		ran, err := repackManaged(ctx, repo, 1)
		require.NoError(t, err)
		require.False(t, ran)
		require.NoFileExists(t, marker)
	}
	checkSkip(t, t.Context()) // unset
	gitInDir(t, repo, "config", "maintenance.auto", "true")
	checkSkip(t, t.Context())
	gitInDir(t, repo, "config", "maintenance.auto", "false")
	t.Run("effective override", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "maintenance.auto")
		t.Setenv("GIT_CONFIG_VALUE_0", "true")
		checkSkip(t, t.Context())
	})
	t.Run("redirected objects", func(t *testing.T) {
		t.Setenv("GIT_OBJECT_DIRECTORY", t.TempDir())
		require.False(t, managedRepackPath(repo))
		checkSkip(t, t.Context())
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	checkSkip(t, ctx)
	for _, name := range []string{repo + ".gc-lock", filepath.Join(repo, ".git", "gc.log.lock"), filepath.Join(repo, ".git", "gc.pid"), filepath.Join(repo, ".git", "index.lock"), filepath.Join(repo, ".git", "objects", "maintenance.lock")} {
		require.NoError(t, os.WriteFile(name, nil, 0600))
		checkSkip(t, t.Context())
		require.FileExists(t, name)
		require.NoError(t, os.Remove(name))
	}
	rebase := filepath.Join(repo, ".git", "rebase-merge")
	require.NoError(t, os.Mkdir(rebase, 0755))
	checkSkip(t, t.Context())
	require.NoError(t, os.Remove(rebase))
	dev := t.TempDir()
	initGitRepo(t, dev)
	require.False(t, managedRepackPath(dev))
	link := paths.TeamContextDir("team_link", "test.sageox.ai")
	if os.Symlink(dev, link) == nil {
		require.False(t, managedRepackPath(link))
	}
	require.NoError(t, os.WriteFile(marker, nil, 0600))
	old := time.Now().Add(-2 * repackCooldown)
	require.NoError(t, os.Chtimes(marker, old, old))
	if repackFreeBytes(repo) >= (513 << 20) {
		ran, err := repackManaged(t.Context(), repo, 1)
		require.NoError(t, err)
		require.True(t, ran, "an expired cooldown should allow another attempt")
	}
}

func TestManagedRepackBudget(t *testing.T) {
	t.Parallel()
	small := "size: 32\nsize-pack: 512"
	require.True(t, repackFits(small, 1<<30))
	require.False(t, repackFits(small, 512<<20))
	require.False(t, repackFits("size: 1\nsize-pack: 2097152", 10<<30))
	require.False(t, repackFits("size: 2", 10<<30))
	require.False(t, repackFits("size: 2\nsize-pack: unknown", 10<<30))
}

// Exercise the actual production threshold, a stale auto-GC log lock and
// shutdown accounting. Each commit contributes a real independent pack.
func TestManagedRepackScheduler(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	repo := paths.TeamContextDir("team_scheduled", "test.sageox.ai")
	require.NoError(t, os.MkdirAll(repo, 0755))
	if repackFreeBytes(repo) < (513 << 20) {
		t.Skip("insufficient or unknown disk headroom")
	}
	initGitRepo(t, repo)
	gitInDir(t, repo, "config", "maintenance.auto", "false")
	for i := 0; i < managedPackThreshold; i++ {
		gitInDir(t, repo, "commit", "-q", "--allow-empty", "-m", "pack")
		gitInDir(t, repo, "repack", "-q", "-d")
	}
	require.True(t, enoughPacks(repo, managedPackThreshold))
	logLock := filepath.Join(repo, ".git", "gc.log.lock")
	require.NoError(t, os.WriteFile(logLock, nil, 0600))
	old := time.Now().Add(-2 * gitutil.AbandonedLockAge)
	require.NoError(t, os.Chtimes(logLock, old, old))
	s := newPullTestScheduler(t, repo)
	s.ctx = t.Context()
	atomic.StoreInt32(&s.gcInProgress, 1)
	s.scheduleManagedRepack(repo)
	s.cloneWg.Wait()
	require.True(t, enoughPacks(repo, managedPackThreshold))
	atomic.StoreInt32(&s.gcInProgress, 0)
	s.scheduleManagedRepack(repo)
	s.cloneWg.Wait()
	require.EqualValues(t, 0, atomic.LoadInt32(&s.gcInProgress))
	require.FileExists(t, logLock)
	require.False(t, enoughPacks(repo, managedPackThreshold))
	require.Equal(t, strconv.Itoa(managedPackThreshold+1), gitCmd(t, repo, "rev-list", "--count", "HEAD"))
}

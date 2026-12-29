package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/paths"
	"github.com/stretchr/testify/require"
)

func isolateMurmurOutbox(t *testing.T) {
	t.Helper()
	t.Setenv("OX_XDG_DISABLE", "")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}

// makeOutboxMurmur builds a MurmurPayload whose RelPath/MurmurJSON match what the
// CLI would queue, stamped at ts.
func makeOutboxMurmur(t *testing.T, targetDir, content string, ts time.Time) MurmurPayload {
	t.Helper()
	id, err := uuid.NewV7()
	require.NoError(t, err)
	mf := ledger.MurmurFile{
		SchemaVersion: "1",
		ID:            id.String(),
		Timestamp:     ts,
		Topic:         "wip",
		Importance:    "normal",
		Content:       content,
	}
	raw, err := json.Marshal(mf)
	require.NoError(t, err)
	return MurmurPayload{
		TargetDir:  targetDir,
		RelPath:    ledger.MurmurFilePath(ts, id.String()),
		Content:    content,
		MurmurJSON: raw,
	}
}

// TestMurmurOutbox_SharedAcrossCacheEnvironments verifies a CLI and daemon with
// different cache environments use the same queue for a git checkout. Failure
// prevented: a murmur queued by the CLI is never drained and expires.
func TestMurmurOutbox_SharedAcrossCacheEnvironments(t *testing.T) {
	isolateMurmurOutbox(t)
	target, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	fakeCheckout(t, target)
	p := makeOutboxMurmur(t, target, "queued by cli", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(target, p))

	t.Setenv("XDG_CACHE_HOME", t.TempDir()) // the daemon's environment
	entries, err := ReadOutboxMurmurs(target)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, p.RelPath, entries[0].payload.RelPath)
	require.True(t, strings.HasPrefix(entries[0].path, filepath.Join(target, ".git")+string(filepath.Separator)))
}

func TestMurmurOutbox_PreCloneQueueSurvivesDifferentCacheAndDataHomes(t *testing.T) {
	if testing.Short() {
		t.Skip("short: starts a second process")
	}
	isolateMurmurOutbox(t)
	target := filepath.Join(t.TempDir(), "ledger")
	p := makeOutboxMurmur(t, target, "queued before clone", time.Now().UTC())
	require.NoError(t, WritePendingOutboxMurmur(target, p))
	require.NoDirExists(t, target)
	require.NoError(t, os.MkdirAll(filepath.Join(target, ".git"), 0o755))

	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestMurmurOutboxReadHelper$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), // safe: re-executes only the isolated test binary
		"XDG_CACHE_HOME="+t.TempDir(),
		"OX_TEST_MURMUR_STATE_HOME="+os.Getenv("XDG_STATE_HOME"),
		"OX_TEST_MURMUR_DATA_HOME="+t.TempDir(),
		"OX_TEST_MURMUR_TARGET="+target,
		"OX_TEST_MURMUR_REL_PATH="+p.RelPath,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestMurmurOutboxReadHelper(t *testing.T) {
	target := os.Getenv("OX_TEST_MURMUR_TARGET")
	if target == "" {
		t.Skip("subprocess helper")
	}
	// Model a daemon sharing only persistent state with the CLI.
	t.Setenv("XDG_STATE_HOME", os.Getenv("OX_TEST_MURMUR_STATE_HOME"))
	t.Setenv("XDG_DATA_HOME", os.Getenv("OX_TEST_MURMUR_DATA_HOME"))
	entries, err := ReadOutboxMurmurs(target)
	require.NoError(t, err)
	require.Len(t, entries, 1, "the daemon must see a pre-clone note regardless of its cache and data homes")
	require.Equal(t, os.Getenv("OX_TEST_MURMUR_REL_PATH"), entries[0].payload.RelPath)
}

// TestMurmurOutbox_RoundTrip verifies a queued murmur can be written, read back
// intact, and removed. Failure prevented: a serialization or path bug silently
// drops queued murmurs the daemon was supposed to drain.
func TestMurmurOutbox_RoundTrip(t *testing.T) {
	isolateMurmurOutbox(t)
	target := t.TempDir()
	p := makeOutboxMurmur(t, target, "hello outbox", time.Now().UTC())

	require.NoError(t, WriteOutboxMurmur(target, p))

	entries, err := ReadOutboxMurmurs(target)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	got := entries[0].payload
	require.Equal(t, p.RelPath, got.RelPath)
	require.Equal(t, p.Content, got.Content)
	require.JSONEq(t, string(p.MurmurJSON), string(got.MurmurJSON))

	// file lives outside the checkout in daemon-owned state, named "<id>.json"
	require.Equal(t, filepath.Base(p.RelPath), filepath.Base(entries[0].path))
	require.True(t, strings.HasPrefix(entries[0].path, filepath.Join(paths.PersistentStateDir(), "murmur-outbox")+string(filepath.Separator)))
	require.False(t, strings.HasPrefix(entries[0].path, target+string(filepath.Separator)))
	require.NotEqual(t, MurmurOutboxDir(target), MurmurOutboxDir(t.TempDir()))

	require.NoError(t, RemoveOutboxMurmur(entries[0].path))
	entries, err = ReadOutboxMurmurs(target)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// TestMurmurOutbox_ReadMissingDirIsEmpty verifies an absent outbox dir is not an
// error — the common case where the daemon never missed a murmur.
func TestMurmurOutbox_ReadMissingDirIsEmpty(t *testing.T) {
	isolateMurmurOutbox(t)
	entries, err := ReadOutboxMurmurs(t.TempDir())
	require.NoError(t, err)
	require.Empty(t, entries)
}

// ledgerWithMurmurDir returns a git repo (with an initial commit) whose
// data/murmurs/ tree exists, registered as a ledger workspace in a fresh
// registry — the minimum a SyncScheduler needs to drain.
// fakeCheckout gives dir the shape of a cloned checkout without running git.
func fakeCheckout(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
}

func newDrainScheduler(t *testing.T, ledgerDir string) *SyncScheduler {
	t.Helper()
	reg := NewWorkspaceRegistry("", "")
	reg.workspaces["ledger"] = &WorkspaceState{
		ID:     "ledger",
		Type:   WorkspaceTypeLedger,
		Path:   ledgerDir,
		Exists: true,
	}
	return &SyncScheduler{logger: slog.Default(), workspaceRegistry: reg}
}

func gitLog(t *testing.T, dir, pathspec string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "log", "--oneline", "--", pathspec).CombinedOutput()
	require.NoError(t, err, "git log failed: %s", string(out))
	return string(out)
}

// TestDrainMurmurOutbox_CommitsAndRemoves is the core regression test: a murmur
// queued while the daemon was down must be written, committed to data/murmurs/,
// and removed from the outbox once the daemon drains. Failure prevented: the
// original bug where a daemon-down murmur was lost forever.
func TestDrainMurmurOutbox_CommitsAndRemoves(t *testing.T) {
	isolateMurmurOutbox(t)
	if testing.Short() {
		t.Skip("short: shells git")
	}
	ledgerDir, _ := initGitRepoWithCommit(t)
	p := makeOutboxMurmur(t, ledgerDir, "fix routing bug", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(ledgerDir, p))

	s := newDrainScheduler(t, ledgerDir)
	s.drainMurmurOutbox(context.Background())

	// murmur file written at its partitioned path
	require.FileExists(t, filepath.Join(ledgerDir, p.RelPath))

	// committed, scoped to data/murmurs/
	require.Contains(t, gitLog(t, ledgerDir, "data/murmurs/"), "murmur: fix routing bug")

	// outbox drained
	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.NoError(t, err)
	require.Empty(t, entries, "outbox file must be removed after a confirmed commit")
}

// deleteMurmurLikeCLI deletes a murmur the way `ox murmur delete` does: under
// the repo lock, dequeue every copy first, then remove and commit the file.
func deleteMurmurLikeCLI(t *testing.T, ledgerDir string, p MurmurPayload) {
	t.Helper()
	id := strings.TrimSuffix(filepath.Base(p.RelPath), ".json")
	require.NoError(t, gitutil.WithRepoLock(t.Context(), ledgerDir, func() error {
		removed, err := RemoveQueuedMurmur(ledgerDir, id)
		require.True(t, removed, "the failed commit must have left the note queued")
		if err != nil {
			return err
		}
		gitInDir(t, ledgerDir, "rm", "-f", "--", p.RelPath)
		_, err = gitutil.CommitLedgerSnapshot(t.Context(), ledgerDir, "murmur: delete "+id)
		return err
	}))
}

// Failure prevented: a deleted murmur comes back. The drain stages a note, its
// commit fails, the coworker deletes the note, and the next drain rewrites
// and publishes it from the queued copy.
func TestDrainMurmurOutbox_DeletedAfterFailedCommitStaysDeleted(t *testing.T) {
	isolateMurmurOutbox(t)
	ledgerDir, _ := initGitRepoWithCommit(t)
	p := makeOutboxMurmur(t, ledgerDir, "regret this note", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(ledgerDir, p))

	// A held branch ref lock makes the drain's commit fail after it staged the note.
	branch := strings.TrimSpace(gitCmd(t, ledgerDir, "symbolic-ref", "--short", "HEAD"))
	refLock := filepath.Join(ledgerDir, ".git", "refs", "heads", branch+".lock")
	require.NoError(t, os.WriteFile(refLock, nil, 0o644))
	s := newDrainScheduler(t, ledgerDir)
	s.drainMurmurOutbox(t.Context())
	require.FileExists(t, filepath.Join(ledgerDir, p.RelPath), "the failed drain staged the note")
	require.NotContains(t, gitLog(t, ledgerDir, "data/murmurs/"), "murmur: regret this note")
	require.NoError(t, os.Remove(refLock))

	deleteMurmurLikeCLI(t, ledgerDir, p)
	s.drainMurmurOutbox(t.Context())

	require.NotContains(t, gitLog(t, ledgerDir, "data/murmurs/"), "murmur: regret this note")
	require.NoFileExists(t, filepath.Join(ledgerDir, p.RelPath))
	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// Failure prevented: a drain that read a note before the coworker deleted it
// still commits its in-memory copy.
func TestWriteAndCommitMurmur_SkipsNoteDequeuedAfterRead(t *testing.T) {
	isolateMurmurOutbox(t)
	ledgerDir, _ := initGitRepoWithCommit(t)
	p := makeOutboxMurmur(t, ledgerDir, "read then deleted", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(ledgerDir, p))
	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)

	id := strings.TrimSuffix(filepath.Base(p.RelPath), ".json")
	removed, err := RemoveQueuedMurmur(ledgerDir, id)
	require.NoError(t, err)
	require.True(t, removed)

	err = writeAndCommitMurmur(t.Context(), ledgerDir, entries[0].payload, entries[0].path)
	require.ErrorIs(t, err, errMurmurDequeued)
	require.NoFileExists(t, filepath.Join(ledgerDir, p.RelPath))
	require.Empty(t, strings.TrimSpace(gitLog(t, ledgerDir, "data/murmurs/")))
}

func TestMurmurOutbox_RetriesAfterGCLockReleases(t *testing.T) {
	isolateMurmurOutbox(t)
	bare, dir, _ := setupRacingLedger(t)
	before := getGitSHA(t, dir)
	scheduler := newPullTestScheduler(t, dir)
	workspace := &WorkspaceState{ID: "ledger", Type: WorkspaceTypeLedger, Path: dir, Exists: true}
	scheduler.workspaceRegistry.ledger = workspace
	scheduler.workspaceRegistry.workspaces[workspace.ID] = workspace
	scheduler.SetWhisperRegistry(NewWhisperRegistry(openTestStore(t), nil))
	service := &daemonServiceImpl{d: &Daemon{scheduler: scheduler, logger: scheduler.logger}}
	ts := time.Now().UTC()
	queued := makeOutboxMurmur(t, dir, "queued before GC", ts)
	live := makeOutboxMurmur(t, dir, "published during GC", ts)
	require.NoError(t, WriteOutboxMurmur(dir, queued))

	func() {
		lockPath := dir + ".gc-lock"
		lock, err := acquireGCLock(lockPath)
		require.NoError(t, err)
		defer releaseGCLock(lock, lockPath)

		require.NoError(t, service.queueMurmur(live))
		scheduler.drainMurmurOutbox(t.Context())
		require.Equal(t, before, getGitSHA(t, dir), "GC is already preserving this checkout")
		require.NoFileExists(t, filepath.Join(dir, queued.RelPath))
		require.NoFileExists(t, filepath.Join(dir, live.RelPath))
		entries, err := ReadOutboxMurmurs(dir)
		require.NoError(t, err)
		require.Len(t, entries, 2, "both murmurs must survive for another drain")
		require.NoFileExists(t, filepath.Join(MurmurOutboxDir(dir), filepath.Base(live.RelPath)),
			"a publish during GC must queue outside the checkout being swapped")
	}()

	require.Equal(t, before, gitCmd(t, bare, "rev-parse", "refs/heads/main"))
	require.NoError(t, scheduler.doPull(t.Context(), nil, false, false))
	for _, payload := range []MurmurPayload{queued, live} {
		require.JSONEq(t, string(payload.MurmurJSON), gitCmd(t, bare, "show", "refs/heads/main:"+payload.RelPath))
	}
	entries, err := ReadOutboxMurmurs(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestDrainMurmurOutbox_RetainsEntryWhileTeamCheckoutIsLocked(t *testing.T) {
	isolateMurmurOutbox(t)
	if testing.Short() {
		t.Skip("short: shells git")
	}
	team, before := initGitRepoWithCommit(t)
	p := makeOutboxMurmur(t, team, "team message", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(team, p))
	s := newDrainScheduler(t, team)
	s.workspaceRegistry.workspaces["ledger"].Type = WorkspaceTypeTeamContext

	require.NoError(t, gitutil.WithPreCloneLock(t.Context(), team, func() error {
		s.drainMurmurOutbox(t.Context())
		require.Equal(t, before, getGitSHA(t, team))
		require.NoFileExists(t, filepath.Join(team, p.RelPath))
		entries, err := ReadOutboxMurmurs(team)
		require.NoError(t, err)
		require.Len(t, entries, 1, "a Team Context reclone must leave the queued murmur intact")
		return nil
	}))

	s.drainMurmurOutbox(t.Context())
	require.Contains(t, gitLog(t, team, p.RelPath), "murmur: team message")
	entries, err := ReadOutboxMurmurs(team)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestWriteAndCommitMurmur_RefusesConflictMarkers(t *testing.T) {
	if testing.Short() {
		t.Skip("short: shells git")
	}
	ledgerDir, before := initGitRepoWithCommit(t)
	p := makeOutboxMurmur(t, ledgerDir, "do not publish", time.Now().UTC())
	p.MurmurJSON = []byte("<<<<<<< Updated upstream\n{}\n=======\n{}\n>>>>>>> Stashed changes\n")

	err := writeAndCommitMurmur(context.Background(), ledgerDir, p, "")
	require.ErrorContains(t, err, "invalid murmur JSON")
	require.NoFileExists(t, filepath.Join(ledgerDir, p.RelPath), "reject malformed JSON before writing")
	require.Equal(t, before, getGitSHA(t, ledgerDir), "validation failure must not advance HEAD")
}

// TestWriteAndCommitMurmur_ScopesCommitToOwnPath verifies the commit is scoped
// to the murmur's own RelPath, not the whole data/murmurs/ tree. Failure
// prevented: a bare `git commit -m` over data/murmurs/ would sweep in a
// neighbor's unrelated staged edit under that directory into this murmur's
// commit — misattributing it and leaving nothing else staged to publish it
// under its own message.
func TestWriteAndCommitMurmur_ScopesCommitToOwnPath(t *testing.T) {
	if testing.Short() {
		t.Skip("short: shells git")
	}
	ledgerDir, _ := initGitRepoWithCommit(t)
	p := makeOutboxMurmur(t, ledgerDir, "scoped commit", time.Now().UTC())

	// A valid, unrelated file staged under data/murmurs/ before the murmur
	// commit runs — the neighbor this commit must not sweep in.
	unrelatedRel := filepath.Join("data", "murmurs", "unrelated.json")
	unrelatedAbs := filepath.Join(ledgerDir, unrelatedRel)
	require.NoError(t, os.MkdirAll(filepath.Dir(unrelatedAbs), 0o755))
	require.NoError(t, os.WriteFile(unrelatedAbs, []byte(`{"unrelated":true}`), 0o644))
	out, err := exec.Command("git", "-C", ledgerDir, "add", "--sparse", "--", unrelatedRel).CombinedOutput()
	require.NoError(t, err, "git add unrelated file failed: %s", out)

	require.NoError(t, writeAndCommitMurmur(context.Background(), ledgerDir, p, ""))

	committedFiles := strings.TrimSpace(mustGitOutput(t, ledgerDir, "show", "--name-only", "--format=", "HEAD"))
	require.Equal(t, filepath.ToSlash(p.RelPath), filepath.ToSlash(committedFiles),
		"the murmur commit must contain ONLY the murmur's own path")

	staged := strings.TrimSpace(mustGitOutput(t, ledgerDir, "diff", "--cached", "--name-only"))
	require.Equal(t, filepath.ToSlash(unrelatedRel), filepath.ToSlash(staged),
		"the neighbor's staged edit must survive, untouched, for its own commit")
}

func mustGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	require.NoError(t, err, "git %v failed", args)
	return string(out)
}

// TestDrainMurmurOutbox_DropsStale verifies murmurs older than the 24h window are
// discarded (deleted, never committed) so day-old WIP never resurfaces.
func TestDrainMurmurOutbox_DropsStale(t *testing.T) {
	isolateMurmurOutbox(t)
	if testing.Short() {
		t.Skip("short: shells git")
	}
	ledgerDir, _ := initGitRepoWithCommit(t)
	stale := time.Now().UTC().Add(-time.Duration(ledger.MaxMurmurWindowHours+1) * time.Hour)
	p := makeOutboxMurmur(t, ledgerDir, "ancient murmur", stale)
	require.NoError(t, WriteOutboxMurmur(ledgerDir, p))

	s := newDrainScheduler(t, ledgerDir)
	s.drainMurmurOutbox(context.Background())

	require.NoFileExists(t, filepath.Join(ledgerDir, p.RelPath), "stale murmur must not be committed")
	require.Empty(t, gitLog(t, ledgerDir, "data/murmurs/"), "stale murmur must not produce a commit")
	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.NoError(t, err)
	require.Empty(t, entries, "stale murmur must be dropped from the outbox")
}

// TestDrainMurmurOutbox_IgnoresUnregisteredTarget verifies the drain only touches
// workspaces in the registry allow-list, and uses the registry path (not the
// file's stored TargetDir) as the commit target. Failure prevented: a crafted
// outbox file redirecting a commit outside the workspace.
func TestDrainMurmurOutbox_IgnoresUnregisteredTarget(t *testing.T) {
	isolateMurmurOutbox(t)
	if testing.Short() {
		t.Skip("short: shells git")
	}
	ledgerDir, _ := initGitRepoWithCommit(t)
	rogueDir := t.TempDir()

	// Queue under the registered ledger, but point the stored TargetDir at a
	// directory the registry does not know about.
	p := makeOutboxMurmur(t, ledgerDir, "trusted target wins", time.Now().UTC())
	p.TargetDir = rogueDir
	require.NoError(t, WriteOutboxMurmur(ledgerDir, p))

	s := newDrainScheduler(t, ledgerDir)
	s.drainMurmurOutbox(context.Background())

	// committed into the registry's ledger, never the rogue dir
	require.FileExists(t, filepath.Join(ledgerDir, p.RelPath))
	require.NoDirExists(t, filepath.Join(rogueDir, "data", "murmurs"))
}

// TestDrainMurmurOutbox_DropsMalformedRelPath verifies a traversal-escaping
// RelPath is rejected and removed rather than committed.
func TestDrainMurmurOutbox_DropsMalformedRelPath(t *testing.T) {
	isolateMurmurOutbox(t)
	if testing.Short() {
		t.Skip("short: shells git")
	}
	ledgerDir, _ := initGitRepoWithCommit(t)
	p := makeOutboxMurmur(t, ledgerDir, "escape attempt", time.Now().UTC())
	p.RelPath = filepath.Join("..", "..", "escape.json")
	require.NoError(t, WriteOutboxMurmur(ledgerDir, p))

	s := newDrainScheduler(t, ledgerDir)
	s.drainMurmurOutbox(context.Background())

	require.Empty(t, strings.TrimSpace(gitLog(t, ledgerDir, "data/murmurs/")))
	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.NoError(t, err)
	require.Empty(t, entries, "malformed murmur must be dropped from the outbox")
}

func TestDrainMurmurOutbox_DropsMalformedInnerJSON(t *testing.T) {
	isolateMurmurOutbox(t)
	for _, raw := range []string{"not JSON", "null", "{}", `{"schema_version":"2"}`} {
		t.Run(raw, func(t *testing.T) {
			target := t.TempDir()
			fakeCheckout(t, target)
			p := makeOutboxMurmur(t, target, "invalid", time.Now().UTC())
			p.MurmurJSON = []byte(raw)
			require.NoError(t, WriteOutboxMurmur(target, p))
			newDrainScheduler(t, target).drainMurmurOutbox(context.Background())
			require.NoDirExists(t, filepath.Join(target, "data"))
			entries, err := ReadOutboxMurmurs(target)
			require.NoError(t, err)
			require.Empty(t, entries)
			require.Error(t, writeAndCommitMurmur(context.Background(), target, p, ""))
		})
	}
}

// Exercise both remote queue injection and a locally queued write into an old
// team checkout that already materialized a tracked symlink.
func TestDrainMurmurOutbox_TeamSymlinks(t *testing.T) {
	if testing.Short() {
		t.Skip("short: shells git")
	}
	isolateMurmurOutbox(t)
	for _, outside := range []bool{false, true} {
		for _, localQueue := range []bool{false, true} {
			t.Run(fmt.Sprintf("outside=%t/localQueue=%t", outside, localQueue), func(t *testing.T) {
				teamDir, _ := initGitRepoWithCommit(t)
				gitCmd(t, teamDir, "config", "core.symlinks", "true")
				p := makeOutboxMurmur(t, teamDir, "must not overwrite", time.Now().UTC())
				victim := filepath.Join(teamDir, ".git", "config")
				if outside {
					victim = filepath.Join(t.TempDir(), "victim")
					require.NoError(t, os.WriteFile(victim, []byte("unchanged"), 0o600))
				}
				before, err := os.ReadFile(victim)
				require.NoError(t, err)
				link := filepath.Join(teamDir, p.RelPath)
				require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
				if err := os.Symlink(victim, link); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				legacy := filepath.Join(teamDir, ".sageox", "cache", "murmur-outbox", filepath.Base(p.RelPath))
				require.NoError(t, os.MkdirAll(filepath.Dir(legacy), 0o755))
				raw, err := json.Marshal(p)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(legacy, raw, 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(teamDir, ".sageox", "sync.manifest"), []byte("version 1\ninclude /.sageox/\ninclude /data/murmurs/\n"), 0o644))
				gitCmd(t, teamDir, "add", "-f", "--", ".sageox", p.RelPath)
				gitCmd(t, teamDir, "commit", "-m", "remote symlink and outbox")
				head := getGitSHA(t, teamDir)
				if localQueue {
					require.NoError(t, WriteOutboxMurmur(teamDir, p))
				}
				s := newDrainScheduler(t, teamDir)
				s.workspaceRegistry.workspaces["ledger"].Type = WorkspaceTypeTeamContext
				s.drainMurmurOutbox(context.Background())
				after, err := os.ReadFile(victim)
				require.NoError(t, err)
				require.Equal(t, before, after)
				require.Equal(t, head, getGitSHA(t, teamDir))
				require.FileExists(t, legacy, "remote queue is not consumed or migrated")
				entries, err := ReadOutboxMurmurs(teamDir)
				require.NoError(t, err)
				if localQueue {
					require.Len(t, entries, 1, "failed write remains queued")
				} else {
					require.Empty(t, entries, "remote content is not a local queue")
				}
			})
		}
	}
}

func TestMurmurOutbox_DrainsMurmursQueuedBeforeClone(t *testing.T) {
	if testing.Short() {
		t.Skip("short: local Ledger clone and commit")
	}
	isolateMurmurOutbox(t)
	source, _ := initGitRepoWithCommit(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "ledger")
	p := makeOutboxMurmur(t, target, "queued before clone", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(target, p))
	require.NoDirExists(t, target)

	clone := exec.CommandContext(t.Context(), "git", "clone", source, target)
	clone.Dir = parent
	out, err := clone.CombinedOutput()
	require.NoError(t, err, "%s", out)
	newDrainScheduler(t, target).drainMurmurOutbox(t.Context())

	require.FileExists(t, filepath.Join(target, p.RelPath))
	require.Contains(t, gitLog(t, target, "data/murmurs/"), "murmur: queued before clone")
	entries, err := ReadOutboxMurmurs(target)
	require.NoError(t, err)
	require.Empty(t, entries, "the cached note is removed only after the commit")
}

// Failure prevented: a note queued while GC has moved the checkout aside
// recreates the checkout path, or is lost when the new clone is installed.
func TestWriteOutboxMurmur_NeverRecreatesMovedCheckout(t *testing.T) {
	isolateMurmurOutbox(t)
	target := filepath.Join(t.TempDir(), "ledger")
	require.NoError(t, os.Mkdir(target, 0o755))
	fakeCheckout(t, target)
	p := makeOutboxMurmur(t, target, "queued during swap", time.Now().UTC())
	aside := target + ".gc-old"
	require.NoError(t, os.Rename(target, aside))

	require.NoError(t, WriteOutboxMurmur(target, p))
	require.NoDirExists(t, target)

	require.NoError(t, os.Rename(aside, target)) // the swap installs a clone
	entries, err := ReadOutboxMurmurs(target)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, p.RelPath, entries[0].payload.RelPath)
}

// Failure prevented: a note the CLI queued with a running daemon waits for the
// next periodic sync instead of publishing when the daemon is told about it.
func TestPublishQueuedMurmurs_CommitsWithoutAPull(t *testing.T) {
	if testing.Short() {
		t.Skip("short: shells git")
	}
	isolateMurmurOutbox(t)
	ledgerDir, _ := initGitRepoWithCommit(t)
	p := makeOutboxMurmur(t, ledgerDir, "told the daemon", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(ledgerDir, p))
	s := newDrainScheduler(t, ledgerDir)
	s.triggerChan = make(chan struct{}, 1)

	s.PublishQueuedMurmurs(t.Context())

	require.Contains(t, gitLog(t, ledgerDir, "data/murmurs/"), "murmur: told the daemon")
	require.Len(t, s.triggerChan, 1, "a sync follows to push the commit")
	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestGCCarriesMurmurOutbox(t *testing.T) {
	isolateMurmurOutbox(t)
	oldClone, newClone := t.TempDir(), t.TempDir()
	fakeCheckout(t, oldClone)
	fakeCheckout(t, newClone)
	p := makeOutboxMurmur(t, oldClone, "queued during gc", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(oldClone, p))

	require.NoError(t, gcCarryPlanRetries(oldClone, newClone))
	entries, err := ReadOutboxMurmurs(newClone)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestMurmurOutboxReadsLegacyCacheAfterCloningThroughAlias(t *testing.T) {
	isolateMurmurOutbox(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	target := filepath.Join(alias, "ledger")
	p := makeOutboxMurmur(t, target, "queued before clone", time.Now().UTC())
	require.NoError(t, writeOutboxMurmur(murmurOutboxCacheDir(target), p))
	require.Equal(t, murmurPendingDir(filepath.Join(root, "ledger")), MurmurOutboxDir(target))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "ledger", ".git"), 0o755))

	entries, err := ReadOutboxMurmurs(target)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, p.RelPath, entries[0].payload.RelPath)
}

func TestBlueGreenGCSharesLockWithWorkspacePathWithTrailingSeparator(t *testing.T) {
	dir := t.TempDir()
	lockPath := dir + ".gc-lock"
	lock, err := acquireGCLock(lockPath)
	require.NoError(t, err)
	defer releaseGCLock(lock, lockPath)

	scheduler := newPullTestScheduler(t, dir)
	workspace := WorkspaceState{ID: "ledger", Type: WorkspaceTypeLedger, Path: dir + string(filepath.Separator), Exists: true}
	require.Equal(t, gcSkippedLocked, scheduler.runBlueGreenGC(t.Context(), workspace))
}

// waitForBackgroundDrain waits until a drain started by PublishMurmur has
// written the note to the checkout, then until that drain has finished.
func waitForBackgroundDrain(t *testing.T, s *SyncScheduler, ledgerDir string, p MurmurPayload) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(ledgerDir, p.RelPath))
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "the background drain must reach the note")
	s.murmurDrainMu.Lock()
	s.murmurDrainMu.Unlock() //nolint:staticcheck // waits out the running drain
}

// Failure prevented (#1863): a file-watcher murmur whose commit fails stays
// staged with nothing to retry it, so no teammate ever receives it.
func TestPublishMurmur_FailedCommitIsQueuedAndRetried(t *testing.T) {
	isolateMurmurOutbox(t)
	if testing.Short() {
		t.Skip("short: shells git")
	}
	ledgerDir, _ := initGitRepoWithCommit(t)
	scheduler := newDrainScheduler(t, ledgerDir)
	service := &daemonServiceImpl{d: &Daemon{scheduler: scheduler, logger: scheduler.logger}}
	p := makeOutboxMurmur(t, ledgerDir, "commit fails once", time.Now().UTC())

	// A held branch ref lock makes the commit fail after the note is staged.
	branch := strings.TrimSpace(gitCmd(t, ledgerDir, "symbolic-ref", "--short", "HEAD"))
	lockFile := filepath.Join(ledgerDir, ".git", "refs", "heads", branch+".lock")
	require.NoError(t, os.WriteFile(lockFile, nil, 0o600))

	service.PublishMurmur(p)
	waitForBackgroundDrain(t, scheduler, ledgerDir, p)
	require.NotContains(t, gitLog(t, ledgerDir, "data/murmurs/"), "murmur: commit fails once")
	// In the checkout's own queue, which every process and `ox murmur delete` see.
	require.FileExists(t, filepath.Join(MurmurOutboxDir(ledgerDir), filepath.Base(p.RelPath)))

	require.NoError(t, os.Remove(lockFile))
	scheduler.drainMurmurOutbox(t.Context())

	require.Contains(t, gitLog(t, ledgerDir, "data/murmurs/"), "murmur: commit fails once")
	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.NoError(t, err)
	require.Empty(t, entries, "the retry removes the queued copy")
}

// Failure prevented: an invalid or untrusted payload is queued and retried
// every sync for 24 hours.
func TestPublishMurmur_RejectedPayloadIsNotQueued(t *testing.T) {
	isolateMurmurOutbox(t)
	if testing.Short() {
		t.Skip("short: shells git")
	}
	ledgerDir, _ := initGitRepoWithCommit(t)
	scheduler := newDrainScheduler(t, ledgerDir)
	service := &daemonServiceImpl{d: &Daemon{scheduler: scheduler, logger: scheduler.logger}}
	outside := t.TempDir()
	unregistered := makeOutboxMurmur(t, outside, "not a registered workspace", time.Now().UTC())
	malformed := makeOutboxMurmur(t, ledgerDir, "malformed", time.Now().UTC())
	malformed.MurmurJSON = []byte("not JSON")

	for _, p := range []MurmurPayload{unregistered, malformed} {
		require.ErrorIs(t, service.queueMurmur(p), errMurmurRejected)
		service.PublishMurmur(p) // validates and queues synchronously
	}
	for _, dir := range []string{ledgerDir, outside} {
		entries, err := ReadOutboxMurmurs(dir)
		require.NoError(t, err)
		require.Empty(t, entries, "a rejected payload must not be queued")
	}

	// Control: a valid note is queued and committed.
	control := makeOutboxMurmur(t, ledgerDir, "control", time.Now().UTC())
	require.NoError(t, service.queueMurmur(control))
	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

// Failure prevented: a note saved to the pending queue because the checkout
// queue is broken is never drained, because the broken queue hides it.
func TestDrainMurmurOutbox_BrokenCheckoutQueueDoesNotHidePendingNotes(t *testing.T) {
	isolateMurmurOutbox(t)
	ledgerDir, _ := initGitRepoWithCommit(t)
	require.NoError(t, os.WriteFile(filepath.Join(ledgerDir, murmurOutboxGitDir), []byte("blocked"), 0o600))
	p := makeOutboxMurmur(t, ledgerDir, "saved beside a broken queue", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(ledgerDir, p))

	newDrainScheduler(t, ledgerDir).drainMurmurOutbox(t.Context())
	require.Contains(t, gitLog(t, ledgerDir, "data/murmurs/"), "murmur: saved beside a broken queue")

	// The delete path must reach the pending copy past the broken queue too.
	q := makeOutboxMurmur(t, ledgerDir, "deleted beside a broken queue", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(ledgerDir, q))
	removed, err := RemoveQueuedMurmur(ledgerDir, strings.TrimSuffix(filepath.Base(q.RelPath), ".json"))
	require.NoError(t, err)
	require.True(t, removed)
}

// An unreadable queue must surface an error without stalling other queues.
func TestDrainMurmurOutbox_UnreadableCheckoutStillDrainsPending(t *testing.T) {
	isolateMurmurOutbox(t)
	ledgerDir, _ := initGitRepoWithCommit(t)
	queue := MurmurOutboxDir(ledgerDir)
	if err := os.Symlink(queue, queue); err != nil {
		t.Skipf("cannot create a symlink loop: %v", err)
	}
	p := makeOutboxMurmur(t, ledgerDir, "pending despite read error", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(ledgerDir, p))
	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.ErrorContains(t, err, "read murmur outbox dir")
	require.Len(t, entries, 1)

	newDrainScheduler(t, ledgerDir).drainMurmurOutbox(t.Context())
	require.Contains(t, gitLog(t, ledgerDir, "data/murmurs/"), "murmur: pending despite read error")
	require.NoFileExists(t, entries[0].path)
}

// Repair must not move the only queued copy into a backup if migration fails.
func TestDoPull_CorruptLedgerWaitsForWritablePendingQueue(t *testing.T) {
	isolateMurmurOutbox(t)
	ledgerDir := t.TempDir()
	fakeCheckout(t, ledgerDir)
	p := makeOutboxMurmur(t, ledgerDir, "keep until repair", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(ledgerDir, p))
	blocked := murmurPendingDir(murmurOutboxTarget(ledgerDir))
	require.NoError(t, os.MkdirAll(filepath.Dir(blocked), 0o700))
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	cfg := DefaultConfig()
	cfg.LedgerPath = ledgerDir
	s := NewSyncScheduler(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.ErrorContains(t, s.doPull(t.Context(), nil, true, true), "keep queued murmurs")
	require.FileExists(t, filepath.Join(ledgerDir, murmurOutboxGitDir, filepath.Base(p.RelPath)))

	require.NoError(t, os.Remove(blocked))
	require.NoError(t, s.doPull(t.Context(), nil, true, true))
	require.NoDirExists(t, ledgerDir)
	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, p.RelPath, entries[0].payload.RelPath)
}

// Failure prevented: repairing a corrupt Ledger either never moves it aside,
// so it is never recloned, or strands a note queued while the repair ran.
func TestDoPull_CorruptLedgerRepairKeepsQueuedNotes(t *testing.T) {
	if testing.Short() {
		t.Skip("short: runs git to classify the corrupt repo")
	}
	tests := []struct {
		name    string
		corrupt func(t *testing.T, ledgerDir string)
		late    bool // queue a note between the first pass and the move
	}{
		{"broken worktree link", func(t *testing.T, ledgerDir string) {
			require.NoError(t, os.WriteFile(filepath.Join(ledgerDir, ".git"), []byte("gitdir: /nowhere\n"), 0o644))
		}, false},
		{"note queued during the repair", fakeCheckout, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateMurmurOutbox(t)
			ledgerDir := filepath.Join(t.TempDir(), "ledger")
			require.NoError(t, os.Mkdir(ledgerDir, 0o755))
			tt.corrupt(t, ledgerDir)
			cfg := DefaultConfig()
			cfg.LedgerPath = ledgerDir
			scheduler := NewSyncScheduler(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
			p := makeOutboxMurmur(t, ledgerDir, "queued during repair", time.Now().UTC())
			if tt.late {
				scheduler.ledgerRepairTestHook = func() {
					require.NoError(t, WriteOutboxMurmur(ledgerDir, p))
					require.FileExists(t, filepath.Join(ledgerDir, murmurOutboxGitDir, filepath.Base(p.RelPath)))
				}
			}

			require.NoError(t, scheduler.doPull(t.Context(), nil, true, true))
			backups, _ := filepath.Glob(ledgerDir + ".bak.*")
			require.Len(t, backups, 1, "the corrupt Ledger must move aside for a reclone")
			if tt.late {
				entries, err := ReadOutboxMurmurs(ledgerDir)
				require.NoError(t, err)
				require.Len(t, entries, 1, "the note must wait for the reclone, not stay in the backup")
				require.Equal(t, p.RelPath, entries[0].payload.RelPath)
			}
		})
	}
}

// Failure prevented: a file-watcher note is dropped when its GC lock cannot
// be created, because the watcher already cleared its batch.
func TestQueueMurmur_LockFailureUsesPendingQueue(t *testing.T) {
	isolateMurmurOutbox(t)
	ledgerDir := filepath.Join(t.TempDir(), "gone", "ledger") // no parent for the lock
	scheduler := newDrainScheduler(t, ledgerDir)
	service := &daemonServiceImpl{d: &Daemon{scheduler: scheduler, logger: scheduler.logger}}
	p := makeOutboxMurmur(t, ledgerDir, "lock unavailable", time.Now().UTC())

	require.NoError(t, service.queueMurmur(p))
	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

// Failure prevented: a drain stages a note during a paused rebase, and the
// staging marks the rebase conflict resolved.
func TestWriteAndCommitMurmur_RefusesBeforeStagingMidRebase(t *testing.T) {
	isolateMurmurOutbox(t)
	ledgerDir, _ := initGitRepoWithCommit(t)
	require.NoError(t, os.Mkdir(filepath.Join(ledgerDir, ".git", "rebase-merge"), 0o755))
	p := makeOutboxMurmur(t, ledgerDir, "during rebase", time.Now().UTC())

	require.Error(t, writeAndCommitMurmur(t.Context(), ledgerDir, p, ""))
	require.NoFileExists(t, filepath.Join(ledgerDir, p.RelPath))
	require.Empty(t, strings.TrimSpace(gitCmd(t, ledgerDir, "diff", "--cached", "--name-only")))
}

// Failure prevented: repairing a corrupt Ledger moves its queued notes into
// the backup, and the re-cloned Ledger never publishes them.
func TestMovePendingMurmursOutOfCheckout_KeepsNotesForTheReclone(t *testing.T) {
	isolateMurmurOutbox(t)
	ledgerDir := filepath.Join(t.TempDir(), "ledger")
	require.NoError(t, os.Mkdir(ledgerDir, 0o755))
	fakeCheckout(t, ledgerDir)
	p := makeOutboxMurmur(t, ledgerDir, "queued in a corrupt Ledger", time.Now().UTC())
	require.NoError(t, WriteOutboxMurmur(ledgerDir, p))
	require.FileExists(t, filepath.Join(ledgerDir, murmurOutboxGitDir, filepath.Base(p.RelPath)))

	require.NoError(t, movePendingMurmursOutOfCheckout(ledgerDir, ledgerDir))
	require.NoError(t, os.Rename(ledgerDir, ledgerDir+".bak"))
	require.NoError(t, os.Mkdir(ledgerDir, 0o755))
	fakeCheckout(t, ledgerDir) // the re-clone

	entries, err := ReadOutboxMurmurs(ledgerDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, p.RelPath, entries[0].payload.RelPath)
}

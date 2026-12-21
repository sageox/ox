package gitutil

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	deletedSession  = "2026-09-28T13-40-alice-ses_deleted"
	keptSession     = "2026-09-28T13-41-alice-ses_kept"
	newSessionName  = "2026-09-28T15-02-bob-ses_new"
	resurrectedFile = "sessions/" + deletedSession + "/summary.md"
)

func writeSession(t *testing.T, repo, name, meta string, extra ...string) {
	t.Helper()
	dir := filepath.Join(repo, "sessions", name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "meta.json"), []byte(meta), 0o644))
	for _, file := range extra {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte("finalized "+name+"\n"), 0o644))
	}
}

// TestPush_SessionDeletedUpstreamStaysDeleted: once a teammate deletes a
// session from the Ledger, another clone's finalize work for it cannot
// publish it again, whether that work was committed before the delete was
// pulled (the rebase replays it) or after (a stale local copy).
// Failure prevented: deleted, possibly private, content made public again
// on a public Ledger (sageox/ox#1103).
func TestPush_SessionDeletedUpstreamStaysDeleted(t *testing.T) {
	if testing.Short() {
		t.Skip("short: two clones and real pushes")
	}
	for _, path := range []string{"finalize committed before the pull", "stale copy committed after the pull", "two stale commits change the session"} {
		t.Run(path, func(t *testing.T) {
			useFreshFixtureRules(t)
			a, bare := initBareRemoteRepo(t)
			writeSession(t, a, deletedSession, `{"title":""}`, "raw.jsonl")
			writeSession(t, a, keptSession, `{"title":""}`, "raw.jsonl")
			run(t, a, "git", "add", "sessions")
			run(t, a, "git", "commit", "-q", "--no-verify", "-m", "record sessions")
			run(t, a, "git", "push", "-q")

			// Clone B: the owner deletes one session and pushes.
			b := filepath.Join(t.TempDir(), "b")
			run(t, "", "git", "clone", "-q", bare, b)
			run(t, b, "git", "rm", "-r", "-q", "sessions/"+deletedSession)
			run(t, b, "git", "-c", "user.name=B", "-c", "user.email=b@test.local", "commit", "-q", "--no-verify", "-m", "delete session")
			run(t, b, "git", "push", "-q")

			if path != "finalize committed before the pull" {
				run(t, a, "git", "pull", "-q", "--rebase")
				require.NoDirExists(t, filepath.Join(a, "sessions", deletedSession))
				deleted, err := SessionDeletedUpstream(context.Background(), a, deletedSession, "")
				require.NoError(t, err)
				require.True(t, deleted, "a session the owner deleted must read as deleted")
				for _, name := range []string{keptSession, newSessionName} {
					deleted, err := SessionDeletedUpstream(context.Background(), a, name, "")
					require.NoError(t, err)
					require.False(t, deleted, "%s was never deleted upstream", name)
				}
			}

			// Clone A: its finalize work for the deleted session lands in one
			// commit with legitimate work on a kept session and a new one.
			writeSession(t, a, deletedSession, `{"title":"Deleted content"}`, "raw.jsonl", "summary.md")
			writeSession(t, a, keptSession, `{"title":"Kept"}`)
			writeSession(t, a, newSessionName, `{"title":"New"}`, "raw.jsonl")
			run(t, a, "git", "add", "sessions")
			run(t, a, "git", "commit", "-q", "--no-verify", "-m", "finalize sessions")
			if path == "two stale commits change the session" {
				// The first commit's meta.json then matches neither HEAD nor the
				// worktree, which a plain index removal refuses.
				writeSession(t, a, deletedSession, `{"title":"Deleted content, again"}`)
				run(t, a, "git", "commit", "-q", "--no-verify", "-am", "finalize session again")
			}

			require.NoError(t, PushWithRetry(context.Background(), a, PushOpts{
				MaxRetries:          3,
				OpTimeout:           20 * time.Second,
				AutoResolvePrefixes: []string{"sessions/"},
				DropDeletedSessions: true,
			}))

			// The deleted session is absent at the tip AND its finalize
			// content never reached the remote's history.
			assert.Empty(t, gitOut(t, bare, "ls-tree", "--name-only", "HEAD", "--", "sessions/"+deletedSession))
			assert.Empty(t, gitOut(t, bare, "log", "--all", "--format=%H", "--", resurrectedFile))
			// The rest of the same commit was published, message intact.
			assert.Equal(t, `{"title":"Kept"}`, gitOut(t, bare, "show", "HEAD:sessions/"+keptSession+"/meta.json"))
			assert.Equal(t, `{"title":"New"}`, gitOut(t, bare, "show", "HEAD:sessions/"+newSessionName+"/meta.json"))
			assert.Equal(t, "finalize sessions", gitOut(t, bare, "log", "-1", "--format=%s"))
			// Clone A matches what it pushed: no copy left to commit again.
			assert.NoDirExists(t, filepath.Join(a, "sessions", deletedSession))
			assert.Empty(t, gitOut(t, a, "status", "--porcelain", "--", "sessions/"+deletedSession))
		})
	}
}

func TestPush_RebasedSummaryDoesNotBlockOtherSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git rebase")
	}
	useFreshFixtureRules(t)
	repo, bare := initBareRemoteRepo(t)
	writeSession(t, repo, deletedSession, `{"session_id":"ses_019abcde-0000-7000-8000-000000000001"}`, "summary.json")
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-qm", "record")
	run(t, repo, "git", "push")
	owner := filepath.Join(t.TempDir(), "owner")
	run(t, "", "git", "clone", "-q", bare, owner)
	run(t, owner, "git", "rm", "-r", "sessions/"+deletedSession)
	run(t, owner, "git", "-c", "user.name=B", "-c", "user.email=b@test.local", "commit", "-qm", "delete session")
	run(t, owner, "git", "push")
	deletion := gitOut(t, bare, "rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "sessions", deletedSession, "summary.json"), []byte(`{"title":"stale edit"}`), 0600))
	writeSession(t, repo, newSessionName, `{}`, "raw.jsonl")
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-qm", "edit summary and add recording")
	require.NoError(t, PushWithRetry(t.Context(), repo, PushOpts{DropDeletedSessions: true, AutoResolvePrefixes: []string{"sessions/"}}))
	assert.Empty(t, gitOut(t, bare, "log", "--format=%H", deletion+"..HEAD", "--", "sessions/"+deletedSession))
	assert.Equal(t, `{}`, gitOut(t, bare, "show", "HEAD:sessions/"+newSessionName+"/meta.json"))
}

// TestDropSessionsDeletedUpstream_DropsCommitThatOnlyReAdds: a commit whose
// whole change was re-adding a deleted session leaves the history instead of
// being pushed empty. Failure prevented: a "finalize session <name>" commit
// for a deleted session published with nothing in it, or refused forever.
func TestDropSessionsDeletedUpstream_DropsCommitThatOnlyReAdds(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git history")
	}
	repo, bare := initBareRemoteRepo(t)
	writeSession(t, repo, deletedSession, `{}`, "raw.jsonl")
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-q", "--no-verify", "-m", "record")
	run(t, repo, "git", "rm", "-r", "-q", "sessions/"+deletedSession)
	run(t, repo, "git", "commit", "-q", "--no-verify", "-m", "delete")
	run(t, repo, "git", "push", "-q")
	upstream := gitOut(t, repo, "rev-parse", "HEAD")

	writeSession(t, repo, deletedSession, `{"title":"x"}`, "summary.md")
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-q", "--no-verify", "-m", "finalize session "+deletedSession)

	dropped, err := DropSessionsDeletedUpstream(context.Background(), repo)
	require.NoError(t, err)
	assert.Equal(t, []string{deletedSession}, dropped)
	assert.Equal(t, upstream, gitOut(t, repo, "rev-parse", "HEAD"))
	assert.Equal(t, upstream, gitOut(t, bare, "rev-parse", "HEAD"))
}

// TestPush_SupersededDraftStillPublishes: a draft placeholder's removal is
// pushed on its own (the daemon batches draft commits) before the recording it
// stood in for is uploaded. That upload is the session's first publication,
// not a re-add of a deleted session. Failure prevented: every session whose
// draft supersede reached the remote first never publishes.
func TestPush_SupersededDraftStillPublishes(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real pushes")
	}
	useFreshFixtureRules(t)
	repo, bare := initBareRemoteRepo(t)
	writeSession(t, repo, newSessionName, `{"draft":true}`)
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-q", "--no-verify", "-m", "session-draft: publish")
	run(t, repo, "git", "rm", "-r", "-q", "sessions/"+newSessionName)
	run(t, repo, "git", "commit", "-q", "--no-verify", "-m", "session-draft: supersede "+newSessionName)
	run(t, repo, "git", "push", "-q")

	writeSession(t, repo, newSessionName, `{"title":"Real"}`, "raw.jsonl", "summary.md")
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-q", "--no-verify", "-m", "session: "+newSessionName)
	require.NoError(t, PushWithRetry(context.Background(), repo, PushOpts{MaxRetries: 1, OpTimeout: 20 * time.Second, DropDeletedSessions: true}))

	assert.Equal(t, `{"title":"Real"}`, gitOut(t, bare, "show", "HEAD:sessions/"+newSessionName+"/meta.json"))
}

// TestPush_OnlyLedgerPushesDropSessions: a push that does not ask for it, such
// as a Team Context's or a project's, leaves a sessions/ directory alone even
// when its upstream once removed one. Failure prevented: a coworker's local
// files outside the Ledger discarded by a rule that only means something there.
func TestPush_OnlyLedgerPushesDropSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real pushes")
	}
	useFreshFixtureRules(t)
	repo, bare := initBareRemoteRepo(t)
	writeSession(t, repo, deletedSession, `{}`)
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-q", "--no-verify", "-m", "add")
	run(t, repo, "git", "rm", "-r", "-q", "sessions/"+deletedSession)
	run(t, repo, "git", "commit", "-q", "--no-verify", "-m", "remove")
	run(t, repo, "git", "push", "-q")

	writeSession(t, repo, deletedSession, `{"note":"mine"}`)
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-q", "--no-verify", "-m", "restore my notes")
	require.NoError(t, PushWithRetry(context.Background(), repo, PushOpts{MaxRetries: 1, OpTimeout: 20 * time.Second}))

	assert.Equal(t, `{"note":"mine"}`, gitOut(t, bare, "show", "HEAD:sessions/"+deletedSession+"/meta.json"))
	assert.FileExists(t, filepath.Join(repo, "sessions", deletedSession, "meta.json"))
}

// TestSessionDeletedUpstream_RecorderClockAhead: a session named by a machine
// whose clock ran ahead still reads as deleted when correctly clocked machines
// published and deleted it. Failure prevented: a history search bounded by the
// time in the name skips both commits and calls the session new, so it is
// published again.
func TestSessionDeletedUpstream_RecorderClockAhead(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git history")
	}
	const skewed = "2027-12-01T09-00-carol-ses_fastclock"
	repo, _ := initBareRemoteRepo(t)
	writeSession(t, repo, skewed, `{}`, "raw.jsonl")
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-q", "--no-verify", "-m", "record")
	run(t, repo, "git", "rm", "-r", "-q", "sessions/"+skewed)
	run(t, repo, "git", "commit", "-q", "--no-verify", "-m", "delete")
	run(t, repo, "git", "push", "-q")

	deleted, err := SessionDeletedUpstream(context.Background(), repo, skewed, "")
	require.NoError(t, err)
	assert.True(t, deleted)
}

func TestSessionDeletedUpstream_UnidentifiedRecording(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git history")
	}
	repo, _ := initBareRemoteRepo(t)
	writeSession(t, repo, deletedSession, `{"session_id":"ses_019abcde-0000-7000-8000-000000000001"}`)
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-qm", "record")
	run(t, repo, "git", "rm", "-r", "sessions/"+deletedSession)
	run(t, repo, "git", "commit", "-qm", "delete")
	run(t, repo, "git", "push")
	deleted, err := SessionDeletedUpstream(t.Context(), repo, deletedSession, "")
	assert.False(t, deleted, "a folder name alone does not identify the local recording")
	assert.ErrorIs(t, err, ErrAmbiguousRecording)

	writeSession(t, repo, deletedSession, `{}`, "raw.jsonl")
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-qm", "unidentified local recording")
	head := gitOut(t, repo, "rev-parse", "HEAD")
	_, err = DropSessionsDeletedUpstream(t.Context(), repo)
	require.ErrorIs(t, err, ErrAmbiguousRecording)
	assert.Equal(t, head, gitOut(t, repo, "rev-parse", "HEAD"))
	assert.FileExists(t, filepath.Join(repo, "sessions", deletedSession, "raw.jsonl"))
}

// A merge can discard a session that only its second parent ever published.
func TestSessionRemovalAcrossMerge(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git merges")
	}
	repo, _ := initBareRemoteRepo(t)
	branch := gitOut(t, repo, "branch", "--show-current")
	run(t, repo, "git", "switch", "-c", "side")
	writeSession(t, repo, deletedSession, `{}`)
	writeSession(t, repo, keptSession, `{"draft":true}`)
	run(t, repo, "git", "add", "sessions")
	run(t, repo, "git", "commit", "-qm", "side records session and draft")
	run(t, repo, "git", "switch", branch)
	run(t, repo, "git", "merge", "--no-ff", "-s", "ours", "-m", "remove both", "side")
	run(t, repo, "git", "push")
	for name, want := range map[string]bool{deletedSession: true, keptSession: false, newSessionName: false} {
		got, err := SessionDeletedUpstream(t.Context(), repo, name, "")
		require.NoError(t, err)
		assert.Equal(t, want, got, name)
	}
}

// A retry must still find the stale commit after a cleanup failure, without
// losing any of the three distinct local versions or unrelated staged work.
func TestSessionCleanupPreservesLocalChanges(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git pushes")
	}
	for _, mode := range []string{"dirty", "retry", "untracked branch"} {
		t.Run(mode, func(t *testing.T) {
			useFreshFixtureRules(t)
			repo, bare := initBareRemoteRepo(t)
			rel := "sessions/" + deletedSession
			writeSession(t, repo, deletedSession, `{}`)
			run(t, repo, "git", "add", "sessions")
			run(t, repo, "git", "commit", "-qm", "record")
			run(t, repo, "git", "rm", "-r", rel)
			run(t, repo, "git", "commit", "-qm", "delete")
			run(t, repo, "git", "push")
			writeSession(t, repo, deletedSession, `{"title":"stale"}`)
			run(t, repo, "git", "add", "sessions")
			run(t, repo, "git", "commit", "-qm", "stale finalize")
			if mode == "untracked branch" {
				run(t, repo, "git", "branch", "--unset-upstream")
				run(t, repo, "git", "config", "push.default", "current")
			}
			if mode == "retry" {
				lock := filepath.Join(repo, ".git", "index.lock")
				require.NoError(t, os.WriteFile(lock, nil, 0600))
				_, err := DropSessionsDeletedUpstream(t.Context(), repo)
				require.Error(t, err)
				require.NoError(t, os.Remove(lock))
			}
			if mode == "dirty" {
				writeSession(t, repo, deletedSession, `{"title":"staged"}`)
				require.NoError(t, os.WriteFile(filepath.Join(repo, "unrelated"), []byte("keep staged"), 0600))
				run(t, repo, "git", "add", rel, "unrelated")
				writeSession(t, repo, deletedSession, `{"title":"unstaged"}`, "notes")
			}
			require.NoError(t, PushWithRetry(t.Context(), repo, PushOpts{DropDeletedSessions: true}))
			assert.Empty(t, gitOut(t, bare, "ls-tree", "HEAD", "--", rel))
			assert.Empty(t, gitOut(t, repo, "ls-files", "--", rel))
			assert.NoDirExists(t, filepath.Join(repo, rel))
			if mode == "dirty" {
				assert.Equal(t, "unrelated", gitOut(t, repo, "diff", "--cached", "--name-only"))
				dirs, err := filepath.Glob(filepath.Join(repo, ".sageox", "cache", "recovery", "deleted-session-*"))
				require.NoError(t, err)
				require.Len(t, dirs, 1)
				assert.Empty(t, gitOut(t, repo, "ls-files", "--others", "--exclude-standard", "--", ".sageox/cache/recovery"))
				run(t, repo, "git", "apply", filepath.Join(dirs[0], "index.patch"))
				for path, want := range map[string]string{
					filepath.Join(repo, rel, "meta.json"):               `{"title":"staged"}`,
					filepath.Join(dirs[0], deletedSession, "meta.json"): `{"title":"unstaged"}`,
					filepath.Join(dirs[0], deletedSession, "notes"):     "finalized " + deletedSession + "\n",
				} {
					got, err := os.ReadFile(path)
					require.NoError(t, err)
					assert.Equal(t, want, string(got))
				}
			}
		})
	}
}

package gitutil

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// strandedAutostashRebase wedges a pull exactly like racedRebase, except the
// parked work is a STAGED add of the same path the racing writer commits
// (a murmur or session file in the field). The abort that follows re-anchors
// on the moved branch, so git cannot put the autostash back cleanly and parks
// it in the stash list instead.
func strandedAutostashRebase(t *testing.T, f *ledgerFixture) {
	t.Helper()
	f.cloudWrites("sessions/cloud/meta.json", `{"s":"cloud"}`, "cloud session")
	f.write(f.local, "sessions/local/meta.json", `{"s":"local"}`)
	f.commitAll(f.local, "local session")
	f.write(f.local, "sessions/raced-1/summary.json", "parked locally")
	f.git(f.local, "add", "sessions/raced-1/summary.json")
	installMidRebaseWriter(t, f.local, "pre-rebase", 1)

	out, ok := f.gitAllowFail(f.local, "pull", "--rebase", "--autostash")
	require.False(t, ok, "the pull must lose the race:\n%s", out)
	require.True(t, IsRebaseInProgress(f.local))
	require.True(t, RebaseBranchMoved(context.Background(), f.local))
}

// TestAbortReportsStrandedAutostash: when the abort cannot re-apply the
// autostash, git leaves it in the stash list and nothing said so; the parked
// work then sat there for weeks (33 entries on one ledger). The abort must name
// the stash. It must also leave the stash alone: it is the only copy.
func TestAbortReportsStrandedAutostash(t *testing.T) {
	recoveries := []struct {
		name    string
		recover func(ctx context.Context, repo string, logger *slog.Logger) error
	}{
		{"AuditAndAbort", func(ctx context.Context, repo string, l *slog.Logger) error {
			return AuditAndAbort(ctx, repo, AuditOpRebase, "test", l)
		}},
		{"AbortOrClearRebase", func(ctx context.Context, repo string, l *slog.Logger) error {
			return AbortOrClearRebase(ctx, repo, "test", l)
		}},
	}
	for _, rc := range recoveries {
		t.Run(rc.name, func(t *testing.T) {
			t.Parallel()
			f := newLedgerFixture(t)
			strandedAutostashRebase(t, f)

			var buf bytes.Buffer
			require.NoError(t, rc.recover(context.Background(), f.local, captureLogger(&buf)))

			stashes, err := ListStashes(context.Background(), f.local)
			require.NoError(t, err)
			require.Len(t, stashes, 1, "the abort could not re-apply the autostash, so git must have parked it")
			require.Equal(t, "autostash", stashes[0].Subject)

			rec := findRecord(parseLogRecords(t, &buf), "autostash left in the stash list; its changes are not in the working tree")
			require.NotNil(t, rec, "the stranded autostash must be reported; log:\n%s", buf.String())
			assert.Equal(t, "autostash_stranded", rec["op"])
			assert.Equal(t, "WARN", rec["level"])
			assert.Equal(t, stashes[0].Ref, rec["stash_ref"])
			assert.Equal(t, stashes[0].SHA, rec["stash_sha"])
		})
	}
}

// TestStashWatch_ReportsLaterEntriesOnceAndIgnoresOthers: only an autostash
// that appeared after the baseline is news, whichever exit of a multi-step flow
// notices it, and it is news once.
func TestStashWatch_ReportsLaterEntriesOnceAndIgnoresOthers(t *testing.T) {
	t.Parallel()
	f := newLedgerFixture(t)
	ctx := context.Background()

	f.write(f.local, "notes.txt", "one")
	f.commitAll(f.local, "notes")
	f.write(f.local, "notes.txt", "two")
	oid := f.git(f.local, "stash", "create")
	f.git(f.local, "stash", "store", "-m", "autostash", oid)
	f.write(f.local, "notes.txt", "three")
	f.git(f.local, "stash", "push", "-m", "my own work")

	watch := WatchStashes(ctx, f.local)
	var buf bytes.Buffer
	assert.Empty(t, watch.Report(ctx, "test", captureLogger(&buf)))
	assert.Empty(t, buf.String(), "nothing new, nothing logged")

	// first exit sees nothing; a later step strands one; a plain stash is not news
	f.write(f.local, "notes.txt", "four")
	oid = f.git(f.local, "stash", "create")
	f.git(f.local, "stash", "store", "-m", "autostash", oid)
	f.write(f.local, "notes.txt", "five")
	f.git(f.local, "stash", "push", "-m", "more of my own work")

	reported := watch.Report(ctx, "test", captureLogger(&buf))
	require.Len(t, reported, 1)
	assert.Equal(t, oid, reported[0].SHA)
	assert.Empty(t, watch.Report(ctx, "test", captureLogger(&buf)), "an entry already reported is not reported again")
}

// TestStashWatch_FailedBaselineReportsNothing: if the baseline listing failed,
// every autostash that already existed would look new. A false alarm on each
// pre-existing entry is worse than a missed report the doctor check backstops.
func TestStashWatch_FailedBaselineReportsNothing(t *testing.T) {
	t.Parallel()
	f := newLedgerFixture(t)
	ctx := context.Background()
	notARepo := t.TempDir()

	watch := WatchStashes(ctx, notARepo)
	require.NoError(t, exec.Command("git", "init", "-q", notARepo).Run())
	f.git(notARepo, "config", "user.email", "person@test.sageox.ai")
	f.git(notARepo, "config", "user.name", "Person A")
	f.write(notARepo, "a.txt", "one")
	f.commitAll(notARepo, "base")
	f.write(notARepo, "a.txt", "two")
	oid := f.git(notARepo, "stash", "create")
	f.git(notARepo, "stash", "store", "-m", "autostash", oid)

	var buf bytes.Buffer
	assert.Empty(t, watch.Report(ctx, "test", captureLogger(&buf)))
	assert.Empty(t, buf.String())
}

// TestStashWatch_NestedWatchesReportOnce: timeout recovery inside a pull runs
// AuditAndAbort, whose own watch reports the autostash the abort parks; the
// pull's outer watch then sees the same stash. Each stash warns once.
func TestStashWatch_NestedWatchesReportOnce(t *testing.T) {
	t.Parallel()
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.write(f.local, "notes.txt", "one")
	f.commitAll(f.local, "notes")

	var buf bytes.Buffer
	logger := captureLogger(&buf)
	outer := WatchStashes(ctx, f.local)
	inner := WatchStashes(ctx, f.local)

	f.write(f.local, "notes.txt", "two")
	oid := f.git(f.local, "stash", "create")
	f.git(f.local, "stash", "store", "-m", "autostash", oid)

	require.Len(t, inner.Report(ctx, "inner", logger), 1)
	assert.Empty(t, outer.Report(ctx, "outer", logger), "the outer watch must not report what the inner one did")
	assert.Equal(t, 1, strings.Count(buf.String(), `"op":"autostash_stranded"`), "one warning per stash:\n%s", buf.String())
}

// TestStashWatch_RecoverHintQuotesThePath: the hint is meant to be pasted.
func TestStashWatch_RecoverHintQuotesThePath(t *testing.T) {
	t.Parallel()
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.write(f.local, "notes.txt", "one")
	f.commitAll(f.local, "notes")
	odd := filepath.Join(t.TempDir(), "it's a $(ledger); x")
	require.NoError(t, os.Rename(f.local, odd))

	watch := WatchStashes(ctx, odd)
	f.write(odd, "notes.txt", "two")
	oid := f.git(odd, "stash", "create")
	f.git(odd, "stash", "store", "-m", "autostash", oid)

	var buf bytes.Buffer
	require.Len(t, watch.Report(ctx, "test", captureLogger(&buf)), 1)
	rec := findRecord(parseLogRecords(t, &buf), "autostash left in the stash list; its changes are not in the working tree")
	require.NotNil(t, rec)
	hint, _ := rec["recover"].(string)
	out, err := exec.Command("sh", "-c", hint).CombinedOutput()
	require.NoError(t, err, "the hint must run as pasted: %s\n%s", hint, out)
	assert.Contains(t, string(out), "notes.txt")
}

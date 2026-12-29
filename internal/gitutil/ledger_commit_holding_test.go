package gitutil

import (
	"context"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/lfs/pointer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func holdingPointer(digit string) string {
	return "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat(digit, 64) + "\nsize 42\n"
}

// newHoldingRepo is a ledger clone with a real bare remote and an upstream, so
// "the commit is pushable" is asserted by pushing, not by inspection.
func newHoldingRepo(t *testing.T) (repo, remote string) {
	t.Helper()
	repo = newSnapshotRepo(t)
	remote = t.TempDir()
	gitInRepo(t, remote, "init", "--bare", "-b", "main")
	gitInRepo(t, repo, "remote", "add", "origin", remote)
	gitInRepo(t, repo, "push", "-u", "origin", "main")
	return repo, remote
}

func stageSession(t *testing.T, repo, name string, files map[string]string) {
	t.Helper()
	for file, content := range files {
		writeGitutilFixture(t, repo, "sessions/"+name+"/"+file, content)
	}
	gitInRepo(t, repo, "add", "--sparse", "sessions/"+name)
}

// uploadedSet is a deterministic PointerVerifier: only pointers whose OID digit
// is in the set count as uploaded.
func uploadedSet(digits ...string) PointerVerifier {
	known := map[string]bool{}
	for _, d := range digits {
		known["sha256:"+strings.Repeat(d, 64)] = true
	}
	return func(_ context.Context, _ string, pointers []LedgerPointer) (map[string]string, error) {
		unproven := map[string]string{}
		for _, p := range pointers {
			if !known[p.OID] {
				unproven[p.Path] = "not on the store"
			}
		}
		return unproven, nil
	}
}

func headSessionPointers(t *testing.T, repo string) map[string]string {
	t.Helper()
	out := gitInRepo(t, repo, "ls-tree", "-r", "--name-only", "HEAD", "--", "sessions/")
	found := map[string]string{}
	for _, path := range strings.Fields(out) {
		if oid, _, err := pointer.Parse(headBlob(t, repo, path)); err == nil {
			found[path] = oid
		}
	}
	return found
}

// One bad session must not hold back the clean one, and what is committed must
// push to a real remote.
func TestCommitLedgerSnapshotHolding_GuardRefusedSessionIsHeldAlone(t *testing.T) {
	t.Parallel()
	repo, remote := newHoldingRepo(t)
	stageSession(t, repo, "clean", map[string]string{
		"meta.json":    `{"session_name":"clean"}`,
		"raw.jsonl":    holdingPointer("a"),
		"summary.json": `{"title":"ordinary notes"}`,
	})
	stageSession(t, repo, "bad", map[string]string{
		"meta.json":    `{"session_name":"bad"}`,
		"raw.jsonl":    holdingPointer("b"),
		"summary.json": `{"title":"` + syntheticAWSKey + `"}`,
	})
	writeGitutilFixture(t, repo, "notes/ok.md", "plain note\n")
	gitInRepo(t, repo, "add", "--sparse", "notes")

	report, err := CommitLedgerSnapshotHolding(context.Background(), repo, "auto", uploadedSet("a", "b"), ":/")
	require.NoError(t, err)

	assert.True(t, report.Committed)
	assert.Equal(t, 3, report.Offered)
	assert.Equal(t, 2, report.Included)
	require.Len(t, report.Held, 1)
	assert.Equal(t, "sessions/bad", report.Held[0].Unit)
	assert.Equal(t, 3, report.Held[0].Files)
	assert.Contains(t, report.Held[0].Reason, "secret guard")
	assert.NotContains(t, report.Held[0].Reason, syntheticAWSKey)

	assert.True(t, headHasPath(t, repo, "sessions/clean/raw.jsonl"))
	assert.True(t, headHasPath(t, repo, "sessions/clean/summary.json"))
	assert.True(t, headHasPath(t, repo, "notes/ok.md"))
	for _, file := range []string{"meta.json", "raw.jsonl", "summary.json"} {
		assert.False(t, headHasPath(t, repo, "sessions/bad/"+file), "half a session must never be committed: %s", file)
	}
	// held files stay staged for a human or a later run
	assert.Contains(t, gitInRepo(t, repo, "diff", "--cached", "--name-only"), "sessions/bad/summary.json")

	gitInRepo(t, repo, "push", "origin", "main")
	assert.Equal(t, gitInRepo(t, repo, "rev-parse", "HEAD"), gitInRepo(t, remote, "rev-parse", "main"))
}

// A pointer whose object was never uploaded is the commit that wedges every
// future push; its whole session is held and no unproven pointer is committed.
func TestCommitLedgerSnapshotHolding_UnuploadedPointerSessionIsHeld(t *testing.T) {
	t.Parallel()
	repo, remote := newHoldingRepo(t)
	stageSession(t, repo, "uploaded", map[string]string{
		"meta.json":  `{"session_name":"uploaded"}`,
		"raw.jsonl":  holdingPointer("a"),
		"session.md": holdingPointer("c"),
	})
	stageSession(t, repo, "orphan", map[string]string{
		"meta.json":  `{"session_name":"orphan"}`,
		"raw.jsonl":  holdingPointer("a"),
		"session.md": holdingPointer("d"), // never uploaded
	})

	report, err := CommitLedgerSnapshotHolding(context.Background(), repo, "auto", uploadedSet("a", "c"), ":/")
	require.NoError(t, err)

	require.Len(t, report.Held, 1)
	assert.Equal(t, "sessions/orphan", report.Held[0].Unit)
	assert.Contains(t, report.Held[0].Reason, "not known to be uploaded")
	assert.Equal(t, 1, report.Included)

	uploaded := map[string]bool{"sha256:" + strings.Repeat("a", 64): true, "sha256:" + strings.Repeat("c", 64): true}
	committed := headSessionPointers(t, repo)
	require.NotEmpty(t, committed)
	for path, oid := range committed {
		assert.True(t, uploaded[oid], "%s commits a pointer with no uploaded object", path)
		assert.NotContains(t, path, "orphan")
	}
	gitInRepo(t, repo, "push", "origin", "main")
	assert.Equal(t, gitInRepo(t, repo, "rev-parse", "HEAD"), gitInRepo(t, remote, "rev-parse", "main"))
}

func TestCommitLedgerSnapshotHolding_VerifierFailureAndNilHoldPointerUnitsOnly(t *testing.T) {
	t.Parallel()
	failing := func(context.Context, string, []LedgerPointer) (map[string]string, error) {
		return nil, assertErr("store unreachable")
	}
	for name, verify := range map[string]PointerVerifier{"verifier error": failing, "no verifier": nil} {
		t.Run(name, func(t *testing.T) {
			repo, _ := newHoldingRepo(t)
			stageSession(t, repo, "pointers", map[string]string{"meta.json": `{}`, "raw.jsonl": holdingPointer("a")})
			stageSession(t, repo, "meta-only", map[string]string{"meta.json": `{"draft":true}`})
			report, err := CommitLedgerSnapshotHolding(context.Background(), repo, "auto", verify, ":/")
			require.NoError(t, err)
			require.Len(t, report.Held, 1)
			assert.Equal(t, "sessions/pointers", report.Held[0].Unit)
			assert.True(t, headHasPath(t, repo, "sessions/meta-only/meta.json"), "negative control: a unit with no pointer still commits")
			assert.False(t, headHasPath(t, repo, "sessions/pointers/raw.jsonl"))
		})
	}
}

func TestCommitLedgerSnapshotHolding_AllHeldCreatesNoCommit(t *testing.T) {
	t.Parallel()
	repo, _ := newHoldingRepo(t)
	before := gitInRepo(t, repo, "rev-parse", "HEAD")
	stageSession(t, repo, "bad", map[string]string{"meta.json": `{}`, "summary.json": syntheticAWSKey})
	report, err := CommitLedgerSnapshotHolding(context.Background(), repo, "auto", uploadedSet(), ":/")
	require.NoError(t, err)
	assert.False(t, report.Committed)
	assert.Equal(t, 1, report.Offered)
	assert.Equal(t, 0, report.Included)
	assert.Equal(t, before, gitInRepo(t, repo, "rev-parse", "HEAD"))
}

type assertErr string

func (e assertErr) Error() string { return string(e) }

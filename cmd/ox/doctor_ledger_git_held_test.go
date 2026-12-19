package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// proveAllLedgerPointers vouches for every pointer, for tests whose subject is
// not the upload proof; the real verifier fails closed with no LFS server.
func proveAllLedgerPointers(t *testing.T) {
	t.Helper()
	prev := ledgerPointerVerifier
	t.Cleanup(func() { ledgerPointerVerifier = prev })
	ledgerPointerVerifier = func() gitutil.PointerVerifier {
		return func(context.Context, string, []gitutil.LedgerPointer) (map[string]string, error) {
			return map[string]string{}, nil
		}
	}
}

func heldTestPointer(digit string) string {
	return "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat(digit, 64) + "\nsize 42\n"
}

// One session with a guard-refused file used to block every other staged
// session. Doctor now commits the rest and names the held one as a warning.
func TestFixLedgerDirtyWorkdir_HoldsBadSessionAndCommitsTheRest(t *testing.T) {
	skipIntegration(t)
	repo := t.TempDir()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
		{"commit", "--allow-empty", "-m", "base"},
	} {
		out, err := runIsolatedGit(t, repo, args...)
		require.NoError(t, err, out)
	}
	write := func(rel, content string) {
		path := filepath.Join(repo, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	write("sessions/clean/meta.json", `{"session_name":"clean"}`)
	write("sessions/clean/raw.jsonl", heldTestPointer("a"))
	write("sessions/bad/meta.json", `{"session_name":"bad"}`)
	write("sessions/bad/raw.jsonl", heldTestPointer("a"))
	write("sessions/bad/summary.json", `{"title":"AKIA`+`QWERTYUIOPASDFGH"}`)
	write("sessions/orphan/meta.json", `{"session_name":"orphan"}`)
	write("sessions/orphan/raw.jsonl", heldTestPointer("d")) // object never uploaded

	prev := ledgerPointerVerifier
	t.Cleanup(func() { ledgerPointerVerifier = prev })
	ledgerPointerVerifier = func() gitutil.PointerVerifier {
		return func(_ context.Context, _ string, pointers []gitutil.LedgerPointer) (map[string]string, error) {
			unproven := map[string]string{}
			for _, p := range pointers {
				if strings.Contains(p.OID, strings.Repeat("d", 64)) {
					unproven[p.Path] = "not on the store"
				}
			}
			return unproven, nil
		}
	}

	r := fixLedgerDirtyWorkdir(repo, 7)

	assert.True(t, r.passed, "held units are a warning, not a failure: %+v", r)
	assert.True(t, r.warning, "held units must surface as a warning: %+v", r)
	assert.Contains(t, r.message, "sessions/bad")
	assert.Contains(t, r.message, "sessions/orphan")
	assert.Contains(t, r.message, "2 held back")
	assert.Contains(t, r.detail, "not known to be uploaded")

	tracked, err := runIsolatedGit(t, repo, "ls-tree", "-r", "--name-only", "HEAD")
	require.NoError(t, err)
	assert.Contains(t, tracked, "sessions/clean/raw.jsonl")
	assert.NotContains(t, tracked, "sessions/bad/")
	assert.NotContains(t, tracked, "sessions/orphan/")
}

// A unit the clean-workdir repair holds stays staged. Every later repair in
// the same `ox doctor --fix` run that commits the index (staged session commit,
// uncommitted-session recovery) used to commit it through the strict path,
// putting a pointer the server lacks into history and wedging the push. It must
// stay out of every commit the run makes. The .rej repair has its own fixture
// below, because the clean-workdir repair already untracks any .rej.
func TestDoctorFix_HeldUnitStaysOutOfEveryLaterRepair(t *testing.T) {
	ledgerPath := newDoctorLedgerProject(t)

	const clean, orphan = "sessions/2026-09-24T12-00-dana-OxCCCC", "sessions/2026-09-24T12-30-jordan-OxDDDD"
	writeSessionFile(t, ledgerPath, clean+"/meta.json", `{"title":"clean"}`+"\n")
	writeSessionFile(t, ledgerPath, clean+"/raw.jsonl", heldTestPointer("a"))
	writeSessionFile(t, ledgerPath, orphan+"/meta.json", `{"title":"orphan"}`+"\n")
	writeSessionFile(t, ledgerPath, orphan+"/raw.jsonl", heldTestPointer("d")) // object never uploaded
	mustRunGit(t, ledgerPath, "add", "--sparse", "sessions/")

	prev := ledgerPointerVerifier
	t.Cleanup(func() { ledgerPointerVerifier = prev })
	ledgerPointerVerifier = func() gitutil.PointerVerifier {
		return func(_ context.Context, _ string, pointers []gitutil.LedgerPointer) (map[string]string, error) {
			unproven := map[string]string{}
			for _, p := range pointers {
				if strings.Contains(p.OID, strings.Repeat("d", 64)) {
					unproven[p.Path] = "not on the store"
				}
			}
			return unproven, nil
		}
	}

	results := map[string]checkResult{
		"clean workdir":         fixLedgerDirtyWorkdir(ledgerPath, 4),
		"staged session commit": checkSessionCommit(true),
		"uncommitted sessions":  checkSessionUncommitted(true),
	}
	for name, r := range results {
		assert.True(t, r.passed || r.warning || r.skipped, "%s failed: %+v", name, r)
	}

	history, err := runIsolatedGit(t, ledgerPath, "log", "--all", "--format=", "--name-only")
	require.NoError(t, err)
	assert.Contains(t, history, clean+"/raw.jsonl", "the provable session must still be committed")
	assert.NotContains(t, history, orphan+"/", "a held unit must stay out of every commit the run makes")
	staged, err := runIsolatedGit(t, ledgerPath, "diff", "--cached", "--name-only")
	require.NoError(t, err)
	assert.Contains(t, staged, orphan+"/raw.jsonl", "the held unit stays staged for a later run")
}

// A tracked .rej inside a session whose new pointer is held used to ride the
// held unit: the deletion stayed staged, HEAD kept the .rej, and the index-only
// check reported it untracked, so no later run looked again.
func TestDoctorFix_RejInsideHeldSessionLeavesHistory(t *testing.T) {
	ledgerPath := newDoctorLedgerProject(t)
	const held = "sessions/2026-09-24T13-00-dana-OxEEEE"
	writeSessionFile(t, ledgerPath, held+"/meta.json", `{"title":"held"}`+"\n")
	writeSessionFile(t, ledgerPath, held+"/meta.json.rej", "patch reject\n")
	mustRunGit(t, ledgerPath, "add", "--sparse", "sessions/")
	mustRunGit(t, ledgerPath, "commit", "-m", "tracked reject in a session")
	writeSessionFile(t, ledgerPath, held+"/raw.jsonl", heldTestPointer("d")) // object never uploaded
	mustRunGit(t, ledgerPath, "add", "--sparse", "sessions/")

	prev := ledgerPointerVerifier
	t.Cleanup(func() { ledgerPointerVerifier = prev })
	ledgerPointerVerifier = func() gitutil.PointerVerifier {
		return func(_ context.Context, _ string, pointers []gitutil.LedgerPointer) (map[string]string, error) {
			unproven := map[string]string{}
			for _, p := range pointers {
				unproven[p.Path] = "not on the store"
			}
			return unproven, nil
		}
	}

	r := checkLedgerRejTracked(true)
	assert.True(t, r.passed, "%+v", r)

	head, err := runIsolatedGit(t, ledgerPath, "ls-tree", "-r", "--name-only", "HEAD")
	require.NoError(t, err)
	assert.NotContains(t, head, held+"/meta.json.rej", "the .rej must leave history even though its session is held")
	assert.NotContains(t, head, held+"/raw.jsonl", "the held pointer must stay out of the commit")
	assert.True(t, checkLedgerRejTracked(false).passed, "a rerun must see a clean ledger")
}

// The index alone cannot tell a committed .rej whose deletion is only staged
// from a clean ledger; detection must look at HEAD too.
func TestRejFilesTrackedOrCommitted_SeesStagedDeletion(t *testing.T) {
	ledgerPath := newDoctorLedgerProject(t)
	writeSessionFile(t, ledgerPath, "stale.rej", "patch reject\n")
	mustRunGit(t, ledgerPath, "add", "stale.rej")
	mustRunGit(t, ledgerPath, "commit", "-m", "tracked reject")
	mustRunGit(t, ledgerPath, "rm", "--cached", "--quiet", "stale.rej")

	tracked, err := rejFilesTrackedOrCommitted(ledgerPath)
	require.NoError(t, err)
	assert.True(t, tracked)
}

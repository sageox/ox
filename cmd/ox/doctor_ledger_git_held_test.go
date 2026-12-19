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

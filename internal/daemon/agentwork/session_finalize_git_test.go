package agentwork

import (
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/require"
)

// TestProcessResult_RealGit exercises ProcessResult with skipGit=false against
// a real bare git repo. Verifies the full pipeline: artifact generation → git
// add → commit → push.
func TestProcessResult_RealGit(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git operations")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	barePath, clonePath := setupBareAndCloneLedger(t)
	sessionName := "2026-01-15T12-00-testuser-OxGIT1"
	sessionDir := filepath.Join(clonePath, "sessions", sessionName)
	if err := os.MkdirAll(sessionDir, 0755); err != nil {
		t.Fatal(err)
	}
	rawContent := `{"_meta":{"schema_version":"1","agent_type":"claude-code"}}
{"type":"user","content":"hello","seq":1}
{"type":"assistant","content":"world","seq":2}
`
	if err := os.WriteFile(filepath.Join(sessionDir, "raw.jsonl"), []byte(rawContent), 0644); err != nil {
		t.Fatal(err)
	}

	handler := NewSessionFinalizeHandler(slog.Default())
	handler.skipLFS = true // no LFS server
	handler.skipGit = false
	handler.ledgerMu = &sync.Mutex{}
	enableLocalFinalizeLFS(t, handler, clonePath)

	stored, err := session.ReadSessionFromPath(filepath.Join(sessionDir, "raw.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	item := &WorkItem{
		ID:   "test-git",
		Type: sessionFinalizeType,
		Payload: &SessionFinalizePayload{
			SessionDir:    sessionDir,
			RawPath:       filepath.Join(sessionDir, "raw.jsonl"),
			Missing:       []string{artifactSummaryMD, artifactSummJSON, artifactSessionMD},
			LedgerPath:    clonePath,
			storedSession: stored,
		},
	}
	result := &RunResult{
		Output: `{"summary":"test summary","quality_score":1.0,"score_reason":"test"}`,
	}

	err = handler.ProcessResult(item, result)
	if err != nil {
		t.Fatalf("ProcessResult failed: %v", err)
	}

	// verify artifacts were generated
	for _, artifact := range []string{artifactSummaryMD, artifactSummJSON, artifactSessionMD} {
		path := filepath.Join(sessionDir, artifact)
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
			t.Errorf("artifact %s not generated", artifact)
		}
	}

	// verify push reached the remote
	verifyClone := t.TempDir()
	runGitCmd(t, t.TempDir(), "clone", "file://"+barePath, verifyClone)
	remoteMeta := filepath.Join(verifyClone, "sessions", sessionName, "meta.json")
	if _, statErr := os.Stat(remoteMeta); os.IsNotExist(statErr) {
		t.Error("meta.json not found on remote — push may have failed")
	}
}

// TestProcessResult_PushFailPreservesArtifacts verifies the data-loss safety
// guarantee: when git push fails, all generated artifacts must survive on disk.
func TestProcessResult_PushFailPreservesArtifacts(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git operations")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	_, clonePath := setupBareAndCloneLedger(t)
	sessionName := "2026-01-15T12-00-testuser-OxFAIL"
	sessionDir := filepath.Join(clonePath, "sessions", sessionName)
	if err := os.MkdirAll(sessionDir, 0755); err != nil {
		t.Fatal(err)
	}
	rawContent := `{"_meta":{"schema_version":"1","agent_type":"claude-code"}}
{"type":"user","content":"hello","seq":1}
{"type":"assistant","content":"world","seq":2}
`
	if err := os.WriteFile(filepath.Join(sessionDir, "raw.jsonl"), []byte(rawContent), 0644); err != nil {
		t.Fatal(err)
	}

	// break the remote so push fails
	runGitCmd(t, clonePath, "remote", "set-url", "origin", "/nonexistent/broken/remote.git")

	handler := NewSessionFinalizeHandler(slog.Default())
	handler.skipLFS = true
	handler.skipGit = false
	handler.ledgerMu = &sync.Mutex{}
	enableLocalFinalizeLFS(t, handler, clonePath)

	stored, err := session.ReadSessionFromPath(filepath.Join(sessionDir, "raw.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	item := &WorkItem{
		ID:   "test-fail",
		Type: sessionFinalizeType,
		Payload: &SessionFinalizePayload{
			SessionDir:    sessionDir,
			RawPath:       filepath.Join(sessionDir, "raw.jsonl"),
			Missing:       []string{artifactSummaryMD, artifactSummJSON, artifactSessionMD},
			LedgerPath:    clonePath,
			storedSession: stored,
		},
	}
	result := &RunResult{
		Output: `{"summary":"test summary","quality_score":1.0,"score_reason":"test"}`,
	}

	// ProcessResult returns nil even on push failure (push is non-fatal)
	err = handler.ProcessResult(item, result)
	if err != nil {
		t.Fatalf("ProcessResult should not return error on push failure: %v", err)
	}

	// CRITICAL: all artifacts must survive despite failed push
	for _, name := range []string{"raw.jsonl", artifactSummaryMD, artifactSummJSON, artifactSessionMD} {
		path := filepath.Join(sessionDir, name)
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
			t.Errorf("DATALOSS: %s missing after failed push — content destroyed", name)
		}
	}
}

// helpers

func setupBareAndCloneLedger(t *testing.T) (string, string) {
	t.Helper()
	base := t.TempDir()
	barePath := filepath.Join(base, "remote.git")
	clonePath := filepath.Join(base, "ledger")

	runGitCmd(t, base, "init", "--bare", barePath)
	runGitCmd(t, base, "clone", "file://"+barePath, clonePath)
	runGitCmd(t, clonePath, "config", "user.email", "test@test.com")
	runGitCmd(t, clonePath, "config", "user.name", "Test")

	// create ledger structure with initial commit
	sessionsDir := filepath.Join(clonePath, "sessions")
	if err := os.MkdirAll(sessionsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, ".gitkeep"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, clonePath, "add", ".")
	runGitCmd(t, clonePath, "commit", "--no-verify", "-m", "init ledger")
	runGitCmd(t, clonePath, "push")

	return barePath, clonePath
}

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %s\n%s", args, dir, err, out)
	}
}

// gitOutput runs a git command and returns its trimmed stdout, failing the test
// on error. Companion to runGitCmd for assertions that need to read state back.
func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v in %s failed: %s", args, dir, err)
	}
	return strings.TrimSpace(string(out))
}

// TestProcessResult_SessionDeletedFromLedgerIsDropped: when a teammate deletes
// a session from the Ledger, this machine's queued finalize of its cache copy
// uploads nothing, commits nothing, and removes the copy so Detect stops
// queueing it. The control, a session never published, still publishes.
// Failure prevented: a finalize pass re-uploading and re-publishing a session
// its owner deleted (sageox/ox#1103).
func TestProcessResult_SessionDeletedFromLedgerIsDropped(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git operations")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("SAGEOX_TOKEN", "")
	for _, name := range []string{"deleted upstream", "never published", "new recording in reused folder", "unidentified recording in reused folder", "legacy deletion"} {
		t.Run(name, func(t *testing.T) {
			barePath, clonePath := setupBareAndCloneLedger(t)
			sessionName := "2026-09-28T13-40-alice-OxDEL1"
			rel := "sessions/" + sessionName
			if name != "never published" {
				// Published earlier, then deleted by its owner from another clone.
				ledgerDir := filepath.Join(clonePath, "sessions", sessionName)
				require.NoError(t, os.MkdirAll(ledgerDir, 0o755))
				meta := `{"session_id":"ses_019abcde-0000-7000-8000-000000000001"}`
				if name == "legacy deletion" {
					meta = `{}`
				}
				require.NoError(t, os.WriteFile(filepath.Join(ledgerDir, "meta.json"), []byte(meta), 0o644))
				runGitCmd(t, clonePath, "add", "sessions")
				runGitCmd(t, clonePath, "commit", "--no-verify", "-m", "record session")
				runGitCmd(t, clonePath, "push")
				owner := filepath.Join(t.TempDir(), "owner")
				runGitCmd(t, t.TempDir(), "clone", "file://"+barePath, owner)
				runGitCmd(t, owner, "rm", "-r", "-q", rel)
				runGitCmd(t, owner, "-c", "user.name=Owner", "-c", "user.email=owner@test.com", "commit", "--no-verify", "-m", "delete session")
				runGitCmd(t, owner, "push")
				// This machine's sync pulls the delete.
				runGitCmd(t, clonePath, "pull", "--rebase")
			}

			cacheDir := filepath.Join(clonePath, ".sageox", "cache", "sessions", sessionName)
			require.NoError(t, os.MkdirAll(cacheDir, 0o755))
			raw := testRawContent
			if name == "deleted upstream" {
				raw = strings.Replace(raw, `"metadata":{`, `"type":"header","metadata":{"session_id":"ses_019abcde-0000-7000-8000-000000000001",`, 1)
			}
			if name == "new recording in reused folder" {
				raw = strings.Replace(raw, `"metadata":{`, `"type":"header","metadata":{"session_id":"ses_019abcde-0000-7000-8000-000000000002",`, 1)
			}
			require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "raw.jsonl"), []byte(raw), 0o644))

			handler := NewSessionFinalizeHandler(slog.Default())
			handler.skipGit = false
			handler.ledgerMu = &sync.Mutex{}
			lfsService := enableLocalFinalizeLFS(t, handler, clonePath)

			item := &WorkItem{ID: "deleted-upstream", Type: sessionFinalizeType, Payload: &SessionFinalizePayload{
				SessionDir: cacheDir,
				RawPath:    filepath.Join(cacheDir, "raw.jsonl"),
				Missing:    requiredArtifacts,
				LedgerPath: clonePath,
			}}
			if name == "unidentified recording in reused folder" || name == "legacy deletion" {
				req, err := handler.BuildPrompt(item)
				require.NoError(t, err)
				require.True(t, req.SkipLLM)
			}
			require.NoError(t, handler.ProcessResult(item, &RunResult{Output: `{"title":"Test Session","summary":"A test session.","quality_score":0.8,"score_reason":"fine","outcome":"success","key_actions":["did something"]}`}))

			published := gitOutput(t, barePath, "ls-tree", "--name-only", "HEAD", "--", rel)
			if name == "unidentified recording in reused folder" || name == "legacy deletion" {
				require.Empty(t, published)
				require.Zero(t, lfsService.batchCalls.Load())
				got, err := os.ReadFile(filepath.Join(cacheDir, "raw.jsonl"))
				require.NoError(t, err)
				require.Equal(t, raw, string(got))
				return
			}
			if name != "deleted upstream" {
				require.Equal(t, rel, published, "control: a session never published must still publish")
				if name == "new recording in reused folder" {
					require.Contains(t, gitOutput(t, barePath, "show", "HEAD:"+rel+"/meta.json"), "ses_019abcde-0000-7000-8000-000000000002")
				}
				require.Positive(t, lfsService.batchCalls.Load())
				return
			}
			require.Empty(t, published, "deleted session re-published")
			require.Zero(t, lfsService.batchCalls.Load(), "deleted session content uploaded to LFS")
			require.NoDirExists(t, cacheDir)
			require.NoDirExists(t, filepath.Join(clonePath, "sessions", sessionName))
		})
	}
}

// A deletion learned only at push time must not count as an upload.
func TestFinalizeDroppedDuringPush(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git push")
	}
	bare, repo := setupBareAndCloneLedger(t)
	const rel = "sessions/stale"
	dir := filepath.Join(repo, rel)
	for _, title := range []string{"original", "stale"} {
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"title":"`+title+`"}`), 0644))
		if title == "original" {
			runGitCmd(t, repo, "add", rel)
			runGitCmd(t, repo, "commit", "-qm", "publish")
			runGitCmd(t, repo, "rm", "-r", rel)
			runGitCmd(t, repo, "commit", "-qm", "delete")
			runGitCmd(t, repo, "push")
		}
	}
	pushed, err := newGitBackedHandler().gitCommitAndPush(&SessionFinalizePayload{SessionDir: dir, LedgerPath: repo}, nil, nil)
	require.Empty(t, gitOutput(t, bare, "ls-tree", "HEAD", "--", rel))
	require.False(t, pushed, "reported successful upload for a dropped session")
	require.ErrorContains(t, err, "deleted upstream")
}

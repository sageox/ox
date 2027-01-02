package agentwork

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sageox/ox/internal/session"
)

// TestProcessResult_RealGit exercises ProcessResult with skipGit=false against
// a real bare git repo. Verifies the full pipeline: artifact generation → git
// add → commit → push.
func TestProcessResult_RealGit(t *testing.T) {
	t.Parallel()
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
	enableParallelLocalFinalizeLFS(t, handler, clonePath)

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
	t.Parallel()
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
	enableParallelLocalFinalizeLFS(t, handler, clonePath)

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

var (
	ledgerTemplateOnce  sync.Once
	ledgerTemplateBase  string
	ledgerTemplateBare  string
	ledgerTemplateClone string
	ledgerTemplateErr   error
)

func initLedgerTemplate() {
	ledgerTemplateOnce.Do(func() {
		base, err := os.MkdirTemp("", "ox-agentwork-ledger-template-*")
		if err != nil {
			ledgerTemplateErr = err
			return
		}
		ledgerTemplateBase = base
		barePath := filepath.Join(base, "remote.git")
		clonePath := filepath.Join(base, "ledger")
		run := func(dir string, args ...string) error {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("git %v: %w\n%s", args, err, out)
			}
			return nil
		}
		if err := run(base, "init", "--bare", barePath); err != nil {
			ledgerTemplateErr = err
			return
		}
		if err := run(base, "clone", "file://"+barePath, clonePath); err != nil {
			ledgerTemplateErr = err
			return
		}
		// a background repack could still be running while a test copies the template
		for _, dir := range []string{barePath, clonePath} {
			for _, setting := range [][2]string{{"maintenance.auto", "false"}, {"gc.auto", "0"}, {"receive.autogc", "false"}} {
				if err := run(dir, "config", setting[0], setting[1]); err != nil {
					ledgerTemplateErr = err
					return
				}
			}
		}
		if err := run(clonePath, "config", "user.email", "test@test.com"); err != nil {
			ledgerTemplateErr = err
			return
		}
		if err := run(clonePath, "config", "user.name", "Test"); err != nil {
			ledgerTemplateErr = err
			return
		}
		sessionsDir := filepath.Join(clonePath, "sessions")
		if err := os.MkdirAll(sessionsDir, 0755); err != nil {
			ledgerTemplateErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(sessionsDir, ".gitkeep"), []byte(""), 0644); err != nil {
			ledgerTemplateErr = err
			return
		}
		if err := run(clonePath, "add", "."); err != nil {
			ledgerTemplateErr = err
			return
		}
		if err := run(clonePath, "commit", "--no-verify", "-m", "init ledger"); err != nil {
			ledgerTemplateErr = err
			return
		}
		if err := run(clonePath, "push"); err != nil {
			ledgerTemplateErr = err
			return
		}
		ledgerTemplateBare = barePath
		ledgerTemplateClone = clonePath
	})
}

func setupBareAndCloneLedger(t *testing.T) (string, string) {
	t.Helper()
	initLedgerTemplate()
	if ledgerTemplateErr != nil {
		t.Fatalf("init ledger template: %v", ledgerTemplateErr)
	}
	base := t.TempDir()
	barePath := filepath.Join(base, "remote.git")
	clonePath := filepath.Join(base, "ledger")
	if err := os.CopyFS(barePath, os.DirFS(ledgerTemplateBare)); err != nil {
		t.Fatalf("copy bare template: %v", err)
	}
	if err := os.CopyFS(clonePath, os.DirFS(ledgerTemplateClone)); err != nil {
		t.Fatalf("copy clone template: %v", err)
	}
	runGitCmd(t, clonePath, "remote", "set-url", "origin", "file://"+barePath)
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

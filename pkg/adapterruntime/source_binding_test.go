package adapterruntime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateSessionSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "T-current.jsonl")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		adapter string
		id      string
		path    string
		wantErr bool
	}{
		{"gemini", "", "", true},
		{"gemini", "current", path, true},
		{"amp", "", "", true},
		{"amp", "", path, true},
		{"amp", "T-foreign", path, true},
		{"amp", "../T-current", path, true},
		{"amp", "T-current", path, false},
		{"amp", "https://ampcode.com/threads/T-current?view=full", path, false},
		{"amp", "T-current", "", false},
		{"amp", "T-current", filepath.Join(filepath.Dir(path), "gone", "T-current.jsonl"), false},
		{"amp", "T-foreign", filepath.Join(filepath.Dir(path), "gone", "T-current.jsonl"), true},
		{"claude-code", "", path, false},
	} {
		t.Run(tc.adapter+"/"+tc.id+"/"+filepath.Base(tc.path), func(t *testing.T) {
			err := ValidateSessionSource(tc.adapter, tc.path, tc.id, "")
			if (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, ErrUnboundSource)) {
				t.Fatalf("ValidateSessionSource = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
func TestValidateSessionSource_AmpSidecarResolution(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "T-other.jsonl")
	if err := os.WriteFile(other, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "T-current.jsonl")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if err := ValidateSessionSource("amp", link, "T-current", ""); err == nil {
		t.Error("symlinked sidecar for another thread must be rejected")
	}
	notDir := filepath.Join(dir, "file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateSessionSource("amp", filepath.Join(notDir, "T-current.jsonl"), "T-current", ""); err == nil {
		t.Error("unresolvable sidecar must be rejected")
	}
}

func TestValidateSessionSource_CodexRepository(t *testing.T) {
	const repo = "/repos/recording"
	header := func(cwd string) string {
		return fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":\"thread\",\"cwd\":%q}}\n", cwd)
	}
	for _, tc := range []struct {
		name, content, repo string
		wantErr             bool
	}{
		{"same repo", header(repo), repo, false},
		{"another repo", header("/repos/other"), repo, true},
		{"missing cwd", header(""), repo, true},
		{"missing repository", header(repo), "", true},
		{"both missing", header(""), "", true},
		{"empty file", "", repo, true},
		{"malformed header", "{\n", repo, true},
		{"missing payload", "{\"type\":\"session_meta\"}\n", repo, true},
		{"wrong type", "{\"type\":\"turn_context\",\"payload\":{\"cwd\":\"/repos/recording\"}}\n", repo, true},
		{"later metadata cannot rebind", header("/repos/other") + header(repo), repo, true},
		{"oversized header", strings.Repeat(" ", 1024*1024) + header(repo), repo, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.jsonl")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			err := ValidateSessionSource("codex", path, "thread", tc.repo)
			if (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, ErrUnboundSource)) {
				t.Fatalf("ValidateSessionSource = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
	if err := ValidateSessionSource("codex", "", "thread", repo); err != nil {
		t.Fatalf("pending discovery: %v", err)
	}
	if err := ValidateSessionSource("codex", filepath.Join(t.TempDir(), "missing.jsonl"), "thread", repo); !errors.Is(err, ErrUnboundSource) {
		t.Fatalf("missing transcript must fail closed: %v", err)
	}
}

func TestValidateSessionSource_CodexCheckout(t *testing.T) {
	repo := t.TempDir()
	subdir := filepath.Join(repo, "services", "payments")
	nested := filepath.Join(repo, "nested")
	worktree := filepath.Join(repo, "worktree")
	outside := t.TempDir()
	for _, dir := range []string{subdir, filepath.Join(repo, ".sageox"), filepath.Join(nested, ".git"), worktree} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: /elsewhere"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(repo, "outside-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "session.jsonl")
	for _, tc := range []struct {
		name string
		cwd  string
		ok   bool
	}{
		{"root", repo, true},
		{"subdirectory", subdir, true},
		{"nested repository", nested, false},
		{"nested worktree", worktree, false},
		{"symlink outside checkout", link, false},
		{"another checkout", outside, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"cwd\":%q}}\n", tc.cwd)
			if err := os.WriteFile(path, []byte(header), 0o600); err != nil {
				t.Fatal(err)
			}
			err := ValidateSessionSource("codex", path, "thread", repo)
			if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrUnboundSource)) {
				t.Fatalf("ValidateSessionSource = %v, want accepted %v", err, tc.ok)
			}
		})
	}
}

func TestAmpThreadID_URLWithoutThreadPathPassesThrough(t *testing.T) {
	const raw = "https://ampcode.com/settings"
	if got := AmpThreadID(raw); got != raw {
		t.Errorf("AmpThreadID(%q) = %q", raw, got)
	}
	if got := AmpThreadID("https://ampcode.com/threads/T-abc/"); got != "T-abc" {
		t.Errorf("thread URL = %q", got)
	}
}

package automerge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/testutil/fakecli"
)

func TestBuildPrompt_IncludesBothSidesVerbatim(t *testing.T) {
	t.Parallel()

	conflicted := []byte("line1\n<<<<<<< HEAD\nours-only\n=======\ntheirs-only\n>>>>>>> branch\nline2\n")
	prompt := buildPrompt("config.json", conflicted)

	for _, want := range []string{
		"ours-only",
		"theirs-only",
		"<<<<<<<",
		"=======",
		">>>>>>>",
		"config.json",
		"BEGIN_FILE",
		"END_FILE",
		"Preserve user intent",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q\n--- prompt ---\n%s", want, prompt)
		}
	}
}

func TestBuildPrompt_AppendsNewlineWhenMissing(t *testing.T) {
	t.Parallel()
	prompt := buildPrompt("a.txt", []byte("no-trailing-newline"))
	if !strings.Contains(prompt, "no-trailing-newline\nEND_FILE") {
		t.Errorf("expected newline before END_FILE, got: %s", prompt)
	}
}

func TestRunClaudeBinary_PromptViaStdin(t *testing.T) {
	// Keep process tests serial: concurrent forks can inherit a writable
	// fixture descriptor and briefly make exec fail with ETXTBSY.
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell script")
	}

	// All configured binaries use the same Claude-compatible runner.
	for _, name := range []string{"claude", "gemini", "codex", "custom-llm"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			binary := filepath.Join(dir, name)
			body := `#!/bin/sh
set -eu
printf '%s\n' "$@" > "$0.args"
cat > "$0.stdin"
printf '%s\n' '{"type":"result","result":"merged\n"}'
`
			if err := fakecli.WriteFile(binary, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			prompt := buildPrompt("private-ledger.md", []byte("context: \"private\" $(not-a-command)\n<<<<<<< HEAD\nours-only\n=======\ntheirs-only\n>>>>>>> branch\ntail\n\n"))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			merged, err := runClaudeBinary(ctx, binary, prompt)
			if err != nil {
				t.Fatalf("runClaudeBinary: %v", err)
			}
			if merged != "merged\n" {
				t.Errorf("merged = %q, want %q", merged, "merged\n")
			}
			const wantArgs = "--output-format\nstream-json\n--verbose\n--permission-mode\nplan\n-p\n"
			if got := readFile(t, dir, name+".args"); got != wantArgs {
				t.Errorf("argv = %q, want only fixed flags %q (no prompt)", got, wantArgs)
			}
			if got := readFile(t, dir, name+".stdin"); got != prompt {
				t.Errorf("stdin = %q, want intact prompt %q", got, prompt)
			}
		})
	}
}

func TestRunClaudeBinary_Cancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell script")
	}

	binary := filepath.Join(t.TempDir(), "llm")
	body := `#!/bin/sh
set -eu
cat > /dev/null
: > "$0.ready"
exec sleep 30
`
	if err := fakecli.WriteFile(binary, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runClaudeBinary(ctx, binary, "private merge prompt")
		done <- err
	}()

	// Cancel only after the child has consumed stdin, so the runner has
	// started and cancellation exercises its output-pipe cleanup.
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(binary + ".ready"); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("runner exited before cancellation: %v", err)
		case <-ctx.Done():
			t.Fatal("fake LLM did not become ready")
		case <-ticker.C:
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("runClaudeBinary error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not return after cancellation")
	}
}

func TestStripFences(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		// non-fenced input is returned untouched — preserves leading
		// indentation and trailing blank lines for whitespace-sensitive
		// file types (Python, Makefiles, YAML, etc.).
		{"no fences", "hello world", "hello world"},
		{"already clean trailing newline", "hello\n", "hello\n"},
		{"preserves leading indent", "    indented\n", "    indented\n"},
		// fences only stripped when paired (leading + trailing). a stray
		// trailing-only fence is ambiguous (could be content) and is
		// preserved verbatim.
		{"leading fence with lang", "```json\n{\"a\":1}\n```\n", "{\"a\":1}\n"},
		{"leading fence no lang", "```\nhello\n```", "hello\n"},
		{"trailing only is preserved", "hello\n```", "hello\n```"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := stripFences(tc.in)
			if got != tc.want {
				t.Errorf("stripFences(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestMergeOneWithLLM_RejectsOversizedFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	repo := initTestRepo(t, dir)
	path := "huge.txt"
	writeFile(t, repo, path, strings.Repeat("x", 200))

	r := New(Options{LLMBinary: "fake", MaxLLMFileBytes: 100})
	r.runLLM = func(ctx context.Context, binary, prompt string) (string, error) {
		t.Fatal("runLLM should not be called for oversized files")
		return "", nil
	}
	err := r.mergeOneWithLLM(context.Background(), repo, path)
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("expected 'too large' error, got: %v", err)
	}
}

func TestMergeOneWithLLM_RejectsOutputWithMarkers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	repo := initTestRepo(t, dir)
	path := "a.txt"
	writeFile(t, repo, path, "<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> br\n")

	r := New(Options{LLMBinary: "fake"})
	r.runLLM = func(ctx context.Context, binary, prompt string) (string, error) {
		// model fails to remove markers
		return "<<<<<<< HEAD\nstill broken\n", nil
	}
	err := r.mergeOneWithLLM(context.Background(), repo, path)
	if err == nil || !strings.Contains(err.Error(), "conflict markers") {
		t.Fatalf("expected conflict-marker rejection, got: %v", err)
	}
}

// TestMergeOneWithLLM_RejectsOutputWithOrphanedTail covers a model that strips
// the opening marker but leaves the "=======" and ">>>>>>>" lines.
// Failure prevented: the half-merged output is written and staged as resolved.
func TestMergeOneWithLLM_RejectsOutputWithOrphanedTail(t *testing.T) {
	t.Parallel()
	repo := initTestRepo(t, t.TempDir())
	path := "a.txt"
	writeFile(t, repo, path, "<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> br\n")

	r := New(Options{LLMBinary: "fake"})
	r.runLLM = func(ctx context.Context, binary, prompt string) (string, error) {
		return "ours\n=======\ntheirs\n>>>>>>> br\n", nil
	}
	err := r.mergeOneWithLLM(context.Background(), repo, path)
	if err == nil || !strings.Contains(err.Error(), "conflict markers") {
		t.Fatalf("expected conflict-marker rejection, got: %v", err)
	}
}

func TestMergeOneWithLLM_WritesAndStages(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	repo := initTestRepo(t, dir)
	path := "config.txt"
	writeFile(t, repo, path, "<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> br\n")

	var sawPrompt string
	r := New(Options{LLMBinary: "fake"})
	r.runLLM = func(ctx context.Context, binary, prompt string) (string, error) {
		sawPrompt = prompt
		return "ours\ntheirs\n", nil
	}
	if err := r.mergeOneWithLLM(context.Background(), repo, path); err != nil {
		t.Fatalf("mergeOneWithLLM: %v", err)
	}
	if !strings.Contains(sawPrompt, "ours") || !strings.Contains(sawPrompt, "theirs") {
		t.Errorf("prompt missing one side: %s", sawPrompt)
	}
	got := readFile(t, repo, path)
	if got != "ours\ntheirs\n" {
		t.Errorf("file content = %q, want %q", got, "ours\ntheirs\n")
	}
	// verify staged: `git diff --cached --name-only` should list path
	out := mustGit(t, repo, "diff", "--cached", "--name-only")
	if !strings.Contains(out, path) {
		t.Errorf("expected %q to be staged, git output: %s", path, out)
	}
}

func TestTryLLMTier_ReturnsSentinelWhenBinaryMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	repo := initTestRepo(t, dir)

	r := New(Options{LLMBinary: "definitely-not-on-path-12345"})
	err := r.tryLLMTier(context.Background(), repo, []string{"x"})
	if err == nil || !errors.Is(err, ErrLLMUnavailable) {
		t.Fatalf("expected ErrLLMUnavailable, got: %v", err)
	}
}

func TestMergeOneWithLLM_HonorsTimeout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	repo := initTestRepo(t, dir)
	path := "slow.txt"
	writeFile(t, repo, path, "<<<<<<< HEAD\nA\n=======\nB\n>>>>>>> br\n")

	r := New(Options{LLMBinary: "fake", LLMTimeout: 20 * time.Millisecond})
	r.runLLM = func(ctx context.Context, binary, prompt string) (string, error) {
		select {
		case <-time.After(2 * time.Second):
			return "should not get here", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	start := time.Now()
	err := r.mergeOneWithLLM(context.Background(), repo, path)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if time.Since(start) > time.Second {
		t.Errorf("timeout not respected: took %s", time.Since(start))
	}
}

// TestMergeOneWithLLM_ContentPreservation covers the post-condition beyond
// "no markers left": every line from both conflict sides must survive.
// Failure prevented: a model keeps one side (or paraphrases both) and the
// lossy result is staged as a resolved merge of the team's memory.
func TestMergeOneWithLLM_ContentPreservation(t *testing.T) {
	t.Parallel()
	const conflicted = "# Memory\n<<<<<<< HEAD\n- Devon chose Postgres\n=======\n- Avery chose SQLite\n>>>>>>> br\ntail\n"
	cases := []struct {
		name    string
		path    string // defaults to MEMORY.md
		in      string
		out     string
		wantErr string // substring of the expected error; empty means success
	}{
		{"union keeps both", "", conflicted, "# Memory\n- Devon chose Postgres\n- Avery chose SQLite\ntail\n", ""},
		{"reorder keeps both", "", conflicted, "# Memory\n- Avery chose SQLite\n- Devon chose Postgres\ntail\n", ""},
		{"drops theirs", "", conflicted, "# Memory\n- Devon chose Postgres\ntail\n", "dropped"},
		{"drops ours", "", conflicted, "# Memory\n- Avery chose SQLite\ntail\n", "dropped"},
		{"paraphrases both", "", conflicted, "# Memory\n- Team weighed Postgres vs SQLite\ntail\n", "dropped"},
		{
			"json union may add a comma and reindent",
			"state.json",
			"{\n<<<<<<< HEAD\n  \"a\": 1\n=======\n  \"b\": 2\n>>>>>>> br\n}\n",
			"{\n    \"a\": 1,\n    \"b\": 2\n}\n",
			"",
		},
		{
			"diff3 base may be discarded",
			"",
			"<<<<<<< HEAD\nours\n||||||| base\nancestor\n=======\ntheirs\n>>>>>>> br\n",
			"ours\ntheirs\n",
			"",
		},
		{
			"same line rewritten on both sides is refused",
			"",
			"<<<<<<< HEAD\nversion: 2\n=======\nversion: 3\n>>>>>>> br\n",
			"version: 3\n",
			"dropped",
		},
		{
			"a line one side repeats keeps every copy",
			"",
			"<<<<<<< HEAD\n- task\n- task\n=======\n- other\n>>>>>>> br\n",
			"- task\n- other\n",
			"dropped",
		},
		{
			"a line both sides added may appear once",
			"",
			"<<<<<<< HEAD\n- same\n- a\n=======\n- same\n- b\n>>>>>>> br\n",
			"- same\n- a\n- b\n",
			"",
		},
		{
			"dropping context outside the hunk is refused",
			"",
			conflicted,
			"- Devon chose Postgres\n- Avery chose SQLite\n",
			"dropped",
		},
		{
			"toml union keeping both values of one key is refused",
			"config.toml",
			"<<<<<<< HEAD\nversion = 2\n=======\nversion = 3\n>>>>>>> br\n",
			"version = 2\nversion = 3\n",
			"not valid",
		},
		{
			"yaml union keeping both values of one key is refused",
			"config.yaml",
			"<<<<<<< HEAD\nversion: 2\n=======\nversion: 3\n>>>>>>> br\n",
			"version: 2\nversion: 3\n",
			"not valid",
		},
		{
			"yaml duplicate key in a later document is refused",
			"config.yaml",
			"name: x\n---\n<<<<<<< HEAD\nversion: 2\n=======\nversion: 3\n>>>>>>> br\n",
			"name: x\n---\nversion: 2\nversion: 3\n",
			"not valid",
		},
		{
			"valid multi-document yaml passes",
			"config.yaml",
			"name: x\n---\n<<<<<<< HEAD\nours: 1\n=======\ntheirs: 2\n>>>>>>> br\n",
			"name: x\n---\nours: 1\ntheirs: 2\n",
			"",
		},
		{
			"json union keeping both values of one key is refused",
			"state.json",
			"{\n<<<<<<< HEAD\n  \"version\": 2\n=======\n  \"version\": 3\n>>>>>>> br\n}\n",
			"{\n  \"version\": 2,\n  \"version\": 3\n}\n",
			"not valid",
		},
		{
			"json duplicate key in a nested object is refused",
			"state.json",
			"{\"a\": {\n<<<<<<< HEAD\n\"k\": [1, {\"x\": 1}]\n=======\n\"k\": 2\n>>>>>>> br\n}}\n",
			"{\"a\": {\n\"k\": [1, {\"x\": 1}],\n\"k\": 2\n}}\n",
			"not valid",
		},
		{
			"same key in sibling objects passes",
			"state.json",
			"[\n<<<<<<< HEAD\n{\"id\": 1, \"tags\": [\"a\"]}\n=======\n{\"id\": 2, \"tags\": [\"b\"]}\n>>>>>>> br\n]\n",
			"[\n{\"id\": 1, \"tags\": [\"a\"]},\n{\"id\": 2, \"tags\": [\"b\"]}\n]\n",
			"",
		},
		{
			"json number beyond float64 range passes",
			"state.json",
			"{\n<<<<<<< HEAD\n  \"big\": 1e400\n=======\n  \"small\": 2\n>>>>>>> br\n}\n",
			"{\n  \"big\": 1e400,\n  \"small\": 2\n}\n",
			"",
		},
		{
			"json union missing its comma is refused",
			"state.json",
			"{\n<<<<<<< HEAD\n  \"a\": 1\n=======\n  \"b\": 2\n>>>>>>> br\n}\n",
			"{\n  \"a\": 1\n  \"b\": 2\n}\n",
			"not valid",
		},
		{
			"valid toml union passes",
			"config.toml",
			"<<<<<<< HEAD\nours = 1\n=======\ntheirs = 2\n>>>>>>> br\n",
			"ours = 1\ntheirs = 2\n",
			"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := initTestRepo(t, t.TempDir())
			path := tc.path
			if path == "" {
				path = "MEMORY.md"
			}
			writeFile(t, repo, path, tc.in)

			r := New(Options{LLMBinary: "fake"})
			r.runLLM = func(ctx context.Context, binary, prompt string) (string, error) {
				return tc.out, nil
			}
			err := r.mergeOneWithLLM(context.Background(), repo, path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
				}
				if got := readFile(t, repo, path); got != tc.in {
					t.Errorf("rejected merge must leave the file untouched, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("mergeOneWithLLM: %v", err)
			}
			if got := readFile(t, repo, path); got != tc.out {
				t.Errorf("file content = %q, want %q", got, tc.out)
			}
		})
	}
}

func TestRunClaudeBinary_ResultSurvivesDescendantHoldingOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell script")
	}

	binary := filepath.Join(t.TempDir(), "llm")
	body := `#!/bin/sh
set -eu
cat > /dev/null
sleep 20 &
printf '%s\n' '{"type":"result","result":"merged\n"}'
`
	if err := fakecli.WriteFile(binary, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	merged, err := runClaudeBinary(ctx, binary, "private merge prompt")
	if err != nil {
		t.Fatalf("runClaudeBinary: %v (after %s)", err, time.Since(start).Round(time.Millisecond))
	}
	if merged != "merged\n" {
		t.Errorf("merged = %q, want %q", merged, "merged\n")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("runner waited %s for a descendant after the CLI exited", elapsed)
	}
}

func TestRunClaudeBinary_FailureCarriesStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell script")
	}

	binary := filepath.Join(t.TempDir(), "llm")
	body := "#!/bin/sh\ncat > /dev/null\necho 'auth expired' >&2\nexit 3\n"
	if err := fakecli.WriteFile(binary, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := runClaudeBinary(ctx, binary, "private merge prompt")
	if err == nil || err.Error() != "claude exited 3: auth expired" {
		t.Fatalf("err = %v, want the exit code and stderr", err)
	}
}

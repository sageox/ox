package claudesource

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// gitInit makes dir a real repository: the ignore check asks git itself, so a
// fake .git/HEAD would not answer.
func gitInit(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "--quiet", dir)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1") // safe: git config isolation only; no ox subprocess
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init %s: %v: %s", dir, err, out)
	}
}

// A coworker's session that stood in a clone the repository itself ignores
// (a build or runtime directory such as .runtime/<site>/.sites-checkout) is
// still the repository's session. Failure prevented: one cd into that clone
// held back a whole 3.5-hour session on this machine (sageox/ox#2083).
func TestValidateTreatsAnIgnoredNestedCheckoutAsPartOfTheRepo(t *testing.T) {
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	write := func(t *testing.T, path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, tt := range map[string]struct {
		gitignore     string
		globalExclude string // the user's core.excludesFile, outside the repo
		infoExclude   string // .git/info/exclude, local to this clone
		oxProject     bool   // the nested checkout is an initialized Ox project of its own
		nested        string // the clone, relative to the repo root; default .runtime/site/.sites-checkout
		cwd           string // relative to the repo root
		owned         bool
	}{
		"ignored by the repo": {
			gitignore: ".runtime/\n", cwd: ".runtime/site/.sites-checkout", owned: true,
		},
		"a folder inside the ignored checkout": {
			gitignore: ".runtime/\n", cwd: ".runtime/site/.sites-checkout/src", owned: true,
		},
		"not ignored by the repo": {
			gitignore: "", cwd: ".runtime/site/.sites-checkout", owned: false,
		},
		"another folder is the one ignored": {
			gitignore: "build/\n", cwd: ".runtime/site/.sites-checkout", owned: false,
		},
		"ignored only by the user's global excludes": {
			globalExclude: ".runtime/\n", cwd: ".runtime/site/.sites-checkout", owned: false,
		},
		"ignored only by .git/info/exclude": {
			infoExclude: ".runtime/\n", cwd: ".runtime/site/.sites-checkout", owned: false,
		},
		"ignored by .gitignore and also by the user's global excludes": {
			gitignore: ".runtime/\n", globalExclude: ".runtime/\n", cwd: ".runtime/site/.sites-checkout", owned: true,
		},
		// git reports the winning rule even when it is a negation, and exits 0
		"un-ignored by a later negation": {
			gitignore: ".runtime/*\n!.runtime/site/\n", nested: ".runtime/site", cwd: ".runtime/site", owned: false,
		},
		"ignored, then un-ignored by an explicit negation of the same folder": {
			gitignore: ".runtime/\n!.runtime/\n", nested: ".runtime", cwd: ".runtime", owned: false,
		},
		"ignored, with an unrelated negation present": {
			gitignore: ".runtime/*\n!.runtime/keep/\n", nested: ".runtime/site", cwd: ".runtime/site", owned: true,
		},
		"ignored, but an Ox project of its own": {
			gitignore: ".runtime/\n", oxProject: true, cwd: ".runtime/site/.sites-checkout", owned: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			outer, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(outer, "repo")
			gitInit(t, root)
			write(t, filepath.Join(root, ".sageox", "config.json"), "{}")
			if tt.gitignore != "" {
				write(t, filepath.Join(root, ".gitignore"), tt.gitignore)
			}
			if tt.infoExclude != "" {
				write(t, filepath.Join(root, ".git", "info", "exclude"), tt.infoExclude)
			}
			if tt.globalExclude != "" {
				excludes := filepath.Join(outer, "global-excludes")
				write(t, excludes, tt.globalExclude)
				write(t, filepath.Join(outer, "gitconfig"), "[core]\n\texcludesFile = "+excludes+"\n")
				t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(outer, "gitconfig"))
			}
			nestedRel := tt.nested
			if nestedRel == "" {
				nestedRel = ".runtime/site/.sites-checkout"
			}
			nested := filepath.Join(root, filepath.FromSlash(nestedRel))
			gitInit(t, nested)
			if tt.oxProject {
				write(t, filepath.Join(nested, ".sageox", "config.json"), "{}")
			}
			cwd := filepath.Join(root, tt.cwd)
			if err := os.MkdirAll(cwd, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), id+".jsonl")
			write(t, path, fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, cwd))
			err = Validate(path, root, id)
			if tt.owned && err != nil {
				t.Fatalf("an ignored nested checkout belongs to the repo: %v", err)
			}
			if !tt.owned && !errors.Is(err, ErrUntrustedSource) {
				t.Fatalf("must stay refused as foreign, got %v", err)
			}
		})
	}
}

// Failure prevented: git cannot be run (not installed, a wedged process, a
// repository it refuses to read), the ignore question goes unanswered, and the
// answer "not ignored" quarantines a whole session for what is only a failure
// of the check. A check that cannot be made is retried (ErrUncheckable), the way
// an unresolvable cwd is; only a real "not ignored" is foreign.
func TestValidateGitFailureIsUncheckableNotForeign(t *testing.T) {
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(outer, "repo")
	gitInit(t, root)
	nested := filepath.Join(root, ".runtime", "site", ".sites-checkout")
	gitInit(t, nested)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".runtime/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), id+".jsonl")
	record := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, nested)
	if err := os.WriteFile(path, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}

	// negative control: with git at hand the ignored clone is the repo's own
	if err := Validate(path, root, id); err != nil {
		t.Fatalf("an ignored clone belongs to the repo: %v", err)
	}

	t.Setenv("PATH", t.TempDir()) // no git on it
	err = Validate(path, root, id)
	if errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("a git failure must never quarantine a session, got %v", err)
	}
	if !errors.Is(err, ErrUncheckable) {
		t.Fatalf("a git failure must read as uncheckable, got %v", err)
	}
}

// A root that is no repository cannot ignore anything, and that is read from the
// root's own .git, not from git's error text. Failure prevented: the answer
// depends on matching git's English message, so a git that words it differently
// (or is not installed) turns a plain "foreign" into a retry that never ends.
func TestIgnoreCheckReadsARootWithNoRepositoryWithoutGit(t *testing.T) {
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(outer, "project") // no git repository
	nested := filepath.Join(root, ".runtime", "site", ".sites-checkout")
	gitInit(t, nested)
	path := filepath.Join(t.TempDir(), id+".jsonl")
	record := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, nested)
	if err := os.WriteFile(path, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", t.TempDir()) // no git on it: the answer must not need git
	if err := Validate(path, root, id); !errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("a clone in a root that is no repository is foreign, got %v", err)
	}
}

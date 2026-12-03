package claudesource

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// gitIn runs git in dir with no user or system config, so a test never depends
// on, or changes, the identity of the person running it.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	cmd := exec.Command("git", append([]string{"-c", "user.name=ox-test", "-c", "user.email=ox-test@example.invalid", "-c", "protocol.file.allow=always"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1") // safe: git config isolation only; no ox subprocess
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v: %s", args, dir, err, out)
	}
}

// gitInit makes dir a real repository.
func gitInit(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "init", "--quiet")
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// submoduleIn adds a real submodule at root/rel: its .git is a file that points
// into root's .git/modules.
func submoduleIn(t *testing.T, root, rel string) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "submodule-source")
	gitInit(t, src)
	writeFile(t, filepath.Join(src, "README"), "x\n")
	gitIn(t, src, "add", "README")
	gitIn(t, src, "commit", "--quiet", "-m", "first")
	gitIn(t, root, "submodule", "--quiet", "add", src, rel)
	sub := filepath.Join(root, filepath.FromSlash(rel))
	if info, err := os.Lstat(filepath.Join(sub, ".git")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("expected a submodule with a .git file at %s: %v", sub, err)
	}
	return sub
}

// recordIn writes a native transcript with one turn whose cwd is cwd.
func recordIn(t *testing.T, cwd string) (path, id string) {
	t.Helper()
	id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path = filepath.Join(t.TempDir(), id+".jsonl")
	writeFile(t, path, fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, cwd))
	return path, id
}

func release(t *testing.T, path, root, id string) error {
	t.Helper()
	snapshot, err := Snapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	return ValidateRecordedForRelease(path, root, id, 0, snapshot)
}

// Capture holds back every git clone nested in the repository, whatever the
// repository's .gitignore says; only a person's release counts it as the
// repository's own, and never a clone that is an Ox project. Failure
// prevented: an ignore rule (committed, broad like '/*', or added by an AI
// coworker itself) silently sends another repository's turns, tool output and
// file contents into this repository's shared Ledger with nobody asked.
func TestNestedCloneIsHeldAtCaptureAndTheReposOnlyOnRelease(t *testing.T) {
	for name, tt := range map[string]struct {
		gitignore   string // the repository's .gitignore
		committed   bool   // the .gitignore is committed
		oxProject   bool   // the nested clone is an initialized Ox project of its own
		inSubmodule bool   // the clone sits inside a submodule of the repository
		cwd         string // relative to the clone; default the clone itself
		released    bool   // a release counts it as the repository's own
	}{
		"not ignored":                        {released: true},
		"covered by a committed .gitignore":  {gitignore: ".runtime/\n", committed: true, released: true},
		"covered by a broad committed rule":  {gitignore: "/*\n!/.sageox/\n", committed: true, released: true},
		"covered by an untracked .gitignore": {gitignore: ".runtime/\n", released: true},
		"a folder inside the clone":          {gitignore: ".runtime/\n", committed: true, cwd: "src", released: true},
		"inside a submodule":                 {inSubmodule: true, released: true},
		"an Ox project of its own":           {gitignore: ".runtime/\n", committed: true, oxProject: true},
	} {
		t.Run(name, func(t *testing.T) {
			outer, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(outer, "repo")
			gitInit(t, root)
			writeFile(t, filepath.Join(root, ".sageox", "config.json"), "{}")
			if tt.gitignore != "" {
				writeFile(t, filepath.Join(root, ".gitignore"), tt.gitignore)
				if tt.committed {
					gitIn(t, root, "add", "-f", ".gitignore")
					gitIn(t, root, "commit", "--quiet", "-m", "ignore")
				}
			}
			parent := filepath.Join(root, ".runtime", "site")
			if tt.inSubmodule {
				parent = submoduleIn(t, root, "sub")
			}
			nested := filepath.Join(parent, ".sites-checkout")
			gitInit(t, nested)
			if tt.oxProject {
				writeFile(t, filepath.Join(nested, ".sageox", "config.json"), "{}")
			}
			cwd := filepath.Join(nested, tt.cwd)
			if err := os.MkdirAll(cwd, 0o755); err != nil {
				t.Fatal(err)
			}
			path, id := recordIn(t, cwd)

			if err := Validate(path, root, id); !errors.Is(err, ErrUntrustedSource) {
				t.Fatalf("capture must hold back a nested clone as another project, got %v", err)
			}
			err = release(t, path, root, id)
			if tt.released && err != nil {
				t.Fatalf("a person's release counts a nested clone as the repo's own: %v", err)
			}
			if !tt.released && !errors.Is(err, ErrUntrustedSource) {
				t.Fatalf("a release must still refuse a clone that is an Ox project, got %v", err)
			}
		})
	}
}

// Neither capture nor a release asks git whether a nested clone is the repo's
// own. Failure prevented: git cannot answer (not installed, a wedged process, a
// path inside a submodule that 'git check-ignore' refuses with exit 128), the
// check reads as "cannot tell", and the hook neither captures nor holds the
// session, so every stop fails and later turns live only in Claude's own
// transcript until Claude Code prunes it.
func TestNestedCloneOwnershipNeedsNoGit(t *testing.T) {
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(outer, "repo")
	gitInit(t, root)
	writeFile(t, filepath.Join(root, ".gitignore"), "sub/inner/\n")
	gitIn(t, root, "add", ".gitignore")
	gitIn(t, root, "commit", "--quiet", "-m", "ignore")
	sub := submoduleIn(t, root, "sub")
	inner := filepath.Join(sub, "inner")
	gitInit(t, inner)
	path, id := recordIn(t, inner)

	t.Setenv("PATH", t.TempDir()) // no git on it
	if err := Validate(path, root, id); !errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("capture holds back a clone inside a submodule without git, got %v", err)
	}
	if err := release(t, path, root, id); err != nil {
		t.Fatalf("a release counts it without git: %v", err)
	}

	// negative control: the submodule itself is the repo's own at capture
	subPath, subID := recordIn(t, sub)
	if err := Validate(subPath, root, subID); err != nil {
		t.Fatalf("a submodule of the repo is the repo's own: %v", err)
	}
}

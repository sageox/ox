package claudesource

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A turn outside the repo appended after the session began in it is the same
// session's turn and is captured; the same turn opening a transcript is not.
// Failure prevented (ox 0.4.1): this test once required the appended turn to
// be refused, which held back every session that ever cd'd out of its repo.
func TestValidateAppendedForeignCwd(t *testing.T) {
	repo := t.TempDir()
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	first := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, repo)
	if err := os.WriteFile(path, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(path, repo, id); err != nil {
		t.Fatalf("initial session: %v", err)
	}
	foreign := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Dir(repo))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(foreign); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Validate(path, repo, id); err != nil {
		t.Fatalf("a turn outside the repo after the session began in it stopped capture: %v", err)
	}
	snapshot, err := Snapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateRead(path, repo, id, Recording{}, int64(len(first)), false, snapshot); err != nil {
		t.Fatalf("an incremental read of that turn stopped capture: %v", err)
	}
	// a recording that began at that turn has no turn of its own in the repo
	if err := ValidateFrom(path, repo, id, int64(len(first))); !errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("a recording begun outside the repo must be refused, got %v", err)
	}
	if err := os.WriteFile(path, []byte(foreign+first), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(path, repo, id); !errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("a session that began outside the repo must be refused, got %v", err)
	}
}

// A relative cwd is malformed metadata, refused wherever it appears. Failure
// prevented: once the session had stood in the repo, a relative cwd passed as
// one more folder the session had cd'd to.
func TestValidateRefusesARelativeCwdAfterTheSessionStoodInTheRepo(t *testing.T) {
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	body := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n{\"type\":\"user\",\"sessionId\":%q,\"cwd\":\"relative/path\"}\n", id, repo, id)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	err = Validate(path, repo, id)
	if !errors.Is(err, ErrUntrustedSource) || !strings.Contains(err.Error(), "invalid cwd metadata") {
		t.Fatalf("a relative cwd must be refused as invalid metadata, got %v", err)
	}
}

func TestValidateIgnoresPartialFinalRecordUntilComplete(t *testing.T) {
	repo := t.TempDir()
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	first := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, repo)
	if err := os.WriteFile(path, []byte(first+`{"type":"user","cwd":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(path, repo, id); err != nil {
		t.Fatalf("partial last line should not hide complete records: %v", err)
	}
	if err := os.WriteFile(path, []byte(first+`not-json`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(path, repo, id); err != nil {
		t.Fatalf("malformed complete record should be skipped by both reader and validator: %v", err)
	}
}

// A directory a session visited is often gone by the time it is checked: build
// output, a scratch folder, an archived workspace. Where it stood is still
// decidable, so such a turn must neither stall the recording nor claim a
// directory that was never inside the repo.
func TestValidateDeletedCwdIsJudgedByWhereItStood(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	validate := func(t *testing.T, cwd string) error {
		t.Helper()
		path := filepath.Join(t.TempDir(), id+".jsonl")
		turn := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, cwd)
		if err := os.WriteFile(path, []byte(turn), 0o600); err != nil {
			t.Fatal(err)
		}
		return Validate(path, root+string(os.PathSeparator), id)
	}
	nested := filepath.Join(root, "build", "out")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validate(t, nested); err != nil {
		t.Fatalf("existing ordinary subdirectory should be valid: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(root, "build")); err != nil {
		t.Fatal(err)
	}
	if err := validate(t, nested); err != nil {
		t.Fatalf("a deleted subdirectory of the repo still belongs to it: %v", err)
	}
	for name, cwd := range map[string]string{
		"deleted sibling of the repo":   filepath.Join(filepath.Dir(root), "removed-workspace"),
		"traversal out of the repo":     filepath.Join(root, "gone") + "/../../removed-workspace",
		"deleted nested path via dots":  filepath.Join(root, "gone", "..", "..", "removed-workspace"),
		"relative path cannot be owned": "build/out",
	} {
		if err := validate(t, cwd); !errors.Is(err, ErrUntrustedSource) {
			t.Fatalf("%s must be refused as foreign, got %v", name, err)
		}
	}
	// the workspace itself is gone (archived): turns that stood inside it are
	// still its own, and a turn that stood elsewhere is still foreign
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := validate(t, nested); err != nil {
		t.Fatalf("a deleted workspace is placed where it stood, and its own turns pass: %v", err)
	}
	if err := validate(t, filepath.Join(filepath.Dir(root), "removed-workspace")); !errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("a turn outside the deleted workspace must still be refused, got %v", err)
	}
}

func TestValidateDanglingSymlinkCwdIsUncheckableNotOwned(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	// a link inside the repo to a directory that is gone could have led anywhere
	link := filepath.Join(root, "shortcut")
	if err := os.Symlink(filepath.Join(filepath.Dir(root), "removed-elsewhere"), link); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), id+".jsonl")
	turn := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Join(link, "pkg"))
	if err := os.WriteFile(path, []byte(turn), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(path, root, id); err == nil || errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("a dangling link cannot be placed, so it defers instead of claiming the repo: %v", err)
	}
}

// One cwd the validator cannot place must not hide a later turn that proves the
// session crossed repositories, and "cannot place" must not masquerade as
// "the file is gone".
func TestValidateKeepsScanningPastAnUncheckableCwd(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	link := filepath.Join(root, "shortcut")
	if err := os.Symlink(filepath.Join(filepath.Dir(root), "removed-elsewhere"), link); err != nil {
		t.Fatal(err)
	}
	uncheckable := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Join(link, "pkg"))
	foreign := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Dir(root))
	owned := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, root)
	for name, tt := range map[string]struct {
		body string
		want error
	}{
		"foreign after uncheckable":  {uncheckable + foreign, ErrUntrustedSource},
		"foreign before uncheckable": {foreign + uncheckable, ErrUntrustedSource},
		"owned after uncheckable":    {uncheckable + owned, ErrUncheckable},
	} {
		path := filepath.Join(t.TempDir(), id+".jsonl")
		if err := os.WriteFile(path, []byte(tt.body), 0o600); err != nil {
			t.Fatal(err)
		}
		err := Validate(path, root, id)
		if !errors.Is(err, tt.want) {
			t.Fatalf("%s: want %v, got %v", name, tt.want, err)
		}
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrSourceGone) {
			t.Fatalf("%s: an unplaceable directory must not read as a missing source: %v", name, err)
		}
	}
}

func TestValidateReportsAMissingSourceAsGone(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca.jsonl")
	if err := Validate(path, root, ""); !errors.Is(err, ErrSourceGone) {
		t.Fatalf("a missing native file is ErrSourceGone, got %v", err)
	}
}

// Claude writes canonical paths. A vanished cwd spelled with ".." names no
// place the validator can trust, and an existing one resolves physically.
func TestValidateDoesNotTrustDotDotSpelling(t *testing.T) {
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(outer, "repo")
	elsewhere := filepath.Join(outer, "elsewhere", "deep")
	for _, dir := range []string{root, elsewhere} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(elsewhere, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	for name, cwd := range map[string]string{
		// lexically root, physically outer/elsewhere
		"existing path through a symlink then ..": root + "/link/..",
		// lexically inside root once cleaned, but written the way Claude never would
		"vanished path with ..": root + "/gone/../sub",
		"vanished path with .":  root + "/./gone",
		"vanished path with //": root + "//gone",
	} {
		path := filepath.Join(t.TempDir(), id+".jsonl")
		if err := os.WriteFile(path, []byte(fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, cwd)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Validate(path, root, id); !errors.Is(err, ErrUntrustedSource) {
			t.Fatalf("%s must be refused as foreign, got %v", name, err)
		}
	}
}

func TestValidateReadRejectsReplacedOrRewrittenSource(t *testing.T) {
	repo := t.TempDir()
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	turn := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, repo)
	if err := os.WriteFile(path, []byte(turn), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := Snapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := path + ".new"
	if err := os.WriteFile(replacement, []byte(turn), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRead(path, repo, id, Recording{}, 0, true, before); err == nil || errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("replacement must retry without quarantine: %v", err)
	}
	before, err = Snapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, before.ModTime().Add(time.Second), before.ModTime().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRead(path, repo, id, Recording{}, 0, true, before); err == nil {
		t.Fatal("same-size rewrite must retry")
	}
	before, err = Snapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(turn); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRead(path, repo, id, Recording{}, 0, true, before); err != nil {
		t.Fatalf("ordinary append should remain capturable: %v", err)
	}
}

func TestValidateRejectsNestedRepository(t *testing.T) {
	root := t.TempDir()
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	nested := filepath.Join(root, "tools", "other")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	turn := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, nested)
	if err := os.WriteFile(path, []byte(turn), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(path, root, id); err != nil {
		t.Fatalf("ordinary subdirectory should belong to repo: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nested, ".git"), []byte("gitdir: ../metadata"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(path, root, id); err == nil {
		t.Fatal("nested Git worktree accepted as parent repo")
	}
	if err := os.Remove(filepath.Join(nested, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(nested, ".sageox"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, ".sageox", "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(path, root, id); err == nil {
		t.Fatal("nested Ox repository accepted as parent repo")
	}
}

func TestValidateFromSkipsUnreadableLinesButRejectsOwnershipChanges(t *testing.T) {
	repo := t.TempDir()
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	first := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, repo)
	if err := os.WriteFile(path, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	offset := int64(len(first))
	oversize := []byte(`{"type":"user","content":"` + strings.Repeat("a", 10*1024*1024) + `"}` + "\n")
	valid := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, repo)
	if err := os.WriteFile(path, append([]byte(first+`{broken`+"\n"), append(oversize, []byte(valid)...)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateFrom(path, repo, id, offset); err != nil {
		t.Fatalf("skipped lines cannot strand later valid turns: %v", err)
	}
	// a cwd outside the repo after the session began in it is not an ownership change
	outside := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Dir(repo))
	if err := os.WriteFile(path, []byte(first+outside), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := Snapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateRead(path, repo, id, Recording{}, offset, false, snapshot); err != nil {
		t.Fatalf("a later cd out of the repo stopped capture: %v", err)
	}
	for _, bad := range []string{
		fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", "other-id", repo),
		fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":123}\n", id),
		`{"type":"user","message":{"content":"no identity"}}` + "\n",
	} {
		if err := os.WriteFile(path, []byte(first+bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ValidateFrom(path, repo, id, offset); err == nil {
			t.Fatalf("accepted invalid ownership metadata in %s", bad)
		}
		if err := Validate(path, repo, id); err == nil {
			t.Fatalf("full validation accepted invalid ownership metadata in %s", bad)
		}
	}
}

func TestValidateAcceptsOwnSubmoduleButNotOtherGitlinks(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	if err := os.MkdirAll(filepath.Join(root, ".git", "modules", "tools", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	submodule := filepath.Join(root, "tools", "lib")
	if err := os.MkdirAll(filepath.Join(submodule, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	turn := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Join(submodule, "src"))
	if err := os.WriteFile(path, []byte(turn), 0o600); err != nil {
		t.Fatal(err)
	}

	// git writes a relative gitlink for a submodule
	if err := os.WriteFile(filepath.Join(submodule, ".git"), []byte("gitdir: ../../.git/modules/tools/lib\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(path, root, id); err != nil {
		t.Fatalf("a submodule checked out in the repo belongs to it: %v", err)
	}

	// other gitlinks have a .git file too, but their git dir is not one this repo
	// has: another repository's, one git has pruned, or not a submodule's at all
	for name, gitlink := range map[string]string{
		"pruned linked worktree":   "gitdir: " + filepath.Join(root, ".git", "worktrees", "other") + "\n",
		"another repository":       "gitdir: " + filepath.Join(t.TempDir(), ".git", "modules", "lib") + "\n",
		"the modules dir itself":   "gitdir: ../../.git/modules\n",
		"escaping the modules dir": "gitdir: ../../.git/modules/../worktrees/x\n",
		"not a gitlink":            "something else\n",
	} {
		if err := os.WriteFile(filepath.Join(submodule, ".git"), []byte(gitlink), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Validate(path, root, id); err == nil {
			t.Fatalf("%s accepted as part of the parent repo", name)
		}
	}
}

func TestValidateRecordedIgnoresTurnsBeforeTheRecordingStarted(t *testing.T) {
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	earlier := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Dir(repo))
	recorded := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, repo)
	if err := os.WriteFile(path, []byte(earlier+recorded), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := Snapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateRecorded(path, repo, id, Recording{}, snapshot); !errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("a recording that began at the top of the file owns every turn in it: %v", err)
	}
	if err := ValidateRecorded(path, repo, id, Recording{Start: int64(len(earlier))}, snapshot); err != nil {
		t.Fatalf("a directory visited before the recording began must not condemn it: %v", err)
	}
	// the recorded range itself is still checked: a recording whose first turn
	// stood outside the repo is refused, and one that began in it keeps
	// capturing after a later cd elsewhere
	later := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Dir(repo))
	if err := os.WriteFile(path, []byte(earlier+later+recorded), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err = Snapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateRecorded(path, repo, id, Recording{Start: int64(len(earlier))}, snapshot); !errors.Is(err, ErrUntrustedSource) {
		t.Fatalf("a recording that began outside the repo must still be refused: %v", err)
	}
	if err := os.WriteFile(path, []byte(earlier+recorded+later), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err = Snapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateRecorded(path, repo, id, Recording{Start: int64(len(earlier))}, snapshot); err != nil {
		t.Fatalf("a later cd out of the repo stopped capture: %v", err)
	}
}

func TestValidateReportsWhatItCannotAttribute(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	file := filepath.Join(root, "a-regular-file")
	if err := os.WriteFile(file, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	turn := func(cwd, sessionField string) string {
		return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%s,\"cwd\":%q}\n", sessionField, cwd)
	}
	write := func(t *testing.T, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), id+".jsonl")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for name, tt := range map[string]struct {
		path, root, sessionID string
		want                  error // nil means "any error that is neither untrusted nor uncheckable"
		wantNone              bool  // expect success
	}{
		"relative repo root": {path: write(t, turn(root, `"`+id+`"`)), root: "relative/root", sessionID: id},
		"repo root below a regular file": {
			path: write(t, turn(root, `"`+id+`"`)), root: filepath.Join(file, "repo"), sessionID: id, want: ErrUncheckable,
		},
		"cwd below a regular file": {
			path: write(t, turn(filepath.Join(file, "pkg"), `"`+id+`"`)), root: root, sessionID: id, want: ErrUncheckable,
		},
		"session ID that is not the filename": {
			path: write(t, turn(root, `"`+id+`"`)), root: root, sessionID: "another-session", want: ErrUntrustedSource,
		},
		"session ID that is not a string": {
			path: write(t, turn(root, `123`)), root: root, sessionID: id, want: ErrUntrustedSource,
		},
		"no repository metadata at all": {
			path: write(t, `{"type":"summary"}`+"\n"), root: root, sessionID: id,
		},
		"an owned turn": {path: write(t, turn(root, `"`+id+`"`)), root: root, sessionID: id, wantNone: true},
	} {
		err := Validate(tt.path, tt.root, tt.sessionID)
		switch {
		case tt.wantNone:
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		case tt.want != nil:
			if !errors.Is(err, tt.want) {
				t.Fatalf("%s: want %v, got %v", name, tt.want, err)
			}
		default:
			if err == nil || errors.Is(err, ErrUntrustedSource) || errors.Is(err, ErrUncheckable) {
				t.Fatalf("%s: want a plain refusal, got %v", name, err)
			}
		}
	}
}

// A repo root that is itself a linked worktree keeps its submodules under the git
// dir its own .git file names, not under a .git directory.
func TestValidateAcceptsASubmoduleOfALinkedWorktreeRoot(t *testing.T) {
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(outer, "main", ".git", "worktrees", "wt")
	root := filepath.Join(outer, "wt")
	submodule := filepath.Join(root, "tools", "lib")
	for _, dir := range []string{filepath.Join(gitDir, "modules", "tools", "lib"), submodule} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(submodule, ".git"), []byte("gitdir: "+filepath.Join(gitDir, "modules", "tools", "lib")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, submodule)), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(path, root, id); err != nil {
		t.Fatalf("a submodule of a linked worktree belongs to it: %v", err)
	}

	// a root whose .git file names nothing usable cannot vouch for any gitlink
	for name, rootGit := range map[string]string{
		"not a gitlink":          "junk\n",
		"names a missing gitdir": "gitdir: " + filepath.Join(outer, "gone") + "\n",
	} {
		if err := os.WriteFile(filepath.Join(root, ".git"), []byte(rootGit), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Validate(path, root, id); !errors.Is(err, ErrUntrustedSource) {
			t.Fatalf("%s: a submodule cannot be vouched for, got %v", name, err)
		}
	}
}

// A directory that resolves but cannot be searched, or a .git file that cannot be
// read, is "cannot check", not "another repository". Treating it as foreign
// quarantines the session permanently, and a release re-runs the same check.
func TestValidateDefersWhenAMarkerCannotBeInspected(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs enforced Unix permissions")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	write := func(t *testing.T, cwd string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), id+".jsonl")
		if err := os.WriteFile(path, []byte(fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, cwd)), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("directory that is not searchable", func(t *testing.T) {
		locked := filepath.Join(root, "locked")
		if err := os.Mkdir(locked, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		err := Validate(write(t, locked), root, id)
		if !errors.Is(err, ErrUncheckable) || errors.Is(err, ErrUntrustedSource) {
			t.Fatalf("an uninspectable directory defers, got %v", err)
		}
	})

	t.Run("gitlink that cannot be read", func(t *testing.T) {
		sub := filepath.Join(root, "sub")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		gitlink := filepath.Join(sub, ".git")
		if err := os.WriteFile(gitlink, []byte("gitdir: ../.git/modules/sub\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(gitlink, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(gitlink, 0o600) })
		err := Validate(write(t, sub), root, id)
		if !errors.Is(err, ErrUncheckable) || errors.Is(err, ErrUntrustedSource) {
			t.Fatalf("an unreadable gitlink defers, got %v", err)
		}
	})

	// Failure prevented: the forward scan caches the unsearchable directory as
	// unknown, the look-back reuses that verdict as if it were settled, finds
	// no turn in the repo, and the next turn outside the repo holds the whole
	// session back instead of retrying.
	t.Run("a look-back over a directory the scan could not check", func(t *testing.T) {
		locked := filepath.Join(root, "locked-before")
		if err := os.Mkdir(locked, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		path := filepath.Join(t.TempDir(), id+".jsonl")
		first := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, locked)
		body := first + first + fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Dir(root))
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		snapshot, err := Snapshot(path)
		if err != nil {
			t.Fatal(err)
		}
		err = ValidateRead(path, root, id, Recording{}, int64(len(first)), false, snapshot)
		if !errors.Is(err, ErrUncheckable) || errors.Is(err, ErrUntrustedSource) {
			t.Fatalf("where the session began cannot be told: want a retry, got %v", err)
		}
	})

	t.Run("an owned directory still passes", func(t *testing.T) {
		ok := filepath.Join(root, "fine")
		if err := os.Mkdir(ok, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := Validate(write(t, ok), root, id); err != nil {
			t.Fatalf("ordinary subdirectory: %v", err)
		}
	})
}

// Claude Code runs most sessions in a linked worktree inside the repo
// (.claude/worktrees/<name>). Its .git file names a git dir inside this repo's
// own, and its checkout carries the repo's own .sageox config, so a session
// there belongs to this repo. Failure prevented: every worktree session stops
// with session-file-not-found and uploads nothing, while a worktree or clone of
// another repository checked out inside the tree is still refused.
func TestValidateOwnsLinkedWorktreesOfTheSameRepository(t *testing.T) {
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
	// newRepo lays out a main checkout as git and ox init leave it and returns
	// its git dir
	newRepo := func(t *testing.T, dir string) string {
		t.Helper()
		write(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/main\n")
		write(t, filepath.Join(dir, ".sageox", "config.json"), "{}")
		return filepath.Join(dir, ".git")
	}
	// addWorktree mirrors `git worktree add [--relative-paths] <dir>`: the .git
	// file names <common>/worktrees/<name>, which points back and carries a
	// commondir file, and the checkout carries the repo's own .sageox config
	addWorktree := func(t *testing.T, common, name, dir string, relative bool) string {
		t.Helper()
		gitDir := filepath.Join(common, "worktrees", name)
		write(t, filepath.Join(gitDir, "commondir"), "../..\n")
		write(t, filepath.Join(gitDir, "gitdir"), filepath.Join(dir, ".git")+"\n")
		write(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/"+name+"\n")
		link := gitDir
		if relative {
			var err error
			if link, err = filepath.Rel(dir, gitDir); err != nil {
				t.Fatal(err)
			}
		}
		write(t, filepath.Join(dir, ".git"), "gitdir: "+link+"\n")
		write(t, filepath.Join(dir, ".sageox", "config.json"), "{}")
		return gitDir
	}
	// repoWithWorktree is the Claude Code desktop layout: a worktree inside the
	// main checkout
	repoWithWorktree := func(t *testing.T, outer string) (root, common, wt string) {
		root = filepath.Join(outer, "repo")
		common = newRepo(t, root)
		wt = filepath.Join(root, ".claude", "worktrees", "wt")
		addWorktree(t, common, "wt", wt, false)
		return root, common, wt
	}
	// worktreeRoot makes the repo root itself a linked worktree of a main
	// checkout elsewhere
	worktreeRoot := func(t *testing.T, outer string) (root, common string) {
		common = newRepo(t, filepath.Join(outer, "main"))
		root = filepath.Join(outer, "wt-root")
		addWorktree(t, common, "wt-root", root, false)
		return root, common
	}

	for name, tt := range map[string]struct {
		// layout builds the tree under outer and returns the repo root and the
		// directory the session worked in
		layout func(t *testing.T, outer string) (root, cwd string)
		owned  bool
	}{
		"own linked worktree": {owned: true, layout: func(t *testing.T, outer string) (string, string) {
			root, _, wt := repoWithWorktree(t, outer)
			return root, filepath.Join(wt, "internal", "pkg")
		}},
		"own linked worktree with a relative gitdir": {owned: true, layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			wt := filepath.Join(root, ".claude", "worktrees", "wt")
			addWorktree(t, newRepo(t, root), "wt", wt, true)
			return root, wt
		}},
		"submodule of an own linked worktree": {owned: true, layout: func(t *testing.T, outer string) (string, string) {
			root, common, wt := repoWithWorktree(t, outer)
			// git keeps a worktree's submodules under that worktree's git dir
			modDir := filepath.Join(common, "worktrees", "wt", "modules", "tools", "lib")
			write(t, filepath.Join(modDir, "HEAD"), "0000000000000000000000000000000000000000\n")
			submodule := filepath.Join(wt, "tools", "lib")
			rel, err := filepath.Rel(submodule, modDir)
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(submodule, ".git"), "gitdir: "+rel+"\n")
			return root, filepath.Join(submodule, "src")
		}},
		"own linked worktree when the root is itself a worktree": {owned: true, layout: func(t *testing.T, outer string) (string, string) {
			root, common := worktreeRoot(t, outer)
			inner := filepath.Join(root, ".claude", "worktrees", "inner")
			addWorktree(t, common, "inner", inner, false)
			return root, filepath.Join(inner, "pkg")
		}},
		"another repository's worktree checked out inside": {layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			newRepo(t, root)
			other := filepath.Join(root, "vendor", "other")
			addWorktree(t, newRepo(t, filepath.Join(outer, "other")), "other", other, false)
			return root, filepath.Join(other, "pkg")
		}},
		"another repository's worktree inside a worktree root": {layout: func(t *testing.T, outer string) (string, string) {
			root, _ := worktreeRoot(t, outer)
			other := filepath.Join(root, "vendor", "other")
			addWorktree(t, newRepo(t, filepath.Join(outer, "other")), "other", other, false)
			return root, other
		}},
		// Claude Code desktop and `git worktree add ../x` put the worktree
		// beside the main checkout, not inside it (issue #1890)
		"own linked worktree outside the main checkout": {owned: true, layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			wt := filepath.Join(outer, "repo-wt")
			addWorktree(t, newRepo(t, root), "repo-wt", wt, false)
			return root, filepath.Join(wt, "pkg")
		}},
		"outside worktree registered with a relative path (git --relative-paths)": {owned: true, layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			wt := filepath.Join(outer, "repo-wt")
			gitDir := addWorktree(t, newRepo(t, root), "repo-wt", wt, true)
			rel, err := filepath.Rel(gitDir, filepath.Join(wt, ".git"))
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(gitDir, "gitdir"), rel+"\n")
			return root, wt
		}},
		"main checkout when the root is a worktree": {owned: true, layout: func(t *testing.T, outer string) (string, string) {
			root, _ := worktreeRoot(t, outer)
			return root, filepath.Join(outer, "main", "pkg")
		}},
		"sibling worktree when the root is a worktree": {owned: true, layout: func(t *testing.T, outer string) (string, string) {
			root, common := worktreeRoot(t, outer)
			sibling := filepath.Join(outer, "sibling")
			addWorktree(t, common, "sibling", sibling, false)
			return root, sibling
		}},
		"another repository's worktree outside": {layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			newRepo(t, root)
			wt := filepath.Join(outer, "other-wt")
			addWorktree(t, newRepo(t, filepath.Join(outer, "other")), "other-wt", wt, false)
			return root, wt
		}},
		"outside worktree git has pruned": {layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			wt := filepath.Join(outer, "repo-wt")
			common := newRepo(t, root)
			addWorktree(t, common, "repo-wt", wt, false)
			if err := os.RemoveAll(filepath.Join(common, "worktrees")); err != nil {
				t.Fatal(err)
			}
			return root, wt
		}},
		"registered worktree path now holding another checkout": {layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			wt := filepath.Join(outer, "repo-wt")
			common := newRepo(t, root)
			addWorktree(t, common, "repo-wt", wt, false)
			if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
			newRepo(t, wt)
			return root, wt
		}},
		"unrelated directory outside": {layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			newRepo(t, root)
			return root, filepath.Join(outer, "elsewhere")
		}},
		"stray registry entries beside an outside worktree": {owned: true, layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			wt := filepath.Join(outer, "repo-wt")
			common := newRepo(t, root)
			addWorktree(t, common, "repo-wt", wt, false)
			write(t, filepath.Join(common, "worktrees", "no-gitdir", "HEAD"), "ref: refs/heads/x\n")
			write(t, filepath.Join(common, "worktrees", "empty-gitdir", "gitdir"), "\n")
			return root, wt
		}},
		"registered outside worktree that lost its .git file": {layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			wt := filepath.Join(outer, "repo-wt")
			addWorktree(t, newRepo(t, root), "repo-wt", wt, false)
			if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
			return root, wt
		}},
		"nested clone inside an outside worktree": {layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			wt := filepath.Join(outer, "repo-wt")
			addWorktree(t, newRepo(t, root), "repo-wt", wt, false)
			clone := filepath.Join(wt, "third_party", "clone")
			newRepo(t, clone)
			return root, clone
		}},
		"nested clone": {layout: func(t *testing.T, outer string) (string, string) {
			root := filepath.Join(outer, "repo")
			newRepo(t, root)
			clone := filepath.Join(root, "third_party", "clone")
			newRepo(t, clone)
			return root, filepath.Join(clone, "src")
		}},
		"nested clone inside an own worktree": {layout: func(t *testing.T, outer string) (string, string) {
			root, _, wt := repoWithWorktree(t, outer)
			clone := filepath.Join(wt, "third_party", "clone")
			newRepo(t, clone)
			return root, filepath.Join(clone, "src")
		}},
		"Ox project nested inside an own worktree": {layout: func(t *testing.T, outer string) (string, string) {
			root, _, wt := repoWithWorktree(t, outer)
			write(t, filepath.Join(wt, "sub", ".sageox", "config.json"), "{}")
			return root, filepath.Join(wt, "sub", "pkg")
		}},
		"linked worktree git has pruned": {layout: func(t *testing.T, outer string) (string, string) {
			root, common, wt := repoWithWorktree(t, outer)
			if err := os.RemoveAll(filepath.Join(common, "worktrees", "wt")); err != nil {
				t.Fatal(err)
			}
			return root, wt
		}},
		"gitlink naming the worktrees dir itself": {layout: func(t *testing.T, outer string) (string, string) {
			root, common, wt := repoWithWorktree(t, outer)
			write(t, filepath.Join(wt, ".git"), "gitdir: "+filepath.Join(common, "worktrees")+"\n")
			return root, wt
		}},
		"gitlink naming a directory inside a worktree's git dir": {layout: func(t *testing.T, outer string) (string, string) {
			root, common, wt := repoWithWorktree(t, outer)
			modules := filepath.Join(common, "worktrees", "wt", "modules")
			if err := os.MkdirAll(modules, 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(wt, ".git"), "gitdir: "+modules+"\n")
			return root, wt
		}},
		"relative gitdir that resolves nowhere": {layout: func(t *testing.T, outer string) (string, string) {
			root, _, wt := repoWithWorktree(t, outer)
			write(t, filepath.Join(wt, ".git"), "gitdir: ../.git/worktrees/wt\n")
			return root, wt
		}},
		"malformed gitlink": {layout: func(t *testing.T, outer string) (string, string) {
			root, _, wt := repoWithWorktree(t, outer)
			write(t, filepath.Join(wt, ".git"), "worktree wt\n")
			return root, wt
		}},
	} {
		t.Run(name, func(t *testing.T) {
			outer, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root, cwd := tt.layout(t, outer)
			if err := os.MkdirAll(cwd, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), id+".jsonl")
			write(t, path, fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, cwd))
			err = Validate(path, root, id)
			if tt.owned && err != nil {
				t.Fatalf("a session in this repository's own checkout belongs to it: %v", err)
			}
			if !tt.owned && !errors.Is(err, ErrUntrustedSource) {
				t.Fatalf("must be refused as foreign, got %v", err)
			}
		})
	}
}

// TestCheckoutContainingRegistryEdges: a registered worktree deleted from disk
// still counts, and a registry or checkout that cannot be read is an error, not
// a silent "no checkout".
func TestCheckoutContainingRegistryEdges(t *testing.T) {
	write := func(t *testing.T, path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setup := func(t *testing.T) (outer, root, common string) {
		t.Helper()
		outer, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		root = filepath.Join(outer, "repo")
		common = filepath.Join(root, ".git")
		write(t, filepath.Join(common, "HEAD"), "ref: refs/heads/main\n")
		return outer, root, common
	}

	t.Run("deleted worktree still registered", func(t *testing.T) {
		outer, root, common := setup(t)
		wt := filepath.Join(outer, "gone-wt")
		write(t, filepath.Join(common, "worktrees", "gone-wt", "gitdir"), filepath.Join(wt, ".git")+"\n")
		got, err := checkoutContaining(root, filepath.Join(wt, "pkg"))
		if err != nil || got != wt {
			t.Fatalf("checkoutContaining = %q, %v; want %q", got, err, wt)
		}
	})
	t.Run("unreadable worktrees registry", func(t *testing.T) {
		outer, root, common := setup(t)
		write(t, filepath.Join(common, "worktrees"), "not a directory")
		if _, err := checkoutContaining(root, filepath.Join(outer, "elsewhere")); err == nil {
			t.Fatal("a registry that cannot be listed must be an error")
		}
	})
	t.Run("unreadable gitdir entry", func(t *testing.T) {
		outer, root, common := setup(t)
		if err := os.MkdirAll(filepath.Join(common, "worktrees", "wt", "gitdir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := checkoutContaining(root, filepath.Join(outer, "elsewhere")); err == nil {
			t.Fatal("a gitdir entry that cannot be read must be an error")
		}
	})
	t.Run("registered worktree path is now a file", func(t *testing.T) {
		outer, root, common := setup(t)
		wt := filepath.Join(outer, "wt-file")
		write(t, wt, "a file now stands here")
		write(t, filepath.Join(common, "worktrees", "wt-file", "gitdir"), filepath.Join(wt, ".git")+"\n")
		if _, err := checkoutContaining(root, filepath.Join(wt, "pkg")); err == nil {
			t.Fatal("a checkout whose .git cannot be inspected must be an error")
		}
	})
}

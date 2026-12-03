package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// find-session must tell "no transcript exists" (an empty successful result:
// ox finishes the drain) apart from "the lookup could not look everywhere" (an
// error: ox keeps the recording pending). Reporting absence as an error leaves
// an empty conversation pending forever; reporting a failed probe as absence
// finalizes a recording without its tail.

// setTestHome points os.UserHomeDir at a fresh temp dir on every platform.
func setTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if got, err := os.UserHomeDir(); err != nil || got != home {
		t.Fatalf("os.UserHomeDir() = %q, %v; want %q", got, err, home)
	}
	return home
}

// writeUnreadable leaves a name the lookup lists but cannot open: a symlink
// through a regular file, which fails with ENOTDIR rather than not-exist.
func writeUnreadable(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(blocker, "child"), path); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
}

func writeRegularFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHandleFindSession_VerifiedAbsenceIsEmptyResult(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, root, repo string) adapterprotocol.FindSessionParams
	}{
		{
			name: "no session roots",
			setup: func(t *testing.T, _, repo string) adapterprotocol.FindSessionParams {
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			name: "unscoped lookup with no session roots",
			setup: func(t *testing.T, _, _ string) adapterprotocol.FindSessionParams {
				return adapterprotocol.FindSessionParams{}
			},
		},
		{
			name: "unscoped lookup over an empty project dir",
			setup: func(t *testing.T, root, _ string) adapterprotocol.FindSessionParams {
				if err := os.MkdirAll(filepath.Join(root, "-some-project"), 0o755); err != nil {
					t.Fatal(err)
				}
				return adapterprotocol.FindSessionParams{}
			},
		},
		{
			// a session file with no session record yet names no project
			name: "only a session without a header",
			setup: func(t *testing.T, root, repo string) adapterprotocol.FindSessionParams {
				writeRegularFile(t, filepath.Join(root, ompSessionDirNames(repo)[0], "a.jsonl"))
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			name: "only a session for another project",
			setup: func(t *testing.T, root, repo string) adapterprotocol.FindSessionParams {
				dir := filepath.Join(root, ompSessionDirNames(repo)[0])
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				writeOMPSession(t, filepath.Join(dir, "a.jsonl"), "/elsewhere/other-repo", "marker")
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			name: "no session modified after since",
			setup: func(t *testing.T, root, repo string) adapterprotocol.FindSessionParams {
				dir := filepath.Join(root, ompSessionDirNames(repo)[0])
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, "a.jsonl")
				writeOMPSession(t, path, repo, "marker")
				past := time.Now().Add(-time.Hour)
				if err := os.Chtimes(path, past, past); err != nil {
					t.Fatal(err)
				}
				since := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
				return adapterprotocol.FindSessionParams{RepoRoot: repo, Since: since}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := setTestHome(t)
			clearOMPPathEnv(t)
			repo := filepath.Join(home, "projects", "repo")
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatal(err)
			}
			p := tt.setup(t, filepath.Join(home, ".omp", "agent", "sessions"), repo)

			res, err := handleFindSession(p)
			if err != nil {
				t.Fatalf("handleFindSession() error = %v; want an empty result", err)
			}
			if res == nil || res.SessionFile != "" || res.Offset != 0 {
				t.Fatalf("handleFindSession() = %+v; want an empty result", res)
			}
		})
	}
}

func TestHandleFindSession_ProbeFailureIsError(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, root, repo string) adapterprotocol.FindSessionParams
	}{
		{
			name: "project session dir is not a directory",
			setup: func(t *testing.T, root, repo string) adapterprotocol.FindSessionParams {
				writeRegularFile(t, filepath.Join(root, ompSessionDirNames(repo)[0]))
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			name: "session header unreadable",
			setup: func(t *testing.T, root, repo string) adapterprotocol.FindSessionParams {
				writeUnreadable(t, filepath.Join(root, ompSessionDirNames(repo)[0], "a.jsonl"))
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			name: "unscoped session root is not a directory",
			setup: func(t *testing.T, root, _ string) adapterprotocol.FindSessionParams {
				writeRegularFile(t, root)
				return adapterprotocol.FindSessionParams{}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("ENOTDIR through a regular file reads as not-exist on Windows")
			}
			home := setTestHome(t)
			clearOMPPathEnv(t)
			repo := filepath.Join(home, "projects", "repo")
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatal(err)
			}
			p := tt.setup(t, filepath.Join(home, ".omp", "agent", "sessions"), repo)

			res, err := handleFindSession(p)
			if err == nil {
				t.Fatalf("handleFindSession() = %+v, nil; want an error for an incomplete search", res)
			}
			if errors.Is(err, errNoTranscript) {
				t.Fatalf("handleFindSession() error = %v; a failed probe must not read as absence", err)
			}
		})
	}
}

// ompLookupRepo returns a fresh home's omp session root and an existing repo.
func ompLookupRepo(t *testing.T) (root, repo string) {
	t.Helper()
	home := setTestHome(t)
	clearOMPPathEnv(t)
	repo = filepath.Join(home, "projects", "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".omp", "agent", "sessions"), repo
}

func wantProbeFailure(t *testing.T, res *adapterprotocol.FindSessionResult, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("handleFindSession() = %+v, nil; want an error for an incomplete search", res)
	}
	if errors.Is(err, errNoTranscript) {
		t.Fatalf("handleFindSession() error = %v; a failed probe must not read as absence", err)
	}
}

// A header line longer than the scanner allows cannot be read for the
// project it names: the session may be this repo's.
func TestHandleFindSession_UnreadableHeaderLineIsError(t *testing.T) {
	root, repo := ompLookupRepo(t)
	path := filepath.Join(root, ompSessionDirNames(repo)[0], "a.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 10*1024*1024+1), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
	wantProbeFailure(t, res, err)
}

// A link to nothing holds no one's session: it is not a probe failure.
func TestHandleFindSession_DanglingSessionLinkIsAbsence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating a symlink needs a privilege Windows test runners lack")
	}
	root, repo := ompLookupRepo(t)
	dir := filepath.Join(root, ompSessionDirNames(repo)[0])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, "a.jsonl")); err != nil {
		t.Fatal(err)
	}
	res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
	if err != nil || res == nil || res.SessionFile != "" {
		t.Fatalf("handleFindSession() = %+v, %v; want an empty result", res, err)
	}
}

// Entries that are listed but cannot be inspected may be the session.
func TestHandleFindSession_UninspectableEntryIsError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod cannot remove directory access on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root inspects a directory's entries whatever its mode")
	}
	root, repo := ompLookupRepo(t)
	dir := filepath.Join(root, ompSessionDirNames(repo)[0])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeOMPSession(t, filepath.Join(dir, "a.jsonl"), repo, "marker")
	// readable but not searchable: the listing works, an lstat does not
	if err := os.Chmod(dir, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
	wantProbeFailure(t, res, err)
}

// A scoped lookup reads only this repo's own project dirs, so a project dir
// that cannot be read for another repo must not stall absence. What fails in
// an own dir, or in a direct root that mixes every project's files, still does.
func TestHandleFindSession_UnrelatedUnreadableProject(t *testing.T) {
	skipUnlessChmodWorks := func(t *testing.T) {
		t.Helper()
		if runtime.GOOS == "windows" {
			t.Skip("chmod cannot remove directory access on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root lists a directory whatever its mode")
		}
	}
	unlistable := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}

	t.Run("unreadable unrelated project and no match is absence", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		root, repo := ompLookupRepo(t)
		unlistable(t, filepath.Join(root, "-other-project"))
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
		if err != nil || res == nil || res.SessionFile != "" {
			t.Fatalf("handleFindSession() = %+v, %v; want an empty result", res, err)
		}
	})

	t.Run("unreadable own project dir is an error", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		root, repo := ompLookupRepo(t)
		unlistable(t, filepath.Join(root, ompSessionDirNames(repo)[0]))
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
		wantProbeFailure(t, res, err)
	})

	t.Run("unreadable unrelated project and a match is found", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		root, repo := ompLookupRepo(t)
		unlistable(t, filepath.Join(root, "-other-project"))
		want := filepath.Join(root, ompSessionDirNames(repo)[0], "a.jsonl")
		if err := os.MkdirAll(filepath.Dir(want), 0o755); err != nil {
			t.Fatal(err)
		}
		writeOMPSession(t, want, repo, "marker")
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
		if err != nil || res == nil || res.SessionFile != want {
			t.Fatalf("handleFindSession() = %+v, %v; want %q", res, err, want)
		}
	})

	// a direct root holds every project's files, so an unreadable one may be
	// this repo's; a file whose name cannot be the requested session's is not
	t.Run("direct root file that could match is an error, one that cannot is skipped", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		_, repo := ompLookupRepo(t)
		direct := t.TempDir()
		t.Setenv("PI_CODING_AGENT_SESSION_DIR", direct)
		blocked := filepath.Join(direct, "2026-01-01_"+"33333333-3333-3333-3333-333333333333.jsonl")
		writeRegularFile(t, blocked)
		if err := os.Chmod(blocked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(blocked, 0o644) })

		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
		wantProbeFailure(t, res, err)

		res, err = handleFindSession(adapterprotocol.FindSessionParams{
			RepoRoot: repo, AgentSessionID: "44444444-4444-4444-4444-444444444444",
		})
		if err != nil || res == nil || res.SessionFile != "" {
			t.Fatalf("handleFindSession() = %+v, %v; want an empty result", res, err)
		}
	})
}

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// find-session must tell "no transcript exists" (an empty successful result:
// ox finishes the drain) apart from "the lookup could not look everywhere" (an
// error: ox keeps the recording pending). Reporting absence as an error leaves
// an empty conversation pending forever; reporting a failed probe as absence
// finalizes a recording without its tail.

const absentTestUUID = "22222222-2222-2222-2222-222222222222"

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

// droidSlug is the project dir Droid names for a cwd: its components joined by
// "-" (see session.go), so a fixture bucket reads as the repo's own or another's.
func droidSlug(cwd string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return '-'
	}, cwd)
}

func writeDroidSession(t *testing.T, path, cwd string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`{"type":"session_start","id":"fixture","cwd":%q,"version":2}`+"\n", cwd)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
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

func TestHandleFindSession_VerifiedAbsenceIsEmptyResult(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, sessionsDir, repo string) adapterprotocol.FindSessionParams
	}{
		{
			name: "no sessions dir",
			setup: func(t *testing.T, _, repo string) adapterprotocol.FindSessionParams {
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			name: "no project dir matches the repo",
			setup: func(t *testing.T, sessionsDir, repo string) adapterprotocol.FindSessionParams {
				writeDroidSession(t, filepath.Join(sessionsDir, droidSlug("/elsewhere/other-repo"), "a.jsonl"), "/elsewhere/other-repo")
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			name: "no session modified after since",
			setup: func(t *testing.T, sessionsDir, repo string) adapterprotocol.FindSessionParams {
				path := filepath.Join(sessionsDir, droidSlug(repo), "a.jsonl")
				writeDroidSession(t, path, repo)
				past := time.Now().Add(-time.Hour)
				if err := os.Chtimes(path, past, past); err != nil {
					t.Fatal(err)
				}
				since := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
				return adapterprotocol.FindSessionParams{RepoRoot: repo, Since: since}
			},
		},
		{
			name: "no sessions dir, by uuid",
			setup: func(t *testing.T, _, repo string) adapterprotocol.FindSessionParams {
				return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestUUID}
			},
		},
		{
			// a session file with no session_start yet names no repo
			name: "only an empty session in a project dir",
			setup: func(t *testing.T, sessionsDir, repo string) adapterprotocol.FindSessionParams {
				path := filepath.Join(sessionsDir, droidSlug(repo), "a.jsonl")
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			name: "session uuid absent and no recent session",
			setup: func(t *testing.T, sessionsDir, repo string) adapterprotocol.FindSessionParams {
				writeDroidSession(t, filepath.Join(sessionsDir, droidSlug("/elsewhere/other-repo"), "a.jsonl"), "/elsewhere/other-repo")
				return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestUUID}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := setTestHome(t)
			repo := filepath.Join(home, "repo")
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatal(err)
			}
			p := tt.setup(t, filepath.Join(home, ".factory", "sessions"), repo)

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
		setup func(t *testing.T, sessionsDir, repo string) adapterprotocol.FindSessionParams
	}{
		{
			name: "sessions dir is not a directory",
			setup: func(t *testing.T, sessionsDir, repo string) adapterprotocol.FindSessionParams {
				if err := os.MkdirAll(filepath.Dir(sessionsDir), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(sessionsDir, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			name: "sessions dir is not a directory, by uuid",
			setup: func(t *testing.T, sessionsDir, repo string) adapterprotocol.FindSessionParams {
				if err := os.MkdirAll(filepath.Dir(sessionsDir), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(sessionsDir, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestUUID}
			},
		},
		{
			name: "only session in a project dir is unreadable",
			setup: func(t *testing.T, sessionsDir, repo string) adapterprotocol.FindSessionParams {
				writeUnreadable(t, filepath.Join(sessionsDir, droidSlug(repo), "a.jsonl"))
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			// the readable sibling settles the project dir as another repo's,
			// so only the by-uuid probe failed
			name: "session uuid path unreadable",
			setup: func(t *testing.T, sessionsDir, repo string) adapterprotocol.FindSessionParams {
				writeDroidSession(t, filepath.Join(sessionsDir, droidSlug("/elsewhere/other-repo"), "a.jsonl"), "/elsewhere/other-repo")
				writeUnreadable(t, filepath.Join(sessionsDir, droidSlug("/elsewhere/other-repo"), absentTestUUID+".jsonl"))
				return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestUUID}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("ENOTDIR through a regular file reads as not-exist on Windows")
			}
			home := setTestHome(t)
			repo := filepath.Join(home, "repo")
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatal(err)
			}
			p := tt.setup(t, filepath.Join(home, ".factory", "sessions"), repo)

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

// lookupRepo returns a fresh home's Droid sessions dir and an existing repo.
func lookupRepo(t *testing.T) (sessionsDir, repo string) {
	t.Helper()
	home := setTestHome(t)
	repo = filepath.Join(home, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".factory", "sessions"), repo
}

// The session named by its uuid wins over a newer one in the same project.
func TestHandleFindSession_FindsASessionByItsUUID(t *testing.T) {
	sessionsDir, repo := lookupRepo(t)
	want := filepath.Join(sessionsDir, droidSlug(repo), absentTestUUID+".jsonl")
	writeDroidSession(t, want, repo)
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(want, past, past); err != nil {
		t.Fatal(err)
	}
	writeDroidSession(t, filepath.Join(sessionsDir, droidSlug(repo), "newer.jsonl"), repo)
	res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestUUID})
	if err != nil || res == nil || res.SessionFile != want {
		t.Fatalf("handleFindSession() = %+v, %v; want %q", res, err, want)
	}
}

// A first line longer than the scanner allows cannot be read for its cwd: the
// session may be this repo's, so the search did not complete.
func TestHandleFindSession_UnreadableHeaderLineIsError(t *testing.T) {
	sessionsDir, repo := lookupRepo(t)
	path := filepath.Join(sessionsDir, droidSlug(repo), "a.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 1024*1024+1), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
	if err == nil {
		t.Fatalf("handleFindSession() = %+v, nil; want an error for an incomplete search", res)
	}
	if errors.Is(err, errNoTranscript) {
		t.Fatalf("handleFindSession() error = %v; a failed probe must not read as absence", err)
	}
}

// A link to nothing holds no one's session: it is not a probe failure.
func TestHandleFindSession_DanglingSessionLinkIsAbsence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating a symlink needs a privilege Windows test runners lack")
	}
	sessionsDir, repo := lookupRepo(t)
	dir := filepath.Join(sessionsDir, droidSlug(repo))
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

// A project dir removed between listings holds nothing to find; one that
// cannot be listed, or whose entries cannot be inspected, may hold the
// session, so it is an error. Within a lookup these follow a successful
// listing of the same dir, so they are driven directly.
func TestDroidDirProbesTellAGoneDirFromAnUnreadableOne(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "gone")
	if ok, err := projectDirMatchesRepo(gone, "/repo"); ok || err != nil {
		t.Fatalf("projectDirMatchesRepo(gone) = %v, %v; want false, nil", ok, err)
	}
	if got, err := collectCandidates(gone, time.Time{}); got != nil || err != nil {
		t.Fatalf("collectCandidates(gone) = %v, %v; want nil, nil", got, err)
	}

	t.Run("cannot be listed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows reports listing a file as not found, not ENOTDIR")
		}
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := projectDirMatchesRepo(file, "/repo"); err == nil {
			t.Fatal("projectDirMatchesRepo(file): want an error")
		}
		if _, err := collectCandidates(file, time.Time{}); err == nil {
			t.Fatal("collectCandidates(file): want an error")
		}
	})

	t.Run("entries cannot be inspected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod cannot remove directory access on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root inspects a directory's entries whatever its mode")
		}
		dir := t.TempDir()
		writeDroidSession(t, filepath.Join(dir, "a.jsonl"), "/repo")
		// readable but not searchable: the listing works, an lstat does not
		if err := os.Chmod(dir, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		if got, err := collectCandidates(dir, time.Time{}); err == nil {
			t.Fatalf("collectCandidates(unsearchable) = %v, nil; want an error", got)
		}
	})
}

// A project dir whose owner cannot be read is skipped only on independent
// evidence: a native session id whose direct file probe reports not-exist. Its
// name proves nothing, since Droid names a bucket for the cwd it ran in, which
// may be a symlink alias of the repo.
func TestHandleFindSession_UnreadableProjectNeedsEvidenceToSkip(t *testing.T) {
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
	wantIncomplete := func(t *testing.T, res *adapterprotocol.FindSessionResult, err error) {
		t.Helper()
		if err == nil || errors.Is(err, errNoTranscript) {
			t.Fatalf("handleFindSession() = %+v, %v; want an incomplete-search error", res, err)
		}
	}

	// the reverse of a symlinked repo root: the bucket is named for an alias
	// that points at the repo, which only its unreadable contents can show
	t.Run("a bucket named for an alias of the repo, no session id, is an error", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		if runtime.GOOS == "windows" {
			t.Skip("creating a symlink needs a privilege Windows test runners lack")
		}
		sessionsDir, repo := lookupRepo(t)
		alias := filepath.Join(t.TempDir(), "shortcut")
		if err := os.Symlink(repo, alias); err != nil {
			t.Fatal(err)
		}
		unlistable(t, filepath.Join(sessionsDir, droidSlug(alias)))
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
		wantIncomplete(t, res, err)
	})

	t.Run("an unrelated-looking unreadable bucket, no session id, is an error", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		sessionsDir, repo := lookupRepo(t)
		unlistable(t, filepath.Join(sessionsDir, droidSlug("/elsewhere/other-repo")))
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
		wantIncomplete(t, res, err)
	})

	t.Run("an unreadable bucket whose id file is absent is skipped", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		sessionsDir, repo := lookupRepo(t)
		// a bucket Lstat can search, whose listing is denied: not-exist on the id file
		dir := filepath.Join(sessionsDir, droidSlug("/elsewhere/other-repo"))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o311); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestUUID})
		if err != nil || res == nil || res.SessionFile != "" {
			t.Fatalf("handleFindSession() = %+v, %v; want an empty result", res, err)
		}
	})

	t.Run("an unreadable bucket whose id probe is denied is an error", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		sessionsDir, repo := lookupRepo(t)
		unlistable(t, filepath.Join(sessionsDir, droidSlug("/elsewhere/other-repo")))
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestUUID})
		wantIncomplete(t, res, err)
	})

	t.Run("a bucket named for the repo with an unreadable file is an error", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("ENOTDIR through a regular file reads as not-exist on Windows")
		}
		sessionsDir, repo := lookupRepo(t)
		writeUnreadable(t, filepath.Join(sessionsDir, droidSlug(repo), "a.jsonl"))
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
		wantIncomplete(t, res, err)
	})

	t.Run("an unreadable bucket and the repo's session elsewhere is found", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		sessionsDir, repo := lookupRepo(t)
		unlistable(t, filepath.Join(sessionsDir, droidSlug("/elsewhere/other-repo")))
		want := filepath.Join(sessionsDir, droidSlug(repo), "a.jsonl")
		writeDroidSession(t, want, repo)
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
		if err != nil || res == nil || res.SessionFile != want {
			t.Fatalf("handleFindSession() = %+v, %v; want %q", res, err, want)
		}
	})

	// a named session is answered by its id alone: another session in the repo's
	// readable bucket is never returned in its place
	t.Run("a missing session id is absence, not the repo's newest session", func(t *testing.T) {
		sessionsDir, repo := lookupRepo(t)
		writeDroidSession(t, filepath.Join(sessionsDir, droidSlug(repo), "other-session.jsonl"), repo)
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestUUID})
		if err != nil || res == nil || res.SessionFile != "" || res.Offset != 0 {
			t.Fatalf("handleFindSession() = %+v, %v; want an empty result", res, err)
		}
	})

	t.Run("a missing session id with an unreadable bucket and a denied probe is an error", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		sessionsDir, repo := lookupRepo(t)
		// no readable bucket matches the repo, and one that might was never read
		unlistable(t, filepath.Join(sessionsDir, droidSlug(repo)))
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestUUID})
		wantIncomplete(t, res, err)
	})

	t.Run("a missing session id with an unreadable bucket and a not-exist probe is absence", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		sessionsDir, repo := lookupRepo(t)
		dir := filepath.Join(sessionsDir, droidSlug(repo))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o311); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestUUID})
		if err != nil || res == nil || res.SessionFile != "" {
			t.Fatalf("handleFindSession() = %+v, %v; want an empty result", res, err)
		}
	})

	t.Run("a session id present in the repo's bucket is found", func(t *testing.T) {
		sessionsDir, repo := lookupRepo(t)
		want := filepath.Join(sessionsDir, droidSlug(repo), absentTestUUID+".jsonl")
		writeDroidSession(t, want, repo)
		writeDroidSession(t, filepath.Join(sessionsDir, droidSlug(repo), "newer.jsonl"), repo)
		res, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestUUID})
		if err != nil || res == nil || res.SessionFile != want {
			t.Fatalf("handleFindSession() = %+v, %v; want %q", res, err, want)
		}
	})
}

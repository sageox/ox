package main

import (
	"bytes"
	"errors"
	"fmt"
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

const absentTestID = "22222222-2222-2222-2222-222222222222"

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

// writePiSession writes a session owned by cwd under id, followed by body.
func writePiSession(t *testing.T, path, id, cwd string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	header := fmt.Sprintf("{\"type\":\"session\",\"version\":3,\"id\":%q,\"cwd\":%q}\n", id, cwd)
	if err := os.WriteFile(path, append([]byte(header), body...), 0o600); err != nil {
		t.Fatal(err)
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

// piFindSessionCase builds the lookup to run against a fresh home whose Pi
// sessions dir is baseDir (not created) and whose repo exists.
type piFindSessionCase struct {
	name  string
	setup func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams
}

func runPiFindSession(t *testing.T, setup func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams) (*adapterprotocol.FindSessionResult, error) {
	t.Helper()
	home := setTestHome(t)
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	return handleFindSession(setup(t, filepath.Join(home, ".pi", "agent", "sessions"), repo))
}

func assertProbeFailure(t *testing.T, res *adapterprotocol.FindSessionResult, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("handleFindSession() = %+v, nil; want an error for an incomplete search", res)
	}
	if errors.Is(err, errNoTranscript) {
		t.Fatalf("handleFindSession() error = %v; a failed probe must not read as absence", err)
	}
}

func TestHandleFindSession_VerifiedAbsenceIsEmptyResult(t *testing.T) {
	tests := []piFindSessionCase{
		{
			name: "no project dir",
			setup: func(t *testing.T, _, repo string) adapterprotocol.FindSessionParams {
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			name: "unscoped lookup with no sessions dir",
			setup: func(t *testing.T, _, _ string) adapterprotocol.FindSessionParams {
				return adapterprotocol.FindSessionParams{}
			},
		},
		{
			name: "session id absent from the project dir",
			setup: func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
				const otherID = "33333333-3333-3333-3333-333333333333"
				writePiSession(t, filepath.Join(piProjectDirs(baseDir, repo)[0], otherID+".jsonl"), otherID, repo, nil)
				return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestID}
			},
		},
		{
			name: "no session names the agent",
			setup: func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
				writePiSession(t, filepath.Join(piProjectDirs(baseDir, repo)[0], absentTestID+".jsonl"), absentTestID, repo, nil)
				return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentID: "OxOther"}
			},
		},
		{
			name: "no session modified after since",
			setup: func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
				path := filepath.Join(piProjectDirs(baseDir, repo)[0], absentTestID+".jsonl")
				writePiSession(t, path, absentTestID, repo, nil)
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
			res, err := runPiFindSession(t, tt.setup)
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
	portable := []piFindSessionCase{
		{
			name: "project path is not a directory",
			setup: func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
				writeRegularFile(t, piProjectDirs(baseDir, repo)[0])
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			// a header line longer than the scanner allows cannot be read for
			// the repo it names
			name: "session header cannot be read",
			setup: func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
				path := filepath.Join(piProjectDirs(baseDir, repo)[0], absentTestID+".jsonl")
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 10*1024*1024+1), 0o600); err != nil {
					t.Fatal(err)
				}
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			// the header binds the session to the repo, but the agent search
			// cannot read past a line longer than the scanner allows
			name: "agent search cannot read the session",
			setup: func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
				tooLong := append(bytes.Repeat([]byte("x"), 10*1024*1024+1), '\n')
				writePiSession(t, filepath.Join(piProjectDirs(baseDir, repo)[0], absentTestID+".jsonl"), absentTestID, repo, tooLong)
				return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentID: "OxOther"}
			},
		},
	}
	for _, tt := range portable {
		t.Run(tt.name, func(t *testing.T) {
			res, err := runPiFindSession(t, tt.setup)
			assertProbeFailure(t, res, err)
		})
	}

	notDir := []piFindSessionCase{
		{
			name: "sessions dir is not a directory",
			setup: func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
				writeRegularFile(t, baseDir)
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			},
		},
		{
			name: "unscoped sessions dir is not a directory",
			setup: func(t *testing.T, baseDir, _ string) adapterprotocol.FindSessionParams {
				writeRegularFile(t, baseDir)
				return adapterprotocol.FindSessionParams{}
			},
		},
	}
	for _, tt := range notDir {
		t.Run(tt.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("ENOTDIR through a regular file reads as not-exist on Windows")
			}
			res, err := runPiFindSession(t, tt.setup)
			assertProbeFailure(t, res, err)
		})
	}
}

// Pi never follows a symlinked session, so an unreadable header needs a real
// permission failure.
func TestHandleFindSession_UnreadableHeaderIsError(t *testing.T) {
	t.Run("session header unreadable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows chmod maps only the read-only bit, so the file stays readable")
		}
		if os.Geteuid() == 0 {
			t.Skip("root reads a 0o000 file, so the failure cannot be forced")
		}
		res, err := runPiFindSession(t, func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
			path := filepath.Join(piProjectDirs(baseDir, repo)[0], absentTestID+".jsonl")
			writePiSession(t, path, absentTestID, repo, nil)
			if err := os.Chmod(path, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
			return adapterprotocol.FindSessionParams{RepoRoot: repo}
		})
		assertProbeFailure(t, res, err)
	})
}

// A project dir that exists but cannot be listed, or whose entries cannot be
// inspected, may hold the session: the search did not complete.
func TestHandleFindSession_UnsearchableProjectDirIsError(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{"project dir cannot be listed", 0o000},
		// readable but not searchable: the listing works, an lstat does not
		{"project dir entries cannot be inspected", 0o444},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("chmod cannot remove directory access on Windows")
			}
			if os.Geteuid() == 0 {
				t.Skip("root lists and inspects a directory whatever its mode")
			}
			res, err := runPiFindSession(t, func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
				dir := piProjectDirs(baseDir, repo)[0]
				writePiSession(t, filepath.Join(dir, absentTestID+".jsonl"), absentTestID, repo, nil)
				if err := os.Chmod(dir, tc.mode); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
				return adapterprotocol.FindSessionParams{RepoRoot: repo}
			})
			assertProbeFailure(t, res, err)
		})
	}
}

// A session removed between the listing and the agent search holds nothing to
// find; one that cannot be opened may name the agent, so it is an error. In a
// lookup the header was just read from the same file, so this is driven directly.
func TestSessionContainsTextTellsAGoneFileFromAnUnreadableOne(t *testing.T) {
	if found, err := sessionContainsText(filepath.Join(t.TempDir(), "gone.jsonl"), "OxA1"); found || err != nil {
		t.Fatalf("a removed file: got %v, %v; want false, nil", found, err)
	}

	t.Run("cannot be opened", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows reports a path through a file as not found, not ENOTDIR")
		}
		file := filepath.Join(t.TempDir(), "file")
		writeRegularFile(t, file)
		if _, err := sessionContainsText(filepath.Join(file, "x.jsonl"), "OxA1"); err == nil {
			t.Fatal("a path through a file: want an error")
		}
	})
}

// A scoped lookup reads only this repo's own project dirs, so a project dir
// that cannot be read for another repo must not stall absence. What fails in
// an own dir, or anywhere in an unscoped lookup, still does.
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
	const otherProject = "--elsewhere-other-repo--"

	t.Run("unreadable unrelated project and no match is absence", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		res, err := runPiFindSession(t, func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
			unlistable(t, filepath.Join(baseDir, otherProject))
			return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestID}
		})
		if err != nil || res == nil || res.SessionFile != "" {
			t.Fatalf("handleFindSession() = %+v, %v; want an empty result", res, err)
		}
	})

	t.Run("unreadable own project dir is an error", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		res, err := runPiFindSession(t, func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
			unlistable(t, piProjectDirs(baseDir, repo)[0])
			return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestID}
		})
		assertProbeFailure(t, res, err)
	})

	t.Run("unreadable unrelated project and a match is found", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		var want string
		res, err := runPiFindSession(t, func(t *testing.T, baseDir, repo string) adapterprotocol.FindSessionParams {
			unlistable(t, filepath.Join(baseDir, otherProject))
			want = filepath.Join(piProjectDirs(baseDir, repo)[0], absentTestID+".jsonl")
			writePiSession(t, want, absentTestID, repo, nil)
			return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: absentTestID}
		})
		if err != nil || res == nil || res.SessionFile != want {
			t.Fatalf("handleFindSession() = %+v, %v; want %q", res, err, want)
		}
	})

	// with no repo there is no project to rule out: any dir may hold the session
	t.Run("unscoped lookup with an unreadable project dir is an error", func(t *testing.T) {
		skipUnlessChmodWorks(t)
		res, err := runPiFindSession(t, func(t *testing.T, baseDir, _ string) adapterprotocol.FindSessionParams {
			unlistable(t, filepath.Join(baseDir, otherProject))
			return adapterprotocol.FindSessionParams{AgentSessionID: absentTestID}
		})
		assertProbeFailure(t, res, err)
	})
}

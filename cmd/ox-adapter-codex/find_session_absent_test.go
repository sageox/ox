package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// isolateCodexHome points the user's home at a fresh directory and proves it
// took: Windows reads USERPROFILE, not HOME, so setting one alone would let
// the lookup search the real ~/.codex while the fixture sits elsewhere.
func isolateCodexHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if got, err := os.UserHomeDir(); err != nil || got != home {
		t.Fatalf("home not isolated: os.UserHomeDir() = %q, %v; want %q", got, err, home)
	}
	return home
}

func writeCodexSession(t *testing.T, path, id, cwd string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"cwd\":%q}}\n", id, cwd)
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

// find-session answers "no native session file yet" with an empty result, so
// ox can finish a stop for a conversation that never wrote one, and keeps an
// error for a search it could not complete, so ox keeps the recording until a
// later lookup can read what this one could not.
func TestHandleFindSessionTellsNoSessionFromASearchThatFailed(t *testing.T) {
	const id = "019d2c0d-ac3c-7b72-bb1d-0f246ad1f0d0"
	type fixture struct{ home, repo, sessions string }
	setup := func(t *testing.T) fixture {
		home := isolateCodexHome(t)
		return fixture{home: home, repo: t.TempDir(), sessions: filepath.Join(home, ".codex", "sessions")}
	}
	find := func(f fixture, agentSessionID string) (*adapterprotocol.FindSessionResult, error) {
		return handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: f.repo, AgentID: "OxA1", AgentSessionID: agentSessionID})
	}
	wantAbsent := func(t *testing.T, got *adapterprotocol.FindSessionResult, err error) {
		t.Helper()
		if err != nil || got == nil || got.SessionFile != "" {
			t.Fatalf("got %+v, %v; want an empty result", got, err)
		}
	}
	wantFailure := func(t *testing.T, got *adapterprotocol.FindSessionResult, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("got %+v, nil; want an error, not no session", got)
		}
		if errors.Is(err, errNoTranscript) {
			t.Fatalf("error %v carries the absence sentinel", err)
		}
	}
	lookups := map[string]string{"by id": id, "by recency": ""}

	t.Run("no sessions directory", func(t *testing.T) {
		f := setup(t)
		for name, agentSessionID := range lookups {
			got, err := find(f, agentSessionID)
			if err != nil || got == nil || got.SessionFile != "" {
				t.Fatalf("%s: got %+v, %v; want an empty result", name, got, err)
			}
		}
	})

	t.Run("only other conversations", func(t *testing.T) {
		f := setup(t)
		writeCodexSession(t, filepath.Join(f.sessions, "2026", "04", "02", "rollout-other.jsonl"), "other-id", filepath.Join(f.home, "elsewhere"))
		for name, agentSessionID := range lookups {
			got, err := find(f, agentSessionID)
			if err != nil || got == nil || got.SessionFile != "" {
				t.Fatalf("%s: got %+v, %v; want an empty result", name, got, err)
			}
		}
	})

	t.Run("only conversations older than the recording", func(t *testing.T) {
		f := setup(t)
		path := filepath.Join(f.sessions, "2026", "04", "02", "rollout-old.jsonl")
		writeCodexSession(t, path, id, f.repo)
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		since := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
		got, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: f.repo, AgentID: "OxA1", Since: since})
		wantAbsent(t, got, err)
	})

	t.Run("a file not yet carrying its session_meta is no one's yet", func(t *testing.T) {
		f := setup(t)
		path := filepath.Join(f.sessions, "2026", "04", "02", "rollout-new.jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := find(f, id)
		wantAbsent(t, got, err)
	})

	t.Run("the sessions path is not a directory", func(t *testing.T) {
		f := setup(t)
		if err := os.MkdirAll(filepath.Dir(f.sessions), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.sessions, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for name, agentSessionID := range lookups {
			t.Run(name, func(t *testing.T) {
				got, err := find(f, agentSessionID)
				wantFailure(t, got, err)
			})
		}
	})

	t.Run("the codex directory is not a directory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows reports a path through a file as not found, not ENOTDIR")
		}
		f := setup(t)
		// the sessions path runs through a file: stat fails with ENOTDIR
		if err := os.WriteFile(filepath.Dir(f.sessions), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for name, agentSessionID := range lookups {
			t.Run(name, func(t *testing.T) {
				got, err := find(f, agentSessionID)
				wantFailure(t, got, err)
			})
		}
	})

	t.Run("a candidate cannot be read", func(t *testing.T) {
		f := setup(t)
		// a first line past the scanner's limit cannot be read: the file may
		// be the session asked for, so it cannot count as someone else's
		path := filepath.Join(f.sessions, "2026", "04", "02", "rollout-huge.jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Repeat("x", 2<<20)), 0o600); err != nil {
			t.Fatal(err)
		}
		for name, agentSessionID := range lookups {
			t.Run(name, func(t *testing.T) {
				got, err := find(f, agentSessionID)
				wantFailure(t, got, err)
			})
		}
	})

	t.Run("a directory cannot be searched", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod cannot remove directory access on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root reads a directory whatever its mode")
		}
		f := setup(t)
		day := filepath.Join(f.sessions, "2026", "04", "02")
		writeCodexSession(t, filepath.Join(day, "rollout-requested.jsonl"), id, f.repo)
		if err := os.Chmod(day, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(day, 0o755) })
		for name, agentSessionID := range lookups {
			t.Run(name, func(t *testing.T) {
				got, err := find(f, agentSessionID)
				wantFailure(t, got, err)
			})
		}
	})

	t.Run("a candidate cannot be inspected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod cannot remove directory access on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root inspects a directory's entries whatever its mode")
		}
		f := setup(t)
		day := filepath.Join(f.sessions, "2026", "04", "02")
		writeCodexSession(t, filepath.Join(day, "rollout-requested.jsonl"), id, f.repo)
		// readable but not searchable: the listing works, inspecting an entry
		// (an lstat) does not
		if err := os.Chmod(day, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(day, 0o755) })
		for name, agentSessionID := range lookups {
			t.Run(name, func(t *testing.T) {
				got, err := find(f, agentSessionID)
				wantFailure(t, got, err)
			})
		}
	})

	t.Run("a match is returned whatever else could not be read", func(t *testing.T) {
		f := setup(t)
		want := filepath.Join(f.sessions, "2026", "04", "03", "rollout-requested.jsonl")
		writeCodexSession(t, want, id, f.repo)
		huge := filepath.Join(f.sessions, "2026", "04", "02", "rollout-huge.jsonl")
		if err := os.MkdirAll(filepath.Dir(huge), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(huge, []byte(strings.Repeat("x", 2<<20)), 0o600); err != nil {
			t.Fatal(err)
		}
		for name, agentSessionID := range lookups {
			got, err := find(f, agentSessionID)
			if err != nil || got == nil || got.SessionFile != want {
				t.Fatalf("%s: got %+v, %v; want %q", name, got, err, want)
			}
		}
	})
}

// A session file removed between the listing and the open is no one's: there
// is nothing left to read. One that cannot be opened may be the session asked
// for, so it is an error.
func TestCodexSessionMetaTellsAFileGoneFromOneUnreadable(t *testing.T) {
	meta, err := codexSessionMeta(filepath.Join(t.TempDir(), "gone.jsonl"))
	if err != nil || meta != nil {
		t.Fatalf("a removed file: got %+v, %v; want nil, nil", meta, err)
	}

	t.Run("cannot be opened", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows reports a path through a file as not found, not ENOTDIR")
		}
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if meta, err := codexSessionMeta(filepath.Join(file, "x.jsonl")); err == nil {
			t.Fatalf("a path through a file: got %+v, nil; want an error", meta)
		}
	})
}

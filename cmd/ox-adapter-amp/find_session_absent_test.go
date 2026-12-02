package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// setFindSessionHome points the home directory at a fresh temp dir on every
// platform and proves it took before the test relies on it.
func setFindSessionHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if got, err := os.UserHomeDir(); err != nil || got != home {
		t.Fatalf("home = %q (%v), want %q", got, err, home)
	}
	return home
}

func writeSidecar(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"type":"user","content":"hi"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestFindSessionVerifiedAbsenceIsEmptyResult: ox finalizes a recording only
// when find-session succeeds with no session file; an error keeps the stop
// pending until a later lookup completes. Failure prevented: an Amp thread
// that never produced a sidecar staying pending forever because "no sidecar"
// was reported as a failed lookup.
func TestFindSessionVerifiedAbsenceIsEmptyResult(t *testing.T) {
	tests := []struct {
		name     string
		threadID string
		setup    func(t *testing.T, home string)
	}{
		{name: "no sidecar directories", threadID: "T-missing", setup: func(*testing.T, string) {}},
		{name: "both directories hold other threads", threadID: "https://ampcode.com/threads/T-missing", setup: func(t *testing.T, home string) {
			for _, dir := range ampSessionsDirs(home) {
				writeSidecar(t, filepath.Join(dir, "T-other.jsonl"))
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := setFindSessionHome(t)
			tt.setup(t, home)

			got, err := handleFindSession(adapterprotocol.FindSessionParams{AgentSessionID: tt.threadID})
			if err != nil {
				t.Fatalf("verified absence must be an empty result, got error: %v", err)
			}
			if got == nil || *got != (adapterprotocol.FindSessionResult{}) {
				t.Fatalf("result = %+v, want an empty result", got)
			}
		})
	}
}

// TestFindSessionIncompleteLookupIsAnError: a location that could not be
// inspected may hold this thread's sidecar, and an id that cannot be bound
// to a sidecar names nothing to look for; neither is a completed search.
// Failure prevented: a probe error swallowed and answered as "no sidecar",
// finalizing the recording without the turns it cannot see.
func TestFindSessionIncompleteLookupIsAnError(t *testing.T) {
	tests := []struct {
		name     string
		threadID string
		setup    func(t *testing.T, home string)
	}{
		{name: "sidecar directory is blocked by a file", threadID: "T-blocked", setup: func(t *testing.T, home string) {
			// ENOTDIR on unix; Windows reports a path through a file as
			// not-exist, which is absence there, so the lever is unix-only
			if runtime.GOOS == "windows" {
				t.Skip("a path through a regular file is not-exist on Windows")
			}
			blocker := filepath.Join(home, ".cache", "amp")
			if err := os.MkdirAll(filepath.Dir(blocker), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(blocker, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "sidecar links to another thread's file", threadID: "T-linked", setup: func(t *testing.T, home string) {
			if runtime.GOOS == "windows" {
				t.Skip("creating a symlink needs a privilege Windows test runners lack")
			}
			// the name binds the thread only if it is the file's own name
			dir := ampSessionsDirs(home)[0]
			writeSidecar(t, filepath.Join(dir, "T-other.jsonl"))
			if err := os.Symlink(filepath.Join(dir, "T-other.jsonl"), filepath.Join(dir, "T-linked.jsonl")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "no thread id", threadID: "", setup: func(*testing.T, string) {}},
		{name: "thread id escapes the sidecar directory", threadID: "../T-escape", setup: func(*testing.T, string) {}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := setFindSessionHome(t)
			tt.setup(t, home)

			got, err := handleFindSession(adapterprotocol.FindSessionParams{AgentSessionID: tt.threadID})
			if err == nil {
				t.Fatalf("result = %+v, want an error", got)
			}
			if errors.Is(err, errNoTranscript) {
				t.Fatalf("an incomplete lookup was reported as absent: %v", err)
			}
		})
	}
}

// TestFindSessionMatchOutranksOtherLocationErrors: once the thread's sidecar
// is found, an error probing the other location is irrelevant. Failure
// prevented: a broken bridge directory hiding a readable legacy sidecar.
func TestFindSessionMatchOutranksOtherLocationErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a path through a regular file is not-exist on Windows, so there is no probe error to outrank")
	}
	home := setFindSessionHome(t)
	blocker := filepath.Join(home, ".cache", "amp")
	if err := os.MkdirAll(filepath.Dir(blocker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".amp", "sessions", "T-legacy.jsonl")
	writeSidecar(t, want)

	got, err := handleFindSession(adapterprotocol.FindSessionParams{AgentSessionID: "T-legacy"})
	if err != nil {
		t.Fatalf("find-session: %v", err)
	}
	if got.SessionFile != want {
		t.Fatalf("session file = %q, want %q", got.SessionFile, want)
	}
}

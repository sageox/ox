package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

// newDispatchRepo returns a repo root the one-shot dispatcher accepts: it
// refuses any repo root without a .sageox directory before a handler runs.
func newDispatchRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".sageox"), 0o755); err != nil {
		t.Fatal(err)
	}
	return repo
}

// TestFindSessionVerifiedAbsenceIsEmptyResult: ox finalizes a recording only
// when find-session succeeds with no session file; an error keeps the stop
// pending until a later lookup completes. Failure prevented: a conversation
// that never wrote aider history staying pending forever because "no history"
// was reported as a failed lookup.
func TestFindSessionVerifiedAbsenceIsEmptyResult(t *testing.T) {
	since := time.Now().Add(-time.Hour).UTC()
	tests := []struct {
		name  string
		setup func(t *testing.T, repo string)
	}{
		{name: "no history file", setup: func(*testing.T, string) {}},
		{name: "history not modified after since", setup: func(t *testing.T, repo string) {
			history := filepath.Join(repo, aiderHistoryFile)
			if err := os.WriteFile(history, []byte("# aider chat started at 2024-01-15 14:30:45\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := since.Add(-time.Hour)
			if err := os.Chtimes(history, old, old); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := newDispatchRepo(t)
			tt.setup(t, repo)
			p := adapterprotocol.FindSessionParams{RepoRoot: repo, Since: since.Format(time.RFC3339)}

			got, err := handleFindSession(p)
			if err != nil {
				t.Fatalf("verified absence must be an empty result, got error: %v", err)
			}
			if got == nil || *got != (adapterprotocol.FindSessionResult{}) {
				t.Fatalf("result = %+v, want an empty result", got)
			}

			// the answer as ox reads it: a success naming no session file
			var out bytes.Buffer
			args := []string{"find-session", "--repo-root", repo, "--since", p.Since}
			if err := adapterruntime.RunWithArgs(newConfig(), args, nil, &out); err != nil {
				t.Fatalf("dispatch: %v; output: %s", err, out.String())
			}
			dec := json.NewDecoder(&out)
			dec.DisallowUnknownFields()
			var wire adapterprotocol.FindSessionResult
			if err := dec.Decode(&wire); err != nil {
				t.Fatalf("decode find-session output: %v", err)
			}
			if wire.SessionFile != "" {
				t.Fatalf("session_file = %q, want empty", wire.SessionFile)
			}
		})
	}
}

// TestFindSessionUnreadableHistoryIsAnError: a history that exists but cannot
// be read may hold this conversation, so the lookup failed rather than
// completed. Failure prevented: an escaping or non-regular history answered
// as "no session", finalizing the recording without its turns.
func TestFindSessionUnreadableHistoryIsAnError(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, repo string)
	}{
		{name: "history is a directory", setup: func(t *testing.T, repo string) {
			if err := os.Mkdir(filepath.Join(repo, aiderHistoryFile), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "history symlink escapes the repo", setup: func(t *testing.T, repo string) {
			outside := filepath.Join(t.TempDir(), "notes.md")
			if err := os.WriteFile(outside, []byte("# aider chat started at 2024-01-15 14:30:45\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(repo, aiderHistoryFile)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			tt.setup(t, repo)

			got, err := handleFindSession(adapterprotocol.FindSessionParams{RepoRoot: repo})
			if err == nil {
				t.Fatalf("result = %+v, want an error", got)
			}
			if errors.Is(err, errNoTranscript) {
				t.Fatalf("an unreadable history was reported as absent: %v", err)
			}
		})
	}
}

// TestFindSessionMissingRepoRootIsAnError: aider's only search location is
// inside the repo root, so a root that does not exist would look like "no
// history". The one-shot dispatcher refuses it before the handler runs; this
// pins that the absence answer is never reached for bad input.
func TestFindSessionMissingRepoRootIsAnError(t *testing.T) {
	t.Parallel()
	repo := filepath.Join(t.TempDir(), "missing")

	var out bytes.Buffer
	if err := adapterruntime.RunWithArgs(newConfig(), []string{"find-session", "--repo-root", repo}, nil, &out); err == nil {
		t.Fatalf("a missing repo root answered %s, want an error", out.String())
	}
}

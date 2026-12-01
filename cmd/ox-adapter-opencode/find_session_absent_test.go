package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
)

// redirectOpenCodeDB points OpenCode's data dir at a fresh temp home on every
// platform (HOME on macOS, XDG_DATA_HOME on Linux, USERPROFILE on Windows)
// and returns where opencode.db now resolves, proving the resolution before
// any test relies on it.
func redirectOpenCodeDB(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	dataHome := filepath.Join(home, ".local", "share")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", dataHome)
	if got, err := os.UserHomeDir(); err != nil || got != home {
		t.Fatalf("home = %q (%v), want %q", got, err, home)
	}
	want := filepath.Join(dataHome, "opencode", "opencode.db")
	if got := openCodeDBPath(); got != want {
		t.Fatalf("opencode.db resolves to %q, want %q", got, want)
	}
	return want
}

// writeOpenCodeDB builds opencode.db at path with OpenCode's real DDL. When
// seeded it holds one root session, recorded in fixtureDirectory.
func writeOpenCodeDB(t *testing.T, path string, seeded bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open opencode.db: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(fixtureDDL); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	if !seeded {
		return
	}
	if _, err := db.Exec(`INSERT INTO session (id, project_id, parent_id, directory, title, version, model, time_created, time_updated)
		VALUES (?, 'global', NULL, ?, 'Fixture session', '1.18.15', NULL, ?, ?)`,
		fixtureSessionID, fixtureDirectory, fixtureCreatedMS, fixtureCreatedMS); err != nil {
		t.Fatalf("seed session: %v", err)
	}
}

// TestFindSessionVerifiedAbsenceIsEmptyResult: ox finalizes a recording only
// when find-session succeeds with no session file; an error keeps the stop
// pending until a later lookup completes. Failure prevented: an OpenCode
// conversation with no session row staying pending forever because "no
// session" was reported as a failed lookup.
func TestFindSessionVerifiedAbsenceIsEmptyResult(t *testing.T) {
	tests := []struct {
		name   string
		db     string // "", "empty" or "seeded"
		params func(repo string) adapterprotocol.FindSessionParams
	}{
		{name: "no opencode.db", params: func(repo string) adapterprotocol.FindSessionParams {
			return adapterprotocol.FindSessionParams{RepoRoot: repo}
		}},
		{name: "session id not in opencode.db", db: "seeded", params: func(repo string) adapterprotocol.FindSessionParams {
			return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: "ses_missing"}
		}},
		{name: "no session for this repo", db: "seeded", params: func(repo string) adapterprotocol.FindSessionParams {
			return adapterprotocol.FindSessionParams{RepoRoot: repo, Since: time.UnixMilli(fixtureCreatedMS - 1000).UTC().Format(time.RFC3339)}
		}},
		{name: "no sessions at all, unscoped", db: "empty", params: func(string) adapterprotocol.FindSessionParams {
			return adapterprotocol.FindSessionParams{}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbPath := redirectOpenCodeDB(t)
			if tt.db != "" {
				writeOpenCodeDB(t, dbPath, tt.db == "seeded")
			}

			got, err := handleFindSession(tt.params(t.TempDir()))
			if err != nil {
				t.Fatalf("verified absence must be an empty result, got error: %v", err)
			}
			if got == nil || *got != (adapterprotocol.FindSessionResult{}) {
				t.Fatalf("result = %+v, want an empty result", got)
			}
		})
	}
}

// TestFindSessionFailedLookupIsAnError: a database that cannot be opened or
// queried may hold this conversation, so the lookup failed rather than
// completed. Failure prevented: a broken or unreadable opencode.db answered
// as "no session", finalizing the recording without its turns.
func TestFindSessionFailedLookupIsAnError(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(t *testing.T, dbPath string)
		params adapterprotocol.FindSessionParams
	}{
		{name: "directory at the opencode.db path", setup: func(t *testing.T, dbPath string) {
			if err := os.MkdirAll(dbPath, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "opencode.db is not SQLite", setup: func(t *testing.T, dbPath string) {
			if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dbPath, bytes.Repeat([]byte("not a database\n"), 512), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "data directory runs through a file", setup: func(t *testing.T, dbPath string) {
			if runtime.GOOS == "windows" {
				t.Skip("Windows reports a path through a file as not found, not ENOTDIR")
			}
			// stat of the database fails with ENOTDIR, not not-exist
			if err := os.MkdirAll(filepath.Dir(filepath.Dir(dbPath)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Dir(dbPath), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "invalid since", setup: func(t *testing.T, dbPath string) {
			writeOpenCodeDB(t, dbPath, true)
		}, params: adapterprotocol.FindSessionParams{Since: "yesterday"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.setup(t, redirectOpenCodeDB(t))

			got, err := handleFindSession(tt.params)
			if err == nil {
				t.Fatalf("result = %+v, want an error", got)
			}
			if errors.Is(err, errNoTranscript) {
				t.Fatalf("a failed lookup was reported as absent: %v", err)
			}
		})
	}
}

// TestServeFindSessionStillErrorsOnAbsence: only the one-shot handler answers
// absence with an empty result; serve mode reports it as an error, as it
// always has. Failure prevented: serve mode storing an empty session handle
// for the agent, so its later reads target no session at all.
func TestServeFindSessionStillErrorsOnAbsence(t *testing.T) {
	redirectOpenCodeDB(t)

	// serve dispatch refuses a repo root without .sageox before the handler runs
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".sageox"), 0o755); err != nil {
		t.Fatal(err)
	}
	params, err := json.Marshal(adapterprotocol.FindSessionParams{AgentID: "OxTest", RepoRoot: repo})
	if err != nil {
		t.Fatal(err)
	}
	var input, output bytes.Buffer
	if err := json.NewEncoder(&input).Encode(adapterprotocol.Request{ID: 1, Method: adapterprotocol.MethodFindSession, Params: params}); err != nil {
		t.Fatal(err)
	}
	handleServe(adapterruntime.NewServer(&input, &output))

	dec := json.NewDecoder(&output)
	dec.DisallowUnknownFields()
	var response struct {
		ID     int                                `json:"id"`
		Result *adapterprotocol.FindSessionResult `json:"result"`
		Error  *adapterprotocol.RPCError          `json:"error"`
	}
	if err := dec.Decode(&response); err != nil {
		t.Fatalf("decode serve response: %v", err)
	}
	if response.Error == nil {
		t.Fatalf("serve find-session answered %+v for an absent session, want an error", response.Result)
	}
	if response.Error.Code == adapterprotocol.ErrCodeInvalidParams {
		t.Fatalf("serve refused the request before looking up the session: %s", response.Error.Message)
	}
}

func TestFindSessionReturnsTheSessionItFound(t *testing.T) {
	writeOpenCodeDB(t, redirectOpenCodeDB(t), true)
	got, err := handleFindSession(adapterprotocol.FindSessionParams{AgentSessionID: fixtureSessionID})
	if err != nil || got == nil || got.SessionFile != "opencode:"+fixtureSessionID {
		t.Fatalf("find-session = %+v, %v; want %q", got, err, "opencode:"+fixtureSessionID)
	}
}

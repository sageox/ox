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

// redirectGooseDB points Goose's data dir at a fresh temp home on every
// platform and returns where sessions.db now resolves, proving the
// resolution before any test relies on it.
func redirectGooseDB(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	dataHome := filepath.Join(home, "data")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", dataHome)
	if got, err := os.UserHomeDir(); err != nil || got != home {
		t.Fatalf("home = %q (%v), want %q", got, err, home)
	}
	want := filepath.Join(dataHome, "goose", "sessions", "sessions.db")
	if got := gooseDBPath(); got != want {
		t.Fatalf("sessions.db resolves to %q, want %q", got, want)
	}
	return want
}

// writeGooseDB builds sessions.db at path from Goose's real DDL and seed,
// which holds one session, fx_session_1, recorded in /repo/fixture.
func writeGooseDB(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sessions.db: %v", err)
	}
	defer func() { _ = db.Close() }()
	// Goose's database is in WAL mode, and openDB's read-only handle asks for
	// WAL: on a rollback-journal file that request is a write and fails.
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatalf("set WAL mode: %v", err)
	}
	if _, err := db.Exec(realSchemaSQL); err != nil {
		t.Fatalf("apply real schema: %v", err)
	}
	if _, err := db.Exec(realSeedSQL); err != nil {
		t.Fatalf("apply seed data: %v", err)
	}
}

// TestFindSessionVerifiedAbsenceIsEmptyResult: ox finalizes a recording only
// when find-session succeeds with no session file; an error keeps the stop
// pending until a later lookup completes. Failure prevented: a Goose
// conversation with no session row staying pending forever because "no
// session" was reported as a failed lookup.
func TestFindSessionVerifiedAbsenceIsEmptyResult(t *testing.T) {
	tests := []struct {
		name   string
		seeded bool
		params func(repo string) adapterprotocol.FindSessionParams
	}{
		{name: "no sessions.db", params: func(repo string) adapterprotocol.FindSessionParams {
			return adapterprotocol.FindSessionParams{RepoRoot: repo}
		}},
		{name: "session id not in sessions.db", seeded: true, params: func(repo string) adapterprotocol.FindSessionParams {
			return adapterprotocol.FindSessionParams{RepoRoot: repo, AgentSessionID: "missing"}
		}},
		{name: "no session since then, unscoped", seeded: true, params: func(string) adapterprotocol.FindSessionParams {
			return adapterprotocol.FindSessionParams{Since: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
		}},
		{name: "no session for this repo", seeded: true, params: func(repo string) adapterprotocol.FindSessionParams {
			return adapterprotocol.FindSessionParams{RepoRoot: repo, Since: time.Unix(0, 0).UTC().Format(time.RFC3339)}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbPath := redirectGooseDB(t)
			if tt.seeded {
				writeGooseDB(t, dbPath)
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
// completed. Failure prevented: a broken or unreadable sessions.db answered
// as "no session", finalizing the recording without its turns.
func TestFindSessionFailedLookupIsAnError(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(t *testing.T, dbPath string)
		params adapterprotocol.FindSessionParams
	}{
		{name: "directory at the sessions.db path", setup: func(t *testing.T, dbPath string) {
			if err := os.MkdirAll(dbPath, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "sessions.db is not SQLite", setup: func(t *testing.T, dbPath string) {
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
		{name: "invalid since", setup: writeGooseDB, params: adapterprotocol.FindSessionParams{Since: "yesterday"}},
		{name: "data directory unresolvable", setup: func(t *testing.T, _ string) {
			t.Setenv("HOME", "")
			t.Setenv("USERPROFILE", "")
			t.Setenv("XDG_DATA_HOME", "")
			if got := gooseDBPath(); got != "" {
				t.Fatalf("sessions.db still resolves to %q", got)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.setup(t, redirectGooseDB(t))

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
	redirectGooseDB(t)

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
	writeGooseDB(t, redirectGooseDB(t))
	got, err := handleFindSession(adapterprotocol.FindSessionParams{AgentSessionID: "fx_session_1"})
	if err != nil || got == nil || got.SessionFile != sessionFilePrefix+"fx_session_1" {
		t.Fatalf("find-session = %+v, %v; want %q", got, err, sessionFilePrefix+"fx_session_1")
	}
}

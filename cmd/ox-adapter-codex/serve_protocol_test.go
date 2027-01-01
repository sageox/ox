package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const serveSessionID = "019d2c0d-ac3c-7b72-bb1d-0f246ad1f0d0"

func newServeFixture(t *testing.T) (repo, sessionFile, wantText string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	repo = t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".sageox"), 0o755))
	sessions, err := codexSessionsDir()
	require.NoError(t, err)
	sessionFile = filepath.Join(sessions, "session.jsonl")
	require.NoError(t, os.MkdirAll(sessions, 0o755))
	require.NoError(t, os.WriteFile(sessionFile, []byte(fmt.Sprintf(
		`{"timestamp":"2027-01-01T10:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n"+
			`{"timestamp":"2027-01-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello codex"}]}}`+"\n",
		serveSessionID, repo)), 0o600))
	return repo, sessionFile, "hello codex"
}

// serveResponses feeds lines to serve mode over stdio and returns the
// responses by request ID. Watcher push events have no ID and are skipped.
func serveResponses(t *testing.T, lines ...string) map[int]serveResponse {
	t.Helper()
	var out bytes.Buffer
	err := adapterruntime.RunWithArgs(adapterruntime.Config{Serve: handleServe}, []string{"--serve"},
		strings.NewReader(strings.Join(lines, "\n")+"\n"), &out)
	require.NoError(t, err)

	responses := map[int]serveResponse{}
	dec := json.NewDecoder(&out)
	for dec.More() {
		var r serveResponse
		require.NoError(t, dec.Decode(&r))
		if r.ID != 0 {
			responses[r.ID] = r
		}
	}
	return responses
}

type serveResponse struct {
	ID     int                       `json:"id"`
	Result json.RawMessage           `json:"result"`
	Error  *adapterprotocol.RPCError `json:"error"`
}

func serveRequest(t *testing.T, id int, method string, params any) string {
	t.Helper()
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	line, err := json.Marshal(adapterprotocol.Request{ID: id, Method: method, Params: raw})
	require.NoError(t, err)
	return string(line)
}

// Failure prevented: the daemon getting another session's entries, no answer
// to a bad request, or entries for a session it already ended.
func TestServeSessionLifecycleOverStdio(t *testing.T) {
	repo, sessionFile, wantText := newServeFixture(t)
	info, err := os.Stat(sessionFile)
	require.NoError(t, err)

	find := adapterprotocol.FindSessionParams{RepoRoot: repo, AgentID: "OxTest", AgentSessionID: serveSessionID}
	read := adapterprotocol.ReadFromOffsetParams{AgentID: "OxTest"}
	got := serveResponses(t,
		serveRequest(t, 1, adapterprotocol.MethodReadFromOffset, read),
		serveRequest(t, 2, adapterprotocol.MethodFindSession, find),
		"{not json",
		serveRequest(t, 3, adapterprotocol.MethodReadFromOffset, read),
		serveRequest(t, 4, "no-such-method", map[string]string{}),
		serveRequest(t, 5, adapterprotocol.MethodEndSession, adapterprotocol.EndSessionParams{AgentID: "OxTest"}),
		serveRequest(t, 6, adapterprotocol.MethodReadFromOffset, read),
		serveRequest(t, 7, adapterprotocol.MethodFindSession,
			adapterprotocol.FindSessionParams{RepoRoot: "relative/repo", AgentID: "OxTest"}),
		serveRequest(t, 8, adapterprotocol.MethodShutdown, map[string]string{}),
		serveRequest(t, 9, adapterprotocol.MethodFindSession, find),
	)

	for _, id := range []int{1, 6} {
		require.NotNil(t, got[id].Error, "read without a live session, request %d", id)
		assert.Contains(t, got[id].Error.Message, "session not found")
	}

	require.Nil(t, got[2].Error)
	var found adapterprotocol.FindSessionResult
	require.NoError(t, json.Unmarshal(got[2].Result, &found))
	assert.Equal(t, sessionFile, found.SessionFile)

	require.Nil(t, got[3].Error, "a malformed line must not stop the next request")
	var page adapterprotocol.ReadFromOffsetResult
	require.NoError(t, json.Unmarshal(got[3].Result, &page))
	require.Len(t, page.Entries, 1)
	assert.Equal(t, wantText, page.Entries[0].Content)
	assert.Equal(t, info.Size(), page.NewOffset)

	require.NotNil(t, got[4].Error)
	assert.Equal(t, adapterprotocol.ErrCodeMethodNotFound, got[4].Error.Code)
	require.Contains(t, got, 5)
	assert.Nil(t, got[5].Error)
	require.NotNil(t, got[7].Error)
	assert.Equal(t, adapterprotocol.ErrCodeInvalidParams, got[7].Error.Code)
	require.Contains(t, got, 8)
	assert.NotContains(t, got, 9, "nothing is served after shutdown")
}

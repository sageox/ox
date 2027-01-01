package glance

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/ledger"
)

func put(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func putMurmur(t *testing.T, root string, m ledger.MurmurFile) {
	t.Helper()
	data, err := json.Marshal(m)
	require.NoError(t, err)
	put(t, filepath.Join(root, ledger.MurmurFilePath(m.Timestamp, m.ID)), string(data))
}

// Failure prevented: glance reports murmurs outside the window, misses ones inside it, or loses their files.
func TestHarvestMurmursReturnsTheWindowNewestFirst(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	base := time.Date(2025, 3, 4, 10, 30, 0, 0, time.UTC)
	for _, m := range []ledger.MurmurFile{
		{ID: "before", Timestamp: base.Add(-time.Minute)},
		{ID: "first", Timestamp: base, PrincipalID: "person-a", AgentID: "Ox1111", Topic: "file-changes", Content: "edited", Importance: "normal",
			Metadata: map[string]string{"files": " b.go, a.go ,,b.go", "branch": "feature-x"}},
		{ID: "next-hour", Timestamp: base.Add(2 * time.Hour)},
		{ID: "after", Timestamp: base.Add(2*time.Hour + time.Minute)},
	} {
		putMurmur(t, root, m)
	}
	put(t, filepath.Join(root, ledger.MurmurDateHourDir(base), "notes.txt"), "not json")

	got, err := HarvestMurmurs(root, base, base.Add(2*time.Hour))
	require.NoError(t, err)
	require.Len(t, got.Murmurs, 2)
	assert.Equal(t, "next-hour", got.Murmurs[0].ID)
	assert.Equal(t, MurmurRecord{
		ID: "first", User: "person-a", AgentID: "Ox1111", Topic: "file-changes", Time: base, Content: "edited",
		Files: []string{"a.go", "b.go"}, Branch: "feature-x", Importance: "normal",
	}, got.Murmurs[1])
}

// Failure prevented: a corrupt ledger file is silently dropped and the report reads "all clear".
func TestHarvestMurmursRejectsACorruptFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	at := time.Date(2025, 3, 4, 10, 0, 0, 0, time.UTC)
	put(t, filepath.Join(root, ledger.MurmurDateHourDir(at), "broken.json"), "{")

	got, err := HarvestMurmurs(root, at, at.Add(time.Minute))
	assert.ErrorContains(t, err, "broken.json")
	assert.Nil(t, got)
}

// Failure prevented: sessions lose their title, author, or touched files, so collisions go unreported.
func TestHarvestSessionsCollectsTitleUserAndFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	session := func(name, file, content string) { put(t, filepath.Join(root, "sessions", name, file), content) }
	meta := func(name, username string) {
		session(name, "meta.json", `{"version":"1.0","session_name":"`+name+`","username":"`+username+`","title":"meta title"}`)
	}
	tool := func(name, path string) string {
		input, err := json.Marshal(map[string]string{"file_path": path})
		require.NoError(t, err)
		line, err := json.Marshal(map[string]string{"type": "tool", "tool_name": name, "tool_input": string(input)})
		require.NoError(t, err)
		return string(line) + "\n"
	}

	const summarized = "2025-03-04T09-00-person-a-Ox0001"
	meta(summarized, "person-a@test.sageox.ai")
	session(summarized, "summary.json", `{"title":"Fix uploader","summary":"Retries now work","files_changed":[{"path":"internal/upload/retry.go"}]}`)
	session(summarized, "raw.jsonl", tool("Edit", "/work/repo/internal/ignored.go"))

	const raw = "2025-03-04T10-00-person-b-Ox0002"
	session(raw, "raw.jsonl",
		tool("Edit", "/work/repo/internal/auth/token.go")+
			tool("write", "/work/repo/go.mod")+
			tool("MultiEdit", "/work/repo/web/app.ts")+
			tool("Edit", "/work/repo/internal/auth/token.go")+
			tool("Read", "/work/repo/internal/read-only.go")+
			`{"type":"tool","tool_name":"Write","tool_input":"{\"path\":\"/work/repo/cmd/ox/main.go\"}"}`+"\n"+
			`{"type":"tool","tool_name":"Write","tool_input":"not json"}`+"\n"+
			"{broken \"tool\"\n")

	const pointer = "2025-03-04T11-00-person-c-Ox0003"
	session(pointer, "raw.jsonl", "version https://git-lfs.github.com/spec/v1\noid sha256:"+strings.Repeat("a", 64)+"\nsize 123\n")
	session(pointer, "summary.json", "version https://git-lfs.github.com/spec/v1\n")

	const subagent = "2025-03-04T11-30-person-d-Ox0004"
	session(subagent, "raw.jsonl", tool("Edit", "/work/repo/internal/sub.go"))
	session(subagent, ".recording.json", `{"origin":"subagent","agent_id":"Ox0004"}`)

	const later = "2025-03-05T09-00-person-e-Ox0005"
	session(later, "raw.jsonl", tool("Edit", "/work/repo/internal/later.go"))

	got, err := HarvestSessions(root, time.Date(2025, 3, 4, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 4, 23, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	assert.Equal(t, 1, got.SkippedDehydrated)
	require.Len(t, got.Sessions, 3, "subagent and out-of-window sessions are excluded")

	dehydrated, fromRaw, fromSummary := got.Sessions[0], got.Sessions[1], got.Sessions[2]
	assert.Equal(t, pointer, dehydrated.Name)
	assert.Equal(t, "person-c", dehydrated.User)
	assert.Empty(t, dehydrated.Files)

	assert.Equal(t, "person-b", fromRaw.User, "user comes from the folder name when meta is absent")
	assert.Equal(t, []string{"cmd/ox/main.go", "go.mod", "internal/auth/token.go", "web/app.ts"}, fromRaw.Files)

	assert.Equal(t, "person-a", fromSummary.User, "email domain is not published as part of the name")
	assert.Equal(t, "Fix uploader", fromSummary.Title)
	assert.Equal(t, "Retries now work", fromSummary.Summary)
	assert.Equal(t, []string{"internal/upload/retry.go"}, fromSummary.Files)

	records := SessionFilesToMurmurRecords(got.Sessions)
	require.Len(t, records, 2, "sessions without files cannot collide")
	assert.Equal(t, MurmurRecord{ID: "session:" + raw, User: "person-b", Topic: "session", Time: fromRaw.Time, Files: fromRaw.Files}, records[0])
}

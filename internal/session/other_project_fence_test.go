package session

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// projectTranscript writes a Claude transcript whose turns stand, in order,
// in the given folders, and returns the entries an adapter reads from it.
func projectTranscript(t *testing.T, path string, cwds []string) []Entry {
	t.Helper()
	var body []byte
	entries := make([]Entry, 0, len(cwds))
	for i, cwd := range cwds {
		start := int64(len(body))
		body = fmt.Appendf(body, "{\"type\":\"user\",\"sessionId\":\"s\",\"cwd\":%q,\"message\":{\"role\":\"user\",\"content\":\"turn %d\"}}\n", cwd, i)
		entries = append(entries, Entry{Type: EntryTypeUser, Content: fmt.Sprintf("turn %d", i), SourceStart: start, SourceEnd: int64(len(body))})
	}
	require.NoError(t, os.WriteFile(path, body, 0o600))
	return entries
}

func writeOxConfig(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".sageox", "config.json"), []byte(`{"config_version":"2"}`), 0o600))
}

// Failure prevented: a session that began in the repo cds into another project
// (another git checkout, another Ox project), and that project's turns reach
// this repo's team-visible Ledger through any capture path: the live batch
// (hook, daemon, stop drain), the batch while paused (which otherwise writes
// and masks at publication), or a replay from the start (stop, finalize).
// Turns in a folder of no project are still captured, and capture resumes
// when the session comes back.
func TestAnotherProjectsTurnsAreNeverWritten(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	repo, otherOx, otherGit, plain := filepath.Join(root, "repo"), filepath.Join(root, "other-ox"), filepath.Join(root, "other-git"), filepath.Join(root, "plain")
	writeOxConfig(t, repo)
	writeOxConfig(t, otherOx)
	require.NoError(t, os.MkdirAll(filepath.Join(otherGit, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "sub"), 0o755))
	require.NoError(t, os.MkdirAll(plain, 0o755))

	source := filepath.Join(root, "s.jsonl")
	entries := projectTranscript(t, source, []string{repo, otherOx, otherOx, repo, otherGit, plain, otherOx, filepath.Join(repo, "sub")})
	want := []string{"turn 0", "turn 3", "turn 5", "turn 7"}
	skipped := []string{"turn 1", "turn 2", "turn 4", "turn 6"}
	size := entries[len(entries)-1].SourceEnd
	state := RecordingState{CommandRedactionVersion: 1, AdapterName: "claude-code", SessionFile: source, WorkspacePath: repo}

	requireOnly := func(t *testing.T, written string) {
		t.Helper()
		for _, turn := range want {
			require.Contains(t, written, `"`+turn+`"`, "a turn outside another project was not captured")
		}
		for _, turn := range skipped {
			require.NotContains(t, written, `"`+turn+`"`, "another project's turn was written")
		}
	}

	t.Run("live batch", func(t *testing.T) {
		t.Parallel()
		entries := slices.Clone(entries) // a batch rewrites the entries it is handed
		raw, statePath := writeAppendFixture(t, state)
		batch := writeTitleBatch(t, raw, statePath, "", size, entries...)
		requireOnly(t, string(batch.Bytes))
		require.Equal(t, len(want), batch.Entries)
		after := loadFixtureState(t, statePath)
		require.Equal(t, size, after.SourceOffset, "the cursor moves past the skipped turns")
	})

	t.Run("batch read while paused", func(t *testing.T) {
		t.Parallel()
		entries := slices.Clone(entries) // a batch rewrites the entries it is handed
		raw, statePath := writeAppendFixture(t, state)
		setSuspended(t, statePath, true)
		batch := writeTitleBatch(t, raw, statePath, "", size, entries...)
		for _, turn := range skipped {
			require.NotContains(t, string(batch.Bytes), `"`+turn+`"`, "another project's turn was written for the pause to mask")
		}
	})

	t.Run("replay from the start", func(t *testing.T) {
		t.Parallel()
		entries := slices.Clone(entries) // a batch rewrites the entries it is handed
		path := filepath.Join(t.TempDir(), "raw.jsonl")
		w, err := NewRawWriter(path, "")
		require.NoError(t, err)
		replayed := state
		require.NoError(t, w.DecideEntriesFor(&replayed, "", entries, CheckTranscript(&replayed)))
		for i := range entries {
			e := entries[i]
			require.NoError(t, w.WriteEntry(&e))
		}
		require.NoError(t, w.Close())
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		requireOnly(t, string(data))
		require.Equal(t, len(want), strings.Count(string(data), `"turn `))
	})

	t.Run("a stop that rebuilds the recording from its transcript", func(t *testing.T) {
		t.Parallel()
		entries := slices.Clone(entries) // a batch rewrites the entries it is handed
		store, err := NewStore(t.TempDir())
		require.NoError(t, err)
		w, err := store.CreateRawForProject("rebuilt", repo)
		require.NoError(t, err)
		replayed := state
		require.NoError(t, w.DecideEntriesFor(&replayed, "", entries, CheckTranscript(&replayed)))
		for _, e := range entries { // as the stop's rebuild writes each turn
			_, err := w.WriteReplayed(e, map[string]any{"type": string(e.Type), "content": e.Content})
			require.NoError(t, err)
		}
		require.NoError(t, w.Close())
		require.Equal(t, len(want), w.Count(), "a turn passed over takes no sequence number")
		data, err := os.ReadFile(w.FilePath())
		require.NoError(t, err)
		requireOnly(t, string(data))
	})

	t.Run("a recording that does not name its repo is fenced by its writer's", func(t *testing.T) {
		t.Parallel()
		entries := slices.Clone(entries) // a batch rewrites the entries it is handed
		unnamed := state
		unnamed.WorkspacePath = ""
		raw, statePath := writeAppendFixture(t, unnamed)
		w, err := NewRawWriter(raw, repo)
		require.NoError(t, err)
		batch, err := w.AppendRecordingBatch(statePath, entries, size, checkAtRead(t, statePath))
		require.NoError(t, err)
		require.NoError(t, w.Close())
		requireOnly(t, string(batch.Bytes))
	})
}

func loadFixtureState(t *testing.T, statePath string) *RecordingState {
	t.Helper()
	data, err := os.ReadFile(statePath)
	require.NoError(t, err)
	state, err := ParseRecordingState(statePath, data)
	require.NoError(t, err)
	return state
}

// Failure prevented: Claude Code revises the session's title while it stands
// in another project. The title names that project's work, and it reached this
// repo's Ledger through the live batch or a replay although the turns around it
// were passed over. A title revised back in the repo is still written.
func TestATitleRevisedInAnotherProjectIsNeverWritten(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo, other := filepath.Join(root, "repo"), filepath.Join(root, "other")
	writeOxConfig(t, repo)
	writeOxConfig(t, other)
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	var body []byte
	var entries []Entry
	turn := func(cwd, text string) {
		start := int64(len(body))
		body = fmt.Appendf(body, "{\"type\":\"user\",\"sessionId\":\"s\",\"cwd\":%q,\"message\":{\"role\":\"user\",\"content\":%q}}\n", cwd, text)
		at = at.Add(time.Second)
		entries = append(entries, Entry{Type: EntryTypeUser, Timestamp: at, Content: text, SourceStart: start, SourceEnd: int64(len(body))})
	}
	title := func(text string) {
		start := int64(len(body))
		body = fmt.Appendf(body, "{\"type\":\"ai-title\",\"aiTitle\":%q,\"sessionId\":\"s\"}\n", text)
		entries = append(entries, Entry{Type: EntryTypeTitle, Timestamp: at, Content: text, SourceStart: start, SourceEnd: int64(len(body))})
	}
	turn(repo, "turn 0")
	turn(other, "turn 1")
	title("Other project title")
	turn(repo, "turn 2")
	title("Repo title")
	source := filepath.Join(root, "s.jsonl")
	require.NoError(t, os.WriteFile(source, body, 0o600))
	size := int64(len(body))
	state := RecordingState{CommandRedactionVersion: 1, AdapterName: "claude-code", SessionFile: source, WorkspacePath: repo}
	requireTitles := func(t *testing.T, written string) {
		t.Helper()
		require.NotContains(t, written, "Other project title", "a title revised in another project was written")
		require.Contains(t, written, "Repo title", "a title revised back in the repo was not written")
	}

	t.Run("live batch", func(t *testing.T) {
		t.Parallel()
		entries := slices.Clone(entries) // a batch rewrites the entries it is handed
		raw, statePath := writeAppendFixture(t, state)
		requireTitles(t, string(writeTitleBatch(t, raw, statePath, "", size, entries...).Bytes))
	})

	t.Run("a read that opens on the title", func(t *testing.T) {
		t.Parallel()
		entries := slices.Clone(entries) // a batch rewrites the entries it is handed
		opening := state
		opening.SourceOffset = entries[2].SourceStart // the read before ended on another project's turn
		raw, statePath := writeAppendFixture(t, opening)
		requireTitles(t, string(writeTitleBatch(t, raw, statePath, "", size, entries[2:]...).Bytes))
	})

	t.Run("replay from the start", func(t *testing.T) {
		t.Parallel()
		entries := slices.Clone(entries) // a batch rewrites the entries it is handed
		path := filepath.Join(t.TempDir(), "raw.jsonl")
		w, err := NewRawWriter(path, "")
		require.NoError(t, err)
		replayed := state
		require.NoError(t, w.DecideEntriesFor(&replayed, "", entries, CheckTranscript(&replayed)))
		for i := range entries {
			e := entries[i]
			require.NoError(t, w.WriteEntry(&e))
		}
		require.NoError(t, w.Close())
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		requireTitles(t, string(data))
	})
}

// Failure prevented: a session that began in the repo visits a sibling
// checkout, and that checkout is deleted (or moved) before the repo's next
// capture reads those turns. With its .git gone, nothing on disk says it was
// a project any more, and its turns reached this repo's Ledger as if taken in
// a plain folder. A folder that has vanished counts as another project's.
func TestADeletedCheckoutsTurnsAreNeverWritten(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo, sibling := filepath.Join(root, "repo"), filepath.Join(root, "sibling")
	writeOxConfig(t, repo)
	require.NoError(t, os.MkdirAll(filepath.Join(sibling, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(sibling, "pkg"), 0o755))
	source := filepath.Join(root, "s.jsonl")
	entries := projectTranscript(t, source, []string{repo, sibling, filepath.Join(sibling, "pkg"), repo})
	// deleted after the turns ran, before any capture read them
	require.NoError(t, os.RemoveAll(sibling))
	size := entries[len(entries)-1].SourceEnd
	state := RecordingState{CommandRedactionVersion: 1, AdapterName: "claude-code", SessionFile: source, WorkspacePath: repo}
	requireOnly := func(t *testing.T, written string) {
		t.Helper()
		require.Contains(t, written, `"turn 0"`)
		require.Contains(t, written, `"turn 3"`, "capture stopped at the deleted checkout")
		require.NotContains(t, written, `"turn 1"`, "a deleted checkout's turn was written")
		require.NotContains(t, written, `"turn 2"`, "a deleted checkout's turn was written")
	}

	t.Run("live batch", func(t *testing.T) {
		t.Parallel()
		entries := slices.Clone(entries) // a batch rewrites the entries it is handed
		raw, statePath := writeAppendFixture(t, state)
		batch := writeTitleBatch(t, raw, statePath, "", size, entries...)
		requireOnly(t, string(batch.Bytes))
		require.Equal(t, size, loadFixtureState(t, statePath).SourceOffset, "the cursor moves past the skipped turns")
	})

	t.Run("replay from the start", func(t *testing.T) {
		t.Parallel()
		entries := slices.Clone(entries) // a batch rewrites the entries it is handed
		path := filepath.Join(t.TempDir(), "raw.jsonl")
		w, err := NewRawWriter(path, "")
		require.NoError(t, err)
		replayed := state
		require.NoError(t, w.DecideEntriesFor(&replayed, "", entries, CheckTranscript(&replayed)))
		for i := range entries {
			e := entries[i]
			require.NoError(t, w.WriteEntry(&e))
		}
		require.NoError(t, w.Close())
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		requireOnly(t, string(data))
	})
}

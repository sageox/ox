package session

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Failure prevented: the fence reads the transcript by path after the check
// that vouched for it. A transcript replaced in between is judged by the
// replacement's records, so a turn read from the original inside another
// project is not marked and is written to this repo's Ledger. The batch (and a
// replay) must defer instead, and the next capture reads it settled.
//
// Not parallel: it swaps the package's otherProjectRecords for the test.
func TestATranscriptReplacedWhileTheFenceReadsItDefersTheBatch(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	// "other" and "plain" are the same length, so the replacement keeps every
	// record where it was and only the folder of turn 1 changes
	repo, other, plain := filepath.Join(root, "repo"), filepath.Join(root, "other"), filepath.Join(root, "plain")
	writeOxConfig(t, repo)
	writeOxConfig(t, other)
	require.NoError(t, os.MkdirAll(plain, 0o755))

	source := filepath.Join(root, "s.jsonl")
	replacement := filepath.Join(root, "replacement.jsonl")
	entries := projectTranscript(t, source, []string{repo, other})
	projectTranscript(t, replacement, []string{repo, plain})
	original, err := os.ReadFile(source)
	require.NoError(t, err)
	size := entries[len(entries)-1].SourceEnd
	state := RecordingState{CommandRedactionVersion: 1, AdapterName: "claude-code", SessionFile: source, WorkspacePath: repo}

	read := otherProjectRecords
	t.Cleanup(func() { otherProjectRecords = read })
	// the replacement lands after the check and before the fence reads
	otherProjectRecords = func(path, repoRoot string, from, to int64, released bool) (map[int64]bool, error) {
		data, err := os.ReadFile(replacement)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(source+".tmp", data, 0o600); err != nil {
			return nil, err
		}
		if err := os.Rename(source+".tmp", source); err != nil {
			return nil, err
		}
		return read(path, repoRoot, from, to, released)
	}
	restore := func(t *testing.T) {
		t.Helper()
		require.NoError(t, os.WriteFile(source, original, 0o600))
	}

	t.Run("live batch", func(t *testing.T) {
		restore(t)
		entries := append([]Entry(nil), entries...) // a batch rewrites the entries it is handed
		raw, statePath := writeAppendFixture(t, state)
		w, err := NewRawWriter(raw, repo)
		require.NoError(t, err)
		batch, err := w.AppendRecordingBatch(statePath, entries, size, checkAtRead(t, statePath))
		require.NoError(t, w.Close())
		require.ErrorIs(t, err, ErrCaptureDeferred, "a batch fenced against a replaced transcript was committed")
		require.NotContains(t, string(batch.Bytes), `"turn 1"`, "another project's turn was written")
		written, readErr := os.ReadFile(raw)
		if readErr == nil {
			require.NotContains(t, string(written), `"turn 1"`, "another project's turn was written")
		}
		require.Zero(t, loadFixtureState(t, statePath).SourceOffset, "a deferred batch moved the cursor")
	})

	t.Run("replay", func(t *testing.T) {
		restore(t)
		entries := append([]Entry(nil), entries...)
		w, err := NewRawWriter(filepath.Join(t.TempDir(), "raw.jsonl"), "")
		require.NoError(t, err)
		defer func() { _ = w.Close() }()
		replayed := state
		err = w.DecideEntriesFor(&replayed, "", entries, CheckTranscript(&replayed))
		require.ErrorIs(t, err, ErrCaptureDeferred, "a replay fenced against a replaced transcript placed its entries")
		e := entries[1]
		require.True(t, errors.Is(w.WriteEntry(&e), ErrCaptureDeferred), "a replay that could not be fenced wrote a turn")
	})
}

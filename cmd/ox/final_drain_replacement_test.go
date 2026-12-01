package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/stretchr/testify/require"
)

// replacingClaudeAdapter reads the transcript, then, on its first n reads,
// replaces it at the same path (a new file, as an editor's atomic save makes)
// holding what change makes of its bytes.
type replacingClaudeAdapter struct {
	testClaudeCodeAdapter
	n      int
	change func(data []byte) []byte
	reads  int
}

func (a *replacingClaudeAdapter) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	entries, next, err := a.testClaudeCodeAdapter.ReadFromOffset(path, offset)
	a.reads++
	if a.reads <= a.n {
		data, readErr := os.ReadFile(path)
		if readErr == nil {
			tmp := path + ".replacement"
			if os.WriteFile(tmp, a.change(data), 0o644) == nil {
				_ = os.Rename(tmp, path)
			}
		}
	}
	return entries, next, err
}

// finalDrainWithAReplacement records a Claude session whose final drain owes
// one turn, and runs the stop's final drain through adapter.
func finalDrainWithAReplacement(t *testing.T, adapter *replacingClaudeAdapter) (string, error) {
	t.Helper()
	repo, agentID, source := setupHandleAfterToolTest(t)
	state, err := session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	at := state.StartedAt.Add(time.Second)
	appendClaudeEntries(t, source, at,
		`{"type":"user","timestamp":"`+at.Format(time.RFC3339Nano)+`","message":{"role":"user","content":"the owed turn"}}`)
	adapters.Unregister("claude-code")
	adapters.Register(adapter)
	state, err = session.LoadRecordingStateForAgent(repo, agentID)
	require.NoError(t, err)
	raw := filepath.Join(state.SessionPath, "raw.jsonl")
	_, err = finalizeIncrementalSession(repo, state, raw, adapter, &agentSessionResult{})
	data, readErr := os.ReadFile(raw)
	require.NoError(t, readErr)
	return string(data), err
}

// A transcript replaced at the same path while the final drain read it, still
// owned and the same session, is not the file that attempt checked: the drain
// reads it again, against its own new baseline, and commits.
func TestFinalDrainReadsAgainAfterASameSessionReplacement(t *testing.T) {
	adapter := &replacingClaudeAdapter{n: 1, change: func(data []byte) []byte { return data }}
	raw, err := finalDrainWithAReplacement(t, adapter)
	require.NoError(t, err)
	require.Equal(t, 2, adapter.reads, "read again once")
	require.Contains(t, raw, "the owed turn")
}

// A replacement that fails the ownership check (a turn in another
// repository) is never read again as if it were the same session: the stop
// fails, and nothing from it is imported.
func TestFinalDrainFailsOnAReplacementFromAnotherRepository(t *testing.T) {
	foreign := t.TempDir()
	adapter := &replacingClaudeAdapter{n: 1, change: func(data []byte) []byte {
		lines := strings.SplitAfterN(string(data), "\n", 2)
		return []byte(lines[0] + strings.ReplaceAll(lines[1], `"cwd":"`, `"cwd":"`+foreign+`/x`))
	}}
	raw, err := finalDrainWithAReplacement(t, adapter)
	require.Error(t, err)
	require.False(t, errors.Is(err, session.ErrCaptureDeferred), "not a retry: %v", err)
	require.ErrorIs(t, err, claudesource.ErrUntrustedSource)
	require.Equal(t, 1, adapter.reads)
	require.NotContains(t, raw, "the owed turn")
}

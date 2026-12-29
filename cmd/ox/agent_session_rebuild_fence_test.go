package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/stretchr/testify/require"
)

// placedClaudeAdapter is the test Claude adapter, reporting where in the
// transcript each entry was written, as the real adapter does: the fence that
// keeps another project's turns out places entries by those positions.
type placedClaudeAdapter struct{ testClaudeCodeAdapter }

func (a *placedClaudeAdapter) Read(path string) ([]adapters.RawEntry, error) {
	entries, _, err := a.ReadFromOffset(path, 0)
	return entries, err
}

func (a *placedClaudeAdapter) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, offset, err
	}
	defer func() { _ = f.Close() }() // read-only
	if _, err := f.Seek(offset, 0); err != nil {
		return nil, offset, err
	}
	var entries []adapters.RawEntry
	reader := bufio.NewReader(f)
	at := offset
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			break // a record still being written is not complete
		}
		start, end := at, at+int64(len(line))
		at = end
		for _, e := range a.parseLine(line[:len(line)-1]) {
			e.Start, e.End = &start, end
			entries = append(entries, e)
		}
	}
	return entries, at, nil
}

// Failure prevented: a stop that rebuilds a recording from its transcript
// passes over another project's turns in raw.jsonl, but drew the published
// summary (its topic line and its counts) and the prompt count from every turn
// it read. The topic line is the first substantive prompt, so another
// project's request reached this repo's Ledger through summary.md and
// meta.json although its turn was never written.
func TestARebuiltRecordingsSummaryNeverDrawsOnAnotherProjectsTurns(t *testing.T) {
	projectRoot, agentID, source := setupHandleAfterToolTest(t)
	adapters.Unregister("claude-code")
	adapters.Register(&placedClaudeAdapter{})
	state, err := session.LoadRecordingStateForAgent(projectRoot, agentID)
	require.NoError(t, err)

	other := filepath.Join(t.TempDir(), "other-project")
	require.NoError(t, os.MkdirAll(filepath.Join(other, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(other, ".sageox", "config.json"), []byte(`{"config_version":"2"}`), 0o600))

	nativeHeader := `{"type":"session","sessionId":"session","cwd":` + quote(projectRoot) + `}` + "\n"
	at := state.StartedAt
	turn := func(kind, cwd, text string) string {
		at = at.Add(time.Second)
		content := fmt.Sprintf("%q", text)
		if kind == "assistant" { // the adapter reads an answer's text blocks
			content = fmt.Sprintf(`[{"type":"text","text":%q}]`, text)
		}
		return fmt.Sprintf(`{"type":%q,"sessionId":"session","cwd":%s,"timestamp":%q,"message":{"role":%q,"content":%s}}`+"\n",
			kind, quote(cwd), at.Format(time.RFC3339Nano), kind, content)
	}
	transcript := nativeHeader +
		turn("user", projectRoot, "/ox-session-start") +
		turn("user", other, "Synthetic request about the other project") +
		turn("assistant", other, "Synthetic reply in the other project") +
		turn("user", projectRoot, "Synthetic request back in the repo") +
		turn("assistant", projectRoot, "Synthetic reply in the repo")
	require.NoError(t, os.WriteFile(source, []byte(transcript), 0o644))
	state.StartOffset = int64(len(nativeHeader))

	result, err := processAgentSession(projectRoot, state)
	require.NoError(t, err)
	raw, err := os.ReadFile(result.RawPath)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "other project", "another project's turn was written")

	require.NotContains(t, result.Summary, "other project", "the summary's topic came from another project's turn")
	require.Contains(t, result.Summary, "Synthetic request back in the repo")
	require.Contains(t, result.Summary, "2 user messages, 1 assistant responses", "the summary counted another project's turns")
	require.Equal(t, 2, result.PromptsCaptured, "the prompt count took in another project's turn")
	require.Equal(t, 3, result.EntryCount, "the count published is the turns written")
}

// Failure prevented: live capture keeps, on the recording, the proof that it
// stood in the repo (StoodInRepo), so a transcript truncated since, now opening
// on the session's own turn in a folder outside the repo, keeps capturing. The
// stop's and recovery's recheck ignored it and held the whole recording back,
// publishing none of what capture had kept. A person's release still gets no
// such allowance.
func TestAStopRechecksATruncatedTranscriptWithTheRecordingsProof(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo, plain := filepath.Join(root, "repo"), filepath.Join(root, "scratch")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".sageox", "config.json"), []byte(`{"config_version":"2"}`), 0o600))
	require.NoError(t, os.MkdirAll(plain, 0o755))

	const id = "truncated-session"
	source := filepath.Join(root, id+".jsonl")
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	turn := func(cwd, text string) string {
		at = at.Add(time.Second)
		return fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%s,"timestamp":%q,"message":{"role":"user","content":%q}}`+"\n",
			id, quote(cwd), at.Format(time.RFC3339Nano), text)
	}
	// what is left after the truncation: the session's own turn outside the
	// repo, then one back in it
	require.NoError(t, os.WriteFile(source, []byte(turn(plain, "synthetic turn outside")+turn(repo, "synthetic turn back")), 0o600))

	for _, tc := range []struct {
		name        string
		stoodInRepo bool
		released    bool
		refused     bool
	}{
		{"a recording that stood in the repo", true, false, false},
		{"a recording with no such proof", false, false, true},
		{"a person's release, which never takes the proof", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &session.RecordingState{
				AdapterName:        "claude-code",
				SessionFile:        source,
				AgentSessionID:     id,
				StoodInRepo:        tc.stoodInRepo,
				ReleasedByCoworker: tc.released,
			}
			snapshot, err := claudesource.Snapshot(source)
			require.NoError(t, err)
			err = validateRecordedSource(state, repo, 0, snapshot)
			if tc.refused {
				require.ErrorIs(t, err, claudesource.ErrUntrustedSource)
				return
			}
			require.NoError(t, err, "the stop held back a recording live capture had kept")
		})
	}
}

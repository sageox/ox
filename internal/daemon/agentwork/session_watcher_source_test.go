package agentwork

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/claudesource"
	"github.com/sageox/ox/pkg/adapterruntime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateWatcherSource_CodexRepository(t *testing.T) {
	repo := t.TempDir()
	subdir := filepath.Join(repo, "services", "payments")
	require.NoError(t, os.MkdirAll(subdir, 0o755))
	foreign := t.TempDir()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	aw := &activeWatcher{adapterName: "codex", projectRoot: repo, sessionFile: path, nativeID: "thread"}
	for _, cwd := range []string{repo, subdir, foreign} {
		header := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":\"thread\",\"cwd\":%q}}\n", cwd)
		require.NoError(t, os.WriteFile(path, []byte(header), 0o600))
		for _, err := range []error{validateWatcherSource(aw, 0), validateWatcherSource(aw, int64(len(header))), func() error {
			_, err := validateWatcherSourceFrom(aw, claudesource.Recording{}, int64(len(header)), nil)
			return err
		}()} {
			if cwd != foreign {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, adapterruntime.ErrUnboundSource)
			}
		}
	}
}

func TestValidateWatcherSource_MissingCodexIsNotQuarantined(t *testing.T) {
	repo := t.TempDir()
	cache := t.TempDir()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	state := session.RecordingState{AgentID: "OxWatcher", AdapterName: "codex", WorkspacePath: repo,
		SessionPath: cache, SessionFile: path, EntryCount: 2}
	writeRecordingState(t, filepath.Join(cache, recordingMarker), state)
	aw := &activeWatcher{adapterName: "codex", projectRoot: repo, sessionFile: path, cachePath: cache}
	err := validateWatcherSource(aw, 0)
	require.ErrorIs(t, err, os.ErrNotExist)
	newTestWatcherManager(t).rejectWatcherSource(aw, err)
	kept, err := session.ReadRecordingStateFile(cache)
	require.NoError(t, err)
	require.False(t, kept.SourceRejected)
	require.True(t, sessionQuarantined(cache), "publication must remain blocked without source ownership evidence")
	header := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"cwd\":%q}}\n", repo)
	require.NoError(t, os.WriteFile(path, []byte(header), 0o600))
	require.NoError(t, validateWatcherSource(aw, 0))
	require.False(t, sessionQuarantined(cache), "a restored, verified source can resume publication")
}

// A turn outside the repo appended after the session began in it is the
// session's own (a cd elsewhere) and keeps being captured; a turn of another
// conversation appended to the file is still refused.
func TestValidateWatcherSource_RejectsAppendedForeignTurn(t *testing.T) {
	repo := t.TempDir()
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	first := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, repo)
	if err := os.WriteFile(path, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	aw := &activeWatcher{adapterName: "claude-code", projectRoot: repo, sessionFile: path}
	if err := validateWatcherSource(aw, 0); err != nil {
		t.Fatalf("initial source: %v", err)
	}
	outside := fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Dir(repo))
	if err := os.WriteFile(path, []byte(first+outside), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateWatcherSource(aw, 0); err != nil {
		t.Fatalf("a cd out of the repo after the session began in it stopped capture: %v", err)
	}
	foreign := fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", "another-conversation", repo)
	if err := os.WriteFile(path, []byte(first+foreign), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateWatcherSource(aw, 0); err == nil {
		t.Fatal("watcher accepted source after foreign turn")
	}
}

// Turns before the recording began were never imported, so a directory visited
// then must not condemn a watcher restarted from its persisted start offset.
func TestValidateWatcherSource_ChecksOnlyWhatTheRecordingCouldHaveCaptured(t *testing.T) {
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	before := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Dir(repo))
	recorded := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", id, repo)
	if err := os.WriteFile(path, []byte(before+recorded), 0o600); err != nil {
		t.Fatal(err)
	}
	aw := &activeWatcher{adapterName: "claude-code", projectRoot: repo, sessionFile: path}
	if err := validateWatcherSource(aw, 0); err == nil {
		t.Fatal("a recording that began at the top of the file owns every turn in it")
	}
	if err := validateWatcherSource(aw, int64(len(before))); err != nil {
		t.Fatalf("a directory visited before the recording began must not condemn it: %v", err)
	}
	outside := fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", id, filepath.Dir(repo))
	if err := os.WriteFile(path, []byte(before+outside+recorded), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateWatcherSource(aw, int64(len(before))); err == nil {
		t.Fatal("a recording whose first turn stood outside the repo must still be refused")
	}
	if err := os.WriteFile(path, []byte(before+recorded+outside), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateWatcherSource(aw, int64(len(before))); err != nil {
		t.Fatalf("a cd out of the repo after the recording began in it stopped capture: %v", err)
	}
}

type appendForeignDuringCatchUpAdapter struct {
	*testAdapter
	foreignTurn string
}

func (a *appendForeignDuringCatchUpAdapter) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	entries, consumed, err := a.testAdapter.ReadFromOffset(path, offset)
	if err != nil {
		return nil, offset, err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return nil, offset, err
	}
	_, writeErr := f.WriteString(a.foreignTurn)
	closeErr := f.Close()
	if writeErr != nil {
		return nil, offset, writeErr
	}
	return entries, consumed, closeErr
}

func TestClaudeWatcherPreservesCursorAcrossOwnershipChanges(t *testing.T) {
	for _, scenario := range []string{"foreign-on-restart", "safe-catch-up", "cd-out-of-repo-catch-up", "foreign-during-catch-up", "foreign-during-live-poll"} {
		t.Run(scenario, func(t *testing.T) {
			if scenario == "foreign-during-live-poll" && testing.Short() {
				t.Skip("short: live capture checks ownership on a polling interval")
			}
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			t.Setenv("OX_XDG_DISABLE", "")
			repo := t.TempDir()
			repo, err := filepath.EvalSymlinks(repo)
			require.NoError(t, err)
			const repoID = "repo_watcher_source"
			const endpoint = "https://test.sageox.ai"
			require.NoError(t, config.SaveProjectConfig(repo, &config.ProjectConfig{RepoID: repoID, Endpoint: endpoint}))
			cache := filepath.Join(paths.LedgerSessionCacheBase(repoID, endpoint), "sessions", scenario)
			require.NoError(t, os.MkdirAll(cache, 0o700))
			const nativeID = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
			first := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", nativeID, repo)
			second := fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", nativeID, repo)
			// a turn of another conversation: an ownership change. A cd out of the
			// repo is not one (cd-out-of-repo-catch-up).
			foreign := fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", "another-conversation", repo)
			outside := fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", nativeID, filepath.Dir(repo))
			mgr := newTestWatcherManager(t)
			source := filepath.Join(mgr.homeDir(), ".claude", "projects", "owned", nativeID+".jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
			data := first
			switch scenario {
			case "foreign-on-restart":
				data += foreign
			case "safe-catch-up", "foreign-during-catch-up":
				data += second
			case "cd-out-of-repo-catch-up":
				data += outside
			}
			require.NoError(t, os.WriteFile(source, []byte(data), 0o600))
			state := session.RecordingState{
				AgentID: "OxWatcher", WorkspacePath: repo, SessionPath: cache,
				AdapterName: "claude-code", SessionFile: source, WatchMode: "tail",
				SourceOffset: int64(len(first)), ParentPID: os.Getpid(),
			}
			writeRecordingState(t, filepath.Join(cache, recordingMarker), state)
			var adapter adapters.Adapter = &testAdapter{name: "claude-code"}
			if scenario == "foreign-during-catch-up" {
				adapter = &appendForeignDuringCatchUpAdapter{testAdapter: &testAdapter{name: "claude-code"}, foreignTurn: foreign}
			}
			adapters.Register(adapter)
			t.Cleanup(func() {
				mgr.StopAll()
				adapters.Unregister("claude-code")
			})
			raw := filepath.Join(cache, "raw.jsonl")
			require.NoError(t, mgr.StartWatch(scenario, source, "claude-code", filepath.Dir(cache), cache))
			if scenario == "safe-catch-up" || scenario == "cd-out-of-repo-catch-up" {
				require.Eventually(t, func() bool {
					updated, err := session.LoadRecordingStateForAgent(repo, state.AgentID)
					return err == nil && updated != nil && updated.SourceOffset == int64(len(data))
				}, 10*time.Second, 10*time.Millisecond)
				mgr.StopAll()
				assert.Equal(t, 1, countRawJSONLEntries(t, raw), "catch-up must only import the uncaptured turn")
				return
			}
			if scenario == "foreign-during-live-poll" {
				require.Eventually(t, func() bool { _, err := os.Stat(raw); return err == nil }, 10*time.Second, 10*time.Millisecond)
				f, err := os.OpenFile(source, os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, err)
				_, err = f.WriteString(foreign)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}
			require.Eventually(t, func() bool {
				held, err := session.LoadQuarantinedRecordingsForAgent(repo, state.AgentID)
				return err == nil && len(held) == 1
			}, 5*time.Second, 10*time.Millisecond)
			mgr.StopAll()
			held, err := session.LoadQuarantinedRecordingsForAgent(repo, state.AgentID)
			require.NoError(t, err)
			require.Len(t, held, 1)
			updated := held[0]
			assert.Equal(t, int64(len(first)), updated.SourceOffset, "foreign turns must not advance the cursor")
			if contents, err := os.ReadFile(raw); err == nil {
				assert.Empty(t, contents, "foreign turns must not reach the raw capture")
			} else {
				assert.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

// readHookAdapter lets a test order its writes against the watcher's reads.
// beforeCatchUp runs ahead of the first incremental read, the catch-up, and
// caughtUp closes once that read returns. turnReads counts the reads that
// returned entries.
type readHookAdapter struct {
	testAdapter
	beforeCatchUp func()
	caughtUp      chan struct{}
	turnReads     atomic.Int32
	once          sync.Once
}

func (a *readHookAdapter) ReadFromOffset(path string, offset int64) ([]adapters.RawEntry, int64, error) {
	first := false
	a.once.Do(func() {
		first = true
		if a.beforeCatchUp != nil {
			a.beforeCatchUp()
		}
	})
	entries, next, err := a.testAdapter.ReadFromOffset(path, offset)
	if len(entries) > 0 {
		a.turnReads.Add(1)
	}
	if first {
		close(a.caughtUp)
	}
	return entries, next, err
}

// A source that cannot be checked yet is not a source that crossed repositories.
// The watcher must keep its cursor and look again, not end capture until the
// daemon's slow restart pass, whether the uncheckable turn reaches its catch-up
// read at start or a later poll.
func TestClaudeWatcherKeepsPollingAfterRetryableValidationError(t *testing.T) {
	if testing.Short() {
		t.Skip("short: live capture checks ownership on a polling interval")
	}
	for _, tc := range []struct {
		name          string
		duringCatchUp bool
	}{
		{"turn read by the catch-up", true},
		{"turn read by a poll", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			t.Setenv("OX_XDG_DISABLE", "")
			repo, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			const repoID = "repo_watcher_retry"
			const endpoint = "https://test.sageox.ai"
			require.NoError(t, config.SaveProjectConfig(repo, &config.ProjectConfig{RepoID: repoID, Endpoint: endpoint}))
			cache := filepath.Join(paths.LedgerSessionCacheBase(repoID, endpoint), "sessions", "retryable")
			require.NoError(t, os.MkdirAll(cache, 0o700))

			const nativeID = "77b16b24-5b7d-4598-aacf-4c9afeb4b5ca"
			first := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q}\n", nativeID, repo)
			// a path component that is a regular file cannot be resolved, which is
			// neither inside nor outside the repo: the turn is uncheckable for now
			blocker := filepath.Join(repo, "node")
			require.NoError(t, os.WriteFile(blocker, []byte("not a directory yet"), 0o600))
			second := fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"cwd\":%q}\n", nativeID, filepath.Join(blocker, "pkg"))
			mgr := newTestWatcherManager(t)
			source := filepath.Join(mgr.homeDir(), ".claude", "projects", "owned", nativeID+".jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
			require.NoError(t, os.WriteFile(source, []byte(first), 0o600))
			state := session.RecordingState{
				AgentID: "OxWatcherRetry", WorkspacePath: repo, SessionPath: cache,
				AdapterName: "claude-code", SessionFile: source, WatchMode: "tail",
				SourceOffset: int64(len(first)), ParentPID: os.Getpid(),
			}
			writeRecordingState(t, filepath.Join(cache, recordingMarker), state)
			appendSecond := func() error {
				f, err := os.OpenFile(source, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					return err
				}
				_, err = f.WriteString(second)
				return errors.Join(err, f.Close())
			}
			var appendErr error
			adapter := &readHookAdapter{testAdapter: testAdapter{name: "claude-code"}, caughtUp: make(chan struct{})}
			if tc.duringCatchUp {
				adapter.beforeCatchUp = func() { appendErr = appendSecond() }
			}
			adapters.Register(adapter)
			t.Cleanup(func() {
				mgr.StopAll()
				adapters.Unregister("claude-code")
			})
			raw := filepath.Join(cache, "raw.jsonl")
			require.NoError(t, mgr.StartWatch("retryable", source, "claude-code", filepath.Dir(cache), cache))
			select {
			case <-adapter.caughtUp:
			case <-time.After(10 * time.Second):
				t.Fatal("the watcher never made its catch-up read")
			}
			require.NoError(t, appendErr)
			if !tc.duringCatchUp {
				require.NoError(t, appendSecond())
			}
			// A second read of the turn proves the first was checked and deferred,
			// and that the watcher kept polling with its cursor in place.
			require.Eventually(t, func() bool { return adapter.turnReads.Load() >= 2 },
				10*pollInterval, 10*time.Millisecond, "the watcher must read the uncheckable turn again")
			deferred, err := session.LoadRecordingStateForAgent(repo, state.AgentID)
			require.NoError(t, err)
			require.NotNil(t, deferred)
			assert.False(t, deferred.SourceRejected, "an uncheckable turn is not proof of a foreign one")
			assert.Equal(t, int64(len(first)), deferred.SourceOffset, "the cursor must wait at the uncheckable turn")

			// the directory becomes checkable; the same watcher must pick the turn up
			require.NoError(t, os.Remove(blocker))
			require.NoError(t, os.MkdirAll(blocker, 0o755))
			// The property is that capture resumes at all, not how fast, so the
			// window is generous while the poll stays tight.
			require.Eventually(t, func() bool {
				updated, err := session.LoadRecordingStateForAgent(repo, state.AgentID)
				return err == nil && updated != nil && updated.SourceOffset == int64(len(first)+len(second))
			}, 10*pollInterval+5*time.Second, 50*time.Millisecond, "capture must resume once the turn can be checked")
			mgr.StopAll()
			assert.Equal(t, 1, countRawJSONLEntries(t, raw))
		})
	}
}

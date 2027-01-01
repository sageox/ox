package agentwork

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// daemonWedge is a daemon with one finished, unpublished session in its cache,
// a real Ledger clone and remote, and an LFS twin.
type daemonWedge struct {
	bare, ledger, name, cacheDir string
	handler                      *SessionFinalizeHandler
	manager                      *Manager
	store                        *localFinalizeLFS
	now                          time.Time
	llmRuns                      int
	log                          bytes.Buffer
}

const daemonWedgeOther = "2026-01-15T09-00-testuser-OxOTHER"

func newDaemonWedge(t *testing.T) *daemonWedge {
	t.Helper()
	if testing.Short() {
		t.Skip("short: real git operations")
	}
	w := &daemonWedge{name: "2026-01-15T10-00-testuser-OxMATRIX", now: time.Now()}
	w.bare, w.ledger = setupBareAndCloneLedger(t)
	w.cacheDir = writeProductionShapedSession(t, w.ledger, w.name)
	w.handler = newGitBackedHandler()
	w.handler.logger = slog.New(slog.NewTextHandler(&w.log, nil))
	w.store = enableParallelLocalFinalizeLFS(t, w.handler, w.ledger)
	runner := NewMockRunner(true)
	runner.RunFunc = func(context.Context, RunRequest) (*RunResult, error) {
		w.llmRuns++
		return &RunResult{Output: `{"title":"Wedge recovery","summary":"Recovered the session after the Ledger was blocked.","key_actions":["Recovered it"],"outcome":"success","quality_category":"share","quality_score":0.9}`}, nil
	}
	w.manager = NewManager(runner, w.handler.logger, func() *config.AgentWorkerConfig { return enabledConfigWith(1, 1000) }, make(chan struct{}, 1), w.ledger, "")
	w.manager.now = func() time.Time { return w.now }
	w.manager.RegisterHandler(w.handler)
	return w
}

// cycle is one anti-entropy pass: detect, leave out parked and paused work, run
// the rest. It returns how many items ran.
func (w *daemonWedge) cycle(t *testing.T) int {
	t.Helper()
	items, err := w.handler.Detect(w.ledger)
	require.NoError(t, err)
	ran := 0
	for i, item := range items {
		if w.manager.isSuppressed(item, w.now) {
			continue
		}
		item.ID = "cycle-" + string(rune('a'+i))
		w.manager.executeItem(t.Context(), item)
		ran++
	}
	return ran
}

func (w *daemonWedge) failures() int {
	w.manager.mu.Lock()
	defer w.manager.mu.Unlock()
	return w.manager.stats.Failures
}

func (w *daemonWedge) remoteFile(t *testing.T, name string) string {
	t.Helper()
	return gitOutput(t, w.bare, "show", "HEAD:sessions/"+w.name+"/"+name)
}

func (w *daemonWedge) remoteMeta(t *testing.T) *lfs.SessionMeta {
	t.Helper()
	var meta lfs.SessionMeta
	require.NoError(t, json.Unmarshal([]byte(w.remoteFile(t, "meta.json")), &meta))
	return &meta
}

func (w *daemonWedge) assertPublished(t *testing.T, raw string) {
	t.Helper()
	oid, _, err := lfs.ParsePointer(w.remoteFile(t, "raw.jsonl") + "\n")
	require.NoError(t, err, "the remote transcript must be an LFS pointer")
	bare := strings.TrimPrefix(oid, "sha256:")
	assert.Equal(t, lfs.ComputeOID([]byte(raw)), bare)
	stored, ok := w.store.blobs.Load(bare)
	require.True(t, ok, "the bytes behind the pointer must be in the LFS store")
	assert.Equal(t, raw, string(stored.([]byte)))
	assert.False(t, w.remoteMeta(t).IsDraft())
	assert.Zero(t, w.cycle(t), "a published session must not be picked up again")
	assert.NoFileExists(t, filepath.Join(w.cacheDir, "raw.jsonl"), "the cache is released after publication")
}

func (w *daemonWedge) write(t *testing.T, rel, content string) {
	t.Helper()
	path := filepath.Join(w.ledger, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

// TestDaemonFinalize_WedgeMatrix runs the daemon's own anti-entropy passes over
// every broken state a Ledger is found in.
//
// Failure prevented: a session that stops being retried, disappears from the
// cache, or is published damaged, because something else broke its Ledger.
// While a state lasts, several passes run (past every park and pause); once it
// clears, the daemon must publish with no one's help.
func TestDaemonFinalize_WedgeMatrix(t *testing.T) {
	t.Parallel()
	indexLock := func(w *daemonWedge) string { return filepath.Join(w.ledger, ".git", "index.lock") }
	for _, tc := range []struct {
		name   string
		broken func(t *testing.T, w *daemonWedge)
		heal   func(t *testing.T, w *daemonWedge) // nil: must publish on the first pass
		check  func(t *testing.T, w *daemonWedge)
	}{
		{
			name: "another session's un-uploaded content is staged",
			broken: func(t *testing.T, w *daemonWedge) {
				w.write(t, "sessions/"+daemonWedgeOther+"/session.md", "plain content, never uploaded\n")
				runGitCmd(t, w.ledger, "add", "--sparse", "sessions")
			},
			check: func(t *testing.T, w *daemonWedge) {
				assert.NotContains(t, gitOutput(t, w.bare, "ls-tree", "-r", "--name-only", "HEAD"), daemonWedgeOther)
			},
		},
		{
			name: "a stale transcript was set aside beside the cached one",
			broken: func(t *testing.T, w *daemonWedge) {
				stale := session.StaleRawName("raw.jsonl", strings.Repeat("a", 64))
				require.NoError(t, os.WriteFile(filepath.Join(w.cacheDir, stale), []byte("removed by a redaction\n"), 0o600))
			},
			check: func(t *testing.T, w *daemonWedge) {
				assert.NotContains(t, gitOutput(t, w.bare, "ls-tree", "-r", "--name-only", "HEAD"), ".stale-",
					"what a redaction removed must not be published")
				assert.FileExists(t, filepath.Join(w.cacheDir, session.StaleRawName("raw.jsonl", strings.Repeat("a", 64))),
					"the set-aside copy is the only one left and must stay on this machine")
			},
		},
		{
			name: "a crashed git left index.lock behind",
			broken: func(t *testing.T, w *daemonWedge) {
				require.NoError(t, os.WriteFile(indexLock(w), nil, 0o644))
				old := time.Now().Add(-2 * gitutil.AbandonedLockAge)
				require.NoError(t, os.Chtimes(indexLock(w), old, old))
			},
		},
		{
			name: "a live git holds index.lock",
			broken: func(t *testing.T, w *daemonWedge) {
				require.NoError(t, os.WriteFile(indexLock(w), nil, 0o644))
			},
			heal: func(t *testing.T, w *daemonWedge) { require.NoError(t, os.Remove(indexLock(w))) },
		},
		{
			name: "the index holds unmerged entries",
			broken: func(t *testing.T, w *daemonWedge) {
				injectUnmergedEntry(t, w.ledger, "sessions/"+daemonWedgeOther+"/meta.json")
			},
			heal: func(t *testing.T, w *daemonWedge) {
				runGitCmd(t, w.ledger, "rm", "-q", "--cached", "sessions/"+daemonWedgeOther+"/meta.json")
			},
		},
		{
			name: "a rebase is in progress",
			broken: func(t *testing.T, w *daemonWedge) {
				require.NoError(t, os.Mkdir(filepath.Join(w.ledger, ".git", "rebase-merge"), 0o755))
			},
			heal: func(t *testing.T, w *daemonWedge) {
				require.NoError(t, os.Remove(filepath.Join(w.ledger, ".git", "rebase-merge")))
			},
		},
		{
			name:   "the LFS batch API is down",
			broken: func(_ *testing.T, w *daemonWedge) { w.store.batchUnavailable.Store(true) },
			heal:   func(_ *testing.T, w *daemonWedge) { w.store.batchUnavailable.Store(false) },
		},
		{
			name:   "the LFS store rejects the blobs",
			broken: func(_ *testing.T, w *daemonWedge) { w.store.blobUnavailable.Store(true) },
			heal:   func(_ *testing.T, w *daemonWedge) { w.store.blobUnavailable.Store(false) },
		},
		{
			name: "the remote host does not resolve",
			broken: func(t *testing.T, w *daemonWedge) {
				runGitCmd(t, w.ledger, "remote", "set-url", "--push", "origin", "http://ledger.invalid/ledger.git")
			},
			heal: func(t *testing.T, w *daemonWedge) {
				runGitCmd(t, w.ledger, "remote", "set-url", "--push", "origin", "file://"+w.bare)
			},
		},
		{
			name: "a stop was killed after git add",
			broken: func(t *testing.T, w *daemonWedge) {
				w.write(t, "sessions/"+w.name+"/raw.jsonl", lfs.FormatPointer("sha256:"+lfs.ComputeOID([]byte(testRawContent)), int64(len(testRawContent))))
				runGitCmd(t, w.ledger, "add", "--sparse", "sessions")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newDaemonWedge(t)
			tc.broken(t, w)
			if tc.heal != nil {
				head := gitOutput(t, w.bare, "rev-parse", "HEAD")
				ran := 0
				for range 5 {
					ran += w.cycle(t)
					w.now = w.now.Add(48 * time.Hour)
				}
				assert.Equal(t, 5, ran, "the session must still be tried after every park and pause")
				assert.Equal(t, 5, w.failures(), "every failed pass must be counted as a failure")
				assert.Equal(t, head, gitOutput(t, w.bare, "rev-parse", "HEAD"))
				cached, err := os.ReadFile(filepath.Join(w.cacheDir, "raw.jsonl"))
				require.NoError(t, err, "the recording must stay in the cache")
				assert.Equal(t, testRawContent, string(cached))
				tc.heal(t, w)
			}

			require.Equal(t, 1, w.cycle(t))

			w.assertPublished(t, testRawContent)
			assert.Zero(t, w.llmRuns, "an upload retry must not pay for another summary")
			if tc.check != nil {
				tc.check(t, w)
			}
		})
	}
}

const (
	unredactedRaw = `{"type":"header","metadata":{"session_id":"ses_019d0000-0000-7000-8000-000000000042","agent_id":"OxTEST","agent_type":"claude-code","username":"testuser"}}
{"type":"user","content":"my old address is 1 Example Street, please remove it","seq":1}
{"type":"assistant","content":"The address is gone from the form and from its saved draft.","seq":2}
{"type":"user","content":"Now check that the receipt page does not show it either, and add a test.","seq":3}
{"type":"assistant","content":"The receipt page reads the form, so it is gone there too. I added a test for both pages.","seq":4}
{"type":"user","content":"Good. Please run the whole suite once more before we call this finished.","seq":5}
{"type":"assistant","content":"The whole suite passes, including the two new tests.","seq":6}
{"type":"footer","entry_count":6}
`
	publishedSessionID = "ses_019d0000-0000-7000-8000-000000000042"
)

// publishRedacted puts a redacted version of the cached recording in the Ledger,
// as a stop whose secret gate rewrote the transcript leaves it.
func (w *daemonWedge) publishRedacted(t *testing.T, redacted string) {
	t.Helper()
	ref := lfs.NewFileRef([]byte(redacted))
	w.store.blobs.Store(ref.BareOID(), []byte(redacted))
	meta := lfs.NewSessionMeta(w.name, "testuser", "OxTEST", "claude-code", time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)).
		SessionID(publishedSessionID).WithFiles(map[string]lfs.FileRef{"raw.jsonl": ref}).Build()
	meta.Redactions = []lfs.RedactionPass{{PassID: "019d0000-0000-7000-8000-000000000001", AppliedBy: "test", CatalogVersion: "test", CatalogHash: "test"}}
	dir := filepath.Join(w.ledger, "sessions", w.name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, lfs.WriteSessionMetaOnly(dir, meta))
	w.write(t, "sessions/"+w.name+"/raw.jsonl", lfs.FormatPointer(ref.OID, ref.Size))
	runGitCmd(t, w.ledger, "add", "--sparse", "sessions")
	runGitCmd(t, w.ledger, "commit", "--no-verify", "-m", "session: "+w.name)
	runGitCmd(t, w.ledger, "push")
}

// Failure prevented: finalize publishing the cache's transcript as captured over
// the redacted one the Ledger holds. Where the secret guard knows the pattern
// it refuses instead, and the session never gets its summary.
func TestDaemonFinalize_KeepsPublishedRedaction(t *testing.T) {
	t.Parallel()
	redacted := strings.Replace(unredactedRaw, "1 Example Street", "[REDACTED]", 1)
	for _, tc := range []struct {
		name       string
		uploadOnly bool
	}{{"upload retry", true}, {"missing summary", false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newDaemonWedge(t)
			require.NoError(t, os.WriteFile(filepath.Join(w.cacheDir, "raw.jsonl"), []byte(unredactedRaw), 0o600))
			if !tc.uploadOnly {
				for _, name := range requiredArtifacts {
					require.NoError(t, os.Remove(filepath.Join(w.cacheDir, name)))
				}
				require.NoError(t, session.WriteNeedsSummaryMarker(w.cacheDir, filepath.Join(w.cacheDir, "raw.jsonl"), filepath.Join(w.ledger, "sessions", w.name)))
			}
			w.publishRedacted(t, redacted)

			// offline first: nothing may be published or replaced on a guess
			w.store.batchUnavailable.Store(true)
			head := gitOutput(t, w.bare, "rev-parse", "HEAD")
			w.cycle(t)
			assert.Equal(t, 1, w.failures())
			assert.Equal(t, head, gitOutput(t, w.bare, "rev-parse", "HEAD"))
			cached, err := os.ReadFile(filepath.Join(w.cacheDir, "raw.jsonl"))
			require.NoError(t, err)
			require.Equal(t, unredactedRaw, string(cached))
			w.store.batchUnavailable.Store(false)

			w.cycle(t)

			_, leaked := w.store.blobs.Load(lfs.ComputeOID([]byte(unredactedRaw)))
			assert.False(t, leaked, "the unredacted transcript must never be uploaded")
			w.assertPublished(t, redacted)
			assert.Contains(t, gitOutput(t, w.bare, "ls-tree", "-r", "--name-only", "HEAD"), "sessions/"+w.name+"/summary.json")
			aside, err := os.ReadFile(filepath.Join(w.cacheDir, session.StaleRawName("raw.jsonl", lfs.ComputeOID([]byte(unredactedRaw)))))
			require.NoError(t, err, "the recording as captured must be kept on this machine")
			assert.Equal(t, unredactedRaw, string(aside))
		})
	}
}

// Failure prevented: replacing a cached transcript that has turns the published
// one lacks, which would drop them from every copy the team can read.
func TestUsePublishedTranscript_KeepsLongerCache(t *testing.T) {
	t.Parallel()
	w := newDaemonWedge(t)
	longer := unredactedRaw + `{"type":"user","content":"one more turn","seq":3}` + "\n"
	rawPath := filepath.Join(w.cacheDir, "raw.jsonl")
	require.NoError(t, os.WriteFile(rawPath, []byte(longer), 0o600))
	w.publishRedacted(t, unredactedRaw)

	require.NoError(t, w.handler.usePublishedTranscript(&SessionFinalizePayload{SessionDir: w.cacheDir, RawPath: rawPath, LedgerPath: w.ledger}))

	got, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	assert.Equal(t, longer, string(got))
}

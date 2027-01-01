package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wedgeEnv is one session about to stop into a real Ledger clone with a real
// bare remote. Only the LFS transfer is replaced, by an in-memory store.
type wedgeEnv struct {
	sessionUploadFixture
	bare  string
	store *wedgeLFSStore
	// atCommit runs once, after the blobs are uploaded and the metadata and
	// pointers are written, just before the real commit and push.
	atCommit func()
	// afterCommit runs once, after the real commit and push returned.
	afterCommit func()
}

type wedgeLFSStore struct {
	mu    sync.Mutex
	blobs map[string][]byte
	fail  error
}

func (s *wedgeLFSStore) upload(_, sessionDir string) (map[string]lfs.FileRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return nil, s.fail
	}
	refs := map[string]lfs.FileRef{}
	for _, name := range lfs.ContentFiles {
		path := filepath.Join(sessionDir, name)
		if lfs.IsPointerFile(path) {
			ref, err := lfs.ReadPointerFile(path)
			if err != nil {
				return nil, err
			}
			refs[name] = ref
			continue
		}
		content, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		ref := lfs.NewFileRef(content)
		s.blobs[ref.BareOID()] = content
		refs[name] = ref
	}
	return refs, nil
}

func newWedgeEnv(t *testing.T) *wedgeEnv {
	t.Helper()
	bare, ledger := createBareAndClone(t)
	e := &wedgeEnv{
		sessionUploadFixture: newSessionUploadFixture(t),
		bare:                 bare,
		store:                &wedgeLFSStore{blobs: map[string][]byte{}},
	}
	e.ledgerPath = ledger
	isolatePushEnv(t, ledger)
	return e
}

func (e *wedgeEnv) effects() sessionUploadEffects {
	var calls []string
	effects := scriptedSessionUploadEffects(&calls, nil, "")
	effects.uploadLFS = e.store.upload
	commit := func(run func() error) error {
		if hook := e.atCommit; hook != nil {
			e.atCommit = nil
			hook()
		}
		err := run()
		if hook := e.afterCommit; hook != nil {
			e.afterCommit = nil
			hook()
		}
		return err
	}
	effects.commitInitial = func(ledger, name string) error {
		return commit(func() error { return commitAndPushLedger(ledger, name) })
	}
	effects.commitRetry = func(ledger, name string, summary bool) error {
		return commit(func() error { return commitAndPushLedgerWithExtras(ledger, name, summary) })
	}
	return effects
}

func (e *wedgeEnv) stop() error {
	return uploadSessionToLedgerWithEffects(e.projectRoot, e.result, e.state, e.ledgerPath, e.sessionName, e.effects())
}

// doctorCycle is one `ox doctor` upload retry: the production scan, the
// production retry, and the production cache prune.
func (e *wedgeEnv) doctorCycle(t *testing.T) (pending int, errs []error) {
	t.Helper()
	orphans, err := findOrphanedSessionsInDir(filepath.Dir(e.state.SessionPath), e.ledgerPath)
	require.NoError(t, err)
	for _, orphan := range orphans {
		if err := retrySessionUploadWithEffects(e.projectRoot, e.ledgerPath, orphan, e.effects()); err != nil {
			errs = append(errs, err)
			continue
		}
		pruneRetriedSessionCache(orphan.CachePath, filepath.Join(e.ledgerPath, "sessions", orphan.SessionName))
	}
	return len(orphans), errs
}

func (e *wedgeEnv) sessionPath(name string) string {
	return filepath.Join(e.ledgerPath, "sessions", e.sessionName, name)
}

// assertOwed: nothing is lost and the upload is still going to be retried.
func (e *wedgeEnv) assertOwed(t *testing.T) {
	t.Helper()
	got, err := os.ReadFile(e.result.RawPath)
	require.NoError(t, err, "the recording must stay in the cache")
	assert.Equal(t, e.rawContent, got)
	orphans, err := findOrphanedSessionsInDir(filepath.Dir(e.state.SessionPath), e.ledgerPath)
	require.NoError(t, err)
	require.Len(t, orphans, 1, "doctor must still see the upload as owed")
	assert.Equal(t, e.state.SessionID, session.PendingUploadID(e.state.SessionPath))
}

// assertPublished: the remote names this session, its transcript is a pointer,
// and the bytes behind the pointer are in the LFS store.
func (e *wedgeEnv) assertPublished(t *testing.T) {
	t.Helper()
	meta := remoteMeta(t, e.bare, e.sessionName)
	assert.Equal(t, e.state.SessionID, meta.SessionID)
	assert.False(t, meta.IsDraft(), "the remote must hold the finished session, not its draft")
	raw := runGit(t, e.bare, "show", "HEAD:sessions/"+e.sessionName+"/raw.jsonl")
	oid, size, err := lfs.ParsePointer(raw + "\n")
	require.NoError(t, err, "the remote transcript must be an LFS pointer")
	assert.Equal(t, int64(len(e.rawContent)), size)
	assert.Equal(t, e.rawContent, e.store.blobs[strings.TrimPrefix(oid, "sha256:")])
}

func (e *wedgeEnv) remoteFiles(t *testing.T) []string {
	t.Helper()
	return strings.Split(runGit(t, e.bare, "ls-tree", "-r", "--name-only", "HEAD"), "\n")
}

const wedgeOtherSession = "2026-09-01T02-00-testuser-OxOther"

// stageOther leaves name of a different session staged, as an interrupted
// stop, pull or hydrate does.
func (e *wedgeEnv) stageOther(t *testing.T, name, content string) string {
	t.Helper()
	rel := "sessions/" + wedgeOtherSession + "/" + name
	path := filepath.Join(e.ledgerPath, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	runGit(t, e.ledgerPath, "add", "--sparse", rel)
	return rel
}

func (e *wedgeEnv) writeDraftMeta(t *testing.T) {
	t.Helper()
	draft := lfs.NewSessionMeta(e.sessionName, "testuser", e.state.AgentID, e.state.AdapterName, e.state.StartedAt).
		SessionID(e.state.SessionID).Build()
	draft.Draft = true
	require.NoError(t, lfs.WriteSessionMetaOnly(filepath.Dir(e.sessionPath("meta.json")), draft))
}

func (e *wedgeEnv) pushURL(t *testing.T, url string) {
	t.Helper()
	runGit(t, e.ledgerPath, "remote", "set-url", "origin", url)
}

// TestSessionUpload_WedgeMatrix stops a session into every broken state a
// Ledger clone is found in, then runs doctor's retry as `ox doctor` does.
//
// Failure prevented: a session that neither reaches the remote nor stays owed.
// heal stands for what clears the state outside ox (the network returns, the
// user resolves a conflict); a row without heal must recover by itself.
func TestSessionUpload_WedgeMatrix(t *testing.T) {
	failWith := func(status int) func(t *testing.T, e *wedgeEnv) {
		return func(t *testing.T, e *wedgeEnv) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if status == http.StatusUnauthorized {
					w.Header().Set("WWW-Authenticate", `Basic realm="ledger"`)
				}
				http.Error(w, http.StatusText(status), status)
			}))
			t.Cleanup(server.Close)
			t.Setenv("GIT_TERMINAL_PROMPT", "0")
			t.Setenv("GIT_ASKPASS", "true")
			e.pushURL(t, strings.Replace(server.URL, "http://", "http://u:p@", 1)+"/ledger.git")
		}
	}
	reconnect := func(t *testing.T, e *wedgeEnv) { e.pushURL(t, e.bare) }

	for _, tc := range []struct {
		name string
		// broken arranges the state before the stop.
		broken func(t *testing.T, e *wedgeEnv)
		heal   func(t *testing.T, e *wedgeEnv)
		// wantErr is the visible reason the stop failed; empty means the stop
		// itself must succeed.
		wantErr string
		check   func(t *testing.T, e *wedgeEnv)
	}{
		{
			name: "another session's un-uploaded content is staged",
			broken: func(t *testing.T, e *wedgeEnv) {
				e.stageOther(t, "raw.jsonl", `{"type":"user","content":"not uploaded"}`+"\n")
			},
			check: func(t *testing.T, e *wedgeEnv) {
				rel := "sessions/" + wedgeOtherSession + "/raw.jsonl"
				assert.NotContains(t, e.remoteFiles(t), rel, "plain content must never be published")
				assert.Equal(t, rel, runGit(t, e.ledgerPath, "diff", "--cached", "--name-only"), "the other session must stay staged for its own repair")
			},
		},
		{
			name: "another session's set-aside stale transcript is staged",
			broken: func(t *testing.T, e *wedgeEnv) {
				e.stageOther(t, "raw.jsonl.stale-0123456789ab", `{"type":"user","content":"removed by a redaction"}`+"\n")
			},
			check: func(t *testing.T, e *wedgeEnv) {
				assert.NotContains(t, e.remoteFiles(t), "sessions/"+wedgeOtherSession+"/raw.jsonl.stale-0123456789ab",
					"a stale copy still holds what a redaction removed")
			},
		},
		{
			name: "a concurrent rebase removes meta.json before the commit",
			broken: func(t *testing.T, e *wedgeEnv) {
				e.atCommit = func() { require.NoError(t, os.Remove(e.sessionPath("meta.json"))) }
			},
		},
		{
			name: "a concurrent rebase removes the session folder before the commit",
			broken: func(t *testing.T, e *wedgeEnv) {
				e.atCommit = func() { require.NoError(t, os.RemoveAll(filepath.Dir(e.sessionPath("meta.json")))) }
			},
		},
		{
			name: "a concurrent rebase restores the draft before the commit",
			broken: func(t *testing.T, e *wedgeEnv) {
				e.atCommit = func() { e.writeDraftMeta(t) }
			},
		},
		{
			name: "a crashed git left index.lock behind",
			broken: func(t *testing.T, e *wedgeEnv) {
				e.abandonIndexLock(t)
			},
		},
		{
			name: "a live git holds index.lock",
			broken: func(t *testing.T, e *wedgeEnv) {
				require.NoError(t, os.WriteFile(filepath.Join(e.ledgerPath, ".git", "index.lock"), nil, 0o644))
			},
			heal: func(t *testing.T, e *wedgeEnv) {
				require.NoError(t, os.Remove(filepath.Join(e.ledgerPath, ".git", "index.lock")))
			},
			wantErr: "index.lock",
		},
		{
			name: "an autostash left unmerged entries",
			broken: func(t *testing.T, e *wedgeEnv) {
				e.conflictedStashPop(t)
			},
			heal: func(t *testing.T, e *wedgeEnv) {
				runGit(t, e.ledgerPath, "checkout", "--ours", "--", "shared.txt")
				runGit(t, e.ledgerPath, "add", "shared.txt")
			},
			wantErr: "unresolved",
		},
		{
			name: "a rebase is in progress",
			broken: func(t *testing.T, e *wedgeEnv) {
				require.NoError(t, os.MkdirAll(filepath.Join(e.ledgerPath, ".git", "rebase-merge"), 0o755))
			},
			heal: func(t *testing.T, e *wedgeEnv) {
				require.NoError(t, os.RemoveAll(filepath.Join(e.ledgerPath, ".git", "rebase-merge")))
			},
			wantErr: "rebase",
		},
		{
			name:    "the remote answers 401",
			broken:  failWith(http.StatusUnauthorized),
			heal:    reconnect,
			wantErr: "push",
		},
		{
			name:    "the remote answers 403",
			broken:  failWith(http.StatusForbidden),
			heal:    reconnect,
			wantErr: "push",
		},
		{
			name: "the remote host does not resolve",
			broken: func(t *testing.T, e *wedgeEnv) {
				e.pushURL(t, "http://ledger.invalid/ledger.git")
			},
			heal:    reconnect,
			wantErr: "push",
		},
		{
			name: "the LFS batch call fails",
			broken: func(t *testing.T, e *wedgeEnv) {
				e.store.fail = errBatchUnavailable
			},
			heal:    func(t *testing.T, e *wedgeEnv) { e.store.fail = nil },
			wantErr: "LFS upload",
		},
		{
			name: "a teammate pushes between every attempt",
			broken: func(t *testing.T, e *wedgeEnv) {
				other := cloneBare(t, e.bare)
				e.atCommit = func() {
					for _, name := range []string{"a.txt", "b.txt"} {
						require.NoError(t, os.WriteFile(filepath.Join(other, name), []byte(name), 0o644))
						runGit(t, other, "add", name)
						runGit(t, other, "commit", "--no-verify", "-m", name)
						runGit(t, other, "push")
					}
				}
			},
			check: func(t *testing.T, e *wedgeEnv) {
				assert.Subset(t, e.remoteFiles(t), []string{"a.txt", "b.txt"})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWedgeEnv(t)
			tc.broken(t, e)

			err := e.stop()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				e.assertOwed(t)
				// A second failed cycle must not use up the retry.
				pending, errs := e.doctorCycle(t)
				require.Equal(t, 1, pending)
				require.Len(t, errs, 1, "the failure must stay visible")
				e.assertOwed(t)
				tc.heal(t, e)
				_, errs = e.doctorCycle(t)
				require.Empty(t, errs)
			} else {
				require.NoError(t, err)
			}

			e.assertPublished(t)
			head := runGit(t, e.bare, "rev-parse", "HEAD")
			pending, _ := e.doctorCycle(t)
			assert.Zero(t, pending, "a published session must not be offered again")
			assert.Equal(t, head, runGit(t, e.bare, "rev-parse", "HEAD"))
			if tc.check != nil {
				tc.check(t, e)
			}
		})
	}
}

var errBatchUnavailable = errors.New("batch request: 503 Service Unavailable")

func (e *wedgeEnv) abandonIndexLock(t *testing.T) {
	t.Helper()
	lock := filepath.Join(e.ledgerPath, ".git", "index.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	old := time.Now().Add(-2 * gitutil.AbandonedLockAge)
	require.NoError(t, os.Chtimes(lock, old, old))
}

// conflictedStashPop leaves the index as a pull's failed autostash pop does.
func (e *wedgeEnv) conflictedStashPop(t *testing.T) {
	t.Helper()
	shared := filepath.Join(e.ledgerPath, "shared.txt")
	write := func(s string) { require.NoError(t, os.WriteFile(shared, []byte(s), 0o644)) }
	write("base\n")
	runGit(t, e.ledgerPath, "add", "shared.txt")
	runGit(t, e.ledgerPath, "commit", "--no-verify", "-m", "base")
	write("local\n")
	runGit(t, e.ledgerPath, "stash")
	write("upstream\n")
	runGit(t, e.ledgerPath, "commit", "--no-verify", "-am", "upstream")
	_, err := runGitCombined(e.ledgerPath, "stash", "pop")
	require.Error(t, err)
	require.NotEmpty(t, runGit(t, e.ledgerPath, "ls-files", "--unmerged"))
}

// TestSessionUpload_KilledAtEveryStep kills the stop after each durable step
// and lets the next `ox doctor` finish it.
//
// Failure prevented: a step whose half-finished state the recovery scan reads
// as done, which strands the recording on one machine.
func TestSessionUpload_KilledAtEveryStep(t *testing.T) {
	type killed struct{}
	kill := func() { panic(killed{}) }
	for _, tc := range []struct {
		name string
		arm  func(t *testing.T, e *wedgeEnv)
	}{
		{"after the metadata and pointers are written", func(_ *testing.T, e *wedgeEnv) { e.atCommit = kill }},
		{"after git add", func(t *testing.T, e *wedgeEnv) {
			e.atCommit = func() {
				runGit(t, e.ledgerPath, "add", "--sparse", "sessions")
				kill()
			}
		}},
		{"after the commit", func(t *testing.T, e *wedgeEnv) {
			e.atCommit = func() {
				runGit(t, e.ledgerPath, "add", "--sparse", "sessions")
				runGit(t, e.ledgerPath, "commit", "--no-verify", "-m", "session: "+e.sessionName)
				kill()
			}
		}},
		{"after the push, before the retry marker is removed", func(_ *testing.T, e *wedgeEnv) { e.afterCommit = kill }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWedgeEnv(t)
			tc.arm(t, e)
			require.PanicsWithValue(t, killed{}, func() { _ = e.stop() })
			e.assertOwed(t)

			pending, errs := e.doctorCycle(t)
			require.Equal(t, 1, pending)
			require.Empty(t, errs)

			e.assertPublished(t)
			pending, _ = e.doctorCycle(t)
			assert.Zero(t, pending)
			assert.Empty(t, runGit(t, e.ledgerPath, "status", "--porcelain", "--", "sessions"))
		})
	}
}

// The doctor retry has the same window between writing the session and
// committing it, and its caller prunes the cache when it reports success.
//
// Failure prevented: committing a restored draft as if it were the session and
// then deleting the only local copy of the transcript.
func TestDoctorUploadRetry_ConcurrentPullBeforeCommit(t *testing.T) {
	for _, tc := range []struct {
		name string
		hit  func(t *testing.T, e *wedgeEnv)
	}{
		{"removes the session folder", func(t *testing.T, e *wedgeEnv) {
			require.NoError(t, os.RemoveAll(filepath.Dir(e.sessionPath("meta.json"))))
		}},
		{"restores the draft", func(t *testing.T, e *wedgeEnv) { e.writeDraftMeta(t) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWedgeEnv(t)
			const summary = `{"title":"Kept","summary":"Kept through the retry."}`
			require.NoError(t, os.WriteFile(filepath.Join(e.state.SessionPath, "summary.json"), []byte(summary), 0o600))
			e.store.fail = errBatchUnavailable
			require.ErrorIs(t, e.stop(), errBatchUnavailable)
			e.store.fail = nil
			e.atCommit = func() { tc.hit(t, e) }

			pending, errs := e.doctorCycle(t)

			require.Equal(t, 1, pending)
			require.Empty(t, errs)
			e.assertPublished(t)
			assert.Equal(t, summary, runGit(t, e.bare, "show", "HEAD:sessions/"+e.sessionName+"/summary.json"))
		})
	}
}

// Failure prevented: a session its owner deleted during the upload coming back.
// Its missing files look the same as a concurrent pull's.
func TestSessionUpload_DeletedDuringUploadIsNotWrittenBack(t *testing.T) {
	e := newWedgeEnv(t)
	e.atCommit = func() {
		require.NoError(t, os.RemoveAll(filepath.Dir(e.sessionPath("meta.json"))))
		require.NoError(t, session.WriteHoldMarkerFor(e.state.SessionPath, session.HoldDeletedOnServer, "test", e.state.SessionID))
	}

	require.ErrorIs(t, e.stop(), errSessionDeletedOnServer)

	assert.NoFileExists(t, e.sessionPath("meta.json"))
	assert.NotContains(t, strings.Join(e.remoteFiles(t), "\n"), e.sessionName)
}

// Failure prevented: a pull that keeps taking the files away turning into an
// endless stop, or into a success that publishes nothing.
func TestSessionUpload_FilesLostOnEveryAttemptStayOwed(t *testing.T) {
	e := newWedgeEnv(t)
	attempts := 0
	var lose func()
	lose = func() {
		attempts++
		require.NoError(t, os.Remove(e.sessionPath("meta.json")))
		e.atCommit = lose
	}
	e.atCommit = lose

	require.ErrorIs(t, e.stop(), errSessionFilesMoved)

	assert.Equal(t, 3, attempts)
	e.assertOwed(t)
	e.atCommit = nil
	_, errs := e.doctorCycle(t)
	require.Empty(t, errs)
	e.assertPublished(t)
}

// Failure prevented: a summary failing to publish because of a file another
// session, or a crashed git, left in the shared clone.
func TestPushSummary_WedgedByOthers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		broken func(t *testing.T, e *wedgeEnv)
	}{
		{"another session's un-uploaded content is staged", func(t *testing.T, e *wedgeEnv) {
			e.stageOther(t, "raw.jsonl", "not uploaded\n")
		}},
		{"a crashed git left index.lock behind", func(t *testing.T, e *wedgeEnv) { e.abandonIndexLock(t) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWedgeEnv(t)
			require.NoError(t, e.stop())
			tc.broken(t, e)

			out := pushSummaryToLedger(pushSummaryFixture(t), filepath.Dir(e.sessionPath("meta.json")))

			require.True(t, out.Success, out.Error)
			e.assertPublished(t)
			assert.Contains(t, e.remoteFiles(t), "sessions/"+e.sessionName+"/summary.json")
			assert.NotContains(t, e.remoteFiles(t), "sessions/"+wedgeOtherSession+"/raw.jsonl")
		})
	}
}

// Failure prevented: doctor's own staging of sessions/ publishing a transcript
// that was set aside because a redaction replaced it.
func TestSessionStageGuard_LeavesStaleTranscriptUnstaged(t *testing.T) {
	_, ledger := createBareAndClone(t)
	name := "2026-01-01T00-00-testuser-OxStale"
	dir := writeSessionFiles(t, ledger, name)
	stale := filepath.Join(dir, session.StaleRawName(ledgerFileRaw, strings.Repeat("a", 64)))
	require.NoError(t, os.WriteFile(stale, []byte("removed by a redaction\n"), 0o600))

	out, err := newSessionStageGuard(ledger, filepath.Join(ledger, "sessions")).stage(t.Context())

	require.NoError(t, err)
	assert.Len(t, out.Skipped, 1)
	staged := runGit(t, ledger, "diff", "--cached", "--name-only")
	assert.Contains(t, staged, "sessions/"+name+"/meta.json")
	assert.NotContains(t, staged, ".stale-")
	assert.FileExists(t, stale)
}

// Failure prevented (#1369): a writer that commits only session paths staged the
// root .gitignore, outside the repo lock, and left it staged. Every later
// daemon sparse-checkout refresh then failed on it.
func TestSessionWriters_LeaveNothingStaged(t *testing.T) {
	const name = "2026-01-15T10-00-testuser-OxSTAGED"
	for writer, write := range map[string]func(t *testing.T, f *draftLedgerFixture){
		"draft": func(t *testing.T, f *draftLedgerFixture) {
			f.writeDraft(t, name, 1)
			require.NoError(t, commitDraftLocally(f.ledgerPath, name))
		},
		"doctor session commit": func(t *testing.T, f *draftLedgerFixture) {
			f.writeDraft(t, name, 1)
			fixSessionUncommitted(f.ledgerPath, 1)
		},
	} {
		t.Run(writer, func(t *testing.T) {
			f := newDraftLedgerFixture(t)
			require.NoFileExists(t, filepath.Join(f.ledgerPath, ".gitignore"))

			write(t, f)

			require.Contains(t, runGit(t, f.ledgerPath, "ls-tree", "-r", "--name-only", "HEAD"), name+"/meta.json")
			assert.Empty(t, runGit(t, f.ledgerPath, "diff", "--cached", "--name-only"))
		})
	}
}

// Failure prevented: a retried commit pairing newer metadata, kept from a
// concurrent writer, with pointers to the older files.
func TestRewriteUploadedSession_PointersMatchTheKeptMetadata(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "sessions", "s1")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	older, newer := lfs.NewFileRef([]byte("older")), lfs.NewFileRef([]byte("newer"))
	build := func(ref lfs.FileRef) *lfs.SessionMeta {
		meta := lfs.NewSessionMeta("s1", "testuser", "OxTest", "claude-code", time.Now()).Build()
		meta.Files = map[string]lfs.FileRef{"raw.jsonl": ref}
		return meta
	}
	require.NoError(t, lfs.WriteSessionMetaOnly(dir, build(newer)))

	require.NoError(t, rewriteUploadedSession(dir, "", build(older)))

	pointer, err := os.ReadFile(filepath.Join(dir, "raw.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, lfs.FormatPointer(newer.OID, newer.Size), string(pointer))
}

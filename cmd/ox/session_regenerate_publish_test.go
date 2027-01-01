package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// End-to-end proofs for publishing `ox session regenerate` output (GH #1433).
// Real: the Ledger clone and its bare remote, the LFS client, credentials,
// pointer writing, the guarded snapshot commit and pushLedger. Fake: the LFS
// store, which keeps every uploaded object so a test can read what the
// remote's pointers name.

// regenerateLedgerFixture is a project whose Ledger fetches LFS objects from a
// fake store and pushes to a real bare remote.
type regenerateLedgerFixture struct {
	*draftLedgerFixture
	store *fakeLFSStore
}

// newRegenerateLedgerFixture builds the fixture with isolated XDG dirs and
// stored credentials for the fake store.
func newRegenerateLedgerFixture(t *testing.T) *regenerateLedgerFixture {
	t.Helper()
	draft := newDraftLedgerFixture(t)
	t.Chdir(draft.projectRoot)
	oldCfg := cfg
	cfg = &config.Config{}
	t.Cleanup(func() { cfg = oldCfg })
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		t.Setenv(key, t.TempDir())
	}
	return &regenerateLedgerFixture{draftLedgerFixture: draft, store: useFakeLFSStore(t, draft)}
}

// useFakeLFSStore points the fixture's Ledger at a fake LFS store, with stored
// credentials for it, while pushes still go to the bare remote.
func useFakeLFSStore(t *testing.T, f *draftLedgerFixture) *fakeLFSStore {
	t.Helper()
	store := newFakeLFSStore(t)
	priorDir := gitserver.TestSetConfigDirOverride(t.TempDir())
	t.Cleanup(func() { gitserver.TestSetConfigDirOverride(priorDir) })
	priorStorage := gitserver.TestSetForceFileStorage(true)
	t.Cleanup(func() { gitserver.TestSetForceFileStorage(priorStorage) })

	t.Setenv("SAGEOX_ENDPOINT", store.url)
	runGit(t, f.ledgerPath, "remote", "set-url", "origin", store.url+"/ledger.git")
	runGit(t, f.ledgerPath, "remote", "set-url", "--push", "origin", f.barePath)
	require.NoError(t, gitserver.SaveCredentialsForEndpoint(store.url, gitserver.GitCredentials{
		Username: "testuser", Token: "test-token", ServerURL: store.url, ExpiresAt: time.Now().Add(time.Hour),
	}))
	return store
}

// publishSession commits and pushes a session the way `ox session stop`
// leaves it: pointers and meta.json on the Ledger, objects in the LFS store,
// and the raw content in the Ledger cache, as after `ox session download`.
func (f *regenerateLedgerFixture) publishSession(t *testing.T, name, prompt string) {
	t.Helper()
	rawPath := filepath.Join(t.TempDir(), ledgerFileRaw)
	require.NoError(t, rewriteRawJSONL(rawPath, &session.StoredSession{
		Meta: &session.StoreMeta{Version: "1", CreatedAt: time.Now().UTC(), AgentType: "claude-code", Username: "Devon"},
		Entries: []map[string]any{
			{"type": "user", "content": prompt},
			{"type": "assistant", "content": "Done."},
		},
	}))
	raw, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	staleMD := []byte("# stale session.md\n")

	refs := map[string]lfs.FileRef{ledgerFileRaw: lfs.NewFileRef(raw), ledgerFileSessionMD: lfs.NewFileRef(staleMD)}
	f.store.mu.Lock()
	f.store.objects[refs[ledgerFileRaw].BareOID()] = raw
	f.store.objects[refs[ledgerFileSessionMD].BareOID()] = staleMD
	f.store.mu.Unlock()

	sessionDir := filepath.Join(f.ledgerPath, "sessions", name)
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	require.NoError(t, lfs.WriteSessionMetaOnly(sessionDir, &lfs.SessionMeta{
		Version: "1.0", SessionName: name, Username: "Devon", AgentID: "OxRgn1", Files: refs,
	}))
	_, err = lfs.WritePointerFiles(sessionDir, lfs.AssertUploadedManifest(refs))
	require.NoError(t, err)
	require.NoError(t, ensureSessionsGitignore(filepath.Join(f.ledgerPath, "sessions")))
	gitserver.EnsureGitignoreBeforeCommit(f.ledgerPath)
	runGit(t, f.ledgerPath, "add", "sessions")
	runGit(t, f.ledgerPath, "commit", "--no-verify", "-q", "-m", "session: "+name)
	runGit(t, f.ledgerPath, "push", "-q", "origin", "HEAD")

	cacheDir := ledgerSessionCacheDir(f.ledgerPath, name)
	require.NoError(t, os.MkdirAll(cacheDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, ledgerFileRaw), raw, 0o600))
}

// remoteSessionMD resolves the session.md the remote's pointer names.
func (f *regenerateLedgerFixture) remoteSessionMD(t *testing.T, name string) string {
	t.Helper()
	pointer := runGit(t, f.barePath, "show", "HEAD:sessions/"+name+"/"+ledgerFileSessionMD)
	oid, _, err := lfs.ParsePointer(pointer + "\n")
	require.NoError(t, err, "the remote session.md must be an LFS pointer, got:\n%s", pointer)
	content := f.store.object(oid)
	require.NotNil(t, content, "the LFS object %s the remote points at was never uploaded", oid)
	var meta lfs.SessionMeta
	metaJSON := runGit(t, f.barePath, "show", "HEAD:sessions/"+name+"/meta.json")
	require.NoError(t, json.Unmarshal([]byte(metaJSON), &meta))
	assert.Equal(t, oid, meta.Files[ledgerFileSessionMD].OID, "meta.json must record the session.md the pointer names")
	return string(content)
}

// staged lists the Ledger paths staged in the index.
func (f *regenerateLedgerFixture) staged(t *testing.T) []string {
	t.Helper()
	out := runGit(t, f.ledgerPath, "diff", "--cached", "--name-only")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// newStore opens the project's managed session store.
func (f *regenerateLedgerFixture) newStore(t *testing.T) *session.Store {
	t.Helper()
	store, _, err := newSessionStore()
	require.NoError(t, err)
	return store
}

// Regenerating a published session publishes the new session.md as a pointer,
// and a second session regenerates cleanly after the first.
// Failure prevented: regenerate printed success while staging plain session.md
// over its pointer, so nothing reached the remote and the next regenerate, for
// another session, was refused naming the first.
func TestRegenerateSession_PublishesArtifactsAsPointers(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	first, second := recentSessionName("OxRgnA"), recentSessionName("OxRgnB")
	f.publishSession(t, first, "Fix the login redirect loop")
	f.publishSession(t, second, "Explain the failing Ledger push")
	store := f.newStore(t)

	silenceStdout(t, func() {
		require.NoError(t, regenerateSingleSessionArtifacts(store, f.projectRoot, first))
		require.NoError(t, regenerateSingleSessionArtifacts(store, f.projectRoot, second))
	})

	assert.Contains(t, f.remoteSessionMD(t, first), "Fix the login redirect loop")
	assert.Contains(t, f.remoteSessionMD(t, second), "Explain the failing Ledger push")
	assert.Empty(t, runGit(t, f.ledgerPath, "status", "--porcelain", "--", "sessions"), "the Ledger worktree must match what was pushed")
	cached, err := os.ReadFile(filepath.Join(ledgerSessionCacheDir(f.ledgerPath, first), ledgerFileSessionMD))
	require.NoError(t, err)
	assert.Contains(t, string(cached), "Fix the login redirect loop", "the real bytes stay readable in the Ledger cache")
}

// An unusable tracked summary must not resurrect an older cached summary,
// even when the removed content is ordinary prose that passes secret scanning.
func TestRegenerateSession_DoesNotRepublishStaleCachedSummary(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnStale")
	f.publishSession(t, name, "Fix the login redirect loop")
	sessionDir := filepath.Join(f.ledgerPath, "sessions", name)
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "summary.json"), []byte("{"), 0o644))
	runGit(t, f.ledgerPath, "add", "sessions")
	runGit(t, f.ledgerPath, "commit", "--no-verify", "-q", "-m", "unusable summary")
	runGit(t, f.ledgerPath, "push", "-q", "origin", "HEAD")
	stale := []byte("# Confidential acquisition plans removed from the shared summary\n")
	cachedSummary := filepath.Join(ledgerSessionCacheDir(f.ledgerPath, name), ledgerFileSummaryMD)
	require.NoError(t, os.WriteFile(cachedSummary, stale, 0o600))

	require.NoError(t, regenerateSingleSessionArtifacts(f.newStore(t), f.projectRoot, name))

	assert.NoFileExists(t, cachedSummary)
	assert.Nil(t, f.store.object(lfs.ComputeOID(stale)), "the stale summary must not even be uploaded")
	assert.Contains(t, f.remoteSessionMD(t, name), "Fix the login redirect loop")
	var meta lfs.SessionMeta
	metaJSON := runGit(t, f.barePath, "show", "HEAD:sessions/"+name+"/meta.json")
	require.NoError(t, json.Unmarshal([]byte(metaJSON), &meta))
	assert.NotContains(t, meta.Files, ledgerFileSummaryMD)
	assert.NoFileExists(t, filepath.Join(sessionDir, ledgerFileSummaryMD))
}

func TestRegenerateSessionRedact_RetriesAfterArtifactFailure(t *testing.T) {
	const confidential = "confidential merger proposal"
	for _, secretsIn := range []string{"raw", "summary", "both"} {
		t.Run(secretsIn, func(t *testing.T) {
			f := newRegenerateLedgerFixture(t)
			name := recentSessionName("OxRgnRetry")
			prompt, summary := "Review the proposal", "Reviewed the proposal"
			if secretsIn != "summary" {
				prompt = confidential
			}
			if secretsIn != "raw" {
				summary = confidential
			}
			f.publishSession(t, name, prompt)
			sessionsDir := filepath.Join(f.ledgerPath, "sessions")
			sessionDir := filepath.Join(sessionsDir, name)
			summaryPath := filepath.Join(sessionDir, "summary.json")
			summaryBefore, err := json.Marshal(session.SummarizeResponse{Summary: summary})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(summaryPath, summaryBefore, 0o644))
			_ = backfillGitArtifactInMeta(sessionDir, "summary.json", int64(len(summaryBefore)))
			runGit(t, f.ledgerPath, "add", "sessions")
			runGit(t, f.ledgerPath, "commit", "--no-verify", "-q", "-m", "add summary")
			runGit(t, f.ledgerPath, "push", "-q", "origin", "HEAD")
			head := runGit(t, f.barePath, "rev-parse", "HEAD")
			metaBefore, err := lfs.ReadSessionMeta(sessionDir)
			require.NoError(t, err)
			rawBefore := f.store.object(metaBefore.Files[ledgerFileRaw].OID)
			objectsBefore := f.store.count()

			// A directory forces a Markdown write failure even when running as root.
			mdPath := filepath.Join(sessionDir, ledgerFileSessionMD)
			pointerBefore, err := os.ReadFile(mdPath)
			require.NoError(t, err)
			require.NoError(t, os.Remove(mdPath))
			require.NoError(t, os.Mkdir(mdPath, 0o700))
			redactor := session.NewRedactorWithPatterns([]session.SecretPattern{{
				Name: "confidential", Pattern: regexp.MustCompile(confidential), Redact: "[REDACTED]",
			}})

			_, err = regenerateSessionRedact(f.projectRoot, f.ledgerPath, sessionsDir, name, redactor, false, false)

			require.ErrorContains(t, err, ledgerFileSessionMD)
			rawAfter, err := os.ReadFile(filepath.Join(sessionDir, ledgerFileRaw))
			require.NoError(t, err)
			assert.Equal(t, rawBefore, rawAfter, "a retry must still see the original raw input")
			summaryAfter, err := os.ReadFile(summaryPath)
			require.NoError(t, err)
			assert.Equal(t, summaryBefore, summaryAfter, "summary-only redactions must also be retryable")
			metaAfter, err := lfs.ReadSessionMeta(sessionDir)
			require.NoError(t, err)
			assert.Equal(t, metaBefore, metaAfter)
			assert.Equal(t, head, runGit(t, f.barePath, "rev-parse", "HEAD"))
			assert.Equal(t, objectsBefore, f.store.count(), "failed generation must not upload")

			require.NoError(t, os.Remove(mdPath))
			require.NoError(t, os.WriteFile(mdPath, pointerBefore, 0o644))
			result, err := regenerateSessionRedact(f.projectRoot, f.ledgerPath, sessionsDir, name, redactor, false, false)

			require.NoError(t, err)
			assert.False(t, result.Skipped)
			assert.NotEqual(t, head, runGit(t, f.barePath, "rev-parse", "HEAD"))
			var remoteMeta lfs.SessionMeta
			require.NoError(t, json.Unmarshal([]byte(runGit(t, f.barePath, "show", "HEAD:sessions/"+name+"/meta.json")), &remoteMeta))
			assert.NotContains(t, string(f.store.object(remoteMeta.Files[ledgerFileRaw].OID)), confidential)
			assert.NotContains(t, f.remoteSessionMD(t, name), confidential)
			if secretsIn != "raw" {
				remoteSummary := runGit(t, f.barePath, "show", "HEAD:sessions/"+name+"/summary.json")
				assert.Contains(t, remoteSummary, "[REDACTED]")
				assert.NotContains(t, remoteSummary, confidential)
				assert.True(t, remoteMeta.Files["summary.json"].IsGit())
				assert.Equal(t, int64(len(remoteSummary)), remoteMeta.Files["summary.json"].Size)
				content := f.store.object(remoteMeta.Files[ledgerFileSummaryMD].OID)
				require.NotNil(t, content)
				assert.Contains(t, string(content), "[REDACTED]")
				assert.NotContains(t, string(content), confidential)
			}
		})
	}
}

func TestRegenerateSessionRedact_PreservesMarkdownOnlySummary(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnPlanning")
	f.publishSession(t, name, "Review the deployment plan")
	sessionsDir := filepath.Join(f.ledgerPath, "sessions")
	sessionDir := filepath.Join(sessionsDir, name)

	// Planning history generates summary.md directly, with no summary.json.
	rawPath := filepath.Join(t.TempDir(), ledgerFileRaw)
	require.NoError(t, writePlanHistoryRaw(rawPath, []planHistoryEntry{{
		Type: "assistant", Source: "planning_history",
		Content: "```mermaid\ngraph TD\n  A[confidential proposal] --> B[Review]\n```\n",
	}}, nil, "OxRgnPlanning"))
	raw, err := os.ReadFile(rawPath)
	require.NoError(t, err)
	stored, err := session.ReadSessionFromPath(rawPath)
	require.NoError(t, err)
	summary, err := session.NewSummaryMarkdownGenerator().Generate(stored.Meta, nil, stored.Entries)
	require.NoError(t, err)
	meta, err := lfs.ReadSessionMeta(sessionDir)
	require.NoError(t, err)
	for filename, data := range map[string][]byte{ledgerFileRaw: raw, ledgerFileSummaryMD: summary} {
		meta.Files[filename] = lfs.NewFileRef(data)
		f.store.mu.Lock()
		f.store.objects[meta.Files[filename].BareOID()] = data
		f.store.mu.Unlock()
	}
	require.NoError(t, lfs.WriteSessionMetaOnly(sessionDir, meta))
	_, err = lfs.WritePointerFiles(sessionDir, lfs.AssertUploadedManifest(meta.Files))
	require.NoError(t, err)
	runGit(t, f.ledgerPath, "add", "sessions")
	runGit(t, f.ledgerPath, "commit", "--no-verify", "-q", "-m", "publish planning summary")
	runGit(t, f.ledgerPath, "push", "-q", "origin", "HEAD")
	redactor := session.NewRedactorWithPatterns([]session.SecretPattern{{
		Name: "confidential", Pattern: regexp.MustCompile("confidential proposal"), Redact: "[REDACTED]",
	}})

	result, err := regenerateSessionRedact(f.projectRoot, f.ledgerPath, sessionsDir, name, redactor, false, false)

	require.NoError(t, err)
	assert.False(t, result.Skipped)
	freshLedger := filepath.Join(t.TempDir(), "ledger")
	runGit(t, t.TempDir(), "clone", "-q", f.barePath, freshLedger)
	freshSessionDir := filepath.Join(freshLedger, "sessions", name)
	freshMeta, err := lfs.ReadSessionMeta(freshSessionDir)
	require.NoError(t, err)
	require.Contains(t, freshMeta.Files, ledgerFileSummaryMD, "the summary must remain downloadable")
	require.NoError(t, hydrateFromLedger(f.projectRoot, filepath.Join(freshLedger, "sessions"), name, true))
	downloaded, err := os.ReadFile(filepath.Join(ledgerSessionCacheDir(freshLedger, name), ledgerFileSummaryMD))
	require.NoError(t, err)
	assert.Contains(t, string(downloaded), "[REDACTED]")
	assert.NotContains(t, string(downloaded), "confidential proposal")
	pointer, err := lfs.ReadPointerFile(filepath.Join(freshSessionDir, ledgerFileSummaryMD))
	require.NoError(t, err)
	assert.Equal(t, freshMeta.Files[ledgerFileSummaryMD], pointer)
	assert.NoFileExists(t, filepath.Join(freshSessionDir, "summary.json"))
}

// A failed upload fails the command and leaves the Ledger as it was.
// Failure prevented: a WARN followed by a success line and exit 0.
func TestRegenerateSession_FailedUploadFailsAndLeavesLedgerClean(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnC")
	f.publishSession(t, name, "Rotate the deploy credentials")
	store := f.newStore(t)
	f.store.mu.Lock()
	f.store.failBatch = true
	f.store.mu.Unlock()

	var err error
	silenceStdout(t, func() { err = regenerateSingleSessionArtifacts(store, f.projectRoot, name) })

	require.Error(t, err)
	assert.Contains(t, err.Error(), "LFS upload")
	assert.Empty(t, runGit(t, f.ledgerPath, "status", "--porcelain", "--", "sessions"), "no tracked session file may change")
}

// A refused commit fails the command and unstages what it staged.
// Failure prevented: a refused commit left this session's files staged, so
// the refusal followed every later Ledger commit.
func TestRegenerateSession_RefusedCommitUnstagesItsFiles(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnD")
	f.publishSession(t, name, "Trace the cache miss")
	// another command left a file of this same session staged with a conflict in
	// it; another session's would be left behind and not refuse this commit
	poisoned := filepath.Join("sessions", name, "session.html")
	require.NoError(t, os.WriteFile(filepath.Join(f.ledgerPath, poisoned), []byte("<<<<<<< ours\na\n=======\nb\n>>>>>>> theirs\n"), 0o644))
	runGit(t, f.ledgerPath, "add", poisoned)
	// a pending change at a path this command stages too
	pending := filepath.Join("sessions", ".gitignore")
	body, err := os.ReadFile(filepath.Join(f.ledgerPath, pending))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.ledgerPath, pending), append(body, []byte("# pending\n")...), 0o644))
	runGit(t, f.ledgerPath, "add", pending)
	store := f.newStore(t)

	silenceStdout(t, func() { err = regenerateSingleSessionArtifacts(store, f.projectRoot, name) })

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unresolved conflict")
	assert.ElementsMatch(t, []string{filepath.ToSlash(pending), filepath.ToSlash(poisoned)}, f.staged(t),
		"only what was staged before the command may remain staged")
	assert.Contains(t, runGit(t, f.ledgerPath, "show", ":"+filepath.ToSlash(pending)), "# pending",
		"a change staged before the command must keep its staged content")
}

// --all publishes the sessions it regenerated in one commit, fails when the
// push fails, and an identical retry publishes the pending commit.
// Failure prevented: --all committed under the placeholder name
// "batch-regenerate", downgraded the refusal to a WARN, and a retry with no
// new changes returned before pushing.
func TestRegenerateAll_PublishesAndRetriesFailedPush(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnF")
	f.publishSession(t, name, "Fix the worktree upload bug")
	store := f.newStore(t)
	// authored on this machine: the managed store holds the session too
	writeSessionFiles(t, filepath.Dir(store.BasePath()), name)
	remoteHead := runGit(t, f.barePath, "rev-parse", "HEAD")

	runGit(t, f.ledgerPath, "remote", "set-url", "--push", "origin", filepath.Join(t.TempDir(), "missing.git"))
	var err error
	silenceStdout(t, func() { err = regenerateAllSessionsArtifacts(store, f.projectRoot, true) })
	require.Error(t, err, "a failed push must fail --all")
	assert.Equal(t, remoteHead, runGit(t, f.barePath, "rev-parse", "HEAD"))
	assert.Empty(t, f.staged(t))

	runGit(t, f.ledgerPath, "remote", "set-url", "--push", "origin", f.barePath)
	silenceStdout(t, func() { err = regenerateAllSessionsArtifacts(store, f.projectRoot, true) })
	require.NoError(t, err)
	assert.Contains(t, f.remoteSessionMD(t, name), "Fix the worktree upload bug")
	assert.Equal(t, "session: regenerate 1 sessions", runGit(t, f.barePath, "log", "-1", "--format=%s"))
}

// Sessions the Ledger has no place for are skipped, not failed.
func TestPrepareRegeneratedArtifacts_SkipsSessionsWithNothingToPublish(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	published := recentSessionName("OxRgnG")
	f.publishSession(t, published, "Skip me")
	draft := recentSessionName("OxRgnH")
	draftDir := filepath.Join(f.ledgerPath, "sessions", draft)
	require.NoError(t, os.MkdirAll(draftDir, 0o755))
	require.NoError(t, lfs.WriteSessionMetaOnly(draftDir, &lfs.SessionMeta{Version: "1.0", SessionName: draft, Draft: true}))

	withContent := func(t *testing.T, held bool) string {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, ledgerFileSessionMD), []byte("# regenerated\n"), 0o600))
		if held {
			require.NoError(t, os.WriteFile(filepath.Join(dir, session.HeldMarkerFile), nil, 0o600))
		}
		return dir
	}
	pointerOnly := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(pointerOnly, ledgerFileSessionMD),
		[]byte(lfs.FormatPointer(lfs.NewFileRef([]byte("x")).OID, 1)), 0o600))

	tests := []struct {
		name, session, dir string
	}{
		{"not on the Ledger", recentSessionName("OxRgnI"), withContent(t, false)},
		{"draft placeholder", draft, withContent(t, false)},
		{"held on this machine", published, withContent(t, true)},
		{"nothing regenerated", published, pointerOnly},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, err := prepareRegeneratedArtifacts(f.projectRoot, f.ledgerPath, tt.session, tt.dir, []string{ledgerFileSessionMD})
			require.NoError(t, err)
			assert.False(t, ok)
		})
	}
	assert.Empty(t, f.staged(t))
	assert.Empty(t, runGit(t, f.ledgerPath, "status", "--porcelain", "--", filepath.Join("sessions", published)))
}

func TestPrepareRegeneratedArtifacts_UploadsOnlyCurrentOutputs(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnSelected")
	f.publishSession(t, name, "Publish only this run's artifacts")
	dir := t.TempDir()
	fresh := []byte("# Regenerated transcript\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ledgerFileSessionMD), fresh, 0o600))
	stale := []byte("Confidential acquisition plans from an older cache\n")
	for _, filename := range []string{ledgerFileSummaryMD, ledgerFileRaw, "plan.md"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, filename), stale, 0o600))
	}
	sessionDir := filepath.Join(f.ledgerPath, "sessions", name)
	before, err := lfs.ReadSessionMeta(sessionDir)
	require.NoError(t, err)

	ok, err := prepareRegeneratedArtifacts(f.projectRoot, f.ledgerPath, name, dir, nil)
	require.NoError(t, err)
	assert.False(t, ok, "an empty output set must not discover existing files")
	assert.Nil(t, f.store.object(lfs.ComputeOID(fresh)))
	assert.Nil(t, f.store.object(lfs.ComputeOID(stale)))

	ok, err = prepareRegeneratedArtifacts(f.projectRoot, f.ledgerPath, name, dir, []string{ledgerFileSessionMD})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, fresh, f.store.object(lfs.ComputeOID(fresh)))
	assert.Nil(t, f.store.object(lfs.ComputeOID(stale)), "unselected content must not reach LFS")
	after, err := lfs.ReadSessionMeta(sessionDir)
	require.NoError(t, err)
	before.Files[ledgerFileSessionMD] = lfs.NewFileRef(fresh)
	assert.Equal(t, before.Files, after.Files, "only the generated artifact's ref may change")
	assert.NoFileExists(t, filepath.Join(sessionDir, ledgerFileSummaryMD))
}

// A pointer that cannot be written fails and leaves meta.json naming the old
// refs and the session's files as they were.
func TestPrepareRegeneratedArtifacts_FailedPointerWriteRevertsRefs(t *testing.T) {
	tests := []struct {
		name, wantErr string
		block         func(t *testing.T, sessionDir string)
		wantSummary   string
	}{
		{"uncommitted content blocks the pointer", "write LFS pointer files", func(t *testing.T, sessionDir string) {
			require.NoError(t, os.WriteFile(filepath.Join(sessionDir, ledgerFileSummaryMD), []byte("# local edit\n"), 0o644))
		}, "# local edit\n"},
		{"unreadable artifact", "replace committed artifacts", func(t *testing.T, sessionDir string) {
			require.NoError(t, os.MkdirAll(filepath.Join(sessionDir, ledgerFileSummaryMD, "x"), 0o755))
		}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newRegenerateLedgerFixture(t)
			name := recentSessionName("OxRgnJ")
			f.publishSession(t, name, "Break the pointer")
			sessionDir := commitLegacySessionMD(t, f, name)
			before, err := lfs.ReadSessionMeta(sessionDir)
			require.NoError(t, err)
			tt.block(t, sessionDir)
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, ledgerFileSessionMD), []byte("# new session\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ledgerFileSummaryMD), []byte("# new summary\n"), 0o600))

			ok, err := prepareRegeneratedArtifacts(f.projectRoot, f.ledgerPath, name, dir, []string{ledgerFileSessionMD, ledgerFileSummaryMD})

			require.ErrorContains(t, err, tt.wantErr)
			assert.False(t, ok)
			after, err := lfs.ReadSessionMeta(sessionDir)
			require.NoError(t, err)
			assert.Equal(t, before.Files, after.Files, "meta.json must name the refs it had before")
			legacy, err := os.ReadFile(filepath.Join(sessionDir, ledgerFileSessionMD))
			require.NoError(t, err)
			assert.Equal(t, legacyPlainSessionMD, string(legacy), "the committed session.md must be put back")
			if tt.wantSummary != "" {
				summary, err := os.ReadFile(filepath.Join(sessionDir, ledgerFileSummaryMD))
				require.NoError(t, err)
				assert.Equal(t, tt.wantSummary, string(summary))
			}
		})
	}
}

const legacyPlainSessionMD = "# legacy plain session.md\n"

// commitLegacySessionMD turns the session into a pre-LFS one that tracks plain
// session.md in git, and pushes it.
func commitLegacySessionMD(t *testing.T, f *regenerateLedgerFixture, name string) string {
	t.Helper()
	sessionDir := filepath.Join(f.ledgerPath, "sessions", name)
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, ledgerFileSessionMD), []byte(legacyPlainSessionMD), 0o644))
	meta, err := lfs.ReadSessionMeta(sessionDir)
	require.NoError(t, err)
	delete(meta.Files, ledgerFileSessionMD)
	require.NoError(t, lfs.WriteSessionMetaOnly(sessionDir, meta))
	runGit(t, f.ledgerPath, "add", "sessions")
	runGit(t, f.ledgerPath, "commit", "--no-verify", "-q", "-m", "legacy session")
	runGit(t, f.ledgerPath, "push", "-q", "origin", "HEAD")
	return sessionDir
}

// The revert restores only the refs this run set.
func TestRevertRegeneratedRefs(t *testing.T) {
	dir := t.TempDir()
	old, mine, theirs := lfs.NewFileRef([]byte("old")), lfs.NewFileRef([]byte("mine")), lfs.NewFileRef([]byte("theirs"))
	require.NoError(t, lfs.WriteSessionMetaOnly(dir, &lfs.SessionMeta{Version: "1.0", SessionName: "s", Files: map[string]lfs.FileRef{
		ledgerFileSessionMD: mine,   // set by this run over old
		ledgerFileSummaryMD: mine,   // set by this run, absent before
		ledgerFileRaw:       theirs, // changed by another writer since
	}}))
	uploaded := map[string]lfs.FileRef{ledgerFileSessionMD: mine, ledgerFileSummaryMD: mine, ledgerFileRaw: mine}
	prior := map[string]*lfs.FileRef{ledgerFileSessionMD: &old, ledgerFileSummaryMD: nil, ledgerFileRaw: &old}

	require.NoError(t, revertRegeneratedRefs(dir, uploaded, prior))

	meta, err := lfs.ReadSessionMeta(dir)
	require.NoError(t, err)
	assert.Equal(t, map[string]lfs.FileRef{ledgerFileSessionMD: old, ledgerFileRaw: theirs}, meta.Files)

	empty := t.TempDir()
	require.NoError(t, lfs.WriteSessionMetaOnly(empty, &lfs.SessionMeta{Version: "1.0", SessionName: "e"}))
	require.NoError(t, revertRegeneratedRefs(empty, uploaded, prior), "no refs is nothing to revert")
}

// --all fails, and stages nothing, when a session cannot be uploaded or the
// batch commit is refused.
func TestRegenerateAll_FailedPublicationFails(t *testing.T) {
	t.Run("upload fails", func(t *testing.T) {
		f := newRegenerateLedgerFixture(t)
		name := recentSessionName("OxRgnK")
		f.publishSession(t, name, "Upload will fail")
		store := f.newStore(t)
		writeSessionFiles(t, filepath.Dir(store.BasePath()), name)
		f.store.mu.Lock()
		f.store.failBatch = true
		f.store.mu.Unlock()

		var err error
		silenceStdout(t, func() { err = regenerateAllSessionsArtifacts(store, f.projectRoot, true) })

		require.Error(t, err)
		assert.Contains(t, err.Error(), "LFS upload")
		assert.Empty(t, f.staged(t))
	})
	t.Run("commit refused", func(t *testing.T) {
		f := newRegenerateLedgerFixture(t)
		name, other := recentSessionName("OxRgnL"), recentSessionName("OxRgnM")
		f.publishSession(t, name, "Commit will be refused")
		f.publishSession(t, other, "Holds the poisoned entry")
		poisoned := filepath.Join("sessions", other, ledgerFileSessionMD)
		require.NoError(t, os.WriteFile(filepath.Join(f.ledgerPath, poisoned), []byte("# plain content\n"), 0o644))
		runGit(t, f.ledgerPath, "add", poisoned)
		store := f.newStore(t)
		writeSessionFiles(t, filepath.Dir(store.BasePath()), name)

		var err error
		silenceStdout(t, func() { err = regenerateAllSessionsArtifacts(store, f.projectRoot, true) })

		require.Error(t, err)
		assert.Contains(t, err.Error(), "must contain an LFS pointer")
		assert.Equal(t, []string{filepath.ToSlash(poisoned)}, f.staged(t))
	})
}

// Without a Ledger, regenerated artifacts stay local and nothing fails.
func TestRegenerate_NoLedgerKeepsArtifactsLocal(t *testing.T) {
	t.Chdir(t.TempDir())
	oldCfg := cfg
	cfg = &config.Config{}
	t.Cleanup(func() { cfg = oldCfg })
	_, err := resolveLedgerPath()
	require.Error(t, err)

	src, out := artifactDirs(nil, "s")
	assert.Equal(t, "s", src)
	assert.Equal(t, "s", out)
	store, err := session.NewStore(t.TempDir())
	require.NoError(t, err)
	src, out = artifactDirs(store, "s")
	assert.Equal(t, store.GetSessionPath("s"), src)
	assert.Equal(t, src, out)
	ok, err := publishRegeneratedSession(t.TempDir(), "s", t.TempDir(), nil)
	require.NoError(t, err)
	assert.False(t, ok)
	n, err := publishRegeneratedSessions(t.TempDir(), []regeneratedSession{{name: "s", dir: t.TempDir()}})
	require.NoError(t, err)
	assert.Zero(t, n)
}

// A session held on this machine regenerates locally and publishes nothing.
func TestRegenerateSession_HeldSessionStaysLocal(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnN")
	f.publishSession(t, name, "Keep this local")
	store := f.newStore(t)
	writeSessionFiles(t, filepath.Dir(store.BasePath()), name)
	require.NoError(t, os.WriteFile(filepath.Join(store.GetSessionPath(name), session.HeldMarkerFile), nil, 0o600))
	head := runGit(t, f.ledgerPath, "rev-parse", "HEAD")

	silenceStdout(t, func() { require.NoError(t, regenerateSingleSessionArtifacts(store, f.projectRoot, name)) })

	assert.FileExists(t, filepath.Join(store.GetSessionPath(name), ledgerFileSessionMD))
	assert.Equal(t, head, runGit(t, f.ledgerPath, "rev-parse", "HEAD"))
	assert.Empty(t, f.staged(t))
}

// Inputs that cannot be read or cached fail before anything is staged.
func TestPrepareRegeneratedArtifacts_FailsOnUnusableInputs(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	regenerated := func(t *testing.T) string {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, ledgerFileSessionMD), []byte("# regenerated\n"), 0o600))
		return dir
	}
	tests := []struct {
		name, wantErr string
		setup         func(t *testing.T, session string) string
	}{
		{"corrupt meta.json", "read meta.json", func(t *testing.T, session string) string {
			require.NoError(t, os.WriteFile(filepath.Join(f.ledgerPath, "sessions", session, "meta.json"), []byte("{"), 0o644))
			return regenerated(t)
		}},
		{"unreadable artifact", "read regenerated", func(t *testing.T, _ string) string {
			dir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ledgerFileSessionMD), 0o700))
			return dir
		}},
		{"Ledger cache blocked", "create Ledger cache", func(t *testing.T, session string) string {
			cacheDir := ledgerSessionCacheDir(f.ledgerPath, session)
			require.NoError(t, os.RemoveAll(cacheDir))
			require.NoError(t, os.WriteFile(cacheDir, nil, 0o600))
			return regenerated(t)
		}},
		{"cached file blocked", "cache regenerated", func(t *testing.T, session string) string {
			require.NoError(t, os.MkdirAll(filepath.Join(ledgerSessionCacheDir(f.ledgerPath, session), ledgerFileSessionMD, "x"), 0o700))
			return regenerated(t)
		}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			session := recentSessionName("OxRgP" + string(rune('a'+i)))
			f.publishSession(t, session, "Unusable input")
			dir := tt.setup(t, session)

			ok, err := prepareRegeneratedArtifacts(f.projectRoot, f.ledgerPath, session, dir, []string{ledgerFileSessionMD})

			require.ErrorContains(t, err, tt.wantErr)
			assert.False(t, ok)
			assert.Empty(t, f.staged(t))
		})
	}
}

func TestRegenerateArtifactsInto_TracksCurrentOutputs(t *testing.T) {
	for _, state := range []string{"missing", "malformed", "unreadable", "valid"} {
		t.Run(state, func(t *testing.T) {
			sourceDir, outDir := t.TempDir(), t.TempDir()
			summaryPath := filepath.Join(sourceDir, "summary.json")
			switch state {
			case "malformed":
				require.NoError(t, os.WriteFile(summaryPath, []byte("{"), 0o600))
			case "unreadable":
				require.NoError(t, os.Mkdir(summaryPath, 0o700))
			case "valid":
				require.NoError(t, os.WriteFile(summaryPath, []byte(`{"summary":"Current shared summary"}`), 0o600))
			}
			cachedSummary := filepath.Join(outDir, ledgerFileSummaryMD)
			require.NoError(t, os.WriteFile(cachedSummary, []byte("Stale confidential prose\n"), 0o600))
			raw := &session.StoredSession{
				Meta:    &session.StoreMeta{Version: "1"},
				Entries: []map[string]any{{"type": "user", "content": "Current transcript"}},
			}

			files, err := regenerateArtifactsInto(sourceDir, outDir, raw)

			require.NoError(t, err)
			want := []string{ledgerFileSessionMD}
			if state == "valid" {
				want = append(want, ledgerFileSummaryMD)
				data, err := os.ReadFile(cachedSummary)
				require.NoError(t, err)
				assert.Contains(t, string(data), "Current shared summary")
				assert.NotContains(t, string(data), "Stale confidential prose")
			} else {
				assert.NoFileExists(t, cachedSummary)
			}
			assert.Equal(t, want, files)
		})
	}
}

func TestRegenerateArtifactsInto_FailsWhenStaleSummaryCannotBeRemoved(t *testing.T) {
	outDir := t.TempDir()
	// A nonempty directory fails removal even when tests run as root.
	blocked := filepath.Join(outDir, ledgerFileSummaryMD)
	require.NoError(t, os.Mkdir(blocked, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(blocked, "old"), nil, 0o600))

	files, err := regenerateArtifactsInto(t.TempDir(), outDir, &session.StoredSession{})

	require.ErrorContains(t, err, "remove old summary")
	assert.Empty(t, files)
	assert.NoFileExists(t, filepath.Join(outDir, ledgerFileSessionMD), "cleanup must precede generation")
}

// Unusable directories and indexes fail with an error instead of being skipped.
func TestRegenerateHelpers_ReportUnusablePaths(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	_, err := regenerateArtifactsInto(t.TempDir(), filepath.Join(blocked, "out"), &session.StoredSession{})
	require.ErrorContains(t, err, "create")

	corrupt := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(corrupt, "meta.json"), []byte("{"), 0o600))
	require.ErrorContains(t, revertRegeneratedRefs(corrupt, map[string]lfs.FileRef{}, nil), "revert meta.json LFS refs")

	notRepo := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(notRepo))
	_, err = ledgerIndexEntries(notRepo, []string{"meta.json"})
	require.ErrorContains(t, err, "read Ledger index")
	restoreLedgerIndex(notRepo, []string{"meta.json"}, nil) // logs and returns

	repo := t.TempDir()
	runGit(t, repo, "init", "-q")
	restoreLedgerIndex(repo, []string{"meta.json"}, []byte("not an index entry\x00"))
	assert.Empty(t, runGit(t, repo, "ls-files", "--stage"), "a bad prior entry must not be written")
}

// A batch naming a session that is not on disk fails at git add and stages nothing.
func TestCommitAndPushLedgerBatch_FailedAddStagesNothing(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	f.publishSession(t, recentSessionName("OxRgnQ"), "Already published")

	err := commitAndPushLedgerBatch(f.ledgerPath, "session: regenerate 1 sessions", []string{recentSessionName("OxRgnR")})

	require.ErrorContains(t, err, "git add")
	assert.Empty(t, f.staged(t))
}

// A legacy session that tracks plain session.md in git publishes the
// regenerated one as a pointer; git keeps the old copy.
// Failure prevented: the pointer guard refused to replace the committed plain
// file, so regenerating any pre-LFS session failed.
func TestRegenerateSession_ReplacesCommittedPlainArtifact(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnS")
	f.publishSession(t, name, "Migrate the legacy session")
	commitLegacySessionMD(t, f, name)
	store := f.newStore(t)

	silenceStdout(t, func() { require.NoError(t, regenerateSingleSessionArtifacts(store, f.projectRoot, name)) })

	assert.Contains(t, f.remoteSessionMD(t, name), "Migrate the legacy session")
	assert.Empty(t, runGit(t, f.ledgerPath, "status", "--porcelain", "--", "sessions"))
}

// Plain content that differs from HEAD is never removed to make way for a pointer.
func TestSetAsideCommittedArtifacts_KeepsUncommittedContent(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnT")
	f.publishSession(t, name, "Keep my edit")
	sessionDir := filepath.Join(f.ledgerPath, "sessions", name)
	edited := filepath.Join(sessionDir, ledgerFileSessionMD)
	require.NoError(t, os.WriteFile(edited, []byte("# uncommitted edit\n"), 0o644))

	setAside, err := setAsideCommittedArtifacts(sessionDir, map[string]lfs.FileRef{
		ledgerFileSessionMD: lfs.NewFileRef([]byte("new")), ledgerFileRaw: lfs.NewFileRef([]byte("new")), "missing.md": {},
	})

	require.NoError(t, err)
	assert.Empty(t, setAside.files)
	body, err := os.ReadFile(edited)
	require.NoError(t, err)
	assert.Equal(t, "# uncommitted edit\n", string(body))
}

// A restore that cannot write reports the file it lost.
func TestCommittedArtifacts_RestoreReportsFailure(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	err := committedArtifacts{dir: blocked, files: map[string]committedArtifact{ledgerFileSessionMD: {perm: 0o644}}}.restore()
	require.ErrorContains(t, err, "restore "+ledgerFileSessionMD)
}

// A legacy file with a staged edit is not removed, even when its worktree copy
// matches HEAD: git add would replace the staged edit with the pointer.
func TestSetAsideCommittedArtifacts_KeepsStagedEdit(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnU")
	f.publishSession(t, name, "Keep my staged edit")
	sessionDir := commitLegacySessionMD(t, f, name)
	path := filepath.Join(sessionDir, ledgerFileSessionMD)
	require.NoError(t, os.WriteFile(path, []byte("# staged edit\n"), 0o644))
	runGit(t, f.ledgerPath, "add", filepath.Join("sessions", name, ledgerFileSessionMD))
	require.NoError(t, os.WriteFile(path, []byte(legacyPlainSessionMD), 0o644))

	setAside, err := setAsideCommittedArtifacts(sessionDir, map[string]lfs.FileRef{ledgerFileSessionMD: lfs.NewFileRef([]byte("new"))})

	require.NoError(t, err)
	assert.Empty(t, setAside.files)
	assert.FileExists(t, path)
}

// A restore never overwrites a file another writer created since.
func TestCommittedArtifacts_RestoreKeepsNewerFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ledgerFileSessionMD)
	require.NoError(t, os.WriteFile(path, []byte("newer\n"), 0o600))

	require.NoError(t, committedArtifacts{dir: dir, files: map[string]committedArtifact{
		ledgerFileSessionMD: {data: []byte("older\n"), perm: 0o644},
		ledgerFileSummaryMD: {data: []byte("restored\n"), perm: 0o644},
	}}.restore())

	body, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "newer\n", string(body))
	body, err = os.ReadFile(filepath.Join(dir, ledgerFileSummaryMD))
	require.NoError(t, err)
	assert.Equal(t, "restored\n", string(body))
}

// An edit hidden from git diff by assume-unchanged is still an edit.
func TestSetAsideCommittedArtifacts_KeepsAssumeUnchangedEdit(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnV")
	f.publishSession(t, name, "Keep my hidden edit")
	sessionDir := commitLegacySessionMD(t, f, name)
	runGit(t, f.ledgerPath, "update-index", "--assume-unchanged", filepath.Join("sessions", name, ledgerFileSessionMD))
	path := filepath.Join(sessionDir, ledgerFileSessionMD)
	require.NoError(t, os.WriteFile(path, []byte("# hidden edit\n"), 0o644))

	setAside, err := setAsideCommittedArtifacts(sessionDir, map[string]lfs.FileRef{ledgerFileSessionMD: lfs.NewFileRef([]byte("new"))})

	require.NoError(t, err)
	assert.Empty(t, setAside.files)
	assert.FileExists(t, path)
}

// A cached raw.jsonl that predates a synced redaction must not feed the
// published session.md: regenerate rehydrates the redacted transcript first.
func TestRegenerateSession_RehydratesStaleCachedTranscript(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnW")
	f.publishSession(t, name, "token is [REDACTED]")
	cachedRaw := filepath.Join(ledgerSessionCacheDir(f.ledgerPath, name), ledgerFileRaw)
	redacted, err := os.ReadFile(cachedRaw)
	require.NoError(t, err)
	stale := bytes.Replace(redacted, []byte("[REDACTED]"), []byte("hunter2-secret"), 1)
	require.NotEqual(t, redacted, stale)
	require.NoError(t, os.WriteFile(cachedRaw, stale, 0o600))

	require.NoError(t, regenerateSingleSessionArtifacts(f.newStore(t), f.projectRoot, name))

	md := f.remoteSessionMD(t, name)
	assert.Contains(t, md, "[REDACTED]")
	assert.NotContains(t, md, "hunter2-secret")
	cached, err := os.ReadFile(cachedRaw)
	require.NoError(t, err)
	assert.Equal(t, redacted, cached, "the stale cache must be replaced with the meta.json object")
	kept, err := os.ReadFile(cachedRaw + ".stale-" + lfs.ComputeOID(stale)[:12])
	require.NoError(t, err, "the stale cache must be moved aside, not deleted")
	assert.Equal(t, stale, kept)
}

func TestRegenerateSessionRedact_RedactsNestedAgentSummaryAndUnknownFields(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnNested")
	f.publishSession(t, name, "Review architecture")
	sessionsDir := filepath.Join(f.ledgerPath, "sessions")
	sessionDir := filepath.Join(sessionsDir, name)
	summaryPath := filepath.Join(sessionDir, "summary.json")

	const phrase = "confidential-project-zephyr"
	const nestedSecret = "ghp_1234567890abcdef1234567890abcdef1234"
	summaryJSON := []byte(`{
  "title": "Architecture",
  "summary": "Discussed ` + phrase + `",
  "agent_summary": {
    "decisions": [
      {"what": "Rotate token", "why": "Found ` + nestedSecret + ` in config"}
    ]
  },
  "custom_extra": "preserve-me"
}`)
	require.NoError(t, os.WriteFile(summaryPath, summaryJSON, 0o600))
	runGit(t, f.ledgerPath, "add", "sessions")
	runGit(t, f.ledgerPath, "commit", "--no-verify", "-q", "-m", "add nested summary")
	runGit(t, f.ledgerPath, "push", "-q", "origin", "HEAD")

	redactor := session.NewRedactorWithPatterns([]session.SecretPattern{
		{Name: "phrase", Pattern: regexp.MustCompile(phrase), Redact: "[REDACTED]"},
	})

	result, err := regenerateSessionRedact(f.projectRoot, f.ledgerPath, sessionsDir, name, redactor, false, false)
	require.NoError(t, err)
	assert.False(t, result.Skipped)

	remoteSummary := runGit(t, f.barePath, "show", "HEAD:sessions/"+name+"/summary.json")
	assert.NotContains(t, remoteSummary, phrase)
	assert.NotContains(t, remoteSummary, nestedSecret)
	assert.Contains(t, remoteSummary, "preserve-me")
}

func TestRegenerateSessionRedact_SuppressesCommandOutputInMarkdown(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnCmdOut")
	f.publishSession(t, name, "placeholder")
	sessionsDir := filepath.Join(f.ledgerPath, "sessions")
	sessionDir := filepath.Join(sessionsDir, name)

	// Legacy raw.jsonl containing an env command output that RawWriter suppresses
	// by command context (not by secret pattern) plus a phrase matching a custom rule.
	const phrase = "confidential-project-vega"
	const envSecret = "INTERNAL_CUSTOM_VAR=alpha-beta-gamma-not-a-token"
	legacyRaw := strings.Join([]string{
		`{"type":"header","metadata":{"version":"1","agent_type":"claude-code","username":"Devon"}}`,
		`{"type":"user","content":"Check ` + phrase + `"}`,
		`{"type":"tool","tool_name":"Bash","tool_input":"{\"command\":\"printenv\"}","tool_output":"` + envSecret + `"}`,
	}, "\n") + "\n"
	rawBytes := []byte(legacyRaw)
	rawRef := lfs.NewFileRef(rawBytes)
	f.store.mu.Lock()
	f.store.objects[rawRef.BareOID()] = rawBytes
	f.store.mu.Unlock()
	meta, err := lfs.ReadSessionMeta(sessionDir)
	require.NoError(t, err)
	meta.Files[ledgerFileRaw] = rawRef
	require.NoError(t, lfs.WriteSessionMetaOnly(sessionDir, meta))
	_, err = lfs.WritePointerFiles(sessionDir, lfs.AssertUploadedManifest(map[string]lfs.FileRef{ledgerFileRaw: rawRef}))
	require.NoError(t, err)
	runGit(t, f.ledgerPath, "add", "sessions")
	runGit(t, f.ledgerPath, "commit", "--no-verify", "-q", "-m", "legacy session with printenv")
	runGit(t, f.ledgerPath, "push", "-q", "origin", "HEAD")

	redactor := session.NewRedactorWithPatterns([]session.SecretPattern{
		{Name: "phrase", Pattern: regexp.MustCompile(phrase), Redact: "[REDACTED]"},
	})

	result, err := regenerateSessionRedact(f.projectRoot, f.ledgerPath, sessionsDir, name, redactor, false, false)
	require.NoError(t, err)
	assert.False(t, result.Skipped)

	md := f.remoteSessionMD(t, name)
	assert.NotContains(t, md, phrase)
	assert.NotContains(t, md, envSecret, "session.md must not expose command output suppressed by RawWriter")
}

func TestRegenerateSessionRedact_RestoresSummaryPermissionsOnFailure(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnPerm")
	f.publishSession(t, name, "Normal prompt")
	sessionsDir := filepath.Join(f.ledgerPath, "sessions")
	sessionDir := filepath.Join(sessionsDir, name)
	summaryPath := filepath.Join(sessionDir, "summary.json")

	const phrase = "private-summary-secret"
	require.NoError(t, os.WriteFile(summaryPath, []byte(`{"summary":"`+phrase+`"}`), 0o600))
	require.NoError(t, os.Chmod(summaryPath, 0o600))

	mdPath := filepath.Join(sessionDir, ledgerFileSessionMD)
	require.NoError(t, os.Remove(mdPath))
	require.NoError(t, os.Mkdir(mdPath, 0o700))

	redactor := session.NewRedactorWithPatterns([]session.SecretPattern{
		{Name: "phrase", Pattern: regexp.MustCompile(phrase), Redact: "[REDACTED]"},
	})

	_, err := regenerateSessionRedact(f.projectRoot, f.ledgerPath, sessionsDir, name, redactor, false, false)
	require.Error(t, err)

	info, err := os.Stat(summaryPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "restored summary.json must preserve original private permissions")
}

func TestRedactSummaryJSON_EdgeCases(t *testing.T) {
	redactor := session.NewRedactor()

	// Missing file returns error.
	changed, err := redactSummaryJSON(filepath.Join(t.TempDir(), "missing.json"), redactor)
	require.Error(t, err)
	assert.False(t, changed)

	// Directory fails ReadFile.
	changed, err = redactSummaryJSON(t.TempDir(), redactor)
	require.Error(t, err)
	assert.False(t, changed)

	// JSON null is rejected as non-object.
	nullPath := filepath.Join(t.TempDir(), "summary.json")
	require.NoError(t, os.WriteFile(nullPath, []byte("null"), 0o600))
	changed, err = redactSummaryJSON(nullPath, redactor)
	require.ErrorContains(t, err, "expected JSON object")
	assert.False(t, changed)

	// Malformed JSON returns parse error.
	badPath := filepath.Join(t.TempDir(), "summary.json")
	require.NoError(t, os.WriteFile(badPath, []byte("{"), 0o600))
	changed, err = redactSummaryJSON(badPath, redactor)
	require.ErrorContains(t, err, "parse summary.json")
	assert.False(t, changed)
}

// A redaction rule matching a summary.json schema key (such as "plan" in
// "final_plan") must redact matched text inside values without renaming the
// schema key and dropping the section from regenerated summary.md.
func TestRegenerateSessionRedact_PreservesSummarySchemaKeysMatchingRule(t *testing.T) {
	f := newRegenerateLedgerFixture(t)
	name := recentSessionName("OxRgnKey")
	f.publishSession(t, name, "Discuss rollout steps")
	sessionsDir := filepath.Join(f.ledgerPath, "sessions")
	sessionDir := filepath.Join(sessionsDir, name)

	summaryJSON := `{
  "title": "Rollout session",
  "summary": "Prepared rollout steps.",
  "final_plan": "Review the plan, then rotate the staging certificate.",
  "agent_summary": {
    "decisions": [
      {"what": "Follow the plan carefully", "why": "avoid outage"}
    ]
  }
}`
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "summary.json"), []byte(summaryJSON), 0o600))

	redactor := session.NewRedactorWithPatterns([]session.SecretPattern{
		{Name: "plan_word", Pattern: regexp.MustCompile(`plan`), Redact: "[REDACTED]"},
	})

	result, err := regenerateSessionRedact(f.projectRoot, f.ledgerPath, sessionsDir, name, redactor, false, false)
	require.NoError(t, err)
	assert.False(t, result.Skipped)

	updatedSummary, err := os.ReadFile(filepath.Join(sessionDir, "summary.json"))
	require.NoError(t, err)
	assert.Contains(t, string(updatedSummary), `"final_plan": "Review the [REDACTED], then rotate the staging certificate."`)
	assert.Contains(t, string(updatedSummary), `"what": "Follow the [REDACTED] carefully"`)

	summaryPointer := runGit(t, f.barePath, "show", "HEAD:sessions/"+name+"/"+ledgerFileSummaryMD)
	summaryOID, _, err := lfs.ParsePointer(summaryPointer + "\n")
	require.NoError(t, err)
	summaryMD := string(f.store.object(summaryOID))
	assert.Contains(t, summaryMD, "then rotate the staging certificate.", "unmatched text in final_plan must survive Markdown regeneration")
	assert.NotContains(t, summaryMD, "Review the plan")
}

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSessionFinalize_ConcurrentDaemonRebaseOverDraft reproduces the race
// where a session with a published draft stops while a remote commit lands
// (e.g. the server's live-capture source pointer publish) and the daemon runs
// `git pull --rebase --autostash` mid-finalize.
//
// Failure prevented: a standalone `session-draft: supersede` commit left in
// HEAD before uploadLFS causes the daemon rebase to check out upstream (draft
// meta.json) and replay the supersede deletion over the finalized meta.json,
// making `git add` fail and falsely warning "LFS upload failed".
func TestSessionFinalize_ConcurrentDaemonRebaseOverDraft(t *testing.T) {
	f := newDraftLedgerFixture(t)
	const sessionName = "2026-01-01T00-00-testuser-OxRace1"

	// Publish a draft placeholder and push it, plus a server-authored draft-era
	// artifact that finalize will not produce (to verify atomic cleanup).
	f.publish(t, sessionName, 2)
	f.push(t)

	other := cloneBare(t, f.barePath)
	otherDir := filepath.Join(other, "sessions", sessionName)
	require.NoError(t, os.MkdirAll(otherDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(otherDir, "summary.html"),
		[]byte("<h1>SERVER_DRAFT_ARTIFACT</h1>"), 0o644))
	runGit(t, other, "add", "-A")
	runGit(t, other, "commit", "--no-verify", "-m", "server: summarize draft")
	runGit(t, other, "push")
	runGit(t, f.ledgerPath, "pull", "--rebase", "--autostash")
	require.FileExists(t, filepath.Join(f.ledgerPath, "sessions", sessionName, "summary.html"))

	// Server pushes another commit (analogous to "Publish session ses_... (source pointer)")
	// plus another draft-era file arriving mid-upload while the remote still tracks the draft.
	require.NoError(t, os.WriteFile(filepath.Join(other, "server-pointer.txt"), []byte("pointer\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(otherDir, "draft-extra.html"), []byte("<h1>LATE_DRAFT</h1>"), 0o644))
	runGit(t, other, "add", "-A")
	runGit(t, other, "commit", "--no-verify", "-m", "Publish session "+draftTestSessionID+" (source pointer)")
	runGit(t, other, "push")

	// Prepare local recording cache for the stop.
	cacheDir := filepath.Join(t.TempDir(), sessionName)
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	rawContent := []byte(`{"type":"header","metadata":{"agent_id":"OxDraft","session_id":"` + draftTestSessionID + `"}}` + "\n" +
		`{"type":"user","content":"fix the race"}` + "\n" +
		`{"type":"assistant","content":"done"}` + "\n" +
		`{"type":"footer","entry_count":2}` + "\n")
	rawPath := filepath.Join(cacheDir, ledgerFileRaw)
	require.NoError(t, os.WriteFile(rawPath, rawContent, 0o600))

	result := &agentSessionResult{
		RawPath:     rawPath,
		EntryCount:  2,
		SessionName: sessionName,
		Summary:     "Fixed mid-finalize draft rebase race",
	}
	state := &session.RecordingState{
		AgentID:     "OxDraft",
		AdapterName: "claude-code",
		SessionID:   draftTestSessionID,
		SessionPath: cacheDir,
		StartedAt:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Title:       "Fix draft rebase race",
	}
	refs := map[string]lfs.FileRef{ledgerFileRaw: lfs.NewFileRef(rawContent)}

	var calls []string
	effects := scriptedSessionUploadEffects(&calls, refs, "")
	effects.commitInitialMeta = commitAndPushLedgerWithMeta
	effects.uploadLFS = func(_, sessionDir string) (map[string]lfs.FileRef, error) {
		calls = append(calls, "upload_lfs")

		// Finalize must not leave a standalone `session-draft: supersede` commit
		// in HEAD before LFS upload completes.
		unpushed := runGit(t, f.ledgerPath, "log", "--format=%s", "@{upstream}..HEAD")
		assert.NotContains(t, unpushed, "session-draft: supersede",
			"finalize must not leave a standalone supersede commit for a daemon rebase to replay")

		// Simulate the daemon's sync pull running mid-upload.
		runGit(t, f.ledgerPath, "pull", "--rebase", "--autostash")

		return refs, nil
	}

	err := uploadSessionToLedgerWithEffects(f.projectRoot, result, state, f.ledgerPath, sessionName, effects)
	require.NoError(t, err)

	// Verify terminal state in a fresh clone from the bare remote.
	fresh := cloneBare(t, f.barePath)
	freshDir := filepath.Join(fresh, "sessions", sessionName)
	freshMeta, err := lfs.ReadSessionMeta(freshDir)
	require.NoError(t, err)
	assert.False(t, freshMeta.IsDraft(), "finalized meta must not be a draft")
	assert.Equal(t, draftTestSessionID, freshMeta.SessionID, "draft SessionID must be preserved")
	assert.Equal(t, refs[ledgerFileRaw], freshMeta.Files[ledgerFileRaw])
	assert.True(t, lfs.IsPointerFile(filepath.Join(freshDir, ledgerFileRaw)))

	// Conservation law: both pre-existing and mid-upload draft-era server artifacts must be gone.
	inTree := map[string]bool{}
	for _, p := range remoteTree(t, f.barePath) {
		if rel, ok := strings.CutPrefix(p, "sessions/"+sessionName+"/"); ok {
			inTree[rel] = true
		}
	}
	assert.Equal(t, map[string]bool{"meta.json": true, "raw.jsonl": true}, inTree,
		"draft-era server artifacts must be removed atomically with the finalized commit")

	// History must contain no standalone supersede commit.
	allSubjects := runGit(t, fresh, "log", "--format=%s")
	assert.NotContains(t, allSubjects, "session-draft: supersede",
		"draft deletion must land atomically in the session commit, not as a standalone supersede commit")

	// Local worktree must be clean (no leftover untracked draft-era files).
	assert.Empty(t, runGit(t, f.ledgerPath, "status", "--porcelain", "--", "sessions/"+sessionName),
		"stale draft artifacts must be removed from worktree after atomic commit")
}

// TestSessionFinalize_MetaVanishedDuringUploadStillSucceeds verifies that even
// if an external rebase or concurrent process deletes or reverts meta.json
// during uploadLFS, finalize restores it from the in-memory metadata instead of
// failing with "session metadata disappeared during upload" or git add ENOENT.
func TestSessionFinalize_MetaVanishedDuringUploadStillSucceeds(t *testing.T) {
	for _, mode := range []string{"deleted_during_upload", "reverted_to_draft_during_upload"} {
		t.Run(mode, func(t *testing.T) {
			f := newDraftLedgerFixture(t)
			sessionName := "2026-01-01T00-00-testuser-OxVanish-" + mode

			cacheDir := filepath.Join(t.TempDir(), sessionName)
			require.NoError(t, os.MkdirAll(cacheDir, 0o755))
			rawContent := []byte(`{"type":"header","metadata":{"agent_id":"OxDraft","session_id":"` + draftTestSessionID + `"}}` + "\n" +
				`{"type":"user","content":"hello"}` + "\n" +
				`{"type":"footer","entry_count":1}` + "\n")
			rawPath := filepath.Join(cacheDir, ledgerFileRaw)
			require.NoError(t, os.WriteFile(rawPath, rawContent, 0o600))

			result := &agentSessionResult{
				RawPath:     rawPath,
				EntryCount:  1,
				SessionName: sessionName,
				Summary:     "Resilient finalize",
			}
			state := &session.RecordingState{
				AgentID:     "OxDraft",
				AdapterName: "claude-code",
				SessionID:   draftTestSessionID,
				SessionPath: cacheDir,
				StartedAt:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				Title:       "Resilient finalize",
			}
			refs := map[string]lfs.FileRef{ledgerFileRaw: lfs.NewFileRef(rawContent)}

			var calls []string
			effects := scriptedSessionUploadEffects(&calls, refs, "")
			effects.commitInitialMeta = commitAndPushLedgerWithMeta
			effects.uploadLFS = func(_, sessionDir string) (map[string]lfs.FileRef, error) {
				calls = append(calls, "upload_lfs")
				switch mode {
				case "deleted_during_upload":
					require.NoError(t, os.Remove(filepath.Join(sessionDir, "meta.json")))
				case "reverted_to_draft_during_upload":
					require.NoError(t, lfs.WriteSessionMetaOnly(sessionDir, &lfs.SessionMeta{
						Version:     "1.0",
						SessionName: sessionName,
						SessionID:   draftTestSessionID,
						Draft:       true,
					}))
				}
				return refs, nil
			}

			err := uploadSessionToLedgerWithEffects(f.projectRoot, result, state, f.ledgerPath, sessionName, effects)
			require.NoError(t, err)

			fresh := cloneBare(t, f.barePath)
			freshMeta, err := lfs.ReadSessionMeta(filepath.Join(fresh, "sessions", sessionName))
			require.NoError(t, err)
			assert.False(t, freshMeta.IsDraft())
			assert.Equal(t, draftTestSessionID, freshMeta.SessionID)
			assert.Equal(t, refs[ledgerFileRaw], freshMeta.Files[ledgerFileRaw])
		})
	}
}

// TestCommitAndPushLedgerWithMeta_RestoresVanishedOrRevertedMeta verifies the
// exact crash point from sageox/ox#2400: meta.json is deleted (or reverted to
// a draft placeholder, or the whole session dir is removed) between
// WritePointerFiles and commitAndPushLedger acquiring the repo lock.
//
// Failure prevented: `git add` fails with "pathspec '.../meta.json' did not
// match any files" even though LFS upload already succeeded and in-memory meta
// is still available.
func TestCommitAndPushLedgerWithMeta_RestoresVanishedOrRevertedMeta(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(t *testing.T, sessionDir, sessionName string)
	}{
		{
			name: "meta.json deleted before git add",
			corrupt: func(t *testing.T, sessionDir, _ string) {
				require.NoError(t, os.Remove(filepath.Join(sessionDir, "meta.json")))
			},
		},
		{
			name: "meta.json reverted to draft before git add",
			corrupt: func(t *testing.T, sessionDir, sessionName string) {
				require.NoError(t, lfs.WriteSessionMetaOnly(sessionDir, &lfs.SessionMeta{
					Version:     "1.0",
					SessionName: sessionName,
					SessionID:   draftTestSessionID,
					Draft:       true,
				}))
			},
		},
		{
			name: "entire session dir removed before git add",
			corrupt: func(t *testing.T, sessionDir, _ string) {
				require.NoError(t, os.RemoveAll(sessionDir))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDraftLedgerFixture(t)
			sessionName := "2026-01-01T00-00-testuser-OxRestore"
			sessionDir := filepath.Join(f.ledgerPath, "sessions", sessionName)
			require.NoError(t, os.MkdirAll(sessionDir, 0o755))

			rawRef := lfs.NewFileRef([]byte(`{"type":"user","content":"hi"}` + "\n"))
			meta := &lfs.SessionMeta{
				Version:     "1.0",
				SessionName: sessionName,
				SessionID:   draftTestSessionID,
				AgentID:     "OxDraft",
				AgentType:   "claude-code",
				CreatedAt:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				Title:       "Recovered meta",
				EntryCount:  1,
				Files:       map[string]lfs.FileRef{ledgerFileRaw: rawRef},
			}
			require.NoError(t, lfs.WriteSessionMetaOnly(sessionDir, meta))
			require.NoError(t, ensureSessionsGitignore(filepath.Join(f.ledgerPath, "sessions")))
			_, err := lfs.WritePointerFiles(sessionDir, lfs.AssertUploadedManifest(meta.Files))
			require.NoError(t, err)

			// Simulate a concurrent rebase wiping or reverting meta.json right
			// before commitAndPushLedgerWithMeta takes the repo lock.
			tc.corrupt(t, sessionDir, sessionName)

			require.NoError(t, commitAndPushLedgerWithMeta(f.ledgerPath, sessionName, meta))

			fresh := cloneBare(t, f.barePath)
			freshDir := filepath.Join(fresh, "sessions", sessionName)
			freshMeta, err := lfs.ReadSessionMeta(freshDir)
			require.NoError(t, err)
			assert.False(t, freshMeta.IsDraft())
			assert.Equal(t, draftTestSessionID, freshMeta.SessionID)
			assert.Equal(t, "Recovered meta", freshMeta.Title)
			assert.Equal(t, rawRef, freshMeta.Files[ledgerFileRaw])
			assert.True(t, lfs.IsPointerFile(filepath.Join(freshDir, ledgerFileRaw)))
		})
	}
}

// TestRetrySessionUpload_ConcurrentDaemonRebaseOverDraft verifies the doctor
// retry finalize path also avoids standalone `session-draft: supersede` commits
// and atomically removes draft-era artifacts on commit.
func TestRetrySessionUpload_ConcurrentDaemonRebaseOverDraft(t *testing.T) {
	f := newDraftLedgerFixture(t)
	const sessionName = "2026-01-01T00-00-testuser-OxRetryRace"

	f.publish(t, sessionName, 2)
	f.push(t)

	other := cloneBare(t, f.barePath)
	otherDir := filepath.Join(other, "sessions", sessionName)
	require.NoError(t, os.MkdirAll(otherDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(otherDir, "summary.html"),
		[]byte("<h1>DRAFT_SUMMARY</h1>"), 0o644))
	runGit(t, other, "add", "-A")
	runGit(t, other, "commit", "--no-verify", "-m", "server: summarize draft")
	runGit(t, other, "push")
	runGit(t, f.ledgerPath, "pull", "--rebase", "--autostash")

	require.NoError(t, os.WriteFile(filepath.Join(other, "pointer.txt"), []byte("ptr\n"), 0o644))
	runGit(t, other, "add", "pointer.txt")
	runGit(t, other, "commit", "--no-verify", "-m", "Publish session "+draftTestSessionID+" (source pointer)")
	runGit(t, other, "push")

	cacheDir := filepath.Join(t.TempDir(), sessionName)
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	rawContent := []byte(`{"type":"header","metadata":{"agent_id":"OxDraft","session_id":"` + draftTestSessionID + `"}}` + "\n" +
		`{"type":"user","content":"retry me"}` + "\n" +
		`{"type":"footer","entry_count":1}` + "\n")
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, ledgerFileRaw), rawContent, 0o600))

	orphan := orphanedSession{
		SessionName: sessionName,
		CachePath:   cacheDir,
		Meta: &session.StoreMeta{
			SessionID: draftTestSessionID,
			AgentID:   "OxDraft",
			AgentType: "claude-code",
			Username:  "testuser",
			CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		EntryCount: 1,
	}
	refs := map[string]lfs.FileRef{ledgerFileRaw: lfs.NewFileRef(rawContent)}

	var calls []string
	effects := scriptedSessionUploadEffects(&calls, refs, "")
	effects.commitRetryMeta = commitAndPushLedgerWithExtrasAndMeta
	effects.uploadLFS = func(_, _ string) (map[string]lfs.FileRef, error) {
		calls = append(calls, "upload_lfs")
		unpushed := runGit(t, f.ledgerPath, "log", "--format=%s", "@{upstream}..HEAD")
		assert.NotContains(t, unpushed, "session-draft: supersede")
		runGit(t, f.ledgerPath, "pull", "--rebase", "--autostash")
		return refs, nil
	}

	require.NoError(t, retrySessionUploadWithEffects(f.projectRoot, f.ledgerPath, orphan, effects))

	fresh := cloneBare(t, f.barePath)
	freshMeta, err := lfs.ReadSessionMeta(filepath.Join(fresh, "sessions", sessionName))
	require.NoError(t, err)
	assert.False(t, freshMeta.IsDraft())
	assert.Equal(t, draftTestSessionID, freshMeta.SessionID)
	assert.NotContains(t, remoteTree(t, f.barePath), "sessions/"+sessionName+"/summary.html")
	assert.NotContains(t, runGit(t, fresh, "log", "--format=%s"), "session-draft: supersede")
}

// TestReportSessionUploadFailure_DistinguishesLedgerCommitFromLFS verifies that
// staging/commit/push failures are reported as Ledger commit failures rather
// than "LFS upload failed", and tell the caller when the daemon retries on its
// own (sageox/ox#2400).
func TestReportSessionUploadFailure_DistinguishesLedgerCommitFromLFS(t *testing.T) {
	projectRoot := t.TempDir()
	commitErr := &ledgerCommitError{err: errors.New("git add failed: pathspec 'meta.json' did not match any files")}
	lfsErr := errors.New("LFS upload: HTTP 503 service unavailable")
	authErr := errors.New("LFS upload: HTTP 401 unauthorized")

	for _, tc := range []struct {
		name           string
		err            error
		daemonRetries  bool
		wantStderr     []string
		forbidStderr   []string
		wantWarning    []string
		forbidWarning  []string
		wantDoctorMark bool
	}{
		{
			name:           "ledger commit failure with daemon retry",
			err:            commitErr,
			daemonRetries:  true,
			wantStderr:     []string{"warning: ledger commit failed", "daemon retries automatically", "commit and push:"},
			forbidStderr:   []string{"LFS upload failed"},
			wantWarning:    []string{"ledger commit failed", "daemon will retry automatically"},
			forbidWarning:  []string{"LFS upload failed"},
			wantDoctorMark: true,
		},
		{
			name:           "ledger commit failure without daemon",
			err:            commitErr,
			daemonRetries:  false,
			wantStderr:     []string{"warning: ledger commit failed", "commit and push:"},
			forbidStderr:   []string{"LFS upload failed", "daemon retries automatically"},
			wantWarning:    []string{"ledger commit failed", "ox doctor"},
			forbidWarning:  []string{"daemon will retry"},
			wantDoctorMark: true,
		},
		{
			name:           "LFS upload failure with daemon retry",
			err:            lfsErr,
			daemonRetries:  true,
			wantStderr:     []string{"warning: LFS upload failed", "daemon retries automatically"},
			wantWarning:    []string{"ledger upload failed", "daemon will retry automatically"},
			wantDoctorMark: true,
		},
		{
			name:           "LFS upload failure without daemon",
			err:            lfsErr,
			daemonRetries:  false,
			wantStderr:     []string{"warning: LFS upload failed (session saved locally):"},
			forbidStderr:   []string{"daemon retries automatically"},
			wantWarning:    []string{"ledger upload failed", "ox doctor"},
			wantDoctorMark: true,
		},
		{
			name:           "auth failure",
			err:            authErr,
			daemonRetries:  true,
			wantStderr:     []string{"credentials expired or revoked"},
			forbidStderr:   []string{"LFS upload failed"},
			wantWarning:    []string{"ox doctor"},
			wantDoctorMark: true,
		},
		{
			name:           "read-only repo",
			err:            api.ErrReadOnly,
			daemonRetries:  true,
			wantStderr:     []string{"read-only access"},
			forbidStderr:   []string{"LFS upload failed", "ledger commit failed"},
			wantDoctorMark: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			warning, markDoctor := reportSessionUploadFailure(&stderr, projectRoot, tc.err, tc.daemonRetries)
			assert.Equal(t, tc.wantDoctorMark, markDoctor)
			for _, sub := range tc.wantStderr {
				assert.Contains(t, stderr.String(), sub)
			}
			for _, sub := range tc.forbidStderr {
				assert.NotContains(t, stderr.String(), sub)
			}
			for _, sub := range tc.wantWarning {
				assert.Contains(t, warning, sub)
			}
			for _, sub := range tc.forbidWarning {
				assert.NotContains(t, warning, sub)
			}
			if !tc.wantDoctorMark {
				assert.Empty(t, warning)
			}
		})
	}
}

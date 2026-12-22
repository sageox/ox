package agentwork

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A session held on this machine (session_publishing: manual) is never
// summarized, uploaded, or discarded by the daemon (GH #1093). The E2E proof
// through real CLI stop and the real finalize pass lives in cmd/ox.

const heldTestSession = "2026-10-05T10-00-faridun-OxHeLd"

func newHeldFixture(t *testing.T) cacheFixture {
	t.Helper()
	// keep XDG cache lookups inside the test
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ledgerPath := t.TempDir()
	return cacheFixture{
		ledgerPath: ledgerPath,
		name:       heldTestSession,
		cacheDir:   filepath.Join(ledgerPath, ".sageox", "cache", "sessions", heldTestSession),
	}
}

func hold(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, session.WriteHoldMarker(dir, session.HoldManualPublishing, "test"))
}

func TestDetect_HeldSessionIsLeftAlone(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(t *testing.T, f cacheFixture)
		wantItem bool
	}{
		{"held after a manual stop", func(t *testing.T, f cacheFixture) {
			f.allArtifacts(t)
			hold(t, f.cacheDir)
		}, false},
		{"held copy in another cache location holds this one", func(t *testing.T, f cacheFixture) {
			f.allArtifacts(t)
			dirs := session.HeldSessionDirs(f.ledgerPath)
			require.Greater(t, len(dirs), 1, "an XDG cache location is scanned too")
			hold(t, filepath.Join(dirs[1], f.name))
		}, false},
		{"control: not held", func(t *testing.T, f cacheFixture) {
			f.allArtifacts(t)
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newHeldFixture(t)
			tc.setup(t, f)
			h := NewSessionFinalizeHandlerForTest(slog.New(slog.DiscardHandler))
			items, skips, err := h.detectInDir(filepath.Join(f.ledgerPath, ".sageox", "cache", "sessions"), f.ledgerPath, true)
			require.NoError(t, err)
			assert.Equal(t, tc.wantItem, len(items) == 1)
			assert.Equal(t, !tc.wantItem, skips.held[f.name], "a held session is counted as held")
			assert.Zero(t, skips.total(), "a held session is not a skip anomaly")
		})
	}
}

// Failure prevented: a manual-mode recording whose agent crashed is recovered
// by the daemon, which cannot see the CLI's environment, and published.
func TestDetect_RecoveredManualRecordingIsHeld(t *testing.T) {
	for _, mode := range []string{"manual", "auto"} {
		t.Run(mode, func(t *testing.T) {
			f := newHeldFixture(t)
			f.transcript(t)
			rec, err := json.Marshal(map[string]any{
				"agent_id":        "OxHeLd",
				"started_at":      time.Now().Add(-25 * time.Hour).Format(time.RFC3339),
				"publishing_mode": mode,
			})
			require.NoError(t, err)
			recPath := filepath.Join(f.cacheDir, recordingMarker)
			require.NoError(t, os.WriteFile(recPath, rec, 0o644))

			h := NewSessionFinalizeHandlerForTest(slog.New(slog.DiscardHandler))
			items := detectCacheOnly(t, h, f.ledgerPath)

			assert.NoFileExists(t, recPath, "the stale recording is still reclaimed")
			assert.FileExists(t, filepath.Join(f.cacheDir, "raw.jsonl"), "its transcript stays local")
			if mode == "manual" {
				assert.True(t, session.IsHeld(f.cacheDir), "the recorded mode must survive the marker as a hold")
				assert.Empty(t, items, "a held recovery must not be finalized")
			} else {
				assert.False(t, session.IsHeld(f.cacheDir))
				assert.Len(t, items, 1, "an auto-mode recovery is finalized as before")
			}
		})
	}
}

// Failure prevented: recovery removes .recording.json although the hold could
// not be written, so a later scan finds an unheld session and publishes it.
func TestRecovery_HoldFailureKeepsTheRecordingMarker(t *testing.T) {
	stale := time.Now().Add(-25 * time.Hour)
	entryPoints := []struct {
		name      string
		recording map[string]any
		detect    func(t *testing.T, h *SessionFinalizeHandler, ledgerPath string) []*WorkItem
	}{
		{
			name:      "stale recording scan",
			recording: map[string]any{"agent_id": "OxHeLd", "started_at": stale.Format(time.RFC3339), "publishing_mode": "manual"},
			detect: func(t *testing.T, h *SessionFinalizeHandler, ledgerPath string) []*WorkItem {
				return detectCacheOnly(t, h, ledgerPath)
			},
		},
		{
			name: "orphaned recording of an exited agent",
			recording: map[string]any{"agent_id": "OxHeLd", "started_at": stale.Format(time.RFC3339),
				"stopped_at": stale.Add(time.Hour).Format(time.RFC3339), "publishing_mode": "manual"},
			detect: func(_ *testing.T, h *SessionFinalizeHandler, ledgerPath string) []*WorkItem {
				return h.DetectOrphanedForAgent(ledgerPath, "OxHeLd", 0)
			},
		},
	}
	for _, ep := range entryPoints {
		t.Run(ep.name, func(t *testing.T) {
			f := newHeldFixture(t)
			f.transcript(t)
			rec, err := json.Marshal(ep.recording)
			require.NoError(t, err)
			recPath := filepath.Join(f.cacheDir, recordingMarker)
			require.NoError(t, os.WriteFile(recPath, rec, 0o644))
			orig := writeHoldMarker
			writeHoldMarker = func(string, session.HoldReason, string) error { return errors.New("disk full") }
			t.Cleanup(func() { writeHoldMarker = orig })

			items := ep.detect(t, NewSessionFinalizeHandlerForTest(slog.New(slog.DiscardHandler)), f.ledgerPath)

			assert.FileExists(t, recPath, "until a hold lands, the marker is the only record of the manual choice")
			assert.False(t, session.IsHeld(f.cacheDir))
			assert.Empty(t, items, "a session that could not be held is not finalized")
		})
	}
}

// Failure prevented: recovery cannot read the recorded mode, treats the session
// as auto, and removes .recording.json, the only record of a manual choice.
// The callers keep the marker on any error (TestRecovery_HoldFailure...).
func TestHoldIfRecordedManual_UnknownModeKeepsTheMarker(t *testing.T) {
	cases := []struct {
		name    string
		marker  string // .recording.json content; empty means absent
		wantErr bool
		held    bool
	}{
		{"manual", `{"agent_id":"OxHeLd","publishing_mode":"manual"}`, false, true},
		{"auto", `{"agent_id":"OxHeLd","publishing_mode":"auto"}`, false, false},
		{"unreadable marker", `{not json`, true, false},
		{"marker gone", "", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.marker != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, recordingMarker), []byte(tc.marker), 0o644))
			}
			err := holdIfRecordedManual(dir)
			if tc.wantErr {
				require.ErrorContains(t, err, "read recorded publishing mode")
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.held, session.IsHeld(dir))
		})
	}
}

// Failure prevented: a hold placed after the scan, or an item queued by IPC
// (which never passes the scan), reaches the LLM, LFS, or the discard.
func TestFinalizeEntryPoints_DropHeldItem(t *testing.T) {
	for _, uploadOnly := range []bool{false, true} {
		name := "full finalize"
		if uploadOnly {
			name = "upload-only"
		}
		t.Run(name, func(t *testing.T) {
			f := newHeldFixture(t)
			f.transcript(t)
			h := NewSessionFinalizeHandlerForTest(slog.New(slog.DiscardHandler))
			items := detectCacheOnly(t, h, f.ledgerPath)
			require.Len(t, items, 1, "precondition: unheld local work is queued")
			items[0].Payload.(*SessionFinalizePayload).UploadOnly = uploadOnly

			hold(t, f.cacheDir)

			req, err := h.BuildPrompt(items[0])
			require.NoError(t, err)
			assert.True(t, req.SkipLLM, "no LLM run for a held session")
			require.NoError(t, h.ProcessResult(items[0], &RunResult{}))
			assert.NoFileExists(t, filepath.Join(f.cacheDir, artifactSummJSON))
			assert.FileExists(t, filepath.Join(f.cacheDir, "raw.jsonl"), "a held session is never discarded")
			assert.NoDirExists(t, filepath.Join(f.ledgerPath, "sessions", f.name), "nothing is staged into the Ledger")
		})
	}
}

// projectWithPublishing returns a project root whose saved config sets
// session_publishing, as 'ox config set session_publishing' leaves it.
func projectWithPublishing(t *testing.T, mode string) string {
	t.Helper()
	root := t.TempDir()
	setProjectPublishing(t, root, mode)
	return root
}

func setProjectPublishing(t *testing.T, root, mode string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".sageox", "config.json"),
		[]byte(`{"config_version":"2","session_publishing":"`+mode+`"}`), 0o644))
}

// Failure prevented: with session_publishing: manual saved, a session that no
// stop or recovery held (a cache-only second recording, GH #1077, or one
// stopped before holds existed) is summarized and published by the daemon,
// which went only by holds and recorded modes, unless 'ox doctor' happened to
// hold it first.
func TestDetect_ManualPublishingHoldsUnpublishedSessions(t *testing.T) {
	cases := []struct {
		name     string
		mode     string
		setup    func(t *testing.T, f cacheFixture)
		wantItem bool
		wantHeld bool
	}{
		{"cache only", "manual", func(t *testing.T, f cacheFixture) { f.transcript(t) }, false, true},
		{"only a draft placeholder in the Ledger", "manual", func(t *testing.T, f cacheFixture) {
			f.transcript(t)
			f.ledgerMeta(t, `{"version":"1.0","draft":true}`)
		}, false, true},
		{"published with 'ox session upload', waiting for its summary", "manual", func(t *testing.T, f cacheFixture) {
			f.transcript(t)
			f.ledgerMeta(t, `{"version":"1.0"}`)
			require.NoError(t, session.WriteNeedsSummaryMarker(f.cacheDir, filepath.Join(f.cacheDir, artifactRaw), filepath.Join(f.ledgerPath, "sessions", f.name)))
		}, true, false},
		{"a teammate's download, since removed from the Ledger", "manual", func(t *testing.T, f cacheFixture) {
			f.downloaded(t)
			f.write(t, lfs.DownloadedMarkerFile, "")
		}, false, false},
		{"control: auto", "auto", func(t *testing.T, f cacheFixture) { f.transcript(t) }, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newHeldFixture(t)
			tc.setup(t, f)
			h := NewSessionFinalizeHandlerForTest(slog.New(slog.DiscardHandler))
			h.SetProjectRoot(projectWithPublishing(t, tc.mode))

			items, skips, err := h.detectInDir(filepath.Join(f.ledgerPath, ".sageox", "cache", "sessions"), f.ledgerPath, true)

			require.NoError(t, err)
			assert.Equal(t, tc.wantItem, len(items) == 1, "queued for the LLM and the Ledger")
			assert.Equal(t, tc.wantHeld, session.IsHeld(f.cacheDir), "held on this machine")
			assert.Equal(t, tc.wantHeld, skips.held[f.name], "counted as held")
		})
	}
}

// Failure prevented: an exited AI coworker's recording that says auto (it
// started before the coworker switched to manual) is finalized and published
// by the agent-exit sweep, which went only by the recorded mode.
func TestDetectOrphanedForAgent_ManualPublishingHoldsAnUnpublishedRecording(t *testing.T) {
	stale := time.Now().Add(-25 * time.Hour)
	for _, mode := range []string{"manual", "auto"} {
		t.Run(mode, func(t *testing.T) {
			f := newHeldFixture(t)
			f.transcript(t)
			rec, err := json.Marshal(map[string]any{"agent_id": "OxHeLd", "started_at": stale.Format(time.RFC3339),
				"stopped_at": stale.Add(time.Hour).Format(time.RFC3339), "publishing_mode": "auto"})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(f.cacheDir, recordingMarker), rec, 0o644))
			h := NewSessionFinalizeHandlerForTest(slog.New(slog.DiscardHandler))
			h.SetProjectRoot(projectWithPublishing(t, mode))

			items := h.DetectOrphanedForAgent(f.ledgerPath, "OxHeLd", 0)

			assert.FileExists(t, filepath.Join(f.cacheDir, artifactRaw), "the transcript stays local")
			if mode == "manual" {
				assert.Empty(t, items, "not finalized while publishing is manual")
				assert.True(t, session.IsHeld(f.cacheDir))
				return
			}
			assert.Len(t, items, 1, "control: finalized while publishing is auto")
			assert.False(t, session.IsHeld(f.cacheDir))
		})
	}
}

// Failure prevented: an item queued while publishing was auto (or sent over
// IPC) is summarized and published after the coworker switched to manual.
func TestFinalizeEntryPoints_ManualPublishingDropsUnpublishedItem(t *testing.T) {
	f := newHeldFixture(t)
	f.transcript(t)
	projectRoot := projectWithPublishing(t, "auto")
	h := NewSessionFinalizeHandlerForTest(slog.New(slog.DiscardHandler))
	h.SetProjectRoot(projectRoot)
	items := detectCacheOnly(t, h, f.ledgerPath)
	require.Len(t, items, 1, "precondition: queued while publishing is auto")

	setProjectPublishing(t, projectRoot, "manual")

	req, err := h.BuildPrompt(items[0])
	require.NoError(t, err)
	assert.True(t, req.SkipLLM, "no LLM run once publishing is manual")
	require.NoError(t, h.ProcessResult(items[0], &RunResult{}))
	assert.NoDirExists(t, filepath.Join(f.ledgerPath, "sessions", f.name), "nothing is staged into the Ledger")
	assert.FileExists(t, filepath.Join(f.cacheDir, artifactRaw), "never discarded")
	assert.True(t, session.IsHeld(f.cacheDir), "held, so 'ox session upload' publishes it")
}

// Failure prevented: machine-local state (.upload-retry-pending, found
// committed on a Ledger remote; a .held would hold the session on every
// teammate's machine) is copied into the shared sessions/ tree.
func TestStageSessionInLedger_LeavesDotfilesBehind(t *testing.T) {
	f := newHeldFixture(t)
	runGitCmd(t, f.ledgerPath, "init")
	f.transcript(t)
	f.write(t, "summary.md", "summary")
	for _, local := range []string{".upload-retry-pending", ".needs-summary", ".held", ".tmp-123", ".history-import-456", ".raw-123.jsonl.tmp"} {
		f.write(t, local, "{}")
	}

	payload := &SessionFinalizePayload{SessionDir: f.cacheDir, LedgerPath: f.ledgerPath}
	_, err := NewSessionFinalizeHandler(slog.Default()).stageSessionInLedger(payload, nil)
	require.NoError(t, err)

	dest := filepath.Join(f.ledgerPath, "sessions", f.name)
	assert.FileExists(t, filepath.Join(dest, artifactRaw))
	assert.FileExists(t, filepath.Join(dest, "summary.md"))
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	for _, e := range entries {
		assert.NotEqual(t, '.', rune(e.Name()[0]), "dotfile staged into the Ledger: %s", e.Name())
	}
}

// Failure prevented: a finalize request whose session path ends in "/." named
// "." as the session, so the hold check looked up the wrong name and a held
// session was summarized.
func TestSessionHeldLocally_CleansThePath(t *testing.T) {
	f := newHeldFixture(t)
	hold(t, f.cacheDir)
	for _, dir := range []string{f.cacheDir, f.cacheDir + "/.", f.cacheDir + "/"} {
		assert.True(t, sessionHeldLocally(&SessionFinalizePayload{LedgerPath: f.ledgerPath, SessionDir: dir}), dir)
	}
}

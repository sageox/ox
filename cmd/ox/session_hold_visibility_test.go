package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: one `ox doctor` run publishes a session that an older ox
// stopped in manual mode (no hold yet): the upload retry ran before the step
// that holds such sessions (GH #1093).
func TestDoctor_HoldsUnmarkedManualSessionBeforeRetryingUploads(t *testing.T) {
	f := newDownloadLedgerFixture(t)
	t.Setenv("OX_SESSION_PUBLISHING", "")
	// As installed, the Ledger folder is named after the repo ID: that is how
	// the hold scan finds this repo's XDG cache.
	repoID := filepath.Base(f.ledgerPath)
	require.NoError(t, os.WriteFile(filepath.Join(f.projectRoot, ".sageox", "config.json"),
		[]byte(`{"config_version":"2","repo_id":"`+repoID+`","session_publishing":"manual"}`), 0o644))
	require.Equal(t, config.SessionPublishingManual, config.GetSessionPublishing(f.projectRoot))
	require.Equal(t, repoID, getRepoIDOrDefault(f.projectRoot))
	const name = "2026-10-01T10-00-devon-OxPrEh"
	cacheDir := filepath.Join(session.GetContextPath(getRepoIDOrDefault(f.projectRoot)), "sessions", name)
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	writeTestRawJSONLWithEntries(t, filepath.Join(cacheDir, ledgerFileRaw), 4)
	t.Chdir(f.projectRoot)
	remoteBefore := runGit(t, f.barePath, "rev-parse", "HEAD")

	checkSessionHealth(doctorOptions{})

	assert.Equal(t, remoteBefore, runGit(t, f.barePath, "rev-parse", "HEAD"), "doctor must not publish a manual-mode session")
	assert.True(t, session.IsHeld(cacheDir), "doctor holds it instead")
}

// Failure prevented: in manual mode doctor cannot write a hold (a read-only
// cache folder), drops the error, and its upload retry, which goes by the hold
// marker, publishes the session in the same run.
func TestDoctor_SessionItCannotHoldIsReportedAndNeverUploaded(t *testing.T) {
	f := newDownloadLedgerFixture(t)
	t.Setenv("OX_SESSION_PUBLISHING", "")
	repoID := filepath.Base(f.ledgerPath)
	require.NoError(t, os.WriteFile(filepath.Join(f.projectRoot, ".sageox", "config.json"),
		[]byte(`{"config_version":"2","repo_id":"`+repoID+`","session_publishing":"manual"}`), 0o644))
	const name = "2026-10-01T10-00-devon-OxNoHd"
	cacheDir := filepath.Join(session.GetContextPath(getRepoIDOrDefault(f.projectRoot)), "sessions", name)
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	writeTestRawJSONLWithEntries(t, filepath.Join(cacheDir, ledgerFileRaw), 4)
	t.Chdir(f.projectRoot)
	remoteBefore := runGit(t, f.barePath, "rev-parse", "HEAD")
	origHold := writeSessionHold
	writeSessionHold = func(string, session.HoldReason, string) error { return errors.New("read-only cache folder") }
	t.Cleanup(func() { writeSessionHold = origHold })

	results := checkSessionHealth(doctorOptions{})

	assert.Equal(t, remoteBefore, runGit(t, f.barePath, "rev-parse", "HEAD"), "a session doctor could not hold is never published")
	assert.NoDirExists(t, filepath.Join(f.ledgerPath, "sessions", name), "nothing was copied into the shared tree")
	var held *checkResult
	for i := range results {
		if results[i].name == "held sessions" {
			held = &results[i]
		}
	}
	require.NotNil(t, held, "doctor reports the session")
	assert.True(t, held.warning, "a hold doctor could not write is a warning, not info")
	require.Len(t, held.children, 1)
	assert.Contains(t, held.children[0].message, "read-only cache folder")
}

// Failure prevented: a session that is in the Ledger and also held in a cache
// copy is listed as uploaded. The Ledger row is merged first, and the held
// cache row was dropped together with its hold, in either merge order.
func TestSessionList_HeldCopyOfAPublishedSessionIsListedAsHeld(t *testing.T) {
	const name = "2026-10-05T10-00-devon-OxHdPb"
	ledgerRow := session.SessionInfo{SessionName: name, CreatedAt: time.Now()}
	cacheRow := session.SessionInfo{SessionName: name, Held: true, CreatedAt: time.Now()}
	for _, order := range [][2][]session.SessionInfo{
		{{ledgerRow}, {cacheRow}},
		{{ledgerRow, cacheRow}, nil},
	} {
		merged := mergeSessionSources(order[0], order[1])
		entries := sessionListEntries(merged, map[string]bool{name: true}, "devon")
		require.Len(t, entries, 1)
		assert.Equal(t, string(session.StatusHeld), entries[0].Status)
	}
}

// Failure prevented: an AI coworker running agent doctor is told nothing about
// sessions the coworker keeps on this machine, or is nudged to publish them
// without being asked (GH #1095).
func TestBuildAgentDoctorOutput_ReportsHeldSessionsWithoutPublishing(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git operations")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	projectRoot, ledgerPath := t.TempDir(), t.TempDir()
	runGit(t, projectRoot, "init")
	runGit(t, ledgerPath, "init")
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, ".sageox"), 0o755))
	require.NoError(t, config.SaveLocalConfig(projectRoot, &config.LocalConfig{Ledger: &config.LedgerConfig{Path: ledgerPath}}))
	t.Chdir(projectRoot)

	cache := filepath.Join(ledgerPath, ".sageox", "cache", "sessions")
	mk := func(name string) string {
		dir := filepath.Join(cache, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		writeTestRawJSONLWithEntries(t, filepath.Join(dir, ledgerFileRaw), 2)
		return dir
	}
	const held, waiting = "2026-10-05T09-00-a-OxHeld", "2026-10-05T09-01-a-OxWait"
	require.NoError(t, session.WriteHoldMarker(mk(held), session.HoldManualPublishing, "test"))
	mk(waiting)

	out := buildAgentDoctorOutput("OxTest", projectRoot)

	assert.Equal(t, []string{held}, out.HeldSessions)
	assert.Equal(t, []string{waiting}, out.CacheOnlySessions)
	assert.Contains(t, out.NextSteps,
		"Held on this machine: "+held+". Publish only if the coworker asks: 'ox session upload "+held+"'")
	assert.True(t, session.IsHeld(filepath.Join(cache, held)), "reporting a hold never releases it")
	assert.NoDirExists(t, filepath.Join(ledgerPath, "sessions"), "agent doctor never publishes")

	t.Setenv("OX_SESSION_PUBLISHING", "manual")
	out = buildAgentDoctorOutput("OxTest", projectRoot)
	assert.ElementsMatch(t, []string{held, waiting}, out.HeldSessions)
	assert.Empty(t, out.CacheOnlySessions, "an inferred hold must not also be reported as waiting for the daemon")
	assert.False(t, session.IsHeld(filepath.Join(cache, waiting)), "inspection does not write an inferred hold")
}

// Failure prevented: doctor and status report nothing to do while sessions sit
// unpublished in the cache (GH #1095, #1077), or list one twice, or list a
// published one as waiting.
func TestListUnpublishedCacheSessions(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ledgerPath := t.TempDir()
	cache := filepath.Join(ledgerPath, ".sageox", "cache", "sessions")
	xdg := session.HeldSessionDirs(ledgerPath)[1]
	mk := func(base, name string) string {
		dir := filepath.Join(base, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		writeTestRawJSONLWithEntries(t, filepath.Join(dir, ledgerFileRaw), 2)
		return dir
	}

	require.NoError(t, session.WriteHoldMarker(mk(cache, "2026-10-05T09-00-a-OxHeld"), session.HoldManualPublishing, "t"))
	mk(xdg, "2026-10-05T09-00-a-OxHeld") // unheld copy elsewhere: still one held entry
	mk(cache, "2026-10-05T09-01-a-OxWait")
	mk(cache, "2026-10-05T09-02-a-OxDrft")
	writeLedgerMeta(t, filepath.Join(ledgerPath, "sessions", "2026-10-05T09-02-a-OxDrft"), `{"version":"1.0","draft":true}`)
	mk(cache, "2026-10-05T09-03-a-OxPubl")
	writeLedgerMeta(t, filepath.Join(ledgerPath, "sessions", "2026-10-05T09-03-a-OxPubl"), `{"version":"1.0","title":"done"}`)
	live := mk(cache, "2026-10-05T09-04-a-OxLive")
	require.NoError(t, os.WriteFile(filepath.Join(live, ".recording.json"), []byte(`{}`), 0o644))
	empty := filepath.Join(cache, "2026-10-05T09-05-a-OxEmty")
	require.NoError(t, os.MkdirAll(empty, 0o755))
	writeTestRawJSONL(t, filepath.Join(empty, ledgerFileRaw))

	got := listUnpublishedCacheSessions(ledgerPath)

	assert.Equal(t, []string{"2026-10-05T09-00-a-OxHeld"}, got.Held)
	assert.Equal(t, []string{"2026-10-05T09-01-a-OxWait", "2026-10-05T09-02-a-OxDrft"}, got.Waiting)
}

// Failure prevented: a session stopped in manual mode before holds existed has
// no marker and is published by the daemon; doctor holds it, and only in
// manual mode. Doctor never publishes either kind.
func TestCheckHeldSessions_HoldsUnmarkedSessionsOnlyInManualMode(t *testing.T) {
	for _, mode := range []string{"manual", "auto"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			t.Setenv("OX_USER_CONFIG", filepath.Join(t.TempDir(), "absent.yaml"))
			t.Setenv("OX_SESSION_PUBLISHING", mode)
			ledgerPath := t.TempDir()
			dir := filepath.Join(ledgerPath, ".sageox", "cache", "sessions", "2026-10-05T09-01-a-OxOld")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			writeTestRawJSONLWithEntries(t, filepath.Join(dir, ledgerFileRaw), 2)

			result, show := checkHeldSessions(t.TempDir(), ledgerPath)

			require.True(t, show)
			assert.Equal(t, mode == "manual", session.IsHeld(dir))
			assert.Equal(t, "info", result.priority, "information only")
			assert.Contains(t, result.detail, "ox session upload <name>")
			assert.NoDirExists(t, filepath.Join(ledgerPath, "sessions"), "doctor never publishes a held or waiting session")
		})
	}
}

// Failure prevented: `ox session list` shows a session that stays local with no
// reason, in JSON or in text (sageox/ox#2083, #2084).
func TestSessionList_ShowsWhyASessionStaysLocal(t *testing.T) {
	rows := []session.SessionInfo{
		{SessionName: "2026-10-05T10-00-devon-OxWhy01", CreatedAt: time.Now(), LocalReason: `cwd outside repo: "/repo/.runtime/x"`},
		{SessionName: "2026-10-05T10-01-devon-OxFine1", CreatedAt: time.Now()},
	}
	entries := sessionListEntries(rows, nil, "devon")
	require.Len(t, entries, 2)
	assert.Equal(t, `cwd outside repo: "/repo/.runtime/x"`, entries[0].LocalReason)
	assert.Empty(t, entries[1].LocalReason)

	out := captureConfirmOutput(t, func() { printSessionRow(rows[0], false, "devon") })
	assert.Contains(t, out, `cwd outside repo: "/repo/.runtime/x"`)
	out = captureConfirmOutput(t, func() { printSessionRow(rows[1], false, "devon") })
	assert.NotContains(t, out, "stays local")
}

// Failure prevented: a held cache copy of a session that is also in the Ledger
// lists as held with no reason, because the Ledger row wins the merge.
func TestSessionList_MergeKeepsTheReasonOfAHeldCopy(t *testing.T) {
	const name = "2026-10-05T10-00-devon-OxRsn1"
	ledgerRow := session.SessionInfo{SessionName: name, CreatedAt: time.Now()}
	cacheRow := session.SessionInfo{SessionName: name, Held: true, LocalReason: "held because session_publishing is manual", CreatedAt: time.Now()}
	for _, merged := range [][]session.SessionInfo{
		mergeSessionSources([]session.SessionInfo{ledgerRow}, []session.SessionInfo{cacheRow}),
		mergeSessionSources([]session.SessionInfo{ledgerRow, cacheRow}, nil),
	} {
		require.Len(t, merged, 1)
		assert.Equal(t, "held because session_publishing is manual", merged[0].LocalReason)
	}
}

// Failure prevented: the merge keeps one reason and drops the other. A hold
// says why the session is held, so it wins over another row's reason; and a
// draft placeholder replaced by a real row must not take its reason with it.
func TestSessionList_MergeReasonPrecedence(t *testing.T) {
	const name = "2026-10-05T10-00-devon-OxRsn2"
	const hold, quarantine = "held because session_publishing is manual", "cwd outside repo"
	now := time.Now()
	t.Run("a hold beats the other row's reason", func(t *testing.T) {
		ledger := session.SessionInfo{SessionName: name, CreatedAt: now, LocalReason: quarantine}
		cache := session.SessionInfo{SessionName: name, CreatedAt: now, Held: true, LocalReason: hold}
		for _, merged := range [][]session.SessionInfo{
			mergeSessionSources([]session.SessionInfo{ledger}, []session.SessionInfo{cache}),
			mergeSessionSources([]session.SessionInfo{ledger, cache}, nil),
		} {
			require.Len(t, merged, 1)
			assert.Equal(t, hold, merged[0].LocalReason)
		}
	})
	t.Run("a draft replaced by a real row keeps the reason", func(t *testing.T) {
		draft := session.SessionInfo{SessionName: name, CreatedAt: now, Draft: true, LocalReason: quarantine}
		real := session.SessionInfo{SessionName: name, CreatedAt: now}
		merged := mergeSessionSources([]session.SessionInfo{draft}, []session.SessionInfo{real})
		require.Len(t, merged, 1)
		assert.False(t, merged[0].Draft, "the real row replaced the draft")
		assert.Equal(t, quarantine, merged[0].LocalReason)
	})
}

package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Last sync agrees with the sync counters ---

// TestLatestSyncAnyType_FollowsEveryCountedSync pins that a counted sync is
// also a dated sync in the status reply, without moving the Ledger heartbeat
// time.
//
// Failure prevented: Team Context syncs went into the counters
// (Total syncs 100, 100 last hour) but never set the scheduler's lastSync,
// which only the Ledger pull set. A daemon syncing Team Context while its
// Ledger pull was skipped reported "last sync: never" to `ox doctor` next to
// 100 syncs in `ox status`. The heartbeat writer reads lastSync for the
// Ledger, so the fix must not stamp it: a Team Context sync would make a
// Ledger that never synced look fresh.
func TestLatestSyncAnyType_FollowsEveryCountedSync(t *testing.T) {
	for _, syncType := range []string{"pull", "team_context"} {
		t.Run(syncType, func(t *testing.T) {
			s := newTestScheduler(t.TempDir())
			require.True(t, s.LatestSyncAnyType().IsZero(), "a new scheduler has not synced")

			before := time.Now()
			s.recordSync(syncType, "ws-1", time.Second, 0)

			assert.Equal(t, 1, s.SyncStats().TotalSyncs)
			assert.False(t, s.LatestSyncAnyType().Before(before),
				"a sync in the counters must also be the latest sync time")
			assert.True(t, s.LastSync().IsZero(),
				"recording a sync must not move the Ledger sync time the heartbeats read")
		})
	}
}

// TestStatusData_LatestSync pins which timestamp both `ox status` and
// `ox doctor` report as "last sync".
//
// Failure prevented: the two commands read different fields, so they could
// disagree. An older daemon (still running after an ox upgrade) never stamps
// the scheduler's lastSync for Team Context syncs, so the answer must also
// come from the per-workspace times the same daemon reports.
func TestStatusData_LatestSync(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	tests := []struct {
		name   string
		status *StatusData
		want   time.Time
	}{
		{"nil status", nil, time.Time{}},
		{"no sync anywhere", &StatusData{}, time.Time{}},
		{"scheduler time only", &StatusData{LastSync: ago(time.Minute)}, ago(time.Minute)},
		{
			name: "older daemon: zero scheduler time, syncs counted, workspace synced",
			status: &StatusData{TotalSyncs: 100, Workspaces: map[string][]WorkspaceSyncStatus{
				"team-context": {{LastSync: ago(5 * time.Minute)}},
			}},
			want: ago(5 * time.Minute),
		},
		{
			// A restarted daemon reloads times from disk, and a Ledger with no
			// saved time is stamped "now" at startup. Neither is a sync this
			// daemon did, and `ox status` says "not syncing" for it.
			name: "no sync this run: persisted or startup workspace times do not count",
			status: &StatusData{Workspaces: map[string][]WorkspaceSyncStatus{
				"ledger":       {{LastSync: ago(time.Second)}},
				"team-context": {{LastSync: ago(10 * time.Minute)}},
			}},
			want: time.Time{},
		},
		{
			name: "newest of scheduler and every workspace wins",
			status: &StatusData{
				TotalSyncs: 5,
				LastSync:   ago(time.Hour),
				Workspaces: map[string][]WorkspaceSyncStatus{
					"ledger":       {{LastSync: ago(30 * time.Minute)}},
					"team-context": {{LastSync: ago(2 * time.Minute)}, {LastSync: ago(10 * time.Minute)}},
				},
			},
			want: ago(2 * time.Minute),
		},
		{
			name: "scheduler time newer than every workspace",
			status: &StatusData{
				TotalSyncs: 5,
				LastSync:   ago(time.Minute),
				Workspaces: map[string][]WorkspaceSyncStatus{
					"ledger": {{LastSync: ago(time.Hour)}},
				},
			},
			want: ago(time.Minute),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, tt.want.Equal(tt.status.LatestSync()),
				"LatestSync() = %v, want %v", tt.status.LatestSync(), tt.want)
		})
	}
}

// TestDaemonStatus_TeamSyncsDoNotHideAStalledLedger pins that the status
// reply keeps the Ledger sync time apart from the newest sync of any type.
//
// Failure prevented: the reply's LastSync became the newest sync of any type
// so `ox doctor` and `ox status` would agree, and determineHealth reads that
// field. A Team Context syncing every minute then kept the daemon "healthy"
// while the Ledger had not pulled for hours.
func TestDaemonStatus_TeamSyncsDoNotHideAStalledLedger(t *testing.T) {
	t.Setenv("SAGEOX_ENDPOINT", "https://status.test.invalid")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("OX_XDG_DISABLE", "")

	cfg := DefaultConfig()
	cfg.ProjectRoot = t.TempDir()
	cfg.SyncIntervalRead = 10 * time.Minute
	d := New(cfg, nil)
	d.scheduler = NewSyncScheduler(cfg, d.logger)
	d.scheduler.SetGlobalSyncLease("", nil)

	stalled := time.Now().Add(-3 * time.Hour)
	d.scheduler.mu.Lock()
	d.scheduler.lastSync = stalled // the last Ledger pull
	d.scheduler.mu.Unlock()
	d.scheduler.recordSync("team_context", "team-1", time.Second, 0) // a fresh Team Context sync

	st := (&daemonServiceImpl{d: d}).Status()

	assert.True(t, st.LastSync.Equal(stalled), "LastSync must stay the Ledger sync time, got %v", st.LastSync)
	assert.WithinDuration(t, time.Now(), st.LastSyncAny, time.Minute, "LastSyncAny is the newest sync of any type")
	assert.WithinDuration(t, time.Now(), st.LatestSync(), time.Minute, "doctor and status still see the fresh sync")
	assert.Equal(t, HealthWarning, determineHealth(st), "a stalled Ledger must still warn")
}
